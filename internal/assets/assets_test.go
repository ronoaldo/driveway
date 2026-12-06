package assets

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDrivewayLogoMatchesPackagingSVG(t *testing.T) {
	t.Parallel()

	if !strings.Contains(DrivewayLogoSVG, "<svg") || !strings.Contains(DrivewayLogoSVG, "drivewayBg") {
		t.Fatalf("DrivewayLogoSVG missing expected SVG markers")
	}
	if !bytes.Equal([]byte(DrivewayLogoSVG), DrivewayLogoBytes) {
		t.Fatalf("DrivewayLogoSVG and DrivewayLogoBytes differ")
	}

	pkgSVGPath := filepath.Join("..", "..", "packaging", "linux", "driveway.svg")
	pkgBytes, err := os.ReadFile(pkgSVGPath)
	if err != nil {
		t.Fatalf("read %s: %v", pkgSVGPath, err)
	}
	if !bytes.Equal(pkgBytes, DrivewayLogoBytes) {
		t.Fatalf("internal/assets/driveway.svg drifted from packaging/linux/driveway.svg")
	}

	if !strings.Contains(DrivewayErrorSVG, "<svg") || !strings.Contains(DrivewayErrorSVG, "#DA4453") {
		t.Fatalf("DrivewayErrorSVG missing expected SVG error badge markers")
	}
}

func TestWorkspaceShortcutIcon(t *testing.T) {
	t.Parallel()

	cases := []struct {
		mime     string
		wantFile string
		wantHex  string
	}{
		{"application/vnd.google-apps.document", "driveway-doc.svg", "#2B7DE9"},
		{"application/vnd.google-apps.spreadsheet", "driveway-sheet.svg", "#188038"},
		{"application/vnd.google-apps.presentation", "driveway-slide.svg", "#F29900"},
		{"application/vnd.google-apps.form", "driveway-form.svg", "#673AB7"},
		{"application/vnd.google-apps.drawing", "driveway-drawing.svg", "#D93025"},
		{"application/vnd.google-apps.site", "driveway-link.svg", "#37474F"},
		{"application/vnd.google-apps.script", "driveway-link.svg", "#37474F"},
		{"", "driveway-link.svg", "#37474F"},
	}

	for _, tc := range cases {
		file, svg := WorkspaceShortcutIcon(tc.mime)
		if file != tc.wantFile {
			t.Errorf("WorkspaceShortcutIcon(%q) filename = %q, want %q", tc.mime, file, tc.wantFile)
		}
		if !strings.Contains(svg, "<svg") || !strings.Contains(svg, "drivewayBg") || !strings.Contains(svg, tc.wantHex) {
			t.Errorf("WorkspaceShortcutIcon(%q) svg missing expected markers (%s)", tc.mime, tc.wantHex)
		}
	}
}
