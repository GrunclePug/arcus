package cli

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/grunclepug/arcus/internal/plan"
	"github.com/grunclepug/arcus/internal/state"
)

// onStage runs arcus and calls before and after around each root run of one
// stage, to stand in for what packages bring along or for what only root sees.
func (e *env) onStage(stage plan.Stage, before, after func(), args ...string) error {
	e.out.Reset()
	a := e.app("")
	sudo := a.sudo
	a.sudo = func(args []string) error {
		cmd, err := rootProtocol.Parse(args)
		hit := err == nil && cmd.Op == "stage" && cmd.Operands[0] == strconv.Itoa(int(stage))
		if hit && before != nil {
			before()
		}
		err = sudo(args)
		if hit && after != nil {
			after()
		}
		return err
	}
	return a.run(args)
}

func (e *env) nothingToDo() {
	e.t.Helper()
	must(e.t, e.run("plan"))
	if out := e.out.String(); !strings.Contains(out, "Nothing to do.") {
		e.t.Errorf("plan is not empty:\n%s", out)
	}
}

// What the layers going off leave behind decides whether a new one fits.
func TestPreviewProjectsDepartingLayers(t *testing.T) {
	t.Run("path below a backup link that goes", func(t *testing.T) {
		e := newEnv(t)
		e.module("a", "", map[string]string{"home/foo": "a"})
		e.module("c", "", map[string]string{"home/foo": "c"})
		must(t, e.run("on", "-y", "a"))
		must(t, e.run("on", "-y", "c"))
		moveHomeBackupToLegacy(t, e, "c", "foo.a") // a link into a's directory
		e.module("b", "conflicts = [\"a\"]\n", map[string]string{"home/foo.a/rc": "b"})
		must(t, e.run("on", "-n", "b"))
		must(t, e.run("on", "-y", "b"))
		if got := e.read("home/u/foo.a/rc"); got != "b" {
			t.Errorf("foo.a/rc = %q", got)
		}
	})

	t.Run("path below a link that comes back", func(t *testing.T) {
		e := newEnv(t)
		must(t, os.MkdirAll(filepath.Join(e.root, "srv/foo"), 0o755))
		must(t, os.Symlink(filepath.Join(e.root, "srv/foo"), filepath.Join(e.root, "etc/foo")))
		e.module("a", "", map[string]string{"system/etc/foo": "a"})
		must(t, e.run("on", "-y", "a"))
		e.module("b", "conflicts = [\"a\"]\n", map[string]string{"system/etc/foo/rc": "b"})
		for _, flag := range []string{"-n", "-y"} {
			if err := e.run("on", flag, "b"); err == nil || !strings.Contains(err.Error(), "nothing was changed") {
				t.Fatalf("on %s b = %v", flag, err)
			}
		}
		if got := e.read("etc/foo"); got != "a" {
			t.Errorf("etc/foo = %q, want a's file still there", got)
		}
	})

	t.Run("path below a file that became a directory", func(t *testing.T) {
		e := newEnv(t)
		dir := e.module("a", "", map[string]string{"home/foo": "a"})
		must(t, e.run("on", "-y", "a"))
		must(t, os.Remove(filepath.Join(dir, "home/foo")))
		e.module("a", "", map[string]string{"home/foo/a": "a"})
		e.module("b", "", map[string]string{"home/foo/b": "b"})
		must(t, e.run("on", "-y", "b"))
		if a, b := e.read("home/u/foo/a"), e.read("home/u/foo/b"); a != "a" || b != "b" {
			t.Errorf("foo/a = %q, foo/b = %q", a, b)
		}
		must(t, e.run("doctor"))
	})
}

