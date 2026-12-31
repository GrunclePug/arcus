package system

import (
	"errors"
	"io"
	iofs "io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/grunclepug/arcus/internal/system/fake"
	"github.com/grunclepug/rig/teststub"
)

func keys(m map[string]bool) []string {
	return slices.Sorted(maps.Keys(m))
}

func TestCommandsAgainstFakes(t *testing.T) {
	sys := fake.New(t)
	sys.SetPackages("base", "go")
	sys.SetUnits(false, "fstrim.timer")
	sys.SetGroups("wheel")
	r := &Runner{Stdout: io.Discard, Stderr: io.Discard, NoConfirm: true}

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	sysDirs := UnitDirs(sys.Root, sys.ConfigHome, filepath.Join(filepath.Dir(sys.ConfigHome), ".local/share"), false)
	userDirs := UnitDirs(sys.Root, sys.ConfigHome, filepath.Join(filepath.Dir(sys.ConfigHome), ".local/share"), true)
	if units, err := EnabledUnits(sys.Root, userDirs); err != nil || len(units) != 0 {
		t.Fatalf("an empty query is an empty set: %v, %v", units, err)
	}
	must(r.PacmanInstall([]string{"foot", "wmenu"}))
	must(r.AURInstall("yay", []string{"wlr-randr-git"}))
	must(r.PacmanRemove([]string{"wmenu"}))
	must(r.Enable(false, []string{"bluetooth.service"}, true))
	must(r.Enable(true, []string{"mako.service"}, false))
	must(r.Disable(false, []string{"fstrim.timer"}, false))
	must(r.JoinGroup("u", "video"))
	must(r.LeaveGroup("u", "wheel"))

	installed, err := Installed()
	must(err)
	if got, want := keys(installed), []string{"base", "foot", "go", "wlr-randr-git"}; !slices.Equal(got, want) {
		t.Errorf("installed = %v, want %v", got, want)
	}
	units, err := EnabledUnits(sys.Root, sysDirs)
	must(err)
	if got := keys(units); !slices.Equal(got, []string{"bluetooth.service"}) {
		t.Errorf("system units = %v", got)
	}
	units, err = EnabledUnits(sys.Root, userDirs)
	must(err)
	if got := keys(units); !slices.Equal(got, []string{"mako.service"}) {
		t.Errorf("user units = %v", got)
	}
	groups, err := Groups("u")
	must(err)
	if got := keys(groups); !slices.Equal(got, []string{"video"}) {
		t.Errorf("groups = %v", got)
	}

	log := strings.Join(sys.Log(), "\n")
	for _, call := range []string{
		"pacman -S --needed --noconfirm -- foot wmenu",
		"yay --removemake -S --needed --noconfirm wlr-randr-git",
		"pacman -Rns --noconfirm -- wmenu",
		"systemctl enable --now -- bluetooth.service",
		"systemctl --user --root=/ enable -- mako.service",
		"gpasswd -a u -- video",
	} {
		if !strings.Contains(log, call) {
			t.Errorf("missing call %q in log:\n%s", call, log)
		}
	}
}

