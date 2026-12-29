#!/bin/sh
# Runs arcus as an unprivileged user in disposable Debian and Ubuntu
# containers. Run through 'make apt-test', which builds bin/arcus first.
set -eu

bin=$(cd "$(dirname "$0")/../../bin" && pwd)
work=$(mktemp -d)
pulled=
cleanup() {
	if [ -s "$work/cid" ]; then
		docker rm -f "$(cat "$work/cid")" >/dev/null 2>&1 || :
	fi
	for image in $pulled; do
		docker image rm "$image"
	done
	rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

for image in ${IMAGES:-ubuntu:24.04 ubuntu:26.04 debian:13}; do
	echo "== $image =="
	if ! docker image inspect "$image" >/dev/null 2>&1; then
		docker pull "$image"
		pulled="$pulled $image"
	fi
	docker run --rm --pull=never --cidfile "$work/cid" -i \
		--mount "type=bind,src=$bin/arcus,dst=/usr/local/bin/arcus,readonly" \
		"$image" sh -se <<'GUEST'
export LC_ALL=C DEBIAN_FRONTEND=noninteractive
# Only container images have this. By default, APT's autoremove counts suggestions.
rm -f /etc/apt/apt.conf.d/docker-autoremove-suggests
apt-get -q update
apt-get -qy install --no-install-recommends sudo procps gawk mawk busybox

test_user=$(getent passwd 65534 | cut -d: -f1)
test_home=$(mktemp -d)
printf '%s ALL=(root) NOPASSWD: /usr/local/bin/arcus\n' "$test_user" > /etc/sudoers.d/arcus-test
chmod 0440 /etc/sudoers.d/arcus-test

module=$test_home/.config/arcus/modules/editor
mkdir -p "$module/home"
printf '[packages]\napt = ["nano"]\n' > "$module/module.toml"
printf 'module settings\n' > "$module/home/.nanorc"
printf 'original settings\n' > "$test_home/.nanorc"
chown -R "$test_user" "$test_home"

arcus() {
	runuser -u "$test_user" -- env HOME="$test_home" /usr/local/bin/arcus "$@" </dev/null
}
status() {
	dpkg-query -W -f '${db:Status-Abbrev}' "${1:-nano}"
}

if [ "$(status 2>/dev/null || :)" = "ii " ]; then
	echo "expected a fresh system without nano" >&2
	exit 1
fi
arcus on -y editor
test "$(status)" = "ii "
apt-mark showmanual | grep -Fx nano
test "$(cat "$test_home/.nanorc")" = 'module settings'

cp "$test_home/.local/state/arcus/host.toml" "$test_home/before-hold.toml"
apt-mark hold nano
if arcus off -y editor > "$test_home/held.log" 2>&1; then
	echo "expected a held package to block the plan" >&2
	exit 1
fi
grep -F 'checking removal of nano' "$test_home/held.log"
grep -iF 'held packages were changed' "$test_home/held.log"
test "$(status)" = "hi "
test "$(cat "$test_home/.nanorc")" = 'module settings'
cmp "$test_home/before-hold.toml" "$test_home/.local/state/arcus/host.toml"
apt-mark unhold nano
echo "PASS: held nano refused at plan time before home teardown"

arcus off -y editor
test "$(status)" = "rc "
test -f /etc/nanorc
test "$(cat "$test_home/.nanorc")" = 'original settings'
echo "PASS: nano installed, marked manual and removed; configuration retained and home file restored"

module=$test_home/.config/arcus/modules/library
mkdir -p "$module/home"
printf '[packages]\napt = ["libncursesw6", "mawk"]\n' > "$module/module.toml"
printf 'module settings\n' > "$module/home/.library"
chown -R "$test_user" "$module"
arcus on -y library
apt-mark showmanual | grep -Fx libncursesw6
arcus off -y library
test "$(dpkg-query -W -f '${db:Status-Abbrev}' libncursesw6)" = "ii "
test "$(dpkg-query -W -f '${db:Status-Abbrev}' procps)" = "ii "
test "$(dpkg-query -W -f '${db:Status-Abbrev}' gawk)" = "ii "
test "$(dpkg-query -W -f '${db:Status-Abbrev}' mawk 2>/dev/null || :)" != "ii "
apt-mark showauto | grep -Fx libncursesw6
test ! -e "$test_home/.library"
test ! -L "$test_home/.library"
echo "PASS: library module removed, libncursesw6 kept for procps and marked auto"
echo "PASS: mawk removed while gawk still provides awk for base-files"

modules=$test_home/.config/arcus/modules
host_file=$test_home/.local/state/arcus/host.toml
mkdir -p "$modules/dot/home" "$modules/tool"
touch "$modules/dot/module.toml"
printf 'module settings\n' > "$modules/dot/home/.dotrc"
printf '[packages]\napt = ["busybox-static"]\n' > "$modules/tool/module.toml"
chown -R "$test_user" "$modules/dot" "$modules/tool"
arcus on -y dot
printf 'modules = ["tool"]\n' > "$host_file"
cp "$host_file" "$test_home/before-conflict.toml"
for command in plan 'apply -y'; do
	if arcus $command > "$test_home/conflict.log" 2>&1; then
		echo "expected busybox-static to conflict with unowned busybox" >&2
		exit 1
	fi
	grep -F 'checking installation of busybox-static' "$test_home/conflict.log"
	grep -iF 'remove is disabled' "$test_home/conflict.log"
done
test "$(status busybox)" = "ii "
test "$(status busybox-static 2>/dev/null || :)" != "ii "
test "$(cat "$test_home/.dotrc")" = 'module settings'
cmp "$test_home/before-conflict.toml" "$host_file"
echo "PASS: conflicting busybox-static refused at plan time before home teardown"

printf 'modules = ["dot"]\n' > "$host_file"
printf '[packages]\napt = ["busybox"]\n' > "$modules/dot/module.toml"
arcus apply -y
printf 'modules = ["tool"]\n' > "$host_file"
arcus apply -y
test "$(status busybox 2>/dev/null || :)" != "ii "
test "$(status busybox-static)" = "ii "
test ! -L "$test_home/.dotrc"
arcus off -y tool
echo "PASS: busybox-static installed when the plan also removes owned busybox"

mkdir -p "$modules/lib" "$modules/app"
printf '[packages]\napt = ["libjq1", "mawk"]\n' > "$modules/lib/module.toml"
printf '[packages]\napt = ["jq"]\n' > "$modules/app/module.toml"
chown -R "$test_user" "$modules/lib" "$modules/app"
arcus on -y lib
apt-mark showmanual | grep -Fx libjq1
test "$(status mawk)" = "ii "
printf 'modules = ["app"]\n' > "$host_file"
arcus plan > "$test_home/switch.log"
grep -F 'remove apt packages: mawk; keep libjq1, which other packages need, as dependencies' "$test_home/switch.log"
arcus apply -y
test "$(status jq)" = "ii "
test "$(status libjq1)" = "ii "
test "$(status mawk 2>/dev/null || :)" != "ii "
test "$(status gawk)" = "ii "
apt-mark showauto | grep -Fx libjq1
echo "PASS: switching to jq keeps libjq1 auto and removes mawk while gawk provides awk"

module=$test_home/.config/arcus/modules/essential
mkdir -p "$module/home"
printf '[packages]\napt = ["coreutils"]\n' > "$module/module.toml"
printf 'module settings\n' > "$module/home/.essential"
chown -R "$test_user" "$module"
arcus on -y essential
cp "$test_home/.local/state/arcus/host.toml" "$test_home/before-essential.toml"
if arcus off -y essential > "$test_home/essential.log" 2>&1; then
	echo "expected an Essential package to block the plan" >&2
	exit 1
fi
grep -F 'checking removal of coreutils' "$test_home/essential.log"
grep -iF 'essential packages were removed' "$test_home/essential.log"
test "$(dpkg-query -W -f '${db:Status-Abbrev}' coreutils)" = "ii "
test "$(cat "$test_home/.essential")" = 'module settings'
cmp "$test_home/before-essential.toml" "$test_home/.local/state/arcus/host.toml"
echo "PASS: Essential coreutils refused at plan time before home teardown"

module=$modules/archall
mkdir -p "$module"
printf '[packages]\napt = ["bash-doc"]\n' > "$module/module.toml"
chown -R "$test_user" "$module"
arcus on -y archall
test "$(status bash-doc)" = "ii "
test "$(dpkg-query -W -f '${Architecture}' bash-doc)" = "all"
apt-mark showmanual | grep -Fx bash-doc
arcus plan | grep -Fx 'Nothing to do.'
arcus off -y archall
test "$(status bash-doc 2>/dev/null || :)" != "ii "
echo "PASS: Architecture: all package installed, marked manual, converged and removed"

module=$modules/virtual
mkdir -p "$module/home"
printf 'module settings\n' > "$module/home/.virtual"
chown -R "$test_user" "$module"
for bad_pkg in awk arcus-no-such-package; do
	printf '[packages]\napt = ["%s"]\n' "$bad_pkg" > "$module/module.toml"
	cp "$host_file" "$test_home/before-virtual.toml"
	if arcus on -y virtual > "$test_home/virtual.log" 2>&1; then
		echo "expected $bad_pkg to be refused" >&2
		exit 1
	fi
	grep -F "no APT candidate for $bad_pkg; list concrete packages" "$test_home/virtual.log"
	cmp "$test_home/before-virtual.toml" "$host_file"
	test ! -e "$test_home/.virtual"
	test ! -L "$test_home/.virtual"
done
echo "PASS: virtual and unknown packages refused at plan time before teardown"

apt-get -qy install --no-install-recommends busybox-static
apt-mark auto jq busybox-static
arcus doctor > "$test_home/doctor-before.log" 2>&1 || :
grep -F 'Machine:' "$test_home/doctor-before.log"
if grep -F '  ✗ ' "$test_home/doctor-before.log" | grep -Fv 'system units enabled that no module lists:'; then
	cat "$test_home/doctor-before.log" >&2
	exit 1
fi
grep -F 'no module lists these and nothing needs them: busybox-static' "$test_home/doctor-before.log"
if grep -E 'no module lists these.*(jq|libjq1|libonig5)' "$test_home/doctor-before.log"; then
	cat "$test_home/doctor-before.log" >&2
	exit 1
fi
arcus clean -y
apt-mark showmanual | grep -Fx jq
test "$(status libjq1)" = "ii "
test "$(status libonig5)" = "ii "
test "$(status busybox-static 2>/dev/null || :)" != "ii "
test "$(status gawk)" = "ii "
arcus clean -n | grep -Fx 'Nothing to do.'
arcus doctor > "$test_home/doctor-after.log" 2>&1 || :
grep -F 'Machine:' "$test_home/doctor-after.log"
if grep -F '  ✗ ' "$test_home/doctor-after.log" | grep -Fv 'system units enabled that no module lists:'; then
	cat "$test_home/doctor-after.log" >&2
	exit 1
fi
if grep -F 'no module lists these' "$test_home/doctor-after.log"; then
	cat "$test_home/doctor-after.log" >&2
	exit 1
fi
echo "PASS: one-pass clean promoted jq, kept libjq1/libonig5, removed busybox-static, and doctor passed"

# Exercise the positional stage rule on classic sudo. Older
# sudo-rs releases may need the fallback for trailing wildcard rules.
sudo_ver=$(sudo --version 2>&1 | head -n 1 || true)
echo "sudo version: $sudo_ver"
printf '%s ALL=(root) NOPASSWD: /usr/local/bin/arcus exec-system --proto 1 --op stage -- *\n' "$test_user" > /etc/sudoers.d/arcus-test
chmod 0440 /etc/sudoers.d/arcus-test
if ! arcus status --json --probe-sudo > "$test_home/status.json" 2>&1 || ! grep -F '"sudo_ready":true' "$test_home/status.json"; then
	case "$sudo_ver" in
		*sudo-rs*)
			echo "NOTE: sudo-rs ($sudo_ver) rejected the positional sudoers rule; testing exec-system fallback"
			printf '%s ALL=(root) NOPASSWD: /usr/local/bin/arcus exec-system *\n' "$test_user" > /etc/sudoers.d/arcus-test
			chmod 0440 /etc/sudoers.d/arcus-test
			if ! arcus status --json --probe-sudo > "$test_home/status.json" 2>&1 || ! grep -F '"sudo_ready":true' "$test_home/status.json"; then
				printf '%s ALL=(root) NOPASSWD: /usr/local/bin/arcus exec-system\n' "$test_user" > /etc/sudoers.d/arcus-test
				chmod 0440 /etc/sudoers.d/arcus-test
				arcus status --json --probe-sudo > "$test_home/status.json"
				grep -F '"sudo_ready":true' "$test_home/status.json"
			fi
			;;
		*)
			echo "FAIL: classic sudo ($sudo_ver) rejected the positional sudoers rule" >&2
			cat "$test_home/status.json" >&2
			exit 1
			;;
	esac
