package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	iofs "io/fs"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/grunclepug/arcus/examples"
	"github.com/grunclepug/arcus/internal/host"
	"github.com/grunclepug/arcus/internal/layer"
	"github.com/grunclepug/arcus/internal/machine"
	"github.com/grunclepug/arcus/internal/module"
	"github.com/grunclepug/arcus/internal/plan"
	"github.com/grunclepug/arcus/internal/state"
	"github.com/grunclepug/arcus/internal/system"
	"github.com/grunclepug/arcus/internal/system/fake"
	"github.com/grunclepug/rig/execsys"
)

// env is a sandboxed machine: a root prefix with /etc, a $HOME inside it,
// fake system tools on PATH and an in-process sudo that runs exec-system as
// "root". Nothing outside t.TempDir() is touched.
type env struct {
	t     *testing.T
	sys   *fake.System
	root  string
	home  string
	out   bytes.Buffer
	sudos int
	ctx   context.Context
	// What update sees: the running binary, its version and where the
	// latest release is described (empty: doctor doesn't look).
	exe          string
	version      string
	releases     string
	updateClient *http.Client
	// history turns the state history on: real git, so only the tests of
	// it do.
	history bool
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, sys: fake.New(t), root: t.TempDir(), ctx: context.Background()}
	e.home = filepath.Join(e.root, "home", "u")
	for _, dir := range []string{
		e.home,
		filepath.Join(e.root, "etc/systemd/system"),
		filepath.Join(e.home, ".config/systemd/user"),
	} {
		must(t, os.MkdirAll(dir, 0o755))
	}
	e.sys.SetUnitDirs(e.root, filepath.Join(e.home, ".config"))
	e.sys.SetHome(e.home)
	t.Setenv("HOME", e.home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	return e
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (e *env) app(stdin string) *app {
	a := &app{
		ctx: e.ctx, stdin: strings.NewReader(stdin), stdout: &e.out, stderr: &e.out,
		root: e.root, euid: 1000, uid: os.Getuid(), history: e.history, getenv: os.Getenv,
		hostname: func() (string, error) { return "testhost", nil },
		exe:      func() (string, error) { return e.exe, nil },
		version:  e.version, releases: e.releases, updateClient: e.updateClient,
	}
	a.sudo = func(args []string) error {
		e.sudos++
		r := &app{
			ctx: a.ctx, stdin: a.stdin, stdout: a.stdout, stderr: a.stderr, root: e.root, euid: 0,
			getenv: func(k string) string {
				switch {
				case k == "SUDO_USER":
					return "u"
				case k == "SUDO_UID" && a.uid != 0:
					return strconv.Itoa(a.uid)
				}
				return ""
			},
			hostname: a.hostname, exe: a.exe, version: a.version, crashHook: a.crashHook,
		}
		return r.run(append([]string{"exec-system"}, args...))
	}
	return a
}

func (e *env) run(args ...string) error {
	e.t.Helper()
	e.out.Reset()
	return e.app("").run(args)
}

// module writes a user module: its manifest and files keyed by
// "home/<rel>" or "system/<rel>".
func (e *env) module(name, manifest string, files map[string]string) string {
	e.t.Helper()
	dir := filepath.Join(e.home, ".config", "arcus", "modules", name)
	must(e.t, os.MkdirAll(dir, 0o755))
	must(e.t, os.WriteFile(filepath.Join(dir, "module.toml"), []byte(manifest), 0o644))
	for rel, content := range files {
		p := filepath.Join(dir, rel)
		must(e.t, os.MkdirAll(filepath.Dir(p), 0o755))
		must(e.t, os.WriteFile(p, []byte(content), 0o644))
	}
	return dir
}

// hostPath returns the host file's path, creating its directory.
func (e *env) hostPath() string {
	e.t.Helper()
	path := filepath.Join(e.home, ".local", "state", "arcus", "host.toml")
	must(e.t, os.MkdirAll(filepath.Dir(path), 0o755))
	return path
}

func (e *env) hostModules() []string {
	e.t.Helper()
	f, err := host.Load(e.hostPath())
	if errors.Is(err, iofs.ErrNotExist) {
		return nil
	}
	must(e.t, err)
	return f.Modules
}

func (e *env) state(system bool) *state.State {
	e.t.Helper()
	path := filepath.Join(e.home, ".local", "state", "arcus", "state.json")
	if system {
		path = filepath.Join(e.root, "var", "lib", "arcus", "state.json")
	}
	st, err := state.Load(path)
	must(e.t, err)
	return st
}

// read returns a file below the root prefix, or "<missing>".
func (e *env) read(rel string) string {
	data, err := os.ReadFile(filepath.Join(e.root, rel))
	if err != nil {
		return "<missing>"
	}
	return string(data)
}

// snapshot captures /etc and $HOME, minus arcus's own config and state.
func (e *env) snapshot() map[string]string {
	e.t.Helper()
	snap := map[string]string{}
	skip := []string{filepath.Join(e.home, ".config", "arcus"), filepath.Join(e.home, ".local")}
	for _, top := range []string{filepath.Join(e.root, "etc"), e.home} {
		must(e.t, filepath.WalkDir(top, func(p string, d iofs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			for _, s := range skip {
				if strings.HasPrefix(p, s) {
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			switch {
			case info.Mode()&os.ModeSymlink != 0:
				target, _ := os.Readlink(p)
				snap[p] = "link:" + target
			case info.IsDir():
				snap[p] = "dir"
			default:
				data, _ := os.ReadFile(p)
				snap[p] = fmt.Sprintf("file:%v:%s", info.Mode().Perm(), data)
			}
			return nil
		}))
	}
	return snap
}

func assertSame(t *testing.T, want, got map[string]string) {
	t.Helper()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: want %q, got %q", k, v, got[k])
		}
	}
	for k, v := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("unexpected leftover %s (%s)", k, v)
		}
	}
}

func contains(t *testing.T, got []string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("%v does not contain %q", got, w)
		}
	}
}

func lacks(t *testing.T, got []string, unwanted ...string) {
	t.Helper()
	for _, u := range unwanted {
		if slices.Contains(got, u) {
			t.Errorf("%v contains %q", got, u)
		}
	}
}

// wlBase sets up a base module and a wl-base module that uses every
// resource kind.
func (e *env) wlBase() {
	e.module("base", "[packages]\npacman = [\"base-tools\"]\n", nil)
	e.module("wl-base", `
requires = ["base"]
groups   = ["video"]

[packages]
pacman = ["foot", "wmenu"]
aur    = ["wlr-randr-git"]

[units]
system = ["seatd.service"]
user   = ["mako.service"]
now    = true
`, map[string]string{
		"home/.config/foot/foot.ini": "font=mono",
		"system/etc/wl-base.conf":    "seat=1",
	})
}

func TestOnOffRoundTrip(t *testing.T) {
	e := newEnv(t)
	e.sys.SetPackages("glibc")
	e.sys.SetGroups("wheel")
	e.wlBase()
	must(t, os.WriteFile(filepath.Join(e.home, ".bashrc"), []byte("mine"), 0o644))
	before := e.snapshot()

	must(t, e.run("on", "-y", "wl-base"))
	if got := e.hostModules(); !slices.Equal(got, []string{"wl-base"}) {
		t.Fatalf("host file = %v", got)
	}
	contains(t, e.sys.Packages(), "base-tools", "foot", "wmenu", "wlr-randr-git")
	contains(t, e.sys.Units(false), "seatd.service")
	contains(t, e.sys.Units(true), "mako.service")
	contains(t, e.sys.Groups(), "video")
	if e.read("etc/wl-base.conf") != "seat=1" {
		t.Errorf("system file = %q", e.read("etc/wl-base.conf"))
	}
	if e.read("home/u/.config/foot/foot.ini") != "font=mono" {
		t.Errorf("home file = %q", e.read("home/u/.config/foot/foot.ini"))
	}
	if info, err := os.Lstat(filepath.Join(e.root, "etc/wl-base.conf")); err != nil || !info.Mode().IsRegular() {
		t.Error("system files must be copies")
	}
	// Root stages: packages, system setup. Nothing else asks for sudo.
	if e.sudos != 2 {
		t.Errorf("sudo ran %d times, want 2", e.sudos)
	}
	if !strings.Contains(strings.Join(e.sys.Log(), "\n"), "systemctl enable --now -- seatd.service") {
		t.Error("units with now = true must be started")
	}

	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Errorf("plan after on:\n%s", e.out.String())
	}

	must(t, e.run("off", "wl-base", "-f", "-y"))
	if got := e.hostModules(); len(got) != 0 {
		t.Fatalf("host file = %v", got)
	}
	if got := e.sys.Packages(); !slices.Equal(got, []string{"glibc"}) {
		t.Errorf("packages = %v, want only what was there before", got)
	}
	if got := e.sys.Groups(); !slices.Equal(got, []string{"wheel"}) {
		t.Errorf("groups = %v", got)
	}
	if len(e.sys.Units(false))+len(e.sys.Units(true)) != 0 {
		t.Errorf("units left enabled: %v %v", e.sys.Units(false), e.sys.Units(true))
	}
	assertSame(t, before, e.snapshot())
	for _, system := range []bool{false, true} {
		if st := e.state(system); len(st.Modules) != 0 || len(st.Owned) != 0 {
			t.Errorf("state not empty: %+v", st)
		}
	}
}

// Apply installs packages added to a module that's already on,
// and deploys or removes files added to or removed from it.
func TestApplyPicksUpModuleChanges(t *testing.T) {
	e := newEnv(t)
	e.wlBase()
	must(t, e.run("on", "-y", "wl-base"))
	dir := filepath.Join(e.home, ".config", "arcus", "modules", "wl-base")

	manifest, err := os.ReadFile(filepath.Join(dir, "module.toml"))
	must(t, err)
	must(t, os.WriteFile(filepath.Join(dir, "module.toml"),
		[]byte(strings.Replace(string(manifest), `"wmenu"]`, `"wmenu", "mako"]`, 1)), 0o644))
	must(t, os.WriteFile(filepath.Join(dir, "home/.config/new.conf"), []byte("new"), 0o644))
	must(t, os.Remove(filepath.Join(dir, "home/.config/foot/foot.ini")))
	must(t, os.WriteFile(filepath.Join(dir, "system/etc/wl-base.conf"), []byte("seat=2"), 0o644))

	must(t, e.run("plan"))
	out := e.out.String()
	for _, want := range []string{"install packages for wl-base: mako", "+ " + filepath.Join(e.home, ".config/new.conf"),
		"- " + filepath.Join(e.home, ".config/foot/foot.ini"), "~ " + filepath.Join(e.root, "etc/wl-base.conf"), "- seat=1", "+ seat=2"} {
		if !strings.Contains(out, want) {
			t.Errorf("plan lacks %q:\n%s", want, out)
		}
	}

	must(t, e.run("apply", "-y"))
	contains(t, e.sys.Packages(), "mako")
	if e.read("home/u/.config/new.conf") != "new" || e.read("home/u/.config/foot/foot.ini") != "<missing>" || e.read("etc/wl-base.conf") != "seat=2" {
		t.Errorf("files not synced: new=%q foot=%q etc=%q",
			e.read("home/u/.config/new.conf"), e.read("home/u/.config/foot/foot.ini"), e.read("etc/wl-base.conf"))
	}
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Errorf("plan after apply:\n%s", e.out.String())
	}

	// Removing a package from the module uninstalls it.
	must(t, os.WriteFile(filepath.Join(dir, "module.toml"), manifest, 0o644))
	must(t, e.run("apply", "-y"))
	lacks(t, e.sys.Packages(), "mako")
}

// AppImages that came to clash in two modules that are on keep neither from
// being turned off; the selection that remains is what must not clash.
func TestOffDespiteAppImagesThatClash(t *testing.T) {
	e := newEnv(t)
	e.module("a", "", nil)
	e.module("b", "", nil)
	must(t, e.run("on", "-y", "a"))
	must(t, e.run("on", "-y", "b"))
	app := func(name string) string {
		return fmt.Sprintf("[appimages.%s]\nurl = \"https://x.org/app\"\nsha256 = %q\npath = \"Applications/app.AppImage\"\n", name, strings.Repeat("0", 64))
	}
	e.module("a", app("app"), nil)
	e.module("b", app("other"), nil)

	if err := e.run("apply", "-n"); err == nil || !strings.Contains(err.Error(), "both put an AppImage") {
		t.Fatalf("apply with the clash: %v", err)
	}
	must(t, e.run("off", "-n", "a"))
	must(t, e.run("off", "-n", "b"))
}

// What a module lists and was already there is taken over, so off removes
// it like anything arcus installed; only what another module that's on
// lists, or what is protected, stays.
func TestOffKeepsSharedAndProtected(t *testing.T) {
	e := newEnv(t)
	e.sys.SetPackages("foot")
	e.sys.SetUnits(false, "fstrim.timer")
	e.sys.SetGroups("input")
	e.module("a", `
groups = ["input", "video"]
[packages]
pacman = ["foot", "river", "sudo", "only-a"]
[units]
system = ["fstrim.timer", "seatd.service"]
`, nil)
	e.module("b", `
groups = ["video"]
[packages]
pacman = ["river"]
[units]
system = ["seatd.service"]
`, nil)

	must(t, e.run("plan", "a"))
	for _, want := range []string{"take over packages for a (already there): foot", "take over system units for a (already there): fstrim.timer", "take over groups for a (already there): input"} {
		if !strings.Contains(e.out.String(), want) {
			t.Errorf("plan lacks %q:\n%s", want, e.out.String())
		}
	}
	must(t, e.run("on", "-y", "a"))
	must(t, e.run("on", "-y", "b"))
	must(t, e.run("off", "-y", "a"))

	pkgs := e.sys.Packages()
	contains(t, pkgs, "river", "sudo") // shared, protected
	lacks(t, pkgs, "foot", "only-a")   // taken over, installed
	if got := e.sys.Units(false); !slices.Equal(got, []string{"seatd.service"}) {
		t.Errorf("units = %v", got)
	}
	if got := e.sys.Groups(); !slices.Equal(got, []string{"video"}) {
		t.Errorf("groups = %v", got)
	}

	must(t, e.run("off", "-y", "b"))
	if pkgs := e.sys.Packages(); !slices.Equal(pkgs, []string{"sudo"}) {
		t.Errorf("packages = %v", pkgs)
	}
	if units, groups := e.sys.Units(false), e.sys.Groups(); len(units)+len(groups) != 0 {
		t.Errorf("units %v, groups %v", units, groups)
	}
}

func TestRequiresConflictsAndCascade(t *testing.T) {
	e := newEnv(t)
	e.module("wl-base", "", map[string]string{"home/.wl": "x"})
	e.module("river-classic", `requires = ["wl-base"]`, map[string]string{"home/.river": "x"})
	e.module("wm", "requires = [\"wl-base\"]\nconflicts = [\"river-classic\"]", nil)

	must(t, e.run("on", "-y", "river-classic"))
	must(t, e.run("on", "-y", "wm")) // swaps river-classic out
	if got := e.hostModules(); !slices.Equal(got, []string{"wm"}) || e.read("home/u/.river") != "<missing>" {
		t.Fatalf("on wm must swap river-classic out: %v", got)
	}
	must(t, e.run("on", "-y", "river-classic"))

	if err := e.run("off", "-y", "wl-base"); err == nil || !strings.Contains(err.Error(), "use -f") {
		t.Fatalf("off of a requirement must be refused without -f: %v", err)
	}
	must(t, e.run("off", "-f", "-y", "wl-base"))
	if got := e.hostModules(); len(got) != 0 {
		t.Fatalf("cascade left %v", got)
	}
	if e.read("home/u/.river") != "<missing>" || e.read("home/u/.wl") != "<missing>" {
		t.Error("cascade left files behind")
	}
	if err := e.run("off", "-y", "wm"); err == nil || !strings.Contains(err.Error(), "not on") {
		t.Fatalf("off of a module that is off: %v", err)
	}
}

func TestHomeOnlyModuleNeedsNoSudo(t *testing.T) {
	e := newEnv(t)
	e.module("shell", "", map[string]string{"home/.bashrc": "alias ll='ls -l'"})
	must(t, e.run("on", "-y", "shell"))
	must(t, e.run("off", "-y", "shell"))
	if e.sudos != 0 {
		t.Errorf("sudo ran %d times for a module with only home files", e.sudos)
	}
}

func TestPlanAndDryRunChangeNothing(t *testing.T) {
	e := newEnv(t)
	e.wlBase()
	before := e.snapshot()
	must(t, e.run("plan", "wl-base"))
	if !strings.Contains(e.out.String(), "install packages for base: base-tools") {
		t.Errorf("plan output:\n%s", e.out.String())
	}
	must(t, e.run("on", "-n", "wl-base"))
	assertSame(t, before, e.snapshot())
	if e.hostModules() != nil || len(e.sys.Packages()) != 0 || e.sudos != 0 {
		t.Error("plan or -n changed something")
	}
	if err := e.run("apply", "-y"); err == nil || !strings.Contains(err.Error(), "no host file") {
		t.Fatalf("apply without a host file must refuse, got %v", err)
	}
}

func TestConfirmationCanCancel(t *testing.T) {
	e := newEnv(t)
	e.wlBase()
	err := e.app("n\n").run([]string{"on", "wl-base"})
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("got %v", err)
	}
	if e.hostModules() != nil || len(e.sys.Packages()) != 0 {
		t.Error("cancel changed something")
	}
}

// exec-system refuses when not run through sudo and on a plan
// hash mismatch.
func TestExecSystemRefuses(t *testing.T) {
	e := newEnv(t)
	e.wlBase()
	a := e.app("")
	if err := a.run(append([]string{"exec-system"}, rootProbeArgs(plan.Packages)...)); err == nil || !strings.Contains(err.Error(), "through sudo") {
		t.Fatalf("not root: %v", err)
	}

	a.euid = 0
	if err := a.run(append([]string{"exec-system"}, rootProbeArgs(plan.Packages)...)); err == nil || !strings.Contains(err.Error(), "through sudo") {
		t.Fatalf("root without SUDO_USER: %v", err)
	}

	err := a.sudo(rootArgs("stage", strconv.Itoa(int(plan.Packages)), strings.Repeat("0", 64), e.home,
		filepath.Join(e.home, ".config/arcus"), filepath.Join(e.home, ".cache/arcus"), filepath.Join(e.home, ".local/state/arcus"),
		"false", "false", "false", "local=", "rebuild=", "shown=", "base", "wl-base"))
	if err == nil || !strings.Contains(err.Error(), "changed since the plan was shown") {
		t.Fatalf("hash mismatch: %v", err)
	}
	if len(e.sys.Packages()) != 0 {
		t.Error("a refused exec-system installed packages")
	}

	if err := e.app("").run([]string{"exec-system"}); err == nil {
		t.Fatal("exec-system must refuse without sudo")
	}
}

func TestSubcommandHelp(t *testing.T) {
	e := newEnv(t)
	for _, args := range [][]string{
		{"apply", "-h"}, {"on", "module", "--help"}, {"off", "--help"}, {"status", "--help"},
		{"update", "-h"}, {"history", "-h"}, {"doctor", "-h"},
	} {
		must(t, e.run(args...))
		out := e.out.String()
		if !strings.Contains(out, "Usage of arcus "+args[0]+":") || strings.Contains(out, "help requested") {
			t.Errorf("%v: %s", args, out)
		}
		if args[0] == "apply" && !strings.Contains(out, "  --safe-dot-rev") {
			t.Errorf("apply help lacks --safe-dot-rev:\n%s", out)
		}
	}
}

func TestRefusesToRunAsRoot(t *testing.T) {
	e := newEnv(t)
	a := e.app("")
	a.euid = 0
	if err := a.run([]string{"ls"}); err == nil || !strings.Contains(err.Error(), "as root") {
		t.Fatalf("got %v", err)
	}
}

// Ctrl-C during a package transaction lets the package manager finish,
// records what it installed, and stops before the next stage.
func TestInterruptLetsPackageManagerFinish(t *testing.T) {
	e := newEnv(t)
	e.wlBase()
	e.sys.Slow("0.3")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.ctx = ctx
	// Interrupt once the transaction is under way, however slow the machine.
	go func() {
		for deadline := time.Now().Add(10 * time.Second); !e.sys.Started() && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()

	err := e.run("on", "-y", "wl-base")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if !e.sys.Done() {
		t.Fatal("the package transaction was killed instead of finishing")
	}
	if got := e.state(true).Owned[state.Pacman]["wl-base"]; !slices.Contains(got, "foot") {
		t.Errorf("installed packages not recorded: %v", got)
	}
	if e.read("etc/wl-base.conf") != "<missing>" || e.hostModules() != nil {
		t.Error("stages after the interrupt must not run, and the host file stays unchanged")
	}

	// A later apply of the same change converges.
	e.sys.SetPackages(e.sys.Packages()...)
	must(t, os.Remove(filepath.Join(e.sys.Dir, "slow")))
	e.ctx = context.Background()
	must(t, e.run("on", "-y", "wl-base"))
	must(t, e.run("off", "-y", "wl-base"))
	if got := e.sys.Packages(); len(got) != 0 {
		t.Errorf("packages left after off: %v", got)
	}
}

func TestEditedSystemFileBlocksTeardown(t *testing.T) {
	e := newEnv(t)
	e.module("p", "", map[string]string{"system/etc/p.conf": "AAAA"})
	must(t, e.run("on", "-y", "p"))
	must(t, os.WriteFile(filepath.Join(e.root, "etc/p.conf"), []byte("BBBB"), 0o644))

	if err := e.run("off", "-y", "p"); err == nil || !strings.Contains(err.Error(), "foreign") {
		t.Fatalf("want a foreign-modification error, got %v", err)
	}
	if e.read("etc/p.conf") != "BBBB" || !slices.Equal(e.hostModules(), []string{"p"}) {
		t.Fatal("a refused off must change nothing")
	}
	must(t, e.run("off", "-f", "-y", "p"))
	if e.read("etc/.arcus/p.conf/foreign") != "BBBB" || e.read("etc/p.conf") != "<missing>" {
		t.Errorf("forced off: conf=%q aside=%q", e.read("etc/p.conf"), e.read("etc/.arcus/p.conf/foreign"))
	}
}

func TestDoctor(t *testing.T) {
	e := newEnv(t)
	e.wlBase()
	must(t, e.run("on", "-y", "wl-base"))
	must(t, e.run("doctor"))
	if !strings.Contains(e.out.String(), "No problems found.") {
		t.Fatalf("doctor on a clean system:\n%s", e.out.String())
	}

	// An interrupted turn-on of the home layer, a package removed by hand,
	// and a host file that no longer matches.
	e.module("orphan", "", map[string]string{"home/.orphan": "x"})
	dirs := map[string]string{"orphan": filepath.Join(e.home, ".config", "arcus", "modules", "orphan")}
	must(t, layer.NewHome(e.home, filepath.Join(e.home, ".local", "state", "arcus"), dirs).Activate(context.Background(), "orphan", nil))
	e.sys.SetPackages(slices.DeleteFunc(e.sys.Packages(), func(p string) bool { return p == "wmenu" })...)

	err := e.run("doctor")
	out := e.out.String()
	if err == nil || !strings.Contains(out, "orphan has a activating ledger") && !strings.Contains(out, "orphan has a active ledger") {
		t.Fatalf("doctor missed the orphan ledger (%v):\n%s", err, out)
	}
	for _, want := range []string{"removed outside arcus): wmenu", "'arcus plan' shows"} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor output lacks %q:\n%s", want, out)
		}
	}

	_ = e.run("doctor", "-fix")
	if e.read("home/u/.orphan") != "<missing>" {
		t.Error("doctor --fix did not roll back the orphan layer")
	}
	if got := e.state(true).Owned[state.Pacman]["wl-base"]; slices.Contains(got, "wmenu") {
		t.Errorf("doctor --fix kept the record of a removed package: %v", got)
	}
	must(t, e.run("apply", "-y"))
	must(t, e.run("doctor"))
}

// doctor reports what no module declares and a stale machine module, and
// -fix leaves them alone.
func TestDoctorMachine(t *testing.T) {
	e := newEnv(t)
	e.wlBase()
	must(t, os.WriteFile(filepath.Join(e.home, ".config/arcus/config.toml"), []byte(`aur_helper = "aurlock"`+"\n"), 0o644))
	e.module("net", "[units]\nsystem = [\"nm.service\"]\n", nil)
	e.module("split", "[packages]\naur = [\"split-a\"]\n", nil) // off: approvals count every module
	for path, content := range map[string]string{
		"proc/cpuinfo":                          "vendor_id\t: GenuineIntel\n",
		"proc/self/mounts":                      "/dev/sda2 / ext4 rw 0 0\n/dev/sda1 /boot vfat rw 0 0\n",
		"usr/lib/systemd/system/nm.service":     "[Install]\nWantedBy=multi-user.target\nAlso=nm-dispatcher.service\n",
		"home/u/.config/aurlock/approved":       "# pkgbase  commit  version  maintainer  approved  network\nwlr-randr-git c 1 m d offline\nsplit c 1 m d offline\nstray c 1 m d offline\n",
		"home/u/.local/state/aurlock/installed": "# pkgname  pkgbase  commit  version  installed\nsplit-a split c 1 d\n",
	} {
		must(t, os.MkdirAll(filepath.Join(e.root, filepath.Dir(path)), 0o755))
		must(t, os.WriteFile(filepath.Join(e.root, path), []byte(content), 0o644))
	}
	must(t, os.MkdirAll(filepath.Join(e.root, "sys/firmware/efi"), 0o755))
	e.sys.SetPackages("linux", "linux-firmware", "grub", "efibootmgr")
	must(t, e.run("machine", "-y"))
	must(t, e.run("on", "-y", "wl-base"))
	must(t, e.run("on", "-y", "net"))
	// systemctl enable would do this through Also=.
	e.sys.SetUnits(false, append(e.sys.Units(false), "nm-dispatcher.service")...)
	if err := e.run("doctor"); err == nil || !strings.Contains(e.out.String(), "aurlock approvals no module lists: stray\n") {
		t.Fatalf("doctor with one stray approval (%v):\n%s", err, e.out.String())
	}
	if out := e.out.String(); strings.Count(out, "✗") != 1 {
		t.Errorf("doctor found more than the stray approval:\n%s", out)
	}

	// Global user package links in /etc/systemd/user are ignored; user links
	// in ~/.config/systemd/user are reported. System units are reported
	// regardless of vendor preset, including template instances.
	globalUserWants := filepath.Join(e.root, "etc/systemd/user/sockets.target.wants")
	must(t, os.MkdirAll(globalUserWants, 0o755))
	must(t, os.MkdirAll(filepath.Join(e.root, "usr/lib/systemd/user"), 0o755))
	must(t, os.WriteFile(filepath.Join(e.root, "usr/lib/systemd/user/pipewire.socket"), []byte("[Unit]\n"), 0o644))
	must(t, os.Symlink("/usr/lib/systemd/user/pipewire.socket", filepath.Join(globalUserWants, "pipewire.socket")))

	e.sys.SetUnits(false, append(e.sys.Units(false), "sshd.service", "getty@tty1.service", "wg-quick@wg0.service")...)
	e.sys.SetUnits(true, append(e.sys.Units(true), "syncthing.service")...)
	me, err := user.Current()
	must(t, err)
	e.sys.SetGroups(append(e.sys.Groups(), me.Username, "wheel", "users", "input", "audio")...)
	must(t, os.WriteFile(filepath.Join(e.root, "proc/cpuinfo"), []byte("vendor_id\t: AuthenticAMD\n"), 0o644))
	for _, args := range [][]string{{"doctor"}, {"doctor", "-fix"}} {
		err := e.run(args...)
		out := e.out.String()
		if err == nil {
			t.Errorf("%v found no problems:\n%s", args, out)
		}
		for _, want := range []string{
			"the machine module is out of date: run 'arcus machine'",
			"system units enabled that no module lists: getty@tty1.service sshd.service wg-quick@wg0.service\n",
			"user units enabled that no module lists: syncthing.service\n",
			"groups no module lists: audio input\n",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("%v lacks %q:\n%s", args, want, out)
			}
		}
		if strings.Contains(out, "pipewire.socket") {
			t.Errorf("%v must ignore global /etc/systemd/user links:\n%s", args, out)
		}
	}
	contains(t, e.sys.Units(false), "sshd.service")
	contains(t, e.sys.Groups(), "input")
	if e.read("etc/arcus/modules/machine/module.toml") == "<missing>" || strings.Contains(e.read("etc/arcus/modules/machine/module.toml"), "amd-ucode") {
		t.Error("doctor --fix rewrote the machine module")
	}
}

// Template instances are adopted, enabled and disabled individually: listing
// one instance never hides a sibling in doctor, turning its module off leaves
// the sibling enabled, and stock getty@tty1.service with autovt@.service stays
// clean. Legacy bare-template state records are dropped without calling
// systemctl disable on the template.
func TestTemplateInstancesAndLegacyRecords(t *testing.T) {
	e := newEnv(t)
	e.unitFile("getty@.service", "[Install]\nAlias=autovt@.service\nWantedBy=getty.target\nDefaultInstance=tty1\n")
	e.unitFile("wg-quick@.service", "[Install]\nWantedBy=multi-user.target\n")
	// Two hand-enabled WireGuard instances, then stock Arch getty layout
	// (getty@tty1.service in getty.target.wants + top-level autovt@.service).
	e.sys.SetUnits(false, "wg-quick@wg0.service", "wg-quick@wg1.service")
	etcSys := filepath.Join(e.root, "etc/systemd/system")
	must(t, os.MkdirAll(filepath.Join(etcSys, "getty.target.wants"), 0o755))
	must(t, os.Symlink("/usr/lib/systemd/system/getty@.service", filepath.Join(etcSys, "getty.target.wants/getty@tty1.service")))
	must(t, os.Symlink("/usr/lib/systemd/system/getty@.service", filepath.Join(etcSys, "autovt@.service")))

	e.module("base", "[units]\nsystem = [\"getty@tty1.service\"]\n", nil)
	e.module("vpn", "[units]\nsystem = [\"wg-quick@wg0.service\"]\n", nil)
	must(t, e.run("on", "-y", "base"))
	must(t, e.run("on", "-y", "vpn"))

	// Plan is empty (adopted cleanly), and doctor reports only the sibling wg1.
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Fatalf("plan after adopt:\n%s", e.out.String())
	}
	err := e.run("doctor")
	if err == nil || !strings.Contains(e.out.String(), "system units enabled that no module lists: wg-quick@wg1.service\n") {
		t.Fatalf("doctor must report sibling wg1 only (%v):\n%s", err, e.out.String())
	}
	if strings.Contains(e.out.String(), "getty@") || strings.Contains(e.out.String(), "wg-quick@wg0") {
		t.Errorf("doctor reported listed units:\n%s", e.out.String())
	}

	// Turning vpn off disables wg0 and leaves wg1 and getty@tty1 intact.
	must(t, e.run("off", "-y", "vpn"))
	contains(t, e.sys.Units(false), "getty@tty1.service", "wg-quick@wg1.service")
	lacks(t, e.sys.Units(false), "wg-quick@wg0.service")

	// Legacy bare-template record in system state reads as absent and is
	// dropped by doctor --fix without ever calling systemctl disable on it.
	st := e.state(true)
	st.Own(state.SystemUnits, "legacy", []string{"wg-quick@.service"})
	must(t, st.Save(filepath.Join(e.root, "var/lib/arcus/state.json")))
	before := len(e.sys.Log())
	_ = e.run("doctor", "-fix")
	for _, call := range e.sys.Log()[before:] {
		if strings.Contains(call, "disable") && strings.Contains(call, "wg-quick@.service") {
			t.Fatalf("doctor --fix disabled legacy bare template: %s", call)
		}
	}
	if got := e.state(true).Owned[state.SystemUnits]["legacy"]; len(got) != 0 {
		t.Errorf("legacy bare template still owned: %v", got)
	}
	contains(t, e.sys.Units(false), "wg-quick@wg1.service")
}

// Upgrading a module that previously adopted a user unit through /etc/systemd/user
// re-enables it once in ~/.config/systemd/user without duplicating ownership,
// and turning the module off removes only the user link while leaving the global
// package link alone.
func TestUserUnitGlobalScopeUpgradeAndHomeDeployedUnit(t *testing.T) {
	e := newEnv(t)
	globalDir := filepath.Join(e.root, "etc/systemd/user/sockets.target.wants")
	must(t, os.MkdirAll(globalDir, 0o755))
	must(t, os.MkdirAll(filepath.Join(e.root, "usr/lib/systemd/user"), 0o755))
	must(t, os.WriteFile(filepath.Join(e.root, "usr/lib/systemd/user/gnome-keyring-daemon.socket"), []byte("[Install]\nWantedBy=sockets.target\n"), 0o644))
	globalLink := filepath.Join(globalDir, "gnome-keyring-daemon.socket")
	must(t, os.Symlink("/usr/lib/systemd/user/gnome-keyring-daemon.socket", globalLink))

	e.module("keyring", "[units]\nuser = [\"gnome-keyring-daemon.socket\"]\nnow = true\n", nil)
	must(t, os.WriteFile(e.hostPath(), []byte("modules = [\"keyring\"]\n"), 0o644))
	// Simulate pre-0.13.0 ownership recorded from the global /etc/systemd/user link.
	st := &state.State{Version: state.Version, Modules: []string{}}
	st.Own(state.UserUnits, "keyring", []string{"gnome-keyring-daemon.socket"})
	must(t, os.MkdirAll(filepath.Join(e.home, ".local/state/arcus"), 0o755))
	must(t, st.Save(filepath.Join(e.home, ".local/state/arcus/state.json")))

	// doctor sees it as absent from ~/.config/systemd/user; apply enables it there.
	if err := e.run("doctor"); err == nil || !strings.Contains(e.out.String(), "user-units recorded as added by arcus are gone") {
		t.Fatalf("doctor before apply (%v):\n%s", err, e.out.String())
	}
	must(t, e.run("apply", "-y"))
	contains(t, e.sys.Units(true), "gnome-keyring-daemon.socket")
	if got := e.state(false).Owned[state.UserUnits]["keyring"]; !slices.Equal(got, []string{"gnome-keyring-daemon.socket"}) {
		t.Errorf("owned = %v, want single entry", got)
	}
	must(t, e.run("doctor"))

	// off removes the user link and leaves the global package link untouched.
	must(t, e.run("off", "-y", "keyring"))
	lacks(t, e.sys.Units(true), "gnome-keyring-daemon.socket")
	if _, err := os.Lstat(globalLink); err != nil {
		t.Fatalf("off removed global /etc/systemd/user link: %v", err)
	}

	// Home/-deployed user units in .config/systemd/user and .local/share/systemd/user
	// are copied (while drop-ins stay linked), show diffs on edit, and round-trip cleanly.
	e.module("custom", "[units]\nuser = [\"custom.service\", \"data-custom.service\"]\n", map[string]string{
		"home/.config/systemd/user/custom.service":                 "[Install]\nWantedBy=default.target\n",
		"home/.config/systemd/user/custom.service.d/override.conf": "[Service]\nEnvironment=A=1\n",
		"home/.local/share/systemd/user/data-custom.service":       "[Install]\nWantedBy=default.target\n",
	})
	must(t, e.run("on", "-y", "custom"))
	contains(t, e.sys.Units(true), "custom.service")
	contains(t, e.sys.Units(true), "data-custom.service")
	cfgUnit := filepath.Join(e.home, ".config/systemd/user/custom.service")
	dataUnit := filepath.Join(e.home, ".local/share/systemd/user/data-custom.service")
	dropIn := filepath.Join(e.home, ".config/systemd/user/custom.service.d/override.conf")
	for _, p := range []string{cfgUnit, dataUnit} {
		fi, err := os.Lstat(p)
		must(t, err)
		if !fi.Mode().IsRegular() {
			t.Errorf("%s mode = %v, want regular file copy", p, fi.Mode())
		}
	}
	if fi, err := os.Lstat(dropIn); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("drop-in %s: fi=%v err=%v, want symlink", dropIn, fi, err)
	}
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Fatalf("plan after home-unit on:\n%s", e.out.String())
	}
	must(t, e.run("doctor"))

	// Editing a copied user unit shows a line diff in plan and updates on apply.
	modUnit := filepath.Join(e.home, ".config/arcus/modules/custom/home/.config/systemd/user/custom.service")
	must(t, os.WriteFile(modUnit, []byte("[Unit]\nDescription=updated\n[Install]\nWantedBy=default.target\n"), 0o644))
	must(t, e.run("plan"))
	if out := e.out.String(); !strings.Contains(out, "~ "+cfgUnit) || !strings.Contains(out, "+ Description=updated") {
		t.Fatalf("plan after editing user unit missing diff:\n%s", out)
	}
	must(t, e.run("apply", "-y"))
	if got, err := os.ReadFile(cfgUnit); err != nil || !strings.Contains(string(got), "Description=updated") {
		t.Fatalf("copied user unit after apply = %q, %v", got, err)
	}

	must(t, e.run("off", "-y", "custom"))
	lacks(t, e.sys.Units(true), "custom.service")
	lacks(t, e.sys.Units(true), "data-custom.service")
	for _, p := range []string{cfgUnit, dataUnit} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("home-unit copy left after off (%s): %v", p, err)
		}
	}
}

