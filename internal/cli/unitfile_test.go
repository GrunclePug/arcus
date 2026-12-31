package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/grunclepug/arcus/internal/plan"
	"github.com/grunclepug/arcus/internal/state"
)

const (
	unitEtc    = "system/etc/systemd/system/"
	unitConfig = "home/.config/systemd/user/"
	service    = "[Service]\nExecStart=/bin/true\n[Install]\n"
	socket     = "[Socket]\nListenStream=/run/s\n[Install]\nWantedBy=sockets.target\n"
	wanted     = service + "WantedBy=multi-user.target\n"
)

func unitList(kind string, units ...string) string {
	return "[units]\n" + kind + " = [\"" + strings.Join(units, "\", \"") + "\"]\n"
}

// planned checks whether the last command printed line in its plan.
func (e *env) planned(line string, want bool) {
	e.t.Helper()
	if got := strings.Contains("\n"+e.out.String(), "\n"+line+"\n"); got != want {
		e.t.Errorf("plan has %q: %v, want %v:\n%s", line, got, want, e.out.String())
	}
}

func scopeName(user bool) string {
	return map[bool]string{true: "user", false: "system"}[user]
}

// scope returns what the tests need of system or user units: where a module and
// a package put the files, and who runs the steps.
func scope(user bool) (kind, dir, lib, who string) {
	if user {
		return state.UserUnits, unitConfig, "usr/lib/systemd/user", "user"
	}
	return state.SystemUnits, unitEtc, "usr/lib/systemd/system", "root"
}

// writeUnit writes a unit file that no module brings.
func (e *env) writeUnit(dir, name, content string) {
	e.t.Helper()
	p := filepath.Join(e.root, dir, name)
	must(e.t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(e.t, os.WriteFile(p, []byte(content), 0o644))
}

// A layer that goes off can uncover another file of a unit that a module still
// lists. A unit that was enabled by what the old file says may not count as
// enabled under the other one, so the plan enables it again.
func TestUncoveredUnitFile(t *testing.T) {
	alias := service + "Alias=x.service\n"
	for _, tt := range []struct {
		name   string
		over   string // the file on top of one with only a target
		enable bool
	}{
		{"alias", alias, true},
		{"only Also=", service + "Also=t.socket\n", true},
		{"target", wanted, false},
	} {
		for _, user := range []bool{false, true} {
			_, dir, lib, who := scope(user)
			same := strings.TrimPrefix(dir, "system/")
			if user {
				same = "home/u/" + strings.TrimPrefix(dir, "home/")
			}
			for _, below := range []string{lib, same} {
				// d brings a setup step, which root plans again after the teardown.
				for _, last := range []string{"on d", "off over"} {
					t.Run(strings.Join([]string{tt.name, scopeName(user), below, last}, ", "), func(t *testing.T) {
						e := newEnv(t)
						e.sys.RealSystemctl()
						e.writeUnit(below, "s.service", wanted)
						e.writeUnit(lib, "t.socket", socket)
						e.module("over", "", map[string]string{dir + "s.service": tt.over})
						e.module("b", unitList(scopeName(user), "s.service"), nil)
						e.module("d", "conflicts = [\"over\"]\n", map[string]string{"system/etc/d.conf": "d"})
						must(t, e.run("on", "-y", "over"))
						must(t, e.run("on", "-y", "b"))
						must(t, e.run(append(strings.Fields(last), "-y")...))
						e.planned(who+"  enable "+scopeName(user)+" units for b: s.service", tt.enable)
						contains(t, e.sys.Units(user), "s.service")
						e.nothingToDo()
					})
				}
			}
		}
	}

	t.Run("target of a unit with only Also=", func(t *testing.T) {
		e := newEnv(t)
		e.sys.RealSystemctl()
		e.systemUnit("foo.service", service+"Also=s.service gone.service\n", 0o644)
		e.systemUnit("s.service", wanted, 0o644)
		e.module("over", "", map[string]string{unitEtc + "s.service": alias})
		e.module("b", unitList("system", "foo.service"), nil)
		e.module("d", "conflicts = [\"over\"]\n", map[string]string{"system/etc/d.conf": "d"})
		must(t, e.run("on", "-y", "over"))
		must(t, e.run("on", "-y", "b"))
		must(t, e.run("on", "-y", "d"))
		e.planned("root  enable system units for b: foo.service", true)
		contains(t, e.sys.Units(false), "s.service")
		e.nothingToDo()
	})

	t.Run("comes with a package", func(t *testing.T) {
		e := newEnv(t)
		e.sys.RealSystemctl()
		e.module("a", unitList("system", "s.service"), map[string]string{unitEtc + "s.service": alias})
		e.module("c", "conflicts = [\"a\"]\n[packages]\npacman = [\"foo\"]\n"+unitList("system", "s.service"),
			map[string]string{"system/etc/c.conf": "c"})
		must(t, e.run("on", "-y", "a"))
		must(t, e.onStage(plan.Packages, nil, func() { e.systemUnit("s.service", wanted, 0o644) }, "on", "-y", "c"))
		contains(t, e.sys.Units(false), "s.service")
		e.nothingToDo()
	})

	t.Run("only root reads it", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads every file")
		}
		e := newEnv(t)
		e.sys.RealSystemctl()
		unit := e.systemUnit("s.service", wanted, 0)
		e.module("over", "", map[string]string{unitEtc + "s.service": alias})
		e.module("b", unitList("system", "s.service"), nil)
		must(t, e.run("on", "-y", "over"))
		must(t, e.run("on", "-y", "b"))
		must(t, e.onStage(plan.SystemTeardown, func() { must(t, os.Chmod(unit, 0o644)) }, nil, "off", "-y", "over"))
		contains(t, e.sys.Units(false), "s.service")
		e.nothingToDo()
	})

	// Enabling again would undo that s.socket was disabled by hand.
	t.Run("not below a layer that stays", func(t *testing.T) {
		e := newEnv(t)
		e.sys.RealSystemctl()
		e.systemUnit("s.socket", socket, 0o644)
		e.systemUnit("s.service", wanted, 0o644)
		for _, name := range []string{"o1", "o2"} {
			e.module(name, "", map[string]string{unitEtc + "s.service": alias + "Also=s.socket\n"})
		}
		e.module("b", unitList("system", "s.service"), nil)
		must(t, e.run("on", "-y", "o1"))
		must(t, e.run("on", "-y", "o2"))
		must(t, e.run("on", "-y", "b"))
		must(t, os.Remove(filepath.Join(e.root, "etc/systemd/system/sockets.target.wants/s.socket")))
		must(t, e.run("off", "-y", "o1"))
		e.planned("root  enable system units for b: s.service", false)
		e.nothingToDo()
	})
}

