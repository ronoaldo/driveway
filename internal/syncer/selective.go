// Package syncer implements selective synchronization, 3-way merge reconciliation,
// and the background synchronization engine for driveway.
package syncer

import (
	"context"
	"errors"
	"fmt"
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

const maxShortcutHops = 10

// syncScope describes a single active synchronization root mapping a remote Drive folder
// to a local subdirectory under Config.LocalRoot.
type syncScope struct {
	DriveID     string // resolved target folder Drive ID
	ShortcutID  string // original shortcut ID when the selected folder is a Drive shortcut
	Name        string
	LocalSubdir string // "" for SyncAllMyDrive root, otherwise slash-normalized relative path
	IsShared    bool
}

// ListRemoteFolders lists remote Drive folders for selective sync browsing.
//
// When shared is true, it queries folders from "Shared with me" and returns them with IsShared=true.
// When shared is false, it lists folders and shortcuts-to-folders inside parentID
// (defaulting to My Drive root when parentID is empty).
func ListRemoteFolders(ctx context.Context, client drive.Client, parentID string, shared bool) ([]model.RemoteFolderInfo, error) {
	if client == nil {
		return nil, ErrUnauthenticated
	}

	if shared {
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

	resolvedParent := strings.TrimSpace(parentID)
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
		switch f.MimeType {
		case drive.FolderMimeType:
			out = append(out, model.RemoteFolderInfo{
				DriveID:  f.ID,
				Name:     f.Name,
				ParentID: resolvedParent,
				IsShared: f.Shared,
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
					IsShared:   f.Shared,
					ShortcutID: f.ID,
					HasKids:    true,
				})
			}
		}
	}

	sortRemoteFolderInfos(out)
	return out, nil
}

// ApplySelectedFolders replaces the active selective-sync folder list in st.
//
// For any previously selected folder that is no longer selected at its LocalSubdir,
// baseline sync nodes under that prefix are removed so the folder stops syncing.
// By default (trashUnselected == false), local files are preserved untouched on disk.
// When trashUnselected is true, deselected local subdirectories are moved to FreeDesktop Trash.
func ApplySelectedFolders(
	ctx context.Context,
	st *store.Store,
	localRoot, trashDataHome string,
	next []model.SelectedFolder,
	trashUnselected bool,
) error {
	if st == nil {
		return errors.New("syncer: store must not be nil")
	}

	prev, err := st.ListSelectedFolders(ctx)
	if err != nil {
		return fmt.Errorf("syncer: list previous selected folders: %w", err)
	}

	normalizedNext := make([]model.SelectedFolder, 0, len(next))
	nextByKey := make(map[string]struct{}, len(next))
	nextDriveIDs := make(map[string]struct{}, len(next))
	nextSubdirs := make([]string, 0, len(next))

	for _, f := range next {
		nf := f
		nf.LocalSubdir = normalizeScopeSubdir(f.LocalSubdir, f.Name)
		normalizedNext = append(normalizedNext, nf)
		nextByKey[nf.DriveID+"\x00"+nf.LocalSubdir] = struct{}{}
		nextDriveIDs[nf.DriveID] = struct{}{}
		if nf.LocalSubdir != "" {
			nextSubdirs = append(nextSubdirs, nf.LocalSubdir)
		}
	}

	if err := st.ReplaceSelectedFolders(ctx, normalizedNext); err != nil {
		return fmt.Errorf("syncer: replace selected folders: %w", err)
	}

	for _, p := range prev {
		prevSubdir := normalizeScopeSubdir(p.LocalSubdir, p.Name)
		if _, stillSelected := nextByKey[p.DriveID+"\x00"+prevSubdir]; stillSelected {
			continue
		}

		if prevSubdir != "" {
			if err := st.DeleteNodesByPathPrefix(ctx, prevSubdir); err != nil {
				return fmt.Errorf("syncer: clear baseline for deselected folder %q: %w", prevSubdir, err)
			}
		}
		if _, idStillSelected := nextDriveIDs[p.DriveID]; !idStillSelected && p.DriveID != "" {
			if err := st.DeleteNodeByDriveID(ctx, p.DriveID); err != nil {
				return fmt.Errorf("syncer: clear baseline node %q: %w", p.DriveID, err)
			}
		}

		if trashUnselected && prevSubdir != "" && localRoot != "" && !isPrefixUsedByAny(prevSubdir, nextSubdirs) {
			absPath := filepath.Join(localRoot, filepath.FromSlash(prevSubdir))
			if _, statErr := os.Lstat(absPath); statErr == nil {
				if _, err := trashPath(absPath, trashDataHome); err != nil {
					return fmt.Errorf("syncer: move deselected folder %q to trash: %w", prevSubdir, err)
				}
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return fmt.Errorf("syncer: stat deselected folder %q: %w", prevSubdir, statErr)
			}
		}
	}

	return nil
}

