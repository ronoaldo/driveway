package syncer

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ronoaldo/driveway/internal/config"
	"github.com/ronoaldo/driveway/internal/drive"
	"github.com/ronoaldo/driveway/internal/fsutil"
	"github.com/ronoaldo/driveway/internal/model"
	"github.com/ronoaldo/driveway/internal/netcheck"
	"github.com/ronoaldo/driveway/internal/store"
)

const (
	racyLocalWindow          = 2 * time.Second
	remoteWalkConcurrency    = 8
	batchParentChunkSize     = 15
	bulkListFolderThreshold  = 1500
	scanProgressEmitInterval = 200 * time.Millisecond
	kvLastBulkItemCount      = "last_bulk_item_count"
)

type itemError struct {
	Key              string
	RelPath          string
	Err              error
	TransientNetwork bool
}

type reconcileResult struct {
	ItemErrors      []itemError
	SucceededKeys   []string
	RemoteItemCount int
	LocalItemCount  int
	UpdatedScopes   []syncScope
}

type reconcileParams struct {
	Client        drive.Client
	Store         *store.Store
	Config        model.Config
	AccountEmail  string
	Scopes        []syncScope
	DataDir       string
	TrashDataHome string
	Changes       []drive.Change
	FullScan      bool
	SkipKeys      map[string]bool
	Now           func() time.Time
	Suppress      func(relPath string)
	OnActivity    func(model.ActivityEntry)
	OnProgress    func(currentFile string, done, total int)
	DiskSpaceFn   func(dir string) (int64, error)
}

// InsufficientDiskSpaceError is returned before downloading when the estimated
// download size exceeds the available space on the destination filesystem.
type InsufficientDiskSpaceError struct {
	Estimated int64
	Available int64
}

func (e *InsufficientDiskSpaceError) Error() string {
	return fmt.Sprintf("espaço em disco insuficiente para sincronizar: estimado %s, disponível %s", formatBytesIEC(e.Estimated), formatBytesIEC(e.Available))
}

func formatBytesIEC(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	suffixes := []string{"KiB", "MiB", "GiB", "TiB", "PiB"}
	if exp >= len(suffixes) {
		exp = len(suffixes) - 1
	}
	return fmt.Sprintf("%.1f %s", float64(b)/float64(div), suffixes[exp])
}

func availableDiskBytes(dir string) (int64, error) {
	cur := filepath.Clean(dir)
	for {
		var stat syscall.Statfs_t
		if err := syscall.Statfs(cur, &stat); err == nil {
			return int64(stat.Bavail) * int64(stat.Bsize), nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return 0, os.ErrNotExist
		}
		cur = parent
	}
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
	foldersByID     map[string]*remoteItem
	filesByID       map[string]*remoteItem
	byPath          map[string]*remoteItem
	scopeRootIDs    map[string]bool
	trashedScopeIDs map[string]bool
}

type localItem struct {
	RelPath   string
	AbsPath   string
	IsDir     bool
	Size      int64
	MtimeUnix int64
}

type reconciler struct {
	ctx          context.Context
	client       drive.Client
	store        *store.Store
	cfg          model.Config
	accountEmail string
	scopes       []syncScope
	dataDir      string
	trashHome    string
	nowFn        func() time.Time
	suppressFn   func(relPath string)
	activityFn   func(model.ActivityEntry)
	progressFn   func(currentFile string, done, total int)
	diskSpaceFn  func(dir string) (int64, error)

	matcher *config.IgnoreMatcher

	baseByID   map[string]*model.SyncNode
	baseByPath map[string]*model.SyncNode

	remote     *remoteTree
	localDirs  map[string]*localItem
	localFiles map[string]*localItem
	probeDirs  map[string]*localItem
	probeFiles map[string]*localItem

	pathToFolderID    map[string]string
	handledDriveIDs   map[string]bool
	handledLocalPaths map[string]bool
	claimedRelPaths   map[string]string
	stagedLocal       map[string]*localItem

	skipKeys          map[string]bool
	importAllowedDirs map[string]bool
	itemErrors        []itemError
	succeededKeys     map[string]bool
	scopesModified    bool

	progressDone  int
	progressTotal int
}

func reconcile(ctx context.Context, params reconcileParams) error {
	_, err := reconcileWithResult(ctx, params)
	return err
}

func reconcileWithResult(ctx context.Context, params reconcileParams) (reconcileResult, error) {
	if params.Client == nil {
		return reconcileResult{}, ErrUnauthenticated
	}
	if params.Store == nil {
		return reconcileResult{}, errors.New("syncer: store must not be nil")
	}
	if strings.TrimSpace(params.Config.LocalRoot) == "" {
		return reconcileResult{}, errors.New("syncer: local_root must not be empty")
	}
	if len(params.Scopes) == 0 {
		return reconcileResult{}, nil
	}

	nowFn := params.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	if err := os.MkdirAll(params.Config.LocalRoot, 0o755); err != nil {
		return reconcileResult{}, fmt.Errorf("syncer: create local root %q: %w", params.Config.LocalRoot, err)
	}

	ignorePath := filepath.Join(params.Config.LocalRoot, ".drivewayignore")
	matcher, err := config.NewIgnoreMatcher(params.Config.IgnorePatterns, ignorePath)
	if err != nil {
		return reconcileResult{}, fmt.Errorf("syncer: load ignore rules: %w", err)
	}

	allNodes, err := params.Store.ListAllNodes(ctx)
	if err != nil {
		return reconcileResult{}, fmt.Errorf("syncer: load baseline nodes: %w", err)
	}

	baseByID := make(map[string]*model.SyncNode, len(allNodes))
	baseByPath := make(map[string]*model.SyncNode, len(allNodes))
	for i := range allNodes {
		n := allNodes[i]
		if !nodeInAnyScope(n, params.Scopes) {
			continue
		}
		nodeCopy := n
		baseByID[nodeCopy.DriveID] = &nodeCopy
		if nodeCopy.LocalRelPath != "" {
			baseByPath[nodeCopy.LocalRelPath] = &nodeCopy
		}
	}

	diskSpaceFn := params.DiskSpaceFn
	if diskSpaceFn == nil {
		diskSpaceFn = availableDiskBytes
	}
	r := &reconciler{
		ctx:               ctx,
		client:            params.Client,
		store:             params.Store,
		cfg:               params.Config,
		accountEmail:      params.AccountEmail,
		scopes:            params.Scopes,
		dataDir:           params.DataDir,
		trashHome:         params.TrashDataHome,
		nowFn:             nowFn,
		suppressFn:        params.Suppress,
		activityFn:        params.OnActivity,
		progressFn:        params.OnProgress,
		diskSpaceFn:       diskSpaceFn,
		matcher:           matcher,
		baseByID:          baseByID,
		baseByPath:        baseByPath,
		pathToFolderID:    make(map[string]string),
		handledDriveIDs:   make(map[string]bool),
		handledLocalPaths: make(map[string]bool),
		claimedRelPaths:   make(map[string]string),
		stagedLocal:       make(map[string]*localItem),
		skipKeys:          params.SkipKeys,
		succeededKeys:     make(map[string]bool),
	}

	tree, err := r.buildRemoteTree(params.Changes, params.FullScan)
	if err != nil {
		return reconcileResult{}, err
	}
	r.remote = tree

	localDirs, localFiles, err := r.scanLocal()
	if err != nil {
		return reconcileResult{}, err
	}
	r.localDirs = localDirs
	r.localFiles = localFiles

	if err := r.ensureRemotelyTrashedScopes(); err != nil {
		return reconcileResult{}, err
	}
	if err := r.reconcileRemoteScopeRenames(); err != nil {
		return reconcileResult{}, err
	}
	r.seedScopePathToFolderID()
	if err := r.reconcileLocalFolderRenames(); err != nil {
		return reconcileResult{}, err
	}
	if err := r.ensureScopeRoots(); err != nil {
		return reconcileResult{}, err
	}
	if err := r.reconcileShallowLocalSubfolders(); err != nil {
		return reconcileResult{}, err
	}
	if err := r.reconcileFolders(); err != nil {
		return reconcileResult{}, err
	}
	if err := r.reconcileFiles(); err != nil {
		return reconcileResult{}, err
	}

	succeeded := make([]string, 0, len(r.succeededKeys))
	for k := range r.succeededKeys {
		succeeded = append(succeeded, k)
	}
	var updatedScopes []syncScope
	if r.scopesModified {
		updatedScopes = deduplicateScopes(r.scopes)
	}
	return reconcileResult{
		ItemErrors:      r.itemErrors,
		SucceededKeys:   succeeded,
		RemoteItemCount: len(r.remote.filesByID) + len(r.remote.foldersByID),
		LocalItemCount:  len(r.localFiles),
		UpdatedScopes:   updatedScopes,
	}, nil
}

func (r *reconciler) recordItemError(key, relPath string, err error) {
	if err == nil {
		return
	}
	transient := netcheck.IsTransientNetworkError(err)
	r.itemErrors = append(r.itemErrors, itemError{
		Key:              key,
		RelPath:          relPath,
		Err:              err,
		TransientNetwork: transient,
	})
	if !transient {
		r.recordActivity("error", relPath, err.Error())
	}
}

func (r *reconciler) markSucceeded(key string) {
	if key != "" && r.succeededKeys != nil {
		r.succeededKeys[key] = true
	}
}

func (r *reconciler) now() time.Time {
	return r.nowFn().UTC()
}

func (r *reconciler) safeAbsPath(relPath string) (string, error) {
	return safeAbsPath(r.cfg.LocalRoot, relPath)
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
		Timestamp:    r.now(),
		AccountEmail: r.accountEmail,
		Action:       action,
		Path:         relPath,
		Detail:       detail,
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
	abs, err := r.safeAbsPath(relPath)
	if err != nil {
		return err
	}
	r.suppressDirChain(relPath)

	cur := filepath.Clean(r.cfg.LocalRoot)
	if err := os.MkdirAll(cur, 0o755); err != nil {
		return fmt.Errorf("syncer: create local root %q: %w", cur, err)
	}
	for _, seg := range strings.Split(filepath.ToSlash(relPath), "/") {
		cur = filepath.Join(cur, seg)
		info, statErr := os.Lstat(cur)
		if errors.Is(statErr, os.ErrNotExist) {
			if mkErr := os.Mkdir(cur, 0o755); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				return fmt.Errorf("syncer: create local dir %q: %w", relPath, mkErr)
			}
			continue
		}
		if statErr != nil {
			return fmt.Errorf("syncer: stat local dir %q: %w", relPath, statErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("syncer: refusing symlink directory %q", cur)
		}
		if !info.IsDir() {
			return fmt.Errorf("syncer: path component %q is not a directory", cur)
		}
	}
	if info, err := os.Lstat(abs); err == nil {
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
		foldersByID:     make(map[string]*remoteItem),
		filesByID:       make(map[string]*remoteItem),
		byPath:          make(map[string]*remoteItem),
		scopeRootIDs:    make(map[string]bool, len(r.scopes)),
		trashedScopeIDs: make(map[string]bool),
	}

	if fullScan {
		visited := make(map[string]bool)
		queue := make([]remoteWalkTask, 0, len(r.scopes))
		for _, scope := range r.scopes {
			tree.scopeRootIDs[scope.DriveID] = true
			if scope.RemotelyTrashed {
				tree.trashedScopeIDs[scope.DriveID] = true
			}
		}
		if err := r.markScopesWithTrashedAncestors(tree); err != nil {
			return nil, err
		}
		for _, scope := range r.scopes {
			if tree.trashedScopeIDs[scope.DriveID] {
				continue
			}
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
			queue = append(queue, remoteWalkTask{
				folderID:       scope.DriveID,
				parentPath:     scope.LocalSubdir,
				recursive:      scope.Recursive,
				isNonRootScope: !scope.IsRoot,
				isShared:       scope.IsShared,
			})
		}
		allowBulk := r.importAllowedDirs == nil
		if err := r.walkRemoteFoldersBFS(queue, 0, allowBulk, true, visited, tree); err != nil {
			return nil, err
		}
		return tree, nil
	}

	return r.buildIncrementalRemoteTree(changes, tree)
}

type remoteWalkTask struct {
	folderID       string
	parentPath     string
	recursive      bool
	isNonRootScope bool
	isShared       bool
}

type remoteWalkResult struct {
	children []drive.RemoteFile
	trashed  bool
	err      error
}

func scanProgressLabel(parentPath string) string {
	if parentPath == "" {
		return "Verificando pastas no Drive…"
	}
	return "Verificando pasta: " + parentPath
}

func (r *reconciler) walkRemoteFoldersBFS(queue []remoteWalkTask, startDepth int, allowBulk, allowBatch bool, visited map[string]bool, tree *remoteTree) error {
	scannedFolders := 0
	totalQueued := len(queue)
	if r.progressFn != nil && totalQueued > 0 {
		r.progressFn(scanProgressLabel(queue[0].parentPath), 0, totalQueued)
	}

	remoteShortcutLookup := func(child drive.RemoteFile) (string, *drive.RemoteFile, bool, error) {
		return resolveFolderShortcut(r.ctx, r.client, child, visited)
	}

	for depth := startDepth; len(queue) > 0; depth++ {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		if depth >= maxHierarchyDepth {
			return fmt.Errorf("syncer: remote folder hierarchy exceeded max depth (%d) at %q", maxHierarchyDepth, queue[0].parentPath)
		}

		if allowBulk {
			if bl, ok := r.client.(drive.BulkLister); ok && (r.cfg.SyncAllMyDrive || len(queue) >= bulkListFolderThreshold) {
				var bulkQueue, sharedQueue []remoteWalkTask
				for _, task := range queue {
					if task.isShared {
						sharedQueue = append(sharedQueue, task)
					} else {
						bulkQueue = append(bulkQueue, task)
					}
				}
				if len(bulkQueue) > 0 && (r.cfg.SyncAllMyDrive || len(bulkQueue) >= bulkListFolderThreshold) {
					if err := r.walkRemoteFromBulkList(bl, bulkQueue, depth, visited, tree, scannedFolders, totalQueued); err != nil {
						return err
					}
					if len(sharedQueue) > 0 {
						// Walk shared scopes explicitly via 'id' in parents rather than
						// relying on global ListAllFiles (which may omit shared items).
						return r.walkRemoteFoldersBFS(sharedQueue, depth, false, allowBatch, visited, tree)
					}
					return nil
				}
				// Only shared scopes remain in queue: stay on explicit BFS.
				allowBulk = false
			}
		}

		results, err := r.fetchRemoteLevel(queue, allowBatch, &scannedFolders, totalQueued)
		if err != nil {
			return err
		}

		var nextQueue []remoteWalkTask
		for i, task := range queue {
			if results[i].trashed {
				tree.trashedScopeIDs[task.folderID] = true
				delete(tree.foldersByID, task.folderID)
				if task.parentPath != "" {
					delete(tree.byPath, task.parentPath)
				}
				continue
			}
			subQueue, err := r.processRemoteFolderChildren(task, results[i].children, visited, tree, remoteShortcutLookup)
			if err != nil {
				return err
			}
			nextQueue = append(nextQueue, subQueue...)
		}

		totalQueued += len(nextQueue)
		queue = nextQueue
	}

	return nil
}

func (r *reconciler) walkRemoteFromBulkList(
	bl drive.BulkLister,
	queue []remoteWalkTask,
	startDepth int,
	visited map[string]bool,
	tree *remoteTree,
	scannedFolders int,
	totalQueued int,
) error {
	var prevTotal int
	if r.store != nil {
		if raw, ok, gErr := r.store.GetKV(r.ctx, kvLastBulkItemCount); gErr == nil && ok {
			if parsed, pErr := strconv.Atoi(strings.TrimSpace(raw)); pErr == nil && parsed > 0 {
				prevTotal = parsed
			}
		}
	}

	var lastEmit time.Time
	allFiles, err := bl.ListAllFiles(r.ctx, func(loaded int) {
		if r.progressFn == nil {
			return
		}
		now := time.Now()
		if lastEmit.IsZero() || now.Sub(lastEmit) >= scanProgressEmitInterval {
			lastEmit = now
			total := max(loaded, prevTotal)
			r.progressFn(fmt.Sprintf("Listando Drive (%d itens)…", loaded), loaded, total)
		}
	})
	if err != nil {
		return fmt.Errorf("syncer: list all remote files: %w", err)
	}
	if r.store != nil {
		_ = r.store.SetKV(r.ctx, kvLastBulkItemCount, strconv.Itoa(len(allFiles)))
	}

	fileByID := make(map[string]drive.RemoteFile, len(allFiles))
	childrenByParent := make(map[string][]drive.RemoteFile)
	for _, f := range allFiles {
		fileByID[f.ID] = f
		if f.Trashed {
			continue
		}
		for _, p := range f.Parents {
			childrenByParent[p] = append(childrenByParent[p], f)
		}
	}

	if startDepth == 0 {
		for _, task := range queue {
			if !task.isNonRootScope || task.isShared {
				continue
			}
			if rf, ok := fileByID[task.folderID]; !ok || rf.Trashed {
				tree.trashedScopeIDs[task.folderID] = true
				delete(tree.foldersByID, task.folderID)
				if task.parentPath != "" {
					delete(tree.byPath, task.parentPath)
				}
			}
		}
	}

	memShortcutLookup := func(child drive.RemoteFile) (string, *drive.RemoteFile, bool, error) {
		if child.ShortcutTarget == nil ||
			child.ShortcutTarget.TargetMimeType != drive.FolderMimeType ||
			child.ShortcutTarget.TargetID == "" {
			return "", nil, false, nil
		}
		curID := child.ShortcutTarget.TargetID
		seenChain := map[string]bool{child.ID: true}
		for hop := 0; hop < maxShortcutHops; hop++ {
			if visited[curID] || seenChain[curID] {
				return "", nil, false, nil
			}
			seenChain[curID] = true
			rf, ok := fileByID[curID]
			if !ok {
				return resolveFolderShortcut(r.ctx, r.client, child, visited)
			}
			if rf.Trashed {
				return "", nil, false, nil
			}
			if rf.MimeType == drive.FolderMimeType {
				rfCopy := rf
				return rfCopy.ID, &rfCopy, true, nil
			}
			if rf.MimeType == drive.ShortcutMimeType &&
				rf.ShortcutTarget != nil &&
				rf.ShortcutTarget.TargetMimeType == drive.FolderMimeType &&
				rf.ShortcutTarget.TargetID != "" {
				curID = rf.ShortcutTarget.TargetID
				continue
			}
			return "", nil, false, nil
		}
		return "", nil, false, nil
	}

	for depth := startDepth; len(queue) > 0; depth++ {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		if depth >= maxHierarchyDepth {
			return fmt.Errorf("syncer: remote folder hierarchy exceeded max depth (%d) at %q", maxHierarchyDepth, queue[0].parentPath)
		}

		var nextQueue []remoteWalkTask
		for _, task := range queue {
			if tree.trashedScopeIDs[task.folderID] {
				scannedFolders++
				continue
			}
			subQueue, err := r.processRemoteFolderChildren(task, childrenByParent[task.folderID], visited, tree, memShortcutLookup)
			if err != nil {
				return err
			}
			nextQueue = append(nextQueue, subQueue...)
			scannedFolders++
		}
		totalQueued += len(nextQueue)
		if r.progressFn != nil {
			now := time.Now()
			if lastEmit.IsZero() || now.Sub(lastEmit) >= scanProgressEmitInterval || len(nextQueue) == 0 {
				lastEmit = now
				r.progressFn(scanProgressLabel(queue[len(queue)-1].parentPath), scannedFolders, totalQueued)
			}
		}
		queue = nextQueue
	}

	return nil
}

func (r *reconciler) processRemoteFolderChildren(
	task remoteWalkTask,
	children []drive.RemoteFile,
	visited map[string]bool,
	tree *remoteTree,
	shortcutLookup func(drive.RemoteFile) (string, *drive.RemoteFile, bool, error),
) ([]remoteWalkTask, error) {
	// Deterministic ordering so name disambiguation (if Drive has duplicate names) is stable.
	sorted := slices.Clone(children)
	sort.Slice(sorted, func(a, b int) bool {
		if sorted[a].Name != sorted[b].Name {
			return sorted[a].Name < sorted[b].Name
		}
		return sorted[a].ID < sorted[b].ID
	})

	var nextQueue []remoteWalkTask
	for _, child := range sorted {
		if child.Trashed {
			continue
		}

		switch child.MimeType {
		case drive.FolderMimeType:
			if !task.recursive {
				continue
			}
			if visited[child.ID] {
				continue
			}
			visited[child.ID] = true

			safeName := fsutil.SanitizeFilename(child.Name)
			candidateRel := joinRel(task.parentPath, safeName)
			if r.matcher.Match(candidateRel, true) {
				continue
			}
			rel := r.allocateRemotePath(task.parentPath, safeName, child.ID, tree)
			item := &remoteItem{
				File:          child,
				RelPath:       rel,
				ParentDriveID: task.folderID,
				IsFolder:      true,
			}
			tree.foldersByID[child.ID] = item
			tree.byPath[rel] = item

			if r.shouldDescendImportDir(rel) {
				nextQueue = append(nextQueue, remoteWalkTask{
					folderID:   child.ID,
					parentPath: rel,
					recursive:  task.recursive,
					isShared:   task.isShared,
				})
			}

		case drive.ShortcutMimeType:
			if !task.recursive {
				continue
			}
			safeName := fsutil.SanitizeFilename(child.Name)
			candidateRel := joinRel(task.parentPath, safeName)
			if r.matcher.Match(candidateRel, true) {
				continue
			}
			if !r.shouldDescendImportDir(candidateRel) {
				continue
			}
			targetID, targetFile, ok, err := shortcutLookup(child)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			visited[targetID] = true

			rel := r.allocateRemotePath(task.parentPath, safeName, targetID, tree)
			folderMeta := *targetFile
			folderMeta.Name = child.Name
			folderMeta.Parents = child.Parents
			item := &remoteItem{
				File:          folderMeta,
				RelPath:       rel,
				ParentDriveID: task.folderID,
				IsFolder:      true,
				ShortcutID:    child.ID,
			}
			tree.foldersByID[targetID] = item
			tree.byPath[rel] = item

			if r.shouldDescendImportDir(rel) {
				nextQueue = append(nextQueue, remoteWalkTask{
					folderID:   targetID,
					parentPath: rel,
					recursive:  task.recursive,
					isShared:   task.isShared,
				})
			}

		default:
			r.addRemoteFileToTree(child, task.folderID, task.parentPath, tree)
		}
	}

	return nextQueue, nil
}