// A module can list a unit whose only file another one brings. When that one
// goes, nothing can enable the unit, and the run still finishes.
func TestUnitThatLosesItsFile(t *testing.T) {
	for _, tt := range []struct {
		name, listed string
		gone         string // the unit whose file goes
	}{
		{"its own", "s.service", "s.service"},
		{"its template's", "s@x.service", "s@.service"},
		{"of its Also= target", "foo.service", "s.service"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.systemUnit("foo.service", "[Install]\nAlso=s.service\n", 0o644)
			e.module("a", "", map[string]string{unitEtc + tt.gone: wanted})
			e.module("b", unitList("system", tt.listed), nil)
			e.module("d", "conflicts = [\"a\"]\n", map[string]string{"system/etc/d.conf": "d"})
			must(t, e.run("on", "-y", "a"))
			must(t, e.run("on", "-y", "b"))
			must(t, e.run("on", "-y", "d"))
			if strings.Contains(e.out.String(), " enable ") {
				t.Errorf("a unit without a file is enabled:\n%s", e.out.String())
			}
			if e.read("etc/d.conf") != "d" {
				t.Error("d isn't deployed")
			}
			// The next run says what is wrong.
			must(t, e.run("plan"))
			e.planned("root  enable system units for b: "+tt.listed, true)
		})
	}

	t.Run("with its package", func(t *testing.T) {
		e := newEnv(t)
		unit := e.systemUnit("s.service", wanted, 0o644)
		e.module("a", "[packages]\npacman = [\"foo\"]\n", nil)
		e.module("b", unitList("system", "s.service"), nil)
		e.module("d", "conflicts = [\"a\"]\n", map[string]string{"system/etc/d.conf": "d"})
		must(t, e.run("on", "-y", "a"))
		must(t, e.run("on", "-y", "b"))
		must(t, e.onStage(plan.SystemSetup, func() { must(t, os.Remove(unit)) }, nil, "on", "-y", "d"))
	})

	// A unit that has a file and isn't enabled any more still stops root.
	for name, install := range map[string]string{
		"direct":     wanted + "Also=gone.service\n",
		"only Also=": service + "Also=t.service gone.service\n",
	} {
		t.Run("not one that was disabled meanwhile, "+name, func(t *testing.T) {
			e := newEnv(t)
			e.systemUnit("s.service", install, 0o644)
			e.systemUnit("t.service", wanted, 0o644)
			e.module("b", unitList("system", "s.service"), nil)
			e.module("d", "", map[string]string{"system/etc/d.conf": "d"})
			must(t, e.run("on", "-y", "b"))
			err := e.onStage(plan.SystemSetup, func() { e.sys.SetUnits(false) }, nil, "on", "-y", "d")
			if err == nil || !strings.Contains(err.Error(), "changed since the plan was shown") {
				t.Fatalf("on = %v", err)
			}
		})
	}
}

