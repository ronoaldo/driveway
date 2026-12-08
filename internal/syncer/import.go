package syncer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ronoaldo/driveway/internal/config"
	"github.com/ronoaldo/driveway/internal/drive"
	"github.com/ronoaldo/driveway/internal/fsutil"
	"github.com/ronoaldo/driveway/internal/model"
)

const (
	maxImportAppliedSamples = 25
	maxImportActionSamples  = 100
)

var (
	insyncStubExtensions = map[string]bool{
		".gddoc":    true,
		".gdsheet":  true,
		".gdslides": true,
		".gddraw":   true,
		".gdform":   true,
		".gdmap":    true,
		".gdlink":   true,
		".gdsite":   true,
		".gdscript": true,
	}

	workspaceExportExtensions = map[string]bool{
		".odt":  true,
		".ods":  true,
		".odp":  true,
		".doc":  true,
		".docx": true,
		".xls":  true,
		".xlsx": true,
		".ppt":  true,
		".pptx": true,
		".pdf":  true,
		".svg":  true,
		".png":  true,
	}
)

type resolvedImportTarget struct {
	folderID        string
	shortcutID      string
	folderName      string
	hierarchySubdir string
	localRel        string
	isShared        bool
	isRoot          bool
}

// ImportLocal inspects sourceDir against the remote Google Drive subtree under the
// configured target folder and imports matching binary files without re-downloading.
//
// In dry-run mode (req.Apply == false), no files or database entries are modified.
// When req.Apply is true:
//   - Matching regular files absent from LocalRoot are moved atomically into LocalRoot
//     and recorded in sync_nodes immediately (making re-runs after interruption safe).
//   - Matching regular files already present in LocalRoot with the same MD5 are kept
//     in LocalRoot and their redundant copy in sourceDir is moved to FreeDesktop Trash.
//   - Local exports/stubs matching Google Workspace items (or Insync .gd* stubs) are
//     skipped from import and moved to FreeDesktop Trash so the account's Workspace
//     rule can recreate them cleanly during sync.
//   - Divergent MD5 files, local-only files, and symlinks are left untouched in sourceDir.
func (e *Engine) ImportLocal(ctx context.Context, req model.ImportRequest) (model.ImportReport, error) {
	srcAbs, err := validateImportSourceDir(req.SourceDir)
	if err != nil {
		return model.ImportReport{}, err
	}

	e.syncMu.Lock()
	defer e.syncMu.Unlock()

	if err := ctx.Err(); err != nil {
		return model.ImportReport{}, err
	}

	e.mu.Lock()
	client := e.drive
	cfg := cloneConfig(e.cfg)
	email := e.accountEmail
	paused := e.paused
	e.mu.Unlock()

	if client == nil {
		return model.ImportReport{}, ErrUnauthenticated
	}
	if strings.TrimSpace(cfg.LocalRoot) == "" {
		return model.ImportReport{}, errors.New("syncer: local_root must not be empty")
	}
	if err := validateSourceAgainstLocalRoot(srcAbs, cfg.LocalRoot); err != nil {
		return model.ImportReport{}, err
	}
	if email == "" {
		fetched, aboutErr := client.AboutEmail(ctx)
		if aboutErr != nil {
			return model.ImportReport{}, fmt.Errorf("syncer: resolve account email: %w", aboutErr)
		}
		email = strings.TrimSpace(fetched)
		if email == "" {
			return model.ImportReport{}, errors.New("syncer: empty account email")
		}
		e.mu.Lock()
		if e.accountEmail == "" {
			e.accountEmail = email
		}
		e.mu.Unlock()
	}

	selectedFolders, err := e.store.ListSelectedFolders(ctx)
	if err != nil {
		return model.ImportReport{}, fmt.Errorf("syncer: load selected folders: %w", err)
	}

	target, err := resolveImportTarget(ctx, client, email, req, selectedFolders)
	if err != nil {
		return model.ImportReport{}, err
	}

	report := model.ImportReport{
		AccountEmail:     email,
		SourceDir:        srcAbs,
		TargetFolderID:   target.folderID,
		TargetFolderName: target.folderName,
		TargetLocalRel:   target.localRel,
		Applied:          req.Apply,
	}

	if err := os.MkdirAll(cfg.LocalRoot, 0o755); err != nil {
		return model.ImportReport{}, fmt.Errorf("syncer: create local root %q: %w", cfg.LocalRoot, err)
	}
	matcher, err := config.NewIgnoreMatcher(cfg.IgnorePatterns, filepath.Join(cfg.LocalRoot, ".drivewayignore"))
	if err != nil {
		return model.ImportReport{}, fmt.Errorf("syncer: load ignore rules: %w", err)
	}

	allowedDirs, err := collectImportAllowedDirs(ctx, srcAbs, target.localRel, matcher)
	if err != nil {
		return model.ImportReport{}, err
	}

	allNodes, err := e.store.ListAllNodes(ctx)
	if err != nil {
		return model.ImportReport{}, fmt.Errorf("syncer: load baseline nodes: %w", err)
	}
	baseByID := make(map[string]*model.SyncNode, len(allNodes))
	baseByPath := make(map[string]*model.SyncNode, len(allNodes))
	for i := range allNodes {
		n := allNodes[i]
		nodeCopy := n
		baseByID[nodeCopy.DriveID] = &nodeCopy
		if nodeCopy.LocalRelPath != "" {
			baseByPath[nodeCopy.LocalRelPath] = &nodeCopy
		}
	}

	scope := syncScope{
		DriveID:     target.folderID,
		ShortcutID:  target.shortcutID,
		Name:        target.folderName,
		LocalSubdir: target.localRel,
		IsShared:    target.isShared,
		IsRoot:      target.isRoot,
		Recursive:   true,
	}
	r := &reconciler{
		ctx:               ctx,
		client:            client,
		store:             e.store,
		cfg:               cfg,
		accountEmail:      email,
		scopes:            []syncScope{scope},
		dataDir:           e.dataDir,
		trashHome:         e.trashDataHome,
		nowFn:             e.nowFn,
		suppressFn:        e.suppressPath,
		matcher:           matcher,
		baseByID:          baseByID,
		baseByPath:        baseByPath,
		importAllowedDirs: allowedDirs,
		localDirs:         make(map[string]*localItem),
		localFiles:        make(map[string]*localItem),
	}

	tree, err := r.buildRemoteTree(nil, true)
	if err != nil {
		return model.ImportReport{}, err
	}
	r.remote = tree

	workspaceStems := buildWorkspaceStemIndex(tree)
	touchedDirs := make(map[string]bool)

	walkErr := filepath.WalkDir(srcAbs, func(abs string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			if errors.Is(wErr, os.ErrNotExist) {
				return nil
			}
			return wErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if abs == srcAbs {
			return nil
		}

		relSlash, relErr := sourceRelSlash(srcAbs, abs)
		if relErr != nil {
			return relErr
		}
		destRel := joinRel(target.localRel, relSlash)

		if d.Type()&os.ModeSymlink != 0 {
			report.SymlinkSkippedCount++
			appendSample(&report.SampleSymlinkSkipped, relSlash, maxImportActionSamples)
			return nil
		}

		if d.IsDir() {
			if matcher.Match(destRel, true) {
				return filepath.SkipDir
			}
			if rf := tree.byPath[destRel]; rf != nil && rf.IsFolder {
				markAncestorDirs(touchedDirs, srcAbs, abs)
			}
			return nil
		}

		if !d.Type().IsRegular() {
			return nil
		}
		if matcher.Match(destRel, false) {
			return nil
		}

		rem := tree.byPath[destRel]
		if rem != nil && !rem.IsFolder && !rem.IsWorkspace && rem.File.MD5Checksum != "" {
			if info, infoErr := d.Info(); infoErr == nil && rem.File.Size > 0 && info.Size() != rem.File.Size {
				report.ChecksumMismatchCount++
				appendSample(&report.SampleChecksumMismatch, relSlash, maxImportActionSamples)
				return nil
			}
			srcMD5, srcSize, hErr := fsutil.HashFileMD5(abs)
			if hErr != nil {
				return hErr
			}
			if srcMD5 != rem.File.MD5Checksum {
				report.ChecksumMismatchCount++
				appendSample(&report.SampleChecksumMismatch, relSlash, maxImportActionSamples)
				return nil
			}
			prevDone := report.MovedCount + report.TrashedDuplicateCount
			if err := e.handleMatchedImportBinary(ctx, r, rem, abs, relSlash, destRel, srcMD5, srcSize, req.Apply, &report); err != nil {
				return err
			}
			if req.Apply && (report.MovedCount+report.TrashedDuplicateCount) > prevDone {
				markAncestorDirs(touchedDirs, srcAbs, filepath.Dir(abs))
			}
			return nil
		}

		if isInsyncOrWorkspaceArtifact(abs, destRel, rem, workspaceStems) {
			report.WorkspaceIgnoredCount++
			appendSample(&report.SampleWorkspaceIgnored, relSlash, maxImportAppliedSamples)
			if req.Apply {
				if _, tErr := trashPath(abs, e.trashDataHome); tErr != nil && !errors.Is(tErr, os.ErrNotExist) {
					return fmt.Errorf("syncer: move workspace artifact %q to trash: %w", relSlash, tErr)
				}
				report.TrashedWorkspaceCount++
				markAncestorDirs(touchedDirs, srcAbs, filepath.Dir(abs))
			}
			return nil
		}

		report.LocalOnlyCount++
		appendSample(&report.SampleLocalOnly, relSlash, maxImportActionSamples)
		return nil
	})
	if walkErr != nil {
		if errors.Is(walkErr, context.Canceled) || errors.Is(walkErr, context.DeadlineExceeded) {
			report.Cancelled = true
			report.Warnings = append(report.Warnings, "Importação interrompida antes do fim; execute o mesmo comando novamente para continuar de onde parou.")
			return report, nil
		}
		return report, walkErr
	}

	if report.WorkspaceIgnoredCount > 0 {
		report.Warnings = append(report.Warnings,
			fmt.Sprintf("%d arquivo(s) de exportação/atalho do Google Workspace foram ignorados na importação; a configuração atual da conta (modo %q, formato %q) será aplicada durante a sincronização.",
				report.WorkspaceIgnoredCount, cfg.WorkspaceMode, cfg.ExportFormat))
	}

	if !req.Apply {
		return report, nil
	}

	if req.CleanEmptyDirs {
		report.CleanedEmptyDirCount = removeEmptySubdirs(touchedDirs)
	}

	if !target.isRoot {
		if err := r.ensureLocalDir(target.localRel); err == nil {
			_ = r.upsertBaseline(model.SyncNode{
				DriveID:        target.folderID,
				LocalRelPath:   target.localRel,
				Name:           target.folderName,
				MimeType:       drive.FolderMimeType,
				IsFolder:       true,
				ShortcutTarget: target.shortcutID,
				LastSyncedAt:   e.nowFn().UTC(),
			})
		}
	}

	if req.SelectFolder {
		selected, selErr := e.ensureImportTargetSelected(ctx, cfg, email, target)
		if selErr != nil {
			return report, selErr
		}
		report.FolderSelected = selected
		if selected {
			e.markNeedsFullScan()
		}
	}

	if target.isRoot && !cfg.SyncAllMyDrive && !cfg.SyncRootFiles {
		report.Warnings = append(report.Warnings,
			"A conta está em sincronização seletiva sem 'sync_all_my_drive'; selecione as pastas desejadas ou habilite 'sync_all_my_drive' para sincronizar novos arquivos da raiz.")
	}

	e.recordActivity(ctx, "import", target.localRel,
		fmt.Sprintf("Importação local concluída: %d movido(s), %d duplicado(s) na lixeira, %d artefato(s) Workspace ignorado(s)",
			report.MovedCount, report.TrashedDuplicateCount, report.WorkspaceIgnoredCount))

	if paused {
		report.Warnings = append(report.Warnings, "Sincronização está pausada; retome o sync quando desejar baixar os arquivos faltantes e exports do Workspace.")
	} else {
		e.TriggerSync()
		report.SyncTriggered = true
	}

	return report, nil
}

