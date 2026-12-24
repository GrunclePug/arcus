# arcus - manage Linux systems as layered modules.
# See LICENSE file for copyright and license details.

include config.mk

export CGO_ENABLED = 0

SRC = $(shell find cmd internal examples -type f 2>/dev/null) go.mod go.sum config.mk \
	embed.go LICENSE aur/arcus-bin/PKGBUILD  # includes embedded files
BIN = bin/arcus bin/arcus-install

# Module paths of the Charm TUI stack. Only arcus-install may link them.
CHARM = ^(charm\.land|github\.com/charmbracelet)/

all: build

build: ${BIN}

# Real file targets, so `sudo make install` after `make` only copies and
# doesn't rebuild as root.
bin/%: ${SRC}
	@mkdir -p bin
	${GO} build ${GOFLAGS} -ldflags "${LDFLAGS}" -o $@ ./cmd/$*

# The assets of a GitHub release: both binaries and their checksums.
release: ${BIN}
	cd bin && sha256sum arcus arcus-install > sha256sums.txt

# The AUR packages of the published release VERSION, in bin/aur. Needs Arch
# with pacman-contrib.
aur:
	aur/build.sh ${VERSION}

run:
	${GO} run ./cmd/arcus ${ARGS}

# The tests of internal/cli take the longest, and can't run in parallel in one
# process because they change its environment. So they run in several, split by
# name; test-cli-rest takes every test the others don't.
test:
	@${MAKE} --no-print-directory -j7 -O test-other test-cli-A-B test-cli-C-E \
		test-cli-F-K test-cli-L-M test-cli-N-O test-cli-rest

test-other:
	${GO} test -v $$(${GO} list ./... | grep -v '/internal/cli$$')

test-cli-rest:
	${GO} test -v -skip '^Test[A-O]' ./internal/cli

test-cli-%:
	${GO} test -v -run '^Test[$*]' ./internal/cli

fmt:
	${GO} fmt ./...

lint:
	${GO} vet ./...
	${GO} tool staticcheck ./...
	@if ${GO} list -deps ./cmd/arcus | grep -E '${CHARM}'; then \
		echo "lint: cmd/arcus must not depend on the TUI packages" >&2; exit 1; \
	fi

# Known vulnerabilities in what the code calls. Not in go.mod: only this uses it.
vuln:
	${GO} run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...

# Runs the manager in disposable Ubuntu and Debian containers. Needs Docker.
apt-test: bin/arcus
	IMAGES="${IMAGES}" test/apt/smoke.sh

# Boots the Arch ISO in QEMU and runs arcus-install there.
# Needs qemu-base and edk2-ovmf; the ISO is cached in ~/.cache/arcus/vm.
# SCENARIOS picks them (default: check changed install luks bios; also: dot,
# matrix).
vm-test: build
	test/vm/smoke.sh ${SCENARIOS}

# Runs the installer TUI by hand in a QEMU window (BOOT=1: boots what it
# installed). Needs qemu-ui-gtk.
vm-try: build
	BOOT=${BOOT} test/vm/try.sh

clean:
	rm -rf bin

# Only the manager is installed; arcus-install runs from the Arch ISO.
install: bin/arcus
	@mkdir -p ${DESTDIR}${PREFIX}/bin
	install -m 755 bin/arcus ${DESTDIR}${PREFIX}/bin/arcus

uninstall:
	rm -f ${DESTDIR}${PREFIX}/bin/arcus

.PHONY: all build release aur run test test-other test-cli-rest fmt lint vuln apt-test vm-test vm-try clean install uninstall
