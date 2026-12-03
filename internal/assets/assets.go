// Package assets embeds shared static branding assets for driveway.
package assets

import _ "embed"

// DrivewayLogoSVG is the canonical driveway project logo SVG.
//
//go:embed driveway.svg
var DrivewayLogoSVG string

// DrivewayLogoBytes is the canonical driveway project logo SVG bytes.
//
//go:embed driveway.svg
var DrivewayLogoBytes []byte
