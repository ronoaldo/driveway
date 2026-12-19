// Package syncer implements selective synchronization, 3-way merge reconciliation,
// and the background synchronization engine for driveway.
package syncer

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ronoaldo/driveway/internal/drive"
	"github.com/ronoaldo/driveway/internal/fsutil"
	"github.com/ronoaldo/driveway/internal/model"
	"github.com/ronoaldo/driveway/internal/store"
)

const (
	maxShortcutHops   = 10
	maxHierarchyDepth = 64

	myDriveFolderName       = "Drive"
	sharedFolderName        = "Shared"
	legacyMyDriveFolderName = "Meu Drive"
	legacySharedFolderName  = "Compartilhados"
)

// syncScope describes a single active synchronization root mapping a remote Drive folder
// to a local subdirectory under Config.LocalRoot.
type syncScope struct {
	DriveID         string // resolved target folder Drive ID
	ShortcutID      string // original shortcut ID when the selected folder is a Drive shortcut
	Name            string
	LocalSubdir     string // "" for SyncAllMyDrive root, otherwise slash-normalized relative path
	RawLocalSubdir  string // unprefixed local_subdir from selected_folders
	RemoteName      string // live folder/shortcut name on Drive (empty if unknown/root)
	RemoteParentID  string // live parent folder ID on Drive (empty if unknown/root)
	IsShared        bool
	IsRoot          bool
	Recursive       bool
	RemotelyTrashed bool
}

// ListRemoteFolders lists remote Drive folders for selective sync browsing.
//
// When shared is true and parentID is empty, it queries top-level folders from
// "Shared with me" and returns them with IsShared=true.
// When parentID is non-empty (even if shared is true), or when shared is false,
// it lists folders and shortcuts-to-folders inside parentID (defaulting to My Drive
// root when parentID is empty).
func ListRemoteFolders(ctx context.Context, client drive.Client, parentID string, shared bool) ([]model.RemoteFolderInfo, error) {
	if client == nil {
		return nil, ErrUnauthenticated
	}

	resolvedParent := strings.TrimSpace(parentID)
	if shared && resolvedParent == "" {
		files, err := client.ListSharedWithMeFolders(ctx)
		if err != nil {
			return nil, fmt.Errorf("syncer: list shared folders: %w", err)
		}
		out := make([]model.RemoteFolderInfo, 0, len(files))
		for _, f := range files {
			if f.Trashed || f.MimeType != drive.FolderMimeType {
				continue
			}
			out = append(out, model.RemoteFolderInfo{
				DriveID:  f.ID,
				Name:     f.Name,
				ParentID: firstParent(f.Parents),
				IsShared: true,
				HasKids:  true,
			})
		}
		sortRemoteFolderInfos(out)
		return out, nil
	}

	if resolvedParent == "" {
		rootID, err := client.GetRootID(ctx)
		if err != nil {
			return nil, fmt.Errorf("syncer: resolve root folder ID: %w", err)
		}
		if rootID == "" {
			rootID = "root"
		}
		resolvedParent = rootID
	}

	children, err := client.ListFolderChildren(ctx, resolvedParent)
	if err != nil {
		return nil, fmt.Errorf("syncer: list children of %q: %w", resolvedParent, err)
	}

	out := make([]model.RemoteFolderInfo, 0, len(children))
	for _, f := range children {
		if f.Trashed {
			continue
		}
		// Only folders browsed under "Shared with me" (shared == true) belong under Shared/.
		// Drive API sets f.Shared=true even on folders owned by the user in My Drive when shared out.
		isShared := shared
		switch f.MimeType {
		case drive.FolderMimeType:
			out = append(out, model.RemoteFolderInfo{
				DriveID:  f.ID,
				Name:     f.Name,
				ParentID: resolvedParent,
				IsShared: isShared,
				HasKids:  true,
			})
		case drive.ShortcutMimeType:
			if f.ShortcutTarget != nil &&
				f.ShortcutTarget.TargetMimeType == drive.FolderMimeType &&
				f.ShortcutTarget.TargetID != "" {
				out = append(out, model.RemoteFolderInfo{
					DriveID:    f.ShortcutTarget.TargetID,
					Name:       f.Name,
					ParentID:   resolvedParent,
					IsShared:   isShared,
					ShortcutID: f.ID,
					HasKids:    true,
				})
			}
		}
	}

	sortRemoteFolderInfos(out)
	return out, nil
}