func TestNewMvRm(t *testing.T) {
	e := newEnv(t)
	must(t, e.run("new", "mine"))
	dir := filepath.Join(e.home, ".config", "arcus", "modules", "mine")
	if _, err := os.Stat(filepath.Join(dir, "module.toml")); err != nil {
		t.Fatal(err)
	}
	if err := e.run("new", "mine"); err == nil {
		t.Fatal("new over an existing module must fail")
	}
	must(t, os.MkdirAll(filepath.Join(dir, "home"), 0o755))
	must(t, os.WriteFile(filepath.Join(dir, "home/.minerc"), []byte("x"), 0o644))
	must(t, os.MkdirAll(filepath.Join(dir, "system/etc"), 0o755))
	must(t, os.WriteFile(filepath.Join(dir, "system/etc/mine.conf"), []byte("x"), 0o644))
	e.module("user-of-mine", `requires = ["mine"]`, nil)

	must(t, e.run("on", "-y", "mine"))
	if err := e.run("mv", "mine", "ours"); err == nil || !strings.Contains(err.Error(), "user-of-mine") {
		t.Fatalf("mv must refuse while other modules refer to it: %v", err)
	}
	must(t, os.RemoveAll(filepath.Join(e.home, ".config", "arcus", "modules", "user-of-mine")))

	must(t, e.run("mv", "mine", "ours"))
	if got := e.hostModules(); !slices.Equal(got, []string{"ours"}) {
		t.Errorf("host file = %v", got)
	}
	target, err := os.Readlink(filepath.Join(e.home, ".minerc"))
	if err != nil || !strings.Contains(target, "/modules/ours/") {
		t.Errorf("home link not moved: %q, %v", target, err)
	}
	for _, system := range []bool{false, true} {
		if st := e.state(system); !slices.Equal(st.Modules, []string{"ours"}) {
			t.Errorf("state not renamed: %+v", st)
		}
	}
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Errorf("plan after mv:\n%s", e.out.String())
	}

	if err := e.run("rm", "-y", "ours"); err == nil || !strings.Contains(err.Error(), "turn it off first") {
		t.Fatalf("rm of a module that is on: %v", err)
	}
	must(t, e.run("off", "-y", "ours"))
	must(t, e.run("rm", "-y", "ours"))
	if _, err := os.Stat(filepath.Join(e.home, ".config", "arcus", "modules", "ours")); !errors.Is(err, iofs.ErrNotExist) {
		t.Error("rm left the module directory")
	}
}

func TestLs(t *testing.T) {
	e := newEnv(t)
	e.module("base", "", nil)
	e.module("wl-base", "category = \"desktop\"\nrequires = [\"base\"]", map[string]string{"home/.x": "x"})
	must(t, e.run("on", "-y", "wl-base"))

	must(t, e.run("ls"))
	lines := strings.Split(strings.TrimSpace(e.out.String()), "\n")
	want := [][]string{
		{"CATEGORY", "MODULE", "STATUS", "RANK", "VIA", "FILES", "REQUIRES"},
		{"desktop", "wl-base", "on", "2", "host", "home", "base"},
		{"-", "base", "on", "1", "requires", "-", "-"},
	}
	if len(lines) != len(want) {
		t.Fatalf("ls:\n%s", e.out.String())
	}
	for i, fields := range want {
		if got := strings.Fields(lines[i]); !slices.Equal(got, fields) {
			t.Errorf("line %d = %v, want %v", i, got, fields)
		}
	}
}

func TestPlanShowsReplacedFilesAndRestoresThem(t *testing.T) {
	e := newEnv(t)
	must(t, os.WriteFile(filepath.Join(e.home, ".bashrc"), []byte("old"), 0o644))
	e.module("shell", "", map[string]string{"home/.bashrc": "new"})

	must(t, e.run("plan", "shell"))
	if want := "! " + filepath.Join(e.home, ".bashrc") + " (kept as .arcus/.bashrc/orig)"; !strings.Contains(e.out.String(), want) {
		t.Fatalf("plan lacks %q:\n%s", want, e.out.String())
	}
	must(t, e.run("on", "-y", "shell"))
	if e.read("home/u/.bashrc") != "new" || e.read("home/u/.arcus/.bashrc/orig") != "old" {
		t.Fatal("on did not replace and keep the original")
	}
	must(t, e.run("off", "-y", "shell"))
	if e.read("home/u/.bashrc") != "old" || e.read("home/u/.arcus/.bashrc/orig") != "<missing>" {
		t.Fatal("off did not restore the original")
	}
	if _, err := os.Lstat(filepath.Join(e.home, ".arcus")); !os.IsNotExist(err) {
		t.Fatalf("off left empty .arcus behind: %v", err)
	}
}

func (e *env) profileFile(name, content string) {
	e.t.Helper()
	dir := filepath.Join(e.home, ".config", "arcus", "profiles")
	must(e.t, os.MkdirAll(dir, 0o755))
	must(e.t, os.WriteFile(filepath.Join(dir, name+".toml"), []byte(content), 0o644))
}

func (e *env) hostFile() *host.File {
	e.t.Helper()
	f, err := host.Load(e.hostPath())
	must(e.t, err)
	return f
}

// Profiles group modules; the host file lists profiles plus its own modules.
func TestProfiles(t *testing.T) {
	e := newEnv(t)
	e.module("shell", "", map[string]string{"home/.bashrc": "shell"})
	e.module("nvim", "", map[string]string{"home/.config/nvim/init.lua": "nvim"})
	e.module("laptop", "", map[string]string{"home/.local/bin/battery_monitor": "laptop"})
	e.profileFile("main", "# every machine\nmodules = [\"shell\", \"nvim\"]\n")

	must(t, e.run("on", "-y", "main"))
	must(t, e.run("on", "-y", "laptop"))
	if f := e.hostFile(); !slices.Equal(f.Profiles, []string{"main"}) || !slices.Equal(f.Modules, []string{"laptop"}) {
		t.Fatalf("host file = %+v", f)
	}
	for rel, want := range map[string]string{".bashrc": "shell", ".config/nvim/init.lua": "nvim", ".local/bin/battery_monitor": "laptop"} {
		if got := e.read("home/u/" + rel); got != want {
			t.Errorf("%s = %q", rel, got)
		}
	}

	must(t, e.run("ls"))
	for _, want := range []string{"main     on      shell,nvim", "nvim on 2 main", "laptop on 3 host"} {
		if !strings.Contains(strings.Join(strings.Fields(e.out.String()), " "), strings.Join(strings.Fields(want), " ")) {
			t.Errorf("ls lacks %q:\n%s", want, e.out.String())
		}
	}

	if err := e.run("off", "-y", "nvim"); err == nil || !strings.Contains(err.Error(), `comes from profile "main"`) {
		t.Fatalf("off of a module from a profile: %v", err)
	}
	if err := e.run("rm", "-y", "nvim"); err == nil || !strings.Contains(err.Error(), "profile main") {
		t.Fatalf("rm of a module a profile lists: %v", err)
	}

	must(t, e.run("off", "-y", "main"))
	if e.read("home/u/.bashrc") != "<missing>" || e.read("home/u/.local/bin/battery_monitor") != "laptop" {
		t.Error("off main must remove its modules and keep the host's own")
	}
	if f := e.hostFile(); len(f.Profiles) != 0 || !slices.Equal(f.Modules, []string{"laptop"}) {
		t.Fatalf("host file = %+v", f)
	}

	e.profileFile("shell", "modules = []")
	if err := e.run("ls"); err == nil || !strings.Contains(err.Error(), "both a module") {
		t.Fatalf("name clash: %v", err)
	}
}

func (e *env) count(prefix string) int {
	n := 0
	for _, line := range e.sys.Log() {
		if strings.HasPrefix(line, prefix) {
			n++
		}
	}
	return n
}

// Packages taken over that were installed as dependencies become
// explicitly installed, pacman and AUR alike, so clean has nothing left to
// mark. Released, they still stay as dependencies when something needs them.
func TestAdoptMarksExplicit(t *testing.T) {
	e := newEnv(t)
	e.sys.SetPackages("foot", "wmenu", "applet", "steam")
	e.sys.SetDeps("foot", "applet")
	e.sys.SetRequires("steam foot")
	e.module("m", "[packages]\npacman = [\"foot\", \"wmenu\"]\naur = [\"applet\"]\n", nil)

	must(t, e.run("plan", "m"))
	for _, want := range []string{
		"root  mark the packages to take over as explicitly installed: applet foot\n",
		"root  take over packages for m (already there): foot wmenu",
		"user  take over AUR packages for m (already there): applet",
	} {
		if !strings.Contains(e.out.String(), want) {
			t.Errorf("plan lacks %q:\n%s", want, e.out.String())
		}
	}

	must(t, e.run("on", "-y", "m"))
	if got := e.sys.Deps(); len(got) != 0 {
		t.Errorf("deps = %v", got)
	}
	if e.count("pacman -D --asexplicit -- applet foot") != 1 || e.count("pacman -D") != 1 {
		t.Errorf("log:\n%s", strings.Join(e.sys.Log(), "\n"))
	}
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Errorf("plan after on:\n%s", e.out.String())
	}
	must(t, e.run("clean", "-n"))
	if strings.Contains(e.out.String(), "mark as") {
		t.Errorf("clean still marks:\n%s", e.out.String())
	}

	must(t, e.run("off", "-y", "m"))
	contains(t, e.sys.Packages(), "foot", "steam")
	lacks(t, e.sys.Packages(), "wmenu", "applet")
	contains(t, e.sys.Deps(), "foot")
}

// When clean would only mark packages a module lists, doctor shows no
// bullet, so it shows no hint either.
func TestDoctorNoHintForMarksOnly(t *testing.T) {
	e := newEnv(t)
	e.sys.SetPackages("foot")
	e.module("m", "[packages]\npacman = [\"foot\"]\n", nil)
	must(t, e.run("on", "-y", "m"))
	e.sys.SetDeps("foot") // marked a dependency again since

	must(t, e.run("clean", "-n"))
	if !strings.Contains(e.out.String(), "mark as explicitly installed (a module lists them or they are protected): foot") {
		t.Fatalf("clean -n:\n%s", e.out.String())
	}
	must(t, e.run("doctor"))
	if out := e.out.String(); strings.Contains(out, "→") || !strings.Contains(out, "No problems found.") {
		t.Errorf("doctor:\n%s", out)
	}
}

// The root process reads the user half's state where the user's arcus
// keeps it, also under XDG_STATE_HOME: otherwise it would take an AUR
// package arcus already records for one being taken over, and refuse the
// confirmed steps.
func TestAdoptReadsTheUserStateDir(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_STATE_HOME", filepath.Join(e.root, "state"))
	e.module("a", "[packages]\naur = [\"applet\"]\n", nil)
	e.module("b", "[packages]\npacman = [\"foot\"]\n", nil)
	must(t, e.run("on", "-y", "a"))
	e.sys.SetPackages(append(e.sys.Packages(), "foot")...)
	e.sys.SetDeps("applet", "foot") // applet: recorded for a, so not taken over

	must(t, e.run("on", "-y", "b"))
	if e.count("pacman -D --asexplicit -- foot") != 1 {
		t.Errorf("log:\n%s", strings.Join(e.sys.Log(), "\n"))
	}
	contains(t, e.sys.Deps(), "applet")
}

// Own builds come from a recipe in the module, are built as the user,
// installed with pacman -U, and rebuilt only when the recipe changes or a
// rebuild is asked for.
func TestOwnBuilds(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	dir := e.module("wl-base", "[packages]\nlocal = [\"waylock-arcus\"]\n", map[string]string{
		"pkg/waylock-arcus/PKGBUILD":           "pkgname=waylock-arcus\npkgver=1.6.0\npkgrel=1\n",
		"pkg/waylock-arcus/bordercolors.patch": "v1",
	})
	recipe := filepath.Join(dir, "pkg", "waylock-arcus")

	must(t, e.run("plan", "wl-base"))
	for _, want := range []string{"user  build waylock-arcus from wl-base/pkg/waylock-arcus", "root  install own build for wl-base: waylock-arcus"} {
		if !strings.Contains(e.out.String(), want) {
			t.Fatalf("plan lacks %q:\n%s", want, e.out.String())
		}
	}

	must(t, e.run("on", "-y", "wl-base"))
	contains(t, e.sys.Packages(), "waylock-arcus")
	if e.count("makepkg") != 1 || e.count("pacman -U") != 1 {
		t.Fatalf("log:\n%s", strings.Join(e.sys.Log(), "\n"))
	}
	st := e.state(true)
	if st.Built["waylock-arcus"] == "" || !slices.Contains(st.Owned[state.Local]["wl-base"], "waylock-arcus") {
		t.Fatalf("state = %+v", st)
	}
	if entries, _ := os.ReadDir(recipe); len(entries) != 2 {
		t.Errorf("the build wrote into the recipe directory: %v", entries)
	}

	must(t, e.run("apply", "-y"))
	if e.count("makepkg") != 1 {
		t.Error("an unchanged recipe was rebuilt")
	}

	must(t, os.WriteFile(filepath.Join(recipe, "bordercolors.patch"), []byte("v2"), 0o644))
	must(t, e.run("apply", "-y"))
	if e.count("makepkg") != 2 || e.count("pacman -U") != 2 {
		t.Error("a changed recipe was not rebuilt and reinstalled")
	}

	must(t, e.run("rebuild", "-y", "waylock-arcus"))
	if e.count("makepkg") != 3 || e.count("pacman -U") != 3 {
		t.Error("rebuild did not build and reinstall")
	}
	e.sys.SetDeps("waylock-arcus")
	must(t, e.run("rebuild", "-y", "waylock-arcus"))
	lacks(t, e.sys.Deps(), "waylock-arcus") // reinstalled as explicitly installed
	if err := e.run("rebuild", "-y", "dwm-arcus"); err == nil || !strings.Contains(err.Error(), "not an own build") {
		t.Fatalf("rebuild of an unknown build: %v", err)
	}

	must(t, e.run("off", "-y", "wl-base"))
	lacks(t, e.sys.Packages(), "waylock-arcus")
	if st := e.state(true); len(st.Built) != 0 || len(st.Owned) != 0 {
		t.Fatalf("state after off = %+v", st)
	}
}

// Repository packages come before the build, so they stay, recorded; the
// failed build installs nothing and leaves the host file alone.
func TestFailedBuildInstallsNoOwnBuild(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	e.module("x11", "[packages]\npacman = [\"libx11\"]\nlocal = [\"dwm-arcus\"]\n", map[string]string{
		"pkg/dwm-arcus/PKGBUILD": "pkgname=dwm-arcus\npkgver=6.8\npkgrel=1\n",
	})
	e.sys.Fail("makepkg")
	if err := e.run("on", "-y", "x11"); err == nil || !strings.Contains(err.Error(), "building dwm-arcus") {
		t.Fatalf("got %v", err)
	}
	if !slices.Equal(e.sys.Packages(), []string{"libx11"}) || e.hostModules() != nil {
		t.Errorf("packages %v: a failed build must install no own build and leave the host file alone", e.sys.Packages())
	}
	if got := e.state(true).Owned[state.Pacman]["x11"]; !slices.Equal(got, []string{"libx11"}) {
		t.Errorf("libx11 not recorded: %v", got)
	}
}

// Installed packages that the packages to install conflict with are shown
// in the plan and removed right before the install that replaces them: the
// repository ones before the build, which then finds its dependencies.
func TestConflictingPackagesAreReplaced(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	e.module("stream", "[packages]\npacman = [\"river\"]\nlocal = [\"waylock-arcus\"]\n", map[string]string{
		"pkg/waylock-arcus/PKGBUILD": "pkgname=waylock-arcus\npkgver=1.6.0\npkgrel=1\n",
	})
	e.sys.SetPackages("river-classic", "waylock")
	e.sys.SetMeta("river conflicts river-classic", "waylock-arcus provides waylock", "waylock-arcus conflicts waylock")

	must(t, e.run("plan", "stream"))
	for _, want := range []string{
		"root  remove packages that conflict with what is installed next: river-classic\n        x river-classic: conflicts with river\nroot  install packages for stream: river",
		"root  remove packages that conflict with what is installed next: waylock\n        x waylock: conflicts with waylock-arcus\nroot  install own build for stream: waylock-arcus",
	} {
		if !strings.Contains(e.out.String(), want) {
			t.Fatalf("plan lacks %q:\n%s", want, e.out.String())
		}
	}

	must(t, e.run("on", "-y", "stream"))
	if got := e.sys.Packages(); !slices.Equal(got, []string{"river", "waylock-arcus"}) {
		t.Errorf("packages = %v", got)
	}
	var order []string
	for _, line := range e.sys.Log() {
		for _, call := range []string{"pacman -Rdd", "pacman -S ", "makepkg", "pacman -U"} {
			if strings.HasPrefix(line, call) {
				order = append(order, line)
			}
		}
	}
	if len(order) != 5 || order[0] != "pacman -Rdd --noconfirm -- river-classic" || !strings.HasPrefix(order[1], "pacman -S ") ||
		!strings.HasPrefix(order[2], "makepkg") || order[3] != "pacman -Rdd --noconfirm -- waylock" || !strings.HasPrefix(order[4], "pacman -U") {
		t.Errorf("calls:\n%s", strings.Join(order, "\n"))
	}
	st := e.state(true)
	if !slices.Equal(st.Owned[state.Pacman]["stream"], []string{"river"}) || !slices.Equal(st.Owned[state.Local]["stream"], []string{"waylock-arcus"}) {
		t.Errorf("owned = %v", st.Owned)
	}
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Errorf("not converged:\n%s", e.out.String())
	}
}

// Regrouping modules moves files between them: a module that is gone and a
// file dropped from a restacked one free their paths before the new module
// deploys there, so neither the plan nor apply keeps a backup. A path whose
// original file comes back when the old module goes off is still replaced.
func TestRegroupMovesFilesWithoutBackups(t *testing.T) {
	e := newEnv(t)
	must(t, os.WriteFile(filepath.Join(e.home, ".inputrc"), []byte("original"), 0o644))
	e.module("shell", "", map[string]string{"home/.bashrc": "bash", "home/.config/tmux/tmux.conf": "tmux"})
	e.module("nvim", "", map[string]string{"home/.config/nvim/init.lua": "nvim", "home/.inputrc": "nvim"})
	must(t, e.run("on", "-y", "shell"))
	must(t, e.run("on", "-y", "nvim"))

	modules := filepath.Join(e.home, ".config", "arcus", "modules")
	must(t, os.RemoveAll(filepath.Join(modules, "nvim")))
	must(t, os.Remove(filepath.Join(modules, "shell", "home/.config/tmux/tmux.conf")))
	e.module("dev", "", map[string]string{"home/.config/nvim/init.lua": "nvim", "home/.config/tmux/tmux.conf": "tmux", "home/.inputrc": "nvim"})
	must(t, os.WriteFile(e.hostPath(),
		[]byte("modules = [\n  \"shell\",\n  \"dev\",\n]\n"), 0o644))

	must(t, e.run("plan"))
	if out := e.out.String(); strings.Count(out, "kept as") != 1 || !strings.Contains(out, "kept as .arcus/.inputrc/orig") {
		t.Errorf("plan must keep a backup of .inputrc only:\n%s", out)
	}
	must(t, e.run("apply", "-y"))
	if e.read("home/u/.arcus/.inputrc/orig") != "original" {
		t.Error("the original .inputrc was not kept")
	}
	for rel, want := range map[string]string{".config/nvim/init.lua": "dev", ".config/tmux/tmux.conf": "dev", ".bashrc": "shell", ".inputrc": "dev"} {
		target, err := os.Readlink(filepath.Join(e.home, rel))
		if err != nil || !strings.Contains(target, "/modules/"+want+"/") {
			t.Errorf("%s -> %q (%v), want a link into %s", rel, target, err, want)
		}
	}
	for _, rel := range []string{".config/nvim/.arcus", ".config/tmux/.arcus"} {
		if _, err := os.Lstat(filepath.Join(e.home, rel)); err == nil {
			t.Errorf("backup dir %s left behind", rel)
		}
	}
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Errorf("plan after apply:\n%s", e.out.String())
	}
}

// The deployed stack follows the desired order: a module inserted in the
// middle goes in below the ones listed after it, and reordering the host
// file restacks.
func TestStackFollowsDesiredOrder(t *testing.T) {
	e := newEnv(t)
	for _, name := range []string{"a", "b", "c"} {
		e.module(name, "", map[string]string{"home/.rc": name})
	}
	hostFile := e.hostPath()
	order := func(names ...string) {
		t.Helper()
		quoted := make([]string, len(names))
		for i, n := range names {
			quoted[i] = strconv.Quote(n)
		}
		must(t, os.WriteFile(hostFile, []byte("modules = ["+strings.Join(quoted, ", ")+"]\n"), 0o644))
		must(t, e.run("apply", "-y"))
		must(t, e.run("plan"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Fatalf("plan after apply:\n%s", e.out.String())
		}
	}

	order("a", "c")
	order("a", "b", "c")
	if got := e.read("home/u/.rc"); got != "c" {
		t.Errorf("with a b c, .rc = %q, want c", got)
	}
	if st := e.state(false); !slices.Equal(st.Modules, []string{"a", "b", "c"}) {
		t.Errorf("stack = %v", st.Modules)
	}
	order("c", "b", "a")
	if got := e.read("home/u/.rc"); got != "a" {
		t.Errorf("with c b a, .rc = %q, want a", got)
	}
	order()
	if got := e.read("home/u/.rc"); got != "<missing>" {
		t.Errorf("with nothing on, .rc = %q", got)
	}
}

// A restack leaves the directories its layers created in place, so programs
// watching them keep working.
func TestRestackKeepsDirectories(t *testing.T) {
	e := newEnv(t)
	e.module("a", "", map[string]string{"home/.config/shell/plugins/eq/plugin.json": "{}"})
	e.module("b", "", map[string]string{"home/.rc": "b"})
	must(t, os.WriteFile(e.hostPath(), []byte("modules = [\"a\", \"b\"]\n"), 0o644))
	must(t, e.run("apply", "-y"))
	plugins := filepath.Join(e.home, ".config", "shell", "plugins")
	ino := func() uint64 {
		t.Helper()
		info, err := os.Stat(plugins)
		must(t, err)
		return info.Sys().(*syscall.Stat_t).Ino
	}
	before := ino()

	e.module("a", "", map[string]string{"home/.config/shell/plugins/eq/widget.qml": "Item {}"})
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "redeploy the home files from a up") {
		t.Fatalf("plan is not a restack:\n%s", e.out.String())
	}
	must(t, e.run("apply", "-y"))
	if got := ino(); got != before {
		t.Errorf("restack replaced %s", plugins)
	}
	if got := e.read("home/u/.config/shell/plugins/eq/widget.qml"); got != "Item {}" {
		t.Errorf("widget.qml = %q", got)
	}
	must(t, e.run("doctor"))
	if strings.Contains(e.out.String(), "restack") {
		t.Errorf("doctor after apply:\n%s", e.out.String())
	}
}

// A package that moves to another module without being removed is recorded
// under the new module, so turning that one off removes it.
func TestHandOverRecordsTheNewOwner(t *testing.T) {
	e := newEnv(t)
	e.module("old", "[packages]\npacman = [\"foot\"]\n", nil)
	must(t, e.run("on", "-y", "old"))
	modules := filepath.Join(e.home, ".config", "arcus", "modules")
	must(t, os.RemoveAll(filepath.Join(modules, "old")))
	e.module("new", "[packages]\npacman = [\"foot\"]\n", nil)
	must(t, os.WriteFile(e.hostPath(), []byte("modules = [\"new\"]\n"), 0o644))

	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "foot: old → new") {
		t.Fatalf("plan lacks the hand-over:\n%s", e.out.String())
	}
	must(t, e.run("apply", "-y"))
	if got := e.state(true).Owned[state.Pacman]; !slices.Equal(got["new"], []string{"foot"}) || got["old"] != nil {
		t.Fatalf("owned = %v", got)
	}
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Fatalf("plan after apply:\n%s", e.out.String())
	}
	must(t, e.run("off", "-y", "new"))
	lacks(t, e.sys.Packages(), "foot")
}

// A package that a module releases but another installed package still
// needs stays installed, marked as a dependency, instead of failing the
// whole removal; pacman takes it out with the last package that needs it.
func TestOffKeepsPackagesOthersNeed(t *testing.T) {
	e := newEnv(t)
	e.module("x11", "[packages]\npacman = [\"xrandr\", \"picom\"]\naur = [\"applet\", \"helper\"]\n", nil)
	must(t, e.run("on", "-y", "x11"))
	e.sys.SetPackages(append(e.sys.Packages(), "steam", "tray")...)
	e.sys.SetRequires("steam xrandr", "tray helper")

	must(t, e.run("off", "-n", "x11"))
	out := e.out.String()
	for _, want := range []string{
		"remove packages: picom; keep xrandr, which other packages need, as dependencies",
		"= xrandr: needed by steam",
		"remove AUR packages: applet; keep helper, which other packages need, as dependencies",
		"= helper: needed by tray",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("off -n lacks %q:\n%s", want, out)
		}
	}

	must(t, e.run("off", "-y", "x11"))
	contains(t, e.sys.Packages(), "xrandr", "helper", "steam", "tray")
	lacks(t, e.sys.Packages(), "picom", "applet")
	contains(t, e.sys.Deps(), "xrandr", "helper")
	if owned := e.state(true).Owned[state.Pacman]; len(owned["x11"]) != 0 {
		t.Errorf("x11 still owns %v", owned["x11"])
	}
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Errorf("plan after off:\n%s", e.out.String())
	}
}

// clean marks what modules list (and protected packages) as explicitly
// installed, marks other needed packages as dependencies and removes the
// rest with the dependencies nothing needs any more.
func TestClean(t *testing.T) {
	e := newEnv(t)
	e.sys.SetPackages("base", "foot", "lib", "tool", "tool-lib", "orphan", "pixman")
	e.sys.SetDeps("foot", "tool-lib", "orphan", "pixman")
	e.sys.SetRequires("foot lib", "foot pixman", "tool tool-lib")
	e.module("m", "[packages]\npacman = [\"foot\", \"go\"]\n", nil)
	must(t, e.run("on", "-y", "m"))
	lacks(t, e.sys.Deps(), "foot") // taken over, so marked explicitly installed
	e.sys.SetDeps("foot", "tool-lib", "orphan", "pixman")
	before := e.sys.Packages()

	must(t, e.run("clean", "-n"))
	out := e.out.String()
	for _, want := range []string{
		"mark as explicitly installed (a module lists them or they are protected): foot",
		"mark as dependencies (no module lists them; other packages need them): lib",
		"remove packages no module lists, with the dependencies nothing else needs: orphan tool\n        - these dependencies: tool-lib\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("clean -n lacks %q:\n%s", want, out)
		}
	}
	if !slices.Equal(e.sys.Packages(), before) {
		t.Fatal("clean -n changed packages")
	}

	must(t, e.run("doctor"))
	if out := e.out.String(); !strings.Contains(out, "nothing needs them: orphan tool") || !strings.Contains(out, "No problems found.") {
		t.Errorf("doctor:\n%s", out)
	}

	must(t, e.run("clean", "-y"))
	if got, want := e.sys.Packages(), []string{"base", "foot", "go", "lib", "pixman"}; !slices.Equal(got, want) {
		t.Errorf("packages = %v, want %v", got, want)
	}
	if got, want := e.sys.Deps(), []string{"lib", "pixman"}; !slices.Equal(got, want) {
		t.Errorf("deps = %v, want %v", got, want)
	}
	must(t, e.run("clean", "-n"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Errorf("clean after clean:\n%s", e.out.String())
	}

	// clean waits for apply.
	e.module("m", "[packages]\npacman = [\"foot\", \"go\", \"wmenu\"]\n", nil)
	if err := e.run("clean", "-y"); err == nil || !strings.Contains(err.Error(), "run 'arcus apply' first") {
		t.Fatalf("clean with apply pending: %v", err)
	}
}

// arcus machine writes the machine module from the running system; the
// module then works like any other, taking over what is already installed.
func TestMachine(t *testing.T) {
	e := newEnv(t)
	for path, content := range map[string]string{
		"proc/cpuinfo":     "vendor_id\t: GenuineIntel\n",
		"proc/self/mounts": "/dev/sda2 / ext4 rw 0 0\n/dev/sda1 /boot vfat rw 0 0\n",
	} {
		must(t, os.MkdirAll(filepath.Join(e.root, filepath.Dir(path)), 0o755))
		must(t, os.WriteFile(filepath.Join(e.root, path), []byte(content), 0o644))
	}
	must(t, os.MkdirAll(filepath.Join(e.root, "sys/firmware/efi"), 0o755))
	e.sys.SetPackages("linux", "linux-firmware", "grub", "efibootmgr", "zram-generator")

	e.profileFile("pc", "modules = [\"machine\"]\n")
	if err := e.run("plan", "pc"); err == nil || !strings.Contains(err.Error(), "'arcus machine' writes") {
		t.Errorf("plan before arcus machine: %v", err)
	}
	must(t, e.run("machine", "-n"))
	if out := e.out.String(); !strings.Contains(out, "+ module.toml") || !strings.Contains(out, "+ system/etc/systemd/zram-generator.conf") {
		t.Fatalf("machine -n:\n%s", out)
	}
	must(t, e.run("machine", "-y"))
	if !strings.Contains(e.out.String(), "Turn it on with 'arcus on machine'") {
		t.Errorf("machine -y, nothing selects it:\n%s", e.out.String())
	}
	must(t, os.RemoveAll(filepath.Join(e.root, "etc/arcus/modules/machine")))
	e.module("shell", "", nil)
	must(t, e.run("on", "-y", "shell"))
	must(t, os.WriteFile(e.hostPath(), []byte("profiles = [\"pc\"]\nmodules = [\"shell\"]\n"), 0o644))
	must(t, e.run("machine", "-y"))
	if !strings.Contains(e.out.String(), "Profile pc turns it on") {
		t.Errorf("machine -y, the pc profile selects it:\n%s", e.out.String())
	}
	must(t, os.WriteFile(e.hostPath(), []byte("modules = [\"shell\"]\n"), 0o644))
	if !strings.Contains(e.read("etc/arcus/modules/machine/module.toml"), `"linux", "linux-firmware", "intel-ucode", "grub", "efibootmgr", "dosfstools", "e2fsprogs", "zram-generator"`) {
		t.Fatalf("module.toml:\n%s", e.read("etc/arcus/modules/machine/module.toml"))
	}
	must(t, e.run("machine"))
	if !strings.Contains(e.out.String(), "up to date") {
		t.Errorf("machine again:\n%s", e.out.String())
	}
	// The EFI partition is unmounted, as systemd does with an idle automount.
	must(t, os.WriteFile(filepath.Join(e.root, "proc/self/mounts"), []byte("/dev/sda2 / ext4 rw 0 0\n"), 0o644))
	must(t, e.run("machine"))
	if !strings.Contains(e.out.String(), "up to date") {
		t.Errorf("machine with the EFI partition unmounted:\n%s", e.out.String())
	}

	must(t, e.run("on", "-y", "machine"))
	contains(t, e.sys.Packages(), "intel-ucode", "dosfstools", "e2fsprogs")
	if e.read("etc/systemd/zram-generator.conf") == "<missing>" {
		t.Error("the zram config was not deployed")
	}
	if got := e.state(true).Owned[state.Pacman]["machine"]; !slices.Contains(got, "grub") || !slices.Contains(got, "intel-ucode") {
		t.Errorf("machine owns %v; grub was taken over, intel-ucode installed", got)
	}
	if err := e.run("rm", "-y", "machine"); err == nil || !strings.Contains(err.Error(), "machine-local") {
		t.Errorf("rm of the machine module: %v", err)
	}
}

// dirs makes sure home directories exist; off removes them only when empty.
func TestHomeDirs(t *testing.T) {
	e := newEnv(t)
	must(t, os.MkdirAll(filepath.Join(e.home, "Documents"), 0o755))
	must(t, os.WriteFile(filepath.Join(e.home, "Documents", "notes.md"), []byte("mine"), 0o644))
	e.module("base", `dirs = ["code", "Documents", "Pictures/Screenshots"]`, nil)

	must(t, e.run("plan", "base"))
	for _, want := range []string{"take over home directories for base (already there): Documents", "create home directories for base: code Pictures/Screenshots"} {
		if !strings.Contains(e.out.String(), want) {
			t.Errorf("plan lacks %q:\n%s", want, e.out.String())
		}
	}
	must(t, e.run("on", "-y", "base"))
	for _, d := range []string{"code", "Pictures/Screenshots"} {
		if info, err := os.Stat(filepath.Join(e.home, d)); err != nil || !info.IsDir() {
			t.Errorf("%s was not created", d)
		}
	}
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Errorf("plan after on:\n%s", e.out.String())
	}

	must(t, e.run("off", "-y", "base"))
	if _, err := os.Stat(filepath.Join(e.home, "code")); !errors.Is(err, iofs.ErrNotExist) {
		t.Error("the empty code directory must go")
	}
	if e.read("home/u/Documents/notes.md") != "mine" {
		t.Error("a directory with files in it must stay")
	}
	if got := e.state(false).Owned[state.HomeDirs]; len(got) != 0 {
		t.Errorf("still recorded: %v", got)
	}
}