fi

# Build two local .deb revisions (1.0-1 and 2.0-1) shipping different versions of
# conffile /etc/arcus-conftest.conf so upgrading from rc(1.0-1) -> 2.0-1 while
# arcus layers /etc/arcus-conftest.conf triggers a genuine dpkg conffile conflict.
deb_work=/tmp/arcus-conftest-repo
rm -rf "$deb_work"
mkdir -p "$deb_work/v1/DEBIAN" "$deb_work/v1/etc" "$deb_work/v2/DEBIAN" "$deb_work/v2/etc" "$deb_work/repo"
cat > "$deb_work/v1/DEBIAN/control" <<'EOF'
Package: arcus-conftest
Version: 1.0-1
Section: misc
Priority: optional
Architecture: all
Maintainer: arcus-test <test@example.invalid>
Description: Test package v1 for dpkg conffile conflict handling
EOF
printf '/etc/arcus-conftest.conf\n' > "$deb_work/v1/DEBIAN/conffiles"
printf '# dist v1\nmode = v1\n' > "$deb_work/v1/etc/arcus-conftest.conf"
dpkg-deb --build "$deb_work/v1" "$deb_work/arcus-conftest_1.0-1_all.deb" >/dev/null

cat > "$deb_work/v2/DEBIAN/control" <<'EOF'
Package: arcus-conftest
Version: 2.0-1
Section: misc
Priority: optional
Architecture: all
Maintainer: arcus-test <test@example.invalid>
Description: Test package v2 for dpkg conffile conflict handling
EOF
printf '/etc/arcus-conftest.conf\n' > "$deb_work/v2/DEBIAN/conffiles"
printf '# dist v2\nmode = v2\n' > "$deb_work/v2/etc/arcus-conftest.conf"
dpkg-deb --build "$deb_work/v2" "$deb_work/repo/arcus-conftest_2.0-1_all.deb" >/dev/null

