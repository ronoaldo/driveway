package webui

import (
	"errors"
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

	if err := validateBrowsePath(resolved); err != nil {
		return LocalBrowseResponse{}, err
	}

	info, err := os.Stat(resolved)
	if err != nil {
		return LocalBrowseResponse{}, normalizeBrowseOSError(err)
	}
	if !info.IsDir() {
		return LocalBrowseResponse{}, errors.New("caminho selecionado não é um diretório")
	}

	entries, err := os.ReadDir(resolved)
	if err != nil {
		return LocalBrowseResponse{}, normalizeBrowseOSError(err)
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
			return "", errors.New("não foi possível localizar a pasta pessoal do usuário")
		}
		if trimmed == "" || trimmed == "~" {
			trimmed = home
		} else {
			trimmed = filepath.Join(home, strings.TrimPrefix(trimmed, "~/"))
		}
	}

	abs, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return "", errors.New("caminho de diretório inválido")
	}
	return abs, nil
}

func validateBrowsePath(abs string) error {
	if isBlockedSystemPath(abs) {
		return fmt.Errorf("acesso ao diretório não permitido: %w", os.ErrPermission)
	}
	home, _ := os.UserHomeDir()
	if target, err := filepath.EvalSymlinks(abs); err == nil {
		if isBlockedSystemPath(target) {
			return fmt.Errorf("acesso ao diretório não permitido: %w", os.ErrPermission)
		}
		if hasHiddenSegmentOutsideHome(target, home) {
			return fmt.Errorf("diretórios ocultos não são permitidos: %w", os.ErrPermission)
		}
	}
	if hasHiddenSegmentOutsideHome(abs, home) {
		return fmt.Errorf("diretórios ocultos não são permitidos: %w", os.ErrPermission)
	}
	return nil
}

func isBlockedSystemPath(abs string) bool {
	clean := filepath.Clean(abs)
	for _, prefix := range []string{"/proc", "/sys", "/dev"} {
		if clean == prefix || strings.HasPrefix(clean, prefix+"/") {
			return true
		}
	}
	return false
}

func hasHiddenSegmentOutsideHome(abs, home string) bool {
	relToCheck := filepath.Clean(abs)
	if home != "" {
		cleanHome := filepath.Clean(home)
		if relToCheck == cleanHome {
			return false
		}
		if rel, err := filepath.Rel(cleanHome, relToCheck); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			relToCheck = rel
		}
	}
	for _, seg := range strings.Split(relToCheck, string(filepath.Separator)) {
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		if strings.HasPrefix(seg, ".") {
			return true
		}
	}
	return false
}

func normalizeBrowseOSError(err error) error {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("diretório não encontrado: %w", os.ErrNotExist)
	case errors.Is(err, os.ErrPermission):
		return fmt.Errorf("acesso ao diretório não permitido: %w", os.ErrPermission)
	default:
		return errors.New("não foi possível acessar o diretório solicitado")
	}
}