// User units are enabled through their files, and started or stopped only
// when the user's manager is reachable.
func TestUserUnitsWithoutAManager(t *testing.T) {
	sys := fake.New(t)
	r := &Runner{Stdout: io.Discard, Stderr: io.Discard}
	t.Setenv("XDG_RUNTIME_DIR", "")
	if err := r.Enable(true, []string{"syncthing.service"}, true); err != nil {
		t.Fatal(err)
	}
	runtime := t.TempDir()
	if err := os.WriteFile(filepath.Join(runtime, "bus"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	if err := r.Disable(true, []string{"syncthing.service"}, true); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"systemctl --user --root=/ enable -- syncthing.service",
		"systemctl --user stop -- syncthing.service",
		"systemctl --user --root=/ disable -- syncthing.service",
	}
	if got := sys.Log(); !slices.Equal(got, want) {
		t.Errorf("calls = %v, want %v", got, want)
	}
}

func TestFailureIsReported(t *testing.T) {
	sys := fake.New(t)
	sys.Fail("pacman")
	r := &Runner{Stdout: io.Discard, Stderr: io.Discard}
	if err := r.PacmanInstall([]string{"foot"}); err == nil || !strings.Contains(err.Error(), "pacman -S --needed -- foot") {
		t.Fatalf("got %v", err)
	}
}

func TestParseInfo(t *testing.T) {
	info := `Name            : xorg-xrandr
Version         : 1.5.3-1
Provides        : xrandr=1.5.3
Required By     : steam  arandr
                  autorandr
Optional For    : None
Conflicts With  : None
Install Reason  : Installed as a dependency for another package

Name            : waylock-arcus
Provides        : waylock
Conflicts With  : waylock  swaylock<2
Required By     : None
Install Reason  : Explicitly installed

Name : river
Provides : 
Conflicts With : 
Depends On : wlroots0.19 libinput.so=10-64

Name            : river
Conflicts With  : river-classic
`
	got := parseInfo(info)
	want := map[string]Package{
		"xorg-xrandr":   {Provides: []string{"xrandr=1.5.3"}, RequiredBy: []string{"steam", "arandr", "autorandr"}},
		"waylock-arcus": {Provides: []string{"waylock"}, Conflicts: []string{"waylock", "swaylock<2"}, Explicit: true},
		// As -Sp prints it, then from a second repository, which doesn't count.
		"river": {Depends: []string{"wlroots0.19", "libinput.so=10-64"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseInfo = %v, want %v", got, want)
	}
}

// Resolve answers for the names asked for, or not at all: pacman -Sp also
// takes a group, or what a package only provides, which -Si refuses.
func TestResolve(t *testing.T) {
	stubs := teststub.New(t)
	stubs.Write("pacman", `[ "$1" = -Sp ] || exit 1
printf 'Name : libevent\nProvides : \nConflicts With : \nDepends On : openssl\n'
printf 'Name : tmux\nProvides : \nConflicts With : \nDepends On : libevent ncurses\n'
`)
	stubs.PrependPATH()
	got, err := Resolve([]string{"tmux"})
	want := map[string]Package{"tmux": {Depends: []string{"libevent", "ncurses"}}, "libevent": {Depends: []string{"openssl"}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("Resolve = %v, %v, want %v", got, err, want)
	}
	if got, err := Resolve([]string{"tmux", "cron"}); err == nil || !strings.Contains(err.Error(), "no package is named cron") {
		t.Errorf("Resolve with a provided name = %v, %v", got, err)
	}
}

// srcInfo is real makepkg --printsrcinfo output for a split PKGBUILD:
//
//	pkgbase=demo; pkgname=(demo-a demo-b demo-c demo-d pkgbase); arch=(x86_64)
//	depends=(glibc) depends_x86_64=(lib64) makedepends=(make)
//	makedepends_x86_64=(make64) checkdepends=(check) checkdepends_x86_64=(check64)
//	provides=(virt) conflicts=(old) conflicts_x86_64=(old64)
//	package_demo-a() { depends=(); provides=(); conflicts=(); depends_x86_64=(); }
//	package_demo-b() { depends=(only-b); }
//	package_demo-c() { depends_x86_64=(c64); provides_x86_64=(pc64); }
//	package_demo-d() { depends+=(extra); }
//	package_pkgbase() { depends=(pb); }
//
// An emptied list prints with a trailing space after "=".
const srcInfo = "pkgbase = demo\n" +
	"\tpkgver = 1\n\tpkgrel = 1\n\tarch = x86_64\n" +
	"\tcheckdepends = check\n\tmakedepends = make\n\tdepends = glibc\n" +
	"\tprovides = virt\n\tconflicts = old\n\tconflicts_x86_64 = old64\n" +
	"\tdepends_x86_64 = lib64\n\tmakedepends_x86_64 = make64\n\tcheckdepends_x86_64 = check64\n" +
	"\npkgname = demo-a\n\tdepends = \n\tprovides = \n\tconflicts = \n\tdepends_x86_64 = \n" +
	"\npkgname = demo-b\n\tdepends = only-b\n" +
	"\npkgname = demo-c\n\tprovides_x86_64 = pc64\n\tdepends_x86_64 = c64\n" +
	"\npkgname = demo-d\n\tdepends = glibc\n\tdepends = extra\n" +
	"\npkgname = pkgbase\n\tdepends = pb\n"

// parseSrcInfo builds each package's lists the way makepkg does: an own
// list replaces pkgbase's with its _<arch> variant, own _<arch> variants are
// added, an emptied list is empty, and what building needs comes from
// pkgbase.
func TestParseSrcInfo(t *testing.T) {
	build := []string{"glibc", "lib64", "make", "make64", "check", "check64"}
	for _, c := range []struct {
		pkg  string
		want Package
	}{
		{"demo-a", Package{}},
		{"demo-b", Package{Provides: []string{"virt"}, Conflicts: []string{"old", "old64"}, Depends: []string{"only-b"}}},
		{"demo-c", Package{Provides: []string{"virt", "pc64"}, Conflicts: []string{"old", "old64"}, Depends: []string{"glibc", "lib64", "c64"}}},
		// "depends+=(extra)" prints like an override; makepkg would keep lib64.
		{"demo-d", Package{Provides: []string{"virt"}, Conflicts: []string{"old", "old64"}, Depends: []string{"glibc", "extra"}}},
		// A package named pkgbase is a package section, not the pkgbase one.
		{"pkgbase", Package{Provides: []string{"virt"}, Conflicts: []string{"old", "old64"}, Depends: []string{"pb"}}},
	} {
		c.want.BuildDepends = build
		if got := parseSrcInfo(srcInfo, c.pkg, "x86_64"); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s = %#v, want %#v", c.pkg, got, c.want)
		}
	}
	got := parseSrcInfo(srcInfo, "demo-a", "x86_64")
	if len(got.Depends) != 0 || len(got.Provides) != 0 || len(got.Conflicts) != 0 {
		t.Errorf("emptied lists = %v", got)
	}

	// For arch=(any), makepkg leaves makedepends_x86_64 out of .SRCINFO,
	// though the build still needs it.
	anyArch := "pkgbase = anyone\n\tpkgver = 1\n\tpkgrel = 1\n\tarch = any\n\tmakedepends = make\n\npkgname = anyone\n"
	if got := parseSrcInfo(anyArch, "anyone", "x86_64").BuildDepends; !reflect.DeepEqual(got, []string{"make"}) {
		t.Errorf("arch=(any) BuildDepends = %v", got)
	}
}

// SrcInfo reads the same lists from the real makepkg, when it is installed.
func TestSrcInfo(t *testing.T) {
	if _, err := exec.LookPath("makepkg"); err != nil {
		t.Skip("makepkg is not installed")
	}
	t.Setenv("CARCH", "x86_64")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	pkgbuild := `pkgbase=demo
pkgname=(demo-b demo-c)
pkgver=1
pkgrel=1
arch=(x86_64)
depends=(glibc)
depends_x86_64=(lib64)
makedepends=(make)
checkdepends=(check)
provides=(virt)
package_demo-b() { depends=(only-b); }
package_demo-c() { depends_x86_64=(c64); }
`
	if err := os.WriteFile(filepath.Join(dir, "PKGBUILD"), []byte(pkgbuild), 0o644); err != nil {
		t.Fatal(err)
	}
	for pkg, depends := range map[string][]string{"demo-b": {"only-b"}, "demo-c": {"glibc", "lib64", "c64"}} {
		p, err := SrcInfo(dir, pkg)
		if err != nil {
			t.Fatal(err)
		}
		want := Package{Provides: []string{"virt"}, Depends: depends, BuildDepends: []string{"glibc", "lib64", "make", "check"}}
		if !reflect.DeepEqual(p, want) {
			t.Errorf("%s = %#v, want %#v", pkg, p, want)
		}
	}
}

// carch prefers $CARCH and falls back to the machine.
func TestCarch(t *testing.T) {
	t.Setenv("CARCH", "aarch64")
	if got := carch(); got != "aarch64" {
		t.Errorf("carch with CARCH = %q", got)
	}
	t.Setenv("CARCH", "")
	if got := carch(); got == "" {
		t.Error("carch without CARCH is empty")
	}
}

func writeTestFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func makeTestLink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func TestEnabledUnits(t *testing.T) {
	root := t.TempDir()
	cfg := filepath.Join(root, "home/u/.config")
	data := filepath.Join(root, "home/u/.local/share")
	sysDirs := UnitDirs(root, cfg, data, false)
	userDirs := UnitDirs(root, cfg, data, true)
	etcSys := sysDirs[0]
	libSys := sysDirs[len(sysDirs)-1]

	// Missing dirs[0] is an empty set, not an error.
	if got, err := EnabledUnits(root, sysDirs); err != nil || len(got) != 0 {
		t.Fatalf("missing system dir: %v, %v", got, err)
	}
	if got, err := EnabledUnits(root, nil); err != nil || len(got) != 0 {
		t.Fatalf("empty dirs: %v, %v", got, err)
	}

	// Vendor system units.
	for name, body := range map[string]string{
		"sshd.service":                      "[Install]\nWantedBy=multi-user.target\n",
		"req.service":                       "[Install]\nRequiredBy=multi-user.target\n",
		"uph.service":                       "[Install]\nUpheldBy=multi-user.target\n",
		"getty@.service":                    "[Install]\nAlias=autovt@.service\nWantedBy=getty.target\nDefaultInstance=tty1\n",
		"wg-quick@.service":                 "[Install]\nWantedBy=multi-user.target\n",
		"NetworkManager-dispatcher.service": "[Install]\nAlias=dbus-org.freedesktop.nm-dispatcher.service\n",
		"multi-user.target":                 "[Unit]\nDescription=Multi-User\n",
		"masked.service":                    "[Install]\nWantedBy=multi-user.target\n",
		"empty-masked.service":              "[Install]\nWantedBy=multi-user.target\n",
		"link-empty.service":                "[Install]\nWantedBy=multi-user.target\n",
		"chain-mask.service":                "[Install]\nWantedBy=multi-user.target\n",
		"brok-shadow.service":               "[Install]\nWantedBy=multi-user.target\n",
		"dep-mask.service":                  "[Install]\nWantedBy=multi-user.target\n",
		"dep-relmask.service":               "[Install]\nWantedBy=multi-user.target\n",
		"alias-masked.service":              "[Install]\nAlias=am.service\n",
		"real.service":                      "[Install]\nWantedBy=multi-user.target\n",
		"other.service":                     "[Install]\nWantedBy=multi-user.target\n",
		"libu.service":                      "[Install]\nAlias=libalias.service\n",
	} {
		writeTestFile(t, filepath.Join(libSys, name), body, 0o644)
	}
	// Merged-/usr /lib -> usr/lib symlink inside root.
	makeTestLink(t, "usr/lib", filepath.Join(root, "lib"))

	// Active enablement links: .wants, .requires, .upholds, template instances,
	// stock Arch getty@.service layout (autovt@.service + getty@tty1.service),
	// stale autovt@tty2.service, alias-only unit, merged-/usr alias,
	// mismatched .wants target (systemd loads by entry name), and linked external
	// alias-only unit.
	makeTestLink(t, "/usr/lib/systemd/system/sshd.service", filepath.Join(etcSys, "multi-user.target.wants/sshd.service"))
	makeTestLink(t, "/usr/lib/systemd/system/req.service", filepath.Join(etcSys, "multi-user.target.requires/req.service"))
	makeTestLink(t, "/usr/lib/systemd/system/uph.service", filepath.Join(etcSys, "multi-user.target.upholds/uph.service"))
	makeTestLink(t, "/usr/lib/systemd/system/getty@.service", filepath.Join(etcSys, "getty.target.wants/getty@tty1.service"))
	makeTestLink(t, "/usr/lib/systemd/system/getty@.service", filepath.Join(etcSys, "autovt@.service"))
	makeTestLink(t, "/usr/lib/systemd/system/getty@.service", filepath.Join(etcSys, "autovt@tty2.service"))
	makeTestLink(t, "/usr/lib/systemd/system/wg-quick@.service", filepath.Join(etcSys, "multi-user.target.wants/wg-quick@wg0.service"))
	makeTestLink(t, "/usr/lib/systemd/system/wg-quick@.service", filepath.Join(etcSys, "multi-user.target.wants/wg-quick@.service")) // bare template in wants: ignored
	makeTestLink(t, "/usr/lib/systemd/system/NetworkManager-dispatcher.service", filepath.Join(etcSys, "dbus-org.freedesktop.nm-dispatcher.service"))
	makeTestLink(t, "/lib/systemd/system/libu.service", filepath.Join(etcSys, "libalias.service"))
	makeTestLink(t, "/usr/lib/systemd/system/other.service", filepath.Join(etcSys, "multi-user.target.wants/real.service"))

	// Alias-only linked external unit: ext.service -> /opt/ext/ext.service,
	// alias extalias.service -> /etc/systemd/system/ext.service.
	writeTestFile(t, filepath.Join(root, "opt/ext/ext.service"), "[Install]\nAlias=extalias.service\n", 0o644)
	makeTestLink(t, "/opt/ext/ext.service", filepath.Join(etcSys, "ext.service"))
	makeTestLink(t, "/etc/systemd/system/ext.service", filepath.Join(etcSys, "extalias.service"))

	// External linked fragment with a different name that happens to match a
	// vendor unit basename must NOT be misclassified as an alias of that vendor unit.
	writeTestFile(t, filepath.Join(root, "opt/ext/alias-masked.service"), "[Install]\nAlias=not-an-alias.service\n", 0o644)
	makeTestLink(t, "/opt/ext/alias-masked.service", filepath.Join(etcSys, "not-an-alias.service"))

	// Non-Alias= top-level link (systemctl set-default) must be ignored.
	makeTestLink(t, "/usr/lib/systemd/system/multi-user.target", filepath.Join(etcSys, "default.target"))

	// Dangling .wants link (uninstalled package) must be ignored.
	makeTestLink(t, "/usr/lib/systemd/system/gone.service", filepath.Join(etcSys, "multi-user.target.wants/gone.service"))

	// Symlinked .wants directory (not IsDir()) is safely ignored.
	writeTestFile(t, filepath.Join(root, "opt/fakewants/target.service"), "[Unit]\n", 0o644)
	makeTestLink(t, "/opt/fakewants", filepath.Join(etcSys, "linked.target.wants"))

	// Masks: /dev/null, 0-byte file, symlink to 0-byte file, chained symlink to /dev/null,
	// broken symlink in /etc shadowing /usr/lib, masked exact instance shadowing template,
	// dep link to /dev/null and relative ../../../dev/null, and masked alias target.
	makeTestLink(t, "/dev/null", filepath.Join(etcSys, "masked.service"))
	makeTestLink(t, "/usr/lib/systemd/system/masked.service", filepath.Join(etcSys, "multi-user.target.wants/masked.service"))
	writeTestFile(t, filepath.Join(etcSys, "empty-masked.service"), "", 0o644)
	makeTestLink(t, "/usr/lib/systemd/system/empty-masked.service", filepath.Join(etcSys, "multi-user.target.wants/empty-masked.service"))
	writeTestFile(t, filepath.Join(root, "opt/zero.service"), "", 0o644)
	makeTestLink(t, "/opt/zero.service", filepath.Join(etcSys, "link-empty.service"))
	makeTestLink(t, "/usr/lib/systemd/system/link-empty.service", filepath.Join(etcSys, "multi-user.target.wants/link-empty.service"))
	makeTestLink(t, "/dev/null", filepath.Join(root, "opt/to-null"))
	makeTestLink(t, "/opt/to-null", filepath.Join(etcSys, "chain-mask.service"))
	makeTestLink(t, "/usr/lib/systemd/system/chain-mask.service", filepath.Join(etcSys, "multi-user.target.wants/chain-mask.service"))
	makeTestLink(t, "/nonexistent/brok-shadow.service", filepath.Join(etcSys, "brok-shadow.service"))
	makeTestLink(t, "/usr/lib/systemd/system/brok-shadow.service", filepath.Join(etcSys, "multi-user.target.wants/brok-shadow.service"))
	makeTestLink(t, "/dev/null", filepath.Join(etcSys, "wg-quick@wg1.service"))
	makeTestLink(t, "/usr/lib/systemd/system/wg-quick@.service", filepath.Join(etcSys, "multi-user.target.wants/wg-quick@wg1.service"))
	makeTestLink(t, "/dev/null", filepath.Join(etcSys, "multi-user.target.wants/dep-mask.service"))
	makeTestLink(t, "../../../../../../dev/null", filepath.Join(etcSys, "multi-user.target.wants/dep-relmask.service"))
	makeTestLink(t, "/dev/null", filepath.Join(etcSys, "alias-masked.service"))
	makeTestLink(t, "/usr/lib/systemd/system/alias-masked.service", filepath.Join(etcSys, "am.service"))

	got, err := EnabledUnits(root, sysDirs)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"NetworkManager-dispatcher.service",
		"ext.service",
		"getty@tty1.service",
		"libu.service",
		"real.service",
		"req.service",
		"sshd.service",
		"uph.service",
		"wg-quick@wg0.service",
	}
	if !slices.Equal(keys(got), want) {
		t.Errorf("system EnabledUnits = %v\nwant %v", keys(got), want)
	}

	// User scope: ignores /etc/systemd/user/*.wants, sees ~/.config/systemd/user/*.wants,
	// respects /etc/systemd/user masks, sees /usr/share/systemd/user units, and does
	// not treat same-name home/-deployed unit links as enabled without a .wants link.
	writeTestFile(t, filepath.Join(root, "usr/lib/systemd/user/pipewire.socket"), "[Install]\nWantedBy=sockets.target\n", 0o644)
	writeTestFile(t, filepath.Join(root, "usr/lib/systemd/user/syncthing.service"), "[Install]\nWantedBy=default.target\n", 0o644)
	writeTestFile(t, filepath.Join(root, "usr/lib/systemd/user/globally-masked.service"), "[Install]\nWantedBy=default.target\n", 0o644)
	writeTestFile(t, filepath.Join(root, "usr/share/systemd/user/shared-app.service"), "[Install]\nWantedBy=default.target\n", 0o644)
	writeTestFile(t, filepath.Join(root, "home/u/.config/arcus/modules/m/home/.config/systemd/user/home-unit.service"), "[Install]\nWantedBy=default.target\n", 0o644)

	makeTestLink(t, "/usr/lib/systemd/user/pipewire.socket", filepath.Join(root, "etc/systemd/user/sockets.target.wants/pipewire.socket"))
	makeTestLink(t, "/dev/null", filepath.Join(root, "etc/systemd/user/globally-masked.service"))
	makeTestLink(t, "/usr/lib/systemd/user/syncthing.service", filepath.Join(cfg, "systemd/user/default.target.wants/syncthing.service"))
	makeTestLink(t, "/usr/lib/systemd/user/globally-masked.service", filepath.Join(cfg, "systemd/user/default.target.wants/globally-masked.service"))
	makeTestLink(t, "/usr/share/systemd/user/shared-app.service", filepath.Join(cfg, "systemd/user/default.target.wants/shared-app.service"))
	makeTestLink(t, filepath.Join(root, "home/u/.config/arcus/modules/m/home/.config/systemd/user/home-unit.service"), filepath.Join(cfg, "systemd/user/home-unit.service"))

	gotUser, err := EnabledUnits(root, userDirs)
	if err != nil {
		t.Fatal(err)
	}
	if wantUser := []string{"shared-app.service", "syncthing.service"}; !slices.Equal(keys(gotUser), wantUser) {
		t.Errorf("user EnabledUnits = %v, want %v", keys(gotUser), wantUser)
	}

	// Enabling the home/-deployed unit via .wants makes it visible.
	makeTestLink(t, filepath.Join(cfg, "systemd/user/home-unit.service"), filepath.Join(cfg, "systemd/user/default.target.wants/home-unit.service"))
	gotUser, err = EnabledUnits(root, userDirs)
	if err != nil {
		t.Fatal(err)
	}
	if wantUser := []string{"home-unit.service", "shared-app.service", "syncthing.service"}; !slices.Equal(keys(gotUser), wantUser) {
		t.Errorf("user EnabledUnits with home unit = %v, want %v", keys(gotUser), wantUser)
	}
}

func TestEnabledUnitsPermissions(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission checks don't restrict root")
	}
	root := t.TempDir()
	dirs := UnitDirs(root, filepath.Join(root, "home/u/.config"), filepath.Join(root, "home/u/.local/share"), false)
	etcSys := dirs[0]

	// A 0600 unit file with a .wants link or an alias is still seen.
	writeTestFile(t, filepath.Join(etcSys, "secret.service"), "[Install]\nWantedBy=multi-user.target\nAlias=secret-alias.service\n", 0o600)
	if err := os.Chmod(filepath.Join(etcSys, "secret.service"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(etcSys, "secret.service"), 0o644) })
	makeTestLink(t, "/etc/systemd/system/secret.service", filepath.Join(etcSys, "multi-user.target.wants/secret.service"))
	makeTestLink(t, "/etc/systemd/system/secret.service", filepath.Join(etcSys, "secret-alias.service"))

	writeTestFile(t, filepath.Join(etcSys, "alias-only-secret.service"), "[Install]\nAlias=aos.service\n", 0o600)
	if err := os.Chmod(filepath.Join(etcSys, "alias-only-secret.service"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(etcSys, "alias-only-secret.service"), 0o644) })
	makeTestLink(t, "/etc/systemd/system/alias-only-secret.service", filepath.Join(etcSys, "aos.service"))

	// By its mode, so also for root, even if the file doesn't ask for the alias.
	writeTestFile(t, filepath.Join(etcSys, "stale-secret.service"), "[Install]\nWantedBy=multi-user.target\n", 0o600)
	makeTestLink(t, "/etc/systemd/system/stale-secret.service", filepath.Join(etcSys, "old.service"))
	writeTestFile(t, filepath.Join(etcSys, "off-secret.service"), "[Install]\nAlias=al.service\n", 0o600)
	makeTestLink(t, "/etc/systemd/system/off-secret.service", filepath.Join(etcSys, "al.service.bak"))

	// An unrelated top-level link whose parent traverses an unreadable external
	// directory must not abort inventory with EACCES.
	privDir := filepath.Join(root, "root/private")
	writeTestFile(t, filepath.Join(privDir, "nested/ext.service"), "[Unit]\n", 0o644)
	writeTestFile(t, filepath.Join(privDir, "nested/linked.service"), "[Install]\nAlias=direct.service\n", 0o644)
	if err := os.Chmod(privDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(privDir, 0o755) })
	makeTestLink(t, "/root/private/nested/ext.service", filepath.Join(etcSys, "priv-ext.service"))
	if got, err := RootOnly(root, dirs, "priv-ext.service"); err != nil || !got {
		t.Errorf("RootOnly = %v, %v; want true for a file in a closed directory", got, err)
	}
	makeTestLink(t, "/root/private/nested/ext.service", filepath.Join(etcSys, "tpl@x.service"))
	writeTestFile(t, filepath.Join(etcSys, "tpl@.service"), "[Install]\nWantedBy=multi-user.target\nDefaultInstance=x\n", 0o644)
	writeTestFile(t, filepath.Join(etcSys, "wrap.service"), "[Install]\nAlso=tpl@.service\n", 0o644)
	if imp, err := DisableClosure(root, dirs, nil, "wrap.service"); err != nil || !slices.Equal(imp.ByEnable, []string{"tpl@x.service"}) {
		t.Errorf("DisableClosure = %+v, %v", imp, err)
	}

	// A direct alias of a unit whose file is in such a directory counts.
	makeTestLink(t, "/root/private/nested/linked.service", filepath.Join(etcSys, "linked.service"))
	makeTestLink(t, "/root/private/nested/linked.service", filepath.Join(etcSys, "direct.service"))

	got, err := EnabledUnits(root, dirs)
	if err != nil {
		t.Fatalf("EnabledUnits: %v", err)
	}
	if want := []string{"alias-only-secret.service", "linked.service", "secret.service", "stale-secret.service"}; !slices.Equal(keys(got), want) {
		t.Errorf("got %v, want %v", keys(got), want)
	}

	// An unreadable enablement directory itself IS an error.
	badRoot := t.TempDir()
	badDirs := UnitDirs(badRoot, filepath.Join(badRoot, "home/u/.config"), filepath.Join(badRoot, "home/u/.local/share"), false)
	if err := os.MkdirAll(badDirs[0], 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(badDirs[0], 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(badDirs[0], 0o755) })
	if _, err := EnabledUnits(badRoot, badDirs); err == nil {
		t.Error("unreadable dirs[0] must return an error")
	}
}

