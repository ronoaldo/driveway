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

// FolderIconSVG is a KDE Breeze-inspired folder icon with the driveway
// rounded-hexagon bidirectional sync emblem as a bottom-right overlay.
const FolderIconSVG = `<?xml version="1.0" encoding="UTF-8"?>
<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 128 128" width="128" height="128" role="img" aria-label="driveway folder">
  <defs>
    <linearGradient id="folderBack" x1="0%" y1="0%" x2="0%" y2="100%">
      <stop offset="0%" stop-color="#2980B9"/>
      <stop offset="100%" stop-color="#1D6FA5"/>
    </linearGradient>
    <linearGradient id="folderFront" x1="0%" y1="0%" x2="0%" y2="100%">
      <stop offset="0%" stop-color="#52B6F5"/>
      <stop offset="100%" stop-color="#2794DF"/>
    </linearGradient>
    <linearGradient id="drivewayEmblem" x1="0%" y1="0%" x2="100%" y2="100%">
      <stop offset="0%" stop-color="#1D99F3"/>
      <stop offset="100%" stop-color="#00ADD8"/>
    </linearGradient>
  </defs>

  <!-- Folder back tab -->
  <path d="M12 28C12 23.6 15.6 20 20 20H48L57 30H108C112.4 30 116 33.6 116 38V50H12V28Z" fill="url(#folderBack)"/>

  <!-- Folder front body -->
  <rect x="10" y="38" width="108" height="72" rx="8" fill="url(#folderFront)"/>
  <path d="M10 46H118" stroke="#FFFFFF" stroke-opacity="0.28" stroke-width="2"/>

  <!-- Driveway hexagon emblem overlay (bottom-right) -->
  <g transform="translate(66 64)">
    <path d="M24 3.4Q29 0.5 34 3.4L47.4 11.1Q52.4 14 52.4 19.8V35.2Q52.4 41 47.4 43.9L34 51.6Q29 54.5 24 51.6L10.6 43.9Q5.6 41 5.6 35.2V19.8Q5.6 14 10.6 11.1Z" fill="#FFFFFF"/>
    <path d="M24.6 5.9Q29 3.4 33.4 5.9L45.1 12.7Q49.5 15.2 49.5 20.3V34.7Q49.5 39.8 45.1 42.3L33.4 49.1Q29 51.6 24.6 49.1L12.9 42.3Q8.5 39.8 8.5 34.7V20.3Q8.5 15.2 12.9 12.7Z" fill="url(#drivewayEmblem)"/>
    <g fill="none" stroke="#FFFFFF" stroke-width="3.6" stroke-linecap="round" stroke-linejoin="round">
      <path d="M18.5 22.5H39"/>
      <path d="M34 18L39 22.5L34 27"/>
      <path d="M39.5 33H19"/>
      <path d="M24 28.5L19 33L24 37.5"/>
    </g>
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
