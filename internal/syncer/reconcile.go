package syncer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ronoaldo/driveway/internal/config"
	"github.com/ronoaldo/driveway/internal/drive"
	"github.com/ronoaldo/driveway/internal/fsutil"
	"github.com/ronoaldo/driveway/internal/model"
	"github.com/ronoaldo/driveway/internal/store"
)

const racyLocalWindow = 2 * time.Second

type reconcileParams struct {
	Client        drive.Client
	Store         *store.Store
	Config        model.Config
	Scopes        []syncScope
	TrashDataHome string
	Changes       []drive.Change
	FullScan      bool
	Now           func() time.Time
	Suppress      func(relPath string)
	OnActivity    func(model.ActivityEntry)
	OnProgress    func(currentFile string, done, total int)
}

type remoteItem struct {
	File           drive.RemoteFile
	RelPath        string
	ParentDriveID  string
	IsFolder       bool
	IsWorkspace    bool
	ExportedFormat string
	ShortcutID     string
	ScopeRoot      bool
}

type remoteTree struct {
	foldersByID  map[string]*remoteItem
	filesByID    map[string]*remoteItem
	byPath       map[string]*remoteItem
	scopeRootIDs map[string]bool
}

type localItem struct {
	RelPath   string
	AbsPath   string
	IsDir     bool
	Size      int64
	MtimeUnix int64
}

type reconciler struct {
	ctx        context.Context
	client     drive.Client
	store      *store.Store
	cfg        model.Config
	scopes     []syncScope
	trashHome  string
	nowFn      func() time.Time
	suppressFn func(relPath string)
	activityFn func(model.ActivityEntry)
	progressFn func(currentFile string, done, total int)

	matcher *config.IgnoreMatcher

	baseByID   map[string]*model.SyncNode
	baseByPath map[string]*model.SyncNode

	remote     *remoteTree
	localDirs  map[string]*localItem
	localFiles map[string]*localItem

	pathToFolderID    map[string]string
	handledDriveIDs   map[string]bool
	handledLocalPaths map[string]bool

	progressDone  int
	progressTotal int
}

func reconcile(ctx context.Context, params reconcileParams) error {
	if params.Client == nil {
		return ErrUnauthenticated
	}
	if params.Store == nil {
		return errors.New("syncer: store must not be nil")
	}
	if strings.TrimSpace(params.Config.LocalRoot) == "" {
		return errors.New("syncer: local_root must not be empty")
	}
	if len(params.Scopes) == 0 {
		return nil
	}

	nowFn := params.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	if err := os.MkdirAll(params.Config.LocalRoot, 0o755); err != nil {
		return fmt.Errorf("syncer: create local root %q: %w", params.Config.LocalRoot, err)
	}

	ignorePath := filepath.Join(params.Config.LocalRoot, ".drivewayignore")
	matcher, err := config.NewIgnoreMatcher(params.Config.IgnorePatterns, ignorePath)
	if err != nil {
		return fmt.Errorf("syncer: load ignore rules: %w", err)
	}

	allNodes, err := params.Store.ListAllNodes(ctx)
	if err != nil {
		return fmt.Errorf("syncer: load baseline nodes: %w", err)
	}

	baseByID := make(map[string]*model.SyncNode, len(allNodes))
	baseByPath := make(map[string]*model.SyncNode, len(allNodes))
	for i := range allNodes {
		n := allNodes[i]
		if !inAnyScope(n.LocalRelPath, params.Scopes) {
			continue
		}
		nodeCopy := n
		baseByID[nodeCopy.DriveID] = &nodeCopy
		if nodeCopy.LocalRelPath != "" {
			baseByPath[nodeCopy.LocalRelPath] = &nodeCopy
		}
	}

	r := &reconciler{
		ctx:               ctx,
		client:            params.Client,
		store:             params.Store,
		cfg:               params.Config,
		scopes:            params.Scopes,
		trashHome:         params.TrashDataHome,
		nowFn:             nowFn,
		suppressFn:        params.Suppress,
		activityFn:        params.OnActivity,
		progressFn:        params.OnProgress,
		matcher:           matcher,
		baseByID:          baseByID,
		baseByPath:        baseByPath,
		pathToFolderID:    make(map[string]string),
		handledDriveIDs:   make(map[string]bool),
		handledLocalPaths: make(map[string]bool),
	}

	tree, err := r.buildRemoteTree(params.Changes, params.FullScan)
	if err != nil {
		return err
	}
	r.remote = tree

	localDirs, localFiles, err := r.scanLocal()
	if err != nil {
		return err
	}
	r.localDirs = localDirs
	r.localFiles = localFiles

	if err := r.ensureScopeRoots(); err != nil {
		return err
	}
	if err := r.reconcileFolders(); err != nil {
		return err
	}
	if err := r.reconcileFiles(); err != nil {
		return err
	}

	return nil
}

func (r *reconciler) now() time.Time {
	return r.nowFn().UTC()
}

func (r *reconciler) absPath(relPath string) string {
	if relPath == "" {
		return r.cfg.LocalRoot
	}
	return filepath.Join(r.cfg.LocalRoot, filepath.FromSlash(relPath))
}

func (r *reconciler) relPath(abs string) string {
	rel, err := filepath.Rel(r.cfg.LocalRoot, abs)
	if err != nil {
		return normalizeRelPath(abs)
	}
	return normalizeRelPath(rel)
}

func (r *reconciler) suppress(relPath string) {
	if r.suppressFn == nil {
		return
	}
	norm := normalizeRelPath(relPath)
	if norm == "" {
		return
	}
	r.suppressFn(norm)
}

func (r *reconciler) suppressDirChain(relPath string) {
	if r.suppressFn == nil {
		return
	}
	norm := normalizeRelPath(relPath)
	if norm == "" {
		return
	}
	parts := strings.Split(norm, "/")
	cur := ""
	for i, part := range parts {
		if i == 0 {
			cur = part
		} else {
			cur += "/" + part
		}
		r.suppressFn(cur)
	}
}

func (r *reconciler) recordActivity(action, relPath, detail string) {
	entry := model.ActivityEntry{
		Timestamp: r.now(),
		Action:    action,
		Path:      relPath,
		Detail:    detail,
	}
	saved, err := r.store.AddActivity(r.ctx, entry)
	if err == nil {
		entry = saved
	}
	if r.activityFn != nil {
		r.activityFn(entry)
	}
}

func (r *reconciler) reportProgress(relPath string) {
	r.progressDone++
	if r.progressTotal < r.progressDone {
		r.progressTotal = r.progressDone
	}
	if r.progressFn != nil {
		r.progressFn(relPath, r.progressDone, r.progressTotal)
	}
}

func (r *reconciler) ensureLocalDir(relPath string) error {
	if relPath == "" {
		return nil
	}
	r.suppressDirChain(relPath)
	abs := r.absPath(relPath)
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return fmt.Errorf("syncer: create local dir %q: %w", relPath, err)
	}
	if info, err := os.Stat(abs); err == nil {
		r.localDirs[relPath] = &localItem{
			RelPath:   relPath,
			AbsPath:   abs,
			IsDir:     true,
			MtimeUnix: info.ModTime().UnixNano(),
		}
	}
	return nil
}

// --- Remote tree construction (full scan + incremental changes) ---

type rawRemoteNode struct {
	File       drive.RemoteFile
	ShortcutID string
	IsFolder   bool
}

func (r *reconciler) buildRemoteTree(changes []drive.Change, fullScan bool) (*remoteTree, error) {
	tree := &remoteTree{
		foldersByID:  make(map[string]*remoteItem),
		filesByID:    make(map[string]*remoteItem),
		byPath:       make(map[string]*remoteItem),
		scopeRootIDs: make(map[string]bool, len(r.scopes)),
	}

	if fullScan {
		visited := make(map[string]bool)
		for _, scope := range r.scopes {
			tree.scopeRootIDs[scope.DriveID] = true
			if visited[scope.DriveID] {
				continue
			}
			visited[scope.DriveID] = true
			rootItem := &remoteItem{
				File: drive.RemoteFile{
					ID:       scope.DriveID,
					Name:     scope.Name,
					MimeType: drive.FolderMimeType,
				},
				RelPath:    scope.LocalSubdir,
				IsFolder:   true,
				ShortcutID: scope.ShortcutID,
				ScopeRoot:  true,
			}
			tree.foldersByID[scope.DriveID] = rootItem
			if scope.LocalSubdir != "" {
				tree.byPath[scope.LocalSubdir] = rootItem
			}
			if err := r.walkRemoteFolder(scope.DriveID, scope.LocalSubdir, visited, tree); err != nil {
				return nil, err
			}
		}
		return tree, nil
	}

	return r.buildIncrementalRemoteTree(changes, tree)
}

