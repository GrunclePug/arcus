#!/bin/sh
# Builds the AUR packages of a published release, from the recipes here with
# the version and checksums filled in. Each ends up in bin/aur/<package>, with
# the PKGBUILD and .SRCINFO its AUR repository holds. Run it through
# 'make aur'; needs go and pacman-contrib.
#
#   aur/build.sh <version>
set -eu

version=$1
here=$(cd "$(dirname "$0")" && pwd)
for pkg in arcus arcus-bin; do
	dir=$here/../bin/aur/$pkg
	rm -rf "$dir"
	mkdir -p "$dir"
	sed "s/^pkgver=0$/pkgver=$version/" "$here/$pkg/PKGBUILD" > "$dir/PKGBUILD"
	(
		cd "$dir"
		updpkgsums
		makepkg --printsrcinfo > .SRCINFO
		makepkg --clean
	)
done
