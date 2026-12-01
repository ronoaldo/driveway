package webui

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// LocalDirEntry represents a subdirectory on the local filesystem.
type LocalDirEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// LocalBrowseResponse contains the current directory, its parent, and non-hidden child directories.
type LocalBrowseResponse struct {
	Current string          `json:"current"`
	Parent  string          `json:"parent"`
	Dirs    []LocalDirEntry `json:"dirs"`
}

// BrowseLocalDirs lists non-hidden subdirectories of path for visual folder selection.
// When path is empty, it defaults to the current user's home directory.
func BrowseLocalDirs(path string) (LocalBrowseResponse, error) {
	resolved, err := resolveLocalPath(path)
	if err != nil {
		return LocalBrowseResponse{}, err
	}

	info, err := os.Stat(resolved)
	if err != nil {
		return LocalBrowseResponse{}, fmt.Errorf("browse %s: %w", resolved, err)
	}
	if !info.IsDir() {
		return LocalBrowseResponse{}, fmt.Errorf("browse %s: not a directory", resolved)
	}

	entries, err := os.ReadDir(resolved)
	if err != nil {
		return LocalBrowseResponse{}, fmt.Errorf("read dir %s: %w", resolved, err)
	}

	dirs := make([]LocalDirEntry, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		fullPath := filepath.Join(resolved, name)
		isDir := entry.IsDir()
		if !isDir && entry.Type()&os.ModeSymlink != 0 {
			if targetInfo, statErr := os.Stat(fullPath); statErr == nil && targetInfo.IsDir() {
				isDir = true
			}
		}
		if !isDir {
			continue
		}
		dirs = append(dirs, LocalDirEntry{
			Name: name,
			Path: fullPath,
		})
	}

	slices.SortFunc(dirs, func(a, b LocalDirEntry) int {
		if cmp := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.Name, b.Name)
	})

	parent := filepath.Dir(resolved)
	if parent == resolved {
		parent = ""
	}

	return LocalBrowseResponse{
		Current: resolved,
		Parent:  parent,
		Dirs:    dirs,
	}, nil
}

func resolveLocalPath(path string) (string, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" || trimmed == "~" || strings.HasPrefix(trimmed, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve user home dir: %w", err)
		}
		if trimmed == "" || trimmed == "~" {
			trimmed = home
		} else {
			trimmed = filepath.Join(home, strings.TrimPrefix(trimmed, "~/"))
		}
	}

	abs, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return "", fmt.Errorf("resolve path %q: %w", path, err)
	}
	return abs, nil
}