func (r *reconciler) shouldDescendImportDir(rel string) bool {
	if r.importAllowedDirs == nil {
		return true
	}
	return r.importAllowedDirs[rel]
}

func (r *reconciler) fetchRemoteLevel(queue []remoteWalkTask, allowBatch bool, scannedFolders *int, totalQueued int) ([]remoteWalkResult, error) {
	if allowBatch && len(queue) >= 2 {
		if bl, ok := r.client.(drive.BatchFolderLister); ok {
			return r.fetchRemoteLevelBatched(bl, queue, scannedFolders, totalQueued)
		}
	}

	results := make([]remoteWalkResult, len(queue))
	levelCtx, cancel := context.WithCancel(r.ctx)
	defer cancel()

	idxCh := make(chan int, len(queue))
	for i := range queue {
		idxCh <- i
	}
	close(idxCh)

	workers := min(remoteWalkConcurrency, len(queue))
	var (
		wg       sync.WaitGroup
		progMu   sync.Mutex
		lastEmit time.Time
	)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range idxCh {
				if levelCtx.Err() != nil {
					return
				}
				task := queue[i]
				children, err := r.client.ListFolderChildren(levelCtx, task.folderID)
				if err != nil {
					if task.isNonRootScope && drive.IsNotFound(err) {
						results[i].trashed = true
						continue
					}
					results[i].err = fmt.Errorf("syncer: list remote folder %q: %w", task.folderID, err)
					cancel()
					return
				}
				results[i].children = children

				if r.progressFn != nil {
					progMu.Lock()
					*scannedFolders++
					done := *scannedFolders
					now := time.Now()
					emit := lastEmit.IsZero() || now.Sub(lastEmit) >= scanProgressEmitInterval || done == totalQueued
					if emit {
						lastEmit = now
					}
					progMu.Unlock()
					if emit {
						r.progressFn(scanProgressLabel(task.parentPath), done, totalQueued)
					}
				}
			}
		}()
	}

	wg.Wait()

	for _, res := range results {
		if res.err != nil {
			return nil, res.err
		}
	}
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

func (r *reconciler) fetchRemoteLevelBatched(bl drive.BatchFolderLister, queue []remoteWalkTask, scannedFolders *int, totalQueued int) ([]remoteWalkResult, error) {
	results := make([]remoteWalkResult, len(queue))
	levelCtx, cancel := context.WithCancel(r.ctx)
	defer cancel()

	type batchChunk struct {
		start int
		end   int
	}
	var chunks []batchChunk
	for start := 0; start < len(queue); start += batchParentChunkSize {
		end := min(start+batchParentChunkSize, len(queue))
		chunks = append(chunks, batchChunk{start: start, end: end})
	}

	chunkCh := make(chan batchChunk, len(chunks))
	for _, ch := range chunks {
		chunkCh <- ch
	}
	close(chunkCh)

	workers := min(remoteWalkConcurrency, len(chunks))
	var (
		wg       sync.WaitGroup
		progMu   sync.Mutex
		lastEmit time.Time
	)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ch := range chunkCh {
				if levelCtx.Err() != nil {
					return
				}
				ids := make([]string, 0, ch.end-ch.start)
				idxByID := make(map[string]int, ch.end-ch.start)
				for i := ch.start; i < ch.end; i++ {
					fid := queue[i].folderID
					ids = append(ids, fid)
					idxByID[fid] = i
				}

				allChildren, err := bl.ListMultiFolderChildren(levelCtx, ids)
				if err != nil {
					results[ch.start].err = fmt.Errorf("syncer: batch list remote folders: %w", err)
					cancel()
					return
				}

				for _, rf := range allChildren {
					for _, pid := range rf.Parents {
						if idx, ok := idxByID[pid]; ok {
							results[idx].children = append(results[idx].children, rf)
						}
					}
				}

				if r.progressFn != nil {
					progMu.Lock()
					*scannedFolders += ch.end - ch.start
					done := *scannedFolders
					now := time.Now()
					emit := lastEmit.IsZero() || now.Sub(lastEmit) >= scanProgressEmitInterval || done == totalQueued
					if emit {
						lastEmit = now
					}
					progMu.Unlock()
					if emit {
						r.progressFn(scanProgressLabel(queue[ch.end-1].parentPath), done, totalQueued)
					}
				}
			}
		}()
	}

	wg.Wait()

	for _, res := range results {
		if res.err != nil {
			return nil, res.err
		}
	}
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

