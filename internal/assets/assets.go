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

// DrivewayLogo128PNG is the 128x128 PNG rendering of driveway.svg.
//
//go:embed driveway-128.png
var DrivewayLogo128PNG []byte

// DrivewayErrorSVG is the driveway logo with a bottom-right error/exclamation badge.
//
//go:embed driveway-error.svg
var DrivewayErrorSVG string