func (r *reconciler) walkRemoteFolder(folderID, parentPath string, visited map[string]bool, tree *remoteTree) error {
	if err := r.ctx.Err(); err != nil {
		return err
	}

	children, err := r.client.ListFolderChildren(r.ctx, folderID)
	if err != nil {
		return fmt.Errorf("syncer: list remote folder %q: %w", folderID, err)
	}

	// Deterministic ordering so name disambiguation (if Drive has duplicate names) is stable.
	sort.Slice(children, func(i, j int) bool {
		if children[i].Name != children[j].Name {
			return children[i].Name < children[j].Name
		}
		return children[i].ID < children[j].ID
	})

	for _, child := range children {
		if child.Trashed {
			continue
		}

		switch child.MimeType {
		case drive.FolderMimeType:
			if visited[child.ID] {
				continue
			}
			visited[child.ID] = true

			safeName := fsutil.SanitizeFilename(child.Name)
			rel := r.allocateRemotePath(parentPath, safeName, child.ID, tree)
			item := &remoteItem{
				File:          child,
				RelPath:       rel,
				ParentDriveID: folderID,
				IsFolder:      true,
			}
			tree.foldersByID[child.ID] = item
			tree.byPath[rel] = item

			if err := r.walkRemoteFolder(child.ID, rel, visited, tree); err != nil {
				return err
			}

		case drive.ShortcutMimeType:
			targetID, targetFile, ok, err := resolveFolderShortcut(r.ctx, r.client, child, visited)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			visited[targetID] = true

			safeName := fsutil.SanitizeFilename(child.Name)
			rel := r.allocateRemotePath(parentPath, safeName, targetID, tree)
			folderMeta := *targetFile
			folderMeta.Name = child.Name
			folderMeta.Parents = child.Parents
			item := &remoteItem{
				File:          folderMeta,
				RelPath:       rel,
				ParentDriveID: folderID,
				IsFolder:      true,
				ShortcutID:    child.ID,
			}
			tree.foldersByID[targetID] = item
			tree.byPath[rel] = item

			if err := r.walkRemoteFolder(targetID, rel, visited, tree); err != nil {
				return err
			}

		default:
			r.addRemoteFileToTree(child, folderID, parentPath, tree)
		}
	}

	return nil
}

func (r *reconciler) buildIncrementalRemoteTree(changes []drive.Change, tree *remoteTree) (*remoteTree, error) {
	rawByID := make(map[string]*rawRemoteNode, len(r.baseByID)+len(changes))
	shortcutToTarget := make(map[string]string)

	for _, scope := range r.scopes {
		tree.scopeRootIDs[scope.DriveID] = true
		rawByID[scope.DriveID] = &rawRemoteNode{
			File: drive.RemoteFile{
				ID:       scope.DriveID,
				Name:     scope.Name,
				MimeType: drive.FolderMimeType,
			},
			ShortcutID: scope.ShortcutID,
			IsFolder:   true,
		}
		if scope.ShortcutID != "" {
			shortcutToTarget[scope.ShortcutID] = scope.DriveID
		}
	}

	for _, b := range r.baseByID {
		if tree.scopeRootIDs[b.DriveID] {
			continue
		}
		var parents []string
		if b.ParentDriveID != "" {
			parents = []string{b.ParentDriveID}
		}
		rawByID[b.DriveID] = &rawRemoteNode{
			File: drive.RemoteFile{
				ID:           b.DriveID,
				Name:         b.Name,
				MimeType:     b.MimeType,
				Parents:      parents,
				MD5Checksum:  b.RemoteMD5,
				ModifiedTime: b.RemoteMtime,
				Version:      b.RemoteVersion,
			},
			ShortcutID: b.ShortcutTarget,
			IsFolder:   b.IsFolder,
		}
		if b.ShortcutTarget != "" {
			shortcutToTarget[b.ShortcutTarget] = b.DriveID
		}
	}

	// Keep the latest change per FileID while preserving order.
	latestChange := make(map[string]drive.Change, len(changes))
	changeOrder := make([]string, 0, len(changes))
	for _, ch := range changes {
		if _, seen := latestChange[ch.FileID]; !seen {
			changeOrder = append(changeOrder, ch.FileID)
		}
		latestChange[ch.FileID] = ch
	}

	foldersToCrawl := make(map[string]bool)
	for _, id := range changeOrder {
		ch := latestChange[id]
		if ch.Removed || ch.File == nil || ch.File.Trashed {
			delete(rawByID, ch.FileID)
			if targetID, ok := shortcutToTarget[ch.FileID]; ok {
				delete(rawByID, targetID)
				delete(shortcutToTarget, ch.FileID)
			}
			continue
		}

		rf := *ch.File
		switch rf.MimeType {
		case drive.ShortcutMimeType:
			if rf.ShortcutTarget != nil &&
				rf.ShortcutTarget.TargetMimeType == drive.FolderMimeType &&
				rf.ShortcutTarget.TargetID != "" {
				targetID := rf.ShortcutTarget.TargetID
				rawByID[targetID] = &rawRemoteNode{
					File: drive.RemoteFile{
						ID:           targetID,
						Name:         rf.Name,
						MimeType:     drive.FolderMimeType,
						Parents:      rf.Parents,
						ModifiedTime: rf.ModifiedTime,
						Version:      rf.Version,
					},
					ShortcutID: rf.ID,
					IsFolder:   true,
				}
				shortcutToTarget[rf.ID] = targetID
				if _, existed := r.baseByID[targetID]; !existed {
					foldersToCrawl[targetID] = true
				}
			}

		case drive.FolderMimeType:
			if prevBase, existed := r.baseByID[rf.ID]; !existed || !slicesContain(rf.Parents, prevBase.ParentDriveID) {
				foldersToCrawl[rf.ID] = true
			}
			rawByID[rf.ID] = &rawRemoteNode{
				File:     rf,
				IsFolder: true,
			}

		default:
			rawByID[rf.ID] = &rawRemoteNode{
				File:     rf,
				IsFolder: false,
			}
		}
	}

	childrenByParent := make(map[string][]*rawRemoteNode)
	for id, node := range rawByID {
		if tree.scopeRootIDs[id] {
			continue
		}
		for _, p := range node.File.Parents {
			childrenByParent[p] = append(childrenByParent[p], node)
		}
	}
	for p := range childrenByParent {
		list := childrenByParent[p]
		sort.Slice(list, func(i, j int) bool {
			if list[i].File.Name != list[j].File.Name {
				return list[i].File.Name < list[j].File.Name
			}
			return list[i].File.ID < list[j].File.ID
		})
	}

	visited := make(map[string]bool)
	var walkMemory func(folderID, parentPath string) error
	walkMemory = func(folderID, parentPath string) error {
		if foldersToCrawl[folderID] {
			// Newly discovered or newly moved-in folder: fetch its real children from Drive.
			return r.walkRemoteFolder(folderID, parentPath, visited, tree)
		}
		for _, child := range childrenByParent[folderID] {
			if child.IsFolder {
				if visited[child.File.ID] {
					continue
				}
				visited[child.File.ID] = true

				safeName := fsutil.SanitizeFilename(child.File.Name)
				rel := r.allocateRemotePath(parentPath, safeName, child.File.ID, tree)
				item := &remoteItem{
					File:          child.File,
					RelPath:       rel,
					ParentDriveID: folderID,
					IsFolder:      true,
					ShortcutID:    child.ShortcutID,
				}
				tree.foldersByID[child.File.ID] = item
				tree.byPath[rel] = item

				if err := walkMemory(child.File.ID, rel); err != nil {
					return err
				}
			} else {
				if _, already := tree.filesByID[child.File.ID]; already {
					continue
				}
				r.addRemoteFileToTree(child.File, folderID, parentPath, tree)
			}
		}
		return nil
	}

	for _, scope := range r.scopes {
		if visited[scope.DriveID] {
			continue
		}
		visited[scope.DriveID] = true
		rootItem := &remoteItem{
			File: drive.RemoteFile{
				ID:       scope.DriveID,
				Name:     scope.Name,
				MimeType: drive.FolderMimeType,
			},
			RelPath:    scope.LocalSubdir,
			IsFolder:   true,
			ShortcutID: scope.ShortcutID,
			ScopeRoot:  true,
		}
		tree.foldersByID[scope.DriveID] = rootItem
		if scope.LocalSubdir != "" {
			tree.byPath[scope.LocalSubdir] = rootItem
		}
		if err := walkMemory(scope.DriveID, scope.LocalSubdir); err != nil {
			return nil, err
		}
	}

	return tree, nil
}

