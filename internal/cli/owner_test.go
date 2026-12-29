package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/grunclepug/arcus/internal/plan"
	"github.com/grunclepug/arcus/internal/state"
)

const foreign = "belongs to another account or home"

// scratchHome points HOME at another home, as a script that tries out a module
// does: a valid config, and a host file that turns on only that module.
func (e *env) scratchHome() {
	e.t.Helper()
	e.home = filepath.Join(e.t.TempDir(), "scratch")
	must(e.t, os.MkdirAll(e.home, 0o755))
	e.t.Setenv("HOME", e.home)
	e.module("tryout", "[packages]\npacman = [\"nano\"]\n", nil)
	must(e.t, os.WriteFile(e.hostPath(), []byte("modules = [\"tryout\"]\n"), 0o644))
}

// forgetOwner leaves the system state as an older arcus writes it: that drops
// the owner, also when a newer one had recorded it.
func (e *env) forgetOwner() {
	e.t.Helper()
	st := e.state(true)
	st.Owner = nil
	must(e.t, st.Save(filepath.Join(e.root, "var/lib/arcus/state.json")))
}

func (e *env) refused(args ...string) {
	e.t.Helper()
	if err := e.run(args...); err == nil || !strings.Contains(err.Error(), foreign) || !strings.Contains(err.Error(), "arcus claim") {
		e.t.Errorf("%v = %v, want a refusal", args, err)
	}
}

// A run from a scratch home plans from that home's host file, but against the
// machine's one system half, where every module that the host file doesn't have
// looks turned off.
func TestScratchHomeLeavesTheSystemAlone(t *testing.T) {
	for _, recorded := range []bool{true, false} {
		t.Run("recorded="+strconv.FormatBool(recorded), func(t *testing.T) {
			e := newEnv(t)
			e.wlBase()
			must(t, e.run("on", "-y", "wl-base"))
			if !recorded {
				e.forgetOwner()
			}
			packages, before := e.sys.Packages(), e.read("etc/wl-base.conf")
			sudos := e.sudos

			e.scratchHome()
			for _, args := range [][]string{{"apply", "-y"}, {"apply", "-y", "-f"}, {"on", "-y", "tryout"}, {"off", "-y", "-f", "tryout"}, {"machine", "-y"}} {
				e.refused(args...)
			}
			if e.sudos != sudos {
				t.Error("a refused run asked for sudo")
			}
			// Plans still work, and say it.
			for _, args := range [][]string{{"plan"}, {"apply", "-n"}, {"apply", "-n", "--json"}} {
				must(t, e.run(args...))
				if out := e.out.String(); !strings.Contains(out, "foot") || !strings.Contains(out, "a real run is refused") {
					t.Errorf("%v:\n%s", args, out)
				}
			}

			if got := e.sys.Packages(); !slices.Equal(got, packages) {
				t.Errorf("packages = %v, want %v", got, packages)
			}
			if got := e.read("etc/wl-base.conf"); got != before {
				t.Errorf("system file = %q, want %q", got, before)
			}
			contains(t, e.sys.Units(false), "seatd.service")
			contains(t, e.sys.Groups(), "video")
		})
	}
}

// The root stage checks the directories that it is given, whatever the user
// side did.
func TestRootStageChecksTheOwner(t *testing.T) {
	e := newEnv(t)
	e.wlBase()
	must(t, e.run("on", "-y", "wl-base"))
	e.scratchHome()
	a := e.app("")
	a.user = "u"
	must(t, a.load(&opts{}))
	in, err := a.hostSelection(&opts{})
	must(t, err)
	steps, err := a.plan(in, false, nil)
	must(t, err)
	before := e.sys.Packages()
	if err := a.execute(steps, in, &opts{yes: true}); err == nil || !strings.Contains(err.Error(), foreign) {
		t.Fatalf("got %v", err)
	}
	if got := e.sys.Packages(); !slices.Equal(got, before) {
		t.Errorf("packages = %v, want %v", got, before)
	}
}

