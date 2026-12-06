package fsutil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsureFolderIcon(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	localRoot := filepath.Join(tmp, "Driveway")
	dataDir := filepath.Join(tmp, "share", "driveway")

	if err := EnsureFolderIcon(localRoot, dataDir); err != nil {
		t.Fatalf("EnsureFolderIcon() error = %v", err)
	}

	iconPath := filepath.Join(tmp, "share", "icons", "hicolor", "scalable", "apps", "driveway.svg")
	svgBytes, err := os.ReadFile(iconPath)
	if err != nil {
		t.Fatalf("read icon svg: %v", err)
	}
	if !strings.Contains(string(svgBytes), "<svg") || !strings.Contains(string(svgBytes), "drivewayBg") || strings.Contains(string(svgBytes), "folderFront") {
		t.Fatalf("unexpected icon svg content")
	}

	dirEntryPath := filepath.Join(localRoot, ".directory")
	entryBytes, err := os.ReadFile(dirEntryPath)
	if err != nil {
		t.Fatalf("read .directory: %v", err)
	}
	want := "[Desktop Entry]\nIcon=driveway\n"
	if string(entryBytes) != want {
		t.Fatalf(".directory = %q, want %q", string(entryBytes), want)
	}

	// Existing custom .directory must not be overwritten.
	custom := "[Desktop Entry]\nIcon=folder-favorites\n"
	if err := os.WriteFile(dirEntryPath, []byte(custom), 0o644); err != nil {
		t.Fatalf("write custom .directory: %v", err)
	}
	if err := EnsureFolderIcon(localRoot, dataDir); err != nil {
		t.Fatalf("second EnsureFolderIcon() error = %v", err)
	}
	got, err := os.ReadFile(dirEntryPath)
	if err != nil {
		t.Fatalf("re-read .directory: %v", err)
	}
	if string(got) != custom {
		t.Fatalf("custom .directory was overwritten: got %q, want %q", string(got), custom)
	}
}

func TestEnsureShortcutErrorIcon(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "share", "driveway")

	iconName, err := EnsureShortcutErrorIcon(dataDir)
	if err != nil {
		t.Fatalf("EnsureShortcutErrorIcon() error = %v", err)
	}
	if iconName != "driveway-error" {
		t.Fatalf("EnsureShortcutErrorIcon() = %q, want %q", iconName, "driveway-error")
	}
	iconPath := filepath.Join(tmp, "share", "icons", "hicolor", "scalable", "apps", "driveway-error.svg")
	svgBytes, err := os.ReadFile(iconPath)
	if err != nil {
		t.Fatalf("read shortcut error icon svg: %v", err)
	}
	if !strings.Contains(string(svgBytes), "<svg") || !strings.Contains(string(svgBytes), "#DA4453") {
		t.Fatalf("unexpected shortcut error icon svg content")
	}

	// Second call with identical SVG must skip rewriting the file (same inode & mtime).
	st1, err := os.Stat(iconPath)
	if err != nil {
		t.Fatalf("stat 1: %v", err)
	}
	if _, err := EnsureShortcutErrorIcon(dataDir); err != nil {
		t.Fatalf("second EnsureShortcutErrorIcon() error = %v", err)
	}
	st2, err := os.Stat(iconPath)
	if err != nil {
		t.Fatalf("stat 2: %v", err)
	}
	if !st1.ModTime().Equal(st2.ModTime()) || !os.SameFile(st1, st2) {
		t.Fatalf("expected identical SVG not to be rewritten (same file & mtime)")
	}
}

func TestEnsureWorkspaceShortcutIcon(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "share", "driveway")

	cases := []struct {
		mime     string
		wantName string
		wantHex  string
	}{
		{"application/vnd.google-apps.document", "driveway-doc", "#2B7DE9"},
		{"application/vnd.google-apps.spreadsheet", "driveway-sheet", "#188038"},
		{"application/vnd.google-apps.presentation", "driveway-slide", "#F29900"},
		{"application/vnd.google-apps.form", "driveway-form", "#673AB7"},
		{"application/vnd.google-apps.drawing", "driveway-drawing", "#D93025"},
		{"application/vnd.google-apps.site", "driveway-link", "#37474F"},
	}

	for _, tc := range cases {
		iconName, err := EnsureWorkspaceShortcutIcon(dataDir, tc.mime)
		if err != nil {
			t.Fatalf("EnsureWorkspaceShortcutIcon(%q) error = %v", tc.mime, err)
		}
		if iconName != tc.wantName {
			t.Fatalf("EnsureWorkspaceShortcutIcon(%q) = %q, want %q", tc.mime, iconName, tc.wantName)
		}
		iconPath := filepath.Join(tmp, "share", "icons", "hicolor", "scalable", "apps", tc.wantName+".svg")
		svgBytes, err := os.ReadFile(iconPath)
		if err != nil {
			t.Fatalf("read %s: %v", iconPath, err)
		}
		if !strings.Contains(string(svgBytes), "<svg") || !strings.Contains(string(svgBytes), tc.wantHex) {
			t.Fatalf("unexpected svg content for %q", tc.mime)
		}
	}
}