func (r *reconciler) addRemoteFileToTree(child drive.RemoteFile, parentID, parentPath string, tree *remoteTree) {
	localName, exportedFmt, skip := drive.LocalFilename(child.Name, child.MimeType, r.cfg.WorkspaceMode, r.cfg.ExportFormat)
	if skip {
		return
	}
	safeName := fsutil.SanitizeFilename(localName)
	rel := r.allocateRemotePath(parentPath, safeName, child.ID, tree)
	item := &remoteItem{
		File:           child,
		RelPath:        rel,
		ParentDriveID:  parentID,
		IsFolder:       false,
		IsWorkspace:    drive.IsWorkspaceMime(child.MimeType),
		ExportedFormat: exportedFmt,
	}
	tree.filesByID[child.ID] = item
	tree.byPath[rel] = item
}

func (r *reconciler) allocateRemotePath(parentPath, safeName, driveID string, tree *remoteTree) string {
	candidate := joinRel(parentPath, safeName)
	existing, conflict := tree.byPath[candidate]
	if !conflict || existing.File.ID == driveID {
		return candidate
	}
	// Disambiguate duplicate Drive names in the same folder deterministically using Drive ID.
	ext := filepath.Ext(safeName)
	if ext == safeName {
		ext = ""
	}
	stem := strings.TrimSuffix(safeName, ext)
	suffix := driveID
	if len(suffix) > 8 {
		suffix = suffix[:8]
	}
	for i := 0; ; i++ {
		var alt string
		if i == 0 {
			alt = fmt.Sprintf("%s (%s)%s", stem, suffix, ext)
		} else {
			alt = fmt.Sprintf("%s (%s-%d)%s", stem, suffix, i, ext)
		}
		cand := joinRel(parentPath, alt)
		if _, exists := tree.byPath[cand]; !exists {
			return cand
		}
	}
}

// --- Local filesystem scan ---

func (r *reconciler) scanLocal() (map[string]*localItem, map[string]*localItem, error) {
	dirs := make(map[string]*localItem)
	files := make(map[string]*localItem)
	visitedAbs := make(map[string]bool)

	for _, scope := range r.scopes {
		scopeAbs := r.absPath(scope.LocalSubdir)
		if visitedAbs[scopeAbs] {
			continue
		}
		visitedAbs[scopeAbs] = true

		info, err := os.Lstat(scopeAbs)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, nil, fmt.Errorf("syncer: stat scope %q: %w", scopeAbs, err)
		}
		if !info.IsDir() {
			continue
		}

		err = filepath.WalkDir(scopeAbs, func(abs string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if errors.Is(walkErr, os.ErrNotExist) {
					return nil
				}
				return walkErr
			}
			if err := r.ctx.Err(); err != nil {
				return err
			}

			// Skip symlinks to prevent escaping LocalRoot or circular traversal.
			if d.Type()&os.ModeSymlink != 0 {
				return nil
			}

			rel := r.relPath(abs)
			if rel == "" {
				return nil
			}
			isDir := d.IsDir()
			if r.matcher.Match(rel, isDir) {
				if isDir {
					return filepath.SkipDir
				}
				return nil
			}

			st, err := d.Info()
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return err
			}

			item := &localItem{
				RelPath:   rel,
				AbsPath:   abs,
				IsDir:     isDir,
				Size:      st.Size(),
				MtimeUnix: st.ModTime().UnixNano(),
			}
			if isDir {
				dirs[rel] = item
			} else {
				files[rel] = item
			}
			return nil
		})
		if err != nil {
			return nil, nil, fmt.Errorf("syncer: walk local scope %q: %w", scope.LocalSubdir, err)
		}
	}

	return dirs, files, nil
}

// --- Step 1: Scope root folders ---

func (r *reconciler) ensureScopeRoots() error {
	for _, scope := range r.scopes {
		r.pathToFolderID[scope.LocalSubdir] = scope.DriveID
		r.handledDriveIDs[scope.DriveID] = true

		if scope.LocalSubdir == "" {
			continue
		}
		if err := r.ensureLocalDir(scope.LocalSubdir); err != nil {
			return err
		}

		node := model.SyncNode{
			DriveID:        scope.DriveID,
			ParentDriveID:  "",
			LocalRelPath:   scope.LocalSubdir,
			Name:           scope.Name,
			MimeType:       drive.FolderMimeType,
			IsFolder:       true,
			ShortcutTarget: scope.ShortcutID,
			LastSyncedAt:   r.now(),
		}
		if err := r.upsertBaseline(node); err != nil {
			return err
		}
	}
	return nil
}

// --- Step 2: Folder reconciliation ---