type deselectedFolderInfo struct {
	Folder              model.SelectedFolder
	EffectivePath       string
	Trashed             bool
	CoveredByParent     bool
	PreservedForOverlap bool
}

// ApplySelectedFolders replaces the active selective-sync folder list in st.
//
// For any previously selected folder that is no longer selected at its LocalSubdir
// (and not covered by an active ancestor selection), baseline sync nodes under its
// account-prefixed path are removed so the folder stops syncing.
// By default (trashUnselected == false), local files are preserved untouched on disk.
// When trashUnselected is true, deselected local subdirectories are moved to FreeDesktop Trash.
func ApplySelectedFolders(
	ctx context.Context,
	st *store.Store,
	localRoot, trashDataHome, accountEmail string,
	next []model.SelectedFolder,
	trashUnselected bool,
) error {
	_, err := applySelectedFolders(ctx, st, localRoot, trashDataHome, accountEmail, next, trashUnselected)
	return err
}

func applySelectedFolders(
	ctx context.Context,
	st *store.Store,
	localRoot, trashDataHome, accountEmail string,
	next []model.SelectedFolder,
	trashUnselected bool,
) ([]deselectedFolderInfo, error) {
	if st == nil {
		return nil, errors.New("syncer: store must not be nil")
	}

	prev, err := st.ListSelectedFolders(ctx)
	if err != nil {
		return nil, fmt.Errorf("syncer: list previous selected folders: %w", err)
	}

	normalizedNext := make([]model.SelectedFolder, 0, len(next))
	nextByKey := make(map[string]model.SelectedFolder, len(next))
	nextDriveIDs := make(map[string]struct{}, len(next))
	nextEffectiveSubdirs := make([]string, 0, len(next))
	nextRecursiveEffectiveSubdirs := make([]string, 0, len(next))

	for _, f := range next {
		nf := f
		nf.LocalSubdir = normalizeScopeSubdir(f.LocalSubdir, f.Name)
		if _, dupID := nextDriveIDs[nf.DriveID]; dupID && nf.DriveID != "" {
			continue
		}
		normalizedNext = append(normalizedNext, nf)
		nextByKey[nf.DriveID+"\x00"+nf.LocalSubdir] = nf
		if nf.DriveID != "" {
			nextDriveIDs[nf.DriveID] = struct{}{}
		}
		if eff := scopePrefixedSubdir(accountEmail, nf.IsShared, nf.LocalSubdir); eff != "" {
			nextEffectiveSubdirs = append(nextEffectiveSubdirs, eff)
			if nf.Recursive {
				nextRecursiveEffectiveSubdirs = append(nextRecursiveEffectiveSubdirs, eff)
			}
		}
	}

	if err := st.ReplaceSelectedFolders(ctx, normalizedNext); err != nil {
		return nil, fmt.Errorf("syncer: replace selected folders: %w", err)
	}

	for _, nf := range normalizedNext {
		eff := scopePrefixedSubdir(accountEmail, nf.IsShared, nf.LocalSubdir)
		if eff == "" {
			continue
		}
		if nf.Recursive {
			if err := st.DeleteIgnoredLocalFoldersByPrefix(ctx, eff); err != nil {
				return nil, fmt.Errorf("syncer: clear ignored local folders under %q: %w", eff, err)
			}
		} else {
			if err := st.DeleteIgnoredLocalFolder(ctx, eff); err != nil {
				return nil, fmt.Errorf("syncer: clear ignored local folder %q: %w", eff, err)
			}
		}
		if err := st.DeleteFolderConflictByPath(ctx, eff); err != nil {
			return nil, fmt.Errorf("syncer: clear folder conflict for %q: %w", eff, err)
		}
	}

	var deselected []deselectedFolderInfo
	for _, p := range prev {
		prevSubdir := normalizeScopeSubdir(p.LocalSubdir, p.Name)
		prevEffective := scopePrefixedSubdir(accountEmail, p.IsShared, prevSubdir)

		if nextFolder, stillSelected := nextByKey[p.DriveID+"\x00"+prevSubdir]; stillSelected {
			if p.Recursive && !nextFolder.Recursive {
				if err := clearUncoveredBaselineNodes(ctx, st, accountEmail, prevEffective, prevSubdir, normalizedNext); err != nil {
					return nil, fmt.Errorf("syncer: clear deep baseline for shallow folder %q: %w", prevEffective, err)
				}
				if !trashUnselected && prevEffective != "" && localRoot != "" {
					if absDir, pathErr := safeAbsPath(localRoot, prevEffective); pathErr == nil {
						if entries, readErr := os.ReadDir(absDir); readErr == nil {
							for _, d := range entries {
								if d.Type()&os.ModeSymlink != 0 || !d.IsDir() {
									continue
								}
								childEff := joinRel(prevEffective, d.Name())
								if !isSelfOrAncestorOfAny(childEff, nextEffectiveSubdirs) && !isCoveredByAny(childEff, nextRecursiveEffectiveSubdirs) {
									_ = st.AddIgnoredLocalFolder(ctx, childEff)
								}
							}
						}
					}
				}
			}
			continue
		}

		coveredByParent := prevEffective != "" && isCoveredByAny(prevEffective, nextRecursiveEffectiveSubdirs)
		preservedForOverlap := prevEffective != "" && isPrefixUsedByAny(prevEffective, nextEffectiveSubdirs)

		if !coveredByParent {
			if preservedForOverlap {
				if !p.Recursive {
					if p.DriveID != "" {
						if err := st.DeleteDirectFileNodes(ctx, p.DriveID); err != nil {
							return nil, fmt.Errorf("syncer: clear direct file nodes for shallow folder %q: %w", prevEffective, err)
						}
						if _, idStillSelected := nextDriveIDs[p.DriveID]; !idStillSelected {
							if err := st.DeleteNodeByDriveID(ctx, p.DriveID); err != nil {
								return nil, fmt.Errorf("syncer: clear baseline node %q: %w", p.DriveID, err)
							}
						}
					}
				} else {
					if err := clearUncoveredBaselineNodes(ctx, st, accountEmail, prevEffective, prevSubdir, normalizedNext); err != nil {
						return nil, fmt.Errorf("syncer: clear uncovered baseline for folder %q: %w", prevEffective, err)
					}
				}
			} else {
				if prevEffective != "" {
					if err := st.DeleteNodesByPathPrefix(ctx, prevEffective); err != nil {
						return nil, fmt.Errorf("syncer: clear baseline for deselected folder %q: %w", prevEffective, err)
					}
				}
				if prevSubdir != "" && prevSubdir != prevEffective {
					if err := st.DeleteNodesByPathPrefix(ctx, prevSubdir); err != nil {
						return nil, fmt.Errorf("syncer: clear legacy baseline for deselected folder %q: %w", prevSubdir, err)
					}
				}
				if _, idStillSelected := nextDriveIDs[p.DriveID]; !idStillSelected && p.DriveID != "" {
					if err := st.DeleteNodeByDriveID(ctx, p.DriveID); err != nil {
						return nil, fmt.Errorf("syncer: clear baseline node %q: %w", p.DriveID, err)
					}
				}
			}
		}

		trashed := false
		if trashUnselected && prevEffective != "" && localRoot != "" && !preservedForOverlap {
			absPath, pathErr := safeAbsPath(localRoot, prevEffective)
			if pathErr != nil {
				return nil, fmt.Errorf("syncer: validate deselected folder %q: %w", prevEffective, pathErr)
			}
			if _, statErr := os.Lstat(absPath); statErr == nil {
				if _, err := trashPath(absPath, trashDataHome); err != nil {
					return nil, fmt.Errorf("syncer: move deselected folder %q to trash: %w", prevEffective, err)
				}
				trashed = true
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return nil, fmt.Errorf("syncer: stat deselected folder %q: %w", prevEffective, statErr)
			}
		} else if !trashUnselected && prevEffective != "" && !coveredByParent && !isSelfOrAncestorOfAny(prevEffective, nextEffectiveSubdirs) {
			if err := st.AddIgnoredLocalFolder(ctx, prevEffective); err != nil {
				return nil, fmt.Errorf("syncer: mark kept local folder %q ignored: %w", prevEffective, err)
			}
		}

		deselected = append(deselected, deselectedFolderInfo{
			Folder:              p,
			EffectivePath:       prevEffective,
			Trashed:             trashed,
			CoveredByParent:     coveredByParent,
			PreservedForOverlap: preservedForOverlap,
		})
	}

	return deselected, nil
}