// A backup moves up to the layer that stays when the one below it goes.
func TestHomeLinkOverHandedOverBackup(t *testing.T) {
	setup := func(t *testing.T) *env {
		e := newEnv(t)
		must(t, os.WriteFile(filepath.Join(e.home, "foo"), []byte("ORIGINAL"), 0o644))
		e.module("a", "", map[string]string{"home/foo": "a"})
		e.module("c", "", map[string]string{"home/foo": "c"})
		must(t, e.run("on", "-y", "a"))
		moveHomeBackupToLegacy(t, e, "a", "foo.orig")
		must(t, e.run("on", "-y", "c"))
		moveHomeBackupToLegacy(t, e, "c", "foo.a")
		return e
	}

	t.Run("refused where the backup goes", func(t *testing.T) {
		e := setup(t)
		e.module("b", "conflicts = [\"a\"]\nlinks = { \"foo.orig\" = \"Sync/foo\" }\n", nil)
		for _, flag := range []string{"-n", "-y"} {
			if err := e.run("on", flag, "b"); err == nil || !strings.Contains(err.Error(), "c still has files deployed there") {
				t.Fatalf("on %s b = %v", flag, err)
			}
		}
		if got := e.state(false).Modules; !slices.Equal(got, []string{"a", "c"}) {
			t.Errorf("layers = %v, want them left alone", got)
		}
	})

	t.Run("a leftover ledger keeps its own", func(t *testing.T) {
		e := setup(t)
		ledgers := filepath.Join(e.home, ".local/state/arcus/ledger")
		data, err := os.ReadFile(filepath.Join(ledgers, "c.json"))
		must(t, err)
		must(t, e.run("off", "-y", "c"))
		must(t, os.WriteFile(filepath.Join(ledgers, "gone.json"), []byte(strings.Replace(string(data), `"module": "c"`, `"module": "gone"`, 1)), 0o644))
		e.module("b", "conflicts = [\"a\"]\nlinks = { \"foo.a\" = \"Sync/foo\" }\n", nil)
		if err := e.run("on", "-n", "b"); err == nil || !strings.Contains(err.Error(), "foo.a") {
			t.Fatalf("on -n b = %v", err)
		}
	})

	t.Run("allowed where it was", func(t *testing.T) {
		e := setup(t)
		e.module("b", "conflicts = [\"a\"]\nlinks = { \"foo.a\" = \"Sync/foo\" }\n", nil)
		must(t, e.run("on", "-y", "b"))
		if got, err := os.Readlink(filepath.Join(e.home, "foo.a")); err != nil || got != filepath.Join(e.home, "Sync/foo") {
			t.Errorf("foo.a = %q, %v", got, err)
		}
		must(t, e.run("off", "-y", "c"))
		if got := e.read("home/u/foo"); got != "ORIGINAL" {
			t.Errorf("foo = %q", got)
		}
	})
}

