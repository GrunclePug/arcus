// Package arcus embeds what arcus-install builds the package arcus-bin from,
// besides the arcus binary next to it.
package arcus

import _ "embed"

// PKGBUILD is the AUR recipe of arcus-bin, with version 0.
//
//go:embed aur/arcus-bin/PKGBUILD
var PKGBUILD string

// License is arcus's license, which the package installs.
//
//go:embed LICENSE
var License string