// Whether a unit that stays pulls in one of a module that goes depends on its
// new file, not on the one that goes with that module.
func TestSwapThatChangesAlso(t *testing.T) {
	also := wanted + "Also=s.socket\n"
	for _, tt := range []struct {
		name         string
		old, new     string // s.service
		inOld, inNew bool   // whether they bring s.socket, or a package does
		disable      bool
	}{
		{"dropped, and its file goes", also, wanted, true, false, true},
		{"dropped, and its file stays", also, wanted, false, false, true},
		{"kept", also, also, true, true, false},
		{"added", wanted, also, true, true, false},
	} {
		for _, user := range []bool{false, true} {
			t.Run(tt.name+", "+scopeName(user), func(t *testing.T) {
				e := newEnv(t)
				e.sys.RealSystemctl()
				kind, dir, lib, who := scope(user)
				a := map[string]string{dir + "s.service": tt.old}
				c := map[string]string{dir + "s.service": tt.new}
				if tt.inOld {
					a[dir+"s.socket"] = socket
				} else {
					e.writeUnit(lib, "s.socket", socket)
				}
				if tt.inNew {
					c[dir+"s.socket"] = socket
				}
				e.module("a", unitList(scopeName(user), "s.service", "s.socket"), a)
				e.module("c", "conflicts = [\"a\"]\n"+unitList(scopeName(user), "s.service"), c)
				must(t, e.run("on", "-y", "a"))
				contains(t, e.sys.Units(user), "s.service", "s.socket")
				must(t, e.run("on", "-y", "c"))
				e.planned(who+"  disable "+scopeName(user)+" units of a: s.socket", tt.disable)
				contains(t, e.sys.Units(user), "s.service")
				if tt.disable {
					lacks(t, e.sys.Units(user), "s.socket")
				} else {
					contains(t, e.sys.Units(user), "s.socket")
				}
				if got := e.state(!user).Owned[kind]; len(got) != 1 || strings.Join(got["c"], " ") != "s.service" {
					t.Errorf("owned = %v", got)
				}
				e.nothingToDo()
				must(t, e.run("doctor"))
			})
		}
	}

	// What a package brings isn't known yet, so what is pulled in now stays.
	for _, user := range []bool{false, true} {
		for name, sock := range map[string]string{"": socket, ", each names the other": socket + "Also=s.service\n"} {
			t.Run("to a package, "+scopeName(user)+name, func(t *testing.T) {
				e := newEnv(t)
				e.sys.RealSystemctl()
				_, dir, lib, _ := scope(user)
				e.module("a", unitList(scopeName(user), "s.service", "s.socket"), map[string]string{dir + "s.service": also, dir + "s.socket": sock})
				e.module("c", "conflicts = [\"a\"]\n[packages]\npacman = [\"foo\"]\n"+unitList(scopeName(user), "s.service"),
					map[string]string{"system/etc/c.conf": "c"})
				must(t, e.run("on", "-y", "a"))
				must(t, e.onStage(plan.Packages, nil, func() {
					e.writeUnit(lib, "s.service", also)
					e.writeUnit(lib, "s.socket", sock)
				}, "on", "-y", "c"))
				contains(t, e.sys.Units(user), "s.service", "s.socket")
				e.nothingToDo()
			})
		}
	}
}