func clearUncoveredBaselineNodes(
	ctx context.Context,
	st *store.Store,
	accountEmail, prevEffective, prevSubdir string,
	selections []model.SelectedFolder,
) error {
	nodes, err := st.ListAllNodes(ctx)
	if err != nil {
		return err
	}
	for _, n := range nodes {
		matchesPrev := (prevEffective != "" && isUnderPrefix(n.LocalRelPath, prevEffective)) ||
			(prevSubdir != "" && prevSubdir != prevEffective && isUnderPrefix(n.LocalRelPath, prevSubdir))
		if !matchesPrev {
			continue
		}
		if isNodeCoveredBySelections(n, accountEmail, selections) {
			continue
		}
		if err := st.DeleteNodeByDriveID(ctx, n.DriveID); err != nil {
			return err
		}
	}
	return nil
}

func isNodeCoveredBySelections(n model.SyncNode, accountEmail string, selections []model.SelectedFolder) bool {
	for _, nf := range selections {
		eff := scopePrefixedSubdir(accountEmail, nf.IsShared, nf.LocalSubdir)
		if eff == "" {
			continue
		}
		if nf.Recursive {
			if isUnderPrefix(n.LocalRelPath, eff) {
				return true
			}
		} else {
			if n.LocalRelPath == eff || (!n.IsFolder && parentRel(n.LocalRelPath) == eff) {
				return true
			}
		}
	}
	return false
}