func TestResolveInRoot(t *testing.T) {
	// Root "/" handles real absolute paths and /dev/null without double slashes.
	tmp := t.TempDir()
	realFile := filepath.Join(tmp, "a.service")
	writeTestFile(t, realFile, "[Unit]\n", 0o644)
	linkFile := filepath.Join(tmp, "link.service")
	makeTestLink(t, realFile, linkFile)
	resolved, fi, devNull, err := resolveInRoot("/", linkFile)
	if err != nil || devNull || fi == nil || !fi.Mode().IsRegular() || filepath.Base(resolved) != "a.service" {
		t.Fatalf("root=/ link: resolved=%q fi=%v devNull=%v err=%v", resolved, fi, devNull, err)
	}
	nullLink := filepath.Join(tmp, "mask.service")
	makeTestLink(t, "/dev/null", nullLink)
	if _, _, devNull, err := resolveInRoot("/", nullLink); err != nil || !devNull {
		t.Fatalf("root=/ mask: devNull=%v err=%v", devNull, err)
	}

	// Sandboxed root clamps relative .. escapes and stays inside root.
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "etc/target"), "inside", 0o644)
	esc := filepath.Join(root, "a/b/esc")
	makeTestLink(t, "../../../../../../../../etc/target", esc)
	resolved, fi, devNull, err = resolveInRoot(root, esc)
	if err != nil || devNull || resolved != filepath.Join(root, "etc/target") || fi.Size() != 6 {
		t.Fatalf("clamped escape: resolved=%q devNull=%v err=%v", resolved, devNull, err)
	}
	// Symlinked parent directory inside root resolves inside root.
	makeTestLink(t, "/etc", filepath.Join(root, "dirlink"))
	resolved, _, devNull, err = resolveInRoot(root, filepath.Join(root, "dirlink/target"))
	if err != nil || devNull || resolved != filepath.Join(root, "etc/target") {
		t.Fatalf("parent symlink: resolved=%q devNull=%v err=%v", resolved, devNull, err)
	}
	// Nonexistent intermediate component before .. must fail (not collapse away).
	makeTestLink(t, "/etc/missing/../target", filepath.Join(root, "broken-dotdot"))
	if _, _, _, err := resolveInRoot(root, filepath.Join(root, "broken-dotdot")); !isBrokenLink(err) {
		t.Fatalf("missing/.. symlink err = %v, want broken link", err)
	}
	// Trailing slash on a regular file must fail with ENOTDIR.
	makeTestLink(t, "/etc/target/", filepath.Join(root, "broken-slash"))
	if _, _, _, err := resolveInRoot(root, filepath.Join(root, "broken-slash")); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("trailing slash on file err = %v, want ENOTDIR", err)
	}
}

