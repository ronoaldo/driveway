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
	folderIconName        = "driveway"
	shortcutErrorIconName = "driveway-error"
	directoryEntryName    = ".directory"
)

func resolveXDGIconThemeDir(dataDir string) (string, error) {
	if trimmed := strings.TrimSpace(dataDir); trimmed != "" {
		clean := filepath.Clean(trimmed)
		base := clean
		if filepath.Base(clean) == "driveway" {
			base = filepath.Dir(clean)
		}
		return filepath.Join(base, "icons", "hicolor", "scalable", "apps"), nil
	}
	dataHome := os.Getenv("XDG_DATA_HOME")
	if dataHome == "" || !filepath.IsAbs(dataHome) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("fsutil: resolve home for icon: %w", err)
		}
		dataHome = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(dataHome, "icons", "hicolor", "scalable", "apps"), nil
}

func ensureThemeIcon(dataDir, iconName, svg string) (string, error) {
	iconDir, err := resolveXDGIconThemeDir(dataDir)
	if err != nil {
		return "", err
	}
	iconPath := filepath.Join(iconDir, iconName+".svg")
	if info, err := os.Lstat(iconPath); err == nil && info.Mode().IsRegular() {
		if existing, err := os.ReadFile(iconPath); err == nil && string(existing) == svg {
			return iconName, nil
		}
	}
	if err := os.MkdirAll(iconDir, 0o755); err != nil {
		return "", fmt.Errorf("fsutil: create icon theme dir %q: %w", iconDir, err)
	}
	if _, _, err := WriteFileAtomic(iconPath, strings.NewReader(svg), 0o644); err != nil {
		return "", fmt.Errorf("fsutil: write icon %q: %w", iconPath, err)
	}
	return iconName, nil
}

// EnsureShortcutErrorIcon installs the driveway error-badged SVG icon into the
// XDG hicolor icon theme directory and returns its theme icon name ("driveway-error").
func EnsureShortcutErrorIcon(dataDir string) (string, error) {
	return ensureThemeIcon(dataDir, shortcutErrorIconName, assets.DrivewayErrorSVG)
}

// EnsureWorkspaceShortcutIcon installs the driveway MIME-type-badged SVG icon for
// a Google Workspace file (such as Docs, Sheets, Slides, Forms, Drawings, or a
// generic non-syncable Workspace file) into the XDG hicolor icon theme directory
// and returns its theme icon name (e.g. "driveway-form", "driveway-link").
func EnsureWorkspaceShortcutIcon(dataDir, mimeType string) (string, error) {
	iconName, svg := assets.WorkspaceShortcutIcon(mimeType)
	return ensureThemeIcon(dataDir, iconName, svg)
}

// EnsureFolderIcon installs the driveway logo SVG into the XDG hicolor icon theme
// directory and writes a FreeDesktop/KDE `.directory` file inside localRoot
// referencing the theme icon name ("driveway"). If localRoot already has a custom
// `.directory` file, it is left untouched.
func EnsureFolderIcon(localRoot, dataDir string) error {
	localRoot = strings.TrimSpace(localRoot)
	if localRoot == "" {
		return nil
	}
	if err := os.MkdirAll(localRoot, 0o755); err != nil {
		return fmt.Errorf("fsutil: create local root %q: %w", localRoot, err)
	}

	iconName, err := ensureThemeIcon(dataDir, folderIconName, assets.DrivewayLogoSVG)
	if err != nil {
		return err
	}

	dirEntryPath := filepath.Join(localRoot, directoryEntryName)
	if _, err := os.Lstat(dirEntryPath); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("fsutil: stat %q: %w", dirEntryPath, err)
	}

	content := fmt.Sprintf("[Desktop Entry]\nIcon=%s\n", iconName)
	if _, _, err := WriteFileAtomic(dirEntryPath, strings.NewReader(content), 0o644); err != nil {
		return fmt.Errorf("fsutil: write %q: %w", dirEntryPath, err)
	}
	return nil
}
