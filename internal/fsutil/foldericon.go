package fsutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	folderIconFilename = "driveway-folder.svg"
	directoryEntryName = ".directory"
)

// FolderIconSVG is the driveway project logo (KDE Breeze + Go palette rounded
// hexagon badge with bidirectional sync arrows) used for the local sync root.
const FolderIconSVG = `<?xml version="1.0" encoding="UTF-8"?>
<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 128 128" width="128" height="128" role="img" aria-label="driveway">
  <defs>
    <linearGradient id="drivewayBg" x1="0%" y1="0%" x2="100%" y2="100%">
      <stop offset="0%" stop-color="#1D99F3"/>
      <stop offset="100%" stop-color="#00ADD8"/>
    </linearGradient>
  </defs>

  <!-- Rounded hexagon badge in KDE Breeze + Go palette -->
  <path d="M54 15.8Q64 10 74 15.8L100.8 31.2Q110.8 37 110.8 48.5V79.5Q110.8 91 100.8 96.8L74 112.2Q64 118 54 112.2L27.2 96.8Q17.2 91 17.2 79.5V48.5Q17.2 37 27.2 31.2Z" fill="url(#drivewayBg)"/>

  <!-- Bidirectional sync arrows -->
  <g fill="none" stroke="#FFFFFF" stroke-width="8" stroke-linecap="round" stroke-linejoin="round">
    <path d="M40 48H86"/>
    <path d="M75 38L86 48L75 58"/>
    <path d="M88 80H42"/>
    <path d="M53 70L42 80L53 90"/>
  </g>
</svg>
`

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
	if _, _, err := WriteFileAtomic(iconPath, strings.NewReader(FolderIconSVG), 0o644); err != nil {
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