// resolveRemoteHierarchyPath resolves the full sanitized remote folder path
// (relative to My Drive root or the root of a shared folder) by walking Parents up to rootID
// or until a folder has no accessible parent.
func resolveRemoteHierarchyPath(ctx context.Context, client drive.Client, sf model.SelectedFolder, rootID string) (string, error) {
	if client == nil {
		return normalizeScopeSubdir(sf.LocalSubdir, sf.Name), nil
	}

	driveID := strings.TrimSpace(sf.DriveID)
	shortcutID := strings.TrimSpace(sf.ShortcutID)
	startID := shortcutID
	if startID == "" {
		startID = driveID
	}
	if startID == "" {
		return normalizeScopeSubdir(sf.LocalSubdir, sf.Name), nil
	}
	if rootID != "" && startID == rootID {
		return "", nil
	}

	var segments []string
	visited := make(map[string]bool)
	curID := startID

	for depth := 0; depth < maxHierarchyDepth; depth++ {
		if curID == "" || (rootID != "" && curID == rootID) || visited[curID] {
			break
		}
		visited[curID] = true

		rf, err := client.GetFile(ctx, curID)
		if err != nil {
			if isNotFoundOrForbidden(err) {
				if len(segments) == 0 && shortcutID != "" && curID == shortcutID && driveID != "" && driveID != shortcutID {
					curID = driveID
					continue
				}
				break
			}
			return "", fmt.Errorf("syncer: resolve remote hierarchy for %q: %w", curID, err)
		}

		segments = append(segments, fsutil.SanitizeFilename(rf.Name))
		nextParent := firstParent(rf.Parents)
		if nextParent == "" || (rootID != "" && nextParent == rootID) {
			break
		}
		curID = nextParent
	}

	if len(segments) == 0 {
		return normalizeScopeSubdir(sf.LocalSubdir, sf.Name), nil
	}

	for i, j := 0, len(segments)-1; i < j; i, j = i+1, j-1 {
		segments[i], segments[j] = segments[j], segments[i]
	}
	return strings.Join(segments, "/"), nil
}

// disambiguateSelectedSubdirs deduplicates DriveIDs and appends " (<id[:8]>)" suffixes
// when two distinct DriveIDs resolve to the same local_subdir within the same origin.
func disambiguateSelectedSubdirs(folders []model.SelectedFolder) []model.SelectedFolder {
	out := make([]model.SelectedFolder, 0, len(folders))
	seenIDs := make(map[string]bool, len(folders))
	usedSubdirs := make(map[string]string, len(folders))

	for _, f := range folders {
		nf := f
		nf.LocalSubdir = normalizeScopeSubdir(f.LocalSubdir, f.Name)
		if nf.DriveID != "" {
			if seenIDs[nf.DriveID] {
				continue
			}
			seenIDs[nf.DriveID] = true
		}

		if nf.LocalSubdir != "" {
			key := originSubdirKey(nf.IsShared, nf.LocalSubdir)
			if owner, exists := usedSubdirs[key]; exists && owner != nf.DriveID {
				shortID := shortSafeDriveID(nf.DriveID, "dup")
				base := nf.LocalSubdir
				for i := 0; ; i++ {
					var cand string
					if i == 0 {
						cand = fmt.Sprintf("%s (%s)", base, shortID)
					} else {
						cand = fmt.Sprintf("%s (%s-%d)", base, shortID, i)
					}
					candKey := originSubdirKey(nf.IsShared, cand)
					if _, taken := usedSubdirs[candKey]; !taken {
						nf.LocalSubdir = cand
						key = candKey
						break
					}
				}
			}
			usedSubdirs[key] = nf.DriveID
		}

		out = append(out, nf)
	}

	return out
}