# Publish v2 in a trusted local file:// APT repository (using dpkg-scanpackages if available, else minimal Packages stanza).
(
	cd "$deb_work/repo"
	deb=arcus-conftest_2.0-1_all.deb
	size=$(wc -c < "$deb")
	sha256=$(sha256sum "$deb" | awk '{print $1}')
	dpkg-deb -f "$deb" > Packages
	printf 'Filename: %s\nSize: %s\nSHA256: %s\n\n' "$deb" "$size" "$sha256" >> Packages
)
printf 'deb [trusted=yes] file://%s/repo ./\n' "$deb_work" > /etc/apt/sources.list.d/arcus-conftest.list
apt-get update -qq

# Install v1 then remove (leaving rc state with v1 conffile hash in dpkg status).
dpkg -i "$deb_work/arcus-conftest_1.0-1_all.deb" >/dev/null
apt-get remove -y -qq arcus-conftest >/dev/null
test "$(status arcus-conftest)" = "rc "

# Step 1: Layer /etc/arcus-conftest.conf via a file-only module BEFORE v2 installs.
layer_mod=$modules/conffile-layer
mkdir -p "$layer_mod/system/etc"
: > "$layer_mod/module.toml"
printf '# managed by arcus\nmode = layered\n' > "$layer_mod/system/etc/arcus-conftest.conf"
chown -R "$test_user" "$layer_mod"
arcus on -n --json conffile-layer > "$test_home/conffile-layer-plan.json"
layer_hash=$(jq -r .plan_hash "$test_home/conffile-layer-plan.json")
arcus on --non-interactive --plan-hash "$layer_hash" conffile-layer < /dev/null
test "$(cat /etc/arcus-conftest.conf)" = "$(printf '# managed by arcus\nmode = layered\n')"