func (e *Engine) handleMatchedImportBinary(
	ctx context.Context,
	r *reconciler,
	rem *remoteItem,
	srcAbs, relSlash, destRel, srcMD5 string,
	srcSize int64,
	apply bool,
	report *model.ImportReport,
) error {
	destAbs, err := safeAbsPath(r.cfg.LocalRoot, destRel)
	if err != nil {
		report.ConflictExistingCount++
		appendSample(&report.SampleConflictExisting, relSlash, maxImportActionSamples)
		return nil
	}

	info, statErr := os.Lstat(destAbs)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("syncer: stat destination %q: %w", destRel, statErr)
	}

	if errors.Is(statErr, os.ErrNotExist) {
		report.MovedCount++
		report.BytesSaved += srcSize
		appendSample(&report.SampleMoved, relSlash, maxImportAppliedSamples)
		if !apply {
			return nil
		}

		if err := ensureImportParents(r, parentRel(destRel)); err != nil {
			return err
		}
		e.suppressPath(destRel)
		if err := fsutil.MoveFileAtomic(srcAbs, destAbs); err != nil {
			return err
		}

		var mtimeUnix int64
		if st, stErr := os.Lstat(destAbs); stErr == nil {
			mtimeUnix = st.ModTime().UnixNano()
		}
		if err := upsertImportedBinaryNode(r, rem, destRel, srcMD5, srcSize, mtimeUnix); err != nil {
			return err
		}
		return nil
	}

	if info.Mode()&os.ModeSymlink != 0 || info.IsDir() || !info.Mode().IsRegular() {
		report.ConflictExistingCount++
		appendSample(&report.SampleConflictExisting, relSlash, maxImportActionSamples)
		return nil
	}

	destMD5, destSize, err := fsutil.HashFileMD5(destAbs)
	if err != nil {
		return err
	}
	if destMD5 != rem.File.MD5Checksum {
		report.ConflictExistingCount++
		appendSample(&report.SampleConflictExisting, relSlash, maxImportActionSamples)
		return nil
	}

	report.TrashedDuplicateCount++
	report.BytesSaved += srcSize
	appendSample(&report.SampleTrashedDuplicate, relSlash, maxImportAppliedSamples)
	if !apply {
		return nil
	}

	if err := ensureImportFolderAncestorsBaseline(r, parentRel(destRel)); err != nil {
		return err
	}
	if err := upsertImportedBinaryNode(r, rem, destRel, destMD5, destSize, info.ModTime().UnixNano()); err != nil {
		return err
	}
	if _, tErr := trashPath(srcAbs, e.trashDataHome); tErr != nil && !errors.Is(tErr, os.ErrNotExist) {
		return fmt.Errorf("syncer: move duplicate %q to trash: %w", relSlash, tErr)
	}
	return nil
}

