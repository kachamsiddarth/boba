// Package assets contains the images bundled with Boba.
package assets

import _ "embed"

// BobaLogo is the original PNG used by the terminal branding.
//
//go:embed boba-logo.png
var BobaLogo []byte