// pacman -Rns takes dependencies along that nothing needs any more, so what is
// installed next can't conflict with them.
func TestRemovalTakesDependenciesAlong(t *testing.T) {
	for _, tc := range []struct {
		name, off string
		deps      []string
		requires  []string
		stays     bool   // lib is still there for foo to replace
		listed    string // by another module that comes on
	}{
		{"AUR package", `aur = ["app"]`, []string{"lib"}, []string{"app lib"}, false, ""},
		{"repository package", `pacman = ["app"]`, []string{"lib"}, []string{"app lib"}, false, ""},
		{"AUR package that a repository package needs", "aur = [\"lib\"]\npacman = [\"app\"]", nil, []string{"app lib"}, false, ""},
		{"needed by a package taken over", `aur = ["app"]`, []string{"mid", "lib"}, []string{"app mid", "mid lib"}, true, `pacman = ["mid"]`},
	} {
		for _, kind := range []string{"pacman", "local"} {
			t.Run(tc.name+", "+kind, func(t *testing.T) {
				e := newEnv(t)
				e.module("a", "[packages]\n"+tc.off+"\n", nil)
				must(t, e.run("on", "-y", "a"))
				e.sys.SetPackages(slices.Compact(slices.Sorted(slices.Values(append(e.sys.Packages(), "lib", "mid"))))...)
				e.sys.SetDeps(tc.deps...)
				e.sys.SetRequires(tc.requires...)
				e.sys.SetMeta("foo conflicts lib")
				dir := e.module("b", "conflicts = [\"a\"]\nrequires = [\"d\"]\n[packages]\n"+kind+" = [\"foo\"]\n", nil)
				e.module("d", "[packages]\n"+tc.listed+"\n", nil)
				if kind == "local" {
					must(t, os.MkdirAll(filepath.Join(dir, "pkg/foo"), 0o755))
					must(t, os.WriteFile(filepath.Join(dir, "pkg/foo/PKGBUILD"), []byte("pkgname=foo\npkgver=1\npkgrel=1\n"), 0o644))
				}

				must(t, e.run("on", "-n", "b"))
				if got := strings.Contains(e.out.String(), "x lib: conflicts with foo"); got != tc.stays {
					t.Errorf("plan removes lib for foo: %v, want %v:\n%s", got, tc.stays, e.out.String())
				}
				must(t, e.run("on", "-y", "b"))
				contains(t, e.sys.Packages(), "foo")
				lacks(t, e.sys.Packages(), "app", "lib")
				e.nothingToDo()
			})
		}
	}

	// The dependency goes with app, but new needs it as well: pacman brings it
	// back, so the own build that conflicts with it still has to remove it.
	for _, kind := range []string{"pacman", "aur"} {
		t.Run("needed again by what is installed next, "+kind, func(t *testing.T) {
			e := newEnv(t)
			e.module("a", "[packages]\n"+kind+" = [\"app\"]\n", nil)
			must(t, e.run("on", "-y", "a"))
			e.sys.SetPackages("app", "mid", "lib")
			e.sys.SetDeps("mid", "lib")
			e.sys.SetRequires("app mid", "mid lib")
			e.sys.SetMeta("app depends mid", "mid depends lib>=1", "new depends mid", "lib-git conflicts lib")
			dir := e.module("b", "conflicts = [\"a\"]\n[packages]\npacman = [\"new\"]\nlocal = [\"lib-git\"]\n", nil)
			must(t, os.MkdirAll(filepath.Join(dir, "pkg/lib-git"), 0o755))
			must(t, os.WriteFile(filepath.Join(dir, "pkg/lib-git/PKGBUILD"), []byte("pkgname=lib-git\npkgver=1\npkgrel=1\n"), 0o644))

			must(t, e.onStage(plan.Packages, nil, func() {
				e.sys.SetPackages("lib", "mid", "new")
				e.sys.SetDeps("mid", "lib")
				e.sys.SetRequires("new mid", "mid lib")
			}, "on", "-y", "b"))
			if out := e.out.String(); !strings.Contains(out, "x lib: conflicts with lib-git; needed by mid") {
				t.Errorf("the plan doesn't say that lib goes:\n%s", out)
			}
			contains(t, e.sys.Packages(), "new", "lib-git")
			lacks(t, e.sys.Packages(), "app", "lib")
			e.nothingToDo()
		})
	}

	// lib, which new could use, doesn't come back when another package of the
	// same transaction serves, when the repositories don't have it, or when it
	// conflicts with new.
	for _, tc := range []struct {
		name, off, on, meta, comes string
		conflicts                  int // how often the plan removes lib for one
	}{
		{"by one that another package serves", `pacman = ["app"]`, `pacman = ["other"]`, "other provides libfoo", "new other", 0},
		{"after an AUR package that served", `aur = ["lib"]`, "", "", "new repo-lib", 0},
		{"after an AUR package that a removal takes along", "aur = [\"lib\"]\npacman = [\"app\"]", "", "", "new repo-lib", 0},
		{"by one that conflicts with what served", "", "", "new conflicts lib", "new repo-lib", 1},
		{"by one that conflicts with what went along", `pacman = ["app"]`, "", "new conflicts lib", "new repo-lib", 0},
		{"with another that conflicts with what went along", `pacman = ["app"]`, `pacman = ["other"]`, "other conflicts lib", "new other repo-lib", 0},
	} {
		t.Run("needed again "+tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.module("a", "[packages]\n"+tc.off+"\n", nil)
			must(t, e.run("on", "-y", "a"))
			if strings.Contains(tc.off, "app") {
				e.sys.SetDeps("lib")
				e.sys.SetRequires("app lib")
			}
			e.sys.SetPackages(slices.Compact(slices.Sorted(slices.Values(append(e.sys.Packages(), "lib"))))...)
			e.sys.SetMeta("app depends lib", "lib provides libfoo", "new depends libfoo", "own conflicts lib", tc.meta)
			dir := e.module("b", "[packages]\npacman = [\"new\"]\nlocal = [\"own\"]\n", nil)
			must(t, os.MkdirAll(filepath.Join(dir, "pkg/own"), 0o755))
			must(t, os.WriteFile(filepath.Join(dir, "pkg/own/PKGBUILD"), []byte("pkgname=own\npkgver=1\npkgrel=1\n"), 0o644))
			e.module("c", "conflicts = [\"a\"]\nrequires = [\"b\"]\n[packages]\n"+tc.on+"\n", nil)

			must(t, e.onStage(plan.Packages, nil, func() { e.sys.SetPackages(strings.Fields(tc.comes)...) }, "on", "-y", "c"))
			if out := e.out.String(); strings.Count(out, "x lib") != tc.conflicts {
				t.Errorf("the plan removes lib when it is gone:\n%s", out)
			}
			contains(t, e.sys.Packages(), "new", "own")
			e.nothingToDo()
		})
	}

	t.Run("listed package goes along and comes back", func(t *testing.T) {
		e := newEnv(t)
		e.module("a", "[packages]\naur = [\"app\"]\n", nil)
		e.module("b", "[packages]\npacman = [\"lib\"]\n", nil)
		must(t, e.run("on", "-y", "a"))
		must(t, e.run("on", "-y", "b"))
		e.sys.SetDeps("lib") // by hand, after arcus recorded it
		e.sys.SetRequires("app lib")
		must(t, e.run("off", "-y", "a"))
		contains(t, e.sys.Packages(), "lib")
		e.nothingToDo()
	})
}