func ensureImportParents(r *reconciler, relDir string) error {
	if relDir == "" {
		return nil
	}
	if err := r.ensureLocalDir(relDir); err != nil {
		return err
	}
	return ensureImportFolderAncestorsBaseline(r, relDir)
}

func ensureImportFolderAncestorsBaseline(r *reconciler, relDir string) error {
	for cur := relDir; cur != ""; cur = parentRel(cur) {
		rf := r.remote.byPath[cur]
		if rf == nil || !rf.IsFolder {
			continue
		}
		if existing := r.baseByID[rf.File.ID]; existing != nil && existing.LocalRelPath == cur {
			continue
		}
		if err := r.upsertBaseline(model.SyncNode{
			DriveID:        rf.File.ID,
			ParentDriveID:  rf.ParentDriveID,
			LocalRelPath:   cur,
			Name:           rf.File.Name,
			MimeType:       drive.FolderMimeType,
			IsFolder:       true,
			RemoteMtime:    rf.File.ModifiedTime,
			RemoteVersion:  rf.File.Version,
			ShortcutTarget: rf.ShortcutID,
			LastSyncedAt:   r.now(),
		}); err != nil {
			return err
		}
	}
	return nil
}

func upsertImportedBinaryNode(r *reconciler, rem *remoteItem, destRel, localMD5 string, size, mtimeUnix int64) error {
	node := model.SyncNode{
		DriveID:        rem.File.ID,
		ParentDriveID:  rem.ParentDriveID,
		LocalRelPath:   destRel,
		Name:           rem.File.Name,
		MimeType:       rem.File.MimeType,
		IsFolder:       false,
		IsWorkspace:    false,
		RemoteMD5:      rem.File.MD5Checksum,
		LocalMD5:       localMD5,
		LocalSize:      size,
		LocalMtimeUnix: mtimeUnix,
		RemoteMtime:    rem.File.ModifiedTime,
		RemoteVersion:  rem.File.Version,
		LastSyncedAt:   r.now(),
	}
	return r.upsertBaseline(node)
}