func (r *reconciler) buildIncrementalRemoteTree(changes []drive.Change, tree *remoteTree) (*remoteTree, error) {
	rawByID := make(map[string]*rawRemoteNode, len(r.baseByID)+len(changes))
	shortcutToTarget := make(map[string]string)

	for _, scope := range r.scopes {
		tree.scopeRootIDs[scope.DriveID] = true
		if scope.RemotelyTrashed {
			tree.trashedScopeIDs[scope.DriveID] = true
			continue
		}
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
	foldersToRefresh := make(map[string]bool)
	hasFolderTrash := false
	folderMetaChanged := func(prevBase *model.SyncNode, rf drive.RemoteFile, isScopeRoot bool) bool {
		if prevBase == nil || !prevBase.IsFolder {
			return false
		}
		if prevBase.RemoteVersion > 0 && rf.Version > prevBase.RemoteVersion {
			return true
		}
		if !isScopeRoot && !rf.ModifiedTime.IsZero() && !prevBase.RemoteMtime.IsZero() &&
			!rf.ModifiedTime.UTC().Equal(prevBase.RemoteMtime.UTC()) {
			return true
		}
		return false
	}
	for _, id := range changeOrder {
		ch := latestChange[id]
		if ch.Removed || ch.File == nil || ch.File.Trashed {
			isPotentialFolderTrash := ch.Removed || ch.File == nil || ch.File.MimeType == "" || ch.File.MimeType == drive.FolderMimeType || ch.File.MimeType == drive.ShortcutMimeType
			if b := r.baseByID[ch.FileID]; b != nil && !b.IsFolder && b.ShortcutTarget == "" {
				isPotentialFolderTrash = false
			}
			if isPotentialFolderTrash {
				hasFolderTrash = true
			}
			if tree.scopeRootIDs[ch.FileID] {
				tree.trashedScopeIDs[ch.FileID] = true
			}
			delete(rawByID, ch.FileID)
			if targetID, ok := shortcutToTarget[ch.FileID]; ok {
				if tree.scopeRootIDs[targetID] {
					tree.trashedScopeIDs[targetID] = true
				}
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
				if prevBase, existed := r.baseByID[targetID]; !existed || (!tree.scopeRootIDs[targetID] && !slices.Contains(rf.Parents, prevBase.ParentDriveID)) {
					foldersToCrawl[targetID] = true
				} else if folderMetaChanged(prevBase, rf, tree.scopeRootIDs[targetID]) {
					foldersToRefresh[targetID] = true
				}
			}

		case drive.FolderMimeType:
			if prevBase, existed := r.baseByID[rf.ID]; !existed || (!tree.scopeRootIDs[rf.ID] && !slices.Contains(rf.Parents, prevBase.ParentDriveID)) {
				foldersToCrawl[rf.ID] = true
			} else if folderMetaChanged(prevBase, rf, tree.scopeRootIDs[rf.ID]) {
				foldersToRefresh[rf.ID] = true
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
	folderRecursive := make(map[string]bool, len(r.scopes))
	folderIsShared := make(map[string]bool, len(r.scopes))
	var walkMemory func(folderID, parentPath string, recursive, isShared bool, depth int) error
	walkMemory = func(folderID, parentPath string, recursive, isShared bool, depth int) error {
		if depth >= maxHierarchyDepth {
			return fmt.Errorf("syncer: remote folder hierarchy exceeded max depth (%d) at %q", maxHierarchyDepth, parentPath)
		}
		folderRecursive[folderID] = recursive
		folderIsShared[folderID] = isShared
		if foldersToCrawl[folderID] {
			// Newly discovered or newly moved-in folder: fetch its children with
			// single-parent queries (allowBatch=false) so Drive's multi-parent OR
			// search index cannot silently omit recently created items.
			return r.walkRemoteFoldersBFS([]remoteWalkTask{{
				folderID:   folderID,
				parentPath: parentPath,
				recursive:  recursive,
				isShared:   isShared,
			}}, depth, false, false, visited, tree)
		}
		if foldersToRefresh[folderID] {
			// Existing folder whose version or modifiedTime changed: list its direct
			// children once (single-parent query) and merge any item missed by changes.list.
			directChildren, err := r.client.ListFolderChildren(r.ctx, folderID)
			if err != nil {
				if !drive.IsNotFound(err) {
					return fmt.Errorf("syncer: refresh remote folder %q: %w", folderID, err)
				}
			} else {
				shortcutLookup := func(child drive.RemoteFile) (string, *drive.RemoteFile, bool, error) {
					return resolveFolderShortcut(r.ctx, r.client, child, visited)
				}
				subQueue, err := r.processRemoteFolderChildren(remoteWalkTask{
					folderID:   folderID,
					parentPath: parentPath,
					recursive:  recursive,
					isShared:   isShared,
				}, directChildren, visited, tree, shortcutLookup)
				if err != nil {
					return err
				}
				var newSubQueue []remoteWalkTask
				for _, sub := range subQueue {
					folderRecursive[sub.folderID] = sub.recursive
					folderIsShared[sub.folderID] = sub.isShared
					if _, existed := r.baseByID[sub.folderID]; !existed || foldersToCrawl[sub.folderID] {
						newSubQueue = append(newSubQueue, sub)
					} else if err := walkMemory(sub.folderID, sub.parentPath, sub.recursive, sub.isShared, depth+1); err != nil {
						return err
					}
				}
				if len(newSubQueue) > 0 {
					if err := r.walkRemoteFoldersBFS(newSubQueue, depth+1, false, false, visited, tree); err != nil {
						return err
					}
				}
			}
		}
		for _, child := range childrenByParent[folderID] {
			if child.IsFolder {
				if !recursive {
					continue
				}
				if visited[child.File.ID] {
					continue
				}
				visited[child.File.ID] = true

				safeName := fsutil.SanitizeFilename(child.File.Name)
				candidateRel := joinRel(parentPath, safeName)
				if r.matcher.Match(candidateRel, true) {
					continue
				}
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

				if err := walkMemory(child.File.ID, rel, recursive, isShared, depth+1); err != nil {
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

	if hasFolderTrash {
		if err := r.markScopesWithTrashedAncestors(tree); err != nil {
			return nil, err
		}
		for _, scope := range r.scopes {
			if tree.trashedScopeIDs[scope.DriveID] {
				delete(rawByID, scope.DriveID)
			}
		}
	}

	for _, scope := range r.scopes {
		if tree.trashedScopeIDs[scope.DriveID] {
			continue
		}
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
		if err := walkMemory(scope.DriveID, scope.LocalSubdir, scope.Recursive, scope.IsShared, 0); err != nil {
			return nil, err
		}
	}

	// Merge any live items returned by ListChanges that BFS missed (e.g. due to
	// Drive eventual consistency between changes.list and files.list), and recover
	// orphaned items whose intermediate parent folders were missed earlier.
	if err := r.mergeAndRecoverIncrementalChanges(changeOrder, latestChange, visited, folderRecursive, folderIsShared, tree); err != nil {
		return nil, err
	}

	return tree, nil
}

func (r *reconciler) mergeAndRecoverIncrementalChanges(
	changeOrder []string,
	latestChange map[string]drive.Change,
	visited map[string]bool,
	folderRecursive map[string]bool,
	folderIsShared map[string]bool,
	tree *remoteTree,
) error {
	lookupFolderMeta := func(id string) (recursive, isShared bool) {
		if rec, ok := folderRecursive[id]; ok {
			return rec, folderIsShared[id]
		}
		if item := tree.foldersByID[id]; item != nil {
			for _, sc := range r.scopes {
				if isUnderPrefix(item.RelPath, sc.LocalSubdir) {
					return sc.Recursive, sc.IsShared
				}
			}
		}
		return true, false
	}

	mergeOnce := func() (bool, error) {
		progress := false
		var toCrawl []remoteWalkTask

		for _, id := range changeOrder {
			ch := latestChange[id]
			if ch.Removed || ch.File == nil || ch.File.Trashed {
				continue
			}
			rf := *ch.File
			switch rf.MimeType {
			case drive.FolderMimeType:
				if tree.scopeRootIDs[rf.ID] || tree.foldersByID[rf.ID] != nil || visited[rf.ID] {
					continue
				}
				for _, pid := range rf.Parents {
					parent := tree.foldersByID[pid]
					if parent == nil {
						continue
					}
					rec, isShared := lookupFolderMeta(pid)
					if !rec {
						break
					}
					safeName := fsutil.SanitizeFilename(rf.Name)
					candidateRel := joinRel(parent.RelPath, safeName)
					if r.matcher.Match(candidateRel, true) {
						break
					}
					visited[rf.ID] = true
					rel := r.allocateRemotePath(parent.RelPath, safeName, rf.ID, tree)
					item := &remoteItem{
						File:          rf,
						RelPath:       rel,
						ParentDriveID: pid,
						IsFolder:      true,
					}
					tree.foldersByID[rf.ID] = item
					tree.byPath[rel] = item
					folderRecursive[rf.ID] = rec
					folderIsShared[rf.ID] = isShared
					toCrawl = append(toCrawl, remoteWalkTask{
						folderID:   rf.ID,
						parentPath: rel,
						recursive:  rec,
						isShared:   isShared,
					})
					progress = true
					break
				}

			case drive.ShortcutMimeType:
				if rf.ShortcutTarget == nil ||
					rf.ShortcutTarget.TargetMimeType != drive.FolderMimeType ||
					rf.ShortcutTarget.TargetID == "" {
					continue
				}
				targetID := rf.ShortcutTarget.TargetID
				if tree.scopeRootIDs[targetID] || tree.foldersByID[targetID] != nil || visited[targetID] {
					continue
				}
				for _, pid := range rf.Parents {
					parent := tree.foldersByID[pid]
					if parent == nil {
						continue
					}
					rec, isShared := lookupFolderMeta(pid)
					if !rec {
						break
					}
					safeName := fsutil.SanitizeFilename(rf.Name)
					candidateRel := joinRel(parent.RelPath, safeName)
					if r.matcher.Match(candidateRel, true) {
						break
					}
					visited[targetID] = true
					rel := r.allocateRemotePath(parent.RelPath, safeName, targetID, tree)
					folderMeta := drive.RemoteFile{
						ID:           targetID,
						Name:         rf.Name,
						MimeType:     drive.FolderMimeType,
						Parents:      rf.Parents,
						ModifiedTime: rf.ModifiedTime,
						Version:      rf.Version,
					}
					item := &remoteItem{
						File:          folderMeta,
						RelPath:       rel,
						ParentDriveID: pid,
						IsFolder:      true,
						ShortcutID:    rf.ID,
					}
					tree.foldersByID[targetID] = item
					tree.byPath[rel] = item
					folderRecursive[targetID] = rec
					folderIsShared[targetID] = isShared
					toCrawl = append(toCrawl, remoteWalkTask{
						folderID:   targetID,
						parentPath: rel,
						recursive:  rec,
						isShared:   isShared,
					})
					progress = true
					break
				}

			default:
				if tree.filesByID[rf.ID] != nil {
					continue
				}
				for _, pid := range rf.Parents {
					parent := tree.foldersByID[pid]
					if parent == nil {
						continue
					}
					r.addRemoteFileToTree(rf, pid, parent.RelPath, tree)
					progress = true
					break
				}
			}
		}

		if len(toCrawl) > 0 {
			if err := r.walkRemoteFoldersBFS(toCrawl, 0, false, false, visited, tree); err != nil {
				return false, err
			}
			for _, t := range toCrawl {
				folderRecursive[t.folderID] = t.recursive
				folderIsShared[t.folderID] = t.isShared
			}
		}
		return progress, nil
	}

	// Fixed-point merge for any changes already attachable to tree.foldersByID.
	for iter := 0; iter < maxHierarchyDepth; iter++ {
		prog, err := mergeOnce()
		if err != nil {
			return err
		}
		if !prog {
			break
		}
	}

	// Orphan recovery: check live changes whose parents are absent from tree.foldersByID
	// (for example, a file uploaded into a subfolder missed during an earlier poll).
	var orphans []drive.Change
	for _, id := range changeOrder {
		ch := latestChange[id]
		if ch.Removed || ch.File == nil || ch.File.Trashed || len(ch.File.Parents) == 0 {
			continue
		}
		rf := *ch.File
		switch rf.MimeType {
		case drive.FolderMimeType:
			if tree.scopeRootIDs[rf.ID] || tree.foldersByID[rf.ID] != nil || visited[rf.ID] {
				continue
			}
		case drive.ShortcutMimeType:
			if rf.ShortcutTarget == nil ||
				rf.ShortcutTarget.TargetMimeType != drive.FolderMimeType ||
				rf.ShortcutTarget.TargetID == "" {
				continue
			}
			if tree.scopeRootIDs[rf.ShortcutTarget.TargetID] || tree.foldersByID[rf.ShortcutTarget.TargetID] != nil || visited[rf.ShortcutTarget.TargetID] {
				continue
			}
		default:
			if tree.filesByID[rf.ID] != nil {
				continue
			}
		}
		// Skip changes already directly under a known folder (e.g. ignored by matcher or shallow scope).
		underKnown := false
		for _, pid := range rf.Parents {
			if tree.foldersByID[pid] != nil {
				underKnown = true
				break
			}
		}
		if underKnown {
			continue
		}
		orphans = append(orphans, ch)
	}
	if len(orphans) == 0 {
		return nil
	}

	cachedClient := &cachedGetFileClient{
		Client: r.client,
		cache:  make(map[string]cachedGetFileEntry),
	}
	outOfScope := make(map[string]bool)
	for _, sc := range r.scopes {
		if sc.IsRoot && !sc.Recursive {
			outOfScope[sc.DriveID] = true
		}
	}
	grafted := false
	var crawlGrafted []remoteWalkTask

	for _, ch := range orphans {
		rf := *ch.File
		for _, startParent := range rf.Parents {
			if startParent == "" || outOfScope[startParent] {
				continue
			}
			var chain []*drive.RemoteFile
			curID := startParent
			seen := make(map[string]bool)
			var anchor *remoteItem
			anchorFailed := false

			for depth := 0; depth < maxHierarchyDepth; depth++ {
				if curID == "" || outOfScope[curID] || seen[curID] || tree.trashedScopeIDs[curID] {
					anchorFailed = true
					break
				}
				if existing := tree.foldersByID[curID]; existing != nil {
					rec, _ := lookupFolderMeta(curID)
					if !rec {
						anchorFailed = true
						break
					}
					anchor = existing
					break
				}
				seen[curID] = true

				pf, err := cachedClient.GetFile(r.ctx, curID)
				if err != nil {
					if isNotFoundOrForbidden(err) {
						anchorFailed = true
						break
					}
					return fmt.Errorf("syncer: resolve orphan parent %q: %w", curID, err)
				}
				if pf.Trashed || pf.MimeType != drive.FolderMimeType {
					anchorFailed = true
					break
				}
				pfCopy := *pf
				chain = append(chain, &pfCopy)
				curID = firstParent(pf.Parents)
				if curID == "" {
					anchorFailed = true
					break
				}
			}

			if anchorFailed || anchor == nil {
				for _, node := range chain {
					outOfScope[node.ID] = true
				}
				continue
			}

			// Graft missing ancestor folders top-down from anchor.
			parent := anchor
			rec, isShared := lookupFolderMeta(anchor.File.ID)
			blocked := false
			for i := len(chain) - 1; i >= 0; i-- {
				node := chain[i]
				if existing := tree.foldersByID[node.ID]; existing != nil {
					parent = existing
					continue
				}
				safeName := fsutil.SanitizeFilename(node.Name)
				candidateRel := joinRel(parent.RelPath, safeName)
				if r.matcher.Match(candidateRel, true) {
					blocked = true
					for j := i; j >= 0; j-- {
						outOfScope[chain[j].ID] = true
					}
					break
				}
				visited[node.ID] = true
				rel := r.allocateRemotePath(parent.RelPath, safeName, node.ID, tree)
				item := &remoteItem{
					File:          *node,
					RelPath:       rel,
					ParentDriveID: parent.File.ID,
					IsFolder:      true,
				}
				tree.foldersByID[node.ID] = item
				tree.byPath[rel] = item
				folderRecursive[node.ID] = rec
				folderIsShared[node.ID] = isShared
				crawlGrafted = append(crawlGrafted, remoteWalkTask{
					folderID:   node.ID,
					parentPath: rel,
					recursive:  rec,
					isShared:   isShared,
				})
				parent = item
				grafted = true
			}
			if !blocked {
				break
			}
		}
	}

	if len(crawlGrafted) > 0 {
		if err := r.walkRemoteFoldersBFS(crawlGrafted, 0, false, false, visited, tree); err != nil {
			return err
		}
	}
	if grafted {
		for iter := 0; iter < maxHierarchyDepth; iter++ {
			prog, err := mergeOnce()
			if err != nil {
				return err
			}
			if !prog {
				break
			}
		}
	}
	return nil
}

func (r *reconciler) addRemoteFileToTree(child drive.RemoteFile, parentID, parentPath string, tree *remoteTree) {
	localName, exportedFmt, skip := drive.LocalFilename(child.Name, child.MimeType, r.cfg.WorkspaceMode, r.cfg.ExportFormat)
	if skip {
		return
	}
	safeName := fsutil.SanitizeFilename(localName)
	candidateRel := joinRel(parentPath, safeName)
	if r.matcher.Match(candidateRel, false) {
		return
	}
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
	suffix := shortSafeDriveID(driveID, "_")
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
		var scopeAbs string
		if scope.LocalSubdir == "" {
			scopeAbs = filepath.Clean(r.cfg.LocalRoot)
		} else {
			var err error
			scopeAbs, err = r.safeAbsPath(scope.LocalSubdir)
			if err != nil {
				return nil, nil, err
			}
		}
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

		if scope.Recursive {
			err = r.scanLocalDir(scopeAbs, dirs, files)
		} else {
			err = r.scanLocalShallow(scope.LocalSubdir, scopeAbs, info, dirs, files)
		}
		if err != nil {
			return nil, nil, fmt.Errorf("syncer: walk local scope %q: %w", scope.LocalSubdir, err)
		}
	}

	probeDirs, probeFiles, err := r.scanMissingScopeSiblingCandidates(dirs)
	if err != nil {
		return nil, nil, err
	}
	r.probeDirs = probeDirs
	r.probeFiles = probeFiles

	return dirs, files, nil
}

func (r *reconciler) scanMissingScopeSiblingCandidates(dirs map[string]*localItem) (map[string]*localItem, map[string]*localItem, error) {
	missingParents := make(map[string]bool)
	for _, scope := range r.scopes {
		if scope.IsRoot || scope.RemotelyTrashed || scope.LocalSubdir == "" {
			continue
		}
		if _, exists := dirs[scope.LocalSubdir]; exists {
			continue
		}
		pRel := parentRel(scope.LocalSubdir)
		if pRel != "" {
			missingParents[pRel] = true
		}
	}
	if len(missingParents) == 0 {
		return nil, nil, nil
	}

	probeDirs := make(map[string]*localItem)
	probeFiles := make(map[string]*localItem)
	parentKeys := make([]string, 0, len(missingParents))
	for pRel := range missingParents {
		parentKeys = append(parentKeys, pRel)
	}
	sort.Strings(parentKeys)

	for _, pRel := range parentKeys {
		pAbs, err := r.safeAbsPath(pRel)
		if err != nil {
			return nil, nil, err
		}
		entries, err := os.ReadDir(pAbs)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, nil, fmt.Errorf("syncer: read sibling candidates in %q: %w", pRel, err)
		}
		for _, d := range entries {
			if err := r.ctx.Err(); err != nil {
				return nil, nil, err
			}
			if d.Type()&os.ModeSymlink != 0 || !d.IsDir() {
				continue
			}
			candRel := joinRel(pRel, d.Name())
			if r.matcher.Match(candRel, true) {
				continue
			}
			if _, known := dirs[candRel]; known {
				continue
			}
			if r.remote != nil && r.remote.byPath[candRel] != nil {
				continue
			}
			if r.baseByPath[candRel] != nil {
				continue
			}
			candAbs, err := r.safeAbsPath(candRel)
			if err != nil {
				return nil, nil, err
			}
			if err := r.scanLocalDir(candAbs, probeDirs, probeFiles); err != nil {
				return nil, nil, fmt.Errorf("syncer: scan sibling candidate %q: %w", candRel, err)
			}
		}
	}

	return probeDirs, probeFiles, nil
}

func (r *reconciler) scanLocalShallow(scopeRel, scopeAbs string, scopeInfo os.FileInfo, dirs, files map[string]*localItem) error {
	if err := r.ctx.Err(); err != nil {
		return err
	}

	if scopeRel != "" {
		if r.matcher.Match(scopeRel, true) {
			return nil
		}
		dirs[scopeRel] = &localItem{
			RelPath:   scopeRel,
			AbsPath:   scopeAbs,
			IsDir:     true,
			Size:      scopeInfo.Size(),
			MtimeUnix: scopeInfo.ModTime().UnixNano(),
		}
	}

	entries, err := os.ReadDir(scopeAbs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	for _, d := range entries {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 || d.IsDir() {
			continue
		}
		abs := filepath.Join(scopeAbs, d.Name())
		rel := r.relPath(abs)
		if rel == "" || r.matcher.Match(rel, false) {
			continue
		}
		st, err := d.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		if !st.Mode().IsRegular() {
			continue
		}
		files[rel] = &localItem{
			RelPath:   rel,
			AbsPath:   abs,
			IsDir:     false,
			Size:      st.Size(),
			MtimeUnix: st.ModTime().UnixNano(),
		}
	}

	return nil
}

func (r *reconciler) scanLocalDir(rootAbs string, dirs, files map[string]*localItem) error {
	return filepath.WalkDir(rootAbs, func(abs string, d fs.DirEntry, walkErr error) error {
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
		if !isDir && !st.Mode().IsRegular() {
			return nil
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
}

// --- Step 1: Scope root folders ---

func (r *reconciler) isRootScopeID(driveID string) bool {
	for _, s := range r.scopes {
		if s.IsRoot && s.DriveID == driveID {
			return true
		}
	}
	return false
}

func (r *reconciler) isScopeRootID(driveID string) bool {
	for _, s := range r.scopes {
		if !s.IsRoot && s.DriveID == driveID {
			return true
		}
	}
	return false
}

func (r *reconciler) seedScopePathToFolderID() {
	for _, scope := range r.scopes {
		if scope.RemotelyTrashed || r.remote.trashedScopeIDs[scope.DriveID] {
			continue
		}
		if scope.IsRoot {
			r.pathToFolderID[scope.LocalSubdir] = scope.DriveID
			continue
		}
		if scope.LocalSubdir == "" {
			r.pathToFolderID[scope.LocalSubdir] = scope.DriveID
			continue
		}
		if _, exists := r.localDirs[scope.LocalSubdir]; exists {
			r.pathToFolderID[scope.LocalSubdir] = scope.DriveID
		}
	}
}

func (r *reconciler) promoteProbeSubtree(prefix string) {
	if prefix == "" {
		return
	}
	for rel, item := range r.probeDirs {
		if isUnderPrefix(rel, prefix) {
			r.localDirs[rel] = item
			delete(r.probeDirs, rel)
		}
	}
	for rel, item := range r.probeFiles {
		if isUnderPrefix(rel, prefix) {
			r.localFiles[rel] = item
			delete(r.probeFiles, rel)
		}
	}
}

func (r *reconciler) updateSelectedFoldersAfterScopeRename(driveID, shortcutID, newName, newParentID, oldFullRel, newFullRel string, isShared bool) error {
	selected, err := r.store.ListSelectedFolders(r.ctx)
	if err != nil {
		return fmt.Errorf("syncer: list selected folders after scope rename: %w", err)
	}

	oldRaw := stripOriginPrefix(oldFullRel, r.accountEmail, isShared)
	newRaw := stripOriginPrefix(newFullRel, r.accountEmail, isShared)

	updated := make([]model.SelectedFolder, len(selected))
	changed := false
	for i, sf := range selected {
		cur := sf
		sfRaw := normalizeScopeSubdir(sf.LocalSubdir, sf.Name)
		if sf.DriveID == driveID || (shortcutID != "" && sf.ShortcutID == shortcutID) {
			if newName != "" {
				cur.Name = newName
			}
			cur.LocalSubdir = newRaw
			if newParentID != "" {
				cur.ParentID = newParentID
			}
			changed = true
		} else if sf.IsShared == isShared && oldRaw != "" && newRaw != "" && isUnderPrefix(sfRaw, oldRaw) && sfRaw != oldRaw {
			suffix := strings.TrimPrefix(sfRaw, oldRaw)
			cur.LocalSubdir = newRaw + suffix
			changed = true
		}
		updated[i] = cur
	}
	if changed {
		if err := r.store.ReplaceSelectedFolders(r.ctx, updated); err != nil {
			return fmt.Errorf("syncer: persist renamed selected folders: %w", err)
		}
		r.scopesModified = true
	}

	for i := range r.scopes {
		sc := &r.scopes[i]
		if sc.IsRoot {
			continue
		}
		if sc.DriveID == driveID || (shortcutID != "" && sc.ShortcutID == shortcutID) {
			if newName != "" {
				sc.Name = newName
				sc.RemoteName = newName
			}
			if newParentID != "" {
				sc.RemoteParentID = newParentID
			}
			sc.LocalSubdir = newFullRel
			sc.RawLocalSubdir = newRaw
			r.scopesModified = true
		} else if sc.IsShared == isShared && oldFullRel != "" && newFullRel != "" && isUnderPrefix(sc.LocalSubdir, oldFullRel) && sc.LocalSubdir != oldFullRel {
			suffix := strings.TrimPrefix(sc.LocalSubdir, oldFullRel)
			sc.LocalSubdir = newFullRel + suffix
			sc.RawLocalSubdir = stripOriginPrefix(sc.LocalSubdir, r.accountEmail, sc.IsShared)
			r.scopesModified = true
		}
	}
	return nil
}

func (r *reconciler) ensureRemotelyTrashedScopes() error {
	var removedSelectedIDs map[string]bool
	var keptScopes []syncScope
	for _, scope := range r.scopes {
		if scope.LocalSubdir != "" && !scope.IsRoot && r.remote.trashedScopeIDs[scope.DriveID] {
			hasLocalChanges, err := r.localSubtreeHasChanges(scope.LocalSubdir)
			if err != nil {
				return err
			}
			if !hasLocalChanges {
				if _, localExists := r.localDirs[scope.LocalSubdir]; localExists {
					absPath, pathErr := r.safeAbsPath(scope.LocalSubdir)
					if pathErr != nil {
						return pathErr
					}
					r.suppress(scope.LocalSubdir)
					if _, tErr := trashPath(absPath, r.trashHome); tErr != nil {
						return fmt.Errorf("syncer: trash local deleted scope %q: %w", scope.LocalSubdir, tErr)
					}
					r.removeLocalPrefix(scope.LocalSubdir)
				}
				if err := r.store.DeleteNodesByPathPrefix(r.ctx, scope.LocalSubdir); err != nil {
					return fmt.Errorf("syncer: delete trashed scope baseline %q: %w", scope.LocalSubdir, err)
				}
				if err := r.store.DeleteNodeByDriveID(r.ctx, scope.DriveID); err != nil {
					return fmt.Errorf("syncer: delete trashed scope node %q: %w", scope.DriveID, err)
				}
				r.markSubtreeHandled(scope.LocalSubdir)
				r.recordActivity("trash_local", scope.LocalSubdir, "Pasta removida no Drive; movida para a Lixeira local")
				if removedSelectedIDs == nil {
					removedSelectedIDs = make(map[string]bool)
				}
				removedSelectedIDs[scope.DriveID] = true
				if scope.ShortcutID != "" {
					removedSelectedIDs[scope.ShortcutID] = true
				}
				r.scopesModified = true
				continue
			}
			scope.RemotelyTrashed = true
		}
		keptScopes = append(keptScopes, scope)
	}
	if len(removedSelectedIDs) > 0 {
		r.scopes = keptScopes
		if err := r.removeSelectedFoldersByID(removedSelectedIDs); err != nil {
			return err
		}
	}
	return nil
}

func (r *reconciler) removeSelectedFoldersByID(removedIDs map[string]bool) error {
	if len(removedIDs) == 0 {
		return nil
	}
	selected, err := r.store.ListSelectedFolders(r.ctx)
	if err != nil {
		return fmt.Errorf("syncer: list selected folders after deletion: %w", err)
	}
	kept := make([]model.SelectedFolder, 0, len(selected))
	for _, sf := range selected {
		if removedIDs[sf.DriveID] || (sf.ShortcutID != "" && removedIDs[sf.ShortcutID]) {
			continue
		}
		kept = append(kept, sf)
	}
	if err := r.store.ReplaceSelectedFolders(r.ctx, kept); err != nil {
		return fmt.Errorf("syncer: update selected folders after deletion: %w", err)
	}
	r.scopesModified = true
	return nil
}

func (r *reconciler) reconcileRemoteScopeRenames() error {
	hasPotential := false
	for _, scope := range r.scopes {
		if scope.IsRoot || scope.RemotelyTrashed || r.remote.trashedScopeIDs[scope.DriveID] || scope.LocalSubdir == "" || scope.RemoteName == "" {
			continue
		}
		if scope.Name != "" && scope.RemoteName != scope.Name {
			hasPotential = true
			break
		}
		if b := r.baseByID[scope.DriveID]; b != nil && b.ParentDriveID != "" && scope.RemoteParentID != "" && scope.RemoteParentID != b.ParentDriveID {
			hasPotential = true
			break
		}
	}
	if !hasPotential {
		// Also check if sf.ParentID in selected_folders differs from scope.RemoteParentID.
		selected, err := r.store.ListSelectedFolders(r.ctx)
		if err != nil {
			return fmt.Errorf("syncer: list selected folders for remote scope rename: %w", err)
		}
		sfByID := make(map[string]model.SelectedFolder, len(selected))
		for _, sf := range selected {
			sfByID[sf.DriveID] = sf
			if sf.ShortcutID != "" {
				sfByID[sf.ShortcutID] = sf
			}
		}
		for _, scope := range r.scopes {
			if scope.IsRoot || scope.RemotelyTrashed || r.remote.trashedScopeIDs[scope.DriveID] || scope.LocalSubdir == "" || scope.RemoteName == "" {
				continue
			}
			if sf, ok := sfByID[scope.DriveID]; ok {
				if sf.ParentID != "" && scope.RemoteParentID != "" && scope.RemoteParentID != sf.ParentID {
					hasPotential = true
					break
				}
				if sf.Name == "" && fsutil.SanitizeFilename(scope.RemoteName) != filepath.Base(scope.LocalSubdir) {
					hasPotential = true
					break
				}
			}
		}
		if !hasPotential {
			return nil
		}
	}

	selected, err := r.store.ListSelectedFolders(r.ctx)
	if err != nil {
		return fmt.Errorf("syncer: list selected folders for remote scope rename: %w", err)
	}
	sfByID := make(map[string]model.SelectedFolder, len(selected))
	for _, sf := range selected {
		sfByID[sf.DriveID] = sf
		if sf.ShortcutID != "" {
			sfByID[sf.ShortcutID] = sf
		}
	}

	// Process shallowest scopes first so parent renames remap child paths cleanly.
	indices := make([]int, 0, len(r.scopes))
	for i := range r.scopes {
		sc := r.scopes[i]
		if sc.IsRoot || sc.RemotelyTrashed || r.remote.trashedScopeIDs[sc.DriveID] || sc.LocalSubdir == "" || sc.RemoteName == "" {
			continue
		}
		indices = append(indices, i)
	}
	sort.Slice(indices, func(a, b int) bool {
		sa, sb := r.scopes[indices[a]], r.scopes[indices[b]]
		da, db := pathDepth(sa.LocalSubdir), pathDepth(sb.LocalSubdir)
		if da != db {
			return da < db
		}
		return sa.LocalSubdir < sb.LocalSubdir
	})

	var cachedRootID string
	var rootIDLoaded bool
	for _, idx := range indices {
		scope := r.scopes[idx]
		sf, hasSF := sfByID[scope.DriveID]
		if !hasSF && scope.ShortcutID != "" {
			sf, hasSF = sfByID[scope.ShortcutID]
		}
		b := r.baseByID[scope.DriveID]

		nameChanged := scope.Name != "" && scope.RemoteName != scope.Name
		if !nameChanged && hasSF && sf.Name == "" && fsutil.SanitizeFilename(scope.RemoteName) != filepath.Base(scope.LocalSubdir) {
			nameChanged = true
		}
		parentChanged := false
		if scope.RemoteParentID != "" {
			if hasSF && sf.ParentID != "" && scope.RemoteParentID != sf.ParentID {
				parentChanged = true
			} else if b != nil && b.ParentDriveID != "" && scope.RemoteParentID != b.ParentDriveID {
				parentChanged = true
			}
		}
		if !nameChanged && !parentChanged {
			continue
		}

		oldRel := scope.LocalSubdir
		_, oldExists := r.localDirs[oldRel]
		if !oldExists && b != nil {
			// Local copy vanished concurrently; let local-rename/deletion handle it safely.
			continue
		}

		var newRawSubdir string
		if parentChanged {
			if !rootIDLoaded {
				if rid, rErr := r.client.GetRootID(r.ctx); rErr == nil {
					cachedRootID = rid
				}
				rootIDLoaded = true
			}
			hier, hErr := resolveRemoteHierarchyPath(r.ctx, r.client, model.SelectedFolder{
				DriveID:    scope.DriveID,
				ShortcutID: scope.ShortcutID,
				Name:       scope.RemoteName,
				IsShared:   scope.IsShared,
			}, cachedRootID)
			if hErr != nil {
				return hErr
			}
			newRawSubdir = hier
		} else {
			curRaw := scope.RawLocalSubdir
			if curRaw == "" {
				curRaw = stripOriginPrefix(oldRel, r.accountEmail, scope.IsShared)
			}
			newRawSubdir = joinRel(parentRel(curRaw), fsutil.SanitizeFilename(scope.RemoteName))
		}
		if newRawSubdir == "" {
			continue
		}

		// Disambiguate if another selected folder in the same origin already claims newRawSubdir.
		curSelected, lErr := r.store.ListSelectedFolders(r.ctx)
		if lErr != nil {
			return fmt.Errorf("syncer: list selected folders for disambiguation: %w", lErr)
		}
		usedSubdirs := make(map[string]string, len(curSelected))
		for _, other := range curSelected {
			if other.DriveID == scope.DriveID || (scope.ShortcutID != "" && other.ShortcutID == scope.ShortcutID) {
				continue
			}
			otherRaw := normalizeScopeSubdir(other.LocalSubdir, other.Name)
			if otherRaw != "" {
				usedSubdirs[originSubdirKey(other.IsShared, otherRaw)] = other.DriveID
			}
		}
		if _, taken := usedSubdirs[originSubdirKey(scope.IsShared, newRawSubdir)]; taken {
			shortID := shortSafeDriveID(scope.DriveID, "dup")
			base := newRawSubdir
			for i := 0; ; i++ {
				cand := fmt.Sprintf("%s (%s)", base, shortID)
				if i > 0 {
					cand = fmt.Sprintf("%s (%s-%d)", base, shortID, i)
				}
				if _, used := usedSubdirs[originSubdirKey(scope.IsShared, cand)]; !used {
					newRawSubdir = cand
					break
				}
			}
		}

		newRel := scopePrefixedSubdir(r.accountEmail, scope.IsShared, newRawSubdir)
		if newRel == oldRel {
			if err := r.updateSelectedFoldersAfterScopeRename(scope.DriveID, scope.ShortcutID, scope.RemoteName, scope.RemoteParentID, oldRel, newRel, scope.IsShared); err != nil {
				return err
			}
			continue
		}

		if oldExists {
			if _, dstExists := r.localDirs[newRel]; !dstExists {
				newAbs, pathErr := r.safeAbsPath(newRel)
				if pathErr != nil {
					return pathErr
				}
				if _, stErr := os.Lstat(newAbs); stErr == nil {
					if err := r.mergeLocalFolder(oldRel, newRel); err != nil {
						return err
					}
				} else if errors.Is(stErr, os.ErrNotExist) {
					if err := r.ensureLocalDir(parentRel(newRel)); err != nil {
						return err
					}
					oldAbs, err := r.safeAbsPath(oldRel)
					if err != nil {
						return err
					}
					r.suppress(oldRel)
					r.suppressDirChain(newRel)
					if err := os.Rename(oldAbs, newAbs); err != nil {
						return fmt.Errorf("syncer: rename local scope %q -> %q: %w", oldRel, newRel, err)
					}
					r.remapLocalPrefix(oldRel, newRel)
				} else {
					return fmt.Errorf("syncer: stat destination scope %q: %w", newRel, stErr)
				}
			} else {
				if err := r.mergeLocalFolder(oldRel, newRel); err != nil {
					return err
				}
			}
			if err := r.remapBaselinePrefix(oldRel, newRel); err != nil {
				return err
			}
		}

		r.remapRemotePrefix(oldRel, newRel)
		if rf := r.remote.foldersByID[scope.DriveID]; rf != nil {
			rf.File.Name = scope.RemoteName
		}
		if err := r.updateSelectedFoldersAfterScopeRename(scope.DriveID, scope.ShortcutID, scope.RemoteName, scope.RemoteParentID, oldRel, newRel, scope.IsShared); err != nil {
			return err
		}
		if oldExists {
			r.recordActivity("move", newRel, fmt.Sprintf("Pasta movida/renomeada localmente (de %q)", oldRel))
		}
	}

	return nil
}

func (r *reconciler) ensureScopeRoots() error {
	var removedSelectedIDs map[string]bool
	for i := range r.scopes {
		scope := r.scopes[i]
		if scope.LocalSubdir != "" && !scope.IsRoot && (scope.RemotelyTrashed || r.remote.trashedScopeIDs[scope.DriveID]) {
			recovered, err := r.recoverRemotelyTrashedScope(&r.scopes[i])
			if err != nil {
				return err
			}
			if !recovered {
				continue
			}
			scope = r.scopes[i]
		}

		if scope.LocalSubdir != "" && !scope.IsRoot && r.handledDriveIDs[scope.DriveID] {
			if _, stillExists := r.localDirs[scope.LocalSubdir]; !stillExists {
				if b := r.baseByID[scope.DriveID]; b != nil {
					removedSelectedIDs = addRemovedScopeID(removedSelectedIDs, scope)
					continue
				}
			}
		}

		if scope.LocalSubdir != "" && !scope.IsRoot {
			if b := r.baseByID[scope.DriveID]; b != nil {
				if _, localExists := r.localDirs[scope.LocalSubdir]; !localExists {
					rf := r.remote.foldersByID[scope.DriveID]
					if rf == nil || !r.remoteSubtreeChanged(b, rf) {
						trashID := scope.DriveID
						if scope.ShortcutID != "" {
							trashID = scope.ShortcutID
						}
						if err := r.client.TrashFile(r.ctx, trashID); err != nil && !drive.IsNotFound(err) {
							return fmt.Errorf("syncer: trash remote selected folder %q: %w", scope.LocalSubdir, err)
						}
						if err := r.store.DeleteNodesByPathPrefix(r.ctx, scope.LocalSubdir); err != nil {
							return fmt.Errorf("syncer: delete selected folder baseline %q: %w", scope.LocalSubdir, err)
						}
						if err := r.store.DeleteNodeByDriveID(r.ctx, scope.DriveID); err != nil {
							return fmt.Errorf("syncer: delete selected folder node %q: %w", scope.DriveID, err)
						}
						r.markSubtreeHandled(scope.LocalSubdir)
						r.recordActivity("trash_remote", scope.LocalSubdir, "Pasta movida para a lixeira do Google Drive")
						removedSelectedIDs = addRemovedScopeID(removedSelectedIDs, scope)
						continue
					}
				}
			}
		}

		r.pathToFolderID[scope.LocalSubdir] = scope.DriveID
		r.handledDriveIDs[scope.DriveID] = true

		if scope.LocalSubdir == "" {
			continue
		}
		if err := r.ensureLocalDir(scope.LocalSubdir); err != nil {
			return err
		}

		var parentDriveID string
		if existing, ok := r.baseByID[scope.DriveID]; ok && existing != nil {
			parentDriveID = existing.ParentDriveID
		}
		if parentDriveID == "" {
			parentDriveID = scope.RemoteParentID
		}
		node := model.SyncNode{
			DriveID:        scope.DriveID,
			ParentDriveID:  parentDriveID,
			LocalRelPath:   scope.LocalSubdir,
			Name:           scope.Name,
			MimeType:       drive.FolderMimeType,
			IsFolder:       true,
			ShortcutTarget: scope.ShortcutID,
			LastSyncedAt:   r.now(),
		}
		if rf := r.remote.foldersByID[scope.DriveID]; rf != nil {
			node.RemoteMtime = rf.File.ModifiedTime
			node.RemoteVersion = rf.File.Version
			if node.ParentDriveID == "" {
				node.ParentDriveID = firstParent(rf.File.Parents)
			}
		}
		if err := r.upsertBaseline(node); err != nil {
			return err
		}
	}

	if len(removedSelectedIDs) > 0 {
		if err := r.removeSelectedFoldersByID(removedSelectedIDs); err != nil {
			return err
		}
	}
	return nil
}

func addRemovedScopeID(m map[string]bool, scope syncScope) map[string]bool {
	if m == nil {
		m = make(map[string]bool)
	}
	m[scope.DriveID] = true
	if scope.ShortcutID != "" {
		m[scope.ShortcutID] = true
	}
	return m
}

func (r *reconciler) recoverRemotelyTrashedScope(scope *syncScope) (bool, error) {
	oldID := scope.DriveID
	oldShortcutID := scope.ShortcutID

	var oldParentDriveID string
	if existing := r.baseByID[oldID]; existing != nil {
		oldParentDriveID = existing.ParentDriveID
	}
	if oldParentDriveID == "" {
		oldParentDriveID = scope.RemoteParentID
	}

	if err := r.store.DeleteNodeByDriveID(r.ctx, oldID); err != nil {
		return false, fmt.Errorf("syncer: delete trashed scope baseline node %q: %w", oldID, err)
	}
	delete(r.baseByID, oldID)
	if cur, ok := r.baseByPath[scope.LocalSubdir]; ok && cur.DriveID == oldID {
		delete(r.baseByPath, scope.LocalSubdir)
	}
	r.handledDriveIDs[oldID] = true
	r.remote.trashedScopeIDs[oldID] = true

	liveParentID, err := r.resolveLiveParentForTrashedScope(scope, oldID, oldShortcutID, oldParentDriveID)
	if err != nil {
		return false, err
	}
	if liveParentID == "" {
		return false, nil
	}

	if err := r.ensureLocalDir(scope.LocalSubdir); err != nil {
		return false, err
	}
	folderName := filepath.Base(scope.LocalSubdir)
	created, err := r.client.CreateFolder(r.ctx, folderName, liveParentID)
	if err != nil {
		return false, fmt.Errorf("syncer: recreate trashed selected folder %q: %w", scope.LocalSubdir, err)
	}

	if err := r.replaceSelectedFolderIDAfterRecovery(oldID, oldShortcutID, created.ID, created.Name, liveParentID); err != nil {
		return false, err
	}

	for i := range r.scopes {
		if r.scopes[i].RemoteParentID == oldID && !r.scopes[i].RemotelyTrashed && !r.remote.trashedScopeIDs[r.scopes[i].DriveID] {
			moveID := r.scopes[i].DriveID
			if r.scopes[i].ShortcutID != "" {
				moveID = r.scopes[i].ShortcutID
			}
			updated, mErr := r.client.MoveOrRenameFile(r.ctx, moveID, r.scopes[i].RemoteName, created.ID, oldID)
			if mErr != nil {
				return false, fmt.Errorf("syncer: reparent nested scope %q: %w", r.scopes[i].LocalSubdir, mErr)
			}
			r.scopes[i].RemoteParentID = created.ID
			if childBase := r.baseByID[r.scopes[i].DriveID]; childBase != nil {
				childBase.ParentDriveID = created.ID
				childBase.RemoteVersion = updated.Version
				childBase.RemoteMtime = updated.ModifiedTime
				if uErr := r.upsertBaseline(*childBase); uErr != nil {
					return false, uErr
				}
			}
		}
	}

	scope.DriveID = created.ID
	scope.ShortcutID = ""
	scope.Name = created.Name
	scope.RemoteName = created.Name
	scope.RemoteParentID = liveParentID
	scope.RemotelyTrashed = false
	r.scopesModified = true
	r.remote.scopeRootIDs[created.ID] = true
	item := &remoteItem{
		File:          *created,
		RelPath:       scope.LocalSubdir,
		ParentDriveID: liveParentID,
		IsFolder:      true,
		ScopeRoot:     true,
	}
	r.remote.foldersByID[created.ID] = item
	r.remote.byPath[scope.LocalSubdir] = item
	r.recordActivity("folder_upload", scope.LocalSubdir, "Pasta selecionada recriada no Google Drive para preservar alterações locais")
	return true, nil
}

func (r *reconciler) resolveLiveParentForTrashedScope(scope *syncScope, oldID, oldShortcutID, oldParentDriveID string) (string, error) {
	pRel := parentRel(scope.LocalSubdir)
	if scope.IsShared {
		if pid := r.pathToFolderID[pRel]; pid != "" && !r.remote.trashedScopeIDs[pid] {
			return pid, nil
		}
		return "", nil
	}

	myDrivePrefix := scopeBasePrefix(r.accountEmail, false)
	rootID, err := r.client.GetRootID(r.ctx)
	if err != nil {
		return "", fmt.Errorf("syncer: resolve root ID for trashed scope %q: %w", scope.LocalSubdir, err)
	}
	if rootID == "" {
		rootID = "root"
	}
	if pRel == "" || pRel == myDrivePrefix {
		return rootID, nil
	}

	if pid := r.pathToFolderID[pRel]; pid != "" && !r.remote.trashedScopeIDs[pid] {
		live, lErr := r.isRemoteFolderChainLive(pid, rootID)
		if lErr != nil {
			return "", fmt.Errorf("syncer: inspect parent chain %q for trashed scope %q: %w", pid, scope.LocalSubdir, lErr)
		}
		if live {
			return pid, nil
		}
		delete(r.pathToFolderID, pRel)
	}

	if oldParentDriveID == "" {
		if selected, lErr := r.store.ListSelectedFolders(r.ctx); lErr == nil {
			for _, sf := range selected {
				if sf.DriveID == oldID || (oldShortcutID != "" && sf.ShortcutID == oldShortcutID) {
					oldParentDriveID = sf.ParentID
					break
				}
			}
		}
	}
	if oldParentDriveID != "" && !r.remote.trashedScopeIDs[oldParentDriveID] {
		live, lErr := r.isRemoteFolderChainLive(oldParentDriveID, rootID)
		if lErr != nil {
			return "", fmt.Errorf("syncer: inspect ancestor %q for trashed scope %q: %w", oldParentDriveID, scope.LocalSubdir, lErr)
		}
		if live {
			if oldParentDriveID == "root" {
				return rootID, nil
			}
			return oldParentDriveID, nil
		}
	}

	// oldParentDriveID is missing or has a trashed ancestor: resolve/create a live
	// non-trashed folder chain top-down from rootID without duplicating existing
	// live unselected folders or parenting under trashed ancestors.
	curRel := ""
	relRemainder := pRel
	if myDrivePrefix != "" {
		if strings.HasPrefix(pRel, myDrivePrefix+"/") {
			curRel = myDrivePrefix
			relRemainder = strings.TrimPrefix(pRel, myDrivePrefix+"/")
		}
	}
	curParentID := rootID
	for _, seg := range strings.Split(relRemainder, "/") {
		if seg == "" {
			continue
		}
		curRel = joinRel(curRel, seg)

		if id := r.pathToFolderID[curRel]; id != "" && !r.remote.trashedScopeIDs[id] {
			pf, gErr := r.client.GetFile(r.ctx, id)
			if gErr == nil && !pf.Trashed && pf.MimeType == drive.FolderMimeType && hasParentOrRoot(pf.Parents, curParentID, rootID) {
				curParentID = id
				continue
			}
			if gErr != nil && !isNotFoundOrForbidden(gErr) {
				return "", fmt.Errorf("syncer: inspect folder %q for trashed scope %q: %w", id, scope.LocalSubdir, gErr)
			}
			delete(r.pathToFolderID, curRel)
		}

		if rf := r.remote.byPath[curRel]; rf != nil && rf.IsFolder && !rf.File.Trashed && !r.remote.trashedScopeIDs[rf.File.ID] {
			pf, gErr := r.client.GetFile(r.ctx, rf.File.ID)
			if gErr == nil && !pf.Trashed && pf.MimeType == drive.FolderMimeType && hasParentOrRoot(pf.Parents, curParentID, rootID) {
				r.pathToFolderID[curRel] = rf.File.ID
				curParentID = rf.File.ID
				continue
			}
			if gErr != nil && !isNotFoundOrForbidden(gErr) {
				return "", fmt.Errorf("syncer: inspect remote folder %q for trashed scope %q: %w", rf.File.ID, scope.LocalSubdir, gErr)
			}
		}

		children, lErr := r.client.ListFolderChildren(r.ctx, curParentID)
		if lErr != nil {
			return "", fmt.Errorf("syncer: list remote children of %q for trashed scope %q: %w", curParentID, scope.LocalSubdir, lErr)
		}
		var matchedID string
		for _, c := range children {
			if c.Trashed || c.MimeType != drive.FolderMimeType || r.remote.trashedScopeIDs[c.ID] {
				continue
			}
			if c.Name == seg {
				matchedID = c.ID
				break
			}
		}
		if matchedID == "" {
			for _, c := range children {
				if c.Trashed || c.MimeType != drive.FolderMimeType || r.remote.trashedScopeIDs[c.ID] {
					continue
				}
				if fsutil.SanitizeFilename(c.Name) == seg {
					matchedID = c.ID
					break
				}
			}
		}
		if matchedID != "" {
			r.pathToFolderID[curRel] = matchedID
			curParentID = matchedID
			continue
		}

		created, cErr := r.client.CreateFolder(r.ctx, seg, curParentID)
		if cErr != nil {
			return "", fmt.Errorf("syncer: create remote folder %q: %w", curRel, cErr)
		}
		r.pathToFolderID[curRel] = created.ID
		r.handledDriveIDs[created.ID] = true
		r.handledLocalPaths[curRel] = true
		r.recordActivity("folder_upload", curRel, "Pasta criada no Google Drive")
		curParentID = created.ID
	}
	return curParentID, nil
}

func (r *reconciler) isRemoteFolderChainLive(folderID, rootID string) (bool, error) {
	if folderID == "" {
		return false, nil
	}
	if folderID == "root" || (rootID != "" && folderID == rootID) {
		return true, nil
	}
	curID := folderID
	seen := make(map[string]bool)
	for hop := 0; hop < maxHierarchyDepth; hop++ {
		if curID == "" || curID == "root" || (rootID != "" && curID == rootID) {
			return true, nil
		}
		if seen[curID] || (r.remote != nil && r.remote.trashedScopeIDs[curID]) {
			return false, nil
		}
		seen[curID] = true
		pf, err := r.client.GetFile(r.ctx, curID)
		if err != nil {
			if isNotFoundOrForbidden(err) {
				return false, nil
			}
			return false, err
		}
		if pf.Trashed {
			return false, nil
		}
		curID = firstParent(pf.Parents)
	}
	return false, nil
}

func hasParentOrRoot(parents []string, parentID, rootID string) bool {
	for _, p := range parents {
		if p == parentID {
			return true
		}
		if (parentID == rootID || parentID == "root") && (p == rootID || p == "root") {
			return true
		}
	}
	return false
}

func (r *reconciler) markScopesWithTrashedAncestors(tree *remoteTree) error {
	scopeByID := make(map[string]syncScope, len(r.scopes))
	needCheck := false
	for _, sc := range r.scopes {
		if sc.DriveID != "" {
			scopeByID[sc.DriveID] = sc
		}
		if !sc.IsRoot && !sc.IsShared && !sc.RemotelyTrashed && !tree.trashedScopeIDs[sc.DriveID] && sc.LocalSubdir != "" {
			if sc.RemoteParentID == "" || sc.RemoteParentID != "root" {
				needCheck = true
			}
		}
	}
	if !needCheck {
		return nil
	}

	rootID, err := r.client.GetRootID(r.ctx)
	if err != nil {
		return fmt.Errorf("syncer: resolve root ID for scope ancestor check: %w", err)
	}
	if rootID == "" {
		rootID = "root"
	}

	memo := make(map[string]bool)
	for _, sc := range r.scopes {
		if sc.IsRoot || sc.IsShared || sc.RemotelyTrashed || tree.trashedScopeIDs[sc.DriveID] || sc.LocalSubdir == "" {
			continue
		}
		startID := sc.RemoteParentID
		if startID == "" {
			if sc.ShortcutID != "" {
				startID = sc.ShortcutID
			} else {
				startID = sc.DriveID
			}
		}
		if startID == "" || startID == "root" || startID == rootID {
			continue
		}

		curID := startID
		allPrevWereScopes := true
		var chain []string
		visited := make(map[string]bool)
		trashedAncestor := false

		for hop := 0; hop < maxHierarchyDepth; hop++ {
			if curID == "" || curID == "root" || curID == rootID {
				break
			}
			if visited[curID] {
				trashedAncestor = true
				break
			}
			visited[curID] = true

			_, isScope := scopeByID[curID]
			if isScope && allPrevWereScopes {
				break
			}
			allPrevWereScopes = false

			if live, cached := memo[curID]; cached {
				if !live {
					trashedAncestor = true
				}
				break
			}
			if tree.trashedScopeIDs[curID] {
				trashedAncestor = true
				break
			}

			chain = append(chain, curID)
			pf, gErr := r.client.GetFile(r.ctx, curID)
			if gErr != nil {
				if isNotFoundOrForbidden(gErr) {
					trashedAncestor = true
					break
				}
				return fmt.Errorf("syncer: inspect ancestor %q for scope %q: %w", curID, sc.LocalSubdir, gErr)
			}
			if pf.Trashed {
				trashedAncestor = true
				break
			}
			curID = firstParent(pf.Parents)
		}

		for _, id := range chain {
			memo[id] = !trashedAncestor
		}
		if trashedAncestor {
			tree.trashedScopeIDs[sc.DriveID] = true
		}
	}
	return nil
}

func (r *reconciler) replaceSelectedFolderIDAfterRecovery(oldID, oldShortcutID, newID, newName, newParentID string) error {
	selected, err := r.store.ListSelectedFolders(r.ctx)
	if err != nil {
		return fmt.Errorf("syncer: list selected folders for recovery: %w", err)
	}
	changed := false
	updated := make([]model.SelectedFolder, 0, len(selected))
	for _, sf := range selected {
		cur := sf
		if sf.DriveID == oldID || (oldShortcutID != "" && sf.ShortcutID == oldShortcutID) {
			cur.DriveID = newID
			cur.ShortcutID = ""
			if newName != "" {
				cur.Name = newName
			}
			if newParentID != "" {
				cur.ParentID = newParentID
			}
			changed = true
		} else if sf.ParentID == oldID {
			cur.ParentID = newID
			changed = true
		}
		updated = append(updated, cur)
	}
	if changed {
		if err := r.store.ReplaceSelectedFolders(r.ctx, updated); err != nil {
			return fmt.Errorf("syncer: update selected folders after recovery: %w", err)
		}
	}
	return nil
}

// --- Step 1.5: Shallow-scope new local subfolder promotion & conflict detection ---

type shallowLocalCandidate struct {
	name    string
	relPath string
	absPath string
}

type remoteFolderChildMatch struct {
	driveID    string
	shortcutID string
	name       string
}

func folderConflictID(localRelPath string) string {
	sum := sha256.Sum256([]byte("folder-conflict:" + localRelPath))
	return hex.EncodeToString(sum[:12])
}

func isSelfOrAncestorOfAny(candidate string, active []string) bool {
	for _, a := range active {
		if a == candidate || strings.HasPrefix(a, candidate+"/") {
			return true
		}
	}
	return false
}

func (r *reconciler) reconcileShallowLocalSubfolders() error {
	existingConflicts, err := r.store.ListFolderConflicts(r.ctx)
	if err != nil {
		return fmt.Errorf("syncer: list folder conflicts: %w", err)
	}
	conflictsByPath := make(map[string]model.FolderConflict, len(existingConflicts))
	for _, c := range existingConflicts {
		conflictsByPath[c.LocalRelPath] = c
	}

	ignoredPaths, err := r.store.ListIgnoredLocalFolders(r.ctx)
	if err != nil {
		return fmt.Errorf("syncer: list ignored local folders: %w", err)
	}

	activeScopePaths := make([]string, 0, len(r.scopes))
	recursiveScopePaths := make([]string, 0, len(r.scopes))
	shallowParentIDs := make(map[string]bool)
	shallowScopes := make([]syncScope, 0)
	for _, sc := range r.scopes {
		if sc.RemotelyTrashed {
			continue
		}
		if sc.LocalSubdir != "" {
			activeScopePaths = append(activeScopePaths, sc.LocalSubdir)
			if sc.Recursive {
				recursiveScopePaths = append(recursiveScopePaths, sc.LocalSubdir)
			}
		}
		if !sc.IsRoot && !sc.Recursive && sc.DriveID != "" {
			shallowParentIDs[sc.DriveID] = true
			shallowScopes = append(shallowScopes, sc)
		}
	}

	// Clean up stale folder conflicts whose local dir was removed/moved or is now covered by an active scope.
	for _, c := range existingConflicts {
		stale := !shallowParentIDs[c.ParentDriveID] ||
			isCoveredByAny(c.LocalRelPath, recursiveScopePaths) ||
			isSelfOrAncestorOfAny(c.LocalRelPath, activeScopePaths)
		if !stale {
			abs, pathErr := r.safeAbsPath(c.LocalRelPath)
			if pathErr != nil {
				stale = true
			} else if info, statErr := os.Lstat(abs); statErr != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				stale = true
			}
		}
		if stale {
			if err := r.store.DeleteFolderConflict(r.ctx, c.ID); err != nil {
				return fmt.Errorf("syncer: delete stale folder conflict %q: %w", c.ID, err)
			}
			delete(conflictsByPath, c.LocalRelPath)
		}
	}

	// Clean up stale ignored_local_folders whose local directory no longer exists on disk.
	for p := range ignoredPaths {
		abs, pathErr := r.safeAbsPath(p)
		if pathErr != nil {
			continue
		}
		if info, statErr := os.Lstat(abs); errors.Is(statErr, os.ErrNotExist) || (statErr == nil && !info.IsDir()) {
			_ = r.store.DeleteIgnoredLocalFolder(r.ctx, p)
			delete(ignoredPaths, p)
		}
	}

	if len(shallowScopes) == 0 {
		return nil
	}

	for _, scope := range shallowScopes {
		var scopeAbs string
		if scope.LocalSubdir == "" {
			scopeAbs = filepath.Clean(r.cfg.LocalRoot)
		} else {
			scopeAbs, err = r.safeAbsPath(scope.LocalSubdir)
			if err != nil {
				return err
			}
		}

		entries, err := os.ReadDir(scopeAbs)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return fmt.Errorf("syncer: read shallow scope %q: %w", scope.LocalSubdir, err)
		}

		var candidates []shallowLocalCandidate
		for _, d := range entries {
			if err := r.ctx.Err(); err != nil {
				return err
			}
			if d.Type()&os.ModeSymlink != 0 || !d.IsDir() {
				continue
			}
			name := d.Name()
			candRel := joinRel(scope.LocalSubdir, name)
			if candRel == "" || r.matcher.Match(candRel, true) {
				continue
			}
			if ignoredPaths[candRel] {
				continue
			}
			if _, exists := r.localDirs[candRel]; exists {
				continue
			}
			if _, hasID := r.pathToFolderID[candRel]; hasID {
				continue
			}
			if r.baseByPath[candRel] != nil {
				continue
			}
			if r.remote != nil && r.remote.byPath[candRel] != nil {
				continue
			}
			if isCoveredByAny(candRel, recursiveScopePaths) || isSelfOrAncestorOfAny(candRel, activeScopePaths) {
				continue
			}
			candAbs, err := r.safeAbsPath(candRel)
			if err != nil {
				return err
			}
			candidates = append(candidates, shallowLocalCandidate{
				name:    name,
				relPath: candRel,
				absPath: candAbs,
			})
		}

		if len(candidates) == 0 {
			continue
		}

		sort.Slice(candidates, func(i, j int) bool {
			return candidates[i].name < candidates[j].name
		})

		remoteChildren, err := r.client.ListFolderChildren(r.ctx, scope.DriveID)
		if err != nil {
			return fmt.Errorf("syncer: list remote children of shallow scope %q: %w", scope.LocalSubdir, err)
		}
		remoteByName := make(map[string]remoteFolderChildMatch)
		for _, child := range remoteChildren {
			if child.Trashed {
				continue
			}
			var match remoteFolderChildMatch
			switch child.MimeType {
			case drive.FolderMimeType:
				match = remoteFolderChildMatch{
					driveID: child.ID,
					name:    child.Name,
				}
			case drive.ShortcutMimeType:
				if child.ShortcutTarget != nil &&
					child.ShortcutTarget.TargetMimeType == drive.FolderMimeType &&
					child.ShortcutTarget.TargetID != "" {
					match = remoteFolderChildMatch{
						driveID:    child.ShortcutTarget.TargetID,
						shortcutID: child.ID,
						name:       child.Name,
					}
				}
			}
			if match.driveID == "" {
				continue
			}
			sanitized := fsutil.SanitizeFilename(child.Name)
			if _, exists := remoteByName[sanitized]; !exists {
				remoteByName[sanitized] = match
			}
			if _, exists := remoteByName[child.Name]; !exists {
				remoteByName[child.Name] = match
			}
		}

		rawParent := scope.RawLocalSubdir
		if rawParent == "" && !scope.IsRoot {
			rawParent = stripOriginPrefix(scope.LocalSubdir, r.accountEmail, scope.IsShared)
		}

		for _, cand := range candidates {
			if err := r.ctx.Err(); err != nil {
				return err
			}
			rawSubdir := normalizeScopeSubdir(joinRel(rawParent, cand.name), cand.name)

			match, existsRemotely := remoteByName[cand.name]
			if !existsRemotely {
				match, existsRemotely = remoteByName[fsutil.SanitizeFilename(cand.name)]
			}

			if existsRemotely {
				conflict := model.FolderConflict{
					ID:               folderConflictID(cand.relPath),
					LocalRelPath:     cand.relPath,
					LocalSubdir:      rawSubdir,
					FolderName:       cand.name,
					ParentDriveID:    scope.DriveID,
					RemoteDriveID:    match.driveID,
					RemoteShortcutID: match.shortcutID,
					IsShared:         scope.IsShared,
					DetectedAt:       r.now(),
				}
				prev, hadPrev := conflictsByPath[cand.relPath]
				if err := r.store.UpsertFolderConflict(r.ctx, conflict); err != nil {
					return fmt.Errorf("syncer: persist folder conflict %q: %w", cand.relPath, err)
				}
				conflictsByPath[cand.relPath] = conflict
				if !hadPrev || prev.RemoteDriveID != match.driveID {
					r.recordActivity("conflict", cand.relPath,
						fmt.Sprintf("Conflito de pasta: %q já existe no Google Drive. Resolva manualmente renomeando a pasta local ou sincronizando a pasta existente.", cand.name))
				}
				continue
			}

			// No remote folder with this name exists: clear any stale conflict, create remotely,
			// register as a recursive SelectedFolder, and scan its subtree for immediate upload.
			if prev, hadPrev := conflictsByPath[cand.relPath]; hadPrev {
				if err := r.store.DeleteFolderConflict(r.ctx, prev.ID); err != nil {
					return fmt.Errorf("syncer: clear resolved folder conflict %q: %w", prev.ID, err)
				}
				delete(conflictsByPath, cand.relPath)
			}

			created, err := r.client.CreateFolder(r.ctx, cand.name, scope.DriveID)
			if err != nil {
				r.recordItemError("folder:"+cand.relPath, cand.relPath, fmt.Errorf("syncer: create remote subfolder %q: %w", cand.relPath, err))
				continue
			}

			sf := model.SelectedFolder{
				DriveID:     created.ID,
				Name:        created.Name,
				ParentID:    scope.DriveID,
				IsShared:    scope.IsShared,
				LocalSubdir: rawSubdir,
				Recursive:   true,
			}
			if err := r.store.UpsertSelectedFolder(r.ctx, sf); err != nil {
				return fmt.Errorf("syncer: persist promoted subfolder %q: %w", cand.relPath, err)
			}

			node := model.SyncNode{
				DriveID:       created.ID,
				ParentDriveID: scope.DriveID,
				LocalRelPath:  cand.relPath,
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

			r.scopes = append(r.scopes, syncScope{
				DriveID:        created.ID,
				Name:           created.Name,
				LocalSubdir:    cand.relPath,
				RawLocalSubdir: rawSubdir,
				RemoteName:     created.Name,
				RemoteParentID: scope.DriveID,
				IsShared:       scope.IsShared,
				Recursive:      true,
			})
			r.scopesModified = true
			activeScopePaths = append(activeScopePaths, cand.relPath)
			recursiveScopePaths = append(recursiveScopePaths, cand.relPath)

			r.pathToFolderID[cand.relPath] = created.ID
			r.handledDriveIDs[created.ID] = true
			r.handledLocalPaths[cand.relPath] = true
			if r.remote != nil {
				r.remote.scopeRootIDs[created.ID] = true
			}

			if err := r.scanLocalDir(cand.absPath, r.localDirs, r.localFiles); err != nil {
				return fmt.Errorf("syncer: scan promoted local subfolder %q: %w", cand.relPath, err)
			}

			r.recordActivity("folder_upload", cand.relPath,
				"Nova subpasta local criada no Google Drive e incluída na sincronização (com subpastas)")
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
			r.recordActivity("folder_download", rf.RelPath, "Pasta criada localmente")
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
					oldAbs, err := r.safeAbsPath(oldRel)
					if err != nil {
						return err
					}
					newAbs, err := r.safeAbsPath(rf.RelPath)
					if err != nil {
						return err
					}
					r.suppress(oldRel)
					r.suppressDirChain(rf.RelPath)
					if err := os.Rename(oldAbs, newAbs); err != nil {
						return fmt.Errorf("syncer: rename local folder %q -> %q: %w", oldRel, rf.RelPath, err)
					}
					r.remapLocalPrefix(oldRel, rf.RelPath)
					if err := r.remapBaselinePrefix(oldRel, rf.RelPath); err != nil {
						return err
					}
				} else {
					if err := r.mergeLocalFolder(oldRel, rf.RelPath); err != nil {
						return err
					}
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
			r.recordActivity("move", rf.RelPath, fmt.Sprintf("Pasta movida/renomeada localmente (de %q)", oldRel))
			continue
		}

		// Same path in baseline and remote: check if folder is ignored or deleted locally.
		if r.matcher.Match(b.LocalRelPath, true) {
			if err := r.store.DeleteNodesByPathPrefix(r.ctx, b.LocalRelPath); err != nil {
				return fmt.Errorf("syncer: delete ignored folder baseline %q: %w", b.LocalRelPath, err)
			}
			r.markSubtreeHandled(b.LocalRelPath)
			continue
		}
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

		if b.ParentDriveID != rf.ParentDriveID || b.ShortcutTarget != rf.ShortcutID ||
			b.RemoteVersion != rf.File.Version || !b.RemoteMtime.UTC().Equal(rf.File.ModifiedTime.UTC()) {
			updated := *b
			updated.ParentDriveID = rf.ParentDriveID
			updated.Name = rf.File.Name
			updated.RemoteMtime = rf.File.ModifiedTime
			updated.RemoteVersion = rf.File.Version
			updated.ShortcutTarget = rf.ShortcutID
			updated.LastSyncedAt = r.now()
			if err := r.upsertBaseline(updated); err != nil {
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
		if r.matcher.Match(b.LocalRelPath, true) {
			if err := r.store.DeleteNodesByPathPrefix(r.ctx, b.LocalRelPath); err != nil {
				return err
			}
			r.markSubtreeHandled(b.LocalRelPath)
			continue
		}
		_, localExists := r.localDirs[b.LocalRelPath]
		if !localExists {
			if err := r.store.DeleteNodeByDriveID(r.ctx, b.DriveID); err != nil {
				return err
			}
			r.handledDriveIDs[b.DriveID] = true
			r.recordActivity("sync", b.LocalRelPath, "Removido do índice (ausente local e remotamente)")
			continue
		}

		hasLocalEdits, err := r.localSubtreeHasChanges(b.LocalRelPath)
		if err != nil {
			return err
		}
		if !hasLocalEdits {
			abs, err := r.safeAbsPath(b.LocalRelPath)
			if err != nil {
				return err
			}
			r.suppressSubtree(b.LocalRelPath)
			if _, err := trashPath(abs, r.trashHome); err != nil && !errors.Is(err, os.ErrNotExist) {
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
		if _, err := r.createRemoteFolderAndTrack(l.RelPath, parentID); err != nil {
			return err
		}
	}

	return nil
}

func (r *reconciler) createRemoteFolderAndTrack(relPath, parentID string) (string, error) {
	name := filepath.Base(relPath)
	created, err := r.client.CreateFolder(r.ctx, name, parentID)
	if err != nil {
		return "", fmt.Errorf("syncer: create remote folder %q: %w", relPath, err)
	}
	node := model.SyncNode{
		DriveID:       created.ID,
		ParentDriveID: parentID,
		LocalRelPath:  relPath,
		Name:          created.Name,
		MimeType:      drive.FolderMimeType,
		IsFolder:      true,
		RemoteMtime:   created.ModifiedTime,
		RemoteVersion: created.Version,
		LastSyncedAt:  r.now(),
	}
	if err := r.upsertBaseline(node); err != nil {
		return "", err
	}
	r.pathToFolderID[relPath] = created.ID
	r.handledDriveIDs[created.ID] = true
	r.handledLocalPaths[relPath] = true
	r.recordActivity("folder_upload", relPath, "Pasta criada no Google Drive")
	return created.ID, nil
}

type folderFileSig struct {
	size int64
	md5  string
}

func (r *reconciler) reconcileLocalFolderRenames() error {
	vanishedIDs := make([]string, 0)
	for _, b := range r.baseByID {
		if !b.IsFolder || r.isRootScopeID(b.DriveID) || r.remote.trashedScopeIDs[b.DriveID] || r.handledDriveIDs[b.DriveID] {
			continue
		}
		if _, localExists := r.localDirs[b.LocalRelPath]; localExists {
			continue
		}
		rf, existsRemotely := r.remote.foldersByID[b.DriveID]
		if !existsRemotely || rf.File.Trashed {
			continue
		}
		if rf.RelPath != b.LocalRelPath || r.remoteSubtreeChanged(b, rf) {
			continue
		}
		vanishedIDs = append(vanishedIDs, b.DriveID)
	}
	if len(vanishedIDs) == 0 {
		return nil
	}

	// Process shallowest vanished folders first so ancestor renames remap nested folders first.
	sort.Slice(vanishedIDs, func(i, j int) bool {
		bi, bj := r.baseByID[vanishedIDs[i]], r.baseByID[vanishedIDs[j]]
		di, dj := pathDepth(bi.LocalRelPath), pathDepth(bj.LocalRelPath)
		if di != dj {
			return di < dj
		}
		return bi.LocalRelPath < bj.LocalRelPath
	})

	md5Cache := make(map[string]string)

	for _, driveID := range vanishedIDs {
		cur := r.baseByID[driveID]
		if cur == nil || r.handledDriveIDs[cur.DriveID] {
			continue
		}
		if _, localExists := r.localDirs[cur.LocalRelPath]; localExists {
			continue
		}
		rf := r.remote.foldersByID[cur.DriveID]
		if rf == nil || rf.RelPath != cur.LocalRelPath {
			continue
		}

		cands := r.candidateNewLocalDirs()
		if len(cands) == 0 {
			continue
		}

		sig := r.baselineFolderFileSignature(cur.LocalRelPath)
		var targetRel string

		if len(sig) > 0 {
			var matchingCands []string
			for _, candRel := range cands {
				matched, err := r.countMatchingSignature(candRel, sig, md5Cache)
				if err != nil {
					return err
				}
				if matched*100 >= len(sig)*60 {
					matchingCands = append(matchingCands, candRel)
				}
			}
			if len(matchingCands) != 1 {
				continue
			}
			targetRel = matchingCands[0]

			// Ensure no other unhandled non-descendant vanished folder also matches targetRel.
			ambiguous := false
			for _, otherID := range vanishedIDs {
				if otherID == cur.DriveID || r.handledDriveIDs[otherID] {
					continue
				}
				other := r.baseByID[otherID]
				if other == nil || isUnderPrefix(other.LocalRelPath, cur.LocalRelPath) {
					continue
				}
				if _, exists := r.localDirs[other.LocalRelPath]; exists {
					continue
				}
				otherSig := r.baselineFolderFileSignature(other.LocalRelPath)
				if len(otherSig) == 0 {
					continue
				}
				matched, err := r.countMatchingSignature(targetRel, otherSig, md5Cache)
				if err != nil {
					return err
				}
				if matched*100 >= len(otherSig)*60 {
					ambiguous = true
					break
				}
			}
			if ambiguous {
				continue
			}
		} else {
			// Empty folder (0 descendant files): match 1:1 only if exactly 1 empty folder
			// vanished and 1 empty folder appeared in the exact same parent directory.
			parent := parentRel(cur.LocalRelPath)
			vanishedEmptyCount := 0
			for _, otherID := range vanishedIDs {
				if r.handledDriveIDs[otherID] {
					continue
				}
				other := r.baseByID[otherID]
				if other == nil {
					continue
				}
				if _, exists := r.localDirs[other.LocalRelPath]; exists {
					continue
				}
				if parentRel(other.LocalRelPath) == parent && len(r.baselineFolderFileSignature(other.LocalRelPath)) == 0 {
					vanishedEmptyCount++
				}
			}
			var newEmptyInParent []string
			for _, candRel := range cands {
				if parentRel(candRel) == parent && !r.localDirHasDescendantFiles(candRel) {
					newEmptyInParent = append(newEmptyInParent, candRel)
				}
			}
			if vanishedEmptyCount != 1 || len(newEmptyInParent) != 1 {
				continue
			}
			targetRel = newEmptyInParent[0]
		}

		oldRel := cur.LocalRelPath
		parentTarget := parentRel(targetRel)
		isSharedInPlaceRename := false
		if sc := r.findScopeByID(cur.DriveID); sc != nil && sc.IsShared && parentTarget == scopeBasePrefix(r.accountEmail, true) {
			isSharedInPlaceRename = true
		}

		newParentID := r.pathToFolderID[parentTarget]
		if newParentID == "" {
			if parentTarget == scopeBasePrefix(r.accountEmail, false) {
				rootID, rErr := r.client.GetRootID(r.ctx)
				if rErr != nil {
					return fmt.Errorf("syncer: resolve root ID for folder rename %q: %w", targetRel, rErr)
				}
				newParentID = rootID
			} else if isSharedInPlaceRename {
				newParentID = cur.ParentDriveID
				if newParentID == "" && rf != nil {
					newParentID = firstParent(rf.File.Parents)
				}
			} else {
				var pErr error
				newParentID, pErr = r.ensureRemoteFolderID(parentTarget)
				if pErr != nil {
					return pErr
				}
			}
		}
		if newParentID == "" && !isSharedInPlaceRename {
			continue
		}

		oldParentID := cur.ParentDriveID
		if oldParentID == "" && rf != nil {
			oldParentID = firstParent(rf.File.Parents)
		}
		var addParent, removeParent string
		if newParentID != "" && oldParentID != "" && newParentID != oldParentID {
			addParent = newParentID
			removeParent = oldParentID
		}

		moveID := cur.DriveID
		if cur.ShortcutTarget != "" {
			moveID = cur.ShortcutTarget
		}
		updated, err := r.client.MoveOrRenameFile(r.ctx, moveID, filepath.Base(targetRel), addParent, removeParent)
		if err != nil {
			return fmt.Errorf("syncer: rename/move remote folder %q -> %q: %w", oldRel, targetRel, err)
		}

		r.promoteProbeSubtree(targetRel)
		if err := r.remapBaselinePrefix(oldRel, targetRel); err != nil {
			return err
		}
		r.remapRemotePrefix(oldRel, targetRel)

		if sc := r.findScopeByID(cur.DriveID); sc != nil && !sc.IsRoot {
			if err := r.updateSelectedFoldersAfterScopeRename(cur.DriveID, cur.ShortcutTarget, updated.Name, newParentID, oldRel, targetRel, sc.IsShared); err != nil {
				return err
			}
		} else {
			for _, childScope := range r.scopes {
				if !childScope.IsRoot && isUnderPrefix(childScope.LocalSubdir, oldRel) {
					if err := r.updateSelectedFoldersAfterScopeRename("", "", "", "", oldRel, targetRel, childScope.IsShared); err != nil {
						return err
					}
					break
				}
			}
		}

		node := *r.baseByID[cur.DriveID]
		node.Name = updated.Name
		if newParentID != "" {
			node.ParentDriveID = newParentID
		}
		node.LocalRelPath = targetRel
		node.RemoteMtime = updated.ModifiedTime
		node.RemoteVersion = updated.Version
		node.LastSyncedAt = r.now()
		if err := r.upsertBaseline(node); err != nil {
			return err
		}

		if remFolder := r.remote.foldersByID[cur.DriveID]; remFolder != nil {
			remFolder.File.Name = updated.Name
			if newParentID != "" {
				remFolder.ParentDriveID = newParentID
			}
			remFolder.RelPath = targetRel
			remFolder.File.ModifiedTime = updated.ModifiedTime
			remFolder.File.Version = updated.Version
		}

		r.pathToFolderID[targetRel] = cur.DriveID
		r.handledDriveIDs[cur.DriveID] = true
		r.handledLocalPaths[targetRel] = true
		r.recordActivity("move", targetRel, fmt.Sprintf("Pasta movida/renomeada no Drive (de %q)", oldRel))
	}

	return nil
}

func (r *reconciler) findScopeByID(driveID string) *syncScope {
	for i := range r.scopes {
		if r.scopes[i].DriveID == driveID {
			return &r.scopes[i]
		}
	}
	return nil
}

func (r *reconciler) candidateNewLocalDirs() []string {
	cands := make([]string, 0)
	seen := make(map[string]bool)
	addFrom := func(m map[string]*localItem) {
		for rel := range m {
			if seen[rel] || r.handledLocalPaths[rel] {
				continue
			}
			if _, hasID := r.pathToFolderID[rel]; hasID {
				continue
			}
			if _, hasBase := r.baseByPath[rel]; hasBase {
				continue
			}
			if _, hasRemote := r.remote.byPath[rel]; hasRemote {
				continue
			}
			seen[rel] = true
			cands = append(cands, rel)
		}
	}
	addFrom(r.localDirs)
	addFrom(r.probeDirs)
	sort.Slice(cands, func(i, j int) bool {
		di, dj := pathDepth(cands[i]), pathDepth(cands[j])
		if di != dj {
			return di < dj
		}
		return cands[i] < cands[j]
	})
	return cands
}

func (r *reconciler) baselineFolderFileSignature(folderPrefix string) map[string]folderFileSig {
	sig := make(map[string]folderFileSig)
	prefixSlash := folderPrefix + "/"
	for _, b := range r.baseByID {
		if b.IsFolder || !strings.HasPrefix(b.LocalRelPath, prefixSlash) || b.LocalMD5 == "" {
			continue
		}
		subRel := strings.TrimPrefix(b.LocalRelPath, prefixSlash)
		sig[subRel] = folderFileSig{size: b.LocalSize, md5: b.LocalMD5}
	}
	return sig
}

func (r *reconciler) countMatchingSignature(candRel string, sig map[string]folderFileSig, md5Cache map[string]string) (int, error) {
	matched := 0
	for subRel, want := range sig {
		key := candRel + "/" + subRel
		locFile := r.localFiles[key]
		if locFile == nil && r.probeFiles != nil {
			locFile = r.probeFiles[key]
		}
		if locFile == nil || locFile.Size != want.size {
			continue
		}
		gotMD5, cached := md5Cache[locFile.AbsPath]
		if !cached {
			var err error
			gotMD5, _, err = fsutil.HashFileMD5(locFile.AbsPath)
			if err != nil {
				return 0, err
			}
			md5Cache[locFile.AbsPath] = gotMD5
		}
		if gotMD5 == want.md5 {
			matched++
		}
	}
	return matched, nil
}

func (r *reconciler) localDirHasDescendantFiles(dirRel string) bool {
	prefixSlash := dirRel + "/"
	for rel := range r.localFiles {
		if strings.HasPrefix(rel, prefixSlash) {
			return true
		}
	}
	for rel := range r.probeFiles {
		if strings.HasPrefix(rel, prefixSlash) {
			return true
		}
	}
	return false
}

func (r *reconciler) ensureRemoteFolderID(relPath string) (string, error) {
	if id, ok := r.pathToFolderID[relPath]; ok && id != "" {
		return id, nil
	}
	if relPath == "" {
		return "", nil
	}
	if rf, ok := r.remote.byPath[relPath]; ok && rf.IsFolder && !rf.File.Trashed {
		r.pathToFolderID[relPath] = rf.File.ID
		return rf.File.ID, nil
	}
	parentID, err := r.ensureRemoteFolderID(parentRel(relPath))
	if err != nil {
		return "", err
	}
	if parentID == "" {
		return "", nil
	}
	return r.createRemoteFolderAndTrack(relPath, parentID)
}

func (r *reconciler) mergeLocalFolder(oldRel, newRel string) error {
	srcAbs, err := r.safeAbsPath(oldRel)
	if err != nil {
		return err
	}
	dstAbs, err := r.safeAbsPath(newRel)
	if err != nil {
		return err
	}
	if err := r.mergeLocalDirContents(srcAbs, dstAbs); err != nil {
		return err
	}
	r.suppress(oldRel)
	_ = os.Remove(srcAbs)

	deleteLocalPrefix := func(prefix string) {
		for rel := range r.localDirs {
			if isUnderPrefix(rel, prefix) {
				delete(r.localDirs, rel)
			}
		}
		for rel := range r.localFiles {
			if isUnderPrefix(rel, prefix) {
				delete(r.localFiles, rel)
			}
		}
	}
	deleteLocalPrefix(oldRel)
	deleteLocalPrefix(newRel)

	if err := r.scanLocalDir(dstAbs, r.localDirs, r.localFiles); err != nil {
		return fmt.Errorf("syncer: rescan merged folder %q: %w", newRel, err)
	}
	return nil
}

func (r *reconciler) mergeLocalDirContents(srcAbs, dstAbs string) error {
	entries, err := os.ReadDir(srcAbs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("syncer: read dir %q for merge: %w", r.relPath(srcAbs), err)
	}
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		srcChild := filepath.Join(srcAbs, entry.Name())
		if srcChild == dstAbs {
			continue
		}
		dstChild := filepath.Join(dstAbs, entry.Name())
		srcRel := r.relPath(srcChild)
		dstRel := r.relPath(dstChild)

		dstInfo, statErr := os.Lstat(dstChild)
		if errors.Is(statErr, os.ErrNotExist) {
			r.suppress(srcRel)
			r.suppress(dstRel)
			if err := os.Rename(srcChild, dstChild); err != nil {
				return fmt.Errorf("syncer: move %q -> %q: %w", srcRel, dstRel, err)
			}
			continue
		}
		if statErr != nil {
			return fmt.Errorf("syncer: stat merge target %q: %w", dstRel, statErr)
		}
		if dstInfo.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("syncer: refusing symlink merge target %q", dstRel)
		}

		if entry.IsDir() && dstInfo.IsDir() {
			if err := r.mergeLocalDirContents(srcChild, dstChild); err != nil {
				return err
			}
			r.suppress(srcRel)
			_ = os.Remove(srcChild)
			continue
		}

		conflictAbs := fsutil.ConflictPath(dstChild, "conflito", r.now())
		conflictRel := r.relPath(conflictAbs)
		safeConflictAbs, pathErr := r.safeAbsPath(conflictRel)
		if pathErr != nil {
			return pathErr
		}
		conflictAbs = safeConflictAbs
		r.suppress(srcRel)
		r.suppress(dstRel)
		r.suppress(conflictRel)
		if err := os.Rename(dstChild, conflictAbs); err != nil {
			return fmt.Errorf("syncer: preserve conflicting target %q -> %q: %w", dstRel, conflictRel, err)
		}
		if err := os.Rename(srcChild, dstChild); err != nil {
			return fmt.Errorf("syncer: move %q -> %q after conflict backup: %w", srcRel, dstRel, err)
		}
		r.recordActivity("conflict", dstRel,
			fmt.Sprintf("Conflito ao mesclar pasta: arquivo local existente preservado em %q", filepath.Base(conflictAbs)))
	}
	return nil
}

// --- Step 3: File reconciliation (3-way merge) ---

func (r *reconciler) estimateDownloadBytes() int64 {
	var total int64
	for _, rem := range r.remote.filesByID {
		if rem == nil || rem.IsWorkspace || rem.File.Trashed || rem.File.Size <= 0 {
			continue
		}
		if r.handledDriveIDs[rem.File.ID] || r.skipKeys[rem.File.ID] {
			continue
		}
		b := r.baseByID[rem.File.ID]
		loc := r.localFiles[rem.RelPath]
		if b == nil {
			if loc == nil {
				total += rem.File.Size
			}
			continue
		}
		if loc == nil || b.RemoteVersion != rem.File.Version {
			total += rem.File.Size
		}
	}
	return total
}

func (r *reconciler) reconcileFiles() error {
	// First detect local renames/moves so we call MoveOrRenameFile instead of delete+reupload.
	if err := r.reconcileLocalRenames(); err != nil {
		return err
	}

	if est := r.estimateDownloadBytes(); est > 0 && r.diskSpaceFn != nil {
		if avail, err := r.diskSpaceFn(r.cfg.LocalRoot); err == nil && avail >= 0 && est > avail {
			diskErr := &InsufficientDiskSpaceError{Estimated: est, Available: avail}
			r.recordActivity("warning", "", diskErr.Error())
			return diskErr
		}
	}

	// Estimate work items for progress reporting.
	r.progressDone = 0
	r.progressTotal = len(r.baseByID) + len(r.remote.filesByID) + len(r.localFiles)
	if r.progressFn != nil && r.progressTotal > 0 {
		r.progressFn("", 0, r.progressTotal)
	}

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
	baseFiles, toStage := r.orderBaseFilesForReconcile(baseFiles)
	if err := r.stageSwapCycleFiles(toStage); err != nil {
		return err
	}
	defer r.restoreRemainingStagedFiles()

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

		// Never treat an ignored file (e.g. .directory, .DS_Store) as locally deleted.
		if r.matcher.Match(b.LocalRelPath, false) {
			if err := r.store.DeleteNodeByDriveID(r.ctx, b.DriveID); err != nil {
				return err
			}
			r.handledDriveIDs[b.DriveID] = true
			r.handledLocalPaths[b.LocalRelPath] = true
			continue
		}

		rem := r.remote.filesByID[b.DriveID]
		loc := r.stagedLocal[b.DriveID]
		if loc == nil {
			loc = r.localFiles[b.LocalRelPath]
		}
		remoteGone := rem == nil || rem.File.Trashed

		if r.skipKeys[b.DriveID] {
			r.handledDriveIDs[b.DriveID] = true
			r.handledLocalPaths[b.LocalRelPath] = true
			if rem != nil {
				r.handledLocalPaths[rem.RelPath] = true
			}
			continue
		}

		switch {
		case loc == nil && remoteGone:
			// Both deleted -> drop baseline.
			if err := r.store.DeleteNodeByDriveID(r.ctx, b.DriveID); err != nil {
				return err
			}
			r.handledDriveIDs[b.DriveID] = true
			r.markSucceeded(b.DriveID)
			r.recordActivity("sync", b.LocalRelPath, "Removido do índice (ausente local e remotamente)")

		case loc == nil && !remoteGone:
			// Local deleted, remote present.
			rChanged := remoteChanged(b, &rem.File) || rem.RelPath != b.LocalRelPath
			if !rChanged {
				if err := r.client.TrashFile(r.ctx, b.DriveID); err != nil && !drive.IsNotFound(err) {
					if r.ctx.Err() != nil {
						return r.ctx.Err()
					}
					r.recordItemError(b.DriveID, b.LocalRelPath, fmt.Errorf("syncer: trash remote file %q: %w", b.LocalRelPath, err))
					r.handledDriveIDs[b.DriveID] = true
					r.handledLocalPaths[rem.RelPath] = true
					continue
				}
				if err := r.store.DeleteNodeByDriveID(r.ctx, b.DriveID); err != nil {
					return err
				}
				r.recordActivity("trash_remote", b.LocalRelPath, "Movido para a lixeira do Google Drive")
			} else {
				// Remote changed while local was deleted -> preserve remote edits.
				if err := r.pullRemoteFile(rem); err != nil {
					if r.ctx.Err() != nil {
						return r.ctx.Err()
					}
					r.recordItemError(b.DriveID, rem.RelPath, err)
					r.handledDriveIDs[b.DriveID] = true
					r.handledLocalPaths[rem.RelPath] = true
					continue
				}
			}
			r.markSucceeded(b.DriveID)
			r.handledDriveIDs[b.DriveID] = true
			r.handledLocalPaths[rem.RelPath] = true

		case loc != nil && remoteGone:
			// Remote trashed/removed, local present.
			lChanged, _, err := r.checkLocalChanged(b, loc)
			if err != nil {
				r.restoreFailedStagedFile(b)
				return err
			}
			if !lChanged {
				abs := loc.AbsPath
				if abs == "" {
					var pathErr error
					abs, pathErr = r.safeAbsPath(b.LocalRelPath)
					if pathErr != nil {
						r.restoreFailedStagedFile(b)
						r.recordItemError(b.DriveID, b.LocalRelPath, pathErr)
						r.handledDriveIDs[b.DriveID] = true
						r.handledLocalPaths[b.LocalRelPath] = true
						continue
					}
				}
				r.suppress(b.LocalRelPath)
				if _, err := trashPath(abs, r.trashHome); err != nil && !errors.Is(err, os.ErrNotExist) {
					if r.ctx.Err() != nil {
						r.restoreFailedStagedFile(b)
						return r.ctx.Err()
					}
					r.restoreFailedStagedFile(b)
					r.recordItemError(b.DriveID, b.LocalRelPath, fmt.Errorf("syncer: move local file %q to trash: %w", b.LocalRelPath, err))
					r.handledDriveIDs[b.DriveID] = true
					r.handledLocalPaths[b.LocalRelPath] = true
					continue
				}
				r.cleanupConsumedStagedFile(b.DriveID)
				if owner := r.claimedRelPaths[b.LocalRelPath]; owner == "" || owner == b.DriveID {
					delete(r.localFiles, b.LocalRelPath)
				}
				if err := r.store.DeleteNodeByDriveID(r.ctx, b.DriveID); err != nil {
					return err
				}
				r.recordActivity("trash_local", b.LocalRelPath, "Movido para a lixeira local")
			} else {
				// Local edited while remote was trashed -> re-upload local file to preserve edits.
				if err := r.store.DeleteNodeByDriveID(r.ctx, b.DriveID); err != nil {
					r.restoreFailedStagedFile(b)
					return err
				}
				parentID := r.pathToFolderID[parentRel(loc.RelPath)]
				if parentID != "" {
					if err := r.uploadNewLocalFile(loc, parentID); err != nil {
						if r.ctx.Err() != nil {
							r.restoreFailedStagedFile(b)
							return r.ctx.Err()
						}
						r.restoreFailedStagedFile(b)
						r.recordItemError(b.DriveID, loc.RelPath, err)
						r.handledDriveIDs[b.DriveID] = true
						r.handledLocalPaths[b.LocalRelPath] = true
						continue
					}
				}
				r.cleanupConsumedStagedFile(b.DriveID)
			}
			r.markSucceeded(b.DriveID)
			r.handledDriveIDs[b.DriveID] = true
			r.handledLocalPaths[b.LocalRelPath] = true

		default:
			// Both present (B != nil, L != nil, R != nil).
			if err := r.reconcileBothPresent(b, loc, rem); err != nil {
				if r.ctx.Err() != nil {
					r.restoreFailedStagedFile(b)
					return r.ctx.Err()
				}
				r.restoreFailedStagedFile(b)
				r.recordItemError(b.DriveID, rem.RelPath, err)
				r.handledDriveIDs[b.DriveID] = true
				r.handledLocalPaths[b.LocalRelPath] = true
				r.handledLocalPaths[rem.RelPath] = true
				continue
			}
			r.cleanupConsumedStagedFile(b.DriveID)
			r.markSucceeded(b.DriveID)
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
		if r.skipKeys[rem.File.ID] {
			r.handledDriveIDs[rem.File.ID] = true
			r.handledLocalPaths[rem.RelPath] = true
			continue
		}
		newRemotes = append(newRemotes, rem)
	}
	sort.Slice(newRemotes, func(i, j int) bool {
		return newRemotes[i].RelPath < newRemotes[j].RelPath
	})

	processNewRemote := func(rem *remoteItem) error {
		loc := r.localFiles[rem.RelPath]
		if loc == nil {
			// Remote new, local absent -> download/export/shortcut.
			return r.pullRemoteFile(rem)
		}
		// Both new at same path!
		r.handledLocalPaths[rem.RelPath] = true
		if !rem.IsWorkspace {
			if rem.File.MD5Checksum != "" {
				localMD5, size, err := fsutil.HashFileMD5(loc.AbsPath)
				if err != nil {
					return err
				}
				if localMD5 == rem.File.MD5Checksum {
					return r.adoptIdenticalLocalFile(rem, loc, localMD5, size)
				}
			}
			return r.resolveConflict(loc, rem)
		}
		return r.adoptOrResolveWorkspace(loc, rem)
	}

	var retryRemotes []*remoteItem
	for _, rem := range newRemotes {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		if r.handledDriveIDs[rem.File.ID] {
			continue
		}
		if err := processNewRemote(rem); err != nil {
			if r.ctx.Err() != nil {
				return r.ctx.Err()
			}
			// Move failed item to the end of the queue once so other files can proceed first.
			retryRemotes = append(retryRemotes, rem)
			r.handledDriveIDs[rem.File.ID] = true
			r.handledLocalPaths[rem.RelPath] = true
			continue
		}
		r.markSucceeded(rem.File.ID)
		r.handledDriveIDs[rem.File.ID] = true
		r.handledLocalPaths[rem.RelPath] = true
	}
	for _, rem := range retryRemotes {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		if err := processNewRemote(rem); err != nil {
			if r.ctx.Err() != nil {
				return r.ctx.Err()
			}
			r.recordItemError(rem.File.ID, rem.RelPath, err)
			continue
		}
		r.markSucceeded(rem.File.ID)
	}

	// Group 3: Local-new files (B == nil, R == nil, L != nil).
	newLocals := make([]*localItem, 0)
	for rel, loc := range r.localFiles {
		if r.handledLocalPaths[rel] {
			continue
		}
		if r.skipKeys["local:"+rel] {
			r.handledLocalPaths[rel] = true
			continue
		}
		newLocals = append(newLocals, loc)
	}
	sort.Slice(newLocals, func(i, j int) bool {
		return newLocals[i].RelPath < newLocals[j].RelPath
	})

	var retryLocals []*localItem
	for _, loc := range newLocals {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		parentID, ok := r.pathToFolderID[parentRel(loc.RelPath)]
		if !ok || parentID == "" {
			continue
		}
		key := "local:" + loc.RelPath
		if err := r.uploadNewLocalFile(loc, parentID); err != nil {
			if r.ctx.Err() != nil {
				return r.ctx.Err()
			}
			retryLocals = append(retryLocals, loc)
			r.handledLocalPaths[loc.RelPath] = true
			continue
		}
		r.markSucceeded(key)
		r.handledLocalPaths[loc.RelPath] = true
	}
	for _, loc := range retryLocals {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		parentID, ok := r.pathToFolderID[parentRel(loc.RelPath)]
		if !ok || parentID == "" {
			continue
		}
		key := "local:" + loc.RelPath
		if err := r.uploadNewLocalFile(loc, parentID); err != nil {
			if r.ctx.Err() != nil {
				return r.ctx.Err()
			}
			r.recordItemError(key, loc.RelPath, err)
			continue
		}
		r.markSucceeded(key)
	}

	return nil
}

func (r *reconciler) reconcileLocalRenames() error {
	// Candidate disappeared baseline files with unchanged remote.
	type vanishedCandidate struct {
		base *model.SyncNode
		rem  *remoteItem
	}
	bySize := make(map[int64][]*vanishedCandidate)
	zeroVanished := make([]*vanishedCandidate, 0)

	for _, b := range r.baseByID {
		if b.IsFolder || r.handledDriveIDs[b.DriveID] {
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

		if b.IsWorkspace {
			if r.cfg.WorkspaceMode != model.WorkspaceBidirectional ||
				b.ExportedFormat == "" || isDesktopExportFormat(b.ExportedFormat) ||
				b.LocalSize <= 0 || b.LocalMD5 == "" {
				continue
			}
			bySize[b.LocalSize] = append(bySize[b.LocalSize], &vanishedCandidate{base: b, rem: rem})
			continue
		}

		if b.LocalSize == 0 {
			zeroVanished = append(zeroVanished, &vanishedCandidate{base: b, rem: rem})
			continue
		}
		if b.LocalMD5 == "" {
			continue
		}
		bySize[b.LocalSize] = append(bySize[b.LocalSize], &vanishedCandidate{base: b, rem: rem})
	}

	if len(bySize) == 0 && len(zeroVanished) == 0 {
		return nil
	}

	// Candidate new local files (no baseline at path, no remote at path).
	newLocals := make([]*localItem, 0)
	zeroNew := make([]*localItem, 0)
	for rel, loc := range r.localFiles {
		if r.handledLocalPaths[rel] {
			continue
		}
		if _, hasBase := r.baseByPath[rel]; hasBase {
			continue
		}
		if _, hasRemote := r.remote.byPath[rel]; hasRemote {
			continue
		}
		if r.pathToFolderID[parentRel(rel)] == "" {
			continue
		}
		if loc.Size == 0 {
			zeroNew = append(zeroNew, loc)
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

		localMD5, _, err := fsutil.HashFileMD5(loc.AbsPath)
		if err != nil {
			return err
		}

		locExt := strings.ToLower(filepath.Ext(loc.RelPath))
		var matched *vanishedCandidate
		var newDriveName string
		for _, c := range cands {
			if r.handledDriveIDs[c.base.DriveID] || c.base.LocalMD5 != localMD5 {
				continue
			}
			if c.base.IsWorkspace {
				expectedExt := "." + strings.ToLower(c.base.ExportedFormat)
				if locExt != expectedExt {
					continue
				}
				stripped := strings.TrimSuffix(filepath.Base(loc.RelPath), filepath.Ext(loc.RelPath))
				if stripped == "" {
					continue
				}
				matched = c
				newDriveName = stripped
				break
			}
			matched = c
			newDriveName = filepath.Base(loc.RelPath)
			break
		}
		if matched == nil {
			continue
		}

		if err := r.applyRemoteMoveForLocalRename(matched.base, loc, newDriveName); err != nil {
			return err
		}
	}

	if len(zeroVanished) == 0 || len(zeroNew) == 0 {
		return nil
	}

	// Support 0-byte regular files when there is an unambiguous 1:1 vanished/new pair
	// in the same parent folder (or globally 1:1).
	vByParent := make(map[string][]*vanishedCandidate)
	for _, c := range zeroVanished {
		p := parentRel(c.base.LocalRelPath)
		vByParent[p] = append(vByParent[p], c)
	}
	nByParent := make(map[string][]*localItem)
	for _, loc := range zeroNew {
		p := parentRel(loc.RelPath)
		nByParent[p] = append(nByParent[p], loc)
	}
	parentKeys := make([]string, 0, len(vByParent))
	for p := range vByParent {
		parentKeys = append(parentKeys, p)
	}
	sort.Strings(parentKeys)
	for _, p := range parentKeys {
		vc := vByParent[p]
		nc := nByParent[p]
		if len(vc) == 1 && len(nc) == 1 {
			if err := r.applyRemoteMoveForLocalRename(vc[0].base, nc[0], filepath.Base(nc[0].RelPath)); err != nil {
				return err
			}
		}
	}

	var remVanished []*vanishedCandidate
	for _, c := range zeroVanished {
		if !r.handledDriveIDs[c.base.DriveID] {
			remVanished = append(remVanished, c)
		}
	}
	var remNew []*localItem
	for _, loc := range zeroNew {
		if !r.handledLocalPaths[loc.RelPath] {
			remNew = append(remNew, loc)
		}
	}
	if len(remVanished) == 1 && len(remNew) == 1 {
		if err := r.applyRemoteMoveForLocalRename(remVanished[0].base, remNew[0], filepath.Base(remNew[0].RelPath)); err != nil {
			return err
		}
	}

	return nil
}

func (r *reconciler) applyRemoteMoveForLocalRename(b *model.SyncNode, loc *localItem, newDriveName string) error {
	newParentID := r.pathToFolderID[parentRel(loc.RelPath)]
	if newParentID == "" {
		return nil
	}
	var addParent, removeParent string
	if newParentID != b.ParentDriveID {
		addParent = newParentID
		removeParent = b.ParentDriveID
	}

	r.reportProgress(loc.RelPath)
	updated, err := r.client.MoveOrRenameFile(r.ctx, b.DriveID, newDriveName, addParent, removeParent)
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
	r.claimRelPath(loc.RelPath, b.DriveID)
	r.recordActivity("move", loc.RelPath, fmt.Sprintf("Movido/renomeado no Drive (de %q)", b.LocalRelPath))
	return nil
}

func (r *reconciler) reconcileBothPresent(b *model.SyncNode, loc *localItem, rem *remoteItem) error {
	lChanged, localMD5, err := r.checkLocalChanged(b, loc)
	if err != nil {
		return err
	}
	rChanged := remoteChanged(b, &rem.File)
	if rem.IsWorkspace && !rChanged && b.ExportedFormat == fallbackDesktopFormat(rem.ExportedFormat) {
		rem.ExportedFormat = b.ExportedFormat
		fallbackRel := fallbackDesktopRelPath(rem.RelPath)
		if r.remote != nil {
			fallbackRel = r.allocateRemotePath(parentRel(rem.RelPath), filepath.Base(fallbackRel), rem.File.ID, r.remote)
		}
		rem.RelPath = fallbackRel
	}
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
		if rem.IsWorkspace && b.ExportedFormat == "desktop" {
			if upgraded, err := r.upgradeLegacyDesktopShortcutIcon(rem); err != nil || upgraded {
				return err
			}
		}
		r.claimRelPath(b.LocalRelPath, b.DriveID)
		if loc.MtimeUnix != b.LocalMtimeUnix || rem.File.Version > b.RemoteVersion {
			updated := *b
			updated.LocalMtimeUnix = loc.MtimeUnix
			if rem.File.Version > updated.RemoteVersion {
				updated.RemoteVersion = rem.File.Version
			}
			updated.LastSyncedAt = r.now()
			return r.upsertBaseline(updated)
		}
		return nil

	case !lChanged && (rChanged || formatChanged):
		// Regular file whose MD5 content is identical (either remote rename/move or
		// background Drive version/modifiedTime bump right after upload).
		if !formatChanged && !rem.IsWorkspace && rem.File.MD5Checksum != "" &&
			(rem.File.MD5Checksum == b.RemoteMD5 || rem.File.MD5Checksum == localMD5) {
			if remoteRenamed {
				return r.applyLocalRenameForRemote(b, loc, rem)
			}
			r.claimRelPath(b.LocalRelPath, b.DriveID)
			updated := *b
			updated.RemoteVersion = rem.File.Version
			updated.RemoteMtime = rem.File.ModifiedTime
			updated.RemoteMD5 = rem.File.MD5Checksum
			updated.LocalMtimeUnix = loc.MtimeUnix
			updated.LastSyncedAt = r.now()
			return r.upsertBaseline(updated)
		}

		if err := r.pullRemoteFile(rem); err != nil {
			return err
		}
		if rem.RelPath != b.LocalRelPath {
			r.cleanupVacatedLocalPath(b.LocalRelPath, b.DriveID)
		}
		return nil

	case lChanged && !rChanged:
		if !b.IsWorkspace {
			if remoteRenamed {
				if err := r.applyLocalRenameForRemote(b, loc, rem); err != nil {
					return err
				}
				if updatedBase := r.baseByID[b.DriveID]; updatedBase != nil {
					b = updatedBase
				}
				if updatedLoc := r.localFiles[rem.RelPath]; updatedLoc != nil {
					loc = updatedLoc
				}
			}
			return r.updateRegularRemote(b, loc, localMD5)
		}

		// Google Workspace file edited locally while unchanged remotely.
		if r.cfg.WorkspaceMode == model.WorkspaceShortcut || isDesktopExportFormat(b.ExportedFormat) {
			if formatChanged {
				if err := r.pullRemoteFile(rem); err != nil {
					return err
				}
				if rem.RelPath != b.LocalRelPath {
					r.cleanupVacatedLocalPath(b.LocalRelPath, b.DriveID)
				}
			} else if remoteRenamed {
				return r.applyLocalRenameForRemote(b, loc, rem)
			} else {
				r.claimRelPath(b.LocalRelPath, b.DriveID)
			}
			return nil
		}

		spec, hasSpec := drive.ResolveExportSpec(rem.File.MimeType, r.cfg.ExportFormat)
		if r.cfg.WorkspaceMode == model.WorkspaceBidirectional && hasSpec && spec.SupportsBidirectional && !formatChanged {
			if remoteRenamed {
				if err := r.applyLocalRenameForRemote(b, loc, rem); err != nil {
					return err
				}
				if updatedBase := r.baseByID[b.DriveID]; updatedBase != nil {
					b = updatedBase
				}
				if updatedLoc := r.localFiles[rem.RelPath]; updatedLoc != nil {
					loc = updatedLoc
				}
			}

			r.reportProgress(loc.RelPath)
			upRes, upErr := r.executeRaceCheckedUpload(loc.AbsPath, loc.RelPath, func(reader io.Reader, size int64) (*drive.RemoteFile, error) {
				return r.client.UpdateFileContent(r.ctx, b.DriveID, spec.ExportMime, reader, size)
			})
			if upErr != nil {
				return fmt.Errorf("syncer: update workspace file %q: %w", loc.RelPath, upErr)
			}

			node := *b
			node.LocalMD5 = upRes.uploadedMD5
			node.LocalSize = upRes.uploadedBytes
			node.LocalMtimeUnix = upRes.preMtimeUnix
			node.RemoteMtime = upRes.remoteFile.ModifiedTime
			node.RemoteVersion = upRes.remoteFile.Version
			node.LastSyncedAt = r.now()
			if err := r.upsertBaseline(node); err != nil {
				return err
			}
			r.claimRelPath(loc.RelPath, b.DriveID)
			r.recordActivity("upload", loc.RelPath, "Alteração enviada ao Google Workspace")
			return nil
		}

		// Download-only mode or non-bidirectional format (PDF, Drawing, etc.):
		// NEVER overwrite Drive and NEVER lose the user's local edit!
		return r.resolveConflict(loc, rem)

	default:
		// Both changed (lChanged && rChanged).
		if !b.IsWorkspace && rem.File.MD5Checksum != "" && localMD5 == rem.File.MD5Checksum {
			if remoteRenamed {
				return r.applyLocalRenameForRemote(b, loc, rem)
			}
			r.claimRelPath(b.LocalRelPath, b.DriveID)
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
	srcLogicalAbs, err := r.safeAbsPath(loc.RelPath)
	if err != nil {
		return err
	}
	srcAbs := loc.AbsPath
	if srcAbs == "" {
		srcAbs = srcLogicalAbs
	}
	dstAbs, err := r.safeAbsPath(rem.RelPath)
	if err != nil {
		return err
	}
	if err := r.ensureLocalDir(parentRel(rem.RelPath)); err != nil {
		return err
	}
	if dstAbs != srcAbs {
		dstInfo, statErr := os.Lstat(dstAbs)
		if statErr == nil {
			if err := validateRegularOverwriteTarget(rem.RelPath, dstInfo); err != nil {
				return err
			}
			if _, err := r.preserveConflictFile(rem.RelPath, dstAbs, "Conflito ao mover/renomear"); err != nil {
				return err
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("syncer: stat destination %q: %w", rem.RelPath, statErr)
		}
	}
	r.suppress(b.LocalRelPath)
	r.suppress(rem.RelPath)
	if err := os.Rename(srcAbs, dstAbs); err != nil {
		return fmt.Errorf("syncer: rename local file %q -> %q: %w", b.LocalRelPath, rem.RelPath, err)
	}
	mtime := loc.MtimeUnix
	size := loc.Size
	if st, err := os.Lstat(dstAbs); err == nil {
		mtime = st.ModTime().UnixNano()
		size = st.Size()
	}
	if owner := r.claimedRelPaths[b.LocalRelPath]; owner == "" || owner == b.DriveID {
		delete(r.localFiles, b.LocalRelPath)
	}
	locCopy := *loc
	locCopy.RelPath = rem.RelPath
	locCopy.AbsPath = dstAbs
	locCopy.Size = size
	locCopy.MtimeUnix = mtime
	r.localFiles[rem.RelPath] = &locCopy
	r.claimRelPath(rem.RelPath, b.DriveID)
	r.handledLocalPaths[rem.RelPath] = true

	node := *b
	node.LocalRelPath = rem.RelPath
	node.ParentDriveID = rem.ParentDriveID
	node.Name = rem.File.Name
	node.LocalSize = size
	node.LocalMtimeUnix = mtime
	node.RemoteMtime = rem.File.ModifiedTime
	node.RemoteVersion = rem.File.Version
	node.LastSyncedAt = r.now()
	if err := r.upsertBaseline(node); err != nil {
		return err
	}
	r.recordActivity("move", rem.RelPath, fmt.Sprintf("Movido/renomeado localmente (de %q)", b.LocalRelPath))
	return nil
}

// orderBaseFilesForReconcile topologically orders baseline files so that any file B
// vacating its LocalRelPath (via remote rename, disambiguation, or format switch) is
// processed before any file A whose target rem.RelPath is B.LocalRelPath.
// Pure directed cycles (e.g. A <-> B swaps) are broken by returning one member per cycle
// in toStage so its local file can be temporarily staged before the loop runs.
func (r *reconciler) orderBaseFilesForReconcile(baseFiles []*model.SyncNode) ([]*model.SyncNode, []*model.SyncNode) {
	if len(baseFiles) <= 1 {
		return baseFiles, nil
	}

	idxByLocalPath := make(map[string]int, len(baseFiles))
	canStage := make([]bool, len(baseFiles))
	for i, b := range baseFiles {
		if r.localFiles[b.LocalRelPath] == nil || r.skipKeys[b.DriveID] ||
			(b.IsWorkspace && r.cfg.WorkspaceMode == model.WorkspaceIgnore) ||
			r.matcher.Match(b.LocalRelPath, false) {
			continue
		}
		idxByLocalPath[b.LocalRelPath] = i
		canStage[i] = true
	}

	// dependents[bIdx] holds indices aIdx that must run AFTER bIdx.
	dependents := make([][]int, len(baseFiles))
	dependsOn := make([]int, len(baseFiles))
	for i := range dependsOn {
		dependsOn[i] = -1
	}
	inDegree := make([]int, len(baseFiles))
	hasEdges := false

	for aIdx, a := range baseFiles {
		if !canStage[aIdx] && r.skipKeys[a.DriveID] {
			continue
		}
		rem := r.remote.filesByID[a.DriveID]
		if rem == nil || rem.File.Trashed || rem.RelPath == a.LocalRelPath {
			continue
		}
		if bIdx, ok := idxByLocalPath[rem.RelPath]; ok && bIdx != aIdx {
			dependents[bIdx] = append(dependents[bIdx], aIdx)
			dependsOn[aIdx] = bIdx
			inDegree[aIdx]++
			hasEdges = true
		}
	}

	if !hasEdges {
		return baseFiles, nil
	}

	ordered := make([]*model.SyncNode, 0, len(baseFiles))
	inOrdered := make([]bool, len(baseFiles))
	ready := make([]int, 0, len(baseFiles))
	drainReady := func() {
		for head := 0; head < len(ready); head++ {
			idx := ready[head]
			if inOrdered[idx] {
				continue
			}
			inOrdered[idx] = true
			ordered = append(ordered, baseFiles[idx])
			for _, depIdx := range dependents[idx] {
				if inOrdered[depIdx] || inDegree[depIdx] <= 0 {
					continue
				}
				inDegree[depIdx]--
				if inDegree[depIdx] == 0 {
					ready = append(ready, depIdx)
				}
			}
		}
		ready = ready[:0]
	}

	for i, deg := range inDegree {
		if deg == 0 {
			ready = append(ready, i)
		}
	}
	drainReady()

	var toStage []*model.SyncNode
	for len(ordered) < len(baseFiles) {
		start := -1
		for i := range baseFiles {
			if !inOrdered[i] && inDegree[i] > 0 {
				start = i
				break
			}
		}
		if start < 0 {
			for i, b := range baseFiles {
				if !inOrdered[i] {
					inOrdered[i] = true
					ordered = append(ordered, b)
				}
			}
			break
		}

		// Walk dependencies backward until hitting a node on the directed cycle.
		seen := make(map[int]bool)
		cur := start
		for cur >= 0 && !seen[cur] && !inOrdered[cur] {
			seen[cur] = true
			cur = dependsOn[cur]
		}
		if cur < 0 || inOrdered[cur] {
			cur = start
		}

		if canStage[cur] {
			toStage = append(toStage, baseFiles[cur])
			for _, depIdx := range dependents[cur] {
				if inOrdered[depIdx] || inDegree[depIdx] <= 0 {
					continue
				}
				inDegree[depIdx]--
				if inDegree[depIdx] == 0 {
					ready = append(ready, depIdx)
				}
			}
		} else {
			inDegree[cur] = 0
			ready = append(ready, cur)
		}
		drainReady()
	}

	return ordered, toStage
}

func (r *reconciler) stageSwapCycleFiles(toStage []*model.SyncNode) error {
	for _, b := range toStage {
		origLoc := r.localFiles[b.LocalRelPath]
		if origLoc == nil {
			continue
		}
		origAbs, err := r.safeAbsPath(b.LocalRelPath)
		if err != nil {
			r.restoreRemainingStagedFiles()
			return err
		}
		tmp, err := os.CreateTemp(filepath.Dir(origAbs), ".driveway.tmp.swap.*")
		if err != nil {
			r.restoreRemainingStagedFiles()
			return fmt.Errorf("syncer: create swap staging file for %q: %w", b.LocalRelPath, err)
		}
		stageAbs := tmp.Name()
		_ = tmp.Close()
		stageRel := r.relPath(stageAbs)

		r.suppress(b.LocalRelPath)
		r.suppress(stageRel)
		if err := os.Rename(origAbs, stageAbs); err != nil {
			_ = os.Remove(stageAbs)
			r.restoreRemainingStagedFiles()
			return fmt.Errorf("syncer: stage swap file %q: %w", b.LocalRelPath, err)
		}

		stagedCopy := *origLoc
		stagedCopy.AbsPath = stageAbs
		r.stagedLocal[b.DriveID] = &stagedCopy
		delete(r.localFiles, b.LocalRelPath)
	}
	return nil
}

func (r *reconciler) cleanupConsumedStagedFile(driveID string) {
	staged := r.stagedLocal[driveID]
	if staged == nil {
		return
	}
	if staged.AbsPath != "" {
		_ = os.Remove(staged.AbsPath)
	}
	delete(r.stagedLocal, driveID)
}

func (r *reconciler) restoreFailedStagedFile(b *model.SyncNode) {
	staged := r.stagedLocal[b.DriveID]
	if staged == nil {
		return
	}
	delete(r.stagedLocal, b.DriveID)
	if staged.AbsPath == "" {
		return
	}
	if _, err := os.Lstat(staged.AbsPath); errors.Is(err, os.ErrNotExist) {
		return
	}
	origAbs, pathErr := r.safeAbsPath(b.LocalRelPath)
	if pathErr != nil {
		return
	}
	if _, statErr := os.Lstat(origAbs); errors.Is(statErr, os.ErrNotExist) {
		r.suppress(b.LocalRelPath)
		if err := os.Rename(staged.AbsPath, origAbs); err == nil {
			restored := *staged
			restored.AbsPath = origAbs
			r.localFiles[b.LocalRelPath] = &restored
			return
		}
	}
	conflictAbs := fsutil.ConflictPath(origAbs, "conflito", r.now())
	conflictRel := r.relPath(conflictAbs)
	if safeConflictAbs, pErr := r.safeAbsPath(conflictRel); pErr == nil {
		conflictAbs = safeConflictAbs
		r.suppress(conflictRel)
		if err := os.Rename(staged.AbsPath, conflictAbs); err == nil {
			if st, sErr := os.Lstat(conflictAbs); sErr == nil {
				r.localFiles[conflictRel] = &localItem{
					RelPath:   conflictRel,
					AbsPath:   conflictAbs,
					IsDir:     false,
					Size:      st.Size(),
					MtimeUnix: st.ModTime().UnixNano(),
				}
			}
			r.recordActivity("conflict", b.LocalRelPath,
				fmt.Sprintf("Arquivo local preservado em %q após falha na troca de nomes", filepath.Base(conflictAbs)))
			return
		}
	}
	_ = os.Remove(staged.AbsPath)
}

func (r *reconciler) restoreRemainingStagedFiles() {
	for driveID := range r.stagedLocal {
		if b := r.baseByID[driveID]; b != nil {
			r.restoreFailedStagedFile(b)
		} else {
			r.cleanupConsumedStagedFile(driveID)
		}
	}
}

func (r *reconciler) updateRegularRemote(b *model.SyncNode, loc *localItem, _ string) error {
	r.reportProgress(loc.RelPath)
	upRes, upErr := r.executeRaceCheckedUpload(loc.AbsPath, loc.RelPath, func(reader io.Reader, size int64) (*drive.RemoteFile, error) {
		contentMime := b.MimeType
		if contentMime == "" || contentMime == "application/octet-stream" {
			contentMime = detectContentMime(loc.RelPath)
		}
		return r.client.UpdateFileContent(r.ctx, b.DriveID, contentMime, reader, size)
	})
	if upErr != nil {
		return fmt.Errorf("syncer: update remote file %q: %w", loc.RelPath, upErr)
	}

	node := *b
	node.LocalMD5 = upRes.uploadedMD5
	node.LocalSize = upRes.uploadedBytes
	node.LocalMtimeUnix = upRes.preMtimeUnix
	node.RemoteMD5 = upRes.remoteFile.MD5Checksum
	if node.RemoteMD5 == "" {
		node.RemoteMD5 = upRes.uploadedMD5
	}
	node.RemoteMtime = upRes.remoteFile.ModifiedTime
	node.RemoteVersion = upRes.remoteFile.Version
	node.LastSyncedAt = r.now()
	if err := r.upsertBaseline(node); err != nil {
		return err
	}
	r.claimRelPath(loc.RelPath, b.DriveID)
	r.recordActivity("upload", loc.RelPath, "Enviado para o Google Drive")
	return nil
}

func (r *reconciler) adoptIdenticalLocalFile(rem *remoteItem, loc *localItem, localMD5 string, size int64) error {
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
		LocalMtimeUnix: loc.MtimeUnix,
		RemoteMtime:    rem.File.ModifiedTime,
		RemoteVersion:  rem.File.Version,
		LastSyncedAt:   r.now(),
	}
	if err := r.upsertBaseline(node); err != nil {
		return err
	}
	r.claimRelPath(rem.RelPath, rem.File.ID)
	r.recordActivity("sync", rem.RelPath, "Arquivo local já idêntico ao Drive (vinculado)")
	return nil
}

func (r *reconciler) adoptOrResolveWorkspace(loc *localItem, rem *remoteItem) error {
	localMD5, size, err := fsutil.HashFileMD5(loc.AbsPath)
	if err != nil {
		return err
	}

	if r.cfg.WorkspaceMode == model.WorkspaceShortcut || isDesktopExportFormat(rem.ExportedFormat) {
		content := r.buildWorkspaceDesktopShortcutContent(rem)
		sum := md5.Sum(content)
		if localMD5 == hex.EncodeToString(sum[:]) {
			return r.adoptIdenticalLocalFile(rem, loc, localMD5, size)
		}
		return r.resolveConflict(loc, rem)
	}

	spec, hasSpec := drive.ResolveExportSpec(rem.File.MimeType, r.cfg.ExportFormat)
	if !hasSpec {
		content := r.buildWorkspaceDesktopShortcutContent(rem)
		sum := md5.Sum(content)
		rem.ExportedFormat = "desktop"
		if localMD5 == hex.EncodeToString(sum[:]) {
			return r.adoptIdenticalLocalFile(rem, loc, localMD5, size)
		}
		return r.resolveConflict(loc, rem)
	}

	locAbs, err := r.safeAbsPath(loc.RelPath)
	if err != nil {
		return err
	}
	if err := r.ensureLocalDir(parentRel(rem.RelPath)); err != nil {
		return err
	}
	tmpAbs, exportedMD5, exportedSize, exportErr := r.exportWorkspaceToTemp(rem, spec, filepath.Dir(locAbs))
	if exportErr != nil {
		if r.ctx.Err() == nil && drive.IsPermanentExportError(exportErr) {
			return r.resolveConflict(loc, rem)
		}
		return fmt.Errorf("syncer: pull remote file %q (%s): %w", rem.RelPath, rem.File.ID, exportErr)
	}
	keepTmp := false
	defer func() {
		if !keepTmp && tmpAbs != "" {
			_ = os.Remove(tmpAbs)
		}
	}()

	sameContent := exportedMD5 == localMD5
	if !sameContent && isZipWorkspaceFormat(rem.ExportedFormat) {
		zipSame, zErr := zipContentEqual(locAbs, tmpAbs)
		if zErr == nil && zipSame {
			sameContent = true
		}
	}
	if sameContent {
		return r.adoptIdenticalLocalFile(rem, loc, localMD5, size)
	}

	keepTmp = true
	return r.resolveConflictWithExportedTemp(loc, rem, tmpAbs, exportedMD5, exportedSize)
}

func isZipWorkspaceFormat(ext string) bool {
	switch strings.ToLower(strings.TrimPrefix(ext, ".")) {
	case "odt", "ods", "odp", "docx", "xlsx", "pptx":
		return true
	default:
		return false
	}
}

type zipEntryDigest struct {
	name   string
	isDir  bool
	digest [32]byte
}

func zipContentEqual(pathA, pathB string) (bool, error) {
	entriesA, okA, err := readZipEntryDigests(pathA)
	if err != nil || !okA {
		return false, err
	}
	entriesB, okB, err := readZipEntryDigests(pathB)
	if err != nil || !okB {
		return false, err
	}
	if len(entriesA) != len(entriesB) {
		return false, nil
	}
	for i := range entriesA {
		if entriesA[i] != entriesB[i] {
			return false, nil
		}
	}
	return true, nil
}

func readZipEntryDigests(path string) ([]zipEntryDigest, bool, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, false, nil
	}
	defer func() { _ = zr.Close() }()

	out := make([]zipEntryDigest, 0, len(zr.File))
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || strings.HasSuffix(f.Name, "/") {
			out = append(out, zipEntryDigest{name: f.Name, isDir: true})
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, false, err
		}
		h := sha256.New()
		_, copyErr := io.Copy(h, rc)
		closeErr := rc.Close()
		if copyErr != nil {
			return nil, false, copyErr
		}
		if closeErr != nil {
			return nil, false, closeErr
		}
		var sum [32]byte
		copy(sum[:], h.Sum(nil))
		out = append(out, zipEntryDigest{name: f.Name, digest: sum})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].name != out[j].name {
			return out[i].name < out[j].name
		}
		return !out[i].isDir && out[j].isDir
	})
	return out, true, nil
}

func (r *reconciler) resolveConflict(loc *localItem, rem *remoteItem) error {
	return r.resolveConflictCore(loc, rem, "", "", 0)
}

func (r *reconciler) resolveConflictWithExportedTemp(loc *localItem, rem *remoteItem, tmpAbs, exportedMD5 string, exportedSize int64) error {
	return r.resolveConflictCore(loc, rem, tmpAbs, exportedMD5, exportedSize)
}

func (r *reconciler) resolveConflictCore(loc *localItem, rem *remoteItem, preExportedTmp, preExportedMD5 string, preExportedSize int64) error {
	srcLogicalAbs, err := r.safeAbsPath(loc.RelPath)
	if err != nil {
		if preExportedTmp != "" {
			_ = os.Remove(preExportedTmp)
		}
		return err
	}
	srcDiskAbs := loc.AbsPath
	if srcDiskAbs == "" {
		srcDiskAbs = srcLogicalAbs
	}

	now := r.now()
	conflictAbs := fsutil.ConflictPath(srcLogicalAbs, "conflito", now)
	conflictRel := r.relPath(conflictAbs)
	conflictAbs, err = r.safeAbsPath(conflictRel)
	if err != nil {
		if preExportedTmp != "" {
			_ = os.Remove(preExportedTmp)
		}
		return err
	}

	var art *fetchedRemoteArtifact
	if preExportedTmp != "" {
		dstAbs, pathErr := r.safeAbsPath(rem.RelPath)
		if pathErr != nil {
			_ = os.Remove(preExportedTmp)
			return pathErr
		}
		if err := r.ensureLocalDir(parentRel(rem.RelPath)); err != nil {
			_ = os.Remove(preExportedTmp)
			return err
		}
		art = &fetchedRemoteArtifact{
			targetRel: rem.RelPath,
			targetAbs: dstAbs,
			tmpAbs:    preExportedTmp,
			md5Hex:    preExportedMD5,
			size:      preExportedSize,
			action:    "export",
			detail:    fmt.Sprintf("Exportado como .%s", rem.ExportedFormat),
		}
	} else {
		r.reportProgress(rem.RelPath)
		art, err = r.fetchRemoteArtifact(rem)
		if err != nil {
			return fmt.Errorf("syncer: pull remote file %q (%s): %w", rem.RelPath, rem.File.ID, err)
		}
	}
	defer art.cleanup()

	// If the target path differs from the local file being moved to conflictAbs,
	// ensure destination is safe and preserve any unexpected file there before mutating srcDiskAbs.
	keepExisting := false
	if art.targetAbs != srcDiskAbs {
		keepExisting, err = r.prepareRemoteTargetPath(rem, art, false)
		if err != nil {
			return err
		}
	}

	r.suppress(loc.RelPath)
	r.suppress(art.targetRel)
	r.suppress(conflictRel)

	if err := os.Rename(srcDiskAbs, conflictAbs); err != nil {
		return fmt.Errorf("syncer: move conflicted local file %q -> %q: %w", loc.RelPath, conflictRel, err)
	}
	if owner := r.claimedRelPaths[loc.RelPath]; owner == "" || owner == rem.File.ID {
		delete(r.localFiles, loc.RelPath)
	}
	st, err := os.Lstat(conflictAbs)
	if err != nil {
		return fmt.Errorf("syncer: stat conflict file %q: %w", conflictRel, err)
	}
	conflictLocal := &localItem{
		RelPath:   conflictRel,
		AbsPath:   conflictAbs,
		Size:      st.Size(),
		MtimeUnix: st.ModTime().UnixNano(),
	}
	r.localFiles[conflictRel] = conflictLocal
	r.handledLocalPaths[conflictRel] = true

	if err := r.commitRemoteArtifact(rem, art, keepExisting); err != nil {
		return err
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

const fallbackDesktopPrefix = "desktop:"

func fallbackDesktopFormat(targetFmt string) string {
	if targetFmt == "" {
		return "desktop"
	}
	return fallbackDesktopPrefix + targetFmt
}

func isDesktopExportFormat(f string) bool {
	return f == "desktop" || strings.HasPrefix(f, fallbackDesktopPrefix)
}

func fallbackDesktopRelPath(relPath string) string {
	ext := filepath.Ext(relPath)
	stem := strings.TrimSuffix(relPath, ext)
	if stem == "" {
		return relPath + ".desktop"
	}
	return stem + ".desktop"
}

func (r *reconciler) resolveRemoteWebViewLink(rem *remoteItem) string {
	if safe := drive.SafeDesktopShortcutURL(rem.File.WebViewLink, ""); safe != "" {
		return safe
	}
	if fresh, gErr := r.client.GetFile(r.ctx, rem.File.ID); gErr == nil && fresh != nil {
		rem.File = *fresh
		if safe := drive.SafeDesktopShortcutURL(fresh.WebViewLink, ""); safe != "" {
			return safe
		}
	}
	return drive.SafeDesktopShortcutURL("", rem.File.ID)
}

func (r *reconciler) upgradeLegacyDesktopShortcutIcon(rem *remoteItem) (bool, error) {
	abs, err := r.safeAbsPath(rem.RelPath)
	if err != nil {
		return false, err
	}
	f, err := fsutil.OpenRegularNoFollow(abs)
	if err != nil {
		return false, nil
	}
	data, err := io.ReadAll(io.LimitReader(f, 64<<10))
	_ = f.Close()
	if err != nil {
		return false, nil
	}
	needsUpgrade := false
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "Icon=") {
			continue
		}
		val := strings.TrimSpace(strings.TrimPrefix(line, "Icon="))
		if val == "text-html" || (strings.HasPrefix(val, "/") && strings.HasSuffix(val, ".svg") && strings.Contains(val, "driveway-")) {
			needsUpgrade = true
		}
		break
	}
	if !needsUpgrade {
		return false, nil
	}
	if err := r.pullRemoteFile(rem); err != nil {
		return false, err
	}
	return true, nil
}

func (r *reconciler) buildWorkspaceDesktopShortcutContent(rem *remoteItem) []byte {
	webURL := r.resolveRemoteWebViewLink(rem)
	icon := ""
	if p, iconErr := fsutil.EnsureWorkspaceShortcutIcon(r.dataDir, rem.File.MimeType); iconErr == nil && p != "" {
		icon = p
	}
	return drive.FormatDesktopShortcutWithIcon(rem.File.Name, webURL, icon)
}

type fetchedRemoteArtifact struct {
	targetRel    string
	targetAbs    string
	tmpAbs       string
	contentBytes []byte
	md5Hex       string
	size         int64
	action       string
	detail       string
}

func (a *fetchedRemoteArtifact) cleanup() {
	if a != nil && a.tmpAbs != "" {
		_ = os.Remove(a.tmpAbs)
		a.tmpAbs = ""
	}
}

func (r *reconciler) claimRelPath(relPath, driveID string) {
	if relPath == "" || driveID == "" || r.claimedRelPaths == nil {
		return
	}
	r.claimedRelPaths[relPath] = driveID
}

func (r *reconciler) cleanupVacatedLocalPath(oldRel, driveID string) {
	if oldRel == "" {
		return
	}
	if owner := r.claimedRelPaths[oldRel]; owner != "" && owner != driveID {
		return
	}
	delete(r.localFiles, oldRel)
	if oldAbs, pathErr := r.safeAbsPath(oldRel); pathErr == nil {
		r.suppress(oldRel)
		_ = os.Remove(oldAbs)
	}
}

func validateRegularOverwriteTarget(relPath string, info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("syncer: refusing to overwrite symlink %q", relPath)
	}
	if info.IsDir() {
		return fmt.Errorf("syncer: refusing to overwrite directory %q", relPath)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("syncer: refusing to overwrite non-regular file %q", relPath)
	}
	return nil
}

func (r *reconciler) preserveConflictFile(relPath, absPath, reason string) (string, error) {
	conflictAbs := fsutil.ConflictPath(absPath, "conflito", r.now())
	conflictRel := r.relPath(conflictAbs)
	safeConflictAbs, err := r.safeAbsPath(conflictRel)
	if err != nil {
		return "", err
	}
	conflictAbs = safeConflictAbs
	r.suppress(relPath)
	r.suppress(conflictRel)
	if err := os.Rename(absPath, conflictAbs); err != nil {
		return "", fmt.Errorf("syncer: preserve existing local file %q -> %q: %w", relPath, conflictRel, err)
	}
	if st, statErr := os.Lstat(conflictAbs); statErr == nil {
		r.localFiles[conflictRel] = &localItem{
			RelPath:   conflictRel,
			AbsPath:   conflictAbs,
			IsDir:     false,
			Size:      st.Size(),
			MtimeUnix: st.ModTime().UnixNano(),
		}
	}
	delete(r.localFiles, relPath)
	r.recordActivity("conflict", relPath,
		fmt.Sprintf("%s: arquivo local existente preservado em %q", reason, filepath.Base(conflictAbs)))
	return conflictRel, nil
}

func (r *reconciler) canReplaceTargetInPlace(rem *remoteItem, targetRel string) bool {
	if owner := r.claimedRelPaths[targetRel]; owner != "" {
		return owner == rem.File.ID
	}
	b := r.baseByID[rem.File.ID]
	return b != nil && b.LocalRelPath == targetRel && r.localFiles[targetRel] != nil
}

func (r *reconciler) prepareRemoteTargetPath(rem *remoteItem, art *fetchedRemoteArtifact, allowInPlace bool) (keepExisting bool, err error) {
	info, statErr := os.Lstat(art.targetAbs)
	if errors.Is(statErr, os.ErrNotExist) {
		return false, nil
	}
	if statErr != nil {
		return false, fmt.Errorf("syncer: stat destination %q: %w", art.targetRel, statErr)
	}
	if err := validateRegularOverwriteTarget(art.targetRel, info); err != nil {
		return false, err
	}
	if allowInPlace && r.canReplaceTargetInPlace(rem, art.targetRel) {
		return false, nil
	}

	existingMD5, _, hashErr := fsutil.HashFileMD5(art.targetAbs)
	if hashErr != nil {
		return false, fmt.Errorf("syncer: hash existing local file %q: %w", art.targetRel, hashErr)
	}
	sameContent := existingMD5 == art.md5Hex
	if !sameContent && art.tmpAbs != "" && rem.IsWorkspace && isZipWorkspaceFormat(rem.ExportedFormat) {
		if zipSame, zErr := zipContentEqual(art.targetAbs, art.tmpAbs); zErr == nil && zipSame {
			sameContent = true
		}
	}
	if sameContent {
		return true, nil
	}

	if _, err := r.preserveConflictFile(art.targetRel, art.targetAbs, "Conflito ao baixar/exportar"); err != nil {
		return false, err
	}
	return false, nil
}

func (r *reconciler) exportWorkspaceToTemp(rem *remoteItem, spec drive.ExportSpec, dir string) (string, string, int64, error) {
	tmpAbs, localMD5, size, err := streamToTempFile(dir, func(w io.Writer) error {
		return r.client.ExportFile(r.ctx, rem.File.ID, spec.ExportMime, w)
	})
	if drive.IsExportLinkRetryableError(err) {
		if linkClient, hasLinks := r.client.(drive.ExportLinkClient); hasLinks {
			lTmp, lMD5, lSize, lErr := streamToTempFile(dir, func(w io.Writer) error {
				return linkClient.ExportFileViaLink(r.ctx, rem.File.ID, spec.ExportMime, w)
			})
			if lErr == nil {
				return lTmp, lMD5, lSize, nil
			} else if r.ctx.Err() == nil {
				return "", "", 0, fmt.Errorf("%w (exportLinks: %w)", err, lErr)
			}
			return "", "", 0, r.ctx.Err()
		}
	}
	return tmpAbs, localMD5, size, err
}

func (r *reconciler) writeWorkspaceDesktopShortcut(rem *remoteItem, abs string) (string, int64, error) {
	content := r.buildWorkspaceDesktopShortcutContent(rem)
	return fsutil.WriteFileAtomic(abs, bytes.NewReader(content), 0o644)
}

func (r *reconciler) prepareErrorDesktopShortcut(rem *remoteItem, targetFmt string) (*fetchedRemoteArtifact, error) {
	webURL := r.resolveRemoteWebViewLink(rem)
	icon := "dialog-warning"
	if p, iconErr := fsutil.EnsureShortcutErrorIcon(r.dataDir); iconErr == nil && p != "" {
		icon = p
	}
	fallbackRel := fallbackDesktopRelPath(rem.RelPath)
	if r.remote != nil {
		fallbackRel = r.allocateRemotePath(parentRel(rem.RelPath), filepath.Base(fallbackRel), rem.File.ID, r.remote)
	}
	if err := r.ensureLocalDir(parentRel(fallbackRel)); err != nil {
		return nil, err
	}
	fallbackAbs, err := r.safeAbsPath(fallbackRel)
	if err != nil {
		return nil, err
	}
	rem.RelPath = fallbackRel
	rem.ExportedFormat = fallbackDesktopFormat(targetFmt)
	content := drive.FormatDesktopShortcutWithIcon(rem.File.Name, webURL, icon)
	sum := md5.Sum(content)
	return &fetchedRemoteArtifact{
		targetRel:    fallbackRel,
		targetAbs:    fallbackAbs,
		contentBytes: content,
		md5Hex:       hex.EncodeToString(sum[:]),
		size:         int64(len(content)),
	}, nil
}

func (r *reconciler) fetchRemoteArtifact(rem *remoteItem) (*fetchedRemoteArtifact, error) {
	abs, err := r.safeAbsPath(rem.RelPath)
	if err != nil {
		return nil, err
	}
	if err := r.ensureLocalDir(parentRel(rem.RelPath)); err != nil {
		return nil, err
	}

	if rem.IsWorkspace {
		if r.cfg.WorkspaceMode == model.WorkspaceShortcut || isDesktopExportFormat(rem.ExportedFormat) {
			content := r.buildWorkspaceDesktopShortcutContent(rem)
			sum := md5.Sum(content)
			return &fetchedRemoteArtifact{
				targetRel:    rem.RelPath,
				targetAbs:    abs,
				contentBytes: content,
				md5Hex:       hex.EncodeToString(sum[:]),
				size:         int64(len(content)),
				action:       "export",
				detail:       "Atalho .desktop criado",
			}, nil
		}
		spec, ok := drive.ResolveExportSpec(rem.File.MimeType, r.cfg.ExportFormat)
		if !ok {
			content := r.buildWorkspaceDesktopShortcutContent(rem)
			sum := md5.Sum(content)
			rem.ExportedFormat = "desktop"
			return &fetchedRemoteArtifact{
				targetRel:    rem.RelPath,
				targetAbs:    abs,
				contentBytes: content,
				md5Hex:       hex.EncodeToString(sum[:]),
				size:         int64(len(content)),
				action:       "export",
				detail:       "Atalho .desktop criado",
			}, nil
		}

		tmpAbs, localMD5, size, err := r.exportWorkspaceToTemp(rem, spec, filepath.Dir(abs))
		if err != nil {
			if r.ctx.Err() == nil && drive.IsPermanentExportError(err) {
				targetFmt := rem.ExportedFormat
				exportErr := err
				art, scErr := r.prepareErrorDesktopShortcut(rem, targetFmt)
				if scErr != nil {
					return nil, scErr
				}
				art.action = "warning"
				art.detail = fmt.Sprintf("Falha ao exportar como .%s (%v); atalho .desktop criado", targetFmt, exportErr)
				return art, nil
			}
			return nil, err
		}
		return &fetchedRemoteArtifact{
			targetRel: rem.RelPath,
			targetAbs: abs,
			tmpAbs:    tmpAbs,
			md5Hex:    localMD5,
			size:      size,
			action:    "export",
			detail:    fmt.Sprintf("Exportado como .%s", rem.ExportedFormat),
		}, nil
	}

	tmpAbs, localMD5, size, err := streamToTempFile(filepath.Dir(abs), func(w io.Writer) error {
		return r.client.DownloadFile(r.ctx, rem.File.ID, w)
	})
	if err != nil {
		return nil, err
	}
	return &fetchedRemoteArtifact{
		targetRel: rem.RelPath,
		targetAbs: abs,
		tmpAbs:    tmpAbs,
		md5Hex:    localMD5,
		size:      size,
		action:    "download",
		detail:    "Baixado do Google Drive",
	}, nil
}

func (r *reconciler) commitRemoteArtifact(rem *remoteItem, art *fetchedRemoteArtifact, keepExisting bool) error {
	localMD5 := art.md5Hex
	size := art.size

	if keepExisting {
		art.cleanup()
		if existingMD5, existingSize, hErr := fsutil.HashFileMD5(art.targetAbs); hErr == nil {
			localMD5 = existingMD5
			size = existingSize
		}
	} else {
		r.suppress(art.targetRel)
		if art.tmpAbs != "" {
			if err := os.Chmod(art.tmpAbs, 0o644); err != nil {
				return fmt.Errorf("syncer: chmod pulled file %q: %w", art.targetRel, err)
			}
			if err := os.Rename(art.tmpAbs, art.targetAbs); err != nil {
				return fmt.Errorf("syncer: place pulled file %q: %w", art.targetRel, err)
			}
			art.tmpAbs = ""
		} else {
			writtenMD5, writtenSize, err := fsutil.WriteFileAtomic(art.targetAbs, bytes.NewReader(art.contentBytes), 0o644)
			if err != nil {
				return err
			}
			localMD5 = writtenMD5
			size = writtenSize
		}
	}

	var mtimeUnix int64
	if st, statErr := os.Lstat(art.targetAbs); statErr == nil {
		mtimeUnix = st.ModTime().UnixNano()
		size = st.Size()
	}

	r.localFiles[art.targetRel] = &localItem{
		RelPath:   art.targetRel,
		AbsPath:   art.targetAbs,
		IsDir:     false,
		Size:      size,
		MtimeUnix: mtimeUnix,
	}
	r.claimRelPath(art.targetRel, rem.File.ID)
	r.handledLocalPaths[art.targetRel] = true

	node := model.SyncNode{
		DriveID:        rem.File.ID,
		ParentDriveID:  rem.ParentDriveID,
		LocalRelPath:   art.targetRel,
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
	prevBase := r.baseByID[rem.File.ID]
	sameContentAsBaseline := prevBase != nil &&
		prevBase.LocalMD5 != "" &&
		localMD5 == prevBase.LocalMD5 &&
		art.targetRel == prevBase.LocalRelPath &&
		rem.ExportedFormat == prevBase.ExportedFormat
	if err := r.upsertBaseline(node); err != nil {
		return err
	}
	if !sameContentAsBaseline {
		r.recordActivity(art.action, art.targetRel, art.detail)
	}
	return nil
}

func (r *reconciler) pullRemoteFile(rem *remoteItem) error {
	r.reportProgress(rem.RelPath)

	art, err := r.fetchRemoteArtifact(rem)
	if err != nil {
		return fmt.Errorf("syncer: pull remote file %q (%s): %w", rem.RelPath, rem.File.ID, err)
	}
	defer art.cleanup()

	keepExisting, err := r.prepareRemoteTargetPath(rem, art, true)
	if err != nil {
		return fmt.Errorf("syncer: pull remote file %q (%s): %w", art.targetRel, rem.File.ID, err)
	}
	return r.commitRemoteArtifact(rem, art, keepExisting)
}

func (r *reconciler) uploadNewLocalFile(loc *localItem, parentID string) error {
	if err := r.uploadNewLocalFileQuiet(loc, parentID); err != nil {
		return err
	}
	r.recordActivity("upload", loc.RelPath, "Enviado para o Google Drive")
	return nil
}

type uploadResult struct {
	remoteFile    *drive.RemoteFile
	uploadedMD5   string
	uploadedBytes int64
	preMtimeUnix  int64
	raced         bool
}

type countingReader struct {
	r io.Reader
	n int64
}

func (cr *countingReader) Read(p []byte) (int, error) {
	n, err := cr.r.Read(p)
	cr.n += int64(n)
	return n, err
}

func (r *reconciler) executeRaceCheckedUpload(
	absPath, relPath string,
	fn func(reader io.Reader, size int64) (*drive.RemoteFile, error),
) (uploadResult, error) {
	f, err := fsutil.OpenRegularNoFollow(absPath)
	if err != nil {
		return uploadResult{}, fmt.Errorf("syncer: open %q for upload: %w", relPath, err)
	}
	preInfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return uploadResult{}, fmt.Errorf("syncer: stat %q for upload: %w", relPath, err)
	}
	if !preInfo.Mode().IsRegular() {
		_ = f.Close()
		return uploadResult{}, fmt.Errorf("syncer: refusing non-regular file %q for upload", relPath)
	}
	preSize := preInfo.Size()
	preMtime := preInfo.ModTime().UnixNano()

	h := md5.New()
	cr := &countingReader{r: io.TeeReader(f, h)}
	rf, upErr := fn(cr, preSize)
	_ = f.Close()
	if upErr != nil {
		return uploadResult{}, upErr
	}

	uploadedMD5 := hex.EncodeToString(h.Sum(nil))
	uploadedBytes := cr.n

	postInfo, postErr := os.Lstat(absPath)
	raced := postErr != nil ||
		!os.SameFile(preInfo, postInfo) ||
		postInfo.Size() != preSize ||
		postInfo.ModTime().UnixNano() != preMtime ||
		uploadedBytes != preSize ||
		(rf.MD5Checksum != "" && rf.MD5Checksum != uploadedMD5)

	effectiveMtime := preMtime
	if raced && postErr == nil && postInfo.Size() == uploadedBytes && postInfo.ModTime().UnixNano() == preMtime {
		effectiveMtime = 0
	}
	if rf.MD5Checksum != "" && rf.MD5Checksum != uploadedMD5 {
		uploadedMD5 = ""
		effectiveMtime = 0
	}

	return uploadResult{
		remoteFile:    rf,
		uploadedMD5:   uploadedMD5,
		uploadedBytes: uploadedBytes,
		preMtimeUnix:  effectiveMtime,
		raced:         raced,
	}, nil
}

func (r *reconciler) uploadNewLocalFileQuiet(loc *localItem, parentID string) error {
	r.reportProgress(loc.RelPath)

	upRes, upErr := r.executeRaceCheckedUpload(loc.AbsPath, loc.RelPath, func(reader io.Reader, size int64) (*drive.RemoteFile, error) {
		contentMime := detectContentMime(loc.RelPath)
		return r.client.UploadNewFile(r.ctx, filepath.Base(loc.RelPath), parentID, contentMime, "", reader, size)
	})
	if upErr != nil {
		return fmt.Errorf("syncer: upload new file %q: %w", loc.RelPath, upErr)
	}

	node := model.SyncNode{
		DriveID:        upRes.remoteFile.ID,
		ParentDriveID:  parentID,
		LocalRelPath:   loc.RelPath,
		Name:           upRes.remoteFile.Name,
		MimeType:       upRes.remoteFile.MimeType,
		IsFolder:       false,
		IsWorkspace:    drive.IsWorkspaceMime(upRes.remoteFile.MimeType),
		RemoteMD5:      upRes.remoteFile.MD5Checksum,
		LocalMD5:       upRes.uploadedMD5,
		LocalSize:      upRes.uploadedBytes,
		LocalMtimeUnix: upRes.preMtimeUnix,
		RemoteMtime:    upRes.remoteFile.ModifiedTime,
		RemoteVersion:  upRes.remoteFile.Version,
		LastSyncedAt:   r.now(),
	}
	if node.RemoteMD5 == "" {
		node.RemoteMD5 = upRes.uploadedMD5
	}
	if err := r.upsertBaseline(node); err != nil {
		return err
	}
	r.claimRelPath(loc.RelPath, upRes.remoteFile.ID)
	return nil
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
		return !rem.ModifiedTime.UTC().Equal(b.RemoteMtime.UTC())
	}
	return rem.MD5Checksum != b.RemoteMD5 ||
		rem.Version > b.RemoteVersion ||
		!rem.ModifiedTime.UTC().Equal(b.RemoteMtime.UTC())
}

func (r *reconciler) remoteSubtreeChanged(folderBase *model.SyncNode, folderRemote *remoteItem) bool {
	if !(folderRemote.ScopeRoot && folderBase.RemoteVersion == 0 && folderBase.RemoteMtime.IsZero()) {
		if folderRemote.File.Version > folderBase.RemoteVersion ||
			!folderRemote.File.ModifiedTime.UTC().Equal(folderBase.RemoteMtime.UTC()) {
			return true
		}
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

func (r *reconciler) removeLocalPrefix(prefix string) {
	for rel := range r.localDirs {
		if rel == prefix || isUnderPrefix(rel, prefix) {
			delete(r.localDirs, rel)
		}
	}
	for rel := range r.localFiles {
		if rel == prefix || isUnderPrefix(rel, prefix) {
			delete(r.localFiles, rel)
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
				if abs, err := r.safeAbsPath(newRel); err == nil {
					item.AbsPath = abs
				} else {
					item.AbsPath = filepath.Join(r.cfg.LocalRoot, filepath.FromSlash(newRel))
				}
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

func (r *reconciler) remapRemotePrefix(oldPrefix, newPrefix string) {
	remapMap := func(m map[string]*remoteItem) {
		var moved []*remoteItem
		for _, item := range m {
			if isUnderPrefix(item.RelPath, oldPrefix) {
				if existing, ok := r.remote.byPath[item.RelPath]; ok && existing == item {
					delete(r.remote.byPath, item.RelPath)
				}
				suffix := strings.TrimPrefix(item.RelPath, oldPrefix)
				item.RelPath = newPrefix + suffix
				moved = append(moved, item)
			}
		}
		for _, item := range moved {
			r.remote.byPath[item.RelPath] = item
		}
	}
	remapMap(r.remote.foldersByID)
	remapMap(r.remote.filesByID)
}

func (r *reconciler) upsertBaseline(node model.SyncNode) error {
	if node.LocalRelPath != "" {
		if existing, err := r.store.GetNodeByPath(r.ctx, node.LocalRelPath); err == nil && existing != nil && existing.DriveID != node.DriveID {
			if err := r.store.DeleteNodeByDriveID(r.ctx, existing.DriveID); err != nil {
				return err
			}
			delete(r.baseByID, existing.DriveID)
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

type countingWriter struct {
	w io.Writer
	n int64
}

func (cw *countingWriter) Write(p []byte) (int, error) {
	n, err := cw.w.Write(p)
	cw.n += int64(n)
	return n, err
}

func streamToTempFile(dir string, streamFn func(w io.Writer) error) (tmpAbs, md5Hex string, size int64, err error) {
	tmp, err := os.CreateTemp(dir, ".driveway.tmp.*")
	if err != nil {
		return "", "", 0, err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	h := md5.New()
	cw := &countingWriter{w: io.MultiWriter(tmp, h)}
	streamErr := streamFn(cw)
	syncErr := tmp.Sync()
	closeErr := tmp.Close()

	if streamErr != nil {
		return "", "", 0, streamErr
	}
	if syncErr != nil {
		return "", "", 0, syncErr
	}
	if closeErr != nil {
		return "", "", 0, closeErr
	}
	cleanup = false
	return tmpPath, hex.EncodeToString(h.Sum(nil)), cw.n, nil
}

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

	if writeErr != nil {
		if streamErr != nil && !errors.Is(streamErr, io.ErrClosedPipe) {
			return "", 0, streamErr
		}
		return "", 0, writeErr
	}
	if streamErr != nil {
		return "", 0, streamErr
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

func nodeInAnyScope(n model.SyncNode, scopes []syncScope) bool {
	for _, s := range scopes {
		if s.Recursive {
			if isUnderPrefix(n.LocalRelPath, s.LocalSubdir) {
				return true
			}
			continue
		}
		if n.IsFolder {
			if n.LocalRelPath == s.LocalSubdir {
				return true
			}
		} else {
			if n.LocalRelPath == s.LocalSubdir || parentRel(n.LocalRelPath) == s.LocalSubdir {
				return true
			}
		}
	}
	return false
}