func TestEnabledUnitsLinkedAlias(t *testing.T) {
	for _, tt := range []struct {
		name, link, target string
		enabled            bool
	}{
		{"direct", "alias.service", "/opt/ext/ext.service", true},
		{"relative", "alias.service", "../../../opt/ext/ext.service", true},
		{"through the unit", "alias.service", "/etc/systemd/system/ext.service", true},
		{"same basename", "alias.service", "/opt/other/ext.service", false},
		{"undeclared", "other.service", "/opt/ext/ext.service", false},
		{"dangling", "alias.service", "/opt/ext/missing/../ext.service", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			dirs := UnitDirs(root, "", "", false)
			for _, path := range []string{"opt/ext/ext.service", "opt/other/ext.service"} {
				writeTestFile(t, filepath.Join(root, path), "[Install]\nAlias=alias.service\n", 0o644)
			}
			makeTestLink(t, "/opt/ext/ext.service", filepath.Join(dirs[0], "ext.service"))
			makeTestLink(t, tt.target, filepath.Join(dirs[0], tt.link))
			got, err := EnabledUnits(root, dirs)
			if err != nil {
				t.Fatal(err)
			}
			if got["ext.service"] != tt.enabled {
				t.Errorf("enabled = %v, want ext.service enabled = %v", keys(got), tt.enabled)
			}
		})
	}
}

func TestEnabledUnitsWithSystemctl(t *testing.T) {
	if _, err := exec.LookPath("systemctl"); err != nil {
		t.Skip("systemctl is not installed")
	}
	root := t.TempDir()
	libSys := filepath.Join(root, "usr/lib/systemd/system")
	etcSys := filepath.Join(root, "etc/systemd/system")
	if err := os.MkdirAll(etcSys, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"getty@.service":  "[Install]\nAlias=autovt@.service\nWantedBy=getty.target\nDefaultInstance=tty1\n",
		"wg@.service":     "[Install]\nWantedBy=multi-user.target\n",
		"nm.service":      "[Install]\nWantedBy=multi-user.target\nAlso=nm-disp.service\n",
		"nm-disp.service": "[Install]\nAlias=dbus-nm-disp.service\n",
		"qalias.service":  "[Install]\nAlias=\"quoted-alias.service\" 'single-alias.service'\n",
		"escaped.service": "[Install]\nAlias=\"quoted\\x2dalias.service\"\n",
	} {
		writeTestFile(t, filepath.Join(libSys, name), body, 0o644)
	}
	// Alias-only linked external unit file.
	writeTestFile(t, filepath.Join(root, "opt/ext/ext.service"), "[Install]\nAlias=ext-alias.service\n", 0o644)
	makeTestLink(t, "/opt/ext/ext.service", filepath.Join(etcSys, "ext.service"))

	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("systemctl", append([]string{"--root=" + root}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("systemctl %v: %v\n%s", args, err, out)
		}
	}
	run("enable", "getty@.service")
	run("enable", "getty@tty2.service")
	run("enable", "wg@0.service")
	run("enable", "wg@1.service")
	run("enable", "nm.service")
	run("enable", "ext.service")
	run("enable", "qalias.service")
	run("enable", "escaped.service")

	dirs := UnitDirs(root, filepath.Join(root, "home/u/.config"), filepath.Join(root, "home/u/.local/share"), false)
	got, err := EnabledUnits(root, dirs)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"escaped.service", "ext.service", "getty@tty1.service", "getty@tty2.service", "nm-disp.service", "nm.service", "qalias.service", "wg@0.service", "wg@1.service"}
	if !slices.Equal(keys(got), want) {
		t.Fatalf("after enable: got %v, want %v", keys(got), want)
	}

	// Disabling one instance leaves sibling instances intact, and any stale
	// instance alias (autovt@tty2.service) is ignored.
	run("disable", "getty@tty2.service")
	run("disable", "wg@0.service")
	got, err = EnabledUnits(root, dirs)
	if err != nil {
		t.Fatal(err)
	}
	want = []string{"escaped.service", "ext.service", "getty@tty1.service", "nm-disp.service", "nm.service", "qalias.service", "wg@1.service"}
	if !slices.Equal(keys(got), want) {
		t.Fatalf("after disable: got %v, want %v", keys(got), want)
	}
}

