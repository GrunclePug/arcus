#!/bin/sh
# Pushes what aur/build.sh built to the AUR, except a package the AUR has in
# this version or a newer one: a job that is run again, or overtaken by the
# next release's, changes nothing. ssh and git find the key and the
# committer as usual.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
export GIT_SSH_COMMAND="ssh -o StrictHostKeyChecking=yes -o UserKnownHostsFile=$here/known_hosts"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

pkgver() { sed -n 's/^pkgver=//p' "$1/PKGBUILD"; }

for pkg in arcus arcus-bin; do
	built=$here/../bin/aur/$pkg repo=$work/$pkg
	new=$(pkgver "$built")
	git clone -q "${AUR:-ssh://aur@aur.archlinux.org}/$pkg.git" "$repo"
	if [ -f "$repo/PKGBUILD" ] && [ "$(vercmp "$new" "$(pkgver "$repo")")" -le 0 ]; then
		echo "$pkg: the AUR already has $(pkgver "$repo")"
		continue
	fi
	cp "$built/PKGBUILD" "$built/.SRCINFO" "$repo/"
	git -C "$repo" add PKGBUILD .SRCINFO
	git -C "$repo" commit -qm "Update to $new"
	git -C "$repo" push -q origin HEAD:master
	echo "$pkg: pushed $new"
done