// A listed directory that holds another listed one goes along with it, whatever
// the order in the manifest and whichever module goes first. Only what arcus
// recorded goes, and only once it is empty.
func TestNestedHomeDirs(t *testing.T) {
	const code, both = `dirs = ["code"]`, `dirs = ["code", "code/go"]`
	for _, tc := range []struct {
		name string
		a, b string
		mine string   // the user's directory from before
		file string   // the user's file from after
		edit string   // a's manifest from then on
		runs []string // what turns them off
		plan string   // what the first of them shows
		left []string // of code and code/go, after each run
	}{
		{name: "outer first", a: both, runs: []string{"off a"}, plan: "remove home directories that are empty: code code/go", left: []string{""}},
		{name: "inner first", a: `dirs = ["code/go", "code"]`, runs: []string{"off a"}, plan: "remove home directories that are empty: code/go code", left: []string{""}},
		{name: "a file in the outer", a: both, file: "code/notes", runs: []string{"off a"}, left: []string{"code"}},
		{name: "a file in the inner", a: both, file: "code/go/notes", runs: []string{"off a"}, left: []string{"code code/go"}},
		{name: "two modules at once", a: code, b: `dirs = ["code/go"]`, runs: []string{"on c"}, plan: "remove home directories that are empty: code code/go", left: []string{""}},
		{name: "the module of the outer first", a: code, b: `dirs = ["code/go"]`, runs: []string{"off a", "off b"}, plan: "code: a → b", left: []string{"code code/go", ""}},
		{name: "the module of the inner first", a: code, b: `dirs = ["code/go"]`, runs: []string{"off b", "off a"}, plan: "remove home directories that are empty: code/go\n", left: []string{"code", ""}},
		{name: "the module of both first", a: both, b: `dirs = ["code/go"]`, runs: []string{"off a", "off b"}, plan: "code: a → b", left: []string{"code code/go", ""}},
		{name: "an outer one that its module stops listing", a: both, edit: `dirs = ["code/go"]`, runs: []string{"apply", "off a"}, plan: "Nothing to do.", left: []string{"code code/go", ""}},
		{name: "an outer one that no module lists", a: `dirs = ["code/go"]`, runs: []string{"off a"}, plan: "remove home directories that are empty: code/go code", left: []string{""}},
		{name: "one that no module lists, with a file", a: `dirs = ["code/go"]`, file: "code/notes", runs: []string{"off a"}, left: []string{"code"}},
		{name: "one that no module lists, from before", a: `dirs = ["code/go"]`, mine: "code", runs: []string{"off a"}, left: []string{"code"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			if tc.mine != "" {
				must(t, os.Mkdir(filepath.Join(e.home, tc.mine), 0o755))
			}
			e.module("a", tc.a, nil)
			e.module("b", tc.b, nil)
			e.module("c", `conflicts = ["a", "b"]`, nil)
			must(t, e.run("on", "-y", "a"))
			must(t, e.run("on", "-y", "b"))
			if tc.file != "" {
				must(t, os.WriteFile(filepath.Join(e.home, tc.file), []byte("mine"), 0o644))
			}
			if tc.edit != "" {
				e.module("a", tc.edit, nil)
			}
			for i, run := range tc.runs {
				must(t, e.run(append(strings.Fields(run), "-y")...))
				if i == 0 && !strings.Contains(e.out.String(), tc.plan) {
					t.Errorf("%s lacks %q:\n%s", run, tc.plan, e.out.String())
				}
				var left []string
				for _, d := range []string{"code", "code/go"} {
					if _, err := os.Lstat(filepath.Join(e.home, d)); err == nil {
						left = append(left, d)
					}
				}
				if got := strings.Join(left, " "); got != tc.left[i] {
					t.Errorf("%s left %q, want %q", run, got, tc.left[i])
				}
				e.plans("Nothing to do.")
			}
			if got := e.state(false).Owned[state.HomeDirs]; len(got) != 0 {
				t.Errorf("still recorded: %v", got)
			}
		})
	}
}

func TestHomeDirUnderTwoNames(t *testing.T) {
	e := newEnv(t)
	must(t, os.Mkdir(filepath.Join(e.home, "S"), 0o755))
	must(t, os.Symlink("S", filepath.Join(e.home, "x")))
	e.module("a", `dirs = ["x/notes"]`, nil)
	e.module("b", "requires = [\"a\"]\ndirs = [\"S/notes\"]\n", nil)
	must(t, e.run("on", "-y", "b"))
	e.plans("Nothing to do.")
	must(t, e.run("off", "-y", "b"))
	if got := e.homeTree(); got != "S x>S" {
		t.Errorf("off left %q", got)
	}
}

// What the plan shows is there after the run, also when a layer or a link that
// goes has a listed directory of its own in it, and nothing is left behind. In
// the trees, x>y is a link to ~/y.
func TestHomeDirsInOneRun(t *testing.T) {
	const swap = "conflicts = [\"a\"]\n"
	pic := map[string]string{"Pictures/w.png": "w"}
	for _, tc := range []struct {
		name string
		mine string            // the user's directory from before
		a    string            // a's manifest
		home map[string]string // a's files in home/
		edit string            // a's manifest from then on
		drop string            // what goes from a's home/ then
		b    string            // b's manifest
		file string            // b's file in home/
		want []string          // each run, and what is in $HOME after it
	}{
		{name: "a directory that the files made", home: pic, edit: `dirs = ["Pictures"]`, want: []string{"apply: Pictures Pictures/w.png", "off a: "}},
		{name: "one below others that the files made", home: map[string]string{"p/q/w": "w"}, edit: `dirs = ["p/q"]`, want: []string{"apply: p p/q p/q/w", "off a: "}},
		{name: "one in a link", a: "dirs = [\"S\"]\nlinks = { \"x\" = \"S\" }", edit: "dirs = [\"S\", \"x/y\"]\nlinks = { \"x\" = \"S\" }", want: []string{"apply: S S/y x>S", "off a: "}},
		{name: "one in a link to a longer name", a: "dirs = [\"long/name\"]\nlinks = { \"x\" = \"long/name\" }", edit: "dirs = [\"long/name\", \"x/y\"]\nlinks = { \"x\" = \"long/name\" }", want: []string{"apply: long long/name long/name/y x>long/name", "off a: "}},
		{name: "a link in a link", a: "dirs = [\"S\"]\nlinks = { \"x\" = \"S\" }", edit: "dirs = [\"S\"]\nlinks = { \"x\" = \"S\", \"x/y\" = \"T\" }", want: []string{"apply: S S/y>T x>S", "off a: "}},

		{name: "a link in one that the files made", home: pic, edit: `links = { "Pictures/x" = "S" }`, want: []string{"apply: Pictures Pictures/w.png Pictures/x>S", "off a: "}},

		{name: "a swap of listed ones", home: pic, edit: `dirs = ["Pictures"]`, b: swap + `dirs = ["Pictures"]`, want: []string{"apply: Pictures Pictures/w.png", "on b: Pictures", "off b: "}},
		{name: "a swap of files for a listed one", home: pic, b: swap + `dirs = ["Pictures"]`, want: []string{"on b: Pictures", "off b: "}},
		{name: "files that go from one that stays listed", home: pic, b: `dirs = ["Pictures"]`, want: []string{"on b: Pictures Pictures/w.png", "off a: Pictures", "off b: "}},
		{name: "a file that its module drops for a listed one", home: map[string]string{"Pictures/.keep": "", ".rc": "a"}, edit: `dirs = ["Pictures"]`, drop: "Pictures", want: []string{"apply: .rc Pictures", "off a: "}},
		{name: "a link that its module drops for a listed one", mine: "S", a: `links = { "P" = "S" }`, edit: `dirs = ["P"]`, want: []string{"apply: P S", "off a: S"}},
		{name: "a swap of a link for a listed one", mine: "S", a: `links = { "P" = "S" }`, b: swap + `dirs = ["P/y"]`, want: []string{"on b: P P/y S"}},

		{name: "one that its module drops for a link with a link in it", mine: "S", a: `dirs = ["P"]`, edit: `links = { "P" = "S", "P/x" = "T" }`, want: []string{"apply: P>S S S/x>T", "off a: S"}},
		{name: "a swap of one for a link with a link in it", mine: "S", a: `dirs = ["P"]`, b: swap + `links = { "P" = "S", "P/x" = "T" }`, want: []string{"on b: P>S S S/x>T", "off b: S"}},
		{name: "a link to one that its own module drops", a: "dirs = [\"T\"]\nlinks = { \"P\" = \"T\" }", edit: "dirs = [\"P/y\"]\nlinks = { \"P\" = \"T\" }", want: []string{"apply: P>T T T/y"}},
		{name: "one at a link to another module's", mine: "data", a: `links = { "P" = "data" }`, edit: "dirs = [\"P\"]\nlinks = { \"P\" = \"data\" }", b: `dirs = ["data"]`, want: []string{"on b: P>data data", "off b: P>data data", "off a: data"}},
		{name: "one with another module's file", a: `dirs = ["Apps"]`, file: "Apps/x", want: []string{"on b: Apps Apps/x", "off a: Apps Apps/x", "off b: "}},
		{name: "one with another module's link", a: `dirs = ["Apps"]`, b: `links = { "Apps/x" = "S" }`, want: []string{"on b: Apps Apps/x>S", "off a: Apps Apps/x>S", "off b: "}},

		{name: "those above a link", a: `links = { "p/q/x" = "S" }`, b: `links = { "p/y" = "S" }`, want: []string{"on b: p p/q p/q/x>S p/y>S", "off a: p p/y>S", "off b: "}},
		{name: "those above a link, one from before", mine: "p", a: `links = { "p/q/x" = "S" }`, want: []string{"off a: p"}},
		{name: "one above a link, with another module's file", a: `links = { "p/x" = "S" }`, file: "p/w", want: []string{"on b: p p/w p/x>S", "off a: p p/w", "off b: "}},
		{name: "one above a link that its module moves", a: `links = { "p/x" = "S" }`, edit: `links = { "q/x" = "S" }`, want: []string{"apply: q q/x>S", "off a: "}},
		{name: "one above a link in a link", mine: "S", a: `links = { "x" = "S", "x/p/y" = "T" }`, want: []string{"apply: S S/p S/p/y>T x>S", "off a: S"}},
		{name: "one above two listed ones", a: `dirs = ["p/q"]`, b: `dirs = ["p/r"]`, want: []string{"on b: p p/q p/r", "off a: p p/r", "off b: "}},

		{name: "one that the files made, with another module's link", home: map[string]string{"p/q/r/w": "w"}, b: `links = { "p/q/x" = "S" }`, want: []string{"on b: p p/q p/q/r p/q/r/w p/q/x>S", "off a: p p/q p/q/x>S", "off b: "}},
		{name: "one that the files made, with another module's listed one", home: pic, b: `dirs = ["Pictures/d"]`, want: []string{"on b: Pictures Pictures/d Pictures/w.png", "off a: Pictures Pictures/d", "off b: "}},
		{name: "one that the files made, with another module's link and file", home: pic, b: `links = { "Pictures/x" = "S" }`, file: "Pictures/y", want: []string{"on b: Pictures Pictures/w.png Pictures/x>S Pictures/y", "off a: Pictures Pictures/x>S Pictures/y", "off b: "}},
		{name: "one that the files made, back before the link goes", home: pic, b: `links = { "Pictures/x" = "S" }`, want: []string{"on b: Pictures Pictures/w.png Pictures/x>S", "off a: Pictures Pictures/x>S", "on a: Pictures Pictures/w.png Pictures/x>S", "off b: Pictures Pictures/w.png", "off a: "}},
		{name: "one of the user's, with another module's link", mine: "Pictures", home: pic, b: `links = { "Pictures/x" = "S" }`, want: []string{"on b: Pictures Pictures/w.png Pictures/x>S", "off a: Pictures Pictures/x>S", "off b: Pictures"}},
		{name: "a swap of files for a link next to them", home: pic, b: swap + `links = { "Pictures/x" = "S" }`, want: []string{"on b: Pictures Pictures/x>S", "off b: "}},
		{name: "a swap of files for a listed one below", home: pic, b: swap + `dirs = ["Pictures/d"]`, want: []string{"on b: Pictures Pictures/d", "off b: "}},
		{name: "a module's only file, dropped for a link next to it", home: pic, edit: `links = { "Pictures/x" = "S" }`, drop: "Pictures", want: []string{"apply: Pictures Pictures/x>S", "off a: "}},
		{name: "a file that its module drops for a link next to it", home: map[string]string{"Pictures/w.png": "w", ".rc": "a"}, edit: `links = { "Pictures/x" = "S" }`, drop: "Pictures", want: []string{"apply: .rc Pictures Pictures/x>S", "off a: "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			must(t, os.MkdirAll(filepath.Join(e.home, tc.mine), 0o755))
			files := map[string]string{}
			for p, content := range tc.home {
				files["home/"+p] = content
			}
			dir := e.module("a", tc.a, files)
			if tc.file == "" {
				e.module("b", tc.b, nil)
			} else {
				e.module("b", tc.b, map[string]string{"home/" + tc.file: "b"})
			}
			must(t, e.run("on", "-y", "a"))
			if tc.edit != "" {
				e.module("a", tc.edit, nil)
			}
			if tc.drop != "" {
				must(t, os.RemoveAll(filepath.Join(dir, "home", tc.drop)))
			}
			for _, want := range tc.want {
				run, tree, _ := strings.Cut(want, ": ")
				must(t, e.run(append(strings.Fields(run), "-y")...))
				if got := e.homeTree(); got != tree {
					t.Errorf("%s left %q, want %q; it showed:\n%s", run, got, tree, e.out.String())
				}
				e.plans("Nothing to do.")
			}
			if len(e.hostModules()) == 0 {
				if got := e.state(false).Owned; len(got) != 0 {
					t.Errorf("still recorded: %v", got)
				}
			}
		})
	}
}

// A directory that a module's files made, and that another module's link kept,
// makes room for a third one's link to it, unless something else is in it.
func TestHomeDirKeptForALinkMakesRoom(t *testing.T) {
	for _, mine := range []bool{false, true} {
		e := newEnv(t)
		e.module("a", "", map[string]string{"home/p/w": "a"})
		e.module("b", `links = { "p/x" = "S" }`, nil)
		e.module("c", "conflicts = [\"b\"]\ndirs = [\"S\"]\nlinks = { \"p\" = \"S\", \"p/y\" = \"T\" }", nil)
		must(t, e.run("on", "-y", "a"))
		must(t, e.run("on", "-y", "b"))
		must(t, e.run("off", "-y", "a"))
		want := "S S/y>T p>S"
		if mine {
			must(t, os.WriteFile(filepath.Join(e.home, "p/mine"), nil, 0o644))
			want = "p p/mine p/x>S"
		}
		if err := e.run("on", "-y", "c"); (err != nil) != mine {
			t.Errorf("on c = %v", err)
		}
		if got := e.homeTree(); got != want {
			t.Errorf("on c left %q, want %q", got, want)
		}
		if mine {
			must(t, e.run("off", "-y", "b"))
			if got := e.homeTree(); got != "p p/mine" {
				t.Errorf("off b left %q", got)
			}
		}
	}
}

// A module can need a directory under another name than the files that made it.
func TestHomeDirKeptUnderAnotherName(t *testing.T) {
	e := newEnv(t)
	must(t, os.Mkdir(filepath.Join(e.home, "S"), 0o755))
	must(t, os.Symlink(filepath.Join(e.home, "S"), filepath.Join(e.home, "x")))
	e.module("a", "", map[string]string{"home/S/y/w": "a"})
	e.module("b", `links = { "x/y/z" = "T" }`, nil)
	must(t, e.run("on", "-y", "a"))
	must(t, e.run("on", "-y", "b"))
	for _, step := range []struct{ off, want string }{{"a", "S S/y S/y/z>T x>S"}, {"b", "S x>S"}} {
		must(t, e.run("off", "-y", step.off))
		if got := e.homeTree(); got != step.want {
			t.Errorf("off %s left %q, want %q", step.off, got, step.want)
		}
		e.plans("Nothing to do.")
	}
}

// A directory that was only there through a link among another module's files is
// made anew when those go.
func TestHomeDirForADeployedLink(t *testing.T) {
	e := newEnv(t)
	must(t, os.Mkdir(filepath.Join(e.home, "S"), 0o755))
	dir := e.module("a", "", map[string]string{"home/.rc": "a"})
	must(t, os.Symlink(filepath.Join(e.home, "S"), filepath.Join(dir, "home/P")))
	e.module("b", "conflicts = [\"a\"]\ndirs = [\"P\"]", nil)
	must(t, e.run("on", "-y", "a"))
	must(t, e.run("on", "-y", "b"))
	if got := e.homeTree(); got != "P S" {
		t.Errorf("on b left %q", got)
	}
	e.plans("Nothing to do.")
}

// The plan knows that a directory stays for a module that lists it, also under
// another name, so another module's file can't take its place.
func TestHomeDirKeptFromAFile(t *testing.T) {
	e := newEnv(t)
	must(t, os.Mkdir(filepath.Join(e.home, "S"), 0o755))
	must(t, os.Symlink("S", filepath.Join(e.home, "x")))
	e.module("a", "", map[string]string{"home/S/y/w": "a"})
	e.module("b", `dirs = ["x/y"]`, nil)
	e.module("c", `conflicts = ["a"]`, map[string]string{"home/S/y": "c"})
	must(t, e.run("on", "-y", "a"))
	must(t, e.run("on", "-y", "b"))
	before := e.snapshot()
	if err := e.run("on", "-y", "c"); err == nil {
		t.Error("on c put a file where b lists a directory")
	}
	assertSame(t, before, e.snapshot())
}

// $HOME can be a link itself: what another module has in a listed directory is
// recorded under its name in there.
func TestHomeDirsBelowALinkedHome(t *testing.T) {
	e := newEnv(t)
	real := filepath.Join(e.root, "data")
	must(t, os.Rename(e.home, real))
	must(t, os.Symlink(real, e.home))
	link := e.home
	e.module("a", "dirs = [\"Apps\", \"S\"]\nlinks = { \"x\" = \"S\" }", nil)
	e.module("b", "", map[string]string{"home/Apps/x": "b", "home/p/w": "b", "home/q/w": "b"})
	e.module("c", `dirs = ["p", "q/d"]`, nil)
	for _, m := range []string{"a", "b", "c"} {
		must(t, e.run("on", "-y", m))
	}
	for _, step := range []struct{ off, want string }{{"a", "Apps Apps/x p p/w q q/d q/w"}, {"b", "p q q/d"}, {"c", ""}} {
		must(t, e.run("off", "-y", step.off))
		e.home = real // where homeTree looks
		if got := e.homeTree(); got != step.want {
			t.Errorf("off %s left %q, want %q", step.off, got, step.want)
		}
		e.home = link
		e.plans("Nothing to do.")
	}
}

// homeTree lists what is in $HOME besides arcus's own data, links outside a
// module as path>target.
func (e *env) homeTree() string {
	e.t.Helper()
	var tree []string
	must(e.t, filepath.WalkDir(e.home, func(p string, d iofs.DirEntry, err error) error {
		rel, _ := filepath.Rel(e.home, p)
		switch {
		case err != nil || rel == ".":
			return err
		case rel == ".config" || rel == ".local" || rel == ".cache":
			return iofs.SkipDir
		}
		if to, err := os.Readlink(p); err == nil && !strings.Contains(to, "/arcus/modules/") {
			rel += ">" + strings.TrimPrefix(to, e.home+"/")
		}
		tree = append(tree, rel)
		return nil
	}))
	return strings.Join(tree, " ")
}

// What changed between the plan and the run stops the run before it changes
// anything. What changes later on is the user's, and stays.
func TestHomeDirsChangedSinceThePlan(t *testing.T) {
	const refused = "to remove changed since the plan was shown"
	for _, tc := range []struct {
		name   string
		a      string // a's manifest, if not the usual one
		change func(home string) error
		during bool   // change it only once the run has begun
		want   string // the refusal, or "" if it runs
		tree   string // what is in $HOME after the run, if it runs
	}{
		{name: "a directory that the plan didn't show", change: func(home string) error { return os.Mkdir(filepath.Join(home, "gone"), 0o755) }, want: "home-dirs " + refused},
		{name: "a directory that is gone", change: func(home string) error { return os.Remove(filepath.Join(home, "d")) }, want: "home-dirs " + refused},
		{name: "a link that leads elsewhere", change: func(home string) error {
			return errors.Join(os.Remove(filepath.Join(home, "x")), os.Symlink("/elsewhere", filepath.Join(home, "x")))
		}, want: "home-links " + refused},
		{name: "a directory that comes back when the others stay", a: `dirs = ["gone"]`, change: func(home string) error { return os.Mkdir(filepath.Join(home, "gone"), 0o755) }, want: "home-dirs " + refused},
		{name: "a file in a directory", change: func(home string) error { return os.WriteFile(filepath.Join(home, "d/mine"), nil, 0o644) }, tree: "d d/mine"},

		{name: "a directory that comes back during the run", during: true, change: func(home string) error { return os.Mkdir(filepath.Join(home, "gone"), 0o755) }, tree: "gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			if tc.a == "" {
				tc.a = "dirs = [\"d\", \"gone\"]\nlinks = { \"x\" = \"S\" }"
			}
			e.module("a", tc.a, map[string]string{"home/.rc": "a"})
			must(t, e.run("on", "-y", "a"))
			must(t, os.Remove(filepath.Join(e.home, "gone")))

			var before map[string]string
			change := func() {
				if before == nil {
					must(t, tc.change(e.home))
					before = e.snapshot()
				}
			}
			a := e.app("y\n")
			if tc.during {
				a.crashHook = change
			}
			answer := a.stdin
			a.stdin = readerFunc(func(p []byte) (int, error) {
				if !tc.during {
					change()
				}
				return answer.Read(p)
			})
			err := a.run([]string{"off", "a"})
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("off a = %v, want %q", err, tc.want)
				}
				assertSame(t, before, e.snapshot())
				must(t, e.run("off", "-y", "a"))
				return
			}
			must(t, err)
			if got := e.homeTree(); got != tc.tree {
				t.Errorf("off a left %q, want %q", got, tc.tree)
			}
			if got := e.state(false).Owned; len(got) != 0 {
				t.Errorf("still recorded: %v", got)
			}
		})
	}
}

// So does a link that changes right before its step.
func TestHomeLinkChangedBeforeItsStep(t *testing.T) {
	e := newEnv(t)
	e.module("a", `links = { "x" = "S", "y" = "S" }`, nil)
	must(t, e.run("on", "-y", "a"))
	a := e.app("")
	must(t, a.load(&opts{}))
	h := a.userHalf()
	st, err := h.loadState()
	must(t, err)
	in := plan.Input{Modules: a.modules}
	s := plan.Step{Stage: plan.UserTeardown, Op: plan.Unlink, Names: []string{"x -> S", "y -> S"}}
	going, err := a.homeGoing(h, st, []plan.Step{s}, in)
	must(t, err)
	must(t, os.Remove(filepath.Join(e.home, "x")))
	must(t, os.Symlink("/elsewhere", filepath.Join(e.home, "x")))
	must(t, a.removeHome(h, st, s, going[state.HomeLinks], in, func() error { return nil }))
	if got := e.homeTree(); got != "x>/elsewhere" {
		t.Errorf("left %q", got)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// ssh and gpg expect their directories to be private and don't tighten one
// that exists, so arcus creates them that way, whichever resource needs them.
func TestPrivateHomeDirs(t *testing.T) {
	e := newEnv(t)
	must(t, os.Mkdir(filepath.Join(e.home, "old"), 0o755))
	must(t, os.Mkdir(filepath.Join(e.home, "old/.ssh"), 0o755))
	e.module("keys", `
dirs = ["dirs/.ssh"]
links = { "links/.gnupg/gpg.conf" = "Sync/gpg.conf" }
`, map[string]string{
		"home/.gnupg/gpg-agent.conf": "x",
		"home/.ssh/config.d/work":    "x",
		"home/old/.ssh/config":       "x",
	})
	must(t, e.run("on", "-y", "keys"))
	for dir, want := range map[string]os.FileMode{
		".gnupg": 0o700, ".ssh": 0o700, "dirs/.ssh": 0o700, "links/.gnupg": 0o700,
		".ssh/config.d": 0o755, "dirs": 0o755, "links": 0o755,
		"old/.ssh": 0o755, // not arcus's to change
	} {
		info, err := os.Stat(filepath.Join(e.home, dir))
		must(t, err)
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s has mode %o, want %o", dir, got, want)
		}
	}
}

// links owns symlinks in $HOME: created on, taken over when already right,
// moved when the target changes, and removed on off only while unchanged.
func TestHomeLinks(t *testing.T) {
	e := newEnv(t)
	e.module("sync", `links = { ".config/app/data" = "Sync/app/data", ".local/share/x" = "Sync/x" }`, nil)
	// One of them is already there and right.
	must(t, os.MkdirAll(filepath.Join(e.home, ".local/share"), 0o755))
	must(t, os.Symlink(filepath.Join(e.home, "Sync/x"), filepath.Join(e.home, ".local/share/x")))

	must(t, e.run("plan", "sync"))
	for _, want := range []string{"take over home links for sync (already there): .local/share/x -> Sync/x", "create home links for sync: .config/app/data -> Sync/app/data"} {
		if !strings.Contains(e.out.String(), want) {
			t.Errorf("plan lacks %q:\n%s", want, e.out.String())
		}
	}
	must(t, e.run("on", "-y", "sync"))
	link := filepath.Join(e.home, ".config/app/data")
	if got, err := os.Readlink(link); err != nil || got != filepath.Join(e.home, "Sync/app/data") {
		t.Fatalf("link = %q, %v", got, err)
	}
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Errorf("plan after on:\n%s", e.out.String())
	}

	// A new target replaces the link.
	e.module("sync", `links = { ".config/app/data" = "Sync/other", ".local/share/x" = "Sync/x" }`, nil)
	must(t, e.run("apply", "-y"))
	if got, _ := os.Readlink(link); got != filepath.Join(e.home, "Sync/other") {
		t.Errorf("after the target changed, link = %q", got)
	}

	// A link the user pointed elsewhere stays on off.
	must(t, os.Remove(filepath.Join(e.home, ".local/share/x")))
	must(t, os.Symlink("/elsewhere", filepath.Join(e.home, ".local/share/x")))
	must(t, e.run("off", "-y", "sync"))
	if _, err := os.Lstat(link); !errors.Is(err, iofs.ErrNotExist) {
		t.Error("the unchanged link must go")
	}
	if got, _ := os.Readlink(filepath.Join(e.home, ".local/share/x")); got != "/elsewhere" {
		t.Errorf("a changed link must stay, got %q", got)
	}
	if got := e.state(false).Owned[state.HomeLinks]; len(got) != 0 {
		t.Errorf("still recorded: %v", got)
	}

	// Something else at the path is never replaced.
	must(t, os.MkdirAll(filepath.Dir(link), 0o755))
	must(t, os.WriteFile(link, []byte("mine"), 0o644))
	if err := e.run("on", "-y", "sync"); err == nil || !strings.Contains(err.Error(), "already exists and isn't a link") {
		t.Errorf("on over a file: %v", err)
	}
	if e.read("home/u/.config/app/data") != "mine" {
		t.Error("the file was replaced")
	}
}

// A home path could once start with ~/, or $HOME/, which made a directory of
// that name in $HOME. A machine that has one gets out by fixing the module,
// then apply or off. In that directory only what arcus recorded goes, and what
// has the same name in $HOME itself is never touched.
func TestLeavingLiteralHomeDirs(t *testing.T) {
	for _, name := range []string{"~", "$HOME", "${HOME}"} {
		t.Run(name, func(t *testing.T) { testLeavingLiteralHomeDir(t, name) })
	}
}

func testLeavingLiteralHomeDir(t *testing.T, name string) {
	// in puts name in place of ~ at the start of paths.
	in := func(s string) string { return strings.ReplaceAll(s, "~/", name+"/") }
	manifest := in(`
dirs  = ["~/d", "~/full", "~/old/deep"]
links = { "~/.x" = "~/S/a", "~/.moved" = "S/a" }
[appimages.app]
url    = "https://example.org/app"
sha256 = "%s"
path   = "~/Apps/app"
`)
	setup := func(t *testing.T) (e *env, before map[string]string) {
		e = newEnv(t)
		r := e.serveAppImages(map[string]string{"/app": "app"})
		// The user's own, in $HOME and in the directory.
		for _, d := range []string{"d", "full", "old/deep", "S/a", in("~/mine")} {
			must(t, os.MkdirAll(filepath.Join(e.home, d), 0o755))
		}
		must(t, os.Symlink(filepath.Join(e.home, "S/a"), filepath.Join(e.home, ".moved")))
		must(t, os.MkdirAll(filepath.Join(e.home, in("~/full")), 0o755))
		must(t, os.WriteFile(filepath.Join(e.home, in("~/full/notes")), []byte("mine"), 0o644))
		must(t, os.Symlink("/elsewhere", filepath.Join(e.home, in("~/.moved"))))
		must(t, os.MkdirAll(filepath.Join(e.home, in("~/old")), 0o755))
		must(t, os.MkdirAll(filepath.Join(e.home, in("~/Apps")), 0o755))
		before = e.snapshot()

		// What arcus made there, and its records.
		for _, d := range []string{in("~/d"), in("~/old/deep")} {
			must(t, os.Mkdir(filepath.Join(e.home, d), 0o755))
		}
		must(t, os.Symlink(filepath.Join(e.home, in("~/S/a")), filepath.Join(e.home, in("~/.x"))))
		must(t, os.WriteFile(filepath.Join(e.home, in("~/Apps/app")), []byte("app"), 0o755))
		st := &state.State{Modules: []string{}}
		st.Own(state.HomeDirs, "m", []string{in("~/d"), in("~/full"), in("~/old/deep")})
		st.Own(state.HomeLinks, "m", []string{in("~/.moved -> S/a"), in("~/.x -> ~/S/a")})
		st.SetAppImage("m", in("~/Apps/app"), sha("app"))
		must(t, os.WriteFile(e.hostPath(), []byte("modules = [\"m\"]\n"), 0o644))
		must(t, st.Save(filepath.Join(e.home, ".local/state/arcus/state.json")))

		// Until the module is fixed, every command says what to write and
		// changes nothing.
		broken := strings.Replace(fmt.Sprintf(manifest, sha("app")), "https://example.org", r.URL, 1)
		e.module("m", broken, nil)
		all := e.snapshot()
		for _, args := range [][]string{{"plan"}, {"apply", "-y"}, {"off", "-y", "-f", "m"}} {
			if err := e.run(args...); err == nil || !strings.Contains(err.Error(), in(`dirs: "~/d" must be a relative path inside $HOME; write "d"`)) {
				t.Errorf("%v with %s/ in the module: %v", args, name, err)
			}
		}
		assertSame(t, all, e.snapshot())
		e.module("m", strings.ReplaceAll(broken, `"`+name+`/`, `"`), nil)
		return e, before
	}
	left := func(t *testing.T, e *env) {
		t.Helper()
		for kind, owned := range e.state(false).Owned {
			for _, n := range owned["m"] {
				if strings.Contains(n, name) {
					t.Errorf("%s still recorded: %s", kind, n)
				}
			}
		}
		must(t, e.run("doctor"))
	}

	t.Run("off", func(t *testing.T) {
		e, before := setup(t)
		must(t, e.run("off", "-y", "m"))
		assertSame(t, before, e.snapshot())
		left(t, e)
	})

	t.Run("apply", func(t *testing.T) {
		e, before := setup(t)
		must(t, e.run("apply", "-y"))
		before[filepath.Join(e.home, ".x")] = "link:" + filepath.Join(e.home, "S/a")
		before[filepath.Join(e.home, "Apps")] = "dir"
		before[filepath.Join(e.home, "Apps/app")] = "file:-rwxr-xr-x:app"
		assertSame(t, before, e.snapshot())
		left(t, e)
		e.plans("Nothing to do.")
	})
}

// A link that is already gone when its module stops listing it is
// forgotten by apply, not left for doctor, also when a home file of the
// module takes over its path.
func TestReleasedLinkAlreadyGoneIsForgotten(t *testing.T) {
	e := newEnv(t)
	e.module("lk", `links = { ".config/app/data" = "Sync/app/data" }`, nil)
	must(t, e.run("on", "-y", "lk"))
	must(t, os.Remove(filepath.Join(e.home, ".config/app/data")))
	e.module("lk", "", map[string]string{"home/.config/app/data": "mine"})

	must(t, e.run("plan"))
	for _, want := range []string{"update the record of home links that nothing removes:", ".config/app/data -> Sync/app/data: lk, already gone, forgotten"} {
		if !strings.Contains(e.out.String(), want) {
			t.Errorf("plan lacks %q:\n%s", want, e.out.String())
		}
	}
	must(t, e.run("apply", "-y"))
	if got := e.state(false).Owned[state.HomeLinks]; len(got) != 0 {
		t.Errorf("still recorded: %v", got)
	}
	if got := e.read("home/u/.config/app/data"); got != "mine" {
		t.Errorf("data = %q", got)
	}
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Errorf("plan after apply:\n%s", e.out.String())
	}
	must(t, e.run("doctor"))
}

// A home file that takes over the path of a link its module dropped
// replaces nothing: the link goes first, so the plan promises no backup.
func TestHomeFileReplacesDroppedLink(t *testing.T) {
	e := newEnv(t)
	e.module("lk", `links = { ".config/app/data" = "Sync/app/data" }`, nil)
	must(t, e.run("on", "-y", "lk"))
	e.module("lk", "", map[string]string{"home/.config/app/data": "mine"})

	must(t, e.run("apply", "-y"))
	out := e.out.String()
	if !strings.Contains(out, "remove home links that still point at their target: .config/app/data -> Sync/app/data") || strings.Contains(out, "kept as") {
		t.Errorf("apply:\n%s", out)
	}
	if got := e.read("home/u/.config/app/data"); got != "mine" {
		t.Errorf("data = %q", got)
	}
	if got := e.state(false).Owned[state.HomeLinks]; len(got) != 0 {
		t.Errorf("still recorded: %v", got)
	}
}

// Swapping an outgoing module that backed up a matching home symlink for a
// module declaring that link succeeds in one apply and records ownership; a
// restored non-matching path still fails and partial batches own only their
// succeeded prefix.
func TestHomeLinkSwapRestoredSymlink(t *testing.T) {
	t.Run("matching symlink restored on swap is owned and removed on off", func(t *testing.T) {
		e := newEnv(t)
		host := filepath.Join(e.home, "foo")
		want := filepath.Join(e.home, "Sync", "foo")
		must(t, os.Symlink(want, host))

		e.module("a", "", map[string]string{"home/foo": "layered"})
		e.module("b", `conflicts = ["a"]`+"\n"+`links = { "foo" = "Sync/foo" }`, nil)
		must(t, e.run("on", "-y", "a"))

		must(t, e.run("on", "-y", "b"))
		got, err := os.Readlink(host)
		must(t, err)
		if got != want {
			t.Fatalf("readlink = %q, want %q", got, want)
		}
		contains(t, e.state(false).Owned[state.HomeLinks]["b"], "foo -> Sync/foo")
		must(t, e.run("plan"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Fatalf("expected clean plan, got:\n%s", e.out.String())
		}
		must(t, e.run("doctor"))

		must(t, e.run("off", "-y", "b"))
		if _, err := os.Lstat(host); !errors.Is(err, iofs.ErrNotExist) {
			t.Errorf("link survived off b: %v", err)
		}
	})

	t.Run("mismatched target or regular file restored on swap is still refused", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			setup func(t *testing.T, home string)
		}{
			{"wrong symlink target", func(t *testing.T, home string) {
				must(t, os.Symlink(filepath.Join(home, "Other", "foo"), filepath.Join(home, "foo")))
			}},
			{"regular file", func(t *testing.T, home string) {
				must(t, os.WriteFile(filepath.Join(home, "foo"), []byte("orig"), 0o644))
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e := newEnv(t)
				tc.setup(t, e.home)
				e.module("a", "", map[string]string{"home/foo": "layered"})
				e.module("b", `conflicts = ["a"]`+"\n"+`links = { "foo" = "Sync/foo" }`, nil)
				must(t, e.run("on", "-y", "a"))

				before := e.read("home/u/foo")
				for _, flag := range []string{"-n", "-y"} {
					err := e.run("on", flag, "b")
					if err == nil || !strings.Contains(err.Error(), "turning a off puts ~/foo back: move ~/.arcus/foo/orig away") {
						t.Fatalf("on %s b = %v", flag, err)
					}
				}
				// Refused in the plan, so nothing changed.
				if got := e.state(false).Modules; !slices.Equal(got, []string{"a"}) {
					t.Errorf("layers = %v, want a left alone", got)
				}
				if got := e.hostModules(); !slices.Equal(got, []string{"a"}) {
					t.Errorf("host modules = %v", got)
				}
				if got := e.read("home/u/foo"); got != before {
					t.Errorf("foo = %q, want %q", got, before)
				}

				// What the message says to do works.
				must(t, os.Rename(filepath.Join(e.home, ".arcus/foo/orig"), filepath.Join(e.home, "foo.mine")))
				must(t, e.run("on", "-y", "b"))
				contains(t, e.state(false).Owned[state.HomeLinks]["b"], "foo -> Sync/foo")
			})
		}
	})

	t.Run("partial failure owns only succeeded prefix, not matching links after failure", func(t *testing.T) {
		e := newEnv(t)
		must(t, os.Symlink(filepath.Join(e.home, "Sync", "a"), filepath.Join(e.home, "a")))
		must(t, os.Symlink(filepath.Join(e.home, "Sync", "c"), filepath.Join(e.home, "c")))

		e.module("old", "", map[string]string{
			"home/a":   "layered-a",
			"home/b/x": "layered-b",
			"home/c":   "layered-c",
		})
		e.module("new", `conflicts = ["old"]`+"\n"+`links = { "a" = "Sync/a", "b" = "Sync/b", "c" = "Sync/c" }`, map[string]string{"system/etc/new": "new"})
		must(t, e.run("on", "-y", "old"))

		// The plan refuses what is at b already, so it shows up after that.
		err := e.onStage(plan.SystemSetup, nil, func() {
			must(t, os.WriteFile(filepath.Join(e.home, "b"), []byte("block"), 0o644))
		}, "on", "-y", "new")
		if err == nil || !strings.Contains(err.Error(), "~/b already exists and isn't a link to ~/Sync/b") {
			t.Fatalf("err = %v", err)
		}
		owned := e.state(false).Owned[state.HomeLinks]["new"]
		if !slices.Equal(owned, []string{"a -> Sync/a"}) {
			t.Errorf("owned = %v, want [a -> Sync/a]", owned)
		}
	})
}

