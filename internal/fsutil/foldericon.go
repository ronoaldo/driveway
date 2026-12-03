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
	folderIconFilename = "driveway-folder.svg"
	directoryEntryName = ".directory"
)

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

	if strings.TrimSpace(dataDir) == "" {
		dataHome := os.Getenv("XDG_DATA_HOME")
		if dataHome == "" || !filepath.IsAbs(dataHome) {
			home, err := os.UserHomeDir()
			if err != nil {
				return fmt.Errorf("fsutil: resolve home for folder icon: %w", err)
			}
			dataHome = filepath.Join(home, ".local", "share")
		}
		dataDir = filepath.Join(dataHome, "driveway")
	}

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