func (e *Engine) ensureImportTargetSelected(ctx context.Context, cfg model.Config, email string, target resolvedImportTarget) (bool, error) {
	if target.isRoot {
		return false, nil
	}
	if cfg.SyncAllMyDrive && !target.isShared {
		return false, nil
	}

	selected, err := e.store.ListSelectedFolders(ctx)
	if err != nil {
		return false, fmt.Errorf("syncer: list selected folders: %w", err)
	}

	recursivePrefixes := make([]string, 0, len(selected))
	for _, sf := range selected {
		if sf.DriveID == target.folderID {
			return false, nil
		}
		if sf.Recursive && sf.IsShared == target.isShared {
			eff := scopePrefixedSubdir(email, sf.IsShared, normalizeScopeSubdir(sf.LocalSubdir, sf.Name))
			if eff != "" {
				recursivePrefixes = append(recursivePrefixes, eff)
			}
		}
	}
	if isCoveredByAny(target.localRel, recursivePrefixes) {
		return false, nil
	}

	next := append(selected, model.SelectedFolder{
		DriveID:     target.folderID,
		ShortcutID:  target.shortcutID,
		Name:        target.folderName,
		IsShared:    target.isShared,
		LocalSubdir: target.hierarchySubdir,
		Recursive:   true,
	})
	next = disambiguateSelectedSubdirs(next)
	if err := ApplySelectedFolders(ctx, e.store, cfg.LocalRoot, e.trashDataHome, email, next, false); err != nil {
		return false, err
	}
	return true, nil
}