// The plan refuses a link where something is sure to be in its way, and nothing
// changes. Whatever the same run takes away first is not in the way.
func TestHomeLinkInTheWay(t *testing.T) {
	file := func(p string) func(*testing.T, *env) {
		return func(t *testing.T, e *env) {
			must(t, os.MkdirAll(filepath.Dir(filepath.Join(e.home, p)), 0o755))
			must(t, os.WriteFile(filepath.Join(e.home, p), []byte("mine"), 0o644))
		}
	}
	link := func(p, target string) func(*testing.T, *env) {
		return func(t *testing.T, e *env) { must(t, os.Symlink(target, filepath.Join(e.home, p))) }
	}
	change := func(manifest string) func(*testing.T, *env) {
		return func(t *testing.T, e *env) {
			e.module("a", manifest, nil)
			must(t, e.run("apply", "-y"))
		}
	}
	userUnit := func(t *testing.T, e *env) {
		file("x.service")(t, e)
		must(t, os.MkdirAll(filepath.Join(e.home, ".config/systemd/user/default.target.wants"), 0o755))
		link(".config/systemd/user/default.target.wants/x.service", filepath.Join(e.home, "x.service"))(t, e)
	}
	// a's foo is itself a link to a directory outside the module; below one
	// into the module, any link is refused as arcus's own data.
	aLinksDir := func(t *testing.T, e *env) {
		must(t, os.MkdirAll(filepath.Join(e.home, "elsewhere"), 0o755))
		must(t, os.WriteFile(filepath.Join(e.home, "elsewhere/bar"), []byte("mine"), 0o644))
		tree := filepath.Join(e.home, ".config/arcus/modules/a/home")
		must(t, os.MkdirAll(tree, 0o755))
		must(t, os.Symlink(filepath.Join(e.home, "elsewhere"), filepath.Join(tree, "foo")))
	}
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *env) // before a goes on
		a     string                 // a's module.toml
		files map[string]string      // a's files
		then  func(*testing.T, *env) // while a is on
		links string                 // b's
		want  string                 // the refusal, or "" if the swap works
		move  string                 // what to move away then, so that it does
	}{
		{name: "a file", setup: file("foo"), links: `"foo" = "Sync/foo"`,
			want: "module b links ~/foo, which already exists and isn't a link to ~/Sync/foo", move: "foo"},
		{name: "a directory", setup: file("foo/x"), links: `"foo" = "Sync/foo"`,
			want: "module b links ~/foo, which already exists", move: "foo"},
		{name: "a file above", setup: file("foo"), links: `"foo/bar" = "Sync/bar"`,
			want: "module b links ~/foo/bar to ~/Sync/bar, but ~/foo is neither a directory nor a link to one: move it away", move: "foo"},
		{name: "a user's file in a directory a created", files: map[string]string{"home/app/rc": "a"}, then: file("app/data"), links: `"app/data" = "Sync/data"`,
			want: "module b links ~/app/data, which already exists", move: "app/data"},
		{name: "a user's file in a directory a lists", a: `dirs = ["app"]`, then: file("app/data"), links: `"app/data" = "Sync/data"`,
			want: "module b links ~/app/data, which already exists", move: "app/data"},
		{name: "a file that comes back below", setup: file("app/rc"), files: map[string]string{"home/app/rc": "a"}, links: `"app" = "Sync/app"`,
			want: "module b links ~/app, a directory that has files of a in it: apply once without the link (or turn a off), move ~/app away", move: "app"},
		{name: "a directory with a file of a", setup: file("app/data"), files: map[string]string{"home/app/rc": "a"}, links: `"app" = "Sync/app"`,
			want: "module b links ~/app, a directory that has files of a in it", move: "app"},
		{name: "a directory a created, with a user's file", files: map[string]string{"home/app/rc": "a"}, then: file("app/data"), links: `"app" = "Sync/app"`,
			want: "module b links ~/app, a directory that has files of a in it", move: "app"},
		{name: "a directory a lists, with a user's file", a: `dirs = ["app"]`, then: file("app/data"), links: `"app" = "Sync/app"`,
			want: "module b links ~/app, which already exists", move: "app"},
		{name: "a directory a lists, with a user's file further down", a: `dirs = ["app/sub", "app"]`, then: file("app/sub/data"), links: `"app" = "Sync/app"`,
			want: "module b links ~/app, which already exists", move: "app"},
		{name: "a directory a lists, with an empty one of the user's", a: `dirs = ["app"]`, then: func(t *testing.T, e *env) {
			must(t, os.Mkdir(filepath.Join(e.home, "app/sub"), 0o755))
		}, links: `"app" = "Sync/app"`, want: "module b links ~/app, which already exists", move: "app"},
		{name: "a directory a lists, now a symlink of the user's", a: `dirs = ["app"]`, then: func(t *testing.T, e *env) {
			must(t, os.Rename(filepath.Join(e.home, "app"), filepath.Join(e.home, "real")))
			link("app", "real")(t, e)
		}, links: `"app" = "Sync/app"`, want: "module b links ~/app, which already exists", move: "app"},
		{name: "a directory a lists, with a user's file, in another link", setup: file("Sync/old/x"), a: `dirs = ["Sync/old/bar"]`, then: file("Sync/old/bar/data"), links: `"foo" = "Sync/old", "foo/bar" = "Sync/bar"`,
			want: "module b links ~/foo/bar to ~/Sync/bar, but there is something at ~/Sync/old/bar already: move it away", move: "Sync/old/bar"},
		{name: "a directory a lists, with a unit the user enabled", setup: func(t *testing.T, e *env) {
			must(t, os.Remove(filepath.Join(e.home, ".config/systemd/user")))
		}, a: `dirs = [".config/systemd/user"]`, then: userUnit, links: `".config/systemd/user" = "Sync/user"`,
			want: "module b links ~/.config/systemd/user, which already exists", move: ".config/systemd/user"},
		{name: "a directory a lists, with a unit it enables and one the user did", setup: func(t *testing.T, e *env) {
			must(t, os.Remove(filepath.Join(e.home, ".config/systemd/user")))
		}, a: "dirs = [\".config/systemd/user\"]\n[units]\nuser = [\"a.service\"]",
			files: map[string]string{"home/.config/systemd/user/a.service": "[Install]\nWantedBy=default.target\n"}, then: userUnit, links: `".config/systemd/user" = "Sync/user"`,
			want: "module b links ~/.config/systemd/user, a directory that has files of a in it", move: ".config/systemd/user"},
		{name: "a directory for links to units, empty already", setup: func(t *testing.T, e *env) {
			must(t, os.Mkdir(filepath.Join(e.home, ".config/systemd/user/foo.target.wants"), 0o755))
		}, a: "[units]\nuser = [\"a.service\"]", files: map[string]string{"home/.config/systemd/user/a.service": "[Install]\nWantedBy=default.target\n"},
			links: `".config/systemd/user/foo.target.wants" = "Sync/wants"`,
			want:  "module b links ~/.config/systemd/user/foo.target.wants, which already exists", move: ".config/systemd/user/foo.target.wants"},
		{name: "a directory of units the user enabled", then: userUnit, links: `".config/systemd/user/default.target.wants" = "Sync/wants"`,
			want: "module b links ~/.config/systemd/user/default.target.wants, which already exists", move: ".config/systemd/user/default.target.wants"},

		{name: "a's own file", files: map[string]string{"home/foo": "a"}, links: `"foo" = "Sync/foo"`},
		{name: "a's own file above", setup: aLinksDir, links: `"foo/bar" = "Sync/bar"`},
		{name: "a directory a created", files: map[string]string{"home/app/rc": "a"}, links: `"app" = "Sync/app"`},
		{name: "a directory a created, with a link that goes too", files: map[string]string{"home/app/rc": "a"},
			then: change(`links = { "app/data" = "Sync/data" }`), links: `"app" = "Sync/app"`},
		{name: "a directory a lists", a: `dirs = ["app"]`, links: `"app" = "Sync/app"`},
		{name: "a directory a lists, with what goes with a", a: "dirs = [\"app\", \"app/sub\"]\nlinks = { \"app/sub/data\" = \"Sync/data\" }",
			files: map[string]string{"home/app/rc": "a", "home/app/more/rc": "a"}, links: `"app" = "Sync/app"`},
		{name: "a directory a lists, in another link", setup: file("Sync/old/x"), a: `dirs = ["Sync/old/bar"]`, links: `"foo" = "Sync/old", "foo/bar" = "Sync/bar"`},
		{name: "a directory a lists, with a unit it enables", setup: func(t *testing.T, e *env) {
			must(t, os.Remove(filepath.Join(e.home, ".config/systemd/user")))
		}, a: "dirs = [\".config/systemd/user\"]\n[units]\nuser = [\"x.service\"]",
			files: map[string]string{
				"home/.config/systemd/user/x.service": "[Install]\nWantedBy=default.target\nAlias=w.service\nAlso=y.service\n",
				"home/.config/systemd/user/y.service": "[Install]\nWantedBy=default.target\n",
			}, links: `".config/systemd/user" = "Sync/user"`},
		{name: "a's link", a: `links = { "foo" = "Sync/old" }`, links: `"foo" = "Sync/foo"`},
		{name: "a's link above", setup: file("Sync/old/bar"), a: `links = { "foo" = "Sync/old" }`, links: `"foo/bar" = "Sync/bar"`},
		{name: "a's link through a symlinked parent", setup: func(t *testing.T, e *env) {
			must(t, os.Mkdir(filepath.Join(e.home, "real"), 0o755))
			link("alias", "real")(t, e)
		}, a: `links = { "alias/foo" = "Sync/old" }`, links: `"real/foo" = "Sync/foo"`},
		{name: "a symlink to a directory that comes back above", setup: func(t *testing.T, e *env) {
			must(t, os.Mkdir(filepath.Join(e.home, "real"), 0o755))
			link("foo", "real")(t, e)
			aLinksDir(t, e)
		}, links: `"foo/bar" = "Sync/bar"`},
		{name: "a's link above, into a directory with a file that comes back", setup: file("real/bar"),
			a: `links = { "foo" = "real" }`, files: map[string]string{"home/real/bar": "a"}, links: `"foo/bar" = "Sync/bar"`},
		{name: "the link to a's unit, which disabling removes", setup: func(t *testing.T, e *env) {
			unit := "[Install]\nWantedBy=default.target\n"
			must(t, os.WriteFile(filepath.Join(e.home, "x.service"), []byte(unit), 0o644))
			link(".config/systemd/user/x.service", filepath.Join(e.home, "x.service"))(t, e)
			must(t, os.Mkdir(filepath.Join(e.home, "Sync"), 0o755))
			must(t, os.WriteFile(filepath.Join(e.home, "Sync/x.service"), []byte(unit), 0o644))
		}, a: "[units]\nuser = [\"x.service\"]", links: `".config/systemd/user/x.service" = "Sync/x.service"`},
		{name: "that link under another name of its directory", setup: func(t *testing.T, e *env) {
			unit := "[Install]\nWantedBy=default.target\n"
			must(t, os.Rename(filepath.Join(e.home, ".config"), filepath.Join(e.home, "dot")))
			link(".config", "dot")(t, e)
			must(t, os.WriteFile(filepath.Join(e.home, "x.service"), []byte(unit), 0o644))
			link("dot/systemd/user/x.service", filepath.Join(e.home, "x.service"))(t, e)
			must(t, os.Mkdir(filepath.Join(e.home, "Sync"), 0o755))
			must(t, os.WriteFile(filepath.Join(e.home, "Sync/x.service"), []byte(unit), 0o644))
		}, a: "[units]\nuser = [\"x.service\"]", links: `"dot/systemd/user/x.service" = "Sync/x.service"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.module("a", tc.a, tc.files)
			if tc.setup != nil {
				tc.setup(t, e)
			}
			e.module("b", "conflicts = [\"a\"]\nlinks = { "+tc.links+" }\n", nil)
			must(t, e.run("on", "-y", "a"))
			if tc.then != nil {
				tc.then(t, e)
			}
			before := e.snapshot()

			err := e.run("on", "-y", "b")
			if tc.want == "" {
				must(t, err)
				must(t, e.run("plan"))
				if !strings.Contains(e.out.String(), "Nothing to do.") {
					t.Errorf("plan after on:\n%s", e.out.String())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if after := e.snapshot(); !maps.Equal(after, before) {
				t.Errorf("files changed:\n%v\nwant\n%v", after, before)
			}
			if got := e.hostModules(); !slices.Equal(got, []string{"a"}) {
				t.Errorf("host modules = %v, want a left alone", got)
			}
			if strings.Contains(tc.want, "files of a") {
				must(t, e.run("off", "-y", "a"))
			}
			moved := filepath.Join(e.home, "moved")
			must(t, os.Rename(filepath.Join(e.home, tc.move), moved))
			must(t, e.run("on", "-y", "b"))
			moved, err = filepath.EvalSymlinks(moved)
			must(t, err)
			// What was moved is the user's own, never a's.
			must(t, filepath.WalkDir(moved, func(p string, d iofs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				if data, err := os.ReadFile(p); err != nil || string(data) != "mine" {
					t.Errorf("moved %s = %q, %v", p, data, err)
				}
				return nil
			}))
		})
	}
}

// Two modules that are on together can't link one path to different targets, or
// one inside the other. The plan says so before anything changes.
func TestHomeLinksOfTwoModules(t *testing.T) {
	alias := func(t *testing.T, e *env) {
		must(t, os.Mkdir(filepath.Join(e.home, "real"), 0o755))
		must(t, os.Symlink("real", filepath.Join(e.home, "alias")))
	}
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *env)
		a, b  string // their links
		want  string // both links in the refusal, or "" if they go together
	}{
		{name: "two targets", a: `".x" = "S/a"`, b: `".x" = "S/b"`, want: "~/.x to ~/S/a, and ~/.x to ~/S/b"},
		{name: "one inside the other", a: `".x" = "S/a"`, b: `".x/y" = "S/b"`, want: "~/.x to ~/S/a, and ~/.x/y to ~/S/b"},
		{name: "one around the other", a: `".x/y" = "S/a"`, b: `".x" = "S/b"`, want: "~/.x/y to ~/S/a, and ~/.x to ~/S/b"},
		{name: "one inside the other, same target", a: `".x" = "S/a"`, b: `".x/y" = "S/a"`, want: "~/.x to ~/S/a, and ~/.x/y to ~/S/a"},
		{name: "two names of a path, two targets", setup: alias, a: `"alias/x" = "S/a"`, b: `"real/x" = "S/b"`, want: "~/alias/x to ~/S/a, and ~/real/x to ~/S/b"},
		{name: "inside, through a symlink to the link", setup: func(t *testing.T, e *env) {
			must(t, os.Symlink(".x", filepath.Join(e.home, "alias")))
		}, a: `".x" = "S/a"`, b: `"alias/y" = "S/b"`, want: "~/.x to ~/S/a, and ~/alias/y to ~/S/b"},
		{name: "inside, under another name", setup: alias, a: `"real/x" = "S/a"`, b: `"alias/x/y" = "S/b"`, want: "~/real/x to ~/S/a, and ~/alias/x/y to ~/S/b"},

		{name: "the same link", a: `".x" = "S/a"`, b: `".x" = "S/a"`},
		{name: "two names of a path, one target", setup: alias, a: `"alias/x" = "S/a"`, b: `"real/x" = "S/a"`},
		{name: "names that start alike", a: `".x" = "S/a"`, b: `".xy" = "S/b"`},
		{name: "a link inside the other's target", a: `".x" = "S/a"`, b: `"S/a/y" = "S/b"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			if tc.setup != nil {
				tc.setup(t, e)
			}
			e.module("a", "links = { "+tc.a+" }\n", map[string]string{"system/etc/a.conf": "a"})
			e.module("b", "requires = [\"a\"]\nlinks = { "+tc.b+" }\n", nil)
			before := e.snapshot()

			err := e.run("on", "-y", "b")
			if tc.want == "" {
				must(t, err)
				must(t, e.run("plan"))
				if !strings.Contains(e.out.String(), "Nothing to do.") {
					t.Errorf("plan after on:\n%s", e.out.String())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "modules a and b link the same path, or one inside the other: "+tc.want) {
				t.Fatalf("on b = %v, want %q", err, tc.want)
			}
			if after := e.snapshot(); !maps.Equal(after, before) {
				t.Errorf("files changed:\n%v\nwant\n%v", after, before)
			}
			// The same with a on already: b is the one to link then.
			must(t, e.run("on", "-y", "a"))
			if err := e.run("on", "-y", "b"); err == nil || !strings.Contains(err.Error(), "modules b and a link the same path") {
				t.Errorf("on b with a on = %v", err)
			}
		})
	}
}

// arcus makes the directories of all modules first, then the links one by one. The
// plan refuses what can't be made in that order, and leaves alone what can.
func TestHomeDirsAndLinks(t *testing.T) {
	mkdir := func(p string) func(*testing.T, *env) {
		return func(t *testing.T, e *env) { must(t, os.MkdirAll(filepath.Join(e.home, p), 0o755)) }
	}
	link := func(p, target string) func(*testing.T, *env) {
		return func(t *testing.T, e *env) {
			must(t, os.Symlink(filepath.Join(e.home, target), filepath.Join(e.home, p)))
		}
	}
	file := func(p string) func(*testing.T, *env) {
		return func(t *testing.T, e *env) {
			must(t, os.WriteFile(filepath.Join(e.home, p), []byte("mine"), 0o644))
		}
	}
	both := func(a, b func(*testing.T, *env)) func(*testing.T, *env) {
		return func(t *testing.T, e *env) { a(t, e); b(t, e) }
	}
	alias := both(mkdir("real"), link("alias", "real"))
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *env)
		old   string            // a module that b swaps out
		a, b  string            // b requires a
		files map[string]string // b's files
		want  string            // the refusal, or "" if they go together
	}{
		{name: "a directory at a link", a: `dirs = [".x"]`, b: `links = { ".x" = "S/b" }`,
			want: "module b links ~/.x to ~/S/b, but module a lists ~/.x in dirs; drop one of the two"},
		{name: "a directory in a link", setup: mkdir("S/b"), a: `dirs = [".x/y"]`, b: `links = { ".x" = "S/b" }`,
			want: "module b links ~/.x to ~/S/b, but module a lists ~/.x/y in dirs; drop one of the two"},
		{name: "a directory at a link of its module", b: "dirs = [\".x\"]\nlinks = { \".x\" = \"S/b\" }",
			want: "module b links ~/.x to ~/S/b, but module b lists ~/.x in dirs; drop one of the two"},
		{name: "a directory that is there, at a link", setup: mkdir(".x"), a: `dirs = [".x"]`, b: `links = { ".x" = "S/b" }`,
			want: "module b links ~/.x to ~/S/b, but module a lists ~/.x in dirs; drop one of the two"},
		{name: "a directory in a link that leads nowhere", setup: link(".x", "S/b"), a: `dirs = [".x/y"]`, b: `links = { ".x" = "S/b" }`,
			want: "module a lists ~/.x/y in dirs, but module b links ~/.x to ~/S/b, which isn't a directory: make it one, or drop one of the two"},
		{name: "a directory that is there, in a link", setup: mkdir(".x/y"), a: `dirs = [".x/y"]`, b: `links = { ".x" = "S/b" }`,
			want: "module b links ~/.x to ~/S/b, but module a lists ~/.x/y in dirs; drop one of the two"},
		{name: "a directory at a file in a directory that would go if empty", setup: both(mkdir(".x"), file(".x/y")), old: `dirs = [".x"]`, b: `dirs = [".x/y"]`,
			want: "module b lists ~/.x/y in dirs, but ~/.x/y is neither a directory nor a link to one: move it away"},
		{name: "a directory at a file", setup: file(".x"), b: `dirs = [".x"]`,
			want: "module b lists ~/.x in dirs, but ~/.x is neither a directory nor a link to one: move it away"},
		{name: "a directory in a link of the user's that leads nowhere", setup: link("Pictures", "nowhere"), b: `dirs = ["Pictures/Shots"]`,
			want: "module b lists ~/Pictures/Shots in dirs, but ~/Pictures is neither a directory nor a link to one: move it away"},
		{name: "a link in a link of the user's that leads nowhere", setup: link("Pictures", "nowhere"), b: `links = { "Pictures/Shots" = "S/b" }`,
			want: "module b links ~/Pictures/Shots to ~/S/b, but ~/Pictures is neither a directory nor a link to one: move it away"},
		{name: "a directory below a module's file", a: `dirs = [".x/y"]`, files: map[string]string{"home/.x": "b"},
			want: "module a lists ~/.x/y in dirs, but module b deploys the file ~/.x from its home/; drop one of the two"},
		{name: "a link in a link", b: `links = { ".x" = "S/a", ".x/y" = "S/b" }`,
			want: "module b links ~/.x/y to ~/S/b, but module b links ~/.x to ~/S/a, which isn't a directory: make it one, or drop one of the two"},
		{name: "a link in a link that is there", setup: link(".x", "S/a"), b: `links = { ".x" = "S/a", ".x/y" = "S/b" }`,
			want: "module b links ~/.x/y to ~/S/b, but module b links ~/.x to ~/S/a, which isn't a directory"},
		{name: "a link in a link made after it", setup: both(alias, mkdir("S/b")), b: `links = { "alias/x/y" = "S/a", "real/x" = "S/b" }`,
			want: "module b links ~/real/x to ~/S/b, but module b links ~/alias/x/y to ~/S/a; drop one of the two"},
		{name: "a link in a link to a directory that has something there", setup: mkdir("S/a/y"), b: `links = { ".x" = "S/a", ".x/y" = "S/b" }`,
			want: "module b links ~/.x/y to ~/S/b, but there is something at ~/S/a/y already: move it away"},
		{name: "a link in a link that replaces another, to a directory that has something there", setup: both(mkdir("S/old/y"), mkdir("S/a/y")), old: `links = { ".x" = "S/old" }`, b: `links = { ".x" = "S/a", ".x/y" = "S/b" }`,
			want: "module b links ~/.x/y to ~/S/b, but there is something at ~/S/a/y already: move it away"},
		{name: "two names of a path", setup: alias, b: `links = { "alias/x" = "S/a", "real/x" = "S/b" }`,
			want: "module b links ~/real/x to ~/S/b, but module b links ~/alias/x to ~/S/a; drop one of the two"},

		{name: "a directory above a link", a: `dirs = [".x"]`, b: `links = { ".x/y" = "S/b" }`},
		{name: "a directory at a link that is there", setup: both(mkdir("S/b"), link(".x", "S/b")), a: `dirs = [".x"]`, b: `links = { ".x" = "S/b" }`},
		{name: "a directory in a link that is there", setup: both(mkdir("S/b"), link(".x", "S/b")), a: `dirs = [".x/y"]`, b: `links = { ".x" = "S/b" }`},
		{name: "a directory in a link whose target is listed", setup: link(".x", "S/b"), a: `dirs = ["S/b", ".x/y"]`, b: `links = { ".x" = "S/b" }`},
		{name: "a directory at a link that goes", old: `links = { ".x" = "S/old" }`, b: `dirs = [".x"]`},
		{name: "a directory below a file in a link that goes", setup: both(mkdir("S/old"), file("S/old/y")), old: `links = { ".x" = "S/old" }`, b: `dirs = [".x/y/z"]`},
		{name: "a link in a link to a directory", setup: mkdir("S/a"), b: `links = { ".x" = "S/a", ".x/y" = "S/b" }`},
		{name: "a directory at a link that goes, in another that goes", setup: mkdir("S/a"), old: `links = { ".x" = "S/a", ".x/y" = "S/b" }`, b: `dirs = [".x/y"]`},
		{name: "a directory at a link that another replaces", setup: both(mkdir("S/old"), mkdir("S/b")), old: `links = { ".x" = "S/old" }`, a: `dirs = [".x"]`, b: `links = { ".x" = "S/b" }`},
		{name: "a link in a link to a directory with a link that goes", setup: mkdir("S/a"), old: `links = { "S/a/y" = "S/old" }`, b: `links = { ".x" = "S/a", ".x/y" = "S/b" }`},
		{name: "a link in a link to a directory that has it", setup: both(mkdir("S/a"), link("S/a/y", "S/b")), b: `links = { ".x" = "S/a", ".x/y" = "S/b" }`},
		{name: "a link in a link to a listed directory", a: `dirs = ["S/a/z"]`, b: `links = { ".x" = "S/a", ".x/y" = "S/b" }`},
		{name: "a link in a link to one of its links", setup: mkdir("S/a/z"), b: `links = { ".w" = "S/a", ".x" = ".w/z", ".x/y" = "S/b" }`},
		{name: "a link in a link to a directory made for another", b: `links = { ".w/z" = "S/a", ".x" = ".w", ".x/y" = "S/b" }`},
		{name: "two names of a path, one target", setup: alias, b: `links = { "alias/x" = "S/a", "real/x" = "S/a" }`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			if tc.setup != nil {
				tc.setup(t, e)
			}
			e.module("old", tc.old, nil)
			e.module("a", tc.a, map[string]string{"system/etc/a.conf": "a"})
			e.module("b", "requires = [\"a\"]\nconflicts = [\"old\"]\n"+tc.b, tc.files)
			must(t, e.run("on", "-y", "old"))
			before := e.snapshot()

			err := e.run("on", "-y", "b")
			if tc.want == "" {
				must(t, err)
				// A listed directory that a new link leads to is recorded only now.
				must(t, e.run("apply", "-y"))
				must(t, e.run("plan"))
				if !strings.Contains(e.out.String(), "Nothing to do.") {
					t.Errorf("plan after on:\n%s", e.out.String())
				}
				return
			}
			if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
				t.Fatalf("on b = %v, want %q", err, tc.want)
			}
			if after := e.snapshot(); !maps.Equal(after, before) {
				t.Errorf("files changed:\n%v\nwant\n%v", after, before)
			}
		})
	}
}

// A module that drops a file for a directory at its path takes two applies, as for
// a link.
func TestHomeDirForDroppedFile(t *testing.T) {
	e := newEnv(t)
	dir := e.module("a", "", map[string]string{"home/.x": "a", "home/.y": "a"})
	must(t, e.run("on", "-y", "a"))
	must(t, os.Remove(filepath.Join(dir, "home/.x")))
	e.module("a", `dirs = [".x/z"]`, nil)
	before := e.snapshot()
	if err := e.run("apply", "-y"); err == nil || err.Error() != "module a lists ~/.x/z in dirs, but ~/.x is still deployed by a: apply once without the directory, then add it back" {
		t.Fatalf("apply = %v", err)
	}
	if after := e.snapshot(); !maps.Equal(after, before) {
		t.Errorf("files changed:\n%v\nwant\n%v", after, before)
	}
	e.module("a", "", nil)
	must(t, e.run("apply", "-y"))
	e.module("a", `dirs = [".x/z"]`, nil)
	must(t, e.run("apply", "-y"))
}

// A module can't list a directory where it has a file now, also while the
// directory that its old files made is still there.
func TestHomeDirForAFile(t *testing.T) {
	e := newEnv(t)
	dir := e.module("a", "", map[string]string{"home/.x/y": "a"})
	must(t, e.run("on", "-y", "a"))
	must(t, os.RemoveAll(filepath.Join(dir, "home/.x")))
	e.module("a", `dirs = [".x"]`, map[string]string{"home/.x": "a"})
	before := e.snapshot()
	if err := e.run("apply", "-y"); err == nil || err.Error() != "module a lists ~/.x in dirs, but module a deploys the file ~/.x from its home/; drop one of the two" {
		t.Fatalf("apply = %v", err)
	}
	assertSame(t, before, e.snapshot())
}

// A module can't deploy a file where another one has a link now: it would cover
// the link, and arcus would lose track of that.
func TestHomeFileOverALink(t *testing.T) {
	e := newEnv(t)
	e.module("a", "", map[string]string{"home/q": "a"})
	e.module("b", `links = { "q" = "T" }`, nil)
	must(t, e.run("on", "-y", "b"))
	before := e.snapshot()
	if err := e.run("on", "-y", "a"); err == nil || !strings.Contains(err.Error(), "module b links ~/q, but module a deploys files there from its home/") {
		t.Fatalf("on a = %v", err)
	}
	assertSame(t, before, e.snapshot())
}

// The plan knows that a new link leads nowhere when its target goes in the run.
func TestHomeLinkBelowALinkToADirectoryThatGoes(t *testing.T) {
	const b = "conflicts = [\"a\"]\nlinks = { \"x\" = \"S\", \"x/y\" = \"T\" }\n"
	e := newEnv(t)
	e.module("a", "", map[string]string{"home/S/w": "a"})
	e.module("b", b, nil)
	must(t, e.run("on", "-y", "a"))
	before := e.snapshot()
	if err := e.run("on", "-y", "b"); err == nil || !strings.Contains(err.Error(), "module b links ~/x/y to ~/T, but module b links ~/x to ~/S, which isn't a directory") {
		t.Fatalf("on b = %v", err)
	}
	assertSame(t, before, e.snapshot())
	e.module("b", b+`dirs = ["S"]`, nil)
	must(t, e.run("on", "-y", "b"))
	if got := e.homeTree(); got != "S S/y>T x>S" {
		t.Errorf("on b left %q", got)
	}
}

// A symlink that goes in the same run no longer leads its path elsewhere, so what
// is linked below it then doesn't clash with a link in its old target.
func TestHomeLinkBelowASymlinkThatGoes(t *testing.T) {
	for _, tc := range []struct {
		name string
		a    string // a's module.toml
		b    string // b's link
	}{
		{"a's link", `links = { "foo" = "old" }`, "foo/bar"},
		{"a's link in a symlinked directory", `links = { "alias/foo" = "old" }`, "alias/foo/bar"},
		{"a's link under another name", `links = { "alias/foo" = "old" }`, "real/foo/bar"},
		{"a's own file", "", "foo/bar"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			must(t, os.Mkdir(filepath.Join(e.home, "old"), 0o755))
			must(t, os.Mkdir(filepath.Join(e.home, "real"), 0o755))
			must(t, os.Symlink("real", filepath.Join(e.home, "alias")))
			dir := e.module("a", tc.a, nil)
			if tc.a == "" {
				must(t, os.Mkdir(filepath.Join(dir, "home"), 0o755))
				must(t, os.Symlink(filepath.Join(e.home, "old"), filepath.Join(dir, "home/foo")))
			}
			e.module("c", `links = { "old/bar" = "Sync/c" }`, nil)
			e.module("b", "requires = [\"c\"]\nconflicts = [\"a\"]\nlinks = { \""+tc.b+"\" = \"Sync/b\" }\n", nil)
			must(t, e.run("on", "-y", "a"))
			must(t, e.run("on", "-y", "b"))
			for p, want := range map[string]string{tc.b: "Sync/b", "old/bar": "Sync/c"} {
				if got, err := os.Readlink(filepath.Join(e.home, p)); err != nil || got != filepath.Join(e.home, want) {
					t.Errorf("%s = %q, %v", p, got, err)
				}
			}
		})
	}
}

// A module can list a directory first and link it later. With files of the user's
// in it, the plan says to move it away, before anything changes.
func TestHomeLinkForAListedDirectory(t *testing.T) {
	e := newEnv(t)
	e.module("docs", `dirs = ["Documents"]`, nil)
	must(t, e.run("on", "-y", "docs"))
	docs := filepath.Join(e.home, "Documents")
	must(t, os.WriteFile(filepath.Join(docs, "letter"), []byte("mine"), 0o644))
	e.module("docs", `links = { "Documents" = "Sync/Documents" }`, map[string]string{"system/etc/docs.conf": "docs"})

	before := e.snapshot()
	for _, flag := range []string{"-n", "-y"} {
		if err := e.run("apply", flag); err == nil || err.Error() != "module docs links ~/Documents, which already exists and isn't a link to ~/Sync/Documents: move it away, then run the command again" {
			t.Fatalf("apply %s = %v", flag, err)
		}
	}
	if after := e.snapshot(); !maps.Equal(after, before) {
		t.Errorf("files changed:\n%v\nwant\n%v", after, before)
	}

	// Empty, it is replaced in one run.
	must(t, os.Rename(filepath.Join(docs, "letter"), filepath.Join(e.home, "letter")))
	must(t, e.run("apply", "-y"))
	if got, err := os.Readlink(docs); err != nil || got != filepath.Join(e.home, "Sync/Documents") {
		t.Errorf("Documents = %q, %v", got, err)
	}
	e.nothingToDo()
}

// A link over a directory of units that a swap empties isn't blamed for something
// else that stops the swap.
func TestHomeLinkOverUnitsNotBlamed(t *testing.T) {
	e := newEnv(t)
	must(t, os.Remove(filepath.Join(e.home, ".config/systemd/user")))
	e.module("a", "[units]\nuser = [\"x.service\"]", map[string]string{"home/.config/systemd/user/x.service": "[Install]\nWantedBy=default.target\n"})
	e.module("b", "conflicts = [\"a\"]\nlinks = { \".config/systemd/user\" = \"Sync/user\" }\n", map[string]string{"home/other": "b"})
	must(t, e.run("on", "-y", "a"))
	other := filepath.Join(e.home, "other")
	must(t, os.Mkdir(other, 0o755))
	if err := e.run("on", "-y", "b"); err == nil || !strings.Contains(err.Error(), other) {
		t.Fatalf("on b = %v", err)
	}
	must(t, os.Remove(other))
	must(t, e.run("on", "-y", "b"))
}

// A directory with a's file that moved, with a link left in its place, has to come
// back before a can go off. Moving the link away doesn't help.
func TestHomeLinkOverADirectoryThatMoved(t *testing.T) {
	e := newEnv(t)
	e.module("a", "", map[string]string{"home/app/rc": "a"})
	e.module("b", "conflicts = [\"a\"]\nlinks = { \"app\" = \"Sync/app\" }\n", nil)
	must(t, e.run("on", "-y", "a"))
	app, moved := filepath.Join(e.home, "app"), filepath.Join(e.home, "moved")
	must(t, os.Rename(app, moved))
	must(t, os.Symlink("moved", app))
	if err := e.run("on", "-y", "b"); err == nil || !strings.Contains(err.Error(), "make it a real directory again") {
		t.Fatalf("on b = %v", err)
	}
	must(t, os.Remove(app))
	must(t, os.Rename(moved, app))
	must(t, e.run("on", "-y", "b"))
}

// The file that a layer covered in the same directory goes with the layers too.
func TestHomeLinkOverADirectoryWithACoveredLayer(t *testing.T) {
	e := newEnv(t)
	e.module("a", "", map[string]string{"home/app/rc": "a"})
	e.module("c", "", map[string]string{"home/app/rc": "c", "home/app/sub/rc": "c"})
	e.module("b", "conflicts = [\"a\", \"c\"]\nlinks = { \"app\" = \"Sync/app\" }\n", nil)
	must(t, e.run("on", "-y", "a"))
	must(t, e.run("on", "-y", "c"))
	must(t, e.run("on", "-y", "b"))
	if got, err := os.Readlink(filepath.Join(e.home, "app")); err != nil || got != filepath.Join(e.home, "Sync/app") {
		t.Errorf("app = %q, %v", got, err)
	}
}