// HOME and the XDG variables can each lead away by themselves.
func TestOtherDirectoriesAreRefused(t *testing.T) {
	for _, recorded := range []bool{true, false} {
		for variable, dir := range map[string]string{"HOME": ".", "XDG_CONFIG_HOME": ".config", "XDG_STATE_HOME": ".local/state"} {
			t.Run(fmt.Sprintf("%s/recorded=%v", variable, recorded), func(t *testing.T) {
				e := newEnv(t)
				e.wlBase()
				must(t, e.run("on", "-y", "wl-base"))
				if !recorded {
					e.forgetOwner()
				}
				other := filepath.Join(t.TempDir(), "other")
				must(t, os.CopyFS(other, os.DirFS(filepath.Join(e.home, dir))))
				e.sys.SetPackages("glibc") // so there is something to apply
				t.Setenv("XDG_CONFIG_HOME", filepath.Join(e.home, ".config"))
				t.Setenv("XDG_STATE_HOME", filepath.Join(e.home, ".local/state"))
				right := os.Getenv(variable)
				t.Setenv(variable, other)
				e.refused("apply", "-y")
				t.Setenv(variable, right)
				must(t, e.run("apply", "-y"))
			})
		}
	}
}

// copyHome moves HOME to a full copy of the home, whose plan is empty.
func (e *env) copyHome() {
	e.t.Helper()
	home := filepath.Join(e.t.TempDir(), "copy")
	must(e.t, os.CopyFS(home, os.DirFS(e.home)))
	e.home = home
	e.t.Setenv("HOME", home)
}

// rootDirs are the operands that every root operation but update starts with.
func (e *env) rootDirs(op string, operands ...string) []string {
	return rootArgs(op, append([]string{e.home, filepath.Join(e.home, ".config/arcus"), filepath.Join(e.home, ".local/state/arcus")}, operands...)...)
}

// stageArgs is a run of the packages stage.
func (e *env) stageArgs(hash string, modules ...string) []string {
	return rootArgs("stage", append([]string{strconv.Itoa(int(plan.Packages)), hash, e.home, filepath.Join(e.home, ".config/arcus"),
		filepath.Join(e.home, ".cache/arcus"), filepath.Join(e.home, ".local/state/arcus"),
		"false", "false", "false", "local=", "rebuild=", "shown="}, modules...)...)
}

// Every command that changes the system refuses by itself, and so does its root
// side when it is called without it.
func TestEveryChangeChecksTheOwner(t *testing.T) {
	newMachine := func(t *testing.T) *env {
		e := newEnv(t)
		e.module("sys", "[packages]\npacman = [\"foot\", \"gone\"]\n", nil)
		e.module("aur", "[packages]\naur = [\"wlr-randr-git\"]\n", nil)
		must(t, e.run("on", "-y", "sys"))
		must(t, e.run("on", "-y", "aur"))
		return e
	}
	cleanHash := func(e *env) string {
		a := e.app("")
		must(e.t, a.load(&opts{}))
		in, err := a.hostSelection(&opts{})
		must(e.t, err)
		steps, err := a.clean(in, false)
		must(e.t, err)
		return cleanHash(steps, false)
	}
	modules := func(e *env, name string) string { return filepath.Join(e.home, ".config/arcus/modules", name) }
	for _, tc := range []struct {
		name string
		set  func(e *env)
		args []string
		root func(e *env) []string // nil if the change is made by the user side
	}{
		{"clean", func(e *env) { e.sys.SetPackages(append(e.sys.Packages(), "extra")...) }, []string{"clean", "-y"},
			func(e *env) []string { return e.rootDirs("clean", cleanHash(e), "aur", "sys") }},
		{"doctor", func(e *env) { e.sys.SetPackages("foot", "wlr-randr-git") }, []string{"doctor", "--fix"},
			func(e *env) []string { return e.rootDirs("doctor") }},
		{"mv", func(*env) {}, []string{"mv", "sys", "new"},
			func(e *env) []string { return e.rootDirs("mv", "sys", "new", modules(e, "sys"), modules(e, "new")) }},
		{"AUR removal", func(*env) {}, []string{"off", "-y", "aur"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newMachine(t)
			tc.set(e)
			home, sudos, packages, before := e.home, e.sudos, e.sys.Packages(), e.read("var/lib/arcus/state.json")
			e.copyHome()
			err := e.run(tc.args...)
			if err == nil || !strings.Contains(err.Error()+e.out.String(), foreign) {
				t.Errorf("%v = %v:\n%s", tc.args, err, e.out.String())
			}
			if e.sudos != sudos {
				t.Error("the user side asked for sudo")
			}
			if tc.root != nil {
				if err := e.app("").sudo(tc.root(e)); err == nil || !strings.Contains(err.Error(), foreign) {
					t.Errorf("root side: %v", err)
				}
			}
			if got := e.sys.Packages(); !slices.Equal(got, packages) {
				t.Errorf("packages = %v, want %v", got, packages)
			}
			if got := e.read("var/lib/arcus/state.json"); got != before {
				t.Errorf("state = %s, want %s", got, before)
			}

			// From the right home the same calls go through.
			e.home = home
			t.Setenv("HOME", home)
			if tc.root != nil {
				must(t, e.app("").sudo(tc.root(e)))
			} else {
				must(t, e.run(tc.args...))
			}
		})
	}
}