func originSubdirKey(isShared bool, subdir string) string {
	if isShared {
		return "shared\x00" + subdir
	}
	return "mydrive\x00" + subdir
}

// resolveScopes determines the active remote->local sync scopes based on cfg, accountEmail, and stored selections.
func resolveScopes(ctx context.Context, client drive.Client, st *store.Store, cfg model.Config, accountEmail string) ([]syncScope, error) {
	selected, err := st.ListSelectedFolders(ctx)
	if err != nil {
		return nil, fmt.Errorf("syncer: list selected folders: %w", err)
	}

	myDrivePrefix := scopeBasePrefix(accountEmail, false)
	var scopes []syncScope

	if cfg.SyncAllMyDrive {
		rootID, err := client.GetRootID(ctx)
		if err != nil {
			return nil, fmt.Errorf("syncer: resolve My Drive root ID: %w", err)
		}
		if rootID == "" {
			rootID = "root"
		}
		scopes = append(scopes, syncScope{
			DriveID:     rootID,
			Name:        myDriveFolderName,
			LocalSubdir: myDrivePrefix,
			IsShared:    false,
			IsRoot:      true,
			Recursive:   true,
		})
	} else if cfg.SyncRootFiles {
		rootID, err := client.GetRootID(ctx)
		if err != nil {
			return nil, fmt.Errorf("syncer: resolve My Drive root ID: %w", err)
		}
		if rootID == "" {
			rootID = "root"
		}
		scopes = append(scopes, syncScope{
			DriveID:     rootID,
			Name:        myDriveFolderName,
			LocalSubdir: myDrivePrefix,
			IsShared:    false,
			IsRoot:      true,
			Recursive:   false,
		})
	}

	for _, sf := range selected {
		if cfg.SyncAllMyDrive && !sf.IsShared {
			continue
		}
		targetID, shortcutID, remoteName, remoteParentID, err := resolveScopeTargetWithMeta(ctx, client, sf)
		if err != nil {
			return nil, err
		}
		rawSubdir := normalizeScopeSubdir(sf.LocalSubdir, sf.Name)
		fullSubdir := scopePrefixedSubdir(accountEmail, sf.IsShared, rawSubdir)
		name := sf.Name
		if name == "" && fullSubdir != "" {
			name = path.Base(fullSubdir)
		}
		if targetID == "" {
			if sf.DriveID != "" {
				scopes = append(scopes, syncScope{
					DriveID:         sf.DriveID,
					ShortcutID:      sf.ShortcutID,
					Name:            name,
					LocalSubdir:     fullSubdir,
					RawLocalSubdir:  rawSubdir,
					IsShared:        sf.IsShared,
					Recursive:       sf.Recursive,
					RemotelyTrashed: true,
				})
			}
			continue
		}
		scopes = append(scopes, syncScope{
			DriveID:        targetID,
			ShortcutID:     shortcutID,
			Name:           name,
			LocalSubdir:    fullSubdir,
			RawLocalSubdir: rawSubdir,
			RemoteName:     remoteName,
			RemoteParentID: remoteParentID,
			IsShared:       sf.IsShared,
			Recursive:      sf.Recursive,
		})
	}

	return deduplicateScopes(scopes), nil
}

func deduplicateScopes(scopes []syncScope) []syncScope {
	if len(scopes) <= 1 {
		return scopes
	}

	hasRecursiveID := make(map[string]bool, len(scopes))
	for _, s := range scopes {
		if s.DriveID != "" && s.Recursive {
			hasRecursiveID[s.DriveID] = true
		}
	}

	sorted := make([]syncScope, 0, len(scopes))
	for _, s := range scopes {
		if s.DriveID != "" && !s.Recursive && hasRecursiveID[s.DriveID] {
			continue
		}
		sorted = append(sorted, s)
	}

	sort.SliceStable(sorted, func(i, j int) bool {
		di, dj := pathDepth(sorted[i].LocalSubdir), pathDepth(sorted[j].LocalSubdir)
		if di != dj {
			return di < dj
		}
		if sorted[i].LocalSubdir != sorted[j].LocalSubdir {
			return sorted[i].LocalSubdir < sorted[j].LocalSubdir
		}
		if sorted[i].Recursive != sorted[j].Recursive {
			return sorted[i].Recursive
		}
		return sorted[i].DriveID < sorted[j].DriveID
	})

	kept := make([]syncScope, 0, len(sorted))
	seenDriveIDs := make(map[string]bool, len(sorted))
	for _, cand := range sorted {
		if cand.DriveID != "" && seenDriveIDs[cand.DriveID] {
			continue
		}
		redundant := false
		for _, parent := range kept {
			if parent.Recursive && parent.IsShared == cand.IsShared && isUnderPrefix(cand.LocalSubdir, parent.LocalSubdir) {
				redundant = true
				break
			}
		}
		if redundant {
			continue
		}
		if cand.DriveID != "" {
			seenDriveIDs[cand.DriveID] = true
		}
		kept = append(kept, cand)
	}
	return kept
}