// A directory that one departing layer created stays for the file that another
// puts back into it.
func TestHomeLinkOverADirectoryAFileComesBackInto(t *testing.T) {
	e := newEnv(t)
	e.module("a", "", map[string]string{"home/app/x": "a"})
	e.module("c", "", map[string]string{"home/app/rc": "c"})
	e.module("b", "conflicts = [\"a\", \"c\"]\nlinks = { \"app\" = \"Sync/app\" }\n", nil)
	must(t, e.run("on", "-y", "a"))
	must(t, os.WriteFile(filepath.Join(e.home, "app/rc"), []byte("mine"), 0o644))
	must(t, e.run("on", "-y", "c"))
	if err := e.run("on", "-y", "b"); err == nil || !strings.Contains(err.Error(), "module b links ~/app, a directory that has files of c in it") {
		t.Fatalf("on b = %v", err)
	}
	if got := e.state(false).Modules; !slices.Equal(got, []string{"a", "c"}) {
		t.Errorf("layers = %v, want them left alone", got)
	}
}

// A home directory that moved, with a link left in its place, still holds a's
// file under the old name.
func TestHomeLinkAfterTheHomeMoved(t *testing.T) {
	e := newEnv(t)
	e.module("a", "", map[string]string{"home/foo": "a"})
	e.module("b", "conflicts = [\"a\"]\nlinks = { \"foo\" = \"Sync/foo\" }\n", nil)
	must(t, e.run("on", "-y", "a"))
	old := e.home
	e.home = filepath.Join(e.root, "home/new")
	must(t, os.Rename(old, e.home))
	must(t, os.Symlink(e.home, old))
	t.Setenv("HOME", e.home)
	must(t, e.run("on", "-y", "b"))
}

// What the refusal says to do works for a module that is on already too, and
// where a's file is a copy, which stays when its backup is gone.
func TestHomeLinkInTheWayOfAStayingModule(t *testing.T) {
	for _, p := range []string{"foo", ".config/systemd/user/x.service"} {
		t.Run(p, func(t *testing.T) {
			e := newEnv(t)
			host := filepath.Join(e.home, p)
			must(t, os.WriteFile(host, []byte("mine"), 0o644))
			e.module("a", "", map[string]string{"home/" + p: "a"})
			e.module("b", "", nil)
			must(t, e.run("on", "-y", "a"))
			must(t, e.run("on", "-y", "b"))
			e.module("b", fmt.Sprintf("links = { %q = \"Sync/x\" }\n", p), nil)

			if err := e.run("off", "-y", "a"); err == nil || !strings.Contains(err.Error(), "turning a off puts ~/"+p+" back") {
				t.Fatalf("off a = %v", err)
			}
			backup := filepath.Join(filepath.Dir(host), ".arcus", filepath.Base(p), "orig")
			must(t, os.Rename(backup, filepath.Join(e.home, "moved")))
			err := e.run("off", "-y", "a")
			if p != "foo" {
				if err == nil || !strings.Contains(err.Error(), "which already exists") {
					t.Fatalf("off a with the copy still there = %v", err)
				}
				must(t, os.Remove(host))
				err = e.run("off", "-y", "a")
			}
			must(t, err)
			if got, err := os.Readlink(host); err != nil || got != filepath.Join(e.home, "Sync/x") {
				t.Errorf("link = %q, %v", got, err)
			}
		})
	}
}

// Of two layers that go, the lowest has the file that comes back, if any.
func TestHomeLinkUnderTwoLayersGoing(t *testing.T) {
	for _, replaced := range []bool{true, false} {
		t.Run(fmt.Sprintf("replaced=%v", replaced), func(t *testing.T) {
			e := newEnv(t)
			if replaced {
				must(t, os.WriteFile(filepath.Join(e.home, "foo"), []byte("mine"), 0o644))
			}
			e.module("a", "", map[string]string{"home/foo": "a"})
			e.module("c", "", map[string]string{"home/foo": "c"})
			e.module("b", "conflicts = [\"a\", \"c\"]\nlinks = { \"foo\" = \"Sync/foo\" }\n", nil)
			must(t, e.run("on", "-y", "a"))
			must(t, e.run("on", "-y", "c"))

			err := e.run("on", "-y", "b")
			if !replaced {
				must(t, err)
				return
			}
			if err == nil || !strings.Contains(err.Error(), "turning a off puts ~/foo back") {
				t.Fatalf("on b = %v", err)
			}
			if got := e.state(false).Modules; !slices.Equal(got, []string{"a", "c"}) {
				t.Errorf("layers = %v, want them left alone", got)
			}
		})
	}
}

// Turning on a module that conflicts with one the host file lists swaps
// them; one a profile brings in is refused.
func TestOnSwapsConflicts(t *testing.T) {
	e := newEnv(t)
	e.module("nebula", `category = "theme"`+"\n"+`conflicts = ["aurora"]`, map[string]string{"home/.config/theme/colors.sh": "nebula"})
	e.module("aurora", `category = "theme"`+"\n"+`conflicts = ["nebula"]`, map[string]string{"home/.config/theme/colors.sh": "aurora"})
	must(t, e.run("on", "-y", "nebula"))
	must(t, e.run("on", "-y", "aurora"))
	if !strings.Contains(e.out.String(), "Swapping nebula for aurora") {
		t.Errorf("on aurora:\n%s", e.out.String())
	}
	if got := e.read("home/u/.config/theme/colors.sh"); got != "aurora" {
		t.Errorf("colors.sh = %q", got)
	}
	if got := e.hostModules(); !slices.Equal(got, []string{"aurora"}) {
		t.Errorf("host modules = %v", got)
	}

	e.profileFile("look", "modules = [\"aurora\"]\n")
	must(t, os.WriteFile(e.hostPath(), []byte("profiles = [\"look\"]\n"), 0o644))
	if err := e.run("on", "-y", "nebula"); err == nil || !strings.Contains(err.Error(), "profile \"look\"") {
		t.Errorf("on nebula against a profile: %v", err)
	}
}

// A file added to a module that's on, where a file already is, shows in the
// plan as a replacement, and apply keeps the original.
func TestAddedFileReplacesOne(t *testing.T) {
	e := newEnv(t)
	dir := e.module("shell", "", map[string]string{"home/.bashrc": "bash"})
	must(t, e.run("on", "-y", "shell"))
	must(t, os.MkdirAll(filepath.Join(e.home, ".config/fastfetch"), 0o755))
	must(t, os.WriteFile(filepath.Join(e.home, ".config/fastfetch/config.jsonc"), []byte("mine"), 0o644))
	must(t, os.MkdirAll(filepath.Join(dir, "home/.config/fastfetch"), 0o755))
	must(t, os.WriteFile(filepath.Join(dir, "home/.config/fastfetch/config.jsonc"), []byte("module"), 0o644))

	must(t, e.run("plan"))
	if want := "! " + filepath.Join(e.home, ".config/fastfetch/config.jsonc") + " (the file there is kept as a backup)"; !strings.Contains(e.out.String(), want) {
		t.Errorf("plan lacks %q:\n%s", want, e.out.String())
	}
	must(t, e.run("apply", "-y"))
	if e.read("home/u/.config/fastfetch/config.jsonc") != "module" || e.read("home/u/.config/fastfetch/.arcus/config.jsonc/orig") != "mine" {
		t.Error("apply must deploy the module's file and keep the original")
	}
}

// A host file left in the config directory by arcus before 0.2.0 is
// refused with the move command, so on doesn't start an empty one.
func TestOldHostFileRefused(t *testing.T) {
	e := newEnv(t)
	e.module("shell", "", nil)
	old := filepath.Join(e.home, ".config", "arcus", "hosts", "testhost.toml")
	must(t, os.MkdirAll(filepath.Dir(old), 0o755))
	must(t, os.WriteFile(old, []byte("modules = [\"shell\"]\n"), 0o644))

	for _, args := range [][]string{{"plan"}, {"on", "-y", "shell"}} {
		if err := e.run(args...); err == nil || !strings.Contains(err.Error(), "mv "+old+" ") {
			t.Errorf("%v: %v", args, err)
		}
	}
	if _, err := os.Stat(filepath.Join(e.home, ".local", "state", "arcus", "host.toml")); err == nil {
		t.Error("a new host file was started")
	}
}

