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

// EnsureShortcutErrorIcon installs the driveway error-badged SVG icon in dataDir
// and returns its absolute file path.
func EnsureShortcutErrorIcon(dataDir string) (string, error) {
	resolved, err := resolveDataDir(dataDir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(resolved, 0o700); err != nil {
		return "", fmt.Errorf("fsutil: create data dir %q: %w", resolved, err)
	}
	iconPath := filepath.Join(resolved, shortcutErrorIconFilename)
	if _, _, err := WriteFileAtomic(iconPath, strings.NewReader(assets.DrivewayErrorSVG), 0o644); err != nil {
		return "", fmt.Errorf("fsutil: write shortcut error icon %q: %w", iconPath, err)
	}
	return iconPath, nil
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

	resolved, err := resolveDataDir(dataDir)
	if err != nil {
		return err
	}
	dataDir = resolved

	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return fmt.Errorf("fsutil: create data dir %q: %w", dataDir, err)
	}

	iconPath := filepath.Join(dataDir, folderIconFilename)
	if _, _, err := WriteFileAtomic(iconPath, strings.NewReader(assets.DrivewayLogoSVG), 0o644); err != nil {
		return fmt.Errorf("fsutil: write folder icon %q: %w", iconPath, err)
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