# Step 2: Install v2 via --non-interactive under closed stdin; dpkg must keep the
# layered file intact via --force-confold and write v2 to .dpkg-dist without prompting.
pkg_mod=$modules/conffile-pkg
mkdir -p "$pkg_mod"
printf '[packages]\napt = ["arcus-conftest"]\n' > "$pkg_mod/module.toml"
chown -R "$test_user" "$pkg_mod"
arcus on -n --json conffile-pkg > "$test_home/conffile-pkg-plan.json"
pkg_hash=$(jq -r .plan_hash "$test_home/conffile-pkg-plan.json")
test -n "$pkg_hash"
arcus on --non-interactive --plan-hash "$pkg_hash" conffile-pkg < /dev/null
test "$(status arcus-conftest)" = "ii "
test "$(cat /etc/arcus-conftest.conf)" = "$(printf '# managed by arcus\nmode = layered\n')"
test -f /etc/arcus-conftest.conf.dpkg-dist
test "$(cat /etc/arcus-conftest.conf.dpkg-dist)" = "$(printf '# dist v2\nmode = v2\n')"

# Step 3: Tear both modules down cleanly under --non-interactive.
arcus off -n --json conffile-pkg > "$test_home/conffile-pkg-off.json"
arcus off --non-interactive --plan-hash "$(jq -r .plan_hash "$test_home/conffile-pkg-off.json")" conffile-pkg < /dev/null
test "$(status arcus-conftest)" = "rc "
arcus off -n --json conffile-layer > "$test_home/conffile-layer-off.json"
arcus off --non-interactive --plan-hash "$(jq -r .plan_hash "$test_home/conffile-layer-off.json")" conffile-layer < /dev/null
test "$(cat /etc/arcus-conftest.conf)" = "$(printf '# dist v1\nmode = v1\n')"
rm -f /etc/apt/sources.list.d/arcus-conftest.list /etc/arcus-conftest.conf.dpkg-dist
rm -rf "$deb_work"
echo "PASS: --non-interactive --plan-hash preserved layered conffile across v1->v2 dpkg conflict, wrote .dpkg-dist, and tore down cleanly"