func (e *env) systemUnit(name, content string, mode os.FileMode) string {
	e.t.Helper()
	p := filepath.Join(e.root, "usr/lib/systemd/system", name)
	must(e.t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(e.t, os.WriteFile(p, []byte(content), 0o644))
	must(e.t, os.Chmod(p, mode))
	return p
}

// A package can bring the file of a unit that then counts as enabled. Root
// still runs what the plan showed.
func TestEnableUnitThatItsPackageCompletes(t *testing.T) {
	t.Run("leftover enablement link", func(t *testing.T) {
		e := newEnv(t)
		wants := filepath.Join(e.root, "etc/systemd/system/multi-user.target.wants")
		must(t, os.MkdirAll(wants, 0o755))
		must(t, os.Symlink("/usr/lib/systemd/system/foo.service", filepath.Join(wants, "foo.service")))
		e.module("m", "[packages]\npacman = [\"foo\"]\n[units]\nsystem = [\"foo.service\"]\nnow = true\n", nil)
		must(t, e.onStage(plan.Packages, nil, func() {
			e.systemUnit("foo.service", "[Install]\nWantedBy=multi-user.target\n", 0o644)
		}, "on", "-y", "m"))
		contains(t, e.sys.Log(), "systemctl enable --now -- foo.service")
		contains(t, e.state(true).Owned[state.SystemUnits]["m"], "foo.service")
		e.nothingToDo()
	})

	t.Run("Also= target that is enabled", func(t *testing.T) {
		e := newEnv(t)
		e.systemUnit("foo.socket", "[Install]\nWantedBy=sockets.target\n", 0o644)
		e.sys.SetUnits(false, "foo.socket")
		e.module("m", "[packages]\npacman = [\"foo\"]\n[units]\nsystem = [\"foo.service\"]\n", nil)
		must(t, e.onStage(plan.Packages, nil, func() {
			e.systemUnit("foo.service", "[Install]\nAlso=foo.socket\n", 0o644)
		}, "on", "-y", "m"))
		contains(t, e.state(true).Owned[state.SystemUnits]["m"], "foo.service")
		e.nothingToDo()
	})

	t.Run("a unit that isn't shown still stops the stage", func(t *testing.T) {
		e := newEnv(t)
		e.systemUnit("bar.service", "[Install]\nWantedBy=multi-user.target\n", 0o644)
		e.sys.SetUnits(false, "bar.service")
		e.module("m", "[units]\nsystem = [\"foo.service\", \"bar.service\"]\n", nil)
		err := e.onStage(plan.SystemSetup, func() { e.sys.SetUnits(false) }, nil, "on", "-y", "m")
		if err == nil || !strings.Contains(err.Error(), "changed since the plan was shown") {
			t.Fatalf("on = %v", err)
		}
	})
}

// Root never disables a unit that the plan said stays.
func TestKeptUnitIsNotDisabled(t *testing.T) {
	e := newEnv(t)
	e.systemUnit("foo.socket", "[Install]\nWantedBy=sockets.target\n", 0o644)
	e.systemUnit("foo.service", "[Install]\nWantedBy=multi-user.target\nAlso=foo.socket\n", 0o644)
	e.module("a", "[units]\nsystem = [\"foo.service\"]\n", nil)
	e.module("b", "[units]\nsystem = [\"foo.socket\"]\n", nil)
	must(t, e.run("on", "-y", "b"))
	must(t, e.run("on", "-y", "a"))

	err := e.onStage(plan.SystemTeardown, func() {
		e.systemUnit("foo.service", "[Install]\nWantedBy=multi-user.target\n", 0o644)
	}, nil, "off", "-y", "b")
	contains(t, strings.Split(e.out.String(), "\n"), "        = foo.socket: enabled with foo.service (a) through Also=")
	if err == nil || !strings.Contains(err.Error(), "changed since the plan was shown") {
		t.Errorf("off = %v", err)
	}
	contains(t, e.sys.Units(false), "foo.socket")
}

// The user can't read a unit file that is root's alone, so user and root know
// different things about it. They still have to agree on the steps.
func TestRootOnlyUnitFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file mode bits")
	}
	const m, sockets = "[units]\nsystem = [\"foo.service\"]\n", "[Install]\nWantedBy=sockets.target\n"
	// runner returns what runs arcus with a path that only its root half reads.
	runner := func(e *env, path string) func(args ...string) error {
		return func(args ...string) error {
			e.out.Reset()
			a := e.app("")
			sudo := a.sudo
			a.sudo = func(args []string) error {
				must(e.t, os.Chmod(path, 0o700))
				return errors.Join(sudo(args), os.Chmod(path, 0))
			}
			return a.run(args)
		}
	}
	// onlyEnables checks for the one step that such a file leaves in every plan.
	onlyEnables := func(e *env, unit string) {
		e.t.Helper()
		must(e.t, e.run("plan"))
		if out := strings.TrimSpace(e.out.String()); strings.Contains(out, "\n") || !strings.Contains(out, "enable") || !strings.HasSuffix(out, unit) {
			e.t.Errorf("plan = %s\nwant only %s enabled", out, unit)
		}
	}

	for _, enabled := range []bool{false, true} {
		t.Run("socket enabled "+strconv.FormatBool(enabled), func(t *testing.T) {
			e := newEnv(t)
			e.systemUnit("foo.socket", sockets, 0o644)
			run := runner(e, e.systemUnit("foo.service", "[Install]\nAlso=foo.socket\n", 0))
			if enabled {
				e.sys.SetUnits(false, "foo.socket")
			}
			e.module("m", m, nil)
			e.module("other", "[units]\nsystem = [\"foo.socket\"]\nnow = true\n", nil)

			must(t, run("on", "-y", "m"))
			contains(t, e.state(true).Owned[state.SystemUnits]["m"], "foo.service")
			onlyEnables(e, "foo.service")
			must(t, run("apply", "-y"))
			must(t, run("off", "-y", "m"))
			lacks(t, e.sys.Units(false), "foo.socket")

			// Disabling foo.service takes along what another module lists.
			must(t, run("on", "-y", "m"))
			must(t, run("on", "-y", "other"))
			must(t, run("off", "-y", "m"))
			contains(t, e.sys.Units(false), "foo.socket")
			if owned := e.state(true).Owned[state.SystemUnits]; len(owned["m"]) != 0 || !slices.Equal(owned["other"], []string{"foo.socket"}) {
				t.Errorf("owned = %v", owned)
			}
			e.nothingToDo()

			// Root keeps what only it knows foo.service to enable.
			must(t, run("on", "-y", "m"))
			must(t, run("off", "-y", "other"))
			contains(t, e.sys.Units(false), "foo.socket")
			if owned := e.state(true).Owned[state.SystemUnits]; len(owned["other"]) != 0 {
				t.Errorf("owned = %v", owned)
			}
			must(t, run("off", "-y", "m"))
			lacks(t, e.sys.Units(false), "foo.socket")

			// Also when it was disabled by hand.
			must(t, run("on", "-y", "m"))
			e.sys.SetUnits(false)
			must(t, run("off", "-y", "m"))
			lacks(t, e.state(true).Owned[state.SystemUnits]["m"], "foo.service")
		})
	}

	t.Run("behind Also=", func(t *testing.T) {
		e := newEnv(t)
		e.systemUnit("foo.service", "[Install]\nAlso=foo.socket\n", 0o644)
		run := runner(e, e.systemUnit("foo.socket", sockets, 0))
		e.module("m", m, nil)
		must(t, run("on", "-y", "m"))
		contains(t, e.sys.Units(false), "foo.socket")
		must(t, run("apply", "-y"))
		must(t, run("off", "-y", "m"))
		lacks(t, e.sys.Units(false), "foo.socket")
		e.nothingToDo()
	})

	t.Run("behind Also=, with another that is enabled", func(t *testing.T) {
		e := newEnv(t)
		e.systemUnit("foo.service", "[Install]\nAlso=foo.socket foo.timer\n", 0o644)
		e.systemUnit("foo.socket", sockets, 0o644)
		run := runner(e, e.systemUnit("foo.timer", "[Install]\nWantedBy=timers.target\n", 0))
		e.sys.SetUnits(false, "foo.socket")
		e.module("m", m, nil)
		must(t, run("on", "-y", "m"))
		contains(t, e.sys.Units(false), "foo.socket", "foo.timer")
		must(t, run("off", "-y", "m"))
		lacks(t, e.sys.Units(false), "foo.socket", "foo.timer")
	})

	for _, byHand := range []bool{false, true} {
		t.Run("in a directory only root can enter, disabled by hand "+strconv.FormatBool(byHand), func(t *testing.T) {
			e := newEnv(t)
			e.systemUnit("foo.socket", sockets, 0o644)
			dir, etc := filepath.Join(e.root, "etc/secret"), filepath.Join(e.root, "etc/systemd/system")
			must(t, os.MkdirAll(dir, 0o755))
			must(t, os.WriteFile(filepath.Join(dir, "foo.service"), []byte("[Install]\nAlso=foo.socket\n"), 0o644))
			must(t, os.MkdirAll(etc, 0o755))
			must(t, os.Symlink("/etc/secret/foo.service", filepath.Join(etc, "foo.service")))
			must(t, os.Chmod(dir, 0))
			t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
			run := runner(e, dir)
			e.module("m", m, nil)
			must(t, run("on", "-y", "m"))
			must(t, run("apply", "-y"))
			contains(t, e.sys.Units(false), "foo.socket")
			if byHand {
				e.sys.SetUnits(false)
			}
			must(t, run("off", "-y", "m"))
			lacks(t, e.sys.Units(false), "foo.socket")
			lacks(t, e.state(true).Owned[state.SystemUnits]["m"], "foo.service")
		})
	}

	for _, install := range []string{"", "WantedBy=multi-user.target\n"} {
		t.Run("a default instance in a directory only root can enter, "+install, func(t *testing.T) {
			e := newEnv(t)
			e.systemUnit("foo.service", "[Install]\n"+install+"Also=bar@.service\n", 0o644)
			e.systemUnit("bar@.service", "[Install]\nWantedBy=multi-user.target\nDefaultInstance=x\n", 0o644)
			dir, etc := filepath.Join(e.root, "etc/secret"), filepath.Join(e.root, "etc/systemd/system")
			must(t, os.MkdirAll(dir, 0o755))
			must(t, os.WriteFile(filepath.Join(dir, "bar@x.service"), []byte("[Service]\n"), 0o644))
			must(t, os.MkdirAll(etc, 0o755))
			must(t, os.Symlink("/etc/secret/bar@x.service", filepath.Join(etc, "bar@x.service")))
			must(t, os.Chmod(dir, 0))
			t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
			run := runner(e, dir)
			e.module("m", m, nil)
			e.sys.SetUnits(false, "bar@x.service") // the fake systemctl doesn't
			must(t, run("on", "-y", "m"))
			contains(t, e.state(true).Owned[state.SystemUnits]["m"], "foo.service")
			e.nothingToDo()
			must(t, run("off", "-y", "m"))
			lacks(t, e.sys.Units(false), "bar@x.service")
		})
	}

	t.Run("an ordinary unit in a directory only root can enter", func(t *testing.T) {
		e := newEnv(t)
		dir, etc := filepath.Join(e.root, "etc/secret"), filepath.Join(e.root, "etc/systemd/system")
		must(t, os.MkdirAll(dir, 0o755))
		must(t, os.WriteFile(filepath.Join(dir, "foo.service"), []byte("[Install]\nWantedBy=multi-user.target\n"), 0o644))
		must(t, os.MkdirAll(etc, 0o755))
		must(t, os.Symlink("/etc/secret/foo.service", filepath.Join(etc, "foo.service")))
		must(t, os.Chmod(dir, 0))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		run := runner(e, dir)
		e.module("m", m, nil)
		must(t, run("on", "-y", "m"))
		e.nothingToDo()
		must(t, run("off", "-y", "m"))
		lacks(t, e.sys.Units(false), "foo.service")
	})

	t.Run("an ordinary unit", func(t *testing.T) {
		e := newEnv(t)
		run := runner(e, e.systemUnit("foo.service", "[Install]\nWantedBy=multi-user.target\n", 0))
		e.module("m", m, nil)
		must(t, run("on", "-y", "m"))
		e.nothingToDo()
		e.sys.SetUnits(false) // disabled by hand
		must(t, run("apply", "-y"))
		contains(t, e.sys.Units(false), "foo.service")
		e.nothingToDo()
	})
}