func validateImportSourceDir(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("syncer: diretório de origem não pode estar vazio")
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", fmt.Errorf("syncer: resolver diretório de origem %q: %w", raw, err)
	}
	abs = filepath.Clean(abs)
	if abs == "/" || abs == filepath.VolumeName(abs)+string(filepath.Separator) {
		return "", errors.New("syncer: não é permitido importar a raiz do sistema de arquivos")
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return "", fmt.Errorf("syncer: acessar diretório de origem %q: %w", abs, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("syncer: diretório de origem %q não pode ser um link simbólico", abs)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("syncer: caminho de origem %q não é um diretório", abs)
	}
	return abs, nil
}

func validateSourceAgainstLocalRoot(srcAbs, localRoot string) error {
	rootAbs, err := filepath.Abs(strings.TrimSpace(localRoot))
	if err != nil {
		return fmt.Errorf("syncer: resolve local_root %q: %w", localRoot, err)
	}
	srcClean := filepath.Clean(srcAbs)
	rootClean := filepath.Clean(rootAbs)
	if srcClean == rootClean || isPathWithin(srcClean, rootClean) || isPathWithin(rootClean, srcClean) {
		return fmt.Errorf("syncer: diretório de origem %q não pode coincidir nem sobrepor o local_root %q", srcClean, rootClean)
	}
	return nil
}