func TestExecSystemLoginNames(t *testing.T) {
	for _, ok := range []string{"u", "alice", "Alice", "_svc", "first.last", "a-b_c", "machine$"} {
		if !execsys.ValidUsername(ok) {
			t.Errorf("%q should be a valid login name", ok)
		}
	}
	for _, bad := range []string{"", "-u", ".u", "1u", "a b", "a/b", "a;b", "../x", "a$b"} {
		if execsys.ValidUsername(bad) {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

// loadedHalf returns one half of a loaded app, for a test to act on the
// layers directly as an interrupted run would have left them.
func (e *env) loadedHalf(system bool) *half {
	e.t.Helper()
	a := e.app("")
	must(e.t, a.load(&opts{}))
	if system {
		return a.systemHalf()
	}
	return a.userHalf()
}

// A restack interrupted in either half stops plan and apply until doctor
// releases it; after that the layers converge and turn off cleanly.
func TestInterruptedRestackNeedsDoctor(t *testing.T) {
	for _, system := range []bool{false, true} {
		for _, at := range []string{"after an off", "after the last on"} {
			t.Run(fmt.Sprintf("system=%v/%s", system, at), func(t *testing.T) {
				e := newEnv(t)
				e.module("a", "", map[string]string{"home/.config/a/x": "a", "system/etc/a/x": "a"})
				e.module("b", "", map[string]string{"home/.config/b/y": "b", "system/etc/b/y": "b"})
				pristine := e.snapshot()
				must(t, os.WriteFile(e.hostPath(), []byte("modules = [\"a\", \"b\"]\n"), 0o644))
				must(t, e.run("apply", "-y"))

				h := e.loadedHalf(system)
				st, err := h.loadState()
				must(t, err)
				must(t, h.layer.Hold())
				must(t, h.layer.Deactivate(e.ctx, "b", st.Modules, false))
				st.Modules = slices.DeleteFunc(st.Modules, func(m string) bool { return m == "b" })
				if at == "after the last on" {
					must(t, h.layer.Activate(e.ctx, "b", st.Modules))
					st.Modules = append(st.Modules, "b")
				}
				must(t, st.Save(h.statePath()))

				stuck := e.snapshot()
				for _, args := range [][]string{{"plan"}, {"apply", "-y"}} {
					if err := e.run(args...); err == nil || !strings.Contains(err.Error(), "doctor --fix") {
						t.Fatalf("%v = %v, want the doctor hint", args, err)
					}
				}
				assertSame(t, stuck, e.snapshot())

				_ = e.run("doctor", "-fix") // non-zero while the host file still needs apply
				if _, err := os.Stat(h.layer.HoldPath()); !errors.Is(err, iofs.ErrNotExist) {
					t.Fatalf("hold after doctor --fix: %v\n%s", err, e.out.String())
				}
				must(t, e.run("apply", "-y"))
				must(t, e.run("off", "-y", "a"))
				must(t, e.run("off", "-y", "b"))
				assertSame(t, pristine, e.snapshot())
			})
		}
	}
}

// A system hold that appears after apply checked for one, left by another
// run with its own user state, stops the root stage before it plans.
func TestRootStageRechecksTheHold(t *testing.T) {
	e := newEnv(t)
	e.module("a", "", map[string]string{"system/etc/a/x": "a"})
	must(t, os.WriteFile(e.hostPath(), []byte("modules = [\"a\"]\n"), 0o644))
	hold := e.loadedHalf(true).layer.HoldPath()

	a := e.app("")
	sudo := a.sudo
	a.sudo = func(args []string) error {
		must(t, os.MkdirAll(filepath.Dir(hold), 0o755))
		must(t, os.WriteFile(hold, []byte(`{"version":1,"module":"_restack","status":"active"}`), 0o644))
		return sudo(args)
	}
	if err := a.run([]string{"apply", "-y"}); err == nil || !strings.Contains(err.Error(), "doctor --fix") {
		t.Fatalf("apply = %v, want the doctor hint from the root stage", err)
	}
	if got := e.read("etc/a/x"); got != "<missing>" {
		t.Errorf("etc/a/x = %q, deployed despite the hold", got)
	}
}

// doctor releases a hold before it finishes an interrupted turn-off, so a
// directory the turn-off created around a held one isn't stranded, whatever
// the module's name sorts like.
func TestDoctorReleasesTheHoldFirst(t *testing.T) {
	for _, x := range []string{"a", "0a"} {
		t.Run(x, func(t *testing.T) {
			e := newEnv(t)
			e.module("base", "", map[string]string{"home/.config/app/base": "base"})
			e.module(x, "", map[string]string{"home/.config/app/eq/x": "x"})
			e.module("zb", "", map[string]string{"home/.config/app/eq/deep/y": "y"})
			pristine := e.snapshot()
			must(t, os.WriteFile(e.hostPath(), []byte(fmt.Sprintf("modules = [\"base\", %q, \"zb\"]\n", x)), 0o644))
			must(t, e.run("apply", "-y"))

			// A restack from x died while turning x off.
			h := e.loadedHalf(false)
			st, err := h.loadState()
			must(t, err)
			must(t, h.layer.Hold())
			must(t, h.layer.Deactivate(e.ctx, "zb", st.Modules, false))
			st.Modules = slices.DeleteFunc(st.Modules, func(m string) bool { return m == "zb" })
			must(t, st.Save(h.statePath()))
			ledger := filepath.Join(h.layer.StateDir, "ledger", x+".json")
			data, err := os.ReadFile(ledger)
			must(t, err)
			must(t, os.WriteFile(ledger, bytes.Replace(data, []byte(`"status": "active"`), []byte(`"status": "deactivating"`), 1), 0o644))

			_ = e.run("doctor", "-fix")
			must(t, os.WriteFile(e.hostPath(), []byte("modules = []\n"), 0o644))
			must(t, e.run("apply", "-y"))
			assertSame(t, pristine, e.snapshot())
		})
	}
}

// An own build that another pending own build needs to build is installed
// first, in its own batch; unrelated builds share the first batch.
func TestOwnBuildDependencies(t *testing.T) {
	for _, c := range []struct{ name, kind, check string }{
		{"depends", "depends", "check() { :; }\n"},
		{"makedepends", "makedepends", "check() { :; }\n"},
		{"checkdepends", "checkdepends", "check() { :; }\n"},
		// Check dependencies count even without a check function.
		{"checkdepends without check", "checkdepends", ""},
	} {
		kind := c.kind
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			t.Setenv("XDG_CACHE_HOME", "")
			e.module("builds", "[packages]\nlocal = [\"consumer\", \"base\", \"other\"]\n", map[string]string{
				"pkg/consumer/PKGBUILD": "pkgname=consumer\npkgver=1\npkgrel=1\n" + c.check,
				"pkg/base/PKGBUILD":     "pkgname=base\npkgver=1\npkgrel=1\n",
				"pkg/other/PKGBUILD":    "pkgname=other\npkgver=1\npkgrel=1\n",
			})
			e.sys.SetMeta("consumer " + kind + " base>=1")
			must(t, e.run("plan", "builds"))
			if want := `user  build base from builds/pkg/base
user  build other from builds/pkg/other
root  install own build for builds: base
root  install own build for builds: other
user  build consumer from builds/pkg/consumer
root  install own build for builds: consumer
`; !strings.Contains(e.out.String(), want) {
				t.Fatalf("plan lacks\n%s\ngot\n%s", want, e.out.String())
			}
			must(t, e.run("on", "-y", "builds"))
			log := strings.Join(e.sys.Log(), "\n")
			firstInstall := strings.Index(log, "pacman -U")
			consumer := strings.Index(log, "in consumer")
			if firstInstall < 0 || consumer < firstInstall || e.count("pacman -U") != 2 {
				t.Fatal(log)
			}
			contains(t, e.sys.Packages(), "base", "consumer", "other")
			must(t, e.run("apply", "-y"))
			if e.count("pacman -U") != 2 {
				t.Fatal("apply rebuilt unchanged packages")
			}
		})
	}
}

func TestOwnBuildCycle(t *testing.T) {
	e := newEnv(t)
	e.module("cycle", "[packages]\nlocal = [\"a\", \"b\"]\n", map[string]string{
		"pkg/a/PKGBUILD": "pkgname=a\npkgver=1\npkgrel=1\n",
		"pkg/b/PKGBUILD": "pkgname=b\npkgver=1\npkgrel=1\n",
	})
	e.sys.SetMeta("a depends b", "b makedepends a")
	err := e.run("on", "-y", "cycle")
	if err == nil || !strings.Contains(err.Error(), "own builds need each other in a cycle: a → b → a") {
		t.Fatalf("cycle: %v", err)
	}
	if e.count("makepkg") != 0 || e.sudos != 0 {
		t.Fatal("cycle acted before refusing")
	}
}

func TestOwnBuildBatchHashRefusesChangedRecipe(t *testing.T) {
	e := newEnv(t)
	dir := e.module("builds", "[packages]\nlocal = [\"a\"]\n", map[string]string{
		"pkg/a/PKGBUILD": "pkgname=a\npkgver=1\npkgrel=1\n",
	})
	a := e.app("")
	sudo := a.sudo
	a.sudo = func(args []string) error {
		if cmd, err := rootProtocol.Parse(args); err == nil && cmd.Op == "stage" && cmd.Operands[0] == strconv.Itoa(int(plan.LocalPackages)) {
			must(t, os.WriteFile(filepath.Join(dir, "pkg/a/PKGBUILD"), []byte("pkgname=a\npkgver=2\npkgrel=1\n"), 0o644))
		}
		return sudo(args)
	}
	err := a.run([]string{"on", "-y", "builds"})
	if err == nil || !strings.Contains(err.Error(), "root steps changed") {
		t.Fatalf("changed recipe: %v", err)
	}
	if e.count("pacman -U") != 0 {
		t.Fatal("installed changed recipe")
	}
}

// A build waits for a pending own build that provides what it needs.
func TestOwnBuildDependencyThroughProvides(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	e.module("builds", "[packages]\nlocal = [\"consumer\", \"libfoo-git\"]\n", map[string]string{
		"pkg/consumer/PKGBUILD":   "pkgname=consumer\npkgver=1\npkgrel=1\n",
		"pkg/libfoo-git/PKGBUILD": "pkgname=libfoo-git\npkgver=1\npkgrel=1\n",
	})
	e.sys.SetMeta("consumer makedepends libfoo>=1", "libfoo-git provides libfoo=1")
	must(t, e.run("on", "-y", "builds"))
	if e.count("pacman -U") != 2 {
		t.Fatal(strings.Join(e.sys.Log(), "\n"))
	}
	contains(t, e.sys.Packages(), "consumer", "libfoo-git")
}

// A later batch removes a package that an earlier batch's build made
// needed: the root stage still matches the plan, although pacman now lists
// the earlier build as needing it.
func TestOwnBuildBatchReplacesWhatAnEarlierOneNeeds(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	e.module("builds", "[packages]\nlocal = [\"replacement\", \"a\"]\n", map[string]string{
		"pkg/a/PKGBUILD":           "pkgname=a\npkgver=1\npkgrel=1\n",
		"pkg/replacement/PKGBUILD": "pkgname=replacement\npkgver=1\npkgrel=1\n",
	})
	e.sys.SetPackages("old")
	e.sys.SetRequires("a old")
	e.sys.SetMeta("replacement makedepends a", "replacement provides old", "replacement conflicts old", "a pkgdepends old")
	must(t, e.run("on", "-y", "builds"))
	if got := e.sys.Packages(); !slices.Equal(got, []string{"a", "replacement"}) {
		t.Fatalf("packages = %v\n%s", got, strings.Join(e.sys.Log(), "\n"))
	}
}

// When a later batch fails to build, the earlier ones stay installed and
// recorded; running the command again builds only what is left.
func TestOwnBuildLaterBatchFails(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	e.module("builds", "[packages]\nlocal = [\"consumer\", \"base\"]\n", map[string]string{
		"pkg/consumer/PKGBUILD": "pkgname=consumer\npkgver=1\npkgrel=1\n",
		"pkg/base/PKGBUILD":     "pkgname=base\npkgver=1\npkgrel=1\n",
	})
	e.sys.SetMeta("consumer makedepends base", "consumer makedepends missing")
	if err := e.run("on", "-y", "builds"); err == nil || !strings.Contains(err.Error(), "building consumer") {
		t.Fatalf("got %v", err)
	}
	if got := e.sys.Packages(); !slices.Equal(got, []string{"base"}) || e.hostModules() != nil {
		t.Fatalf("packages = %v, host modules = %v", got, e.hostModules())
	}
	if st := e.state(true); !slices.Equal(st.Owned[state.Local]["builds"], []string{"base"}) || st.Built["base"] == "" {
		t.Fatalf("base not recorded: %+v", st)
	}

	e.sys.SetMeta("consumer makedepends base")
	must(t, e.run("on", "-y", "builds"))
	if e.count("makepkg --syncdeps --rmdeps --force --clean --noconfirm in base") != 1 || e.count("pacman -U") != 2 {
		t.Fatal(strings.Join(e.sys.Log(), "\n"))
	}
	contains(t, e.sys.Packages(), "base", "consumer")
}

// An own build is installed with, or after, the pending own build its
// package depends on, even when that one has to wait for another batch.
func TestOwnBuildInstalledWithWhatItNeeds(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	e.module("builds", "[packages]\nlocal = [\"app\", \"lib\", \"tool\"]\n", map[string]string{
		"pkg/app/PKGBUILD":  "pkgname=app\npkgver=1\npkgrel=1\n",
		"pkg/lib/PKGBUILD":  "pkgname=lib\npkgver=1\npkgrel=1\n",
		"pkg/tool/PKGBUILD": "pkgname=tool\npkgver=1\npkgrel=1\n",
	})
	e.sys.SetMeta("app pkgdepends lib", "lib makedepends tool")
	must(t, e.run("on", "-y", "builds"))
	contains(t, e.sys.Packages(), "app", "lib", "tool")
	if e.count("pacman -U") != 2 {
		t.Fatal(strings.Join(e.sys.Log(), "\n"))
	}
}

// A forced rebuild of packages already built still builds them in order.
func TestOwnBuildRebuildKeepsOrder(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	e.module("builds", "[packages]\nlocal = [\"consumer\", \"base\"]\n", map[string]string{
		"pkg/consumer/PKGBUILD": "pkgname=consumer\npkgver=1\npkgrel=1\n",
		"pkg/base/PKGBUILD":     "pkgname=base\npkgver=1\npkgrel=1\n",
	})
	e.sys.SetMeta("consumer makedepends base")
	must(t, e.run("on", "-y", "builds"))
	e.sys.SetPackages("consumer")
	must(t, e.run("rebuild", "-y", "consumer", "base"))
	contains(t, e.sys.Packages(), "base", "consumer")
}

// The root stage reads the built packages: when one depends on something
// .SRCINFO didn't list and another member of its batch removes the only
// provider, it refuses before removing anything.
func TestOwnBuildBatchKeepsWhatItsPackagesNeed(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	e.module("builds", "[packages]\nlocal = [\"c\", \"r\"]\n", map[string]string{
		"pkg/c/PKGBUILD": "pkgname=c\npkgver=1\npkgrel=1\n",
		"pkg/r/PKGBUILD": "pkgname=r\npkgver=1\npkgrel=1\n",
	})
	e.sys.SetPackages("x")
	meta := []string{"x provides virt", "r conflicts x"}
	e.sys.SetMeta(meta...)

	a := e.app("")
	sudo := a.sudo
	a.sudo = func(args []string) error {
		// The built package depends on virt; the recipe's .SRCINFO didn't say.
		e.sys.SetMeta(append(meta, "c pkgdepends virt")...)
		return sudo(args)
	}
	err := a.run([]string{"on", "-y", "builds"})
	if err == nil || !strings.Contains(err.Error(), "c needs virt, which this batch would remove") {
		t.Fatalf("on = %v", err)
	}
	log := strings.Join(e.sys.Log(), "\n")
	if strings.Contains(log, "-Rdd") || strings.Contains(log, "pacman -U") {
		t.Fatalf("the batch ran:\n%s", log)
	}
	contains(t, e.sys.Packages(), "x")
}

// Adopted packages are marked explicitly installed in SystemTeardown before
// AUR or pacman removals run, so -Rns never orphans a package being taken over.
func TestRemovalCascadeKeepsAdopted(t *testing.T) {
	t.Run("AUR removal cascade to pacman adopt", func(t *testing.T) {
		e := newEnv(t)
		e.module("a", "[packages]\naur = [\"applet\"]\n", nil)
		must(t, e.run("on", "-y", "a"))
		e.sys.SetPackages(append(e.sys.Packages(), "foot")...)
		e.sys.SetDeps("foot")
		e.sys.SetRequires("applet foot")
		e.module("b", "conflicts = [\"a\"]\n[packages]\npacman = [\"foot\"]\n", nil)

		must(t, e.run("on", "-y", "b"))
		contains(t, e.sys.Packages(), "foot")
		lacks(t, e.sys.Packages(), "applet")
		lacks(t, e.sys.Deps(), "foot")
		contains(t, e.state(true).Owned[state.Pacman]["b"], "foot")
		must(t, e.run("plan"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Errorf("plan after on:\n%s", e.out.String())
		}
		must(t, e.run("doctor"))
	})

	t.Run("AUR-only adoption cascade with no pacman packages", func(t *testing.T) {
		e := newEnv(t)
		e.module("a", "[packages]\naur = [\"applet\"]\n", nil)
		must(t, e.run("on", "-y", "a"))
		e.sys.SetPackages(append(e.sys.Packages(), "helper")...)
		e.sys.SetDeps("helper")
		e.sys.SetRequires("applet helper")
		e.module("b", "conflicts = [\"a\"]\n[packages]\naur = [\"helper\"]\n", nil)

		must(t, e.run("on", "-y", "b"))
		contains(t, e.sys.Packages(), "helper")
		lacks(t, e.sys.Packages(), "applet")
		lacks(t, e.sys.Deps(), "helper")
		contains(t, e.state(false).Owned[state.AUR]["b"], "helper")
	})

	t.Run("pacman swap cascade to pacman adopt", func(t *testing.T) {
		e := newEnv(t)
		e.module("a", "[packages]\npacman = [\"sway\"]\n", nil)
		must(t, e.run("on", "-y", "a"))
		e.sys.SetPackages(append(e.sys.Packages(), "foot")...)
		e.sys.SetDeps("foot")
		e.sys.SetRequires("sway foot")
		e.module("b", "conflicts = [\"a\"]\n[packages]\npacman = [\"foot\"]\n", nil)

		must(t, e.run("on", "-y", "b"))
		contains(t, e.sys.Packages(), "foot")
		lacks(t, e.sys.Packages(), "sway")
		lacks(t, e.sys.Deps(), "foot")
		contains(t, e.state(true).Owned[state.Pacman]["b"], "foot")
	})
}

// AURRemove runs before Packages, so the plan counts what it removes as gone for
// conflicts and for what still needs a package. SystemTeardown skips conflict
// queries.
func TestAURRemoveProjectedInPackages(t *testing.T) {
	t.Run("conflicts and SystemTeardown skips conflict queries", func(t *testing.T) {
		e := newEnv(t)
		e.module("a", "[packages]\naur = [\"foo-git\", \"applet\", \"kept-aur\"]\n", map[string]string{
			"system/etc/a.conf": "a",
		})
		must(t, e.run("on", "-y", "a"))
		e.sys.SetPackages(append(e.sys.Packages(), "old", "stay")...)
		e.sys.SetRequires("applet old", "stay kept-aur")
		e.sys.SetMeta("foo conflicts foo-git", "foo conflicts old", "bar conflicts kept-aur")
		e.module("b", "conflicts = [\"a\"]\n[packages]\npacman = [\"foo\", \"bar\"]\n", nil)

		must(t, e.run("on", "-n", "b"))
		out := e.out.String()
		if strings.Contains(out, "x foo-git:") {
			t.Errorf("plan should not RemoveConflicting outgoing AUR pkg foo-git:\n%s", out)
		}
		if strings.Contains(out, "needed by applet") {
			t.Errorf("plan should strip outgoing AUR pkg applet from needed by:\n%s", out)
		}
		if !strings.Contains(out, "x kept-aur: conflicts with bar; needed by stay") {
			t.Errorf("plan should still RemoveConflicting kept-aur:\n%s", out)
		}

		// Wrap sudo to observe calls made specifically during SystemTeardown.
		a := e.app("")
		sudo := a.sudo
		var teardownLog []string
		a.sudo = func(args []string) error {
			before := len(e.sys.Log())
			err := sudo(args)
			if cmd, err := rootProtocol.Parse(args); err == nil && cmd.Op == "stage" && cmd.Operands[0] == strconv.Itoa(int(plan.SystemTeardown)) {
				teardownLog = append(teardownLog, e.sys.Log()[before:]...)
			}
			return err
		}
		must(t, a.run([]string{"on", "-y", "b"}))
		for _, line := range teardownLog {
			if strings.HasPrefix(line, "pacman -Si ") {
				t.Errorf("SystemTeardown ran conflict query %q", line)
			}
		}
		contains(t, e.sys.Packages(), "foo", "bar", "stay")
		lacks(t, e.sys.Packages(), "foo-git", "applet", "old", "kept-aur")
		must(t, e.run("plan"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Errorf("plan after on:\n%s", e.out.String())
		}
	})

	t.Run("RequiredBy and Kept with sole and shared AUR dependers", func(t *testing.T) {
		e := newEnv(t)
		e.module("a", "[packages]\naur = [\"applet\"]\npacman = [\"bar\", \"shared\"]\n", nil)
		must(t, e.run("on", "-y", "a"))
		e.sys.SetPackages(append(e.sys.Packages(), "steam")...)
		e.sys.SetRequires("applet bar", "applet shared", "steam shared")

		must(t, e.run("off", "-n", "a"))
		out := e.out.String()
		if !strings.Contains(out, "= shared: needed by steam\n") {
			t.Errorf("plan should omit outgoing applet from shared's needed by:\n%s", out)
		}
		if strings.Contains(out, "= bar:") {
			t.Errorf("plan should remove bar instead of keeping it:\n%s", out)
		}

		must(t, e.run("off", "-y", "a"))
		lacks(t, e.sys.Packages(), "applet", "bar")
		contains(t, e.sys.Packages(), "shared", "steam")
		contains(t, e.sys.Deps(), "shared")
		must(t, e.run("plan"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Errorf("plan after off:\n%s", e.out.String())
		}
	})

	t.Run("package owned in both pacman and AUR released together", func(t *testing.T) {
		e := newEnv(t)
		e.sys.SetPackages("dup")
		e.module("a", "[packages]\naur = [\"dup\"]\npacman = [\"dup\"]\n", nil)
		must(t, e.run("on", "-y", "a"))
		contains(t, e.state(true).Owned[state.Pacman]["a"], "dup")
		contains(t, e.state(false).Owned[state.AUR]["a"], "dup")

		must(t, e.run("off", "-y", "a"))
		lacks(t, e.sys.Packages(), "dup")
		if len(e.state(true).Owned) != 0 || len(e.state(false).Owned) != 0 {
			t.Errorf("state left behind: sys=%v usr=%v", e.state(true).Owned, e.state(false).Owned)
		}
	})
}

// Moving a package between pacman and AUR hands ownership over without
// uninstalling or demoting it to --asdeps.
func TestCrossKindPacmanAURHandOver(t *testing.T) {
	t.Run("AUR to pacman with outgoing depender (explicit and dep)", func(t *testing.T) {
		for _, dep := range []bool{false, true} {
			name := "explicit"
			if dep {
				name = "asdeps"
			}
			t.Run(name, func(t *testing.T) {
				e := newEnv(t)
				e.module("a", "[packages]\naur = [\"foo\"]\npacman = [\"bar\"]\n", nil)
				must(t, e.run("on", "-y", "a"))
				if dep {
					e.sys.SetDeps("foo")
				}
				e.sys.SetRequires("bar foo")
				e.module("b", "conflicts = [\"a\"]\n[packages]\npacman = [\"foo\"]\n", nil)

				must(t, e.run("on", "-y", "b"))
				contains(t, e.sys.Packages(), "foo")
				lacks(t, e.sys.Packages(), "bar")
				lacks(t, e.sys.Deps(), "foo")
				contains(t, e.state(true).Owned[state.Pacman]["b"], "foo")
				if len(e.state(false).Owned[state.AUR]) != 0 {
					t.Errorf("AUR state still owns: %v", e.state(false).Owned[state.AUR])
				}
				for _, line := range e.sys.Log() {
					if strings.Contains(line, "--asdeps") && strings.Contains(line, "foo") {
						t.Errorf("foo was demoted: %s", line)
					}
				}
			})
		}
	})

	t.Run("AUR to pacman with staying depender", func(t *testing.T) {
		e := newEnv(t)
		e.module("a", "[packages]\naur = [\"foo\"]\n", nil)
		must(t, e.run("on", "-y", "a"))
		e.sys.SetPackages(append(e.sys.Packages(), "stay")...)
		e.sys.SetRequires("stay foo")
		e.module("b", "conflicts = [\"a\"]\n[packages]\npacman = [\"foo\"]\n", nil)

		must(t, e.run("on", "-y", "b"))
		contains(t, e.sys.Packages(), "foo", "stay")
		lacks(t, e.sys.Deps(), "foo")
		contains(t, e.state(true).Owned[state.Pacman]["b"], "foo")
	})

	t.Run("mixed AUR removal and pacman hand-over", func(t *testing.T) {
		e := newEnv(t)
		e.module("a", "[packages]\naur = [\"applet\", \"foo\"]\n", nil)
		must(t, e.run("on", "-y", "a"))
		e.sys.SetRequires("applet foo")
		e.module("b", "conflicts = [\"a\"]\n[packages]\npacman = [\"foo\"]\n", nil)

		must(t, e.run("on", "-y", "b"))
		contains(t, e.sys.Packages(), "foo")
		lacks(t, e.sys.Packages(), "applet")
		lacks(t, e.sys.Deps(), "foo")
		contains(t, e.state(true).Owned[state.Pacman]["b"], "foo")
		if len(e.state(false).Owned[state.AUR]) != 0 {
			t.Errorf("AUR state still owns: %v", e.state(false).Owned[state.AUR])
		}
		for _, line := range e.sys.Log() {
			if strings.Contains(line, "-Rns") && strings.Contains(line, "foo") {
				t.Errorf("foo was passed to -Rns: %s", line)
			}
		}
	})

	t.Run("pacman to AUR unrequired and with staying depender", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			dep     bool
			staying bool
		}{
			{"explicit unrequired", false, false},
			{"asdeps with staying depender", true, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e := newEnv(t)
				e.module("a", "[packages]\npacman = [\"foo\"]\n", nil)
				must(t, e.run("on", "-y", "a"))
				if tc.dep {
					e.sys.SetDeps("foo")
				}
				if tc.staying {
					e.sys.SetPackages(append(e.sys.Packages(), "stay")...)
					e.sys.SetRequires("stay foo")
				}
				e.module("b", "conflicts = [\"a\"]\n[packages]\naur = [\"foo\"]\n", nil)

				must(t, e.run("on", "-y", "b"))
				contains(t, e.sys.Packages(), "foo")
				lacks(t, e.sys.Deps(), "foo")
				contains(t, e.state(false).Owned[state.AUR]["b"], "foo")
				if len(e.state(true).Owned[state.Pacman]) != 0 {
					t.Errorf("pacman state still owns: %v", e.state(true).Owned[state.Pacman])
				}
				for _, line := range e.sys.Log() {
					if strings.Contains(line, "--asdeps") && strings.Contains(line, "foo") {
						t.Errorf("foo was demoted: %s", line)
					}
				}
			})
		}
	})
}

// Cross-kind moves between local own builds and pacman/AUR succeed in one
// apply, keep the package explicit and owned, clear Built hashes when local
// ownership ends, and refuse simultaneous local + pacman/aur declarations.
func TestLocalCrossKindMoves(t *testing.T) {
	t.Run("local to pacman with outgoing AUR depender (explicit and asdeps)", func(t *testing.T) {
		for _, dep := range []bool{false, true} {
			name := "explicit"
			if dep {
				name = "asdeps"
			}
			t.Run(name, func(t *testing.T) {
				e := newEnv(t)
				t.Setenv("XDG_CACHE_HOME", "")
				e.module("a", "[packages]\nlocal = [\"foo\"]\naur = [\"applet\"]\n", map[string]string{
					"pkg/foo/PKGBUILD": "pkgname=foo\npkgver=1\npkgrel=1\n",
				})
				must(t, e.run("on", "-y", "a"))
				if dep {
					e.sys.SetDeps("foo")
				}
				e.sys.SetRequires("applet foo")
				e.module("b", "conflicts = [\"a\"]\n[packages]\npacman = [\"foo\"]\n", nil)

				must(t, e.run("on", "-y", "b"))
				out := e.out.String()
				if !strings.Contains(out, "sudo pacman -S foo") {
					t.Errorf("plan output missing pacman replacement caveat:\n%s", out)
				}
				contains(t, e.sys.Packages(), "foo")
				lacks(t, e.sys.Packages(), "applet")
				lacks(t, e.sys.Deps(), "foo")
				contains(t, e.state(true).Owned[state.Pacman]["b"], "foo")
				if len(e.state(true).Owned[state.Local]) != 0 || len(e.state(true).Built) != 0 {
					t.Errorf("local state not cleared: owned=%v built=%v", e.state(true).Owned[state.Local], e.state(true).Built)
				}
				must(t, e.run("plan"))
				if !strings.Contains(e.out.String(), "Nothing to do.") {
					t.Fatalf("expected clean plan, got:\n%s", e.out.String())
				}
				must(t, e.run("doctor"))
			})
		}
	})

	t.Run("local to aur with outgoing AUR depender and asdeps", func(t *testing.T) {
		e := newEnv(t)
		t.Setenv("XDG_CACHE_HOME", "")
		e.module("a", "[packages]\nlocal = [\"foo\"]\naur = [\"applet\"]\n", map[string]string{
			"pkg/foo/PKGBUILD": "pkgname=foo\npkgver=1\npkgrel=1\n",
		})
		must(t, e.run("on", "-y", "a"))
		e.sys.SetDeps("foo")
		e.sys.SetRequires("applet foo")
		e.module("b", "conflicts = [\"a\"]\n[packages]\naur = [\"foo\"]\n", nil)

		must(t, e.run("on", "-y", "b"))
		contains(t, e.sys.Packages(), "foo")
		lacks(t, e.sys.Packages(), "applet")
		lacks(t, e.sys.Deps(), "foo")
		contains(t, e.state(false).Owned[state.AUR]["b"], "foo")
		if len(e.state(true).Owned[state.Local]) != 0 || len(e.state(true).Built) != 0 {
			t.Errorf("local state not cleared: owned=%v built=%v", e.state(true).Owned[state.Local], e.state(true).Built)
		}
		must(t, e.run("plan"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Fatalf("expected clean plan, got:\n%s", e.out.String())
		}
		must(t, e.run("doctor"))
	})

	t.Run("mixed RemoveLocal and local to pacman clears both Built hashes and prints caveat", func(t *testing.T) {
		e := newEnv(t)
		t.Setenv("XDG_CACHE_HOME", "")
		e.module("a", "[packages]\nlocal = [\"foo\", \"bar\"]\n", map[string]string{
			"pkg/foo/PKGBUILD": "pkgname=foo\npkgver=1\npkgrel=1\n",
			"pkg/bar/PKGBUILD": "pkgname=bar\npkgver=1\npkgrel=1\n",
		})
		must(t, e.run("on", "-y", "a"))
		e.module("b", "conflicts = [\"a\"]\n[packages]\npacman = [\"foo\"]\n", nil)

		must(t, e.run("on", "-y", "b"))
		if out := e.out.String(); !strings.Contains(out, "sudo pacman -S foo") {
			t.Errorf("mixed RemoveLocal output missing caveat:\n%s", out)
		}
		contains(t, e.sys.Packages(), "foo")
		lacks(t, e.sys.Packages(), "bar")
		contains(t, e.state(true).Owned[state.Pacman]["b"], "foo")
		if len(e.state(true).Owned[state.Local]) != 0 || len(e.state(true).Built) != 0 {
			t.Errorf("local state not cleared: owned=%v built=%v", e.state(true).Owned[state.Local], e.state(true).Built)
		}
		must(t, e.run("doctor"))
	})

	t.Run("pacman to local with staying depender and stale Built hash", func(t *testing.T) {
		e := newEnv(t)
		t.Setenv("XDG_CACHE_HOME", "")
		pkg := "pkgname=foo\npkgver=1\npkgrel=1\n"
		e.module("a", "[packages]\npacman = [\"foo\"]\n", nil)
		must(t, e.run("on", "-y", "a"))
		e.sys.SetPackages(append(e.sys.Packages(), "stay")...)
		e.sys.SetRequires("stay foo")

		e.module("b", "conflicts = [\"a\"]\n[packages]\nlocal = [\"foo\"]\n", map[string]string{
			"pkg/foo/PKGBUILD": pkg,
		})
		// Plant a stale Built hash matching b's recipe (as an older arcus could leave behind).
		hash, err := module.RecipeHash(filepath.Join(e.home, ".config/arcus/modules/b/pkg/foo"))
		must(t, err)
		st := e.state(true)
		st.Built = map[string]string{"foo": hash}
		must(t, st.Save(filepath.Join(e.root, "var/lib/arcus/state.json")))

		must(t, e.run("on", "-y", "b"))
		contains(t, e.sys.Packages(), "foo", "stay")
		lacks(t, e.sys.Deps(), "foo")
		contains(t, e.state(true).Owned[state.Local]["b"], "foo")
		if e.state(true).Built["foo"] != hash {
			t.Errorf("Built[foo] = %q, want %q", e.state(true).Built["foo"], hash)
		}
		if len(e.state(true).Owned[state.Pacman]) != 0 {
			t.Errorf("pacman state still owns: %v", e.state(true).Owned[state.Pacman])
		}
		for _, line := range e.sys.Log() {
			if (strings.Contains(line, "-Rns") || strings.Contains(line, "--asdeps")) && strings.Contains(line, "foo") {
				t.Errorf("foo should not be removed or demoted: %s", line)
			}
		}
		must(t, e.run("plan"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Fatalf("expected clean plan, got:\n%s", e.out.String())
		}
		must(t, e.run("doctor"))
	})

	t.Run("aur to local with outgoing depender asdeps and failed makepkg keeps package", func(t *testing.T) {
		e := newEnv(t)
		t.Setenv("XDG_CACHE_HOME", "")
		e.module("a", "[packages]\naur = [\"foo\", \"applet\"]\n", nil)
		must(t, e.run("on", "-y", "a"))
		e.sys.SetDeps("foo")
		e.sys.SetRequires("applet foo")
		e.module("b", "conflicts = [\"a\"]\n[packages]\nlocal = [\"foo\"]\n", map[string]string{
			"pkg/foo/PKGBUILD": "pkgname=foo\npkgver=1\npkgrel=1\n",
		})

		// A failed build keeps foo installed and explicit; retrying converges.
		e.sys.Fail("makepkg")
		if err := e.run("on", "-y", "b"); err == nil {
			t.Fatal("on b succeeded despite failing makepkg")
		}
		contains(t, e.sys.Packages(), "foo")
		lacks(t, e.sys.Packages(), "applet")
		lacks(t, e.sys.Deps(), "foo")

		e.sys.Fail("")
		must(t, e.run("on", "-y", "b"))
		contains(t, e.sys.Packages(), "foo")
		lacks(t, e.sys.Deps(), "foo")
		contains(t, e.state(true).Owned[state.Local]["b"], "foo")
		if e.state(true).Built["foo"] == "" {
			t.Error("Built[foo] missing after successful retry")
		}
		if len(e.state(false).Owned[state.AUR]) != 0 {
			t.Errorf("AUR state still owns: %v", e.state(false).Owned[state.AUR])
		}
		must(t, e.run("plan"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Fatalf("expected clean plan, got:\n%s", e.out.String())
		}
		must(t, e.run("doctor"))
	})

	t.Run("protected package round-trips pacman to local to pacman cleanly", func(t *testing.T) {
		e := newEnv(t)
		t.Setenv("XDG_CACHE_HOME", "")
		e.sys.SetPackages("base", "aurlock")
		e.module("a", "[packages]\npacman = [\"aurlock\"]\n", nil)
		e.module("b", "conflicts = [\"a\"]\n[packages]\nlocal = [\"aurlock\"]\n", map[string]string{
			"pkg/aurlock/PKGBUILD": "pkgname=aurlock\npkgver=1\npkgrel=1\n",
		})
		must(t, os.WriteFile(filepath.Join(e.home, ".config/arcus/config.toml"), []byte("aur_helper = \"aurlock\"\n"), 0o644))
		must(t, e.run("on", "-y", "a"))

		must(t, e.run("on", "-y", "b"))
		contains(t, e.state(true).Owned[state.Local]["b"], "aurlock")
		if e.state(true).Built["aurlock"] == "" {
			t.Fatal("Built[aurlock] missing")
		}
		must(t, e.run("plan"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Fatalf("protected local must not rebuild on next apply:\n%s", e.out.String())
		}

		// Move protected local back to pacman: kept installed, Built cleared, stays explicit even if dep.
		e.sys.SetDeps("aurlock")
		e.module("c", "conflicts = [\"b\"]\n[packages]\npacman = [\"aurlock\"]\n", nil)
		must(t, e.run("on", "-y", "c"))
		contains(t, e.sys.Packages(), "aurlock")
		lacks(t, e.sys.Deps(), "aurlock")
		if len(e.state(true).Owned[state.Local]) != 0 || len(e.state(true).Built) != 0 {
			t.Errorf("local state not cleared for protected handover: owned=%v built=%v", e.state(true).Owned[state.Local], e.state(true).Built)
		}
		if len(e.state(true).Owned[state.Pacman]) != 0 {
			t.Errorf("protected pacman package should not be adopted: %v", e.state(true).Owned[state.Pacman])
		}
		must(t, e.run("plan"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Fatalf("expected clean plan after protected handover:\n%s", e.out.String())
		}
	})

	t.Run("legacy dual-owned AUR and local package survives outgoing AUR depender", func(t *testing.T) {
		e := newEnv(t)
		t.Setenv("XDG_CACHE_HOME", "")
		e.module("b", "[packages]\nlocal = [\"foo\"]\n", map[string]string{
			"pkg/foo/PKGBUILD": "pkgname=foo\npkgver=1\npkgrel=1\n",
		})
		must(t, e.run("on", "-y", "b"))
		// Seed legacy dual-ownership (pre-0.19.0 overlap): a owns foo + applet under AUR
		// while b already owns foo under Local with a matching Built hash, and foo is --asdeps.
		e.module("a", "[packages]\naur = [\"foo\", \"applet\"]\n", nil)
		must(t, os.WriteFile(filepath.Join(e.home, ".local/state/arcus/host.toml"), []byte("modules = [\"a\", \"b\"]\n"), 0o644))
		e.sys.SetPackages("foo", "applet")
		e.sys.SetDeps("foo")
		e.sys.SetRequires("applet foo")
		ust := e.state(false)
		ust.Own(state.AUR, "a", []string{"foo", "applet"})
		must(t, ust.Save(filepath.Join(e.home, ".local/state/arcus/state.json")))

		must(t, e.run("off", "-y", "a"))
		contains(t, e.sys.Packages(), "foo")
		lacks(t, e.sys.Packages(), "applet")
		lacks(t, e.sys.Deps(), "foo")
		contains(t, e.state(true).Owned[state.Local]["b"], "foo")
		if len(e.state(false).Owned[state.AUR]) != 0 {
			t.Errorf("AUR state still owns: %v", e.state(false).Owned[state.AUR])
		}
		must(t, e.run("plan"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Fatalf("expected clean plan, got:\n%s", e.out.String())
		}
		must(t, e.run("doctor"))
	})

	t.Run("multi-batch pacman to local replaces conflicting provides before later batch", func(t *testing.T) {
		e := newEnv(t)
		t.Setenv("XDG_CACHE_HOME", "")
		e.module("a", "[packages]\npacman = [\"base\", \"app\"]\n", nil)
		must(t, e.run("on", "-y", "a"))

		e.module("b", "conflicts = [\"a\"]\n[packages]\npacman = [\"util\"]\nlocal = [\"base\", \"app\"]\n", map[string]string{
			"pkg/base/PKGBUILD": "pkgname=base\npkgver=2\npkgrel=1\n",
			"pkg/app/PKGBUILD":  "pkgname=app\npkgver=1\npkgrel=1\n",
		})
		// Installed repo base provides old-api, own-build base drops it, and batch-2
		// app makedepends on base and conflicts with old-api.
		e.sys.SetMeta("app makedepends base", "app conflicts old-api")
		realPacman, err := exec.LookPath("pacman")
		must(t, err)
		wrapDir := t.TempDir()
		marker := filepath.Join(wrapDir, "base-replaced")
		script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = -Qi ]; then
  if [ ! -f %q ]; then
    %q "$@" | awk '/^Name[[:space:]]*:[[:space:]]*base$/{b=1} b && /^Provides[[:space:]]*:/{print "Provides        : old-api"; b=0; next} {print}'
    exit $?
  fi
fi
%q "$@"
rc=$?
if [ "$rc" -eq 0 ] && [ "$1" = -U ]; then
  case " $* " in */base-*.pkg.tar.*) touch %q ;; esac
fi
exit $rc
`, marker, realPacman, realPacman, marker)
		must(t, os.WriteFile(filepath.Join(wrapDir, "pacman"), []byte(script), 0o755))
		t.Setenv("PATH", wrapDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		must(t, e.run("on", "-y", "b"))
		contains(t, e.sys.Packages(), "base", "app", "util")
		contains(t, e.state(true).Owned[state.Local]["b"], "base", "app")
		contains(t, e.state(true).Owned[state.Pacman]["b"], "util")
		if e.count("pacman -U") != 2 {
			t.Errorf("expected two local batches, log:\n%s", strings.Join(e.sys.Log(), "\n"))
		}
		must(t, e.run("plan"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Fatalf("expected clean plan, got:\n%s", e.out.String())
		}
		must(t, e.run("doctor"))
	})

	t.Run("failed installLocal prunes pre-existing orphan Built before recording ownership", func(t *testing.T) {
		e := newEnv(t)
		t.Setenv("XDG_CACHE_HOME", "")
		e.module("b", "[packages]\nlocal = [\"foo\"]\n", map[string]string{
			"pkg/foo/PKGBUILD": "pkgname=foo\npkgver=1\npkgrel=1\n",
		})
		hash, err := module.RecipeHash(filepath.Join(e.home, ".config/arcus/modules/b/pkg/foo"))
		must(t, err)
		a := e.app("")
		must(t, a.load(&opts{}))
		// Build the cached package, then wrap pacman so -U installs foo and still fails.
		r := &system.Runner{Stdin: a.stdin, Stdout: a.stdout, Stderr: a.stderr, NoConfirm: true}
		step := plan.Step{Stage: plan.LocalPackages, Op: plan.InstallLocal, Module: "b", Names: []string{"foo"}, Recipe: hash}
		must(t, a.build(step, r))
		realPacman, err := exec.LookPath("pacman")
		must(t, err)
		wrapDir := t.TempDir()
		script := fmt.Sprintf(`#!/bin/sh
%q "$@"
rc=$?
if [ "$1" = -U ]; then exit 1; fi
exit $rc
`, realPacman)
		must(t, os.WriteFile(filepath.Join(wrapDir, "pacman"), []byte(script), 0o755))
		t.Setenv("PATH", wrapDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		st := &state.State{Built: map[string]string{"foo": hash}}
		err = a.installLocal(st, []plan.Step{step}, r, func() error { return nil })
		if err == nil {
			t.Fatal("installLocal succeeded despite failing pacman -U")
		}
		contains(t, st.Owned[state.Local]["b"], "foo")
		if len(st.Built) != 0 {
			t.Errorf("orphan Built not pruned before recording ownership: %v", st.Built)
		}
	})

	t.Run("doctor reports and fixes orphan Built alongside vanished local package", func(t *testing.T) {
		e := newEnv(t)
		t.Setenv("XDG_CACHE_HOME", "")
		e.module("m", "[packages]\nlocal = [\"vanished\"]\n", map[string]string{
			"pkg/vanished/PKGBUILD": "pkgname=vanished\npkgver=1\npkgrel=1\n",
		})
		must(t, e.run("on", "-y", "m"))
		// Remove vanished outside arcus and plant an unrelated orphan Built hash.
		e.sys.SetPackages()
		st := e.state(true)
		st.Built["orphan"] = strings.Repeat("a", 64)
		must(t, st.Save(filepath.Join(e.root, "var/lib/arcus/state.json")))

		err := e.run("doctor")
		if err == nil || !strings.Contains(err.Error(), "doctor found 3 problem(s)") {
			t.Fatalf("doctor err = %v\n%s", err, e.out.String())
		}
		out := e.out.String()
		for _, want := range []string{
			"own-build recipe hashes recorded with no owner: orphan",
			"local recorded as added by arcus are gone (removed outside arcus): vanished",
			"3 problem(s). 'arcus doctor --fix' applies the safe repairs.",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("doctor output missing %q:\n%s", want, out)
			}
		}

		// -fix fixes both state problems and reports matching counts (host drift remains until apply).
		err = e.run("doctor", "-fix")
		if err == nil || !strings.Contains(err.Error(), "1 problem(s) need attention") {
			t.Fatalf("doctor --fix err = %v\n%s", err, e.out.String())
		}
		fixOut := e.out.String()
		for _, want := range []string{
			"own-build recipe hashes recorded with no owner: orphan",
			"local recorded as added by arcus are gone (removed outside arcus): vanished",
			"3 problem(s), 2 fixed.",
		} {
			if !strings.Contains(fixOut, want) {
				t.Errorf("doctor --fix output missing %q:\n%s", want, fixOut)
			}
		}
		if got := strings.Count(fixOut, "forgot them"); got != 2 {
			t.Errorf("doctor --fix reported %d 'forgot them' lines, want 2:\n%s", got, fixOut)
		}
		if len(e.state(true).Built) != 0 || len(e.state(true).Owned[state.Local]) != 0 {
			t.Errorf("state after doctor --fix: owned=%v built=%v", e.state(true).Owned[state.Local], e.state(true).Built)
		}
	})

	t.Run("refuses simultaneous local and pacman or aur declarations", func(t *testing.T) {
		e := newEnv(t)
		e.module("a", "[packages]\nlocal = [\"foo\"]\n", map[string]string{
			"pkg/foo/PKGBUILD": "pkgname=foo\npkgver=1\npkgrel=1\n",
		})
		e.module("b", "[packages]\npacman = [\"foo\"]\n", nil)
		must(t, e.run("on", "-y", "a"))

		err := e.run("on", "-y", "b")
		if err == nil || !strings.Contains(err.Error(), "packages.local of module a and packages.pacman of module b") {
			t.Fatalf("err = %v", err)
		}
		if got := e.hostModules(); !slices.Equal(got, []string{"a"}) {
			t.Errorf("host modules changed on refusal: %v", got)
		}
	})
}

// exec-system never projects unexecuted AUR removals: if AURRemove has not run
// yet, invoking the Packages stage with the projected hash must refuse.
func TestExecSystemPackagesRefusesWithoutAURRemove(t *testing.T) {
	e := newEnv(t)
	e.module("a", "[packages]\naur = [\"foo-git\"]\n", nil)
	must(t, e.run("on", "-y", "a"))
	e.sys.SetMeta("foo conflicts foo-git")
	e.module("b", "conflicts = [\"a\"]\n[packages]\npacman = [\"foo\"]\n", nil)

	a := e.app("")
	must(t, a.load(&opts{}))
	in, err := a.input([]string{"b"})
	must(t, err)
	steps, err := a.plan(in, false, nil)
	must(t, err)
	pkgSteps := plan.Filter(steps, plan.Packages)
	for _, s := range pkgSteps {
		if s.Op == plan.RemoveConflicting {
			t.Fatalf("preview did not project out foo-git: %+v", pkgSteps)
		}
	}

	err = a.sudo(rootArgs("stage", strconv.Itoa(int(plan.Packages)), plan.Hash(pkgSteps), e.home,
		filepath.Join(e.home, ".config/arcus"), filepath.Join(e.home, ".cache/arcus"), filepath.Join(e.home, ".local/state/arcus"),
		"false", "false", "false", "local=", "rebuild=", "shown=", "b"))
	if err == nil || !strings.Contains(err.Error(), "changed since the plan was shown") {
		t.Fatalf("exec-system without AURRemove = %v", err)
	}
	lacks(t, e.sys.Packages(), "foo")
	contains(t, e.sys.Packages(), "foo-git")
}

func TestMvRefusesSymlinkedParentWithoutMovingDir(t *testing.T) {
	t.Run("home symlinked parent", func(t *testing.T) {
		e := newEnv(t)
		e.module("old", "", map[string]string{"home/sub/rc": "from old"})
		must(t, e.run("on", "-y", "old"))

		elsewhere := filepath.Join(t.TempDir(), "sub")
		must(t, os.Rename(filepath.Join(e.home, "sub"), elsewhere))
		must(t, os.Symlink(elsewhere, filepath.Join(e.home, "sub")))

		err := e.run("mv", "old", "new")
		if err == nil || !strings.Contains(err.Error(), "is a symlink") {
			t.Fatalf("mv = %v, want symlinked-parent refusal", err)
		}
		oldDir := filepath.Join(e.home, ".config", "arcus", "modules", "old")
		newDir := filepath.Join(e.home, ".config", "arcus", "modules", "new")
		if _, err := os.Stat(oldDir); err != nil {
			t.Fatalf("old module dir was moved despite refusal: %v", err)
		}
		if _, err := os.Lstat(newDir); !errors.Is(err, iofs.ErrNotExist) {
			t.Fatalf("new module dir appeared despite refusal: %v", err)
		}
		if got := e.hostModules(); !slices.Equal(got, []string{"old"}) {
			t.Errorf("host modules changed: %v", got)
		}
	})

	t.Run("system backup symlinked parent", func(t *testing.T) {
		e := newEnv(t)
		e.module("old", "", map[string]string{
			"home/rc":             "home old",
			"system/etc/sub/conf": "sys old",
		})
		e.module("top", "", map[string]string{"system/etc/sub/conf": "sys top"})
		must(t, e.run("on", "-y", "old"))
		must(t, e.run("on", "-y", "top"))

		elsewhere := filepath.Join(t.TempDir(), "sub")
		sysSub := filepath.Join(e.root, "etc", "sub")
		must(t, os.Rename(sysSub, elsewhere))
		must(t, os.Symlink(elsewhere, sysSub))

		err := e.run("mv", "old", "new")
		if err == nil || !strings.Contains(err.Error(), "is a symlink") {
			t.Fatalf("mv = %v, want system symlinked-parent refusal", err)
		}
		if strings.Contains(err.Error(), "run 'arcus doctor'") {
			t.Errorf("pre-flight refusal should not tell user to run doctor: %v", err)
		}
		oldDir := filepath.Join(e.home, ".config", "arcus", "modules", "old")
		if _, err := os.Stat(oldDir); err != nil {
			t.Fatalf("old module dir was moved despite system refusal: %v", err)
		}
		if got := e.state(false).Modules; !slices.Equal(got, []string{"old"}) {
			t.Errorf("user state changed despite system refusal: %v", got)
		}
		if got := e.hostModules(); !slices.Equal(got, []string{"old", "top"}) {
			t.Errorf("host modules changed: %v", got)
		}
	})

	t.Run("unwritable modules parent dir caught before system rename", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory mode bits")
		}
		e := newEnv(t)
		e.module("old", "", map[string]string{"system/etc/old.conf": "sys old"})
		must(t, e.run("on", "-y", "old"))

		modsDir := filepath.Join(e.home, ".config", "arcus", "modules")
		must(t, os.Chmod(modsDir, 0o555))
		t.Cleanup(func() { _ = os.Chmod(modsDir, 0o755) })

		if err := e.run("mv", "old", "new"); err == nil {
			t.Fatal("mv succeeded on read-only modules dir")
		}
		if got := e.state(true).Modules; !slices.Equal(got, []string{"old"}) {
			t.Errorf("system state renamed despite read-only modules dir: %v", got)
		}
	})
}

func TestHomeLinkRefusesDeployedFiles(t *testing.T) {
	t.Run("plan refuses link over deployed dir and never says move it away", func(t *testing.T) {
		e := newEnv(t)
		e.module("a", "", map[string]string{"home/.config/app/rc": "from a"})
		must(t, e.run("on", "-y", "a"))

		e.module("b", `links = { ".config/app" = "Sync/app" }`, nil)
		err := e.run("on", "-y", "b")
		if err == nil {
			t.Fatal("on b succeeded despite deployed files under .config/app")
		}
		if strings.Contains(err.Error(), "move it away") {
			t.Errorf("error led user into moving deployed dir: %v", err)
		}
		if got := e.hostModules(); !slices.Equal(got, []string{"a"}) {
			t.Errorf("host modules changed on refusal: %v", got)
		}
	})

	t.Run("swap turning off deployed module succeeds", func(t *testing.T) {
		e := newEnv(t)
		e.module("a", "", map[string]string{"home/.config/app/rc": "from a"})
		must(t, e.run("on", "-y", "a"))

		e.module("b", "conflicts = [\"a\"]\nlinks = { \".config/app\" = \"Sync/app\" }\n", nil)
		must(t, e.run("on", "-y", "b"))
		got, err := os.Readlink(filepath.Join(e.home, ".config/app"))
		must(t, err)
		if got != filepath.Join(e.home, "Sync/app") {
			t.Fatalf("link = %q", got)
		}
	})

	t.Run("runtime link guard refuses even when host dir is already gone", func(t *testing.T) {
		e := newEnv(t)
		e.module("alpha", "", map[string]string{"home/.config/app/rc": "from alpha"})
		must(t, e.run("on", "-y", "alpha"))
		must(t, os.RemoveAll(filepath.Join(e.home, ".config/app")))

		a := e.app("")
		must(t, a.load(&opts{}))
		err := a.link(&state.State{}, "b", ".config/app -> Sync/app")
		if err == nil || !strings.Contains(err.Error(), "alpha") || strings.Contains(err.Error(), "move it away") {
			t.Fatalf("link() = %v, want refusal naming module alpha", err)
		}
		if _, statErr := os.Lstat(filepath.Join(e.home, ".config/app")); !errors.Is(statErr, iofs.ErrNotExist) {
			t.Fatalf("link was created despite ledger entries: %v", statErr)
		}
	})
}

func TestUnitAlsoTeardown(t *testing.T) {
	writeUnit := func(e *env, user bool, name, content string) {
		t.Helper()
		dir := filepath.Join(e.root, "usr/lib/systemd/system")
		if user {
			dir = filepath.Join(e.root, "usr/lib/systemd/user")
		}
		must(t, os.MkdirAll(dir, 0o755))
		must(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}

	t.Run("one-way Also= re-enables staying unit without --now", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, false, "a.service", "[Install]\nWantedBy=multi-user.target\nAlso=b.service\n")
		writeUnit(e, false, "b.service", "[Install]\nWantedBy=multi-user.target\n")
		e.module("stay", "[units]\nsystem = [\"b.service\"]\n", nil)
		e.module("leave", "[units]\nsystem = [\"a.service\"]\nnow = true\n", nil)
		must(t, e.run("on", "-y", "stay"))
		must(t, e.run("on", "-y", "leave"))

		must(t, e.run("off", "-y", "leave"))
		if got := e.sys.Units(false); !slices.Equal(got, []string{"b.service"}) {
			t.Fatalf("enabled units after off = %v, want [b.service]", got)
		}
		if out := e.out.String(); !strings.Contains(out, "re-enable system units disabled with another unit: b.service") {
			t.Errorf("plan output missing re-enable step:\n%s", out)
		}
		for _, line := range e.sys.Log() {
			if strings.Contains(line, "enable --now b.service") {
				t.Errorf("re-enable must not pass --now: %s", line)
			}
		}
		must(t, e.run("apply", "-n"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Errorf("expected no-op apply after off, got:\n%s", e.out.String())
		}
	})

	t.Run("shared Also= keeps staying unit enabled", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, false, "a.service", "[Install]\nWantedBy=multi-user.target\nAlso=shared.socket\n")
		writeUnit(e, false, "m.service", "[Install]\nWantedBy=multi-user.target\nAlso=shared.socket\n")
		writeUnit(e, false, "shared.socket", "[Install]\nWantedBy=sockets.target\n")
		e.module("stay", "[units]\nsystem = [\"m.service\"]\n", nil)
		e.module("leave", "[units]\nsystem = [\"a.service\"]\n", nil)
		must(t, e.run("on", "-y", "stay"))
		must(t, e.run("on", "-y", "leave"))
		e.sys.SetUnits(false, append(e.sys.Units(false), "shared.socket")...)

		must(t, e.run("off", "-y", "leave"))
		if got := e.sys.Units(false); !slices.Equal(got, []string{"m.service", "shared.socket"}) {
			t.Fatalf("enabled units = %v, want [m.service shared.socket]", got)
		}
	})

	t.Run("mutual Also= cycle keeps leaving unit covered by staying module", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, false, "homed.service", "[Install]\nWantedBy=multi-user.target\nAlso=homed-activate.service\n")
		writeUnit(e, false, "homed-activate.service", "[Install]\nWantedBy=multi-user.target\nAlso=homed.service\n")
		e.module("stay", "[units]\nsystem = [\"homed.service\"]\n", nil)
		e.module("leave", "[units]\nsystem = [\"homed-activate.service\"]\nnow = true\n", nil)
		must(t, e.run("on", "-y", "stay"))
		must(t, e.run("on", "-y", "leave"))

		must(t, e.run("off", "-y", "leave"))
		if got := e.sys.Units(false); !slices.Equal(got, []string{"homed-activate.service", "homed.service"}) {
			t.Fatalf("enabled units = %v, want both kept", got)
		}
		out := e.out.String()
		if !strings.Contains(out, "keep system units of leave") || strings.Contains(out, "(and stop them)") {
			t.Errorf("unexpected plan description for kept-only disable:\n%s", out)
		}
		if len(e.state(true).Owned[state.SystemUnits]["leave"]) != 0 {
			t.Errorf("ownership of leave was not dropped: %v", e.state(true).Owned[state.SystemUnits])
		}
	})

	t.Run("bare template Also= restores staying instance and refuses unmanaged sibling", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, false, "parent.service", "[Install]\nWantedBy=multi-user.target\nAlso=worker@.service\n")
		writeUnit(e, false, "worker@.service", "[Install]\nWantedBy=multi-user.target\nDefaultInstance=def\n")
		e.module("stay", "[units]\nsystem = [\"worker@kept.service\"]\n", nil)
		e.module("leave", "[units]\nsystem = [\"parent.service\"]\n", nil)
		must(t, e.run("on", "-y", "stay"))
		must(t, e.run("on", "-y", "leave"))
		e.sys.SetUnits(false, append(e.sys.Units(false), "worker@def.service", "worker@hand.service")...)

		// Unmanaged non-default sibling refuses before mutating host file or units.
		err := e.run("off", "-y", "leave")
		if err == nil || !strings.Contains(err.Error(), "worker@hand.service") || !strings.Contains(err.Error(), "systemctl disable worker@hand.service") {
			t.Fatalf("err = %v, want unmanaged sibling refusal", err)
		}
		if got := e.hostModules(); !slices.Equal(got, []string{"stay", "leave"}) {
			t.Errorf("host modules changed on refusal: %v", got)
		}

		// Once unmanaged sibling is removed, staying instance is restored and default is disabled.
		e.sys.SetUnits(false, "parent.service", "worker@kept.service", "worker@def.service")
		must(t, e.run("off", "-y", "leave"))
		if got := e.sys.Units(false); !slices.Equal(got, []string{"worker@kept.service"}) {
			t.Fatalf("enabled units = %v, want [worker@kept.service]", got)
		}
	})

	t.Run("partial multi-owner disable failure still restores collateral", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, false, "a1.service", "[Install]\nWantedBy=multi-user.target\nAlso=b.service\n")
		writeUnit(e, false, "a2.service", "[Install]\nWantedBy=multi-user.target\n")
		writeUnit(e, false, "b.service", "[Install]\nWantedBy=multi-user.target\n")
		e.module("stay", "[units]\nsystem = [\"b.service\"]\n", nil)
		e.module("m1", "[units]\nsystem = [\"a1.service\"]\n", nil)
		e.module("m2", "requires = [\"m1\"]\n[units]\nsystem = [\"a2.service\"]\n", nil)
		must(t, e.run("on", "-y", "stay"))
		must(t, e.run("on", "-y", "m1"))
		must(t, e.run("on", "-y", "m2"))

		e.sys.FailDisable("a2.service")
		if err := e.run("off", "-y", "-f", "m1"); err == nil {
			t.Fatal("expected off to fail on a2.service")
		}
		if got := e.sys.Units(false); !slices.Contains(got, "b.service") {
			t.Fatalf("collateral b.service left disabled after partial failure: %v", got)
		}
	})

	t.Run("user scope Also= and module swap", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, true, "old.service", "[Install]\nWantedBy=default.target\nAlso=shared.service\n")
		writeUnit(e, true, "new.service", "[Install]\nWantedBy=default.target\nAlso=shared.service\n")
		writeUnit(e, true, "shared.service", "[Install]\nWantedBy=default.target\n")
		e.module("old", "[units]\nuser = [\"old.service\"]\n", nil)
		e.module("new", "conflicts = [\"old\"]\n[units]\nuser = [\"new.service\"]\n", nil)
		must(t, e.run("on", "-y", "old"))
		e.sys.SetUnits(true, "old.service", "shared.service")

		must(t, e.run("on", "-y", "new"))
		if got := e.sys.Units(true); !slices.Equal(got, []string{"new.service", "shared.service"}) {
			t.Fatalf("user units after swap = %v, want [new.service shared.service]", got)
		}
	})

	t.Run("refuses un-installable collateral before teardown", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, false, "a.service", "[Install]\nWantedBy=multi-user.target\nAlso=static.service\n")
		writeUnit(e, false, "static.service", "[Unit]\nDescription=no install\n")
		e.module("stay", "[units]\nsystem = [\"static.service\"]\n", nil)
		e.module("leave", "[units]\nsystem = [\"a.service\"]\n", nil)
		must(t, e.run("on", "-y", "stay"))
		must(t, e.run("on", "-y", "leave"))

		err := e.run("off", "-y", "leave")
		if err == nil || !strings.Contains(err.Error(), "no [Install] directives") {
			t.Fatalf("static collateral err = %v", err)
		}
		if got := e.hostModules(); !slices.Equal(got, []string{"stay", "leave"}) {
			t.Errorf("host modules changed on refusal: %v", got)
		}
	})

	t.Run("re-enable failure reports recovery command and preserves ownership", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, false, "a.service", "[Install]\nWantedBy=multi-user.target\nAlso=b.service\n")
		writeUnit(e, false, "b.service", "[Install]\nWantedBy=multi-user.target\n")
		e.module("stay", "[units]\nsystem = [\"b.service\"]\n", nil)
		e.module("leave", "[units]\nsystem = [\"a.service\"]\n", nil)
		must(t, e.run("on", "-y", "stay"))
		must(t, e.run("on", "-y", "leave"))

		e.sys.FailEnable("b.service")
		err := e.run("off", "-y", "leave")
		if err == nil || !strings.Contains(err.Error(), "systemctl enable b.service") {
			t.Fatalf("re-enable failure err = %v, want recovery command", err)
		}
		if got := e.state(true).Owned[state.SystemUnits]["leave"]; !slices.Equal(got, []string{"a.service"}) {
			t.Errorf("ownership reconciled despite re-enable failure: %v", got)
		}
	})

	t.Run("user home/-deployed unit reached via Also= survives off", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, true, "a.service", "[Install]\nWantedBy=default.target\nAlso=custom.service\n")
		e.module("stay", "", map[string]string{
			"home/.config/systemd/user/custom.service": "[Install]\nWantedBy=default.target\n",
		})
		e.module("leave", "[units]\nuser = [\"a.service\"]\n", nil)
		must(t, e.run("on", "-y", "stay"))
		must(t, e.run("on", "-y", "leave"))

		must(t, e.run("off", "-y", "leave"))
		p := filepath.Join(e.home, ".config/systemd/user/custom.service")
		if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
			t.Fatalf("custom.service did not survive Also= disable: fi=%v err=%v", fi, err)
		}
		must(t, e.run("doctor"))
	})
}

func TestHomeUserUnitCopies(t *testing.T) {
	t.Run("dropping unit from staying module keeps copy intact", func(t *testing.T) {
		e := newEnv(t)
		e.module("svc", "[units]\nuser = [\"foo.service\"]\n", map[string]string{
			"home/.config/systemd/user/foo.service": "[Install]\nWantedBy=default.target\n",
		})
		must(t, e.run("on", "-y", "svc"))
		e.module("svc", "", nil)
		must(t, e.run("apply", "-y"))
		lacks(t, e.sys.Units(true), "foo.service")
		p := filepath.Join(e.home, ".config/systemd/user/foo.service")
		if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
			t.Fatalf("foo.service missing after dropping [units].user: fi=%v err=%v", fi, err)
		}
		must(t, e.run("doctor"))
	})

	t.Run("stacked user unit copy survives lower off", func(t *testing.T) {
		e := newEnv(t)
		e.module("low", "[units]\nuser = [\"foo.service\"]\n", map[string]string{
			"home/.config/systemd/user/foo.service": "[Unit]\nDescription=low\n[Install]\nWantedBy=default.target\n",
		})
		e.module("high", "", map[string]string{
			"home/.config/systemd/user/foo.service": "[Unit]\nDescription=high\n[Install]\nWantedBy=default.target\n",
		})
		must(t, e.run("on", "-y", "low"))
		must(t, e.run("on", "-y", "high"))
		p := filepath.Join(e.home, ".config/systemd/user/foo.service")

		// Lower off disables the unit while high's live copy stays intact.
		must(t, e.run("off", "-y", "low"))
		lacks(t, e.sys.Units(true), "foo.service")
		if got, err := os.ReadFile(p); err != nil || !strings.Contains(string(got), "Description=high") {
			t.Fatalf("after off low: %q, %v", got, err)
		}
		must(t, e.run("doctor"))
	})

	t.Run("legacy KindLink user unit upgrades to KindCopy on apply", func(t *testing.T) {
		e := newEnv(t)
		e.module("legacy", "[units]\nuser = [\"legacy.service\"]\n", map[string]string{
			"home/.config/systemd/user/legacy.service": "[Install]\nWantedBy=default.target\n",
		})
		must(t, e.run("on", "-y", "legacy"))

		// Rewrite the deployed file and ledger to simulate a v0.14.0 KindLink deployment.
		p := filepath.Join(e.home, ".config/systemd/user/legacy.service")
		src := filepath.Join(e.home, ".config/arcus/modules/legacy/home/.config/systemd/user/legacy.service")
		must(t, os.Remove(p))
		must(t, os.Symlink(src, p))
		st := layer.NewHome(e.home, filepath.Join(e.home, ".local/state/arcus"), map[string]string{"legacy": filepath.Join(e.home, ".config/arcus/modules/legacy")})
		l, err := st.LoadLedger("legacy")
		must(t, err)
		l.Entries[0].Kind = layer.KindLink
		l.Entries[0].SHA256, l.Entries[0].Mode, l.Entries[0].UID, l.Entries[0].GID = "", "", 0, 0
		data, err := json.MarshalIndent(l, "", "  ")
		must(t, err)
		must(t, os.WriteFile(filepath.Join(e.home, ".local/state/arcus/ledger/legacy.json"), data, 0o644))

		must(t, e.run("plan"))
		if out := e.out.String(); !strings.Contains(out, "~ "+p) {
			t.Fatalf("plan on legacy link should restack:\n%s", out)
		}
		must(t, e.run("apply", "-y"))
		if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
			t.Fatalf("legacy unit after apply = %v, %v, want regular file copy", fi, err)
		}
		must(t, e.run("doctor"))
	})
}

func TestStarterConfigExamples(t *testing.T) {
	e := newEnv(t)
	cfgDir := filepath.Join(e.home, ".config/arcus")
	must(t, os.CopyFS(cfgDir, examples.FS))
	facts := machine.Facts{UEFI: true, Kernels: []string{"linux"}, Firmware: true, GRUB: true, Filesystems: []string{"btrfs", "vfat"}, Zram: true}
	must(t, facts.Write(filepath.Join(e.root, machine.Dir, machine.Name)))

	must(t, e.run("ls"))
	if out := e.out.String(); !strings.Contains(out, "desktop") || !strings.Contains(out, "sway") || !strings.Contains(out, "shell") {
		t.Fatalf("ls output missing starter entries:\n%s", out)
	}

	must(t, e.run("plan", "desktop"))
	if out := e.out.String(); !strings.Contains(out, "sway") || !strings.Contains(out, "deploy the home files of shell") || !strings.Contains(out, "deploy the home files of sway") {
		t.Fatalf("plan desktop output missing expected steps:\n%s", out)
	}

	must(t, e.run("on", "-y", "desktop"))
	for rel, modPath := range map[string]string{
		".inputrc":            filepath.Join(cfgDir, "modules/shell/home/.inputrc"),
		".config/sway/config": filepath.Join(cfgDir, "modules/sway/home/.config/sway/config"),
	} {
		got, err := os.Readlink(filepath.Join(e.home, rel))
		must(t, err)
		if got != modPath {
			t.Errorf("~/%s -> %q, want %q", rel, got, modPath)
		}
	}
	must(t, e.run("apply", "-n"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Fatalf("expected no-op apply after on desktop:\n%s", e.out.String())
	}
}

func TestDoctorRootOnlySystemDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory mode bits")
	}
	e := newEnv(t)
	dir := e.module("sec", "", map[string]string{
		"system/etc/sudoers.d/10-wheel": "%wheel ALL=(ALL) ALL\n",
	})
	must(t, e.run("on", "-y", "sec"))

	sudoersDir := filepath.Join(e.root, "etc/sudoers.d")
	must(t, os.Chmod(sudoersDir, 0o000))
	t.Cleanup(func() { _ = os.Chmod(sudoersDir, 0o755) })

	sudosBefore := e.sudos
	must(t, e.run("doctor"))
	if e.sudos != sudosBefore {
		t.Fatalf("read-only doctor called sudo (%d -> %d)", sudosBefore, e.sudos)
	}
	out := e.out.String()
	if !strings.Contains(out, "  · sec: ") || !strings.Contains(out, "cannot inspect without root") || !strings.Contains(out, "No problems found.") {
		t.Fatalf("doctor on root-only system dir:\n%s", out)
	}
	must(t, e.run("doctor", "-fix"))
	if e.sudos != sudosBefore {
		t.Fatalf("doctor --fix with notes only called sudo (%d -> %d)", sudosBefore, e.sudos)
	}

	// Source drift still fails doctor even while the host path is unreadable.
	src := filepath.Join(dir, "system/etc/sudoers.d/10-wheel")
	must(t, os.WriteFile(src, []byte("%wheel ALL=(ALL) NOPASSWD: ALL\n"), 0o644))
	if err := e.run("doctor"); err == nil {
		t.Fatalf("doctor missed source drift in root-only dir:\n%s", e.out.String())
	}
	if out := e.out.String(); !strings.Contains(out, "changed since deployment") || !strings.Contains(out, "  · sec: ") {
		t.Fatalf("doctor output missing drift or note:\n%s", out)
	}
	must(t, os.WriteFile(src, []byte("%wheel ALL=(ALL) ALL\n"), 0o644))

	// doctor --fix with a repairable system problem (an orphan system ledger)
	// repairs it as root and exits 0 when only root-only notes remain in the
	// unprivileged post-audit.
	e.module("orphan", "", map[string]string{"system/etc/orphan.conf": "x\n"})
	orphanDirs := map[string]string{"orphan": filepath.Join(e.home, ".config/arcus/modules/orphan")}
	must(t, layer.NewSystem(e.root, filepath.Join(e.root, "var/lib/arcus"), orphanDirs).Activate(context.Background(), "orphan", nil))
	a := e.app("")
	origSudo := a.sudo
	a.sudo = func(args []string) error {
		must(t, os.Chmod(sudoersDir, 0o755))
		defer func() { _ = os.Chmod(sudoersDir, 0o000) }()
		return origSudo(args)
	}
	e.out.Reset()
	if err := a.run([]string{"doctor", "-fix"}); err != nil {
		t.Fatalf("doctor --fix with root-only dir failed: %v\n%s", err, e.out.String())
	}
	if strings.Contains(e.out.String(), "what is left") {
		t.Fatalf("doctor --fix reported leftover system problems:\n%s", e.out.String())
	}
}

func TestRestackRootOnlyHashMatch(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory mode bits")
	}
	e := newEnv(t)
	dir := e.module("sec", "", map[string]string{
		"system/etc/base.conf": "base\n",
	})
	must(t, e.run("on", "-y", "sec"))

	// Host already has a file inside a root-only directory.
	sudoersDir := filepath.Join(e.root, "etc/sudoers.d")
	must(t, os.MkdirAll(sudoersDir, 0o755))
	must(t, os.WriteFile(filepath.Join(sudoersDir, "10-wheel"), []byte("host original\n"), 0o644))

	// Add the same path to the active module and lock the directory from the user.
	added := filepath.Join(dir, "system/etc/sudoers.d/10-wheel")
	must(t, os.MkdirAll(filepath.Dir(added), 0o755))
	must(t, os.WriteFile(added, []byte("from module\n"), 0o644))
	must(t, os.Chmod(sudoersDir, 0o000))
	t.Cleanup(func() { _ = os.Chmod(sudoersDir, 0o755) })

	// User plans with EACCES (+ line); root runs exec-system with directory visible (! line).
	a := e.app("")
	origSudo := a.sudo
	a.sudo = func(args []string) error {
		must(t, os.Chmod(sudoersDir, 0o755))
		return origSudo(args)
	}
	e.out.Reset()
	if err := a.run([]string{"apply", "-y"}); err != nil {
		t.Fatalf("apply with root-only restack replacement failed: %v\n%s", err, e.out.String())
	}
	if got := e.read("etc/sudoers.d/10-wheel"); got != "from module\n" {
		t.Errorf("deployed file = %q, want %q", got, "from module\n")
	}
	if got := e.read("etc/sudoers.d/.arcus/10-wheel/orig"); got != "host original\n" {
		t.Errorf("backup file = %q, want %q", got, "host original\n")
	}
}

func TestRestackPreFlightRefusesBeforeTeardown(t *testing.T) {
	t.Run("conflicting file added to active lower module fails at plan and apply leaving stack intact", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			setup   func(t *testing.T, e *env, aDir string)
			wantErr string
		}{
			{
				name: "symlinked parent",
				setup: func(t *testing.T, e *env, aDir string) {
					outside := filepath.Join(e.root, "outside")
					must(t, os.MkdirAll(outside, 0o755))
					must(t, os.Symlink(outside, filepath.Join(e.home, "sym")))
					must(t, os.MkdirAll(filepath.Join(aDir, "home/sym"), 0o755))
					must(t, os.WriteFile(filepath.Join(aDir, "home/sym/rc"), []byte("x\n"), 0o644))
				},
				wantErr: "is a symlink",
			},
			{
				name: "host directory",
				setup: func(t *testing.T, e *env, aDir string) {
					must(t, os.MkdirAll(filepath.Join(e.home, "dir"), 0o755))
					must(t, os.WriteFile(filepath.Join(aDir, "home/dir"), []byte("file\n"), 0o644))
				},
				wantErr: "host has a directory",
			},
			{
				name: "regular-file ancestor",
				setup: func(t *testing.T, e *env, aDir string) {
					must(t, os.WriteFile(filepath.Join(e.home, "reg"), []byte("file\n"), 0o644))
					must(t, os.MkdirAll(filepath.Join(aDir, "home/reg"), 0o755))
					must(t, os.WriteFile(filepath.Join(aDir, "home/reg/sub"), []byte("x\n"), 0o644))
				},
				wantErr: "is not a directory",
			},
			{
				name: "disallowed system path",
				setup: func(t *testing.T, e *env, aDir string) {
					must(t, os.MkdirAll(filepath.Join(aDir, "system/usr/bin"), 0o755))
					must(t, os.WriteFile(filepath.Join(aDir, "system/usr/bin/bad"), []byte("x\n"), 0o644))
				},
				wantErr: "outside the allowed directories",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e := newEnv(t)
				aDir := e.module("a", "", map[string]string{"home/a": "a\n", "system/etc/a": "sa\n"})
				e.module("b", "", map[string]string{"home/b": "b\n", "system/etc/b": "sb\n"})
				must(t, e.run("on", "-y", "a"))
				must(t, e.run("on", "-y", "b"))

				tc.setup(t, e, aDir)
				for _, args := range [][]string{{"plan"}, {"apply", "-y"}} {
					if err := e.run(args...); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
						t.Fatalf("%v err = %v, want %q", args, err, tc.wantErr)
					}
				}
				if got := e.state(false).Modules; !slices.Equal(got, []string{"a", "b"}) {
					t.Errorf("user stack mutated on refusal: %v", got)
				}
				if got := e.state(true).Modules; !slices.Equal(got, []string{"a", "b"}) {
					t.Errorf("system stack mutated on refusal: %v", got)
				}
				if got := e.read("home/u/a"); got != "a\n" {
					t.Errorf("home/u/a = %q", got)
				}
				if got := e.read("home/u/b"); got != "b\n" {
					t.Errorf("home/u/b = %q", got)
				}
			})
		}
	})

	t.Run("lower layer cannot claim directory or ancestor still deployed by returning upper layer", func(t *testing.T) {
		e := newEnv(t)
		aDir := e.module("a", "", map[string]string{"home/a": "a\n", "system/etc/a": "sa\n"})
		e.module("b", "", map[string]string{"home/dir/item": "item\n", "home/file": "f\n", "system/etc/file": "sf\n"})
		must(t, e.run("on", "-y", "a"))
		must(t, e.run("on", "-y", "b"))

		// Lower a adds file at b's directory.
		must(t, os.WriteFile(filepath.Join(aDir, "home/dir"), []byte("clash\n"), 0o644))
		if err := e.run("apply", "-y"); err == nil || !strings.Contains(err.Error(), "host has a directory") {
			t.Fatalf("lower file vs returning upper dir err = %v", err)
		}
		must(t, os.Remove(filepath.Join(aDir, "home/dir")))

		// Lower a adds dir/child below b's file (home link and system copy).
		must(t, os.MkdirAll(filepath.Join(aDir, "home/file"), 0o755))
		must(t, os.WriteFile(filepath.Join(aDir, "home/file/sub"), []byte("clash\n"), 0o644))
		if err := e.run("apply", "-y"); err == nil || !strings.Contains(err.Error(), "is not a directory") {
			t.Fatalf("lower child vs returning upper home file err = %v", err)
		}
		must(t, os.RemoveAll(filepath.Join(aDir, "home/file")))

		must(t, os.MkdirAll(filepath.Join(aDir, "system/etc/file"), 0o755))
		must(t, os.WriteFile(filepath.Join(aDir, "system/etc/file/sub"), []byte("clash\n"), 0o644))
		if err := e.run("apply", "-y"); err == nil || !strings.Contains(err.Error(), "is not a directory") {
			t.Fatalf("lower child vs returning upper system file err = %v", err)
		}
		if got := e.state(false).Modules; !slices.Equal(got, []string{"a", "b"}) {
			t.Errorf("user stack mutated: %v", got)
		}
		if got := e.state(true).Modules; !slices.Equal(got, []string{"a", "b"}) {
			t.Errorf("system stack mutated: %v", got)
		}
	})

	t.Run("kept module replaces held dir with file and unbacked file link with dir", func(t *testing.T) {
		e := newEnv(t)
		dir := e.module("a", "", map[string]string{"home/held/bar": "bar\n", "home/link": "link\n"})
		must(t, e.run("on", "-y", "a"))

		// Replace held/bar with file held, and link with link/sub.
		must(t, os.RemoveAll(filepath.Join(dir, "home/held")))
		must(t, os.WriteFile(filepath.Join(dir, "home/held"), []byte("now file\n"), 0o644))
		must(t, os.Remove(filepath.Join(dir, "home/link")))
		must(t, os.MkdirAll(filepath.Join(dir, "home/link"), 0o755))
		must(t, os.WriteFile(filepath.Join(dir, "home/link/sub"), []byte("nested\n"), 0o644))

		must(t, e.run("apply", "-y"))
		if strings.Contains(e.out.String(), filepath.Join(e.home, "held")+" (the file there is kept as a backup)") {
			t.Errorf("unexpected backup annotation for replaced held dir:\n%s", e.out.String())
		}
		if got := e.read("home/u/held"); got != "now file\n" {
			t.Errorf("held = %q", got)
		}
		if got := e.read("home/u/link/sub"); got != "nested\n" {
			t.Errorf("link/sub = %q", got)
		}
		must(t, e.run("doctor"))
	})

	t.Run("backed file link replaced by directory refuses as non-directory ancestor", func(t *testing.T) {
		e := newEnv(t)
		must(t, os.WriteFile(filepath.Join(e.home, "foo"), []byte("orig\n"), 0o644))
		dir := e.module("a", "", map[string]string{"home/foo": "from a\n"})
		must(t, e.run("on", "-y", "a"))

		must(t, os.Remove(filepath.Join(dir, "home/foo")))
		must(t, os.MkdirAll(filepath.Join(dir, "home/foo"), 0o755))
		must(t, os.WriteFile(filepath.Join(dir, "home/foo/bar"), []byte("nested\n"), 0o644))

		err := e.run("apply", "-y")
		if err == nil || !strings.Contains(err.Error(), "is not a directory") {
			t.Fatalf("backed foo -> foo/bar err = %v, want not-a-directory", err)
		}
		if strings.Contains(err.Error(), "arcus's own data") || strings.Contains(err.Error(), "remove it first") {
			t.Errorf("misleading error: %v", err)
		}
		if got := e.state(false).Modules; !slices.Equal(got, []string{"a"}) {
			t.Errorf("stack mutated: %v", got)
		}
	})

	t.Run("lower kept k1 drops held dir for upper kept k2 and new top module n", func(t *testing.T) {
		e := newEnv(t)
		k1 := e.module("k1", "", map[string]string{"home/d1/x": "x\n", "home/d2/y": "y\n"})
		k2 := e.module("k2", "", map[string]string{"home/keep": "k\n"})
		must(t, e.run("on", "-y", "k1"))
		must(t, e.run("on", "-y", "k2"))

		must(t, os.RemoveAll(filepath.Join(k1, "home/d1")))
		must(t, os.RemoveAll(filepath.Join(k1, "home/d2")))
		must(t, os.WriteFile(filepath.Join(k2, "home/d1"), []byte("from k2\n"), 0o644))
		e.module("n", "", map[string]string{"home/d2": "from n\n"})

		must(t, e.run("on", "-y", "n"))
		if got := e.read("home/u/d1"); got != "from k2\n" {
			t.Errorf("d1 = %q", got)
		}
		if got := e.read("home/u/d2"); got != "from n\n" {
			t.Errorf("d2 = %q", got)
		}
		must(t, e.run("doctor"))
	})

	t.Run("reordered stack with foreign directory succeeds under apply -f", func(t *testing.T) {
		e := newEnv(t)
		must(t, os.WriteFile(filepath.Join(e.home, "foo"), []byte("orig\n"), 0o644))
		e.module("a", "", map[string]string{"home/foo": "from a\n"})
		e.module("b", "", map[string]string{"home/foo": "from b\n"})
		must(t, e.run("on", "-y", "a"))
		must(t, e.run("on", "-y", "b"))

		// Replace live top deployment with a foreign directory and reorder [a, b] -> [b, a].
		must(t, os.Remove(filepath.Join(e.home, "foo")))
		must(t, os.MkdirAll(filepath.Join(e.home, "foo"), 0o755))
		must(t, os.WriteFile(filepath.Join(e.home, "foo/inside"), []byte("user\n"), 0o644))
		must(t, os.WriteFile(e.hostPath(), []byte("modules = [\"b\", \"a\"]\n"), 0o644))

		must(t, e.run("apply", "-y", "-f"))
		if got := e.read("home/u/foo"); got != "from a\n" {
			t.Errorf("foo = %q, want from a", got)
		}
		if got := e.read("home/u/.arcus/foo/foreign/inside"); got != "user\n" {
			t.Errorf("foreign aside = %q, want user", got)
		}
	})

	t.Run("moved deployed dir and symlinked .arcus preserve teardown symlink advice", func(t *testing.T) {
		e := newEnv(t)
		must(t, os.WriteFile(filepath.Join(e.home, "cfg"), []byte("orig\n"), 0o644))
		aDir := e.module("a", "", map[string]string{"home/sub/f": "f\n", "home/cfg": "cfg\n"})
		must(t, e.run("on", "-y", "a"))

		// Move deployed directory sub/ into module dir and symlink it back, plus add sub/g.
		moved := filepath.Join(aDir, "moved-sub")
		must(t, os.Rename(filepath.Join(e.home, "sub"), moved))
		must(t, os.Symlink(moved, filepath.Join(e.home, "sub")))
		must(t, os.WriteFile(filepath.Join(aDir, "home/sub/g"), []byte("g\n"), 0o644))

		err := e.run("apply", "-y")
		if err == nil || !strings.Contains(err.Error(), "make it a real directory again") {
			t.Fatalf("moved deployed dir err = %v, want teardown advice", err)
		}
		if strings.Contains(err.Error(), "remove it first") || strings.Contains(err.Error(), "arcus's own data") {
			t.Errorf("dangerous/wrong advice: %v", err)
		}

		// Restore sub/, then replace .arcus with a symlink to moved .arcus.
		must(t, os.Remove(filepath.Join(e.home, "sub")))
		must(t, os.Rename(moved, filepath.Join(e.home, "sub")))
		movedArcus := filepath.Join(e.root, "moved-arcus")
		must(t, os.Rename(filepath.Join(e.home, ".arcus"), movedArcus))
		must(t, os.Symlink(movedArcus, filepath.Join(e.home, ".arcus")))

		err = e.run("apply", "-y")
		if err == nil || !strings.Contains(err.Error(), "make it a real directory again") {
			t.Fatalf("symlinked .arcus err = %v, want teardown advice", err)
		}
		if strings.Contains(err.Error(), "remove it first") {
			t.Errorf("dangerous advice on symlinked .arcus: %v", err)
		}
	})
}

func TestMvRefusesLedgerAnomaliesAndKeepsRetry(t *testing.T) {
	t.Run("user orphan ledger refused without sudo and succeeds after doctor --fix", func(t *testing.T) {
		e := newEnv(t)
		must(t, os.MkdirAll(filepath.Dir(e.hostPath()), 0o755))
		must(t, os.WriteFile(e.hostPath(), []byte("modules = []\n"), 0o644))
		oldDir := e.module("old", "", map[string]string{"home/.oldrc": "from old\n"})
		dirs := map[string]string{"old": oldDir}
		must(t, layer.NewHome(e.home, filepath.Join(e.home, ".local/state/arcus"), dirs).Activate(context.Background(), "old", nil))

		sudosBefore := e.sudos
		err := e.run("mv", "old", "new")
		if err == nil || !strings.Contains(err.Error(), "doctor --fix") {
			t.Fatalf("mv with user orphan err = %v, want doctor --fix refusal", err)
		}
		if e.sudos != sudosBefore {
			t.Errorf("mv called sudo on user orphan (%d -> %d)", sudosBefore, e.sudos)
		}
		if _, err := os.Stat(oldDir); err != nil {
			t.Fatalf("old module dir was moved despite refusal: %v", err)
		}
		if _, err := os.Stat(filepath.Join(e.home, ".local/state/arcus/ledger/old.json")); err != nil {
			t.Fatalf("old orphan ledger vanished: %v", err)
		}

		must(t, e.run("doctor", "-fix"))
		must(t, e.run("mv", "old", "new"))
		if _, err := os.Stat(filepath.Join(filepath.Dir(oldDir), "new")); err != nil {
			t.Fatalf("new module dir missing after repair + mv: %v", err)
		}
	})

	t.Run("system orphan ledger and destination orphan refused before sudo", func(t *testing.T) {
		e := newEnv(t)
		must(t, os.MkdirAll(filepath.Dir(e.hostPath()), 0o755))
		must(t, os.WriteFile(e.hostPath(), []byte("modules = []\n"), 0o644))
		oldDir := e.module("old", "", map[string]string{"system/etc/old.conf": "old\n"})
		dirs := map[string]string{"old": oldDir}
		must(t, layer.NewSystem(e.root, filepath.Join(e.root, "var/lib/arcus"), dirs).Activate(context.Background(), "old", nil))

		sudosBefore := e.sudos
		if err := e.run("mv", "old", "new"); err == nil || !strings.Contains(err.Error(), "doctor --fix") {
			t.Fatalf("mv with system orphan err = %v, want doctor --fix refusal", err)
		}
		if e.sudos != sudosBefore {
			t.Errorf("mv called sudo on system orphan (%d -> %d)", sudosBefore, e.sudos)
		}
		if _, err := os.Stat(oldDir); err != nil {
			t.Fatalf("old module dir moved despite system orphan: %v", err)
		}

		// Destination-only orphan in the system half is also caught before sudo.
		must(t, e.run("doctor", "-fix"))
		dstDir := filepath.Join(e.home, ".config/arcus/modules/ghost")
		must(t, os.MkdirAll(filepath.Join(dstDir, "system/etc"), 0o755))
		must(t, os.WriteFile(filepath.Join(dstDir, "system/etc/ghost.conf"), []byte("g\n"), 0o644))
		must(t, layer.NewSystem(e.root, filepath.Join(e.root, "var/lib/arcus"), map[string]string{"ghost": dstDir}).Activate(context.Background(), "ghost", nil))
		must(t, os.RemoveAll(dstDir))

		sudosBefore = e.sudos
		if err := e.run("mv", "old", "ghost"); err == nil || !strings.Contains(err.Error(), "doctor --fix") {
			t.Fatalf("mv onto destination system orphan err = %v, want doctor --fix refusal", err)
		}
		if e.sudos != sudosBefore {
			t.Errorf("mv called sudo on destination system orphan (%d -> %d)", sudosBefore, e.sudos)
		}
	})

	t.Run("stale destination state and restack hold refused", func(t *testing.T) {
		e := newEnv(t)
		e.module("old", "", map[string]string{"home/.oldrc": "x\n"})
		e.module("stale", "[units]\nuser = [\"stale.service\"]\n", nil)
		must(t, e.run("on", "-y", "stale"))
		// Remove module directory and host entry without applying, leaving stale user state.
		must(t, os.RemoveAll(filepath.Join(e.home, ".config/arcus/modules/stale")))
		must(t, os.WriteFile(e.hostPath(), []byte("modules = []\n"), 0o644))

		if err := e.run("mv", "old", "stale"); err == nil || !strings.Contains(err.Error(), "still records resources") {
			t.Fatalf("mv onto stale user state err = %v", err)
		}

		// Active system hold ledger also refuses before sudo.
		e2 := newEnv(t)
		e2.module("old", "", map[string]string{"home/.oldrc": "x\n"})
		must(t, layer.NewSystem(e2.root, filepath.Join(e2.root, "var/lib/arcus"), nil).Hold())
		sudosBefore := e2.sudos
		if err := e2.run("mv", "old", "new"); err == nil || !strings.Contains(err.Error(), "doctor --fix") {
			t.Fatalf("mv with system hold err = %v, want doctor --fix refusal", err)
		}
		if e2.sudos != sudosBefore {
			t.Errorf("mv called sudo despite system hold (%d -> %d)", sudosBefore, e2.sudos)
		}
	})

	t.Run("documented root-first retry completes after fixing failure", func(t *testing.T) {
		e := newEnv(t)
		e.module("old", "", map[string]string{
			"home/.config/app/rc": "home old\n",
			"system/etc/old.conf": "sys old\n",
		})
		must(t, e.run("on", "-y", "old"))

		// Trigger a mid-mv failure right after exec-system mv succeeds:
		// swap home/.config/app into a symlink inside the sudo hook so the
		// second uh.layer.CheckRename fails after the system half is renamed.
		syncDir := filepath.Join(e.root, "sync-app")
		appDir := filepath.Join(e.home, ".config/app")
		a := e.app("")
		origSudo := a.sudo
		a.sudo = func(args []string) error {
			if err := origSudo(args); err != nil {
				return err
			}
			must(t, os.Rename(appDir, syncDir))
			return os.Symlink(syncDir, appDir)
		}
		e.out.Reset()
		if err := a.run([]string{"mv", "old", "new"}); err == nil || !strings.Contains(err.Error(), "re-run 'arcus mv old new'") {
			t.Fatalf("first mv err = %v, want retry advice", err)
		}

		// Restore appDir as a real directory and follow the retry instruction.
		must(t, os.Remove(appDir))
		must(t, os.Rename(syncDir, appDir))
		sudosBefore := e.sudos
		must(t, e.run("mv", "old", "new"))
		if e.sudos != sudosBefore {
			t.Errorf("retry unexpectedly invoked sudo again (%d -> %d)", sudosBefore, e.sudos)
		}
		if got := e.hostModules(); !slices.Equal(got, []string{"new"}) {
			t.Errorf("host modules after retry = %v, want [new]", got)
		}
		if got := e.state(false).Modules; !slices.Equal(got, []string{"new"}) {
			t.Errorf("user modules after retry = %v, want [new]", got)
		}
		if got := e.state(true).Modules; !slices.Equal(got, []string{"new"}) {
			t.Errorf("system modules after retry = %v, want [new]", got)
		}
		must(t, e.run("doctor"))
	})

	t.Run("stale system destination records refused", func(t *testing.T) {
		// Stale non-layer system package ownership under "stale" is refused when renaming an unrelated module onto it.
		e := newEnv(t)
		e.module("stale", "[packages]\npacman = [\"htop\"]\n", nil)
		must(t, e.run("on", "-y", "stale"))
		must(t, os.RemoveAll(filepath.Join(e.home, ".config/arcus/modules/stale")))
		must(t, os.WriteFile(e.hostPath(), []byte("modules = []\n"), 0o644))
		e.module("old", "", map[string]string{"home/.oldrc": "x\n"})
		if err := e.run("mv", "old", "stale"); err == nil || !strings.Contains(err.Error(), "still records resources") {
			t.Fatalf("mv onto stale system package state err = %v", err)
		}

		// Stale active system ledger in the same modules dir is refused even when old has a system/ dir.
		e2 := newEnv(t)
		e2.module("stale", "", map[string]string{"system/etc/stale.conf": "stale\n"})
		must(t, e2.run("on", "-y", "stale"))
		must(t, os.RemoveAll(filepath.Join(e2.home, ".config/arcus/modules/stale")))
		must(t, os.WriteFile(e2.hostPath(), []byte("modules = []\n"), 0o644))
		e2.module("old", "", map[string]string{"system/etc/old.conf": "old\n"})
		if err := e2.run("mv", "old", "stale"); err == nil || !strings.Contains(err.Error(), "still records resources") {
			t.Fatalf("mv off module onto stale active system ledger err = %v", err)
		}
		// Also when old is on and stale's file happens to share its path, as after an interrupted mv.
		must(t, os.WriteFile(e2.hostPath(), []byte("modules = [\"old\"]\n"), 0o644))
		e2.module("old", "", map[string]string{"system/etc/stale.conf": "old\n"})
		if err := e2.run("mv", "old", "stale"); err == nil || !strings.Contains(err.Error(), "still records resources") {
			t.Fatalf("mv of an unrelated module onto stale active system ledger err = %v", err)
		}

		// Host file already listing newName is refused.
		e3 := newEnv(t)
		e3.module("old", "", map[string]string{"home/.oldrc": "x\n"})
		must(t, os.MkdirAll(filepath.Dir(e3.hostPath()), 0o755))
		must(t, os.WriteFile(e3.hostPath(), []byte("modules = [\"taken\"]\n"), 0o644))
		if err := e3.run("mv", "old", "taken"); err == nil || !strings.Contains(err.Error(), "host file already lists") {
			t.Fatalf("mv onto name already in host.toml err = %v", err)
		}

		// Active system module renamed onto stale system state (inSystem && sst.Has(newName)) refused before sudo,
		// and renameHalf refuses st.Has(newName) directly as well.
		e5 := newEnv(t)
		e5.module("stale", "[packages]\npacman = [\"htop\"]\n", nil)
		oldDir5 := e5.module("old", "", map[string]string{"system/etc/old.conf": "old\n"})
		must(t, e5.run("on", "-y", "stale"))
		must(t, e5.run("on", "-y", "old"))
		must(t, os.RemoveAll(filepath.Join(e5.home, ".config/arcus/modules/stale")))
		must(t, os.WriteFile(e5.hostPath(), []byte("modules = [\"old\"]\n"), 0o644))
		sudosBefore := e5.sudos
		if err := e5.run("mv", "old", "stale"); err == nil || !strings.Contains(err.Error(), "still records resources") {
			t.Fatalf("mv active system module onto stale system state err = %v", err)
		}
		if e5.sudos != sudosBefore {
			t.Errorf("mv called sudo on inSystem && sst.Has(newName) (%d -> %d)", sudosBefore, e5.sudos)
		}
		a5 := e5.app("")
		must(t, a5.load(&opts{}))
		if err := a5.renameHalf(a5.systemHalf(), "old", "stale", oldDir5, filepath.Join(filepath.Dir(oldDir5), "stale")); err == nil || !strings.Contains(err.Error(), "still records resources") {
			t.Fatalf("renameHalf onto stale system state err = %v", err)
		}

		// User-half hold ledger is caught even when old has no user records (!inUser).
		e6 := newEnv(t)
		e6.module("old", "", map[string]string{"system/etc/old.conf": "old\n"})
		must(t, e6.run("on", "-y", "old"))
		must(t, layer.NewHome(e6.home, filepath.Join(e6.home, ".local/state/arcus"), nil).Hold())
		sudosBefore = e6.sudos
		if err := e6.run("mv", "old", "new"); err == nil || !strings.Contains(err.Error(), "doctor --fix") {
			t.Fatalf("mv with user hold and !inUser err = %v, want doctor --fix refusal", err)
		}
		if e6.sudos != sudosBefore {
			t.Errorf("mv called sudo despite user hold (%d -> %d)", sudosBefore, e6.sudos)
		}
	})
}

// moveHomeBackupToLegacy moves the backup of a module's one home file to a
// pre-0.17.0 sidecar path, which another module can still deploy at or under.
func moveHomeBackupToLegacy(t *testing.T, e *env, mod, legacyRel string) {
	t.Helper()
	lp := filepath.Join(e.home, ".local/state/arcus/ledger", mod+".json")
	raw, err := os.ReadFile(lp)
	must(t, err)
	var l layer.Ledger
	must(t, json.Unmarshal(raw, &l))
	dst := filepath.Join(e.home, legacyRel)
	must(t, os.Rename(l.Entries[0].Backup, dst))
	_ = os.Remove(filepath.Dir(l.Entries[0].Backup))
	_ = os.Remove(filepath.Dir(filepath.Dir(l.Entries[0].Backup)))
	l.Entries[0].Backup = dst
	out, err := json.MarshalIndent(&l, "", "  ")
	must(t, err)
	must(t, os.WriteFile(lp, out, 0o644))
}

func TestCrossModuleBackupCollision(t *testing.T) {
	t.Run("refuses deploying onto active module backup without removal advice", func(t *testing.T) {
		e := newEnv(t)
		outside := filepath.Join(e.root, "outside")
		must(t, os.MkdirAll(outside, 0o755))
		must(t, os.Symlink(outside, filepath.Join(e.home, "foo")))

		e.module("a", "", map[string]string{"home/foo": "from a\n"})
		e.module("b", "", map[string]string{"home/foo.orig/rc": "from b\n"})
		must(t, e.run("on", "-y", "a"))
		moveHomeBackupToLegacy(t, e, "a", "foo.orig")

		err := e.run("on", "-y", "b")
		if err == nil || !strings.Contains(err.Error(), "kept by a") {
			t.Fatalf("on b err = %v, want backup collision naming a", err)
		}
		if strings.Contains(err.Error(), "remove it first") {
			t.Errorf("on b gave removal advice:\n%v", err)
		}
		if got := e.hostModules(); !slices.Equal(got, []string{"a"}) {
			t.Errorf("host modules changed on refusal: %v", got)
		}
	})

	t.Run("conflicting swap off a frees symlink backup for b in one apply", func(t *testing.T) {
		e := newEnv(t)
		outside := filepath.Join(e.root, "outside")
		must(t, os.MkdirAll(outside, 0o755))
		must(t, os.Symlink(outside, filepath.Join(e.home, "foo")))

		e.module("a", "conflicts = [\"b\"]\n", map[string]string{"home/foo": "from a\n"})
		e.module("b", "conflicts = [\"a\"]\n", map[string]string{"home/foo.orig/rc": "from b\n"})
		must(t, e.run("on", "-y", "a"))
		moveHomeBackupToLegacy(t, e, "a", "foo.orig")

		must(t, e.run("on", "-y", "b"))
		if target, err := os.Readlink(filepath.Join(e.home, "foo")); err != nil || target != outside {
			t.Errorf("foo symlink after swap = %q, %v; want %q", target, err, outside)
		}
		if got := e.read("home/u/foo.orig/rc"); got != "from b\n" {
			t.Errorf("foo.orig/rc = %q, want from b", got)
		}
		must(t, e.run("doctor"))
	})

	t.Run("turning off lower layer while upper keeps spliced backup still refuses b", func(t *testing.T) {
		e := newEnv(t)
		must(t, os.WriteFile(filepath.Join(e.home, "foo"), []byte("host original\n"), 0o644))
		e.module("a", "", map[string]string{"home/foo": "from a\n"})
		e.module("c", "", map[string]string{"home/foo": "from c\n"})
		e.module("b", "", map[string]string{"home/foo.orig": "from b\n"})
		must(t, e.run("on", "-y", "a"))
		moveHomeBackupToLegacy(t, e, "a", "foo.orig")
		must(t, e.run("on", "-y", "c"))

		// Replace a with b while c stays on: a's foo.orig splices into c.
		must(t, os.WriteFile(e.hostPath(), []byte("modules = [\"c\", \"b\"]\n"), 0o644))
		if err := e.run("apply", "-y"); err == nil || !strings.Contains(err.Error(), "kept by c") {
			t.Fatalf("apply with spliced backup err = %v, want collision naming c", err)
		}
		if got := e.read("home/u/foo.orig"); got != "host original\n" {
			t.Errorf("spliced backup modified on refusal: %q", got)
		}
	})
}

func TestDoctorNotesForeignAsidesWithoutFailing(t *testing.T) {
	e := newEnv(t)
	e.module("p", "", map[string]string{
		"home/.rc":        "from p\n",
		"system/etc/p.cf": "from p\n",
	})
	must(t, e.run("on", "-y", "p"))

	// Edit both deployed files and force them off; both land in .arcus/<file>/foreign.
	must(t, os.Remove(filepath.Join(e.home, ".rc")))
	must(t, os.WriteFile(filepath.Join(e.home, ".rc"), []byte("edited home\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(e.root, "etc/p.cf"), []byte("edited sys\n"), 0o644))
	must(t, e.run("off", "-f", "-y", "p"))

	// Also plant a legacy .arcus-foreign file beside .rc.
	legacyAside := filepath.Join(e.home, ".rc.arcus-foreign")
	must(t, os.WriteFile(legacyAside, []byte("legacy edit\n"), 0o644))

	// doctor must exit 0 and surface all three as non-failing · notes.
	must(t, e.run("doctor"))
	out := e.out.String()
	for _, want := range []string{
		"· file moved aside by -f: " + filepath.Join(e.home, ".arcus/.rc/foreign"),
		"· file moved aside by -f: " + legacyAside,
		"· file moved aside by -f: " + filepath.Join(e.root, "etc/.arcus/p.cf/foreign"),
	} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "✗") {
		t.Errorf("doctor reported problems for foreign asides:\n%s", out)
	}

	// A dangling grouped backup IS a failing problem.
	stray := filepath.Join(e.home, ".arcus/.rc/orig")
	must(t, os.WriteFile(stray, []byte("stray\n"), 0o644))
	err := e.run("doctor")
	if err == nil {
		t.Fatalf("doctor exited 0 with dangling grouped backup:\n%s", e.out.String())
	}
	if !strings.Contains(e.out.String(), "✗ dangling backup "+stray) {
		t.Errorf("doctor missed dangling grouped backup %s:\n%s", stray, e.out.String())
	}
}

func TestIndirectAlsoOnlyUnits(t *testing.T) {
	writeUnit := func(e *env, user bool, name, content string) {
		t.Helper()
		dir := filepath.Join(e.root, "usr/lib/systemd/system")
		if user {
			dir = filepath.Join(e.root, "usr/lib/systemd/user")
		}
		must(t, os.MkdirAll(dir, 0o755))
		must(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}

	for _, tc := range []struct {
		name  string
		user  bool
		field string
	}{
		{"system", false, "system"},
		{"user", true, "user"},
	} {
		t.Run(tc.name+" lifecycle", func(t *testing.T) {
			e := newEnv(t)
			writeUnit(e, tc.user, "foo.service", "[Install]\nAlso=foo.socket foo-helper.timer\n")
			writeUnit(e, tc.user, "foo.socket", "[Install]\nWantedBy=sockets.target\n")
			writeUnit(e, tc.user, "foo-helper.timer", "[Install]\nWantedBy=timers.target\n")
			e.module("m", fmt.Sprintf("[units]\n%s = [\"foo.service\"]\n", tc.field), nil)

			must(t, e.run("on", "-y", "m"))
			if got := e.sys.Units(tc.user); !slices.Equal(got, []string{"foo-helper.timer", "foo.socket"}) {
				t.Fatalf("enabled after on = %v, want [foo-helper.timer foo.socket]", got)
			}
			must(t, e.run("plan"))
			if !strings.Contains(e.out.String(), "Nothing to do.") {
				t.Fatalf("expected clean plan after on, got:\n%s", e.out.String())
			}
			must(t, e.run("doctor"))

			// Disabling one Also= target outside arcus preserves ownership under
			// doctor --fix (doctorHost still flags the drift for apply, and doctorHalf
			// does not forget foo.service), and apply repairs it.
			e.sys.SetUnits(tc.user, "foo.socket")
			if err := e.run("doctor", "-fix"); err == nil {
				t.Fatalf("doctor --fix exited 0 while host drift remained:\n%s", e.out.String())
			}
			if out := e.out.String(); strings.Contains(out, "forgot them") || !strings.Contains(out, "run 'arcus apply'") {
				t.Fatalf("doctor --fix on partial disable unexpectedly pruned or missed drift:\n%s", out)
			}
			must(t, e.run("apply", "-y"))
			if got := e.sys.Units(tc.user); !slices.Equal(got, []string{"foo-helper.timer", "foo.socket"}) {
				t.Fatalf("enabled after repair apply = %v, want [foo-helper.timer foo.socket]", got)
			}
			must(t, e.run("plan"))
			if !strings.Contains(e.out.String(), "Nothing to do.") {
				t.Fatalf("expected clean plan after repair apply, got:\n%s", e.out.String())
			}
			must(t, e.run("doctor"))

			// Turning off after partial hand-disable still runs disable and cleans up remaining targets.
			e.sys.SetUnits(tc.user, "foo.socket")
			must(t, e.run("off", "-y", "m"))
			if got := e.sys.Units(tc.user); len(got) != 0 {
				t.Fatalf("enabled after off = %v, want empty", got)
			}
			must(t, e.run("plan"))
			if !strings.Contains(e.out.String(), "Nothing to do.") {
				t.Fatalf("expected clean plan after off, got:\n%s", e.out.String())
			}
			must(t, e.run("doctor"))

			// Disabling all targets outside arcus is reported as gone by doctor and pruned by -fix.
			must(t, e.run("on", "-y", "m"))
			e.sys.SetUnits(tc.user)
			if err := e.run("doctor"); err == nil || !strings.Contains(e.out.String(), "recorded as added by arcus are gone") {
				t.Fatalf("doctor after disabling all targets = %v:\n%s", err, e.out.String())
			}
			if err := e.run("doctor", "-fix"); err == nil || !strings.Contains(e.out.String(), "forgot them") {
				t.Fatalf("doctor --fix after disabling all targets = %v:\n%s", err, e.out.String())
			}
			// After pruning, turning off leaves nothing enabled and doctor clean.
			must(t, e.run("off", "-y", "m"))
			must(t, e.run("doctor"))
		})
	}

	t.Run("staying module owning Also= target survives indirect wrapper off", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, false, "foo.service", "[Install]\nAlso=shared.socket foo-only.timer\n")
		writeUnit(e, false, "shared.socket", "[Install]\nWantedBy=sockets.target\n")
		writeUnit(e, false, "foo-only.timer", "[Install]\nWantedBy=timers.target\n")
		e.module("stay", "[units]\nsystem = [\"shared.socket\"]\n", nil)
		e.module("leave", "[units]\nsystem = [\"foo.service\"]\nnow = true\n", nil)

		must(t, e.run("on", "-y", "stay"))
		must(t, e.run("on", "-y", "leave"))
		must(t, e.run("off", "-y", "leave"))

		if got := e.sys.Units(false); !slices.Equal(got, []string{"shared.socket"}) {
			t.Fatalf("enabled after off = %v, want [shared.socket]", got)
		}
		must(t, e.run("plan"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Fatalf("expected clean plan after off, got:\n%s", e.out.String())
		}
		must(t, e.run("doctor"))
	})

	t.Run("leaving direct unit pulling in staying Also=-only unit re-enables only its targets", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, false, "a.service", "[Install]\nWantedBy=multi-user.target\nAlso=wrap.service\n")
		writeUnit(e, false, "wrap.service", "[Install]\nAlso=leaf.socket\n")
		writeUnit(e, false, "leaf.socket", "[Install]\nWantedBy=sockets.target\n")
		e.module("stay", "[units]\nsystem = [\"wrap.service\"]\n", nil)
		e.module("leave", "[units]\nsystem = [\"a.service\"]\n", nil)

		must(t, e.run("on", "-y", "stay"))
		must(t, e.run("on", "-y", "leave"))
		must(t, e.run("off", "-y", "leave"))

		if got := e.sys.Units(false); !slices.Equal(got, []string{"leaf.socket"}) {
			t.Fatalf("enabled after off = %v, want [leaf.socket]", got)
		}
		if out := e.out.String(); !strings.Contains(out, "re-enable system units disabled with another unit: leaf.socket") {
			t.Errorf("plan output missing re-enable for leaf.socket:\n%s", out)
		}
		must(t, e.run("plan"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Fatalf("expected clean plan after off, got:\n%s", e.out.String())
		}
		must(t, e.run("doctor"))
	})

	t.Run("leaving unit pulling in externally linked staying Also=-only unit is refused", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, false, "a.service", "[Install]\nWantedBy=multi-user.target\nAlso=wrap.service\n")
		writeUnit(e, false, "leaf.socket", "[Install]\nWantedBy=sockets.target\n")
		extDir := filepath.Join(e.root, "opt/units")
		must(t, os.MkdirAll(extDir, 0o755))
		must(t, os.WriteFile(filepath.Join(extDir, "wrap.service"), []byte("[Install]\nAlso=leaf.socket\n"), 0o644))
		must(t, os.Symlink("/opt/units/wrap.service", filepath.Join(e.root, "etc/systemd/system/wrap.service")))
		e.module("stay", "[units]\nsystem = [\"wrap.service\"]\n", nil)
		e.module("leave", "[units]\nsystem = [\"a.service\"]\n", nil)

		must(t, e.run("on", "-y", "stay"))
		if got := e.sys.Units(false); !slices.Equal(got, []string{"leaf.socket"}) {
			t.Fatalf("stay enabled = %v, want only [leaf.socket] (wrap.service must be indirect)", got)
		}
		must(t, e.run("on", "-y", "leave"))

		if err := e.run("off", "-y", "leave"); err == nil || !strings.Contains(err.Error(), "linked unit file") {
			t.Fatalf("off leave with linked staying indirect unit err = %v, want linked unit file refusal", err)
		}
	})

	t.Run("bare template Also= pulling in externally linked staying indirect instance is refused", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, false, "a.service", "[Install]\nWantedBy=multi-user.target\nAlso=wrap@.service\n")
		writeUnit(e, false, "leaf.socket", "[Install]\nWantedBy=sockets.target\n")
		extDir := filepath.Join(e.root, "opt/units")
		must(t, os.MkdirAll(extDir, 0o755))
		must(t, os.WriteFile(filepath.Join(extDir, "wrap@.service"), []byte("[Install]\nAlso=leaf.socket\n"), 0o644))
		must(t, os.Symlink("/opt/units/wrap@.service", filepath.Join(e.root, "etc/systemd/system/wrap@.service")))
		e.module("stay", "[units]\nsystem = [\"wrap@two.service\"]\n", nil)
		e.module("leave", "[units]\nsystem = [\"a.service\"]\n", nil)

		must(t, e.run("on", "-y", "stay"))
		if got := e.sys.Units(false); !slices.Equal(got, []string{"leaf.socket"}) {
			t.Fatalf("stay enabled = %v, want only [leaf.socket] (wrap@two.service must be indirect)", got)
		}
		must(t, e.run("on", "-y", "leave"))

		if err := e.run("off", "-y", "leave"); err == nil || !strings.Contains(err.Error(), "linked unit file") {
			t.Fatalf("off leave with bare template reaching linked staying indirect instance err = %v, want linked unit file refusal", err)
		}

		// Still refused when all Also= targets of the staying instance are disabled.
		e.sys.SetUnits(false, "a.service")
		if err := e.run("off", "-y", "leave"); err == nil || !strings.Contains(err.Error(), "linked unit file") {
			t.Fatalf("off leave with disabled staying linked instance err = %v, want linked unit file refusal", err)
		}
	})

	t.Run("layer-deployed Also=-only unit with pre-enabled target settles in one on", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, false, "foo.socket", "[Install]\nWantedBy=sockets.target\n")
		e.sys.SetUnits(false, "foo.socket")
		e.module("m", "[units]\nsystem = [\"foo.service\"]\n", map[string]string{
			"system/usr/local/lib/systemd/system/foo.service": "[Install]\nAlso=foo.socket\n",
		})

		must(t, e.run("on", "-y", "m"))
		must(t, e.run("plan"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Fatalf("expected clean plan immediately after on, got:\n%s", e.out.String())
		}
		must(t, e.run("doctor"))
	})

	t.Run("pre-existing Also=-only unit with pre-enabled target is adopted", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, false, "foo.service", "[Install]\nAlso=foo.socket\n")
		writeUnit(e, false, "foo.socket", "[Install]\nWantedBy=sockets.target\n")
		e.sys.SetUnits(false, "foo.socket")
		e.module("m", "[units]\nsystem = [\"foo.service\"]\n", nil)

		must(t, e.run("on", "-y", "m"))
		must(t, e.run("plan"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Fatalf("expected clean plan after adopt, got:\n%s", e.out.String())
		}
		must(t, e.run("doctor"))
	})

	t.Run("failed Enable on partial wrapper records ownership for newly enabled target", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, false, "wrap.service", "[Install]\nAlso=a.socket b.socket c.socket\n")
		writeUnit(e, false, "a.socket", "[Install]\nWantedBy=sockets.target\n")
		writeUnit(e, false, "b.socket", "[Install]\nWantedBy=sockets.target\n")
		writeUnit(e, false, "c.socket", "[Install]\nWantedBy=sockets.target\n")
		e.sys.SetUnits(false, "a.socket")
		e.sys.FailEnable("c.socket")
		e.module("m", "[units]\nsystem = [\"wrap.service\"]\n", nil)

		if err := e.run("on", "-y", "m"); err == nil {
			t.Fatal("on m succeeded despite FailEnable(c.socket)")
		}
		if got := e.state(true).Owned[state.SystemUnits]["m"]; !slices.Equal(got, []string{"wrap.service"}) {
			t.Fatalf("system state owned = %v, want [wrap.service]", got)
		}
		if got := e.sys.Units(false); !slices.Equal(got, []string{"a.socket", "b.socket"}) {
			t.Fatalf("enabled after failed on = %v, want [a.socket b.socket]", got)
		}
	})
}

func TestDoctorDanglingUnitLinks(t *testing.T) {
	t.Run("reports system and user dangling links, ignores masks and relocated units, -fix leaves alone", func(t *testing.T) {
		e := newEnv(t)
		sysDir := filepath.Join(e.root, "etc/systemd/system")
		sysLib := filepath.Join(e.root, "usr/lib/systemd/system")
		userDir := filepath.Join(e.home, ".config/systemd/user")
		must(t, os.MkdirAll(filepath.Join(sysDir, "multi-user.target.wants"), 0o755))
		must(t, os.MkdirAll(sysLib, 0o755))

		// Working unit listed by an active module, with a relocated .wants target and alias (still enabled to systemd).
		must(t, os.WriteFile(filepath.Join(sysLib, "moved.service"), []byte("[Install]\nWantedBy=multi-user.target\n"), 0o644))
		must(t, os.Symlink("/old/moved.service", filepath.Join(sysDir, "multi-user.target.wants/moved.service")))
		must(t, os.Symlink("/etc/systemd/system/moved.service", filepath.Join(sysDir, "alias-moved.service")))
		e.module("base", "[units]\nsystem = [\"moved.service\"]\n", nil)
		must(t, e.run("on", "-y", "base"))

		// Masked unit with leftover .wants link (e.g. apt-get remove state): quiet.
		must(t, os.Symlink("/dev/null", filepath.Join(sysDir, "removed.service")))
		must(t, os.Symlink("/usr/lib/systemd/system/removed.service", filepath.Join(sysDir, "multi-user.target.wants/removed.service")))

		// Dangling system .wants link and dangling user top-level alias link: reported.
		sysLink := filepath.Join(sysDir, "multi-user.target.wants/gone.service")
		must(t, os.Symlink("/usr/lib/systemd/system/gone.service", sysLink))
		userLink := filepath.Join(userDir, "broken-alias.service")
		must(t, os.Symlink("/usr/lib/systemd/user/missing.service", userLink))

		err := e.run("doctor")
		if err == nil {
			t.Fatalf("doctor exited 0 with dangling unit symlinks:\n%s", e.out.String())
		}
		out := e.out.String()
		for _, want := range []string{
			"✗ dangling system unit symlink: " + sysLink + " -> /usr/lib/systemd/system/gone.service",
			"✗ dangling user unit symlink: " + userLink + " -> /usr/lib/systemd/user/missing.service",
			"    → remove broken symlinks by hand if no longer needed",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("doctor output missing %q:\n%s", want, out)
			}
		}
		if strings.Count(out, "remove broken symlinks by hand") != 1 {
			t.Errorf("expected exactly one dangling-symlink hint:\n%s", out)
		}
		for _, quiet := range []string{"removed.service", "moved.service"} {
			if strings.Contains(out, quiet) {
				t.Errorf("doctor unexpectedly reported %s:\n%s", quiet, out)
			}
		}

		// -fix must not remove dangling symlinks.
		if err := e.run("doctor", "-fix"); err == nil {
			t.Fatalf("doctor --fix exited 0 with dangling unit symlinks:\n%s", e.out.String())
		}
		for _, p := range []string{sysLink, userLink} {
			if _, err := os.Lstat(p); err != nil {
				t.Errorf("doctor --fix removed %s: %v", p, err)
			}
		}
	})

	for _, dir := range []string{unitEtc, "system/usr/local/lib/systemd/system/"} { // the second one goes with its file
		t.Run("an alias made for a module's file in "+dir+", now the package's", func(t *testing.T) {
			e := newEnv(t)
			e.sys.RealSystemctl()
			unit := e.systemUnit("s.service", service+"Alias=x.service\n", 0o644)
			e.module("b", unitList("system", "s.service"), nil)
			e.module("over", "", map[string]string{dir + "s.service": service + "Alias=x.service\n"})
			for _, args := range [][]string{{"on", "-y", "over"}, {"on", "-y", "b"}, {"off", "-y", "over"}, {"doctor"}} {
				must(t, e.run(args...))
			}
			must(t, os.Remove(unit))
			if err := e.run("doctor"); err == nil || !strings.Contains(e.out.String(), "system/x.service -> ") {
				t.Errorf("doctor without the package's file: %v\n%s", err, e.out.String())
			}
		})
	}

	t.Run("runs even when host.toml is invalid", func(t *testing.T) {
		e := newEnv(t)
		must(t, os.MkdirAll(filepath.Dir(e.hostPath()), 0o755))
		must(t, os.WriteFile(e.hostPath(), []byte("modules = [\n"), 0o644))
		sysLink := filepath.Join(e.root, "etc/systemd/system/multi-user.target.wants/gone.service")
		must(t, os.MkdirAll(filepath.Dir(sysLink), 0o755))
		must(t, os.Symlink("/usr/lib/systemd/system/gone.service", sysLink))

		if err := e.run("doctor"); err == nil {
			t.Fatalf("doctor exited 0:\n%s", e.out.String())
		}
		want := "✗ dangling system unit symlink: " + sysLink + " -> /usr/lib/systemd/system/gone.service"
		if !strings.Contains(e.out.String(), want) {
			t.Errorf("doctor missed dangling link with invalid host.toml:\n%s", e.out.String())
		}
	})
}

func TestOwnDataExpandedAndDirsLinksHardening(t *testing.T) {
	t.Run("home module cannot deploy into cache or config", func(t *testing.T) {
		e := newEnv(t)
		e.module("poison", "", map[string]string{
			"home/.cache/arcus/pkg/foo/0123456789abcdef/foo-1-1-x86_64.pkg.tar.zst": "fake",
		})
		if err := e.run("on", "-y", "poison"); err == nil || !strings.Contains(err.Error(), "arcus's own data") {
			t.Fatalf("on poison (cache) = %v, want OwnData refusal", err)
		}
		e.module("cfg", "", map[string]string{
			"home/.config/arcus/config.toml": "aur_helper = \"paru\"\n",
		})
		if err := e.run("on", "-y", "cfg"); err == nil || !strings.Contains(err.Error(), "arcus's own data") {
			t.Fatalf("on cfg (config) = %v, want OwnData refusal", err)
		}
	})

	t.Run("system module cannot deploy into machine dir or running binary", func(t *testing.T) {
		e := newEnv(t)
		e.module("mach", "", map[string]string{
			"system/etc/arcus/modules/evil/module.toml": "",
		})
		if err := e.run("on", "-y", "mach"); err == nil || !strings.Contains(err.Error(), "arcus's own data") {
			t.Fatalf("on mach = %v, want OwnData refusal", err)
		}

		exePath := filepath.Join(e.root, "usr/local/bin/arcus")
		must(t, os.MkdirAll(filepath.Dir(exePath), 0o755))
		must(t, os.WriteFile(exePath, []byte("bin"), 0o755))
		e.module("binover", "", map[string]string{
			"system/usr/local/bin/arcus": "trojan",
		})
		e.module("sibling", "", map[string]string{
			"system/usr/local/bin/other": "ok",
		})
		a := e.app("")
		a.exe = func() (string, error) { return exePath, nil }
		if err := a.run([]string{"on", "-y", "binover"}); err == nil || !strings.Contains(err.Error(), "arcus's own data") {
			t.Fatalf("on binover = %v, want OwnData refusal", err)
		}
		a = e.app("")
		a.exe = func() (string, error) { return exePath, nil }
		must(t, a.run([]string{"on", "-y", "sibling"}))
	})

	t.Run("dirs and links reject OwnData but allow link targets inside modules and ancestor dirs", func(t *testing.T) {
		e := newEnv(t)
		// Symlink ~/.config/arcus -> ~/builds/dot/config/arcus like a dotfiles checkout.
		realCfg := filepath.Join(e.home, "builds/dot/config/arcus")
		must(t, os.MkdirAll(filepath.Join(realCfg, "modules"), 0o755))
		cfgLink := filepath.Join(e.home, ".config/arcus")
		must(t, os.RemoveAll(cfgLink))
		must(t, os.MkdirAll(filepath.Dir(cfgLink), 0o755))
		must(t, os.Symlink(realCfg, cfgLink))

		e.module("baddir", "dirs = [\".cache/arcus/pkg\"]\n", nil)
		if err := e.run("on", "-y", "baddir"); err == nil || !strings.Contains(err.Error(), "arcus's own data") {
			t.Fatalf("on baddir = %v, want OwnData refusal", err)
		}
		e.module("badlink", "links = { \".local/state/arcus/x\" = \"Sync/x\" }\n", nil)
		if err := e.run("on", "-y", "badlink"); err == nil || !strings.Contains(err.Error(), "arcus's own data") {
			t.Fatalf("on badlink = %v, want OwnData refusal", err)
		}
		e.module("anclink", "links = { \".config\" = \"Sync/cfg\" }\n", nil)
		if err := e.run("on", "-y", "anclink"); err == nil || !strings.Contains(err.Error(), "arcus's own data") {
			t.Fatalf("on anclink = %v, want OwnData ancestor refusal", err)
		}

		// dirs = ["builds"] (ancestor of resolved Config) and link targeting inside a module stay allowed.
		e.module("ok", "dirs = [\"builds\"]\nlinks = { \"Documents/patches\" = \".config/arcus/modules/ok/patches\" }\n", nil)
		must(t, e.run("on", "-y", "ok"))
		must(t, e.run("plan"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Fatalf("plan after on ok:\n%s", e.out.String())
		}
	})

	t.Run("symlinked and real home dirs converge, pass doctor, and off leaves symlink intact", func(t *testing.T) {
		e := newEnv(t)
		target := filepath.Join(t.TempDir(), "Music")
		must(t, os.MkdirAll(target, 0o755))
		music := filepath.Join(e.home, "Music")
		must(t, os.Symlink(target, music))
		e.module("m", "dirs = [\"Music\", \"Videos\"]\n", nil)

		must(t, e.run("on", "-y", "m"))
		must(t, e.run("plan"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Fatalf("plan did not converge on symlinked home dir:\n%s", e.out.String())
		}
		must(t, e.run("doctor"))
		if !strings.Contains(e.out.String(), "No problems found.") {
			t.Fatalf("doctor flagged symlinked home dir:\n%s", e.out.String())
		}
		must(t, e.run("off", "-y", "m"))
		if got, err := os.Readlink(music); err != nil || got != target {
			t.Fatalf("off modified symlinked home dir: readlink = %q, %v", got, err)
		}
		if _, err := os.Lstat(filepath.Join(e.home, "Videos")); !os.IsNotExist(err) {
			t.Fatalf("off did not remove empty real dir Videos: %v", err)
		}
	})
}

func TestSystemLayerDigestAndPlanOutputAndOwnBuildStaging(t *testing.T) {
	t.Run("new system layer lists added files and rejects post-confirmation tamper", func(t *testing.T) {
		e := newEnv(t)
		e.module("m", "", map[string]string{"system/etc/app.conf": "v1\n"})
		must(t, e.run("plan", "m"))
		wantHost := filepath.Join(e.root, "etc/app.conf")
		if !strings.Contains(e.out.String(), "+ "+wantHost) {
			t.Fatalf("plan missing new system file line:\n%s", e.out.String())
		}

		// Tampering with system/etc/app.conf after confirmation (before root runs)
		// must fail the root hash check.
		a := e.app("y\n")
		origSudo := a.sudo
		a.sudo = func(args []string) error {
			must(t, os.WriteFile(filepath.Join(e.home, ".config/arcus/modules/m/system/etc/app.conf"), []byte("tampered\n"), 0o644))
			return origSudo(args)
		}
		if err := a.run([]string{"on", "m"}); err == nil || !strings.Contains(err.Error(), "changed since the plan was shown") {
			t.Fatalf("on m with tampered system file = %v, want hash mismatch", err)
		}
		if _, err := os.Lstat(wantHost); err == nil {
			t.Fatal("tampered system file was deployed")
		}
	})

	t.Run("ActivateVerified refuses mismatched digest before mutating disk", func(t *testing.T) {
		e := newEnv(t)
		e.module("m", "", map[string]string{"system/etc/app.conf": "v1\n"})
		a := e.app("")
		must(t, a.load(&opts{}))
		sh := a.systemHalf()
		if err := sh.layer.ActivateVerified(t.Context(), "m", nil, "0000000000000000000000000000000000000000000000000000000000000000"); err == nil || !strings.Contains(err.Error(), "changed since the plan was shown") {
			t.Fatalf("ActivateVerified(bad digest) = %v", err)
		}
		if _, err := os.Lstat(filepath.Join(e.root, "etc/app.conf")); err == nil {
			t.Fatal("ActivateVerified mutated disk despite digest mismatch")
		}
	})

	t.Run("stage 6 stages own-build archive under system state and refuses symlinks", func(t *testing.T) {
		e := newEnv(t)
		e.module("m", "[packages]\nlocal = [\"foo\"]\n", map[string]string{
			"pkg/foo/PKGBUILD": "pkgname=foo\npkgver=1\npkgrel=1\n",
		})
		must(t, e.run("on", "-y", "m"))
		// Fake pacman log must record -U installing from the staged path under var/lib/arcus, not .cache/arcus.
		logData, err := os.ReadFile(filepath.Join(e.sys.Dir, "log"))
		must(t, err)
		var installLine string
		for line := range strings.Lines(string(logData)) {
			if strings.Contains(line, "pacman -U ") {
				installLine = line
			}
		}
		if !strings.Contains(installLine, filepath.Join(e.root, "var/lib/arcus/.stage/")) {
			t.Fatalf("pacman -U did not install from root staging dir: %q", installLine)
		}
		// Staging dir must be cleaned up after stage 6.
		if _, err := os.Lstat(filepath.Join(e.root, "var/lib/arcus/.stage")); !os.IsNotExist(err) {
			t.Fatalf("leftover staging dir: %v", err)
		}

		// Replacing cached archive with a symlink must be refused by stage 6.
		must(t, e.run("off", "-y", "m"))
		recipe, err := module.RecipeHash(filepath.Join(e.home, ".config/arcus/modules/m/pkg/foo"))
		must(t, err)
		pkgDir := filepath.Join(e.home, ".cache/arcus/pkg/foo", recipe[:16])
		matches, _ := filepath.Glob(filepath.Join(pkgDir, "*.pkg.tar.*"))
		if len(matches) != 1 {
			t.Fatalf("cached archives = %v", matches)
		}
		outside := filepath.Join(t.TempDir(), "evil.pkg.tar.zst")
		must(t, os.WriteFile(outside, []byte("evil"), 0o644))
		must(t, os.Remove(matches[0]))
		must(t, os.Symlink(outside, matches[0]))
		if err := e.run("on", "-y", "m"); err == nil || !strings.Contains(err.Error(), "staging foo") {
			t.Fatalf("on m with symlinked cached archive = %v, want staging refusal", err)
		}
	})
}

func TestExecSystemHardening(t *testing.T) {
	t.Run("root env scrub allowlist", func(t *testing.T) {
		env := map[string]string{
			"SUDO_USER":         "alice",
			"SUDO_UID":          "1000",
			"SUDO_GID":          "1000",
			"TERM":              "xterm-256color",
			"LANG":              "en_US.UTF-8",
			"LC_TIME":           "C",
			"TZ":                "UTC",
			"NO_COLOR":          "1",
			"http_proxy":        "http://proxy.internal:8080",
			"HTTPS_PROXY":       "http://proxy.internal:8080",
			"no_proxy":          "localhost,127.0.0.1",
			"PATH":              "/tmp/evil:/usr/bin",
			"HOME":              "/home/alice",
			"TMPDIR":            "/tmp/evil",
			"APT_CONFIG":        "/tmp/evil.conf",
			"DPKG_ROOT":         "/tmp/evil",
			"SYSTEMD_UNIT_PATH": "/tmp/evil",
			"LD_PRELOAD":        "/tmp/evil.so",
			"BASH_ENV":          "/tmp/evil.sh",
		}
		// ScrubEnv replaces the process environment. Restore it at subtest exit.
		before := os.Environ()
		t.Cleanup(func() {
			os.Clearenv()
			for _, entry := range before {
				k, v, _ := strings.Cut(entry, "=")
				_ = os.Setenv(k, v)
			}
		})
		for k, v := range env {
			must(t, os.Setenv(k, v))
		}
		scrubRootEnv()
		for _, want := range []string{"SUDO_USER", "SUDO_UID", "SUDO_GID", "TERM", "TZ", "NO_COLOR", "http_proxy", "HTTPS_PROXY", "no_proxy"} {
			if got := os.Getenv(want); got != env[want] {
				t.Errorf("%s = %q, want %q", want, got, env[want])
			}
		}
		for k, want := range map[string]string{"PATH": rootPath, "HOME": execsys.DefaultHome, "LC_ALL": execsys.DefaultLocale} {
			if got := os.Getenv(k); got != want {
				t.Errorf("%s = %q, want %q", k, got, want)
			}
		}
		for _, drop := range []string{"LANG", "LC_TIME", "TMPDIR", "APT_CONFIG", "DPKG_ROOT", "SYSTEMD_UNIT_PATH", "LD_PRELOAD", "BASH_ENV"} {
			if _, ok := os.LookupEnv(drop); ok {
				t.Errorf("expected %s to be unset", drop)
			}
		}
	})

	t.Run("exec-system mv validates module and paths", func(t *testing.T) {
		e := newEnv(t)
		oldDir := e.module("old", "[packages]\npacman = [\"htop\"]\n", nil)
		e.module("taken", "", nil)
		must(t, e.run("on", "-y", "old"))
		cfg := filepath.Join(e.home, ".config/arcus")
		goodNew := filepath.Join(filepath.Dir(oldDir), "fresh")

		for _, tc := range []struct {
			name string
			args []string
		}{
			{"rename machine", []string{"machine", "fresh", oldDir, goodNew}},
			{"rename to machine", []string{"old", "machine", oldDir, filepath.Join(filepath.Dir(oldDir), "machine")}},
			{"unknown module", []string{"ghost", "fresh", oldDir, goodNew}},
			{"existing destination", []string{"old", "taken", oldDir, filepath.Join(filepath.Dir(oldDir), "taken")}},
			{"wrong oldDir", []string{"old", "fresh", "/tmp/other/old", "/tmp/other/fresh"}},
			{"wrong newDir", []string{"old", "fresh", oldDir, "/tmp/other/fresh"}},
			{"relative path", []string{"old", "fresh", "old", "fresh"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				err := e.app("").sudo(append(rootArgs("mv", e.home, cfg, filepath.Join(e.home, ".local/state/arcus")), tc.args...))
				if err == nil {
					t.Fatalf("%s: expected refusal", tc.name)
				}
			})
		}
	})

	t.Run("doctor notes user-writable binary without failing", func(t *testing.T) {
		e := newEnv(t)
		e.module("a", "", nil)
		must(t, e.run("on", "-y", "a"))
		bin := filepath.Join(t.TempDir(), "arcus")
		must(t, os.WriteFile(bin, []byte("bin"), 0o755))
		e.exe = bin
		e.out.Reset()
		must(t, e.run("doctor"))
		if !strings.Contains(e.out.String(), "is writable by the current user") {
			t.Fatalf("expected writable-binary note:\n%s", e.out.String())
		}
		if !strings.Contains(e.out.String(), "No problems found.") {
			t.Fatalf("writable-binary note must not fail doctor:\n%s", e.out.String())
		}
	})
}
