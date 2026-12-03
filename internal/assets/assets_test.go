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