func isPathWithin(candidate, parent string) bool {
	rel, err := filepath.Rel(parent, candidate)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func sourceRelSlash(rootAbs, abs string) (string, error) {
	rel, err := filepath.Rel(rootAbs, abs)
	if err != nil {
		return "", err
	}
	slash := filepath.ToSlash(rel)
	if slash == "." || slash == ".." || strings.HasPrefix(slash, "../") || strings.HasPrefix(slash, "/") {
		return "", fmt.Errorf("syncer: path %q escapes import source %q", abs, rootAbs)
	}
	return slash, nil
}

func resolveImportTarget(ctx context.Context, client drive.Client, email string, req model.ImportRequest, selectedFolders []model.SelectedFolder) (resolvedImportTarget, error) {
	rootID, err := client.GetRootID(ctx)
	if err != nil {
		return resolvedImportTarget{}, fmt.Errorf("syncer: resolve My Drive root ID: %w", err)
	}
	if rootID == "" {
		rootID = "root"
	}

	selectedByID := make(map[string]model.SelectedFolder, len(selectedFolders))
	for _, sf := range selectedFolders {
		if sf.DriveID != "" {
			selectedByID[sf.DriveID] = sf
		}
	}

	if id := strings.TrimSpace(req.FolderID); id != "" {
		resolvedID, shortcutID, err := resolveScopeTarget(ctx, client, model.SelectedFolder{DriveID: id})
		if err != nil {
			return resolvedImportTarget{}, err
		}
		if resolvedID == "" {
			return resolvedImportTarget{}, fmt.Errorf("syncer: pasta remota %q não encontrada ou na lixeira", id)
		}
		if resolvedID == rootID && !req.Shared {
			return resolvedImportTarget{
				folderID:   rootID,
				folderName: myDriveFolderName,
				localRel:   scopeBasePrefix(email, false),
				isRoot:     true,
			}, nil
		}
		rf, err := client.GetFile(ctx, resolvedID)
		if err != nil {
			return resolvedImportTarget{}, fmt.Errorf("syncer: inspecionar pasta remota %q: %w", resolvedID, err)
		}
		if rf.MimeType != drive.FolderMimeType {
			return resolvedImportTarget{}, fmt.Errorf("syncer: item remoto %q (%s) não é uma pasta", rf.Name, rf.ID)
		}
		isShared := req.Shared
		if sf, ok := selectedByID[resolvedID]; ok && sf.IsShared {
			isShared = true
		}
		hierarchy, err := resolveRemoteHierarchyPath(ctx, client, model.SelectedFolder{
			DriveID:    resolvedID,
			ShortcutID: shortcutID,
			Name:       rf.Name,
			IsShared:   isShared,
		}, rootID)
		if err != nil {
			return resolvedImportTarget{}, err
		}
		return resolvedImportTarget{
			folderID:        resolvedID,
			shortcutID:      shortcutID,
			folderName:      rf.Name,
			hierarchySubdir: hierarchy,
			localRel:        scopePrefixedSubdir(email, isShared, hierarchy),
			isShared:        isShared,
		}, nil
	}

	rawTarget := normalizeRelPath(req.TargetPath)
	isShared := req.Shared

	acctPrefix := sanitizeAccountPrefix(email)
	if acctPrefix != "" && (rawTarget == acctPrefix || strings.HasPrefix(rawTarget, acctPrefix+"/")) {
		rawTarget = strings.TrimPrefix(rawTarget, acctPrefix)
		rawTarget = strings.TrimPrefix(rawTarget, "/")
	}

	switch {
	case rawTarget == myDriveFolderName || rawTarget == legacyMyDriveFolderName:
		rawTarget = ""
		isShared = false
	case strings.HasPrefix(rawTarget, myDriveFolderName+"/"):
		rawTarget = strings.TrimPrefix(rawTarget, myDriveFolderName+"/")
		isShared = false
	case strings.HasPrefix(rawTarget, legacyMyDriveFolderName+"/"):
		rawTarget = strings.TrimPrefix(rawTarget, legacyMyDriveFolderName+"/")
		isShared = false
	case rawTarget == sharedFolderName || rawTarget == legacySharedFolderName:
		rawTarget = ""
		isShared = true
	case strings.HasPrefix(rawTarget, sharedFolderName+"/"):
		rawTarget = strings.TrimPrefix(rawTarget, sharedFolderName+"/")
		isShared = true
	case strings.HasPrefix(rawTarget, legacySharedFolderName+"/"):
		rawTarget = strings.TrimPrefix(rawTarget, legacySharedFolderName+"/")
		isShared = true
	}

	if rawTarget == "" {
		if isShared {
			return resolvedImportTarget{}, errors.New("syncer: informe o nome da pasta compartilhada em --target ou use --folder-id")
		}
		return resolvedImportTarget{
			folderID:   rootID,
			folderName: myDriveFolderName,
			localRel:   scopeBasePrefix(email, false),
			isRoot:     true,
		}, nil
	}

	segments := strings.Split(rawTarget, "/")
	curID := rootID
	shortcutID := ""
	folderName := ""
	var resolvedSegments []string

	for idx, seg := range segments {
		if idx == 0 && isShared {
			sharedFolders, lErr := client.ListSharedWithMeFolders(ctx)
			if lErr != nil {
				return resolvedImportTarget{}, fmt.Errorf("syncer: listar pastas compartilhadas: %w", lErr)
			}
			match, ok := findMatchingRemoteFolder(sharedFolders, seg)
			if !ok {
				// Also check My Drive root for folders/shortcuts marked Shared=true (e.g. "Add to My Drive").
				if rootChildren, rErr := client.ListFolderChildren(ctx, rootID); rErr == nil {
					if rootMatch, rootOK := findMatchingRemoteFolder(rootChildren, seg); rootOK {
						if sf, selected := selectedByID[rootMatch.DriveID]; rootMatch.Shared || (selected && sf.IsShared) {
							match, ok = rootMatch, true
						}
					}
				}
			}
			if !ok {
				return resolvedImportTarget{}, fmt.Errorf("syncer: pasta compartilhada %q não encontrada", seg)
			}
			curID = match.DriveID
			shortcutID = match.ShortcutID
			folderName = match.Name
			resolvedSegments = append(resolvedSegments, fsutil.SanitizeFilename(match.Name))
			continue
		}

		children, lErr := client.ListFolderChildren(ctx, curID)
		if lErr != nil {
			return resolvedImportTarget{}, fmt.Errorf("syncer: listar subpastas de %q: %w", curID, lErr)
		}
		match, ok := findMatchingRemoteFolder(children, seg)
		if !ok {
			return resolvedImportTarget{}, fmt.Errorf("syncer: pasta remota %q não encontrada em %q", seg, strings.Join(segments[:idx], "/"))
		}
		if idx == 0 {
			if sf, selected := selectedByID[match.DriveID]; selected && sf.IsShared {
				isShared = true
			}
		}
		curID = match.DriveID
		shortcutID = match.ShortcutID
		folderName = match.Name
		resolvedSegments = append(resolvedSegments, fsutil.SanitizeFilename(match.Name))
	}

	hierarchy := strings.Join(resolvedSegments, "/")
	return resolvedImportTarget{
		folderID:        curID,
		shortcutID:      shortcutID,
		folderName:      folderName,
		hierarchySubdir: hierarchy,
		localRel:        scopePrefixedSubdir(email, isShared, hierarchy),
		isShared:        isShared,
	}, nil
}

type matchedFolder struct {
	DriveID    string
	ShortcutID string
	Name       string
	Shared     bool
}

func findMatchingRemoteFolder(files []drive.RemoteFile, segment string) (matchedFolder, bool) {
	var exact, sanitized []matchedFolder
	for _, f := range files {
		if f.Trashed {
			continue
		}
		var cand matchedFolder
		switch f.MimeType {
		case drive.FolderMimeType:
			cand = matchedFolder{DriveID: f.ID, Name: f.Name, Shared: f.Shared}
		case drive.ShortcutMimeType:
			if f.ShortcutTarget == nil || f.ShortcutTarget.TargetMimeType != drive.FolderMimeType || f.ShortcutTarget.TargetID == "" {
				continue
			}
			cand = matchedFolder{DriveID: f.ShortcutTarget.TargetID, ShortcutID: f.ID, Name: f.Name, Shared: f.Shared}
		default:
			continue
		}
		if f.Name == segment {
			exact = append(exact, cand)
		} else if fsutil.SanitizeFilename(f.Name) == segment {
			sanitized = append(sanitized, cand)
		}
	}
	if len(exact) > 0 {
		sort.Slice(exact, func(i, j int) bool { return exact[i].DriveID < exact[j].DriveID })
		return exact[0], true
	}
	if len(sanitized) > 0 {
		sort.Slice(sanitized, func(i, j int) bool { return sanitized[i].DriveID < sanitized[j].DriveID })
		return sanitized[0], true
	}
	return matchedFolder{}, false
}

func collectImportAllowedDirs(ctx context.Context, srcAbs, targetLocalRel string, matcher *config.IgnoreMatcher) (map[string]bool, error) {
	allowed := make(map[string]bool)
	if targetLocalRel != "" {
		allowed[targetLocalRel] = true
	}
	err := filepath.WalkDir(srcAbs, func(abs string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			if errors.Is(wErr, os.ErrNotExist) {
				return nil
			}
			return wErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if abs == srcAbs {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || !d.IsDir() {
			return nil
		}
		relSlash, relErr := sourceRelSlash(srcAbs, abs)
		if relErr != nil {
			return relErr
		}
		destRel := joinRel(targetLocalRel, relSlash)
		if matcher.Match(destRel, true) {
			return filepath.SkipDir
		}
		allowed[destRel] = true
		if sanitized := sanitizeRelSegments(destRel); sanitized != "" {
			allowed[sanitized] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return allowed, nil
}

func sanitizeRelSegments(rel string) string {
	if rel == "" {
		return ""
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for i, seg := range parts {
		parts[i] = fsutil.SanitizeFilename(seg)
	}
	return strings.Join(parts, "/")
}

func buildWorkspaceStemIndex(tree *remoteTree) map[string]bool {
	stems := make(map[string]bool)
	for _, rem := range tree.filesByID {
		if rem == nil || !rem.IsWorkspace {
			continue
		}
		parent := parentRel(rem.RelPath)
		stem := stripKnownWorkspaceExt(fsutil.SanitizeFilename(rem.File.Name))
		if stem != "" {
			stems[joinRel(parent, stem)] = true
		}
		localStem := stripKnownWorkspaceExt(filepath.Base(rem.RelPath))
		if localStem != "" {
			stems[joinRel(parent, localStem)] = true
		}
	}
	return stems
}

func isInsyncOrWorkspaceArtifact(abs, destRel string, rem *remoteItem, workspaceStems map[string]bool) bool {
	if rem != nil && rem.IsWorkspace {
		return true
	}
	base := filepath.Base(abs)
	if strings.HasPrefix(strings.ToLower(base), ".insync") {
		return true
	}
	ext := strings.ToLower(filepath.Ext(base))
	if insyncStubExtensions[ext] {
		return true
	}
	if workspaceExportExtensions[ext] || ext == ".desktop" {
		stem := strings.TrimSuffix(base, filepath.Ext(base))
		if stem != "" && workspaceStems[joinRel(parentRel(destRel), stem)] {
			return true
		}
	}
	return false
}

func stripKnownWorkspaceExt(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	if workspaceExportExtensions[ext] || insyncStubExtensions[ext] || ext == ".desktop" {
		return strings.TrimSuffix(name, filepath.Ext(name))
	}
	return name
}

func markAncestorDirs(dst map[string]bool, srcRoot, dir string) {
	cur := filepath.Clean(dir)
	root := filepath.Clean(srcRoot)
	for cur != root && cur != "." && cur != "/" {
		if dst[cur] {
			return
		}
		dst[cur] = true
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
}

func removeEmptySubdirs(dirs map[string]bool) int {
	if len(dirs) == 0 {
		return 0
	}
	sorted := make([]string, 0, len(dirs))
	for d := range dirs {
		sorted = append(sorted, d)
	}
	sort.Slice(sorted, func(i, j int) bool {
		di, dj := strings.Count(sorted[i], string(filepath.Separator)), strings.Count(sorted[j], string(filepath.Separator))
		if di != dj {
			return di > dj
		}
		return sorted[i] > sorted[j]
	})
	removed := 0
	for _, d := range sorted {
		if err := os.Remove(d); err == nil {
			removed++
		}
	}
	return removed
}

func appendSample(dst *[]string, val string, max int) {
	if len(*dst) < max {
		*dst = append(*dst, val)
	}
}