// sudo says who asks: another account is refused on either side, and so is a
// root side that isn't told.
func TestAnotherAccountIsRefused(t *testing.T) {
	e := newEnv(t)
	e.wlBase()
	must(t, e.run("on", "-y", "wl-base"))
	e.module("more", "[packages]\npacman = [\"nano\"]\n", nil)
	a := e.app("")
	a.uid = os.Getuid() + 1
	sudos := e.sudos
	if err := a.run([]string{"on", "-y", "more"}); err == nil || !strings.Contains(err.Error(), "the user is uid") || e.sudos != sudos {
		t.Errorf("another account: %v", err)
	}
	for name, uid := range map[string]int{"another SUDO_UID": os.Getuid() + 1, "no SUDO_UID": 0} {
		a.uid = uid
		if err := a.sudo(e.rootDirs("doctor")); err == nil || !strings.Contains(err.Error(), "the user is uid") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A damaged record is nobody's, and claiming replaces it.
func TestDamagedOwner(t *testing.T) {
	uid := `{"uid": ` + strconv.Itoa(os.Getuid())
	for _, owner := range []string{`{}`, `"u"`, `{"uid": "u"}`, uid + `}`,
		uid + `, "home": ".", "config": ".config/arcus", "state": ".local/state/arcus"}`} {
		t.Run(owner, func(t *testing.T) {
			e := newEnv(t)
			t.Chdir(e.home) // where the relative directories lead to this home
			e.wlBase()
			must(t, e.run("on", "-y", "wl-base"))
			var st map[string]json.RawMessage
			must(t, json.Unmarshal([]byte(e.read("var/lib/arcus/state.json")), &st))
			st["owner"] = json.RawMessage(owner)
			data, err := json.Marshal(st)
			must(t, err)
			must(t, os.WriteFile(filepath.Join(e.root, "var/lib/arcus/state.json"), data, 0o644))

			e.refused("off", "-y", "wl-base")
			contains(t, e.sys.Packages(), "foot")
			must(t, e.app("y\n").run([]string{"claim"}))
			must(t, e.run("off", "-y", "wl-base"))
			lacks(t, e.sys.Packages(), "foot")
		})
	}
}

// Without a recorded owner or a passwd entry, nothing tells whose the system
// is, until it is claimed.
func TestFailedPasswdLookup(t *testing.T) {
	e := newEnv(t)
	e.wlBase()
	must(t, e.run("on", "-y", "wl-base"))
	e.forgetOwner()
	must(t, os.Remove(filepath.Join(e.sys.Dir, "home")))

	if err := e.run("off", "-y", "wl-base"); err == nil || !strings.Contains(err.Error(), "arcus claim") || !strings.Contains(err.Error(), "getent") {
		t.Errorf("off = %v", err)
	}
	contains(t, e.sys.Packages(), "foot")
	must(t, e.app("y\n").run([]string{"claim"}))
	must(t, e.run("off", "-y", "wl-base"))
	lacks(t, e.sys.Packages(), "foot")
}

// A root call that is refused for any reason records no owner either.
func TestRefusedRootCallRecordsNoOwner(t *testing.T) {
	bad := strings.Repeat("0", 64)
	for _, tc := range []struct {
		name string
		set  func(e *env)
		args func(e *env) []string
	}{
		{"stage", nil, func(e *env) []string { return e.stageArgs(bad, "sys") }},
		{"stage, unresolved", nil, func(e *env) []string { return e.stageArgs(bad, "nope") }},
		{"stage, interrupted", func(e *env) { must(e.t, e.loadedHalf(true).layer.Hold()) }, func(e *env) []string { return e.stageArgs(bad, "sys") }},
		{"clean", nil, func(e *env) []string { return e.rootDirs("clean", bad, "sys") }},
		{"machine", nil, func(e *env) []string { return e.rootDirs("machine", bad) }},
		{"mv", nil, func(e *env) []string { return e.rootDirs("mv", "nope", "new", "/nope", "/new") }},
		{"mv, wrong directory", nil, func(e *env) []string {
			return e.rootDirs("mv", "sys", "new", filepath.Join(e.home, ".config/arcus/modules/sys"), "/new")
		}},
	} {
		for _, fresh := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/fresh=%v", tc.name, fresh), func(t *testing.T) {
				e := newEnv(t)
				e.module("sys", "[packages]\npacman = [\"foot\"]\n", nil)
				if !fresh {
					must(t, e.run("on", "-y", "sys"))
					e.forgetOwner()
				}
				if tc.set != nil {
					must(t, os.MkdirAll(filepath.Join(e.root, "var/lib/arcus"), 0o755))
					tc.set(e)
				}
				before := e.read("var/lib/arcus/state.json")
				if err := e.app("").sudo(tc.args(e)); err == nil {
					t.Error("not refused")
				}
				if got := e.read("var/lib/arcus/state.json"); got != before {
					t.Errorf("state = %s, want %s", got, before)
				}
			})
		}
	}
}