func (r *reconciler) reconcileFolders() error {
	// 2a. Remote folders present (top-down so parents exist before children).
	remoteFolders := make([]*remoteItem, 0, len(r.remote.foldersByID))
	for _, item := range r.remote.foldersByID {
		if item.ScopeRoot {
			continue
		}
		remoteFolders = append(remoteFolders, item)
	}
	sort.Slice(remoteFolders, func(i, j int) bool {
		di, dj := pathDepth(remoteFolders[i].RelPath), pathDepth(remoteFolders[j].RelPath)
		if di != dj {
			return di < dj
		}
		return remoteFolders[i].RelPath < remoteFolders[j].RelPath
	})

	for _, rf := range remoteFolders {
		if r.handledDriveIDs[rf.File.ID] {
			continue
		}

		b := r.baseByID[rf.File.ID]
		if b == nil {
			// New remote folder -> create locally.
			if err := r.ensureLocalDir(rf.RelPath); err != nil {
				return err
			}
			node := model.SyncNode{
				DriveID:        rf.File.ID,
				ParentDriveID:  rf.ParentDriveID,
				LocalRelPath:   rf.RelPath,
				Name:           rf.File.Name,
				MimeType:       drive.FolderMimeType,
				IsFolder:       true,
				RemoteMtime:    rf.File.ModifiedTime,
				RemoteVersion:  rf.File.Version,
				ShortcutTarget: rf.ShortcutID,
				LastSyncedAt:   r.now(),
			}
			if err := r.upsertBaseline(node); err != nil {
				return err
			}
			r.pathToFolderID[rf.RelPath] = rf.File.ID
			r.handledDriveIDs[rf.File.ID] = true
			continue
		}

		// Existing folder in baseline & remote.
		if rf.RelPath != b.LocalRelPath {
			// Remote folder was renamed or moved.
			oldRel := b.LocalRelPath
			if _, oldExists := r.localDirs[oldRel]; oldExists {
				if _, dstExists := r.localDirs[rf.RelPath]; !dstExists {
					if err := r.ensureLocalDir(parentRel(rf.RelPath)); err != nil {
						return err
					}
					r.suppress(oldRel)
					r.suppressDirChain(rf.RelPath)
					if err := os.Rename(r.absPath(oldRel), r.absPath(rf.RelPath)); err != nil {
						return fmt.Errorf("syncer: rename local folder %q -> %q: %w", oldRel, rf.RelPath, err)
					}
					r.remapLocalPrefix(oldRel, rf.RelPath)
					if err := r.remapBaselinePrefix(oldRel, rf.RelPath); err != nil {
						return err
					}
				}
			}
			if err := r.ensureLocalDir(rf.RelPath); err != nil {
				return err
			}
			updated := *b
			updated.ParentDriveID = rf.ParentDriveID
			updated.LocalRelPath = rf.RelPath
			updated.Name = rf.File.Name
			updated.RemoteMtime = rf.File.ModifiedTime
			updated.RemoteVersion = rf.File.Version
			updated.ShortcutTarget = rf.ShortcutID
			updated.LastSyncedAt = r.now()
			if err := r.upsertBaseline(updated); err != nil {
				return err
			}
			r.pathToFolderID[rf.RelPath] = rf.File.ID
			r.handledDriveIDs[rf.File.ID] = true
			continue
		}

		// Same path in baseline and remote: check if user deleted this folder locally.
		if _, localExists := r.localDirs[b.LocalRelPath]; !localExists {
			if !r.remoteSubtreeChanged(b, rf) {
				trashID := b.DriveID
				if b.ShortcutTarget != "" {
					trashID = b.ShortcutTarget
				}
				if err := r.client.TrashFile(r.ctx, trashID); err != nil && !drive.IsNotFound(err) {
					return fmt.Errorf("syncer: trash remote folder %q: %w", b.LocalRelPath, err)
				}
				if err := r.store.DeleteNodesByPathPrefix(r.ctx, b.LocalRelPath); err != nil {
					return fmt.Errorf("syncer: delete folder baseline %q: %w", b.LocalRelPath, err)
				}
				r.markSubtreeHandled(b.LocalRelPath)
				r.recordActivity("trash_remote", b.LocalRelPath, "Pasta movida para a lixeira do Google Drive")
				continue
			}

			// Remote subtree has changes/new files -> recreate local dir so files can be restored.
			if err := r.ensureLocalDir(rf.RelPath); err != nil {
				return err
			}
		}

		r.pathToFolderID[rf.RelPath] = rf.File.ID
		r.handledDriveIDs[rf.File.ID] = true
	}

	// 2b. Baseline folders gone remotely (bottom-up or top-down check for whole-subtree trash).
	goneRemoteFolders := make([]*model.SyncNode, 0)
	for _, b := range r.baseByID {
		if !b.IsFolder || r.handledDriveIDs[b.DriveID] || r.remote.scopeRootIDs[b.DriveID] {
			continue
		}
		if _, existsRemotely := r.remote.foldersByID[b.DriveID]; !existsRemotely {
			goneRemoteFolders = append(goneRemoteFolders, b)
		}
	}
	// Process shallowest first so trashing a parent folder handles its entire unchanged subtree cleanly.
	sort.Slice(goneRemoteFolders, func(i, j int) bool {
		di, dj := pathDepth(goneRemoteFolders[i].LocalRelPath), pathDepth(goneRemoteFolders[j].LocalRelPath)
		if di != dj {
			return di < dj
		}
		return goneRemoteFolders[i].LocalRelPath < goneRemoteFolders[j].LocalRelPath
	})

	for _, b := range goneRemoteFolders {
		if r.handledDriveIDs[b.DriveID] {
			continue
		}
		_, localExists := r.localDirs[b.LocalRelPath]
		if !localExists {
			if err := r.store.DeleteNodeByDriveID(r.ctx, b.DriveID); err != nil {
				return err
			}
			r.handledDriveIDs[b.DriveID] = true
			continue
		}

		hasLocalEdits, err := r.localSubtreeHasChanges(b.LocalRelPath)
		if err != nil {
			return err
		}
		if !hasLocalEdits {
			r.suppressSubtree(b.LocalRelPath)
			if _, err := trashPath(r.absPath(b.LocalRelPath), r.trashHome); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("syncer: trash local folder %q: %w", b.LocalRelPath, err)
			}
			if err := r.store.DeleteNodesByPathPrefix(r.ctx, b.LocalRelPath); err != nil {
				return err
			}
			r.markSubtreeHandled(b.LocalRelPath)
			r.recordActivity("trash_local", b.LocalRelPath, "Pasta movida para a lixeira local")
		} else {
			// Local edits/new files exist inside a remotely-deleted folder: preserve by recreating remote folder.
			if err := r.store.DeleteNodeByDriveID(r.ctx, b.DriveID); err != nil {
				return err
			}
			delete(r.baseByPath, b.LocalRelPath)
			r.handledDriveIDs[b.DriveID] = true
			// Leave r.localDirs[b.LocalRelPath] present so step 2c recreates it on Drive.
		}
	}

	// 2c. New local folders (top-down so parent DriveIDs are resolved before children).
	newLocalDirs := make([]*localItem, 0)
	for rel, l := range r.localDirs {
		if r.handledLocalPaths[rel] {
			continue
		}
		if _, hasID := r.pathToFolderID[rel]; hasID {
			continue
		}
		newLocalDirs = append(newLocalDirs, l)
	}
	sort.Slice(newLocalDirs, func(i, j int) bool {
		di, dj := pathDepth(newLocalDirs[i].RelPath), pathDepth(newLocalDirs[j].RelPath)
		if di != dj {
			return di < dj
		}
		return newLocalDirs[i].RelPath < newLocalDirs[j].RelPath
	})

	for _, l := range newLocalDirs {
		parentID, ok := r.pathToFolderID[parentRel(l.RelPath)]
		if !ok || parentID == "" {
			continue
		}
		name := filepath.Base(l.RelPath)
		created, err := r.client.CreateFolder(r.ctx, name, parentID)
		if err != nil {
			return fmt.Errorf("syncer: create remote folder %q: %w", l.RelPath, err)
		}
		node := model.SyncNode{
			DriveID:       created.ID,
			ParentDriveID: parentID,
			LocalRelPath:  l.RelPath,
			Name:          created.Name,
			MimeType:      drive.FolderMimeType,
			IsFolder:      true,
			RemoteMtime:   created.ModifiedTime,
			RemoteVersion: created.Version,
			LastSyncedAt:  r.now(),
		}
		if err := r.upsertBaseline(node); err != nil {
			return err
		}
		r.pathToFolderID[l.RelPath] = created.ID
		r.handledDriveIDs[created.ID] = true
		r.handledLocalPaths[l.RelPath] = true
	}

	return nil
}

// --- Step 3: File reconciliation (3-way merge) ---