# One apply replaces the only provider of what an installed package needs:
# awk for base-files, then a mail server for bsd-mailx. All mail servers
# conflict with each other.
mkdir -p "$modules/provider"
touch "$modules/provider/module.toml"
chown -R "$test_user" "$modules/provider"
arcus on -y provider
provider() {
	printf '[packages]\napt = ["%s"]\n' "$1" > "$modules/provider/module.toml"
	arcus apply -y
	test "$(status "$1")" = "ii "
	arcus plan | grep -Fx 'Nothing to do.'
}
provider gawk
provider mawk
test "$(status gawk 2>/dev/null || :)" != "ii "
provider gawk
test "$(status mawk 2>/dev/null || :)" != "ii "
test "$(status base-files)" = "ii "
provider dma
apt-get -qy install --no-install-recommends bsd-mailx
{ apt-mark showmanual | grep -Fvx dma; echo nullmailer; } | sort > "$test_home/manual"
provider nullmailer
test "$(status dma 2>/dev/null || :)" != "ii "
test "$(status bsd-mailx)" = "ii "
apt-mark showmanual | sort | cmp - "$test_home/manual"
echo "PASS: one apply swapped gawk, mawk and conflicting mail servers under the packages that need them, and marked only the listed ones manual"

# arcus-new forces an upgrade of arcus-old, whose new version brings a helper
# that needs it: both go, although arcus-base suggests arcus-old. It also
# recommends arcus-extra, which needs arcus-base: that one stays.
mkdir -p "$deb_work"
deb() {
	mkdir -p "$deb_work/$1-$2/DEBIAN"
	printf 'Package: %s\nVersion: %s\nArchitecture: all\nMaintainer: arcus-test <test@example.invalid>\nDescription: Test package\n%s' "$1" "$2" "${3:+$3
}" > "$deb_work/$1-$2/DEBIAN/control"
	dpkg-deb --build "$deb_work/$1-$2" "$deb_work/$1_$2.deb" >/dev/null
	dpkg-deb -f "$deb_work/$1_$2.deb" >> "$deb_work/Packages"
	printf 'Filename: ./%s\nSize: %s\nSHA256: %s\n\n' "$1_$2.deb" "$(wc -c < "$deb_work/$1_$2.deb")" \
		"$(sha256sum "$deb_work/$1_$2.deb" | cut -d' ' -f1)" >> "$deb_work/Packages"
}
deb arcus-old 1
deb arcus-old 2 'Depends: arcus-helper'
deb arcus-helper 1 'Depends: arcus-old'
deb arcus-base 1 'Suggests: arcus-old'
deb arcus-extra 1 'Depends: arcus-base'
deb arcus-new 1 'Breaks: arcus-old (<< 2)
Recommends: arcus-extra'
printf 'deb [trusted=yes] file://%s ./\n' "$deb_work" > /etc/apt/sources.list.d/arcus-test.list
apt-get update -qq
apt-get -qy install arcus-old=1 arcus-base
printf '[packages]\napt = ["arcus-old", "arcus-base"]\n' > "$modules/provider/module.toml"
arcus apply -y
printf '[packages]\napt = ["arcus-new"]\n' > "$modules/provider/module.toml"
arcus plan | tee "$test_home/along.log"
grep -Fx '        + with the dependencies: arcus-extra' "$test_home/along.log"
provider arcus-new
test "$(status arcus-old 2>/dev/null || :)" != "ii "
test "$(status arcus-helper 2>/dev/null || :)" != "ii "
test "$(status arcus-extra)" = "ii "
test "$(status arcus-base)" = "ii "
apt-mark showauto | grep -Fx arcus-base
echo "PASS: a package that only its own upgrade needs went, and one that a recommended package needs stayed"