// doctor --fix repairs nothing on the root side when it can't record the owner.
func TestDoctorStopsWithoutAnOwner(t *testing.T) {
	e := newEnv(t)
	e.wlBase()
	must(t, e.run("on", "-y", "wl-base"))
	e.forgetOwner()
	must(t, e.loadedHalf(true).layer.Hold())
	dir := filepath.Join(e.root, "var/lib/arcus")
	must(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { must(t, os.Chmod(dir, 0o755)) })

	if err := e.app("").sudo(e.rootDirs("doctor")); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("doctor without a recorded owner: %v", err)
	}
	if out := e.out.String(); strings.Contains(out, "fixed:") {
		t.Errorf("output:\n%s", out)
	}
}

// A system state from before owners were recorded gets one from the next root
// step, also where HOME or an XDG directory isn't the account's usual one.
func TestSetupsWithoutARecordedOwnerKeepWorking(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(e *env)
	}{
		{"usual home", func(*env) {}},
		{"HOME isn't the account's", func(e *env) { e.sys.SetHome("/nonexistent") }},
		{"no usable home", func(e *env) { e.sys.SetHome("/dev/null") }},
		{"XDG_STATE_HOME", func(e *env) { e.t.Setenv("XDG_STATE_HOME", filepath.Join(e.root, "state")) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			tc.set(e)
			e.wlBase()
			must(t, e.run("on", "-y", "wl-base"))
			e.forgetOwner()
			e.module("more", "[packages]\npacman = [\"nano\"]\n", nil)
			must(t, e.run("on", "-y", "more"))
			contains(t, e.sys.Packages(), "nano", "foot")
			if o := e.state(true).Owner; o == nil || o.Home != e.home || o.UID != os.Getuid() {
				t.Errorf("owner = %+v", o)
			}
			must(t, e.run("off", "-y", "more"))
		})
	}
}