func (r *reconciler) reconcileFiles() error {
	// First detect local renames/moves so we call MoveOrRenameFile instead of delete+reupload.
	if err := r.reconcileLocalRenames(); err != nil {
		return err
	}

	// Estimate work items for progress reporting.
	r.progressTotal = len(r.baseByID) + len(r.remote.filesByID) + len(r.localFiles)

	// Group 1: Baseline files (B != nil).
	baseFiles := make([]*model.SyncNode, 0, len(r.baseByID))
	for _, b := range r.baseByID {
		if b.IsFolder || r.handledDriveIDs[b.DriveID] {
			continue
		}
		baseFiles = append(baseFiles, b)
	}
	sort.Slice(baseFiles, func(i, j int) bool {
		return baseFiles[i].LocalRelPath < baseFiles[j].LocalRelPath
	})

	for _, b := range baseFiles {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		if r.handledDriveIDs[b.DriveID] {
			continue
		}

		// If user switched WorkspaceMode to ignore, never delete or touch previously synced Workspace files.
		if b.IsWorkspace && r.cfg.WorkspaceMode == model.WorkspaceIgnore {
			r.handledDriveIDs[b.DriveID] = true
			r.handledLocalPaths[b.LocalRelPath] = true
			continue
		}

		rem := r.remote.filesByID[b.DriveID]
		loc := r.localFiles[b.LocalRelPath]
		remoteGone := rem == nil || rem.File.Trashed

		switch {
		case loc == nil && remoteGone:
			// Both deleted -> drop baseline.
			if err := r.store.DeleteNodeByDriveID(r.ctx, b.DriveID); err != nil {
				return err
			}
			r.handledDriveIDs[b.DriveID] = true

		case loc == nil && !remoteGone:
			// Local deleted, remote present.
			rChanged := remoteChanged(b, &rem.File) || rem.RelPath != b.LocalRelPath
			if !rChanged {
				if err := r.client.TrashFile(r.ctx, b.DriveID); err != nil && !drive.IsNotFound(err) {
					return fmt.Errorf("syncer: trash remote file %q: %w", b.LocalRelPath, err)
				}
				if err := r.store.DeleteNodeByDriveID(r.ctx, b.DriveID); err != nil {
					return err
				}
				r.recordActivity("trash_remote", b.LocalRelPath, "Movido para a lixeira do Google Drive")
			} else {
				// Remote changed while local was deleted -> preserve remote edits.
				if err := r.pullRemoteFile(rem); err != nil {
					return err
				}
			}
			r.handledDriveIDs[b.DriveID] = true
			r.handledLocalPaths[rem.RelPath] = true

		case loc != nil && remoteGone:
			// Remote trashed/removed, local present.
			lChanged, _, err := r.checkLocalChanged(b, loc)
			if err != nil {
				return err
			}
			if !lChanged {
				r.suppress(b.LocalRelPath)
				if _, err := trashPath(loc.AbsPath, r.trashHome); err != nil && !errors.Is(err, os.ErrNotExist) {
					return fmt.Errorf("syncer: move local file %q to trash: %w", b.LocalRelPath, err)
				}
				if err := r.store.DeleteNodeByDriveID(r.ctx, b.DriveID); err != nil {
					return err
				}
				r.recordActivity("trash_local", b.LocalRelPath, "Movido para a lixeira local")
			} else {
				// Local edited while remote was trashed -> re-upload local file to preserve edits.
				if err := r.store.DeleteNodeByDriveID(r.ctx, b.DriveID); err != nil {
					return err
				}
				parentID := r.pathToFolderID[parentRel(loc.RelPath)]
				if parentID != "" {
					if err := r.uploadNewLocalFile(loc, parentID); err != nil {
						return err
					}
				}
			}
			r.handledDriveIDs[b.DriveID] = true
			r.handledLocalPaths[b.LocalRelPath] = true

		default:
			// Both present (B != nil, L != nil, R != nil).
			if err := r.reconcileBothPresent(b, loc, rem); err != nil {
				return err
			}
			r.handledDriveIDs[b.DriveID] = true
			r.handledLocalPaths[b.LocalRelPath] = true
			r.handledLocalPaths[rem.RelPath] = true
		}
	}

	// Group 2: Remote-new files (B == nil, R != nil).
	newRemotes := make([]*remoteItem, 0)
	for _, rem := range r.remote.filesByID {
		if r.handledDriveIDs[rem.File.ID] {
			continue
		}
		newRemotes = append(newRemotes, rem)
	}
	sort.Slice(newRemotes, func(i, j int) bool {
		return newRemotes[i].RelPath < newRemotes[j].RelPath
	})

	for _, rem := range newRemotes {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		if r.handledDriveIDs[rem.File.ID] {
			continue
		}

		loc := r.localFiles[rem.RelPath]
		if loc == nil {
			// Remote new, local absent -> download/export/shortcut.
			if err := r.pullRemoteFile(rem); err != nil {
				return err
			}
		} else {
			// Both new at same path!
			r.handledLocalPaths[rem.RelPath] = true
			adopted := false
			if !rem.IsWorkspace && rem.File.MD5Checksum != "" {
				localMD5, size, err := fsutil.HashFileMD5(loc.AbsPath)
				if err != nil {
					return err
				}
				if localMD5 == rem.File.MD5Checksum {
					node := model.SyncNode{
						DriveID:        rem.File.ID,
						ParentDriveID:  rem.ParentDriveID,
						LocalRelPath:   rem.RelPath,
						Name:           rem.File.Name,
						MimeType:       rem.File.MimeType,
						IsFolder:       false,
						IsWorkspace:    false,
						RemoteMD5:      rem.File.MD5Checksum,
						LocalMD5:       localMD5,
						LocalSize:      size,
						LocalMtimeUnix: loc.MtimeUnix,
						RemoteMtime:    rem.File.ModifiedTime,
						RemoteVersion:  rem.File.Version,
						LastSyncedAt:   r.now(),
					}
					if err := r.upsertBaseline(node); err != nil {
						return err
					}
					adopted = true
				}
			}
			if !adopted {
				if err := r.resolveConflict(loc, rem); err != nil {
					return err
				}
			}
		}
		r.handledDriveIDs[rem.File.ID] = true
		r.handledLocalPaths[rem.RelPath] = true
	}

	// Group 3: Local-new files (B == nil, R == nil, L != nil).
	newLocals := make([]*localItem, 0)
	for rel, loc := range r.localFiles {
		if r.handledLocalPaths[rel] {
			continue
		}
		newLocals = append(newLocals, loc)
	}
	sort.Slice(newLocals, func(i, j int) bool {
		return newLocals[i].RelPath < newLocals[j].RelPath
	})

	for _, loc := range newLocals {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		parentID, ok := r.pathToFolderID[parentRel(loc.RelPath)]
		if !ok || parentID == "" {
			continue
		}
		if err := r.uploadNewLocalFile(loc, parentID); err != nil {
			return err
		}
		r.handledLocalPaths[loc.RelPath] = true
	}

	return nil
}

func (r *reconciler) reconcileLocalRenames() error {
	// Candidate disappeared baseline regular files with non-zero size and unchanged remote.
	type vanishedCandidate struct {
		base *model.SyncNode
		rem  *remoteItem
	}
	bySize := make(map[int64][]*vanishedCandidate)
	for _, b := range r.baseByID {
		if b.IsFolder || b.IsWorkspace || r.handledDriveIDs[b.DriveID] {
			continue
		}
		if b.LocalSize <= 0 || b.LocalMD5 == "" {
			continue
		}
		if _, existsLocally := r.localFiles[b.LocalRelPath]; existsLocally {
			continue
		}
		rem, existsRemotely := r.remote.filesByID[b.DriveID]
		if !existsRemotely || rem.File.Trashed {
			continue
		}
		if remoteChanged(b, &rem.File) || rem.RelPath != b.LocalRelPath {
			continue
		}
		bySize[b.LocalSize] = append(bySize[b.LocalSize], &vanishedCandidate{base: b, rem: rem})
	}
	if len(bySize) == 0 {
		return nil
	}

	// Candidate new local files (no baseline at path, no remote at path).
	newLocals := make([]*localItem, 0)
	for rel, loc := range r.localFiles {
		if r.handledLocalPaths[rel] || loc.Size <= 0 {
			continue
		}
		if _, hasBase := r.baseByPath[rel]; hasBase {
			continue
		}
		if _, hasRemote := r.remote.byPath[rel]; hasRemote {
			continue
		}
		if len(bySize[loc.Size]) == 0 {
			continue
		}
		newLocals = append(newLocals, loc)
	}
	sort.Slice(newLocals, func(i, j int) bool {
		return newLocals[i].RelPath < newLocals[j].RelPath
	})

	for _, loc := range newLocals {
		cands := bySize[loc.Size]
		if len(cands) == 0 {
			continue
		}
		newParentID := r.pathToFolderID[parentRel(loc.RelPath)]
		if newParentID == "" {
			continue
		}

		localMD5, _, err := fsutil.HashFileMD5(loc.AbsPath)
		if err != nil {
			return err
		}

		matchIdx := -1
		for i, c := range cands {
			if !r.handledDriveIDs[c.base.DriveID] && c.base.LocalMD5 == localMD5 {
				matchIdx = i
				break
			}
		}
		if matchIdx < 0 {
			continue
		}

		matched := cands[matchIdx]
		b := matched.base

		newName := filepath.Base(loc.RelPath)
		var addParent, removeParent string
		if newParentID != b.ParentDriveID {
			addParent = newParentID
			removeParent = b.ParentDriveID
		}

		r.reportProgress(loc.RelPath)
		updated, err := r.client.MoveOrRenameFile(r.ctx, b.DriveID, newName, addParent, removeParent)
		if err != nil {
			return fmt.Errorf("syncer: rename/move remote file %q -> %q: %w", b.LocalRelPath, loc.RelPath, err)
		}

		node := *b
		node.LocalRelPath = loc.RelPath
		node.ParentDriveID = newParentID
		node.Name = updated.Name
		node.LocalMtimeUnix = loc.MtimeUnix
		node.RemoteMtime = updated.ModifiedTime
		node.RemoteVersion = updated.Version
		if updated.MD5Checksum != "" {
			node.RemoteMD5 = updated.MD5Checksum
		}
		node.LastSyncedAt = r.now()

		if err := r.upsertBaseline(node); err != nil {
			return err
		}
		r.handledDriveIDs[b.DriveID] = true
		r.handledLocalPaths[loc.RelPath] = true
		r.recordActivity("upload", loc.RelPath, fmt.Sprintf("Renomeado de %q", b.LocalRelPath))
	}

	return nil
}