// resolveScopeTarget resolves Drive shortcuts on a SelectedFolder to its underlying target folder ID,
// guarding against cyclic shortcut chains.
func resolveScopeTarget(ctx context.Context, client drive.Client, sf model.SelectedFolder) (targetID string, shortcutID string, err error) {
	targetID, shortcutID, _, _, err = resolveScopeTargetWithMeta(ctx, client, sf)
	return targetID, shortcutID, err
}

func resolveScopeTargetWithMeta(ctx context.Context, client drive.Client, sf model.SelectedFolder) (targetID, shortcutID, remoteName, remoteParentID string, err error) {
	curID := strings.TrimSpace(sf.DriveID)
	shortcutID = strings.TrimSpace(sf.ShortcutID)
	if curID == "" {
		return "", "", "", "", nil
	}

	if shortcutID != "" && shortcutID != curID {
		scFile, scErr := client.GetFile(ctx, shortcutID)
		if scErr != nil {
			if drive.IsNotFound(scErr) {
				return "", shortcutID, "", "", nil
			}
			return "", "", "", "", fmt.Errorf("syncer: inspect selected shortcut %q: %w", shortcutID, scErr)
		}
		if scFile.Trashed {
			return "", shortcutID, "", "", nil
		}
		if scFile.MimeType == drive.ShortcutMimeType {
			remoteName = scFile.Name
			remoteParentID = firstParent(scFile.Parents)
			if scFile.ShortcutTarget != nil && scFile.ShortcutTarget.TargetID != "" {
				curID = scFile.ShortcutTarget.TargetID
			}
		}
	}

	visited := map[string]bool{curID: true}
	for hop := 0; hop < maxShortcutHops; hop++ {
		rf, err := client.GetFile(ctx, curID)
		if err != nil {
			if drive.IsNotFound(err) {
				// Target folder is missing or inaccessible; skip cleanly without deleting local files.
				return "", shortcutID, "", "", nil
			}
			return "", "", "", "", fmt.Errorf("syncer: inspect selected folder %q: %w", curID, err)
		}
		if rf.Trashed {
			return "", shortcutID, "", "", nil
		}
		if rf.MimeType != drive.ShortcutMimeType {
			if remoteName == "" {
				remoteName = rf.Name
				remoteParentID = firstParent(rf.Parents)
			}
			return rf.ID, shortcutID, remoteName, remoteParentID, nil
		}
		if rf.ShortcutTarget == nil || rf.ShortcutTarget.TargetID == "" {
			return "", shortcutID, "", "", nil
		}
		if shortcutID == "" {
			shortcutID = rf.ID
		}
		if remoteName == "" {
			remoteName = rf.Name
			remoteParentID = firstParent(rf.Parents)
		}
		nextID := rf.ShortcutTarget.TargetID
		if visited[nextID] {
			return "", shortcutID, "", "", nil
		}
		visited[nextID] = true
		curID = nextID
	}

	return "", shortcutID, "", "", nil
}