# arcus-next leaves the package lists right before the first apt-get that changes
# anything, and arcus-other provides its name: nothing changes, neither when it
# replaces arcus-new nor when it only comes along.
deb arcus-next 1
deb arcus-other 1 'Provides: arcus-next'
cp "$deb_work/Packages" "$deb_work/Packages.full"
mv /usr/bin/apt-get /usr/bin/apt-get.real
cat > /usr/bin/apt-get <<EOF
#!/bin/sh
case " \$* " in
	*" -s "* | *" update "*) ;;
	*)
		sed -i '/^Package: arcus-next\$/,/^\$/d' "$deb_work/Packages"
		apt-get.real update -qq ;;
esac
exec apt-get.real "\$@"
EOF
chmod 755 /usr/bin/apt-get
for packages in '"arcus-next"' '"arcus-new", "arcus-next"'; do
	cp "$deb_work/Packages.full" "$deb_work/Packages"
	apt-get update -qq
	printf '[packages]\napt = [%s]\n' "$packages" > "$modules/provider/module.toml"
	if arcus apply -y; then
		echo "expected APT to refuse a package that left the lists" >&2
		exit 1
	fi
	test "$(status arcus-new)" = "ii "
	test "$(status arcus-other 2>/dev/null || :)" != "ii "
done
mv /usr/bin/apt-get.real /usr/bin/apt-get
echo "PASS: a listed package that turned virtual right before the run changed nothing"

# The install script of arcus-half fails until /etc/arcus-half exists. dpkg
# leaves the package half configured, and it counts as installed.
mkdir -p "$deb_work/arcus-half-1/DEBIAN"
printf '#!/bin/sh\ntest -e /etc/arcus-half\n' > "$deb_work/arcus-half-1/DEBIAN/postinst"
chmod 755 "$deb_work/arcus-half-1/DEBIAN/postinst"
deb arcus-half 1
apt-get update -qq
printf '[packages]\napt = ["arcus-new", "arcus-half"]\n' > "$modules/provider/module.toml"
if arcus apply -y; then
	echo "expected the failing install script to fail the apply" >&2
	exit 1
fi
test "$(status arcus-half)" = "iF "
for command in plan 'apply -y' 'clean -y'; do
	if arcus $command > "$test_home/half.log" 2>&1; then
		cat "$test_home/half.log" >&2
		echo "expected 'arcus $command' to refuse a half-configured package" >&2
		exit 1
	fi
	grep -F 'arcus-half (iF)' "$test_home/half.log"
	grep -F 'sudo dpkg --configure -a' "$test_home/half.log"
done
# No longer listing it takes it off again.
printf '[packages]\napt = ["arcus-new"]\n' > "$modules/provider/module.toml"
arcus apply -y
if status arcus-half 2>/dev/null | grep '^i'; then
	echo "expected arcus-half to be removed" >&2
	exit 1
fi
printf '[packages]\napt = ["arcus-new", "arcus-half"]\n' > "$modules/provider/module.toml"
if arcus apply -y; then
	echo "expected the failing install script to fail the apply again" >&2
	exit 1
fi
test "$(status arcus-half)" = "iF "
touch /etc/arcus-half
dpkg --configure -a
arcus apply -y
test "$(status arcus-half)" = "ii "
arcus plan | grep -Fx 'Nothing to do.'
echo "PASS: a listed package whose install script failed is named until dpkg has finished it"
GUEST
	rm -f "$work/cid"
done