func (r *reconciler) reconcileBothPresent(b *model.SyncNode, loc *localItem, rem *remoteItem) error {
	lChanged, localMD5, err := r.checkLocalChanged(b, loc)
	if err != nil {
		return err
	}
	rChanged := remoteChanged(b, &rem.File)
	formatChanged := rem.IsWorkspace && rem.ExportedFormat != b.ExportedFormat
	remoteRenamed := rem.RelPath != b.LocalRelPath

	switch {
	case !lChanged && !rChanged && !formatChanged:
		if remoteRenamed {
			if err := r.applyLocalRenameForRemote(b, loc, rem); err != nil {
				return err
			}
			return nil
		}
		if loc.MtimeUnix != b.LocalMtimeUnix {
			updated := *b
			updated.LocalMtimeUnix = loc.MtimeUnix
			updated.LastSyncedAt = r.now()
			return r.upsertBaseline(updated)
		}
		return nil

	case !lChanged && (rChanged || formatChanged):
		// Regular file whose only change was a remote rename/move (same MD5 content).
		if remoteRenamed && !formatChanged && !rem.IsWorkspace &&
			rem.File.MD5Checksum != "" && rem.File.MD5Checksum == b.RemoteMD5 {
			return r.applyLocalRenameForRemote(b, loc, rem)
		}

		if err := r.pullRemoteFile(rem); err != nil {
			return err
		}
		if remoteRenamed || formatChanged {
			if rem.RelPath != b.LocalRelPath {
				r.suppress(b.LocalRelPath)
				_ = os.Remove(r.absPath(b.LocalRelPath))
			}
		}
		return nil

	case lChanged && !rChanged:
		if !b.IsWorkspace {
			return r.updateRegularRemote(b, loc, localMD5)
		}

		// Google Workspace file edited locally while unchanged remotely.
		if r.cfg.WorkspaceMode == model.WorkspaceShortcut || b.ExportedFormat == "desktop" {
			if formatChanged {
				if err := r.pullRemoteFile(rem); err != nil {
					return err
				}
				if rem.RelPath != b.LocalRelPath {
					r.suppress(b.LocalRelPath)
					_ = os.Remove(r.absPath(b.LocalRelPath))
				}
			}
			return nil
		}

		spec, hasSpec := drive.ResolveExportSpec(rem.File.MimeType, r.cfg.ExportFormat)
		if r.cfg.WorkspaceMode == model.WorkspaceBidirectional && hasSpec && spec.SupportsBidirectional && !formatChanged {
			r.reportProgress(loc.RelPath)
			f, err := os.Open(loc.AbsPath)
			if err != nil {
				return fmt.Errorf("syncer: open workspace file %q for upload: %w", loc.RelPath, err)
			}
			updated, upErr := r.client.UpdateFileContent(r.ctx, b.DriveID, spec.ExportMime, f, loc.Size)
			_ = f.Close()
			if upErr != nil {
				return fmt.Errorf("syncer: update workspace file %q: %w", loc.RelPath, upErr)
			}

			node := *b
			node.LocalMD5 = localMD5
			node.LocalSize = loc.Size
			node.LocalMtimeUnix = loc.MtimeUnix
			node.RemoteMtime = updated.ModifiedTime
			node.RemoteVersion = updated.Version
			node.LastSyncedAt = r.now()
			if err := r.upsertBaseline(node); err != nil {
				return err
			}
			r.recordActivity("upload", loc.RelPath, "Alteração enviada ao Google Workspace")
			return nil
		}

		// Download-only mode or non-bidirectional format (PDF, Drawing, etc.):
		// NEVER overwrite Drive and NEVER lose the user's local edit!
		savedAbs := fsutil.ConflictPath(loc.AbsPath, "edição local", r.now())
		savedRel := r.relPath(savedAbs)
		r.suppress(loc.RelPath)
		r.suppress(savedRel)
		if err := os.Rename(loc.AbsPath, savedAbs); err != nil {
			return fmt.Errorf("syncer: preserve local workspace edit %q -> %q: %w", loc.RelPath, savedRel, err)
		}
		if err := r.pullRemoteFile(rem); err != nil {
			return err
		}
		r.recordActivity("warning", loc.RelPath,
			fmt.Sprintf("Arquivo do Google Workspace em modo somente leitura: edição local preservada em %q", filepath.Base(savedAbs)))
		return nil

	default:
		// Both changed (lChanged && rChanged).
		if !b.IsWorkspace && rem.File.MD5Checksum != "" && localMD5 == rem.File.MD5Checksum {
			if remoteRenamed {
				return r.applyLocalRenameForRemote(b, loc, rem)
			}
			node := *b
			node.LocalMD5 = localMD5
			node.LocalSize = loc.Size
			node.LocalMtimeUnix = loc.MtimeUnix
			node.RemoteMD5 = rem.File.MD5Checksum
			node.RemoteMtime = rem.File.ModifiedTime
			node.RemoteVersion = rem.File.Version
			node.LastSyncedAt = r.now()
			return r.upsertBaseline(node)
		}

		return r.resolveConflict(loc, rem)
	}
}

func (r *reconciler) applyLocalRenameForRemote(b *model.SyncNode, loc *localItem, rem *remoteItem) error {
	dstAbs := r.absPath(rem.RelPath)
	if err := r.ensureLocalDir(parentRel(rem.RelPath)); err != nil {
		return err
	}
	r.suppress(b.LocalRelPath)
	r.suppress(rem.RelPath)
	if err := os.Rename(loc.AbsPath, dstAbs); err != nil {
		return fmt.Errorf("syncer: rename local file %q -> %q: %w", b.LocalRelPath, rem.RelPath, err)
	}
	mtime := loc.MtimeUnix
	if st, err := os.Stat(dstAbs); err == nil {
		mtime = st.ModTime().UnixNano()
	}
	node := *b
	node.LocalRelPath = rem.RelPath
	node.ParentDriveID = rem.ParentDriveID
	node.Name = rem.File.Name
	node.LocalMtimeUnix = mtime
	node.RemoteMtime = rem.File.ModifiedTime
	node.RemoteVersion = rem.File.Version
	node.LastSyncedAt = r.now()
	return r.upsertBaseline(node)
}

func (r *reconciler) updateRegularRemote(b *model.SyncNode, loc *localItem, localMD5 string) error {
	r.reportProgress(loc.RelPath)
	f, err := os.Open(loc.AbsPath)
	if err != nil {
		return fmt.Errorf("syncer: open %q for upload: %w", loc.RelPath, err)
	}
	contentMime := b.MimeType
	if contentMime == "" || contentMime == "application/octet-stream" {
		contentMime = detectContentMime(loc.RelPath)
	}
	updated, upErr := r.client.UpdateFileContent(r.ctx, b.DriveID, contentMime, f, loc.Size)
	_ = f.Close()
	if upErr != nil {
		return fmt.Errorf("syncer: update remote file %q: %w", loc.RelPath, upErr)
	}

	node := *b
	node.LocalMD5 = localMD5
	node.LocalSize = loc.Size
	node.LocalMtimeUnix = loc.MtimeUnix
	node.RemoteMD5 = updated.MD5Checksum
	if node.RemoteMD5 == "" {
		node.RemoteMD5 = localMD5
	}
	node.RemoteMtime = updated.ModifiedTime
	node.RemoteVersion = updated.Version
	node.LastSyncedAt = r.now()
	if err := r.upsertBaseline(node); err != nil {
		return err
	}
	r.recordActivity("upload", loc.RelPath, "Enviado para o Google Drive")
	return nil
}

