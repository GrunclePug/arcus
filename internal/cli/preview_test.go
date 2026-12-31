package cli

import (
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
		hit := err == nil && cmd.Op == "stage" && cmd.Operands[0] == strconv.Itoa(int(stage)) && cmd.Operands[1] != "probe"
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
			if err := e.run("on", flag, "b"); err == nil || !strings.Contains(err.Error(), "were deployed") {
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

// pacman -Rns takes dependencies along that nothing needs any more. One of them
// that conflicts with what is installed next is then gone before its own
// removal, unless something else needs it or brings it back.
func TestConflictThatARemovalTakesAlong(t *testing.T) {
	for _, tc := range []struct {
		name, off string
		requires  []string
		listed    string // by another module that comes on
		after     string // what the repository packages leave installed, if lib comes back
	}{
		{"AUR package", `aur = ["app"]`, []string{"app lib"}, "", ""},
		{"repository package", `pacman = ["app"]`, []string{"app lib"}, "", ""},
		{"AUR package that a repository package needs", "aur = [\"lib\"]\npacman = [\"app\"]", []string{"app lib"}, "", ""},
		{"needed by a package taken over", `aur = ["app"]`, []string{"app mid", "mid lib"}, `pacman = ["mid"]`, ""},
		{"brought back by another package", `aur = ["app"]`, []string{"app lib"}, `pacman = ["new"]`, "lib new"},
	} {
		for _, kind := range []string{"pacman", "local"} {
			if tc.after != "" && kind == "pacman" {
				continue // pacman itself refuses new and foo together
			}
			t.Run(tc.name+", "+kind, func(t *testing.T) {
				e := newEnv(t)
				e.module("a", "[packages]\n"+tc.off+"\n", nil)
				must(t, e.run("on", "-y", "a"))
				e.sys.SetPackages(slices.Compact(slices.Sorted(slices.Values(append(e.sys.Packages(), "lib", "mid"))))...)
				e.sys.SetDeps("lib", "mid")
				e.sys.SetRequires(tc.requires...)
				e.sys.SetMeta("foo conflicts lib")
				dir := e.module("b", "conflicts = [\"a\"]\nrequires = [\"d\"]\n[packages]\n"+kind+" = [\"foo\"]\n", nil)
				e.module("d", "[packages]\n"+tc.listed+"\n", nil)
				if kind == "local" {
					must(t, os.MkdirAll(filepath.Join(dir, "pkg/foo"), 0o755))
					must(t, os.WriteFile(filepath.Join(dir, "pkg/foo/PKGBUILD"), []byte("pkgname=foo\npkgver=1\npkgrel=1\n"), 0o644))
				}

				must(t, e.onStage(plan.Packages, nil, func() {
					if tc.after != "" {
						e.sys.SetPackages(strings.Fields(tc.after)...)
					}
				}, "on", "-y", "b"))
				if out := e.out.String(); !strings.Contains(out, "x lib: conflicts with foo") {
					t.Errorf("the plan doesn't say that lib goes:\n%s", out)
				}
				contains(t, e.sys.Packages(), "foo")
				lacks(t, e.sys.Packages(), "app", "lib")
				e.nothingToDo()
			})
		}
	}
}

// pacman installs a package with its dependencies. An own build that conflicts
// with one of them replaces it in the same run, as the plan says.
func TestConflictWithANewDependency(t *testing.T) {
	setup := func(t *testing.T, before, b string, meta ...string) *env {
		e := newEnv(t)
		e.sys.SetMeta(append(meta, "lib-git conflicts lib", "lib-git provides lib")...)
		e.sys.SetRequires("new lib", "new mid", "mid lib")
		e.module("a", "[packages]\n"+before+"\n", nil)
		must(t, e.run("on", "-y", "a"))
		e.module("b", "conflicts = [\"a\"]\n[packages]\nlocal = [\"lib-git\"]\n"+b+"\n", map[string]string{
			"pkg/lib-git/PKGBUILD": "pkgname=lib-git\npkgver=1\npkgrel=1\n",
		})
		return e
	}
	for _, tc := range []struct {
		name, before, b string
		meta            []string
		line            string
		packages        []string
	}{
		{"direct", "", `pacman = ["new"]`, []string{"new depends lib>=1"},
			"x lib: conflicts with lib-git; needed by new", []string{"lib-git", "new"}},
		{"behind another", "", `pacman = ["new"]`, []string{"new depends mid", "mid depends lib"},
			"x lib: conflicts with lib-git; needed by mid", []string{"lib-git", "mid", "new"}},
		{"removed first", `pacman = ["lib"]`, `pacman = ["new"]`, []string{"new depends lib"},
			"x lib: conflicts with lib-git; needed by new", []string{"lib-git", "new"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := setup(t, tc.before, tc.b, tc.meta...)
			must(t, e.run("on", "-y", "b"))
			out := e.out.String()
			if want := "root  remove packages that conflict with what is installed next: lib\n        " + tc.line + "\n"; !strings.Contains(out, want) {
				t.Errorf("plan lacks\n%s\ngot\n%s", want, out)
			}
			if got := e.sys.Packages(); !slices.Equal(got, tc.packages) {
				t.Errorf("packages = %v, want %v", got, tc.packages)
			}
			e.nothingToDo()
		})
	}

	t.Run("protected", func(t *testing.T) {
		e := setup(t, "", `pacman = ["new"]`, "new depends lib")
		must(t, os.WriteFile(filepath.Join(e.home, ".config/arcus/config.toml"), []byte("protected = [\"lib\"]\n"), 0o644))
		sudos := e.sudos
		err := e.run("on", "-y", "b")
		if err == nil || !strings.Contains(err.Error(), "lib-git conflicts with lib, which is protected") || e.sudos != sudos {
			t.Errorf("on = %v, after %d sudo calls", err, e.sudos-sudos)
		}
	})

	// What pacman can't resolve now it may once this run has removed something.
	t.Run("not resolvable yet", func(t *testing.T) {
		e := setup(t, "", `pacman = ["new"]`)
		e.sys.Fail("pacman -Sp")
		must(t, e.run("on", "-y", "b"))
		contains(t, e.sys.Packages(), "new", "lib-git")
	})

	t.Run("read only when it matters", func(t *testing.T) {
		e := setup(t, "", "", "new depends lib")
		e.module("c", "[packages]\npacman = [\"new\"]\n", nil)
		must(t, e.run("on", "-y", "b"))
		must(t, e.run("on", "-y", "c"))
		if n := e.count("pacman -Sp"); n != 0 {
			t.Errorf("resolved %d times without repository packages and own builds in one plan", n)
		}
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

// The file of a unit that is enabled can go and come back with another module.
// In between the unit doesn't count as enabled, so the plan enables it again,
// and root does just that.
func TestSwapOfAUnitFile(t *testing.T) {
	const (
		direct = "[Install]\nWantedBy=multi-user.target\n"
		also   = "[Install]\nAlso=s.socket\n"
		etc    = "system/etc/systemd/system/"
		config = "home/.config/systemd/user/"
	)
	type files = map[string]string
	lists := func(kind string, units ...string) string {
		return "[units]\n" + kind + " = [\"" + strings.Join(units, "\", \"") + "\"]\n"
	}
	for _, tt := range []struct {
		name   string
		a, c   string // what each lists
		af, cf files
		user   bool
		enable string // the units that the plan enables for c, if any
	}{
		{"system unit", lists("system", "s.service"), lists("system", "s.service"),
			files{etc + "s.service": direct}, files{etc + "s.service": direct}, false, "s.service"},
		{"user unit", lists("user", "s.service"), lists("user", "s.service"),
			files{config + "s.service": direct}, files{config + "s.service": direct}, true, "s.service"},
		{"into another directory", lists("system", "s.service"), lists("system", "s.service"),
			files{etc + "s.service": direct}, files{"system/usr/local/lib/systemd/system/s.service": direct}, false, "s.service"},
		{"template instance", lists("system", "s@x.service"), lists("system", "s@x.service"),
			files{etc + "s@.service": direct}, files{etc + "s@.service": direct}, false, "s@x.service"},
		{"template and a file of the instance", lists("system", "s@x.service"), lists("system", "s@x.service"),
			files{etc + "s@.service": direct}, files{etc + "s@x.service": direct}, false, "s@x.service"},
		{"Also= only", lists("system", "s.service"), lists("system", "s.service"),
			files{etc + "s.service": also, etc + "s.socket": direct}, files{etc + "s.service": also, etc + "s.socket": direct}, false, "s.service"},
		{"Also= target that only the new one lists", lists("system", "s.service"), lists("system", "s.service", "s.socket"),
			files{etc + "s.service": also, etc + "s.socket": direct}, files{etc + "s.service": also, etc + "s.socket": direct}, false, "s.service s.socket"},
		{"file that the old one doesn't list", "", lists("system", "s.service"),
			files{etc + "s.service": direct}, files{etc + "s.service": direct}, false, "s.service"},
		{"file that the new one doesn't list", lists("system", "s.service"), "",
			files{etc + "s.service": direct}, files{etc + "s.service": direct}, false, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.module("a", tt.a, tt.af)
			e.module("c", "conflicts = [\"a\"]\n"+tt.c, tt.cf)
			must(t, e.run("on", "-y", "a"))
			before := len(e.sys.Log())
			must(t, e.run("on", "-y", "c"))

			kind, step, call := state.SystemUnits, "root  enable system units for c: ", "systemctl enable -- "
			if tt.user {
				kind, step, call = state.UserUnits, "user  enable user units for c: ", "systemctl --user --root=/ enable -- "
			}
			calls := e.sys.Log()[before:]
			owned := e.state(!tt.user).Owned[kind]
			if tt.enable == "" {
				lacks(t, e.sys.Units(tt.user), "s.service")
				if strings.Contains(e.out.String(), " enable ") || len(owned) != 0 {
					t.Errorf("owned %v, on c:\n%s", owned, e.out.String())
				}
			} else {
				contains(t, strings.Split(e.out.String(), "\n"), step+tt.enable)
				if !slices.Equal(calls, []string{call + tt.enable}) {
					t.Errorf("calls = %q", calls)
				}
				if len(owned) != 1 || !slices.Equal(owned["c"], strings.Fields(tt.enable)) {
					t.Errorf("owned = %v", owned)
				}
			}
			e.nothingToDo()
			must(t, e.run("doctor"))
		})
	}

	for _, kind := range []string{"pacman", "aur"} {
		t.Run("from a package that goes, "+kind, func(t *testing.T) {
			e := newEnv(t)
			unit := e.systemUnit("s.service", direct, 0o644)
			e.module("a", "[packages]\n"+kind+" = [\"foo\"]\n"+lists("system", "s.service"), nil)
			e.module("c", "conflicts = [\"a\"]\n"+lists("system", "s.service"), files{etc + "s.service": direct})
			must(t, e.run("on", "-y", "a"))
			must(t, e.onStage(plan.SystemSetup, func() { must(t, os.Remove(unit)) }, nil, "on", "-y", "c"))
			contains(t, e.sys.Units(false), "s.service")
			contains(t, e.state(true).Owned[state.SystemUnits]["c"], "s.service")
			e.nothingToDo()
		})
	}

	// shows checks for the step that enables a unit for b, or that there is none.
	shows := func(e *env, unit string) {
		e.t.Helper()
		const step = "root  enable system units for b: "
		if out := e.out.String(); unit != "" {
			contains(e.t, strings.Split(out, "\n"), step+unit)
		} else if strings.Contains(out, " enable ") {
			e.t.Errorf("a unit is enabled again:\n%s", out)
		}
	}

	t.Run("listed by a module that stays", func(t *testing.T) {
		e := newEnv(t)
		e.module("b", lists("system", "s.service"), nil)
		e.module("a", "", files{etc + "s.service": direct})
		e.module("c", "conflicts = [\"a\"]\n", files{etc + "s.service": direct})
		must(t, e.run("on", "-y", "a"))
		must(t, e.run("on", "-y", "b"))
		must(t, e.run("on", "-y", "c"))
		shows(e, "s.service")
		e.nothingToDo()

		// Nothing brings the file again here, which doesn't keep c on.
		must(t, e.run("off", "-y", "c"))
		shows(e, "")
	})

	t.Run("Also= target of a unit that stays", func(t *testing.T) {
		e := newEnv(t)
		e.systemUnit("foo.service", also, 0o644)
		e.module("b", lists("system", "foo.service"), nil)
		e.module("a", "", files{etc + "s.socket": direct})
		e.module("c", "conflicts = [\"a\"]\n", files{etc + "s.socket": direct})
		must(t, e.run("on", "-y", "a"))
		must(t, e.run("on", "-y", "b"))
		must(t, e.run("on", "-y", "c"))
		shows(e, "foo.service")
		e.nothingToDo()
	})

	t.Run("to a module that is on already", func(t *testing.T) {
		e := newEnv(t)
		e.module("a", "", files{etc + "s.service": direct})
		b := e.module("b", lists("system", "s.service"), files{etc + "b.conf": "b"})
		must(t, e.run("on", "-y", "a"))
		must(t, e.run("on", "-y", "b"))
		must(t, os.MkdirAll(filepath.Join(b, etc), 0o755))
		must(t, os.WriteFile(filepath.Join(b, etc, "s.service"), []byte(direct), 0o644))
		must(t, e.run("off", "-y", "a"))
		shows(e, "s.service")
		e.nothingToDo()
	})

	// Enabling these again would leave links behind when the file goes, or undo
	// that an Also= target was disabled by hand.
	t.Run("not while the file stays", func(t *testing.T) {
		e := newEnv(t)
		e.systemUnit("s.service", direct+"Also=s.timer s.socket\n", 0o644)
		e.module("b", lists("system", "s.service"), nil)
		e.module("a", "", files{etc + "s.socket": direct})
		e.module("c", "conflicts = [\"a\"]\n", files{etc + "s.socket": direct})
		e.module("over", "", files{etc + "s.service": "# over\n" + direct + "Also=s.timer s.socket\n"})
		must(t, e.run("on", "-y", "b"))
		must(t, e.run("on", "-y", "a"))
		for _, args := range [][]string{{"on", "-y", "c"}, {"on", "-y", "over"}, {"off", "-y", "over"}} {
			must(t, e.run(args...))
			shows(e, "")
			e.nothingToDo()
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
			run := e.closed(e.systemUnit("foo.service", "[Install]\nAlso=foo.socket\n", 0))
			if enabled {
				e.sys.SetUnits(false, "foo.socket")
			}
			e.module("m", m, nil)
			e.module("other", "[units]\nsystem = [\"foo.socket\"]\nnow = true\n", map[string]string{"home/.rc": "rc"})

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

	t.Run("behind Also=, with another that is enabled", func(t *testing.T) {
		e := newEnv(t)
		e.systemUnit("foo.service", "[Install]\nAlso=foo.socket foo.timer\n", 0o644)
		e.systemUnit("foo.socket", sockets, 0o644)
		run := e.closed(e.systemUnit("foo.timer", "[Install]\nWantedBy=timers.target\n", 0))
		e.sys.SetUnits(false, "foo.socket")
		e.module("m", m, nil)
		must(t, run("on", "-y", "m"))
		contains(t, e.sys.Units(false), "foo.socket", "foo.timer")
		must(t, run("apply", "-y"))
		must(t, run("off", "-y", "m"))
		lacks(t, e.sys.Units(false), "foo.socket", "foo.timer")
	})

	t.Run("with an instance that no module lists", func(t *testing.T) {
		e := newEnv(t)
		e.systemUnit("oth@.service", wanted+"DefaultInstance=one\n", 0o644)
		run := e.closed(e.systemUnit("foo.service", wanted+"Also=oth@.service\n", 0))
		e.module("m", m, map[string]string{"home/.rc": "rc"})
		must(t, run("on", "-y", "m"))
		e.sys.SetUnits(false, "foo.service", "oth@two.service")
		if err := run("off", "-y", "m"); err == nil || !strings.Contains(err.Error(), "would also disable unmanaged oth@two.service") {
			t.Errorf("off = %v, want a refusal", err)
		}
		if got := e.read("home/u/.rc"); got != "rc" {
			t.Errorf(".rc = %q, want it still deployed", got)
		}
	})

	t.Run("an ordinary unit", func(t *testing.T) {
		e := newEnv(t)
		run := e.closed(e.systemUnit("foo.service", "[Install]\nWantedBy=multi-user.target\n", 0))
		e.module("m", m, nil)
		must(t, run("on", "-y", "m"))
		e.nothingToDo()
		e.sys.SetUnits(false) // disabled by hand
		must(t, run("apply", "-y"))
		contains(t, e.sys.Units(false), "foo.service")
		e.nothingToDo()
	})
}
