//go:build linux

package desktopui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsureDesktopIcon(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	dataHome := filepath.Join(tmp, "data_home")
	sysDir := filepath.Join(tmp, "sys_share")

	iconPath := ensureDesktopIcon(dataHome, []string{sysDir})
	wantIcon := filepath.Join(dataHome, "icons", "hicolor", "scalable", "apps", "driveway.svg")
	if iconPath != wantIcon {
		t.Fatalf("ensureDesktopIcon() = %q, want %q", iconPath, wantIcon)
	}

	svgBytes, err := os.ReadFile(wantIcon)
	if err != nil {
		t.Fatalf("read icon svg: %v", err)
	}
	if !strings.Contains(string(svgBytes), "<svg") || !strings.Contains(string(svgBytes), "drivewayBg") {
		t.Fatalf("unexpected icon svg content")
	}

	desktopPath := filepath.Join(dataHome, "applications", "driveway.desktop")
	desktopBytes, err := os.ReadFile(desktopPath)
	if err != nil {
		t.Fatalf("read driveway.desktop: %v", err)
	}
	if !strings.Contains(string(desktopBytes), "Icon=driveway") {
		t.Fatalf("driveway.desktop missing Icon=driveway: %s", string(desktopBytes))
	}
}

func TestEnsureDesktopIconSkipsDesktopWhenSystemPresent(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	dataHome := filepath.Join(tmp, "data_home")
	sysDir := filepath.Join(tmp, "sys_share")
	sysDesktop := filepath.Join(sysDir, "applications", "driveway.desktop")
	if err := os.MkdirAll(filepath.Dir(sysDesktop), 0o755); err != nil {
		t.Fatalf("mkdir sys applications: %v", err)
	}
	if err := os.WriteFile(sysDesktop, []byte("[Desktop Entry]\nName=driveway\n"), 0o644); err != nil {
		t.Fatalf("write sys desktop: %v", err)
	}

	iconPath := ensureDesktopIcon(dataHome, []string{sysDir})
	if iconPath == "" {
		t.Fatalf("expected non-empty iconPath")
	}
	userDesktop := filepath.Join(dataHome, "applications", "driveway.desktop")
	if _, err := os.Stat(userDesktop); !os.IsNotExist(err) {
		t.Fatalf("expected user desktop entry not to be created when system entry exists, err=%v", err)
	}
}

func TestResolveXDGDataDirs_IgnoresRelative(t *testing.T) {
	t.Setenv("XDG_DATA_DIRS", "relative/dir:/usr/local/share:./other:/usr/share")
	dirs := resolveXDGDataDirs()
	if len(dirs) != 2 || dirs[0] != "/usr/local/share" || dirs[1] != "/usr/share" {
		t.Fatalf("resolveXDGDataDirs() = %v, want [/usr/local/share /usr/share]", dirs)
	}
}

func TestEnsureDesktopIconSkipsRewriteWhenIdentical(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	dataHome := filepath.Join(tmp, "data_home")
	sysDir := filepath.Join(tmp, "sys_share")

	iconPath := ensureDesktopIcon(dataHome, []string{sysDir})
	info1, err := os.Stat(iconPath)
	if err != nil {
		t.Fatalf("stat first icon: %v", err)
	}
	// Set an older mtime so we can detect if a second call rewrites the file.
	oldTime := info1.ModTime().Add(-10 * 1e9)
	if err := os.Chtimes(iconPath, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	_ = ensureDesktopIcon(dataHome, []string{sysDir})
	info2, err := os.Stat(iconPath)
	if err != nil {
		t.Fatalf("stat second icon: %v", err)
	}
	if !info2.ModTime().Equal(oldTime) {
		t.Fatalf("expected icon not to be rewritten when content is identical (mtime %v != %v)", info2.ModTime(), oldTime)
	}
}