func (r *reconciler) resolveConflict(loc *localItem, rem *remoteItem) error {
	now := r.now()
	conflictAbs := fsutil.ConflictPath(loc.AbsPath, "conflito", now)
	conflictRel := r.relPath(conflictAbs)

	r.suppress(loc.RelPath)
	r.suppress(rem.RelPath)
	r.suppress(conflictRel)

	if err := os.Rename(loc.AbsPath, conflictAbs); err != nil {
		return fmt.Errorf("syncer: move conflicted local file %q -> %q: %w", loc.RelPath, conflictRel, err)
	}

	// Pull the remote version into the canonical path and update baseline for rem.File.ID.
	if err := r.pullRemoteFile(rem); err != nil {
		return err
	}

	// Upload the preserved local conflict copy as a new file in the same Drive folder.
	st, err := os.Stat(conflictAbs)
	if err != nil {
		return fmt.Errorf("syncer: stat conflict file %q: %w", conflictRel, err)
	}
	conflictLocal := &localItem{
		RelPath:   conflictRel,
		AbsPath:   conflictAbs,
		Size:      st.Size(),
		MtimeUnix: st.ModTime().UnixNano(),
	}
	parentID := rem.ParentDriveID
	if parentID == "" {
		parentID = r.pathToFolderID[parentRel(conflictRel)]
	}
	if parentID != "" {
		if err := r.uploadNewLocalFileQuiet(conflictLocal, parentID); err != nil {
			return err
		}
	}

	r.recordActivity("conflict", rem.RelPath,
		fmt.Sprintf("Conflito detectado: versão local salva como %q e enviada ao Drive", filepath.Base(conflictAbs)))
	return nil
}

func (r *reconciler) pullRemoteFile(rem *remoteItem) error {
	r.reportProgress(rem.RelPath)

	abs := r.absPath(rem.RelPath)
	if err := r.ensureLocalDir(parentRel(rem.RelPath)); err != nil {
		return err
	}
	r.suppress(rem.RelPath)

	var (
		localMD5 string
		size     int64
		action   string
		detail   string
		err      error
	)

	if rem.IsWorkspace {
		if r.cfg.WorkspaceMode == model.WorkspaceShortcut || rem.ExportedFormat == "desktop" {
			webURL := rem.File.WebViewLink
			if webURL == "" {
				if fresh, gErr := r.client.GetFile(r.ctx, rem.File.ID); gErr == nil && fresh != nil {
					webURL = fresh.WebViewLink
					rem.File = *fresh
				}
			}
			content := drive.FormatDesktopShortcut(rem.File.Name, webURL)
			localMD5, size, err = fsutil.WriteFileAtomic(abs, bytes.NewReader(content), 0o644)
			action = "export"
			detail = "Atalho .desktop criado"
		} else {
			spec, ok := drive.ResolveExportSpec(rem.File.MimeType, r.cfg.ExportFormat)
			if !ok {
				webURL := rem.File.WebViewLink
				if webURL == "" {
					if fresh, gErr := r.client.GetFile(r.ctx, rem.File.ID); gErr == nil && fresh != nil {
						webURL = fresh.WebViewLink
						rem.File = *fresh
					}
				}
				content := drive.FormatDesktopShortcut(rem.File.Name, webURL)
				localMD5, size, err = fsutil.WriteFileAtomic(abs, bytes.NewReader(content), 0o644)
				rem.ExportedFormat = "desktop"
				action = "export"
				detail = "Atalho .desktop criado"
			} else {
				localMD5, size, err = writeStreamAtomic(abs, 0o644, func(w io.Writer) error {
					return r.client.ExportFile(r.ctx, rem.File.ID, spec.ExportMime, w)
				})
				action = "export"
				detail = fmt.Sprintf("Exportado como .%s", rem.ExportedFormat)
			}
		}
	} else {
		localMD5, size, err = writeStreamAtomic(abs, 0o644, func(w io.Writer) error {
			return r.client.DownloadFile(r.ctx, rem.File.ID, w)
		})
		action = "download"
		detail = "Baixado do Google Drive"
	}
	if err != nil {
		return fmt.Errorf("syncer: pull remote file %q (%s): %w", rem.RelPath, rem.File.ID, err)
	}

	var mtimeUnix int64
	if st, statErr := os.Stat(abs); statErr == nil {
		mtimeUnix = st.ModTime().UnixNano()
	}

	node := model.SyncNode{
		DriveID:        rem.File.ID,
		ParentDriveID:  rem.ParentDriveID,
		LocalRelPath:   rem.RelPath,
		Name:           rem.File.Name,
		MimeType:       rem.File.MimeType,
		IsFolder:       false,
		IsWorkspace:    rem.IsWorkspace,
		ExportedFormat: rem.ExportedFormat,
		RemoteMD5:      rem.File.MD5Checksum,
		LocalMD5:       localMD5,
		LocalSize:      size,
		LocalMtimeUnix: mtimeUnix,
		RemoteMtime:    rem.File.ModifiedTime,
		RemoteVersion:  rem.File.Version,
		LastSyncedAt:   r.now(),
	}
	if err := r.upsertBaseline(node); err != nil {
		return err
	}
	r.recordActivity(action, rem.RelPath, detail)
	return nil
}

func (r *reconciler) uploadNewLocalFile(loc *localItem, parentID string) error {
	if err := r.uploadNewLocalFileQuiet(loc, parentID); err != nil {
		return err
	}
	r.recordActivity("upload", loc.RelPath, "Enviado para o Google Drive")
	return nil
}

func (r *reconciler) uploadNewLocalFileQuiet(loc *localItem, parentID string) error {
	r.reportProgress(loc.RelPath)

	localMD5, size, err := fsutil.HashFileMD5(loc.AbsPath)
	if err != nil {
		return err
	}

	f, err := os.Open(loc.AbsPath)
	if err != nil {
		return fmt.Errorf("syncer: open %q for upload: %w", loc.RelPath, err)
	}
	contentMime := detectContentMime(loc.RelPath)
	created, upErr := r.client.UploadNewFile(r.ctx, filepath.Base(loc.RelPath), parentID, contentMime, "", f, size)
	_ = f.Close()
	if upErr != nil {
		return fmt.Errorf("syncer: upload new file %q: %w", loc.RelPath, upErr)
	}

	node := model.SyncNode{
		DriveID:        created.ID,
		ParentDriveID:  parentID,
		LocalRelPath:   loc.RelPath,
		Name:           created.Name,
		MimeType:       created.MimeType,
		IsFolder:       false,
		IsWorkspace:    drive.IsWorkspaceMime(created.MimeType),
		RemoteMD5:      created.MD5Checksum,
		LocalMD5:       localMD5,
		LocalSize:      size,
		LocalMtimeUnix: loc.MtimeUnix,
		RemoteMtime:    created.ModifiedTime,
		RemoteVersion:  created.Version,
		LastSyncedAt:   r.now(),
	}
	if node.RemoteMD5 == "" {
		node.RemoteMD5 = localMD5
	}
	return r.upsertBaseline(node)
}

// --- Change detection & subtree helpers ---

func (r *reconciler) checkLocalChanged(b *model.SyncNode, loc *localItem) (changed bool, localMD5 string, err error) {
	if b == nil || loc == nil {
		return false, "", nil
	}

	// Fast path: skip hashing only if size & mtime match AND the file wasn't synced within the racy mtime window.
	if loc.Size == b.LocalSize && loc.MtimeUnix == b.LocalMtimeUnix &&
		b.LocalMD5 != "" && !b.LastSyncedAt.IsZero() && r.now().Sub(b.LastSyncedAt) >= racyLocalWindow {
		return false, b.LocalMD5, nil
	}

	md5Hex, _, err := fsutil.HashFileMD5(loc.AbsPath)
	if err != nil {
		return false, "", err
	}
	return md5Hex != b.LocalMD5, md5Hex, nil
}

