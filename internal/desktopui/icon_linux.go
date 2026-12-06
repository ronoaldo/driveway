//go:build linux

package desktopui

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/ronoaldo/driveway/internal/assets"
	"github.com/ronoaldo/driveway/internal/fsutil"
)

const (
	appID              = "driveway"
	desktopEntryFile   = "driveway.desktop"
	appIconRelPath     = "icons/hicolor/scalable/apps/driveway.svg"
	desktopEntryFormat = `[Desktop Entry]
Type=Application
Name=driveway
Comment=Sincronizador bidirecional de Google Drive
Comment[en]=Bidirectional Google Drive synchronizer
Exec=driveway ui
Icon=driveway
Terminal=false
Categories=Network;FileTransfer;
StartupNotify=true
`
)

// ensureDesktopIcon installs the project SVG icon and .desktop entry into the
// user's XDG data directory when not already present in system data dirs so
// Wayland compositors (which resolve window icons via app_id -> .desktop -> Icon)
// and GTK3 icon themes can display the driveway icon even for uninstalled builds.
// It returns the path to an SVG icon file suitable for gtk_window_set_icon_from_file.
func ensureDesktopIcon(dataHome string, sysDataDirs []string) string {
	dataHome = strings.TrimSpace(dataHome)
	if dataHome == "" {
		dataHome = resolveXDGDataHome()
	}
	if dataHome == "" {
		return ""
	}

	userIconPath := filepath.Join(dataHome, filepath.FromSlash(appIconRelPath))
	if err := os.MkdirAll(filepath.Dir(userIconPath), 0o755); err == nil {
		if existing, readErr := os.ReadFile(userIconPath); readErr != nil || string(existing) != assets.DrivewayLogoSVG {
			if _, _, err := fsutil.WriteFileAtomic(userIconPath, strings.NewReader(assets.DrivewayLogoSVG), 0o644); err != nil {
				userIconPath = ""
			}
		}
	} else {
		userIconPath = ""
	}

	// Ensure a .desktop entry exists so Wayland compositors can map app_id="driveway"
	// to Icon=driveway when running from an uninstalled binary.
	if !hasDesktopEntry(dataHome, sysDataDirs) {
		userDesktopPath := filepath.Join(dataHome, "applications", desktopEntryFile)
		if err := os.MkdirAll(filepath.Dir(userDesktopPath), 0o755); err == nil {
			_, _, _ = fsutil.WriteFileAtomic(userDesktopPath, strings.NewReader(desktopEntryFormat), 0o644)
		}
	}

	if userIconPath != "" {
		return userIconPath
	}
	for _, dir := range sysDataDirs {
		candidate := filepath.Join(dir, filepath.FromSlash(appIconRelPath))
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return ""
}

func resolveXDGDataHome() string {
	if dataHome := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); dataHome != "" && filepath.IsAbs(dataHome) {
		return dataHome
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".local", "share")
}

func resolveXDGDataDirs() []string {
	raw := strings.TrimSpace(os.Getenv("XDG_DATA_DIRS"))
	if raw == "" {
		return []string{"/usr/local/share", "/usr/share"}
	}
	var dirs []string
	for _, d := range filepath.SplitList(raw) {
		if d = strings.TrimSpace(d); d != "" && filepath.IsAbs(d) {
			dirs = append(dirs, d)
		}
	}
	return dirs
}

func hasDesktopEntry(dataHome string, sysDataDirs []string) bool {
	if _, err := os.Stat(filepath.Join(dataHome, "applications", desktopEntryFile)); err == nil {
		return true
	}
	for _, dir := range sysDataDirs {
		if _, err := os.Stat(filepath.Join(dir, "applications", desktopEntryFile)); err == nil {
			return true
		}
	}
	return false
}