// What takes the place of a file can be out of sight. Then the plan can't go by
// the file that it sees below, and what is pulled in now stays.
func TestNewUnitFileOutOfSight(t *testing.T) {
	also := wanted + "Also=s.socket\n"
	for _, below := range []bool{false, true} {
		name := map[bool]string{true: ", with one below", false: ""}[below]
		t.Run("user unit in a system/ tree"+name, func(t *testing.T) {
			e := newEnv(t)
			e.sys.RealSystemctl()
			if below {
				_, _, lib, _ := scope(true)
				e.writeUnit(lib, "s.service", wanted)
			}
			e.module("a", unitList("user", "s.service", "s.socket"), map[string]string{unitConfig + "s.service": also, unitConfig + "s.socket": socket})
			e.module("c", "conflicts = [\"a\"]\n"+unitList("user", "s.service"), map[string]string{
				"system/etc/systemd/user/s.service": also, "system/etc/systemd/user/s.socket": socket})
			must(t, e.run("on", "-y", "a"))
			must(t, e.run("on", "-y", "c"))
			contains(t, e.sys.Units(true), "s.service", "s.socket")
			e.nothingToDo()
		})
	}

	t.Run("of another package", func(t *testing.T) {
		e := newEnv(t)
		e.sys.RealSystemctl()
		e.systemUnit("s.service", wanted, 0o644)
		e.systemUnit("s.socket", socket, 0o644)
		e.module("a", "[packages]\npacman = [\"foo\"]\n"+unitList("system", "s.service", "s.socket"), map[string]string{unitEtc + "s.service": also})
		e.module("c", "conflicts = [\"a\"]\n[packages]\npacman = [\"bar\"]\n"+unitList("system", "s.service"), nil)
		must(t, e.run("on", "-y", "a"))
		must(t, e.onStage(plan.Packages, nil, func() { e.systemUnit("s.service", also, 0o644) }, "on", "-y", "c"))
		contains(t, e.sys.Units(false), "s.service", "s.socket")
		e.nothingToDo()
	})
}

// Disabling a unit can take one along that stays. If enabling that one again would
// also enable the first, both stay, and only the links of the first go, later on.
func TestDisableThatRestoringUndoes(t *testing.T) {
	for _, hidden := range []bool{false, true} {
		t.Run(map[bool]string{true: "only root reads the file", false: "everybody reads the file"}[hidden], func(t *testing.T) {
			e := newEnv(t)
			e.sys.RealSystemctl()
			unit := e.systemUnit("s.service", wanted+"Also=s.socket\n", 0o644)
			e.module("a", unitList("system", "s.socket"), map[string]string{unitEtc + "s.socket": socket + "Also=s.service\n"})
			e.module("b", unitList("system", "s.service"), nil)
			must(t, e.run("on", "-y", "a"))
			must(t, e.run("on", "-y", "b"))
			if hidden {
				if os.Geteuid() == 0 {
					t.Skip("root reads every file")
				}
				must(t, os.Chmod(unit, 0))
			}
			must(t, e.onStage(plan.SystemTeardown, func() { must(t, os.Chmod(unit, 0o644)) }, nil, "off", "-y", "a"))
			// The user's plan can't tell that s.service names s.socket.
			e.planned("root  disable system units of a: s.socket", hidden)
			e.planned("root  remove links of system units that their new files don't ask for: sockets.target.wants/s.socket", !hidden)
			contains(t, e.sys.Units(false), "s.service")
			if hidden {
				contains(t, e.sys.Units(false), "s.socket")
			} else {
				lacks(t, e.sys.Units(false), "s.socket")
			}
			e.nothingToDo()
		})
	}
	// The unit that is enabled again needn't be the one that a module lists.
	t.Run("a unit that a new Also= names", func(t *testing.T) {
		e := newEnv(t)
		e.sys.RealSystemctl()
		e.module("a", unitList("system", "main.service", "s.service", "s.socket"), map[string]string{
			unitEtc + "main.service": wanted,
			unitEtc + "s.service":    wanted + "Also=s.socket\n",
			unitEtc + "s.socket":     socket + "Also=s.service\n",
		})
		e.module("c", "conflicts = [\"a\"]\n"+unitList("system", "main.service"), map[string]string{
			unitEtc + "main.service": wanted + "Also=s.service\n",
			unitEtc + "s.service":    wanted,
		})
		must(t, e.run("on", "-y", "a"))
		must(t, e.run("on", "-y", "c"))
		e.planned("        = s.socket: enabled with s.service (c) through Also=", true)
		if strings.Contains(e.out.String(), "disable") {
			t.Errorf("s.socket stays enabled, but the plan disables it:\n%s", e.out.String())
		}
		contains(t, e.sys.Units(false), "main.service", "s.service")
		e.nothingToDo()
	})

	// Root sees that p.service keeps g.service. It must not find more to disable
	// than the user's plan, which keeps s.socket because of g.service.
	t.Run("a disable that only root knows to stay out", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads every file")
		}
		e := newEnv(t)
		e.sys.RealSystemctl()
		unit := e.systemUnit("p.service", wanted+"Also=g.service\n", 0o644)
		e.systemUnit("g.service", wanted+"Also=s.service\n", 0o644)
		e.systemUnit("s.socket", socket, 0o644)
		e.module("b", unitList("system", "p.service"), nil)
		e.module("a", unitList("system", "s.service", "g.service", "s.socket"), map[string]string{unitEtc + "s.service": wanted + "Also=s.socket\n"})
		e.module("c", "conflicts = [\"a\"]\n"+unitList("system", "s.service"), map[string]string{unitEtc + "s.service": wanted})
		must(t, e.run("on", "-y", "a"))
		must(t, e.run("on", "-y", "b"))
		must(t, os.Chmod(unit, 0))
		must(t, e.onStage(plan.SystemTeardown, func() { must(t, os.Chmod(unit, 0o644)) }, nil, "on", "-y", "c"))
		contains(t, e.sys.Units(false), "g.service", "s.service", "p.service", "s.socket")
	})
}