func remoteChanged(b *model.SyncNode, rem *drive.RemoteFile) bool {
	if b == nil || rem == nil {
		return false
	}
	if b.IsWorkspace || drive.IsWorkspaceMime(rem.MimeType) {
		return rem.Version > b.RemoteVersion || !rem.ModifiedTime.UTC().Equal(b.RemoteMtime.UTC())
	}
	return rem.MD5Checksum != b.RemoteMD5 ||
		rem.Version > b.RemoteVersion ||
		!rem.ModifiedTime.UTC().Equal(b.RemoteMtime.UTC())
}

func (r *reconciler) remoteSubtreeChanged(folderBase *model.SyncNode, folderRemote *remoteItem) bool {
	if folderRemote.File.Version > folderBase.RemoteVersion ||
		!folderRemote.File.ModifiedTime.UTC().Equal(folderBase.RemoteMtime.UTC()) {
		return true
	}
	prefix := folderBase.LocalRelPath
	for _, item := range r.remote.filesByID {
		if !isUnderPrefix(item.RelPath, prefix) {
			continue
		}
		b, ok := r.baseByID[item.File.ID]
		if !ok {
			return true // New remote file inside deleted local folder.
		}
		if remoteChanged(b, &item.File) || item.RelPath != b.LocalRelPath {
			return true
		}
	}
	for _, item := range r.remote.foldersByID {
		if item.File.ID == folderBase.DriveID || !isUnderPrefix(item.RelPath, prefix) {
			continue
		}
		if _, ok := r.baseByID[item.File.ID]; !ok {
			return true // New remote subfolder inside deleted local folder.
		}
	}
	return false
}

func (r *reconciler) localSubtreeHasChanges(prefix string) (bool, error) {
	for rel, loc := range r.localFiles {
		if !isUnderPrefix(rel, prefix) {
			continue
		}
		b, ok := r.baseByPath[rel]
		if !ok {
			return true, nil // Brand-new local file inside remotely deleted folder.
		}
		if b.IsWorkspace && r.cfg.WorkspaceMode == model.WorkspaceIgnore {
			return true, nil // Preserve ignored Workspace files.
		}
		changed, _, err := r.checkLocalChanged(b, loc)
		if err != nil {
			return false, err
		}
		if changed {
			return true, nil
		}
	}
	for rel := range r.localDirs {
		if rel == prefix || !isUnderPrefix(rel, prefix) {
			continue
		}
		if _, ok := r.baseByPath[rel]; !ok {
			return true, nil // Brand-new local subfolder.
		}
	}
	return false, nil
}

func (r *reconciler) markSubtreeHandled(prefix string) {
	for id, b := range r.baseByID {
		if isUnderPrefix(b.LocalRelPath, prefix) {
			r.handledDriveIDs[id] = true
			r.handledLocalPaths[b.LocalRelPath] = true
		}
	}
	for id, item := range r.remote.filesByID {
		if isUnderPrefix(item.RelPath, prefix) {
			r.handledDriveIDs[id] = true
			r.handledLocalPaths[item.RelPath] = true
		}
	}
	for id, item := range r.remote.foldersByID {
		if isUnderPrefix(item.RelPath, prefix) {
			r.handledDriveIDs[id] = true
			r.handledLocalPaths[item.RelPath] = true
		}
	}
	for rel := range r.localFiles {
		if isUnderPrefix(rel, prefix) {
			r.handledLocalPaths[rel] = true
		}
	}
	for rel := range r.localDirs {
		if isUnderPrefix(rel, prefix) {
			r.handledLocalPaths[rel] = true
		}
	}
}

func (r *reconciler) suppressSubtree(prefix string) {
	r.suppress(prefix)
	for rel := range r.localFiles {
		if isUnderPrefix(rel, prefix) {
			r.suppress(rel)
		}
	}
	for rel := range r.localDirs {
		if isUnderPrefix(rel, prefix) {
			r.suppress(rel)
		}
	}
}

func (r *reconciler) remapLocalPrefix(oldPrefix, newPrefix string) {
	remap := func(m map[string]*localItem) {
		var moved []*localItem
		for rel, item := range m {
			if isUnderPrefix(rel, oldPrefix) {
				delete(m, rel)
				suffix := strings.TrimPrefix(rel, oldPrefix)
				newRel := newPrefix + suffix
				item.RelPath = newRel
				item.AbsPath = r.absPath(newRel)
				moved = append(moved, item)
			}
		}
		for _, item := range moved {
			m[item.RelPath] = item
		}
	}
	remap(r.localDirs)
	remap(r.localFiles)
}

func (r *reconciler) remapBaselinePrefix(oldPrefix, newPrefix string) error {
	var toUpdate []*model.SyncNode
	for _, b := range r.baseByID {
		if isUnderPrefix(b.LocalRelPath, oldPrefix) {
			toUpdate = append(toUpdate, b)
		}
	}
	for _, b := range toUpdate {
		delete(r.baseByPath, b.LocalRelPath)
		suffix := strings.TrimPrefix(b.LocalRelPath, oldPrefix)
		b.LocalRelPath = newPrefix + suffix
		if err := r.upsertBaseline(*b); err != nil {
			return err
		}
	}
	return nil
}

func (r *reconciler) upsertBaseline(node model.SyncNode) error {
	if node.LocalRelPath != "" {
		if existing, err := r.store.GetNodeByPath(r.ctx, node.LocalRelPath); err == nil && existing != nil && existing.DriveID != node.DriveID {
			if err := r.store.DeleteNodeByDriveID(r.ctx, existing.DriveID); err != nil {
				return err
			}
		}
	}
	if err := r.store.UpsertNode(r.ctx, node); err != nil {
		return err
	}
	if old, ok := r.baseByID[node.DriveID]; ok && old.LocalRelPath != "" && old.LocalRelPath != node.LocalRelPath {
		if cur, exists := r.baseByPath[old.LocalRelPath]; exists && cur.DriveID == node.DriveID {
			delete(r.baseByPath, old.LocalRelPath)
		}
	}
	copyNode := node
	r.baseByID[copyNode.DriveID] = &copyNode
	if copyNode.LocalRelPath != "" {
		r.baseByPath[copyNode.LocalRelPath] = &copyNode
	}
	return nil
}

// --- Streaming & MIME helpers ---

func writeStreamAtomic(absPath string, perm os.FileMode, streamFn func(w io.Writer) error) (md5Hex string, size int64, err error) {
	pr, pw := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		sErr := streamFn(pw)
		_ = pw.CloseWithError(sErr)
		errCh <- sErr
	}()

	md5Hex, size, writeErr := fsutil.WriteFileAtomic(absPath, pr, perm)
	_ = pr.Close()
	streamErr := <-errCh

	if streamErr != nil {
		return "", 0, streamErr
	}
	if writeErr != nil {
		return "", 0, writeErr
	}
	return md5Hex, size, nil
}

func detectContentMime(relPath string) string {
	ext := strings.ToLower(filepath.Ext(relPath))
	switch ext {
	case ".odt":
		return "application/vnd.oasis.opendocument.text"
	case ".ods":
		return "application/vnd.oasis.opendocument.spreadsheet"
	case ".odp":
		return "application/vnd.oasis.opendocument.presentation"
	case ".docx":
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case ".xlsx":
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	case ".pptx":
		return "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	case ".pdf":
		return "application/pdf"
	case ".txt":
		return "text/plain"
	case ".md":
		return "text/markdown"
	case ".json":
		return "application/json"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	}
	if mt := mime.TypeByExtension(ext); mt != "" {
		if base, _, ok := strings.Cut(mt, ";"); ok {
			return strings.TrimSpace(base)
		}
		return mt
	}
	return "application/octet-stream"
}

func inAnyScope(relPath string, scopes []syncScope) bool {
	for _, s := range scopes {
		if isUnderPrefix(relPath, s.LocalSubdir) {
			return true
		}
	}
	return false
}

func slicesContain(list []string, val string) bool {
	for _, s := range list {
		if s == val {
			return true
		}
	}
	return false
}