func TestWithAlso(t *testing.T) {
	root := t.TempDir()
	dirs := UnitDirs(root, filepath.Join(root, "home/.config"), filepath.Join(root, "home/.local/share"), false)
	write := func(dir, name, content string) {
		t.Helper()
		writeTestFile(t, filepath.Join(dir, name), content, 0o644)
	}
	write(dirs[2], "nm.service", "[Unit]\nAlso=not-install.service\n[Install]\n; semicolon comment\n# hash comment\nWantedBy=multi-user.target\nAlso=nm-dispatcher.service\nAlso = nm-wait.service other.socket\nAlso=\n")
	write(dirs[2], "other.socket", "[Install]\nAlso=nm.service\n")
	write(dirs[2], "tpl@.service", "[Install]\nAlso=tpl-helper.service tpl-sub@%i.service skip@%p.service lit%%@%i.service\n")
	// The copy in /etc wins over the vendor's.
	write(dirs[2], "over.service", "[Install]\nAlso=vendor.service\n")
	write(dirs[0], "over.service", "[Install]\n")
	// Masked unit adds nothing.
	write(dirs[2], "masked.service", "[Install]\nAlso=should-not-follow.service\n")
	makeTestLink(t, "/dev/null", filepath.Join(dirs[0], "masked.service"))
	// Modules deploy their own units to /usr/local.
	write(dirs[1], "local.service", "[Install]\nAlso=local.timer\n")
	// Order-sensitive Also= around DefaultInstance= in a bare template reached via Also=,
	// reading the template directly (ignoring an exact instance override).
	write(dirs[2], "parent.service", "[Install]\nAlso=order@.service\n")
	write(dirs[2], "order@.service", "[Install]\nAlso=before@%i.service\nDefaultInstance=one\nAlso=after@%i.service\n")
	write(dirs[0], "order@one.service", "[Install]\nAlso=override-only.service\n")
	// DefaultInstance reset and DefaultInstance=- (like xfs_healer@.service).
	write(dirs[2], "dash-parent.service", "[Install]\nAlso=dash@.service\n")
	write(dirs[2], "dash@.service", "[Install]\nDefaultInstance=tmp\nDefaultInstance=\nDefaultInstance=-\n")
	// Bare template without DefaultInstance= still walks its plain Also= entries.
	write(dirs[2], "nodef-parent.service", "[Install]\nAlso=nodef@.service\n")
	write(dirs[2], "nodef@.service", "[Install]\nAlso=nodef-helper.service nodef-sub@%i.service\n")

	got, err := WithAlso(root, dirs, nil, []string{"nm.service", "tpl@a.service", "over.service", "masked.service", "nofile.timer", "local.service"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"nm.service", "tpl@a.service", "over.service", "masked.service", "nofile.timer", "local.service", "nm-dispatcher.service", "nm-wait.service", "other.socket", "tpl-helper.service", "tpl-sub@a.service", "lit%@a.service", "local.timer"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v\nwant %v", got, want)
	}

	gotOrder, err := WithAlso(root, dirs, nil, []string{"parent.service"})
	if err != nil {
		t.Fatal(err)
	}
	if wantOrder := []string{"parent.service", "order@one.service", "after@one.service"}; !slices.Equal(gotOrder, wantOrder) {
		t.Errorf("order-sensitive template: got %v, want %v", gotOrder, wantOrder)
	}
	// When order@one.service is also declared directly, its exact override is walked too.
	gotBoth, err := WithAlso(root, dirs, nil, []string{"parent.service", "order@one.service"})
	if err != nil {
		t.Fatal(err)
	}
	if wantBoth := []string{"parent.service", "order@one.service", "override-only.service", "after@one.service"}; !slices.Equal(gotBoth, wantBoth) {
		t.Errorf("parent + direct instance: got %v, want %v", gotBoth, wantBoth)
	}

	gotDash, err := WithAlso(root, dirs, nil, []string{"dash-parent.service"})
	if err != nil {
		t.Fatal(err)
	}
	if wantDash := []string{"dash-parent.service", "dash@-.service"}; !slices.Equal(gotDash, wantDash) {
		t.Errorf("dash default instance: got %v, want %v", gotDash, wantDash)
	}

	gotNoDef, err := WithAlso(root, dirs, nil, []string{"nodef-parent.service"})
	if err != nil {
		t.Fatal(err)
	}
	if wantNoDef := []string{"nodef-parent.service", "nodef-helper.service"}; !slices.Equal(gotNoDef, wantNoDef) {
		t.Errorf("no-default template Also=: got %v, want %v", gotNoDef, wantNoDef)
	}

	// A user's copy in ~/.local/share wins over the vendor's.
	userDirs := UnitDirs(root, filepath.Join(root, "home/.config"), filepath.Join(root, "home/.local/share"), true)
	write(userDirs[len(userDirs)-1], "u.service", "[Install]\nAlso=u-helper.service\n")
	write(userDirs[2], "u.service", "[Install]\n")
	if got, err := WithAlso(root, userDirs, nil, []string{"u.service"}); err != nil || !slices.Equal(got, []string{"u.service"}) {
		t.Errorf("user: got %v (%v), want [u.service]", got, err)
	}

	if os.Geteuid() != 0 {
		secretPath := filepath.Join(dirs[0], "secret-also.service")
		writeTestFile(t, secretPath, "[Install]\nAlso=hidden.service\n", 0o600)
		if err := os.Chmod(secretPath, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(secretPath, 0o644) })
		if got, err := WithAlso(root, dirs, nil, []string{"secret-also.service"}); err != nil || !slices.Equal(got, []string{"secret-also.service"}) {
			t.Errorf("0600 unit in WithAlso: got %v (%v)", got, err)
		}
	}

	for in, want := range map[string]string{"a@b.service": "a@.service", "a@.service": "a@.service", "a.service": "a.service"} {
		if got := Template(in); got != want {
			t.Errorf("Template(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]bool{
		"a@.service":     true,
		"a.b@.service":   true,
		"a@b.service":    false,
		"a@.bar.service": false,
		"a.service":      false,
		"foo.bar@":       false,
		"@.service":      false,
		"foo@.":          false,
	} {
		if got := IsTemplate(in); got != want {
			t.Errorf("IsTemplate(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestDisableClosureAndInstallable(t *testing.T) {
	root := t.TempDir()
	dirs := UnitDirs(root, filepath.Join(root, "home/.config"), filepath.Join(root, "home/.local/share"), false)
	etcDir, libDir := dirs[0], dirs[2]
	write := func(dir, name, content string) {
		t.Helper()
		writeTestFile(t, filepath.Join(dir, name), content, 0o644)
	}

	// Chain through unenabled Also=-only intermediate unit and mutual cycle.
	write(libDir, "top.service", "[Install]\nWantedBy=multi-user.target\nAlso=mid.service\n")
	write(libDir, "mid.service", "[Install]\nAlso=leaf.service\n")
	write(libDir, "leaf.service", "[Install]\nWantedBy=multi-user.target\n")
	write(libDir, "cyc-a.service", "[Install]\nWantedBy=multi-user.target\nAlso=cyc-b.service\n")
	write(libDir, "cyc-b.service", "[Install]\nWantedBy=multi-user.target\nAlso=cyc-a.service\n")

	// Bare template with DefaultInstance=, %i sub-unit, and exact override on another instance.
	write(libDir, "worker@.service", "[Install]\nWantedBy=multi-user.target\nDefaultInstance=one\nAlso=sub@%i.service\n")
	write(libDir, "sub@.service", "[Install]\nWantedBy=multi-user.target\n")
	write(etcDir, "worker@two.service", "[Install]\nAlso=override-leaf.service\n")
	write(libDir, "caller-tpl.service", "[Install]\nWantedBy=multi-user.target\nAlso=worker@.service\n")

	// Masked bare template (skipped) vs missing bare template (still catches exact instances).
	write(libDir, "masked-tpl@.service", "[Install]\nWantedBy=multi-user.target\n")
	makeTestLink(t, "/dev/null", filepath.Join(etcDir, "masked-tpl@.service"))
	write(etcDir, "masked-tpl@exact.service", "[Install]\nWantedBy=multi-user.target\n")
	write(etcDir, "missing-tpl@exact.service", "[Install]\nWantedBy=multi-user.target\n")
	write(libDir, "caller-mask-miss.service", "[Install]\nWantedBy=multi-user.target\nAlso=masked-tpl@.service missing-tpl@.service\n")

	// Static bare template does not enter ByEnable.
	write(libDir, "static@.service", "[Install]\nDefaultInstance=def\n")
	write(libDir, "caller-static-tpl.service", "[Install]\nWantedBy=multi-user.target\nAlso=static@.service\n")

	// Installable fixtures.
	write(libDir, "alias-only.service", "[Install]\nAlias=ao.service\n")
	write(libDir, "cleared.service", "[Install]\nWantedBy=multi-user.target\nWantedBy=\n")
	write(libDir, "also-only.service", "[Install]\nAlso=leaf.service\n")
	write(libDir, "tpl-alias-only@.service", "[Install]\nAlias=tao@%i.service\n")
	write(libDir, "getty@.service", "[Install]\nAlias=autovt@.service\nWantedBy=getty.target\nDefaultInstance=tty1\n")

	// In-tree alias vs external linked unit and linked bare template in dirs[0].
	makeTestLink(t, "/usr/lib/systemd/system/leaf.service", filepath.Join(etcDir, "alias-leaf.service"))
	writeTestFile(t, filepath.Join(root, "opt/ext/linked.service"), "[Install]\nWantedBy=multi-user.target\n", 0o644)
	makeTestLink(t, "/opt/ext/linked.service", filepath.Join(etcDir, "linked.service"))
	writeTestFile(t, filepath.Join(root, "opt/ext/ltpl@.service"), "[Install]\nWantedBy=multi-user.target\n", 0o644)
	makeTestLink(t, "/opt/ext/ltpl@.service", filepath.Join(etcDir, "ltpl@.service"))
	write(etcDir, "ltpl@exact.service", "[Install]\nWantedBy=multi-user.target\n")

	// Chain through unenabled Also=-only intermediate.
	imp, err := DisableClosure(root, dirs, map[string]bool{"leaf.service": true}, "top.service")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"leaf.service", "mid.service"}; !slices.Equal(imp.Units, want) {
		t.Errorf("top Units = %v, want %v", imp.Units, want)
	}
	if want := []string{"leaf.service"}; !slices.Equal(imp.ByEnable, want) {
		t.Errorf("top ByEnable = %v, want %v (mid is Also=-only)", imp.ByEnable, want)
	}

	// Mutual cycle excludes starting unit and terminates.
	impCyc, err := DisableClosure(root, dirs, map[string]bool{"cyc-a.service": true, "cyc-b.service": true}, "cyc-a.service")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"cyc-b.service"}; !slices.Equal(impCyc.Units, want) {
		t.Errorf("cyc-a Units = %v, want %v", impCyc.Units, want)
	}

	// Bare template matches enabled instances without recursing into override.
	impTpl, err := DisableClosure(root, dirs, map[string]bool{
		"worker@one.service": true, "worker@two.service": true,
		"sub@one.service": true, "sub@two.service": true, "override-leaf.service": true,
	}, "caller-tpl.service")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"sub@one.service", "worker@one.service", "worker@two.service"}; !slices.Equal(impTpl.Units, want) {
		t.Errorf("caller-tpl Units = %v, want %v", impTpl.Units, want)
	}
	if want := []string{"sub@one.service", "worker@one.service"}; !slices.Equal(impTpl.ByEnable, want) {
		t.Errorf("caller-tpl ByEnable = %v, want %v", impTpl.ByEnable, want)
	}
	if want := []string{"worker@one.service", "worker@two.service"}; !slices.Equal(impTpl.Templates["worker@.service"], want) {
		t.Errorf("caller-tpl Templates = %v, want %v", impTpl.Templates, want)
	}

	// Masked bare template is skipped; missing bare template still catches exact instances.
	impMaskMiss, err := DisableClosure(root, dirs, map[string]bool{
		"masked-tpl@exact.service": true, "missing-tpl@exact.service": true,
	}, "caller-mask-miss.service")
	if err != nil {
		t.Fatal(err)
	}
	if _, hasMasked := impMaskMiss.Templates["masked-tpl@.service"]; hasMasked {
		t.Errorf("masked bare template should be skipped: %v", impMaskMiss.Templates)
	}
	if want := []string{"missing-tpl@exact.service"}; !slices.Equal(impMaskMiss.Templates["missing-tpl@.service"], want) {
		t.Errorf("missing bare template Templates = %v, want %v", impMaskMiss.Templates, want)
	}

	// Static bare template does not exempt its DefaultInstance= via ByEnable.
	impStatic, err := DisableClosure(root, dirs, map[string]bool{"static@def.service": true}, "caller-static-tpl.service")
	if err != nil {
		t.Fatal(err)
	}
	if len(impStatic.ByEnable) != 0 {
		t.Errorf("static template ByEnable = %v, want empty", impStatic.ByEnable)
	}

	// Installable checks.
	for unit, want := range map[string]bool{
		"leaf.service":             true,
		"alias-only.service":       true,
		"getty@tty1.service":       true,
		"cleared.service":          false,
		"also-only.service":        false,
		"tpl-alias-only@x.service": false,
		"missing.service":          false,
	} {
		got, err := Installable(root, dirs, nil, unit)
		if err != nil {
			t.Fatalf("Installable(%q): %v", unit, err)
		}
		if got != want {
			t.Errorf("Installable(%q) = %v, want %v", unit, got, want)
		}
	}

	// IsLinkedUnit checks (concrete instances do not inherit linked bare template).
	for unit, want := range map[string]bool{
		"linked.service":     true,
		"ltpl@.service":      true,
		"ltpl@exact.service": false,
		"ltpl@inst.service":  false,
		"leaf.service":       false,
		"alias-leaf.service": false,
	} {
		got, err := IsLinkedUnit(root, dirs, unit)
		if err != nil {
			t.Fatalf("IsLinkedUnit(%q): %v", unit, err)
		}
		if got != want {
			t.Errorf("IsLinkedUnit(%q) = %v, want %v", unit, got, want)
		}
	}

	if os.Geteuid() != 0 {
		secretUnit := filepath.Join(etcDir, "secret-inst.service")
		writeTestFile(t, secretUnit, "[Install]\nWantedBy=multi-user.target\n", 0o600)
		if err := os.Chmod(secretUnit, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(secretUnit, 0o644) })
		if _, err := Installable(root, dirs, nil, "secret-inst.service"); !errors.Is(err, iofs.ErrPermission) {
			t.Errorf("Installable(0000 unit) err = %v, want ErrPermission", err)
		}
	}
}

func TestDisableClosureWithSystemctl(t *testing.T) {
	if _, err := exec.LookPath("systemctl"); err != nil {
		t.Skip("systemctl is not installed")
	}
	root := t.TempDir()
	libSys := filepath.Join(root, "usr/lib/systemd/system")
	etcSys := filepath.Join(root, "etc/systemd/system")
	if err := os.MkdirAll(etcSys, 0o755); err != nil {
		t.Fatal(err)
	}
	dirs := UnitDirs(root, filepath.Join(root, "home/u/.config"), filepath.Join(root, "home/u/.local/share"), false)
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("systemctl", append([]string{"--root=" + root}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("systemctl %v: %v\n%s", args, err, out)
		}
	}
	writeLib := func(name, body string) {
		t.Helper()
		writeTestFile(t, filepath.Join(libSys, name), body, 0o644)
	}

	// 1. Chain through unenabled Also=-only intermediate.
	writeLib("top.service", "[Install]\nWantedBy=multi-user.target\nAlso=mid.service\n")
	writeLib("mid.service", "[Install]\nAlso=leaf.service\n")
	writeLib("leaf.service", "[Install]\nWantedBy=multi-user.target\n")

	// 2. Bare template with default, non-default sibling, %i sub, and override.
	writeLib("worker@.service", "[Install]\nWantedBy=multi-user.target\nDefaultInstance=one\nAlso=sub@%i.service\n")
	writeLib("sub@.service", "[Install]\nWantedBy=multi-user.target\n")
	writeLib("override-leaf.service", "[Install]\nWantedBy=multi-user.target\n")
	writeTestFile(t, filepath.Join(etcSys, "worker@two.service"), "[Install]\nWantedBy=multi-user.target\nAlso=override-leaf.service\n", 0o644)
	writeLib("caller-tpl.service", "[Install]\nWantedBy=multi-user.target\nAlso=worker@.service\n")

	// 3. Masked bare template leaves exact instance alone; missing bare template removes it.
	writeLib("mtpl@.service", "[Install]\nWantedBy=multi-user.target\n")
	makeTestLink(t, "/dev/null", filepath.Join(etcSys, "mtpl@.service"))
	writeTestFile(t, filepath.Join(etcSys, "mtpl@exact.service"), "[Install]\nWantedBy=multi-user.target\n", 0o644)
	writeTestFile(t, filepath.Join(etcSys, "misstpl@exact.service"), "[Install]\nWantedBy=multi-user.target\n", 0o644)
	writeLib("caller-mask.service", "[Install]\nWantedBy=multi-user.target\nAlso=mtpl@.service misstpl@.service\n")

	run("enable", "top.service", "caller-tpl.service", "worker@two.service", "sub@two.service", "mtpl@exact.service", "misstpl@exact.service", "caller-mask.service")

	for _, target := range []string{"top.service", "caller-tpl.service", "caller-mask.service"} {
		pre, err := EnabledUnits(root, dirs)
		if err != nil {
			t.Fatal(err)
		}
		imp, err := DisableClosure(root, dirs, pre, target)
		if err != nil {
			t.Fatalf("DisableClosure(%q): %v", target, err)
		}
		run("disable", target)
		post, err := EnabledUnits(root, dirs)
		if err != nil {
			t.Fatal(err)
		}
		var removed []string
		for u := range pre {
			if !post[u] && u != target {
				removed = append(removed, u)
			}
		}
		slices.Sort(removed)
		var predicted []string
		for _, u := range imp.Units {
			if pre[u] {
				predicted = append(predicted, u)
			}
		}
		if !slices.Equal(predicted, removed) {
			t.Errorf("disable %s: DisableClosure predicted %v, real systemctl removed %v", target, predicted, removed)
		}
	}

	// External linked unit: real systemctl disable deletes its top-level link and IsLinkedUnit detects it.
	writeTestFile(t, filepath.Join(root, "opt/mod/ext.service"), "[Install]\nWantedBy=multi-user.target\n", 0o644)
	makeTestLink(t, "/opt/mod/ext.service", filepath.Join(etcSys, "ext.service"))
	wants := filepath.Join(etcSys, "multi-user.target.wants")
	if err := os.MkdirAll(wants, 0o755); err != nil {
		t.Fatal(err)
	}
	makeTestLink(t, "/etc/systemd/system/ext.service", filepath.Join(wants, "ext.service"))
	writeLib("caller-ext.service", "[Install]\nWantedBy=multi-user.target\nAlso=ext.service\n")
	run("enable", "caller-ext.service")
	if linked, err := IsLinkedUnit(root, dirs, "ext.service"); err != nil || !linked {
		t.Fatalf("IsLinkedUnit(ext.service) = %v, %v, want true", linked, err)
	}
	run("disable", "caller-ext.service")
	if _, err := os.Lstat(filepath.Join(etcSys, "ext.service")); !errors.Is(err, iofs.ErrNotExist) {
		t.Errorf("expected real systemctl disable to delete external link ext.service, lstat err = %v", err)
	}
}

func TestUserUnitCopiesWithSystemctl(t *testing.T) {
	if _, err := exec.LookPath("systemctl"); err != nil {
		t.Skip("systemctl is not installed")
	}
	home := t.TempDir()
	cfg := filepath.Join(home, ".config")
	data := filepath.Join(home, ".local/share")
	cfgUser := filepath.Join(cfg, "systemd/user")
	dataUser := filepath.Join(data, "systemd/user")
	writeTestFile(t, filepath.Join(cfgUser, "arcus-test-a.service"), "[Install]\nWantedBy=default.target\nAlso=arcus-test-b.service\n", 0o644)
	writeTestFile(t, filepath.Join(cfgUser, "arcus-test-b.service"), "[Install]\nWantedBy=default.target\n", 0o644)
	writeTestFile(t, filepath.Join(dataUser, "arcus-test-c.service"), "[Install]\nWantedBy=default.target\n", 0o644)

	dirs := UnitDirs("/", cfg, data, true)
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("systemctl", append([]string{"--user", "--root=/"}, args...)...)
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + home,
			"XDG_CONFIG_HOME=" + cfg,
			"XDG_DATA_HOME=" + data,
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("systemctl --user %v: %v\n%s", args, err, out)
		}
	}

	run("enable", "arcus-test-a.service", "arcus-test-c.service")
	enabled, err := EnabledUnits("/", dirs)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"arcus-test-a.service", "arcus-test-b.service", "arcus-test-c.service"} {
		if !enabled[u] {
			t.Errorf("after enable: %s not enabled (got %v)", u, enabled)
		}
	}
	if _, err := os.Lstat(filepath.Join(cfgUser, "arcus-test-c.service")); !errors.Is(err, iofs.ErrNotExist) {
		t.Errorf("enabling regular data-dir unit created unexpected config-dir pin: err = %v", err)
	}

	run("disable", "arcus-test-a.service", "arcus-test-c.service")
	enabled, err = EnabledUnits("/", dirs)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"arcus-test-a.service", "arcus-test-b.service", "arcus-test-c.service"} {
		if enabled[u] {
			t.Errorf("after disable: %s still enabled", u)
		}
	}
	for _, p := range []string{
		filepath.Join(cfgUser, "arcus-test-a.service"),
		filepath.Join(cfgUser, "arcus-test-b.service"),
		filepath.Join(dataUser, "arcus-test-c.service"),
	} {
		fi, err := os.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() {
			t.Errorf("copied unit %s did not survive disable: fi=%v err=%v", p, fi, err)
		}
	}
}