// A listed unit that has no file, or that somebody masked, doesn't stop a run
// halfway: it is left out with a warning, and the other units are enabled.
func TestUnitThatCannotBeEnabled(t *testing.T) {
	const x, other = "multi-user.target.wants/x.service", "multi-user.target.wants/other.service"
	for _, how := range []string{"no file", "masked"} {
		for _, user := range []bool{false, true} {
			_, _, lib, who := scope(user)
			t.Run(how+", "+scopeName(user), func(t *testing.T) {
				e := newEnv(t)
				e.sys.RealSystemctl()
				e.writeUnit(lib, "x.service", wanted)
				e.writeUnit(lib, "other.service", wanted)
				e.module("a", "", map[string]string{"home/.rc": "a"})
				e.module("m", unitList(scopeName(user), "x.service"), nil)
				e.module("b", "conflicts = [\"a\"]\n", map[string]string{"home/.rc": "b"})
				must(t, e.run("on", "-y", "a"))
				must(t, e.run("on", "-y", "m"))

				file, etc := filepath.Join(e.root, lib, "x.service"), filepath.Join(e.root, "etc/systemd/system")
				if user {
					etc = filepath.Join(e.root, "home/u/.config/systemd/user")
				}
				must(t, os.Remove(filepath.Join(etc, x)))
				left := []string{other}
				if how == "masked" {
					must(t, os.Symlink("/dev/null", filepath.Join(etc, "x.service")))
					left = append(left, "x.service")
				} else {
					must(t, os.Remove(file))
				}
				e.module("m", unitList(scopeName(user), "x.service", "other.service"), nil)

				warning := "warning: x.service, which m lists, has no unit file or is masked; it isn't enabled"
				must(t, e.run("on", "-y", "b"))
				e.planned(warning, true)
				e.hasLinks(user, left...)
				if got := e.hostModules(); !slices.Equal(got, []string{"m", "b"}) {
					t.Errorf("modules = %q", got)
				}

				// The plan keeps the unit until it can be enabled.
				must(t, e.run("apply", "-y"))
				e.planned(who+"  enable "+scopeName(user)+" units for m: x.service", true)
				e.planned(warning, true)
				if how == "masked" {
					must(t, os.Remove(filepath.Join(etc, "x.service")))
				} else {
					e.writeUnit(lib, "x.service", wanted)
				}
				must(t, e.run("apply", "-y"))
				e.planned(warning, false)
				e.hasLinks(user, other, x)
				e.nothingToDo()
			})
		}
	}

	t.Run("fails for another reason", func(t *testing.T) {
		e := newEnv(t)
		e.systemUnit("x.service", wanted, 0o644)
		e.module("m", unitList("system", "x.service", "gone.service"), nil)
		e.sys.FailEnable("x.service", "gone.service")
		if err := e.run("on", "-y", "m"); err == nil {
			t.Errorf("on m succeeded:\n%s", e.out.String())
		}
		e.planned("warning: gone.service, which m lists, has no unit file or is masked; it isn't enabled", true)
	})

	// arcus doesn't look for units in every directory that systemctl does.
	t.Run("unit that only systemctl finds", func(t *testing.T) {
		e := newEnv(t)
		e.sys.FailEnable("gone.service")
		e.module("m", unitList("system", "gone.service", "elsewhere.service"), nil)
		must(t, e.run("on", "-y", "m"))
		contains(t, e.sys.Units(false), "elsewhere.service")
		e.planned("warning: elsewhere.service, which m lists, has no unit file or is masked; it isn't enabled", false)
		e.planned("warning: gone.service, which m lists, has no unit file or is masked; it isn't enabled", true)
	})
}
