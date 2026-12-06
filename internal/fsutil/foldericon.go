package fsutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ronoaldo/driveway/internal/assets"
)

const (
	folderIconFilename        = "driveway-folder.svg"
	shortcutErrorIconFilename = "driveway-error.svg"
	directoryEntryName        = ".directory"
)

func resolveDataDir(dataDir string) (string, error) {
	if trimmed := strings.TrimSpace(dataDir); trimmed != "" {
		return trimmed, nil
	}
	dataHome := os.Getenv("XDG_DATA_HOME")
	if dataHome == "" || !filepath.IsAbs(dataHome) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("fsutil: resolve home for icon: %w", err)
		}
		dataHome = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(dataHome, "driveway"), nil
}

func ensureIconFile(dataDir, filename, svg string) (string, error) {
	resolved, err := resolveDataDir(dataDir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(resolved, 0o700); err != nil {
		return "", fmt.Errorf("fsutil: create data dir %q: %w", resolved, err)
	}
	iconPath := filepath.Join(resolved, filename)
	if _, _, err := WriteFileAtomic(iconPath, strings.NewReader(svg), 0o644); err != nil {
		return "", fmt.Errorf("fsutil: write icon %q: %w", iconPath, err)
	}
	return iconPath, nil
}

// EnsureShortcutErrorIcon installs the driveway error-badged SVG icon in dataDir
// and returns its absolute file path.
func EnsureShortcutErrorIcon(dataDir string) (string, error) {
	return ensureIconFile(dataDir, shortcutErrorIconFilename, assets.DrivewayErrorSVG)
}

// EnsureWorkspaceShortcutIcon installs the driveway MIME-type-badged SVG icon for
// a Google Workspace file (such as Docs, Sheets, Slides, Forms, Drawings, or a
// generic non-syncable Workspace file) in dataDir and returns its absolute file path.
func EnsureWorkspaceShortcutIcon(dataDir, mimeType string) (string, error) {
	filename, svg := assets.WorkspaceShortcutIcon(mimeType)
	return ensureIconFile(dataDir, filename, svg)
}

// EnsureFolderIcon installs the driveway folder overlay icon SVG in dataDir and
// writes a FreeDesktop/KDE `.directory` file inside localRoot referencing it.
// If localRoot already has a custom `.directory` file, it is left untouched.
func EnsureFolderIcon(localRoot, dataDir string) error {
	localRoot = strings.TrimSpace(localRoot)
	if localRoot == "" {
		return nil
	}
	if err := os.MkdirAll(localRoot, 0o755); err != nil {
		return fmt.Errorf("fsutil: create local root %q: %w", localRoot, err)
	}

	iconPath, err := ensureIconFile(dataDir, folderIconFilename, assets.DrivewayLogoSVG)
	if err != nil {
		return err
	}

	dirEntryPath := filepath.Join(localRoot, directoryEntryName)
	if _, err := os.Lstat(dirEntryPath); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("fsutil: stat %q: %w", dirEntryPath, err)
	}

	content := fmt.Sprintf("[Desktop Entry]\nIcon=%s\n", iconPath)
	if _, _, err := WriteFileAtomic(dirEntryPath, strings.NewReader(content), 0o644); err != nil {
		return fmt.Errorf("fsutil: write %q: %w", dirEntryPath, err)
	}
	return nil
}