// resolveFolderShortcut follows a folder shortcut to its target folder ID, rejecting cycles or non-folder targets.
func resolveFolderShortcut(ctx context.Context, client drive.Client, shortcut drive.RemoteFile, visited map[string]bool) (targetID string, targetFile *drive.RemoteFile, ok bool, err error) {
	if shortcut.ShortcutTarget == nil ||
		shortcut.ShortcutTarget.TargetMimeType != drive.FolderMimeType ||
		shortcut.ShortcutTarget.TargetID == "" {
		return "", nil, false, nil
	}

	curID := shortcut.ShortcutTarget.TargetID
	seenChain := map[string]bool{shortcut.ID: true}
	for hop := 0; hop < maxShortcutHops; hop++ {
		if visited[curID] || seenChain[curID] {
			return "", nil, false, nil
		}
		seenChain[curID] = true

		rf, err := client.GetFile(ctx, curID)
		if err != nil {
			if drive.IsNotFound(err) {
				return "", nil, false, nil
			}
			return "", nil, false, fmt.Errorf("syncer: resolve shortcut target %q: %w", curID, err)
		}
		if rf.Trashed {
			return "", nil, false, nil
		}
		if rf.MimeType == drive.FolderMimeType {
			return rf.ID, rf, true, nil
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

func normalizeScopeSubdir(subdir, fallbackName string) string {
	raw := strings.Split(filepath.ToSlash(subdir), "/")
	parts := make([]string, 0, len(raw))
	for _, seg := range raw {
		seg = strings.TrimSpace(seg)
		if seg == "" || seg == "." {
			continue
		}
		parts = append(parts, fsutil.SanitizeFilename(seg))
	}
	if len(parts) > 0 {
		return strings.Join(parts, "/")
	}
	if strings.TrimSpace(fallbackName) != "" {
		return fsutil.SanitizeFilename(fallbackName)
	}
	return ""
}

func sanitizeAccountPrefix(accountEmail string) string {
	trimmed := strings.TrimSpace(accountEmail)
	if trimmed == "" {
		return ""
	}
	return fsutil.SanitizeFilename(trimmed)
}

func scopeBasePrefix(accountEmail string, isShared bool) string {
	origin := myDriveFolderName
	if isShared {
		origin = sharedFolderName
	}
	return joinRel(sanitizeAccountPrefix(accountEmail), origin)
}

func stripOriginPrefix(relSubdir, accountEmail string, isShared bool) string {
	if relSubdir == "" {
		return ""
	}
	origins := []string{myDriveFolderName, legacyMyDriveFolderName}
	if isShared {
		origins = []string{sharedFolderName, legacySharedFolderName}
	}
	acct := sanitizeAccountPrefix(accountEmail)
	for _, origin := range origins {
		if acct != "" {
			fullOrigin := acct + "/" + origin
			if relSubdir == fullOrigin {
				return ""
			}
			if strings.HasPrefix(relSubdir, fullOrigin+"/") {
				return strings.TrimPrefix(relSubdir, fullOrigin+"/")
			}
		}
		if strings.HasPrefix(relSubdir, origin+"/") {
			return strings.TrimPrefix(relSubdir, origin+"/")
		}
	}
	return relSubdir
}

// MigrateOriginPrefixes idempotently renames legacy local origin directories
// ("Meu Drive" -> "Drive", "Compartilhados" -> "Shared") under <localRoot>/<sanitizedEmail>/
// and updates the corresponding sync_nodes baseline paths in st.
func MigrateOriginPrefixes(ctx context.Context, st *store.Store, localRoot, accountEmail string) error {
	acct := sanitizeAccountPrefix(accountEmail)
	if acct == "" {
		return nil
	}

	migrations := []struct {
		oldName string
		newName string
	}{
		{oldName: legacyMyDriveFolderName, newName: myDriveFolderName},
		{oldName: legacySharedFolderName, newName: sharedFolderName},
	}

	for _, m := range migrations {
		if localRoot != "" {
			oldRel := joinRel(acct, m.oldName)
			newRel := joinRel(acct, m.newName)
			oldDir, err := safeAbsPath(localRoot, oldRel)
			if err != nil {
				return fmt.Errorf("syncer: validate legacy origin path %q: %w", oldRel, err)
			}
			newDir, err := safeAbsPath(localRoot, newRel)
			if err != nil {
				return fmt.Errorf("syncer: validate new origin path %q: %w", newRel, err)
			}
			if _, err := os.Lstat(oldDir); err == nil {
				if _, newErr := os.Lstat(newDir); errors.Is(newErr, os.ErrNotExist) {
					if err := os.Rename(oldDir, newDir); err != nil {
						return fmt.Errorf("syncer: migrate origin directory %q -> %q: %w", oldDir, newDir, err)
					}
				}
			}
		}

		if st != nil {
			oldPrefix := joinRel(acct, m.oldName)
			newPrefix := joinRel(acct, m.newName)
			if err := st.MigrateNodePathPrefix(ctx, oldPrefix, newPrefix); err != nil {
				return fmt.Errorf("syncer: migrate origin prefix %q -> %q: %w", oldPrefix, newPrefix, err)
			}
		}
	}

	return nil
}

func scopePrefixedSubdir(accountEmail string, isShared bool, rawSubdir string) string {
	clean := normalizeScopeSubdir(rawSubdir, "")
	stripped := stripOriginPrefix(clean, accountEmail, isShared)
	return joinRel(scopeBasePrefix(accountEmail, isShared), stripped)
}

func isCoveredByAny(candidate string, ancestors []string) bool {
	for _, a := range ancestors {
		if isUnderPrefix(candidate, a) {
			return true
		}
	}
	return false
}

func isNotFoundOrForbidden(err error) bool {
	var apiErr *drive.APIError
	return errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusNotFound || apiErr.StatusCode == http.StatusForbidden)
}

func normalizeRelPath(p string) string {
	p = strings.TrimSpace(filepath.ToSlash(p))
	if p == "" {
		return ""
	}
	p = path.Clean(p)
	p = strings.Trim(p, "/")
	if p == "" || p == "." {
		return ""
	}
	return p
}

func joinRel(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "/" + name
}

func parentRel(relPath string) string {
	idx := strings.LastIndex(relPath, "/")
	if idx < 0 {
		return ""
	}
	return relPath[:idx]
}

func pathDepth(relPath string) int {
	if relPath == "" {
		return 0
	}
	return strings.Count(relPath, "/") + 1
}

func isUnderPrefix(relPath, prefix string) bool {
	if prefix == "" {
		return true
	}
	return relPath == prefix || strings.HasPrefix(relPath, prefix+"/")
}

func isPrefixUsedByAny(candidate string, active []string) bool {
	for _, a := range active {
		if a == candidate || strings.HasPrefix(a, candidate+"/") || strings.HasPrefix(candidate, a+"/") {
			return true
		}
	}
	return false
}

func firstParent(parents []string) string {
	if len(parents) == 0 {
		return ""
	}
	return parents[0]
}

func trashPath(absPath, trashDataHome string) (string, error) {
	if trashDataHome != "" {
		return fsutil.MoveToTrashInDataHome(absPath, trashDataHome)
	}
	return fsutil.MoveToTrash(absPath)
}

func shortSafeDriveID(driveID, emptyFallback string) string {
	if driveID == "" {
		return emptyFallback
	}
	s := fsutil.SanitizeFilename(driveID)
	if len(s) > 8 {
		s = s[:8]
	}
	return fsutil.SanitizeFilename(s)
}

// safeAbsPath resolves relPath inside localRoot, rejecting empty paths, absolute
// paths, ".." segments, NUL bytes, path escapes, and any symlink component under localRoot.
func safeAbsPath(localRoot, relPath string) (string, error) {
	if strings.TrimSpace(localRoot) == "" {
		return "", errors.New("syncer: local root must not be empty")
	}
	root := filepath.Clean(localRoot)
	if relPath == "" {
		return "", errors.New("syncer: relative path must not be empty")
	}
	if strings.ContainsRune(relPath, '\x00') {
		return "", errors.New("syncer: relative path contains NUL byte")
	}
	slash := filepath.ToSlash(relPath)
	if strings.HasPrefix(slash, "/") || filepath.IsAbs(relPath) {
		return "", fmt.Errorf("syncer: relative path %q must not be absolute", relPath)
	}
	parts := strings.Split(slash, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("syncer: invalid relative path segment %q in %q", seg, relPath)
		}
	}

	joined := filepath.Join(append([]string{root}, parts...)...)
	relCheck, err := filepath.Rel(root, joined)
	if err != nil || relCheck == "." || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("syncer: path %q escapes local root", relPath)
	}

	cur := root
	for i, seg := range parts {
		cur = filepath.Join(cur, seg)
		info, lErr := os.Lstat(cur)
		if lErr != nil {
			if errors.Is(lErr, os.ErrNotExist) {
				break
			}
			return "", fmt.Errorf("syncer: lstat %q: %w", cur, lErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("syncer: refusing symlink component %q", cur)
		}
		if i < len(parts)-1 && !info.IsDir() {
			return "", fmt.Errorf("syncer: non-directory parent component %q", cur)
		}
	}
	return joined, nil
}

func sortRemoteFolderInfos(items []model.RemoteFolderInfo) {
	sort.Slice(items, func(i, j int) bool {
		li := strings.ToLower(items[i].Name)
		lj := strings.ToLower(items[j].Name)
		if li != lj {
			return li < lj
		}
		return items[i].DriveID < items[j].DriveID
	})
}
