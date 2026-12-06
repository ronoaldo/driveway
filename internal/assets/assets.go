// Package assets embeds shared static branding assets for driveway.
package assets

import _ "embed"

// DrivewayLogoSVG is the canonical driveway project logo SVG.
//
//go:embed driveway.svg
var DrivewayLogoSVG string

// DrivewayLogoBytes is the canonical driveway project logo SVG bytes.
// Callers must treat this slice as immutable.
//
//go:embed driveway.svg
var DrivewayLogoBytes []byte

// DrivewayLogo128PNG is the 128x128 PNG rendering of driveway.svg.
// Callers must treat this slice as immutable.
//
//go:embed driveway-128.png
var DrivewayLogo128PNG []byte

// DrivewayErrorSVG is the driveway logo with a bottom-right error/exclamation badge.
//
//go:embed driveway-error.svg
var DrivewayErrorSVG string

// DrivewayDocSVG is the driveway logo with a Google Docs badge.
//
//go:embed driveway-doc.svg
var DrivewayDocSVG string

// DrivewaySheetSVG is the driveway logo with a Google Sheets badge.
//
//go:embed driveway-sheet.svg
var DrivewaySheetSVG string

// DrivewaySlideSVG is the driveway logo with a Google Slides badge.
//
//go:embed driveway-slide.svg
var DrivewaySlideSVG string

// DrivewayFormSVG is the driveway logo with a Google Forms badge.
//
//go:embed driveway-form.svg
var DrivewayFormSVG string

// DrivewayDrawingSVG is the driveway logo with a Google Drawings badge.
//
//go:embed driveway-drawing.svg
var DrivewayDrawingSVG string

// DrivewayLinkSVG is the driveway logo with a generic external-link badge for
// other non-syncable Google Workspace files (such as Sites, Maps, or Scripts).
//
//go:embed driveway-link.svg
var DrivewayLinkSVG string

// WorkspaceShortcutIcon returns the canonical XDG theme icon name (without .svg
// extension) and SVG content for a Google Workspace MIME type. Unknown or generic
// non-syncable MIME types fall back to the generic driveway-link icon.
func WorkspaceShortcutIcon(mimeType string) (iconName string, svg string) {
	switch mimeType {
	case "application/vnd.google-apps.document":
		return "driveway-doc", DrivewayDocSVG
	case "application/vnd.google-apps.spreadsheet":
		return "driveway-sheet", DrivewaySheetSVG
	case "application/vnd.google-apps.presentation":
		return "driveway-slide", DrivewaySlideSVG
	case "application/vnd.google-apps.form":
		return "driveway-form", DrivewayFormSVG
	case "application/vnd.google-apps.drawing":
		return "driveway-drawing", DrivewayDrawingSVG
	default:
		return "driveway-link", DrivewayLinkSVG
	}
}