// resolveScopes determines the active remote->local sync scopes based on cfg and stored selections.
func resolveScopes(ctx context.Context, client drive.Client, st *store.Store, cfg model.Config) ([]syncScope, error) {
	if cfg.SyncAllMyDrive {
		rootID, err := client.GetRootID(ctx)
		if err != nil {
			return nil, fmt.Errorf("syncer: resolve My Drive root ID: %w", err)
		}
		if rootID == "" {
			rootID = "root"
		}
		return []syncScope{
			{
				DriveID:     rootID,
				Name:        "Meu Drive",
				LocalSubdir: "",
				IsShared:    false,
			},
		}, nil
	}

	selected, err := st.ListSelectedFolders(ctx)
	if err != nil {
		return nil, fmt.Errorf("syncer: list selected folders: %w", err)
	}

	scopes := make([]syncScope, 0, len(selected))
	for _, sf := range selected {
		targetID, shortcutID, err := resolveScopeTarget(ctx, client, sf)
		if err != nil {
			return nil, err
		}
		if targetID == "" {
			continue
		}
		subdir := normalizeScopeSubdir(sf.LocalSubdir, sf.Name)
		name := sf.Name
		if name == "" && subdir != "" {
			name = path.Base(subdir)
		}
		scopes = append(scopes, syncScope{
			DriveID:     targetID,
			ShortcutID:  shortcutID,
			Name:        name,
			LocalSubdir: subdir,
			IsShared:    sf.IsShared,
		})
	}
	return scopes, nil
}

// resolveScopeTarget resolves Drive shortcuts on a SelectedFolder to its underlying target folder ID,
// guarding against cyclic shortcut chains.
func resolveScopeTarget(ctx context.Context, client drive.Client, sf model.SelectedFolder) (targetID string, shortcutID string, err error) {
	curID := strings.TrimSpace(sf.DriveID)
	shortcutID = strings.TrimSpace(sf.ShortcutID)
	if curID == "" {
		return "", "", nil
	}

	visited := map[string]bool{curID: true}
	for hop := 0; hop < maxShortcutHops; hop++ {
		rf, err := client.GetFile(ctx, curID)
		if err != nil {
			if drive.IsNotFound(err) {
				// Target folder is missing or inaccessible; skip cleanly without deleting local files.
				return "", "", nil
			}
			return "", "", fmt.Errorf("syncer: inspect selected folder %q: %w", curID, err)
		}
		if rf.Trashed {
			return "", "", nil
		}
		if rf.MimeType != drive.ShortcutMimeType {
			return rf.ID, shortcutID, nil
		}
		if rf.ShortcutTarget == nil || rf.ShortcutTarget.TargetID == "" {
			return "", "", nil
		}
		if shortcutID == "" {
			shortcutID = rf.ID
		}
		nextID := rf.ShortcutTarget.TargetID
		if visited[nextID] {
			return "", "", nil
		}
		visited[nextID] = true
		curID = nextID
	}

	return "", "", nil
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
	clean := normalizeRelPath(subdir)
	if clean != "" {
		return clean
	}
	if strings.TrimSpace(fallbackName) != "" {
		return fsutil.SanitizeFilename(fallbackName)
	}
	return ""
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