// A home that was renamed needs a claim, as it may as well be another one. One
// that a link still leads to is the same.
func TestRenamedHome(t *testing.T) {
	for _, link := range []bool{false, true} {
		t.Run("link="+strconv.FormatBool(link), func(t *testing.T) {
			e := newEnv(t)
			e.module("sys", "[packages]\npacman = [\"foot\"]\n", nil)
			must(t, e.run("on", "-y", "sys"))
			old := e.home
			e.home = filepath.Join(e.root, "home", "new")
			must(t, os.Rename(old, e.home))
			t.Setenv("HOME", e.home)
			e.sys.SetHome(e.home)
			e.module("more", "[packages]\npacman = [\"nano\"]\n", nil)
			if link {
				must(t, os.Symlink(e.home, old))
				must(t, e.run("on", "-y", "more"))
			} else {
				e.refused("on", "-y", "more")
			}
			// A claim records the new name, so that the link can go.
			must(t, e.app("y\n").run([]string{"claim"}))
			if got := e.state(true).Owner.Home; got != e.home {
				t.Errorf("home = %s, want %s", got, e.home)
			}
			must(t, e.run("on", "-y", "more"))
			contains(t, e.sys.Packages(), "foot", "nano")
		})
	}
}

// What touches only the home isn't about the system half, so any home will do.
func TestHomeOnlyModuleFromAnotherHome(t *testing.T) {
	e := newEnv(t)
	e.module("sys", "[packages]\npacman = [\"foot\"]\n", nil)
	must(t, e.run("on", "-y", "sys"))
	must(t, e.run("off", "-y", "sys"))
	e.scratchHome()
	e.module("dots", "", map[string]string{"home/.dotrc": "x"})
	must(t, os.WriteFile(e.hostPath(), nil, 0o644))
	must(t, e.run("on", "-y", "dots"))
	if _, err := os.Stat(filepath.Join(e.home, ".dotrc")); err != nil {
		t.Error(err)
	}
	// An AUR package is on the system, though the user half records it.
	e.module("aur", "[packages]\naur = [\"wlr-randr-git\"]\n", nil)
	e.refused("on", "-y", "aur")
}

func TestClaim(t *testing.T) {
	e := newEnv(t)
	e.wlBase()
	must(t, e.run("on", "-y", "wl-base"))
	oldHome, owner := e.home, *e.state(true).Owner

	// Without a recorded owner, a claim from the right home records it.
	e.forgetOwner()
	must(t, e.app("y\n").run([]string{"claim"}))
	if got := e.state(true).Owner; got == nil || *got != owner {
		t.Errorf("owner = %+v, want %+v", got, owner)
	}
	must(t, e.run("claim"))
	if !strings.Contains(e.out.String(), "already belongs") {
		t.Errorf("claim from the owner's home:\n%s", e.out.String())
	}

	e.scratchHome()
	if err := e.run("claim", "-y"); err == nil {
		t.Error("claim took -y")
	}
	if err := e.run("claim"); err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Errorf("claim without an answer: %v", err)
	}
	if got := *e.state(true).Owner; got != owner {
		t.Errorf("owner = %+v, want %+v", got, owner)
	}
	e.out.Reset()
	must(t, e.app("y\n").run([]string{"claim"}))
	if out := e.out.String(); !strings.Contains(out, oldHome) || !strings.Contains(out, e.home) {
		t.Errorf("claim doesn't say what moves where:\n%s", out)
	}
	want := state.Owner{UID: os.Getuid(), Home: e.home, Config: filepath.Join(e.home, ".config/arcus"), State: filepath.Join(e.home, ".local/state/arcus")}
	if got := *e.state(true).Owner; got != want {
		t.Errorf("owner = %+v, want %+v", got, want)
	}
	contains(t, e.sys.Packages(), "foot") // claiming alone changes nothing else

	must(t, e.run("apply", "-y"))
	contains(t, e.sys.Packages(), "nano")
	lacks(t, e.sys.Packages(), "foot")
	t.Setenv("HOME", oldHome)
	e.refused("apply", "-y")
}