func TestIndirectEnabled(t *testing.T) {
	root := t.TempDir()
	dirs := UnitDirs(root, filepath.Join(root, "home/u/.config"), filepath.Join(root, "home/u/.local/share"), false)
	etcDir, libDir := dirs[0], dirs[2]
	write := func(dir, name, content string) {
		t.Helper()
		writeTestFile(t, filepath.Join(dir, name), content, 0o644)
	}

	write(libDir, "a.socket", "[Install]\nWantedBy=sockets.target\n")
	write(libDir, "b.socket", "[Install]\nWantedBy=sockets.target\n")
	write(libDir, "static.service", "[Unit]\nDescription=static\n")
	write(libDir, "main.service", "[Install]\nWantedBy=multi-user.target\nAlso=b.socket\n")
	write(libDir, "masked.socket", "[Install]\nWantedBy=sockets.target\n")
	makeTestLink(t, "/dev/null", filepath.Join(etcDir, "masked.socket"))

	// Simple, multi-target (including backslash continuation), chained, and target-with-Also wrappers.
	write(libDir, "single.service", "[Install]\nAlso=a.socket\n")
	write(libDir, "multi.service", "[Install]\nAlso=a.socket \\\n# comment inside continuation\n     b.socket\n")
	write(libDir, "chain-top.service", "[Install]\nAlso=chain-mid.service\n")
	write(libDir, "chain-mid.service", "[Install]\nAlso=a.socket\n")
	write(libDir, "deep.service", "[Install]\nAlso=main.service\n")

	// Missing/masked auxiliary targets alongside real target vs empty closures & cycles.
	write(libDir, "aux.service", "[Install]\nAlso=a.socket missing.service masked.socket static.service\n")
	write(libDir, "only-static.service", "[Install]\nAlso=static.service\n")
	write(libDir, "only-missing.service", "[Install]\nAlso=missing.service\n")
	write(libDir, "only-masked.service", "[Install]\nAlso=masked.socket\n")
	write(libDir, "cyc1.service", "[Install]\nAlso=cyc2.service\n")
	write(libDir, "cyc2.service", "[Install]\nAlso=cyc1.service\n")

	// Non-Also-only units (direct WantedBy or instance Alias) must not count as indirect.
	write(libDir, "direct.service", "[Install]\nWantedBy=multi-user.target\nAlso=a.socket\n")
	write(libDir, "inst-alias@.service", "[Install]\nAlias=ia@%i.service\nAlso=a.socket\n")

	// Also=-only template instance and Also= to bare template with DefaultInstance=.
	write(libDir, "inst-wrap@.service", "[Install]\nAlso=worker@%i.service\n")
	write(libDir, "worker@.service", "[Install]\nWantedBy=multi-user.target\n")
	write(libDir, "tpl@.service", "[Install]\nWantedBy=multi-user.target\nDefaultInstance=def\n")
	write(etcDir, "tpl@def.service", "[Unit]\nDescription=override without Install\n")
	write(libDir, "tpl-wrap.service", "[Install]\nAlso=tpl@.service\n")

	// Masked wrapper itself must not count as indirect.
	write(libDir, "masked-wrap.service", "[Install]\nAlso=a.socket\n")
	makeTestLink(t, "/dev/null", filepath.Join(etcDir, "masked-wrap.service"))

	candidates := []string{
		"single.service", "multi.service", "chain-top.service", "chain-mid.service",
		"deep.service", "aux.service", "only-static.service", "only-missing.service",
		"only-masked.service", "cyc1.service", "direct.service", "inst-alias@one.service",
		"inst-wrap@one.service", "tpl-wrap.service", "masked-wrap.service", "tpl@.service",
		"a.socket", // already directly enabled
	}

	// Only a.socket enabled: multi stays out of all until b.socket is enabled,
	// but is already in any because a.socket is enabled.
	enabled := map[string]bool{
		"a.socket":           true,
		"worker@one.service": true,
		"tpl@def.service":    true,
	}
	gotAll, gotAny, err := IndirectEnabled(root, dirs, enabled, candidates)
	if err != nil {
		t.Fatal(err)
	}
	wantAll := []string{"aux.service", "chain-mid.service", "chain-top.service", "inst-wrap@one.service", "single.service", "tpl-wrap.service"}
	wantAny := []string{"aux.service", "chain-mid.service", "chain-top.service", "inst-wrap@one.service", "multi.service", "single.service", "tpl-wrap.service"}
	if !slices.Equal(keys(gotAll), wantAll) {
		t.Errorf("IndirectEnabled all (partial) = %v\nwant %v", keys(gotAll), wantAll)
	}
	if !slices.Equal(keys(gotAny), wantAny) {
		t.Errorf("IndirectEnabled any (partial) = %v\nwant %v", keys(gotAny), wantAny)
	}

	// Enable b.socket and main.service too: multi and deep now count in both all and any.
	enabled["b.socket"] = true
	enabled["main.service"] = true
	gotAll, gotAny, err = IndirectEnabled(root, dirs, enabled, candidates)
	if err != nil {
		t.Fatal(err)
	}
	wantFull := []string{"aux.service", "chain-mid.service", "chain-top.service", "deep.service", "inst-wrap@one.service", "multi.service", "single.service", "tpl-wrap.service"}
	if !slices.Equal(keys(gotAll), wantFull) || !slices.Equal(keys(gotAny), wantFull) {
		t.Errorf("IndirectEnabled (full) all=%v any=%v\nwant %v", keys(gotAll), keys(gotAny), wantFull)
	}

	// Unreadable 0000 unit file is skipped gracefully for non-root callers.
	if os.Geteuid() != 0 {
		secret := filepath.Join(etcDir, "secret-wrap.service")
		writeTestFile(t, secret, "[Install]\nAlso=a.socket\n", 0o600)
		if err := os.Chmod(secret, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(secret, 0o644) })
		gotSecretAll, gotSecretAny, err := IndirectEnabled(root, dirs, enabled, []string{"secret-wrap.service"})
		if err != nil || len(gotSecretAll) != 0 || len(gotSecretAny) != 0 {
			t.Errorf("IndirectEnabled(0000) = %v, %v, %v; want empty, empty, nil", gotSecretAll, gotSecretAny, err)
		}
		// RootOnly goes by the mode, so root gets the same answer.
		writeTestFile(t, filepath.Join(etcDir, "to-secret.service"), "[Install]\nWantedBy=multi-user.target\nAlso=a.socket to-secret.service secret-wrap.service\n", 0o644)
		for unit, want := range map[string]bool{"secret-wrap.service": true, "to-secret.service": true, "deep.service": false, "a.socket": false, "missing.service": false, "masked.socket": false} {
			for _, mode := range []os.FileMode{0, 0o600} {
				if err := os.Chmod(secret, mode); err != nil {
					t.Fatal(err)
				}
				if got, err := RootOnly(root, dirs, unit); err != nil || got != want {
					t.Errorf("RootOnly(%s) with mode %04o = %v, %v; want %v", unit, mode, got, err, want)
				}
			}
		}
	}
}

