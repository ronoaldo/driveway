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
		wantName string
		wantHex  string
	}{
		{"application/vnd.google-apps.document", "driveway-doc", "#2B7DE9"},
		{"application/vnd.google-apps.spreadsheet", "driveway-sheet", "#188038"},
		{"application/vnd.google-apps.presentation", "driveway-slide", "#F29900"},
		{"application/vnd.google-apps.form", "driveway-form", "#673AB7"},
		{"application/vnd.google-apps.drawing", "driveway-drawing", "#D93025"},
		{"application/vnd.google-apps.site", "driveway-link", "#37474F"},
		{"application/vnd.google-apps.script", "driveway-link", "#37474F"},
		{"", "driveway-link", "#37474F"},
	}

	for _, tc := range cases {
		name, svg := WorkspaceShortcutIcon(tc.mime)
		if name != tc.wantName {
			t.Errorf("WorkspaceShortcutIcon(%q) iconName = %q, want %q", tc.mime, name, tc.wantName)
		}
		if !strings.Contains(svg, "<svg") || !strings.Contains(svg, "drivewayBg") || !strings.Contains(svg, tc.wantHex) {
			t.Errorf("WorkspaceShortcutIcon(%q) svg missing expected markers (%s)", tc.mime, tc.wantHex)
		}
	}
}
