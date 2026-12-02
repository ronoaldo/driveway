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