func TestIndirectEnabledWithSystemctl(t *testing.T) {
	if _, err := exec.LookPath("systemctl"); err != nil {
		t.Skip("systemctl is not installed")
	}
	root := t.TempDir()
	dirs := UnitDirs(root, filepath.Join(root, "home/u/.config"), filepath.Join(root, "home/u/.local/share"), false)
	etcDir, libDir := dirs[0], dirs[2]

	writeTestFile(t, filepath.Join(libDir, "a.socket"), "[Unit]\n[Install]\nWantedBy=sockets.target\n", 0o644)
	writeTestFile(t, filepath.Join(libDir, "b.socket"), "[Unit]\n[Install]\nWantedBy=sockets.target\n", 0o644)
	writeTestFile(t, filepath.Join(libDir, "masked.socket"), "[Unit]\n[Install]\nWantedBy=sockets.target\n", 0o644)
	makeTestLink(t, "/dev/null", filepath.Join(etcDir, "masked.socket"))
	writeTestFile(t, filepath.Join(libDir, "mid.service"), "[Unit]\nDescription=escaped trailing backslash \\\\\n[Install]\nAlso=a.socket \\\n# continuation comment\n     b.socket\n", 0o644)
	writeTestFile(t, filepath.Join(libDir, "swallowed.service"), "[Unit]\nDescription=continued line \\\\\\\n[Install]\nAlso=a.socket\n", 0o644)
	writeTestFile(t, filepath.Join(libDir, "wrap.service"), "[Unit]\n[Install]\nAlso=mid.service\n", 0o644)
	writeTestFile(t, filepath.Join(libDir, "wrap-aux.service"), "[Unit]\n[Install]\nAlso=a.socket missing.service masked.socket\n", 0o644)
	writeTestFile(t, filepath.Join(libDir, "tpl@.service"), "[Unit]\n[Install]\nWantedBy=multi-user.target\nDefaultInstance=one\n", 0o644)
	writeTestFile(t, filepath.Join(etcDir, "tpl@one.service"), "[Unit]\nDescription=no install override\n", 0o644)
	writeTestFile(t, filepath.Join(libDir, "wrap-tpl.service"), "[Unit]\n[Install]\nAlso=tpl@.service\n", 0o644)

	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("systemctl", append([]string{"--root=" + root}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("systemctl %v: %v\n%s", args, err, out)
		}
	}

	cands := []string{"wrap.service", "wrap-aux.service", "wrap-tpl.service", "swallowed.service"}
	run("enable", "wrap.service", "wrap-aux.service", "wrap-tpl.service")
	direct, err := EnabledUnits(root, dirs)
	if err != nil {
		t.Fatal(err)
	}
	indAll, indAny, err := IndirectEnabled(root, dirs, direct, cands)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"wrap-aux.service", "wrap-tpl.service", "wrap.service"}; !slices.Equal(keys(indAll), want) || !slices.Equal(keys(indAny), want) {
		t.Fatalf("after enable: all=%v any=%v, want %v (direct=%v)", keys(indAll), keys(indAny), want, keys(direct))
	}

	// Disabling b.socket drops wrap.service out of all while keeping it in any.
	run("disable", "b.socket")
	direct, err = EnabledUnits(root, dirs)
	if err != nil {
		t.Fatal(err)
	}
	indAll, indAny, err = IndirectEnabled(root, dirs, direct, cands)
	if err != nil {
		t.Fatal(err)
	}
	if wantAll := []string{"wrap-aux.service", "wrap-tpl.service"}; !slices.Equal(keys(indAll), wantAll) {
		t.Fatalf("after disabling b.socket: all = %v, want %v", keys(indAll), wantAll)
	}
	if wantAny := []string{"wrap-aux.service", "wrap-tpl.service", "wrap.service"}; !slices.Equal(keys(indAny), wantAny) {
		t.Fatalf("after disabling b.socket: any = %v, want %v", keys(indAny), wantAny)
	}

	// Re-enabling wrap.service restores b.socket; disabling wrap.service removes both sockets.
	run("enable", "wrap.service")

	// A masked default instance: systemctl enables the other targets and
	// complains, so its unit is enabled once those are. A broken one never is.
	writeTestFile(t, filepath.Join(libDir, "mtpl@.service"), "[Unit]\n[Install]\nWantedBy=multi-user.target\nDefaultInstance=one\n", 0o644)
	writeTestFile(t, filepath.Join(libDir, "wrap-mask.service"), "[Unit]\n[Install]\nAlso=mtpl@.service b.socket\n", 0o644)
	for _, target := range []string{"/dev/null", "/missing/mtpl@one.service"} {
		instance := filepath.Join(etcDir, "mtpl@one.service")
		run("disable", "wrap-mask.service")
		_ = os.Remove(instance)
		makeTestLink(t, target, instance)
		out, err := exec.Command("systemctl", "--root="+root, "enable", "wrap-mask.service").CombinedOutput()
		if masked := target == "/dev/null"; masked != (err != nil) || masked && !strings.Contains(string(out), "is masked") {
			t.Fatalf("enable with %s as default instance: %v\n%s", target, err, out)
		}
		direct, err := EnabledUnits(root, dirs)
		if err != nil {
			t.Fatal(err)
		}
		all, _, err := IndirectEnabled(root, dirs, direct, []string{"wrap-mask.service"})
		if err != nil || !direct["b.socket"] || !all["wrap-mask.service"] {
			t.Fatalf("with %s as default instance: all=%v direct=%v err=%v", target, keys(all), keys(direct), err)
		}
	}

	run("disable", "wrap.service")
	direct, err = EnabledUnits(root, dirs)
	if err != nil {
		t.Fatal(err)
	}
	if direct["a.socket"] || direct["b.socket"] {
		t.Fatalf("after disable wrap.service: sockets still enabled: %v", keys(direct))
	}
	indAll, indAny, err = IndirectEnabled(root, dirs, direct, cands)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"wrap-tpl.service"}; !slices.Equal(keys(indAll), want) || !slices.Equal(keys(indAny), want) {
		t.Fatalf("after disable wrap.service: all=%v any=%v, want %v", keys(indAll), keys(indAny), want)
	}
}

