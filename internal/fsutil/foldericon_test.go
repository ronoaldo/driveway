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
	dataDir := filepath.Join(tmp, "data")

	if err := EnsureFolderIcon(localRoot, dataDir); err != nil {
		t.Fatalf("EnsureFolderIcon() error = %v", err)
	}

	iconPath := filepath.Join(dataDir, "driveway-folder.svg")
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
	want := "[Desktop Entry]\nIcon=" + iconPath + "\n"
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
	dataDir := filepath.Join(tmp, "data")

	iconPath, err := EnsureShortcutErrorIcon(dataDir)
	if err != nil {
		t.Fatalf("EnsureShortcutErrorIcon() error = %v", err)
	}
	wantPath := filepath.Join(dataDir, "driveway-error.svg")
	if iconPath != wantPath {
		t.Fatalf("EnsureShortcutErrorIcon() = %q, want %q", iconPath, wantPath)
	}
	svgBytes, err := os.ReadFile(iconPath)
	if err != nil {
		t.Fatalf("read shortcut error icon svg: %v", err)
	}
	if !strings.Contains(string(svgBytes), "<svg") || !strings.Contains(string(svgBytes), "#DA4453") {
		t.Fatalf("unexpected shortcut error icon svg content")
	}
}