func TestDanglingUnitLinks(t *testing.T) {
	root := t.TempDir()
	cfg := filepath.Join(root, "home/u/.config")
	data := filepath.Join(root, "home/u/.local/share")
	sysDirs := UnitDirs(root, cfg, data, false)
	userDirs := UnitDirs(root, cfg, data, true)
	etcSys := sysDirs[0]
	localSys := sysDirs[1]
	libSys := sysDirs[len(sysDirs)-1]

	// Missing dirs[0] and nil dirs return empty without error.
	if got, err := DanglingUnitLinks(root, sysDirs); err != nil || len(got) != 0 {
		t.Fatalf("missing dir: %v, %v", got, err)
	}
	if got, err := DanglingUnitLinks(root, nil); err != nil || len(got) != 0 {
		t.Fatalf("nil dirs: %v, %v", got, err)
	}

	// Valid vendor units, working unit outside UnitDirs (system.attached), and non-unit target.
	writeTestFile(t, filepath.Join(libSys, "ok.service"), "[Install]\nWantedBy=multi-user.target\n", 0o644)
	writeTestFile(t, filepath.Join(libSys, "moved.service"), "[Install]\nWantedBy=multi-user.target\n", 0o644)
	writeTestFile(t, filepath.Join(libSys, "wg-quick@.service"), "[Install]\nWantedBy=multi-user.target\n", 0o644)
	writeTestFile(t, filepath.Join(root, "etc/systemd/system.attached/att.service"), "[Install]\nWantedBy=multi-user.target\n", 0o644)
	writeTestFile(t, filepath.Join(root, "etc/realfile"), "not a unit\n", 0o644)

	// SHOULD BE REPORTED:
	// - dep dirs: broken target + unitNotFound or unitBroken (including deleted enabled linked unit & broken lower-dir symlink)
	// - top-level: broken unit-typed symlinks (including missing/.. traversal)
	wantPaths := []string{
		filepath.Join(etcSys, "autovt@.service"),
		filepath.Join(etcSys, "broken-dotdot.service"),
		filepath.Join(etcSys, "broken-slash.service"),
		filepath.Join(etcSys, "default.target"),
		filepath.Join(etcSys, "del-linked.service"),
		filepath.Join(etcSys, "display-manager.service"),
		filepath.Join(etcSys, "ext-gone.service"),
		filepath.Join(etcSys, "loop-a.service"),
		filepath.Join(etcSys, "loop-b.service"),
		filepath.Join(etcSys, "multi-user.target.requires/req-gone.service"),
		filepath.Join(etcSys, "multi-user.target.upholds/uph-gone.service"),
		filepath.Join(etcSys, "multi-user.target.wants/del-linked.service"),
		filepath.Join(etcSys, "multi-user.target.wants/gone.service"),
		filepath.Join(etcSys, "multi-user.target.wants/gone@.service"),
		filepath.Join(etcSys, "multi-user.target.wants/lower-broken.service"),
	}
	makeTestLink(t, "/usr/lib/systemd/system/gone@.service", filepath.Join(etcSys, "autovt@.service"))
	makeTestLink(t, "/usr/lib/systemd/system/missing/../ok.service", filepath.Join(etcSys, "broken-dotdot.service"))
	makeTestLink(t, "/usr/lib/systemd/system/ok.service/", filepath.Join(etcSys, "broken-slash.service"))
	makeTestLink(t, "/usr/lib/systemd/system/missing.target", filepath.Join(etcSys, "default.target"))
	makeTestLink(t, "/opt/deleted/del-linked.service", filepath.Join(etcSys, "del-linked.service"))
	makeTestLink(t, "/opt/deleted/del-linked.service", filepath.Join(etcSys, "multi-user.target.wants/del-linked.service"))
	makeTestLink(t, "/usr/lib/systemd/system/gdm.service", filepath.Join(etcSys, "display-manager.service"))
	makeTestLink(t, "/opt/deleted/ext-gone.service", filepath.Join(etcSys, "ext-gone.service"))
	makeTestLink(t, "loop-b.service", filepath.Join(etcSys, "loop-a.service"))
	makeTestLink(t, "loop-a.service", filepath.Join(etcSys, "loop-b.service"))
	makeTestLink(t, "/usr/lib/systemd/system/req-gone.service", filepath.Join(etcSys, "multi-user.target.requires/req-gone.service"))
	makeTestLink(t, "/usr/lib/systemd/system/uph-gone.service", filepath.Join(etcSys, "multi-user.target.upholds/uph-gone.service"))
	makeTestLink(t, "/usr/lib/systemd/system/gone.service", filepath.Join(etcSys, "multi-user.target.wants/gone.service"))
	makeTestLink(t, "/usr/lib/systemd/system/gone@.service", filepath.Join(etcSys, "multi-user.target.wants/gone@.service"))
	makeTestLink(t, "/opt/deleted/lower-broken.service", filepath.Join(localSys, "lower-broken.service"))
	makeTestLink(t, "/usr/local/lib/systemd/system/lower-broken.service", filepath.Join(etcSys, "multi-user.target.wants/lower-broken.service"))

	// SHOULD BE SKIPPED:
	// - valid link, relocated working unit (unitFound), existing bare template
	makeTestLink(t, "/usr/lib/systemd/system/ok.service", filepath.Join(etcSys, "multi-user.target.wants/ok.service"))
	makeTestLink(t, "/usr/local/lib/systemd/system/moved.service", filepath.Join(etcSys, "multi-user.target.wants/moved.service"))
	makeTestLink(t, "/usr/lib/systemd/system/wg-quick@.service", filepath.Join(etcSys, "multi-user.target.wants/wg-quick@.service"))
	// - working unit outside UnitDirs (system.attached), existing target, and non-unit name in .wants
	makeTestLink(t, "/etc/systemd/system.attached/att.service", filepath.Join(etcSys, "multi-user.target.wants/att.service"))
	makeTestLink(t, "/etc/realfile", filepath.Join(etcSys, "multi-user.target.wants/stray.service"))
	makeTestLink(t, "/nonexistent/readme", filepath.Join(etcSys, "multi-user.target.wants/README"))
	// - aliases of units whose file is in another directory than the link says
	makeTestLink(t, "/etc/systemd/system/ok.service", filepath.Join(etcSys, "alias.service"))
	makeTestLink(t, "moved.service", filepath.Join(etcSys, "alias-rel.service"))
	// - Debian/Ubuntu apt-get remove mask pattern (broken .wants target + top-level /dev/null mask)
	makeTestLink(t, "/dev/null", filepath.Join(etcSys, "apt-removed.service"))
	makeTestLink(t, "/usr/lib/systemd/system/apt-removed.service", filepath.Join(etcSys, "multi-user.target.wants/apt-removed.service"))
	// - chained /dev/null mask and dep-dir /dev/null mask
	makeTestLink(t, "/dev/null", filepath.Join(root, "opt/to-null"))
	makeTestLink(t, "/opt/to-null", filepath.Join(etcSys, "chain-mask.service"))
	makeTestLink(t, "/dev/null", filepath.Join(etcSys, "multi-user.target.wants/dep-mask.service"))
	// - broken non-unit top-level symlinks (drop-in dir, dotfile) and symlinked .wants dir
	makeTestLink(t, "/nonexistent/dropin", filepath.Join(etcSys, "ok.service.d"))
	makeTestLink(t, "/nonexistent/hidden", filepath.Join(etcSys, ".hidden.service"))
	makeTestLink(t, "/usr/lib/systemd/system/in-linked-wants.service", filepath.Join(root, "opt/fakewants/in-linked-wants.service"))
	makeTestLink(t, "/opt/fakewants", filepath.Join(etcSys, "linked.target.wants"))

	// Unreadable external targets (top-level and dep-dir, including broken .wants
	// hitting EACCES in unitFile) are skipped without aborting the scan.
	if os.Geteuid() != 0 {
		privDir := filepath.Join(root, "root/private")
		writeTestFile(t, filepath.Join(privDir, "ext.service"), "[Unit]\n", 0o644)
		if err := os.Chmod(privDir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(privDir, 0o755) })
		makeTestLink(t, "/root/private/ext.service", filepath.Join(etcSys, "priv-ext.service"))
		makeTestLink(t, "/root/private/ext.service", filepath.Join(etcSys, "multi-user.target.wants/priv-ext.service"))
		makeTestLink(t, "/nonexistent/priv-ext.service", filepath.Join(etcSys, "multi-user.target.requires/priv-ext.service"))
	}

	got, err := DanglingUnitLinks(root, sysDirs)
	if err != nil {
		t.Fatal(err)
	}
	gotPaths := make([]string, len(got))
	for i, d := range got {
		gotPaths[i] = d.Path
		if d.Target == "" {
			t.Errorf("empty Target for %s", d.Path)
		}
	}
	slices.Sort(wantPaths)
	if !slices.Equal(gotPaths, wantPaths) {
		t.Errorf("system DanglingUnitLinks:\n got  %v\n want %v", gotPaths, wantPaths)
	}

	// User scope: catches dangling link in ~/.config/systemd/user, ignores /etc/systemd/user.
	userWants := filepath.Join(cfg, "systemd/user/default.target.wants")
	makeTestLink(t, "/usr/lib/systemd/user/gone-user.service", filepath.Join(userWants, "gone-user.service"))
	makeTestLink(t, "/usr/lib/systemd/user/global-gone.service", filepath.Join(root, "etc/systemd/user/default.target.wants/global-gone.service"))
	gotUser, err := DanglingUnitLinks(root, userDirs)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotUser) != 1 || gotUser[0].Path != filepath.Join(userWants, "gone-user.service") {
		t.Errorf("user DanglingUnitLinks = %+v, want single gone-user.service", gotUser)
	}

	// Unreadable dirs[0] returns an error.
	if os.Geteuid() != 0 {
		badRoot := t.TempDir()
		badDirs := UnitDirs(badRoot, filepath.Join(badRoot, "home/u/.config"), filepath.Join(badRoot, "home/u/.local/share"), false)
		if err := os.MkdirAll(badDirs[0], 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(badDirs[0], 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(badDirs[0], 0o755) })
		if _, err := DanglingUnitLinks(badRoot, badDirs); err == nil {
			t.Error("unreadable dirs[0] must return an error")
		}
	}
}

func TestRunnerRejectsLeadingHyphenAndAlsoValidation(t *testing.T) {
	r := &Runner{Stdout: io.Discard, Stderr: io.Discard}
	if err := r.PacmanInstall([]string{"--config=/tmp/evil"}); err == nil {
		t.Error("PacmanInstall accepted leading hyphen")
	}
	if err := r.AURInstall("aurlock", []string{"-S"}); err == nil {
		t.Error("AURInstall accepted leading hyphen")
	}
	if err := r.Enable(false, []string{"--root=/tmp"}, false); err == nil {
		t.Error("Enable accepted leading hyphen")
	}
	if err := r.JoinGroup("u", "-R"); err == nil {
		t.Error("JoinGroup accepted leading hyphen")
	}
	if _, err := Groups("-r"); err == nil {
		t.Error("Groups accepted leading hyphen")
	}

	root := t.TempDir()
	unitDir := filepath.Join(root, "usr/lib/systemd/system")
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Traversal and leading-hyphen entries in Also=/Alias= must be dropped.
	content := "[Install]\nAlso=../../etc/passwd --evil.service good.socket\nAlias=../escape.service -bad.service ok.service\n"
	if err := os.WriteFile(filepath.Join(unitDir, "bad.service"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	sec, err := readInstall(filepath.Join(unitDir, "bad.service"), "", false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sec.also, []string{"good.socket"}) {
		t.Errorf("also = %v, want [good.socket]", sec.also)
	}
	if !slices.Equal(sec.alias, []string{"ok.service"}) {
		t.Errorf("alias = %v, want [ok.service]", sec.alias)
	}
	if _, st, err := lookupUnit(root, []string{unitDir}, nil, "../../etc/passwd"); err != nil || st != unitNotFound {
		t.Errorf("lookupUnit traversal = %v, %v; want unitNotFound", st, err)
	}
}
