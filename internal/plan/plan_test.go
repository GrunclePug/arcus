package plan

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/grunclepug/arcus/internal/layer"
	"github.com/grunclepug/arcus/internal/module"
	"github.com/grunclepug/arcus/internal/state"
	"github.com/grunclepug/arcus/internal/system"
)

func set(names ...string) map[string]bool {
	m := map[string]bool{}
	for _, n := range names {
		m[n] = true
	}
	return m
}

// fixture builds modules a (on), b (new) and c (on, being turned off) with
// a home layer where a and c are already deployed.
func fixture(t *testing.T) (Input, Half, string) {
	t.Helper()
	root := t.TempDir()
	modules := module.Set{}
	dirs := map[string]string{}
	for _, name := range []string{"a", "b", "c"} {
		dir := filepath.Join(root, "modules", name)
		if err := os.MkdirAll(filepath.Join(dir, "home"), 0o755); err != nil {
			t.Fatal(err)
		}
		modules[name] = &module.Module{Name: name, Dir: dir}
		dirs[name] = dir
	}
	modules["a"].Packages.AUR = []string{"yay-pkg"}
	modules["a"].Units.User = []string{"mako.service"}
	modules["b"].Units.User = []string{"mako.service", "kanshi.service"}
	modules["b"].Units.Now = true
	modules["c"].Units.Now = true

	home := filepath.Join(root, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	l := layer.NewHome(home, filepath.Join(root, "state"), dirs)
	st := &state.State{}
	for _, name := range []string{"c", "a"} {
		if err := l.Activate(context.Background(), name, st.Modules); err != nil {
			t.Fatal(err)
		}
		st.Modules = append(st.Modules, name)
	}
	st.Own(state.UserUnits, "c", []string{"swayidle.service"})
	st.Own(state.AUR, "c", []string{"old-aur"})

	in := Input{Desired: []string{"a", "b"}, Modules: modules}
	h := Half{
		State:     st,
		Layer:     l,
		Installed: set("old-aur"),
		Units:     set("swayidle.service"),
	}
	return in, h, dirs["a"]
}

func TestUserPlan(t *testing.T) {
	in, h, _ := fixture(t)
	steps, err := User(in, h)
	if err != nil {
		t.Fatal(err)
	}
	want := []Step{
		{Stage: UserTeardown, Op: Disable, Module: "c", Names: []string{"swayidle.service"}, Now: true},
		{Stage: UserTeardown, Op: LayerOff, Module: "c"},
		{Stage: AURRemove, Op: Remove, Names: []string{"old-aur"}},
		{Stage: AURInstall, Op: Install, Module: "a", Names: []string{"yay-pkg"}},
		{Stage: UserSetup, Op: LayerOn, Module: "b"},
		{Stage: UserSetup, Op: Enable, Module: "a", Names: []string{"mako.service"}},
		{Stage: UserSetup, Op: Enable, Module: "b", Names: []string{"kanshi.service"}, Now: true},
	}
	if !reflect.DeepEqual(steps, want) {
		t.Fatalf("got  %+v\nwant %+v", steps, want)
	}
	if got := h.State.Owned[state.AUR]["c"]; len(got) != 1 {
		t.Error("planning must not change the state")
	}
}

// Files added to a module that is already on are picked up by a restack.
func TestRestackWhenAModuleChanged(t *testing.T) {
	in, h, dirA := fixture(t)
	if err := os.WriteFile(filepath.Join(dirA, "home", ".newrc"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	steps, err := User(in, h)
	if err != nil {
		t.Fatal(err)
	}
	var restack []Step
	for _, s := range steps {
		if s.Op == Restack {
			restack = append(restack, s)
		}
	}
	if len(restack) != 1 || restack[0].Module != "a" || len(restack[0].Changes) != 1 || restack[0].Changes[0][0] != '+' {
		t.Fatalf("restack steps = %+v", restack)
	}
}

// Packages taken over, pacman and AUR, become explicitly installed in one
// root step, unless they are already.
func TestMarkAdopted(t *testing.T) {
	modules := module.Set{"a": {Name: "a"}}
	modules["a"].Packages.Pacman = []string{"dep", "explicit", "missing"}
	modules["a"].Packages.AUR = []string{"aur-dep", "aur-explicit", "aur-owned"}
	user := &state.State{}
	user.Own(state.AUR, "a", []string{"aur-owned"})
	in := Input{Desired: []string{"a"}, Modules: modules}
	h := Half{
		State:     &state.State{},
		Layer:     layer.NewSystem(t.TempDir(), t.TempDir(), nil),
		Installed: set("dep", "explicit", "aur-dep", "aur-explicit", "aur-owned"),
		User:      user,
		Explicit:  set("explicit", "aur-explicit"),
	}
	marks := func(h Half) []string {
		steps, err := System(in, h)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range steps {
			if s.Op == MarkAdopted {
				if s.Stage != SystemTeardown {
					t.Errorf("stage = %v", s.Stage)
				}
				return s.Names
			}
		}
		return nil
	}

	if got := Adopted(in, h); !slices.Equal(got, []string{"aur-dep", "aur-explicit", "dep", "explicit"}) {
		t.Errorf("adopted = %v", got)
	}
	if got := marks(h); !slices.Equal(got, []string{"aur-dep", "dep"}) {
		t.Errorf("marked = %v", got)
	}
	h.User = nil // no module lists an AUR package: the user half isn't read
	if got := marks(h); !slices.Equal(got, []string{"dep"}) {
		t.Errorf("marked without the user half = %v", got)
	}
	h.Explicit = set("dep", "explicit")
	if got := marks(h); got != nil {
		t.Errorf("marked though all are explicit: %v", got)
	}
}

func TestSystemPackagesAndGroups(t *testing.T) {
	modules := module.Set{
		"a": {Name: "a"},
		"b": {Name: "b"},
	}
	modules["a"].Packages.Pacman = []string{"foot", "wmenu", "go"}
	modules["b"].Packages.Pacman = []string{"foot", "river"}
	modules["b"].Groups = []string{"video"}
	st := &state.State{}
	st.Own(state.Pacman, "gone", []string{"oldpkg", "go"})
	st.Own(state.Groups, "gone", []string{"input"})

	in := Input{Desired: []string{"a", "b"}, Modules: modules, Protected: []string{"base"}}
	h := Half{
		State:     st,
		Layer:     layer.NewSystem(t.TempDir(), t.TempDir(), nil),
		Installed: set("wmenu", "go", "oldpkg"),
		Groups:    set("wheel", "input"),
	}
	steps, err := System(in, h)
	if err != nil {
		t.Fatal(err)
	}
	want := []Step{
		{Stage: SystemTeardown, Op: Leave, Names: []string{"input"}},
		{Stage: SystemTeardown, Op: MarkAdopted, Names: []string{"wmenu"}},
		{Stage: Packages, Op: Remove, Names: []string{"oldpkg"}}, // go moves to a, which declares it
		{Stage: Packages, Op: Adopt, Of: state.Pacman, Module: "a", Names: []string{"wmenu"}},
		{Stage: Packages, Op: Install, Module: "a", Names: []string{"foot"}},
		{Stage: Packages, Op: Install, Module: "b", Names: []string{"river"}},
		// No layer steps: neither module has a system/ tree.
		{Stage: SystemSetup, Op: Join, Module: "b", Names: []string{"video"}},
	}
	if !reflect.DeepEqual(steps, want) {
		t.Fatalf("got  %+v\nwant %+v", steps, want)
	}
}

func TestMergeByStageAndHash(t *testing.T) {
	system := []Step{{Stage: SystemTeardown, Op: LayerOff, Module: "x"}, {Stage: SystemSetup, Op: LayerOn, Module: "y"}}
	user := []Step{{Stage: UserTeardown, Op: LayerOff, Module: "x"}, {Stage: UserSetup, Op: LayerOn, Module: "y"}}
	steps := Merge(system, user)

	var stages []Stage
	for _, g := range ByStage(steps) {
		stages = append(stages, g[0].Stage)
	}
	if want := []Stage{UserTeardown, SystemTeardown, SystemSetup, UserSetup}; !reflect.DeepEqual(stages, want) {
		t.Fatalf("stages = %v, want %v", stages, want)
	}
	for stage, root := range map[Stage]bool{UserTeardown: false, SystemTeardown: true, AURRemove: false, Packages: true, AURInstall: false, SystemSetup: true, UserSetup: false} {
		if stage.Root() != root {
			t.Errorf("stage %d: Root() = %v", stage, !root)
		}
	}

	a, b := Filter(steps, SystemSetup), Filter(steps, SystemSetup)
	if Hash(a) != Hash(b) {
		t.Error("hash must be deterministic")
	}
	a[0].Changes = []string{"+ /etc/x.conf"}
	b[0].Changes = []string{"! /etc/x.conf (kept as .arcus/x.conf/orig)"}
	if Hash(a) != Hash(b) {
		t.Error("a file that an earlier stage created must hash identically to a new file")
	}
	b[0].Digests = map[string]string{"b": "deadbeef"}
	if Hash(a) == Hash(b) {
		t.Error("hash must change when layer digest changes")
	}
	b[0].Digests = nil
	b[0].Changes = append(b[0].Changes, "~ /etc/x.conf")
	if Hash(a) == Hash(b) {
		t.Error("hash must change with what is deployed")
	}
	b[0].Module = "z"
	if Hash(a) == Hash(b) {
		t.Error("hash must change with the steps")
	}

	x := []Step{{Stage: LocalPackages, Op: RemoveConflicting, Names: []string{"old"}, Changes: []string{"x old: conflicts with new"}}}
	y := slices.Clone(x)
	y[0].Changes = []string{"x old: conflicts with new; needed by a"}
	if Hash(x) != Hash(y) {
		t.Error("what needs a conflicting package must not change the hash")
	}
	y[0].Changes = []string{"x old: conflicts with newer"}
	if Hash(x) == Hash(y) {
		t.Error("hash must change with what a conflicting package conflicts with")
	}
	x[0].Stage, y[0].Stage = Packages, Packages
	y[0].Changes = []string{"x old: conflicts with new; needed by a"}
	if Hash(x) == Hash(y) {
		t.Error("what needs a repository package being removed must change the hash")
	}

	rAdd := []Step{{Stage: SystemSetup, Op: Restack, Module: "sec", Names: []string{"sec"}, Changes: []string{"+ /etc/sudoers.d/10-wheel"}}}
	rBak := []Step{{Stage: SystemSetup, Op: Restack, Module: "sec", Names: []string{"sec"}, Changes: []string{"! /etc/sudoers.d/10-wheel" + keptAsBackup}}}
	if Hash(rAdd) != Hash(rBak) {
		t.Error("restack add over existing file must hash identically to restack add into empty path")
	}
	rOther := []Step{{Stage: SystemSetup, Op: Restack, Module: "sec", Names: []string{"sec"}, Changes: []string{"! /etc/sudoers.d/20-other" + keptAsBackup}}}
	if Hash(rAdd) == Hash(rOther) {
		t.Error("changing the added path in a restack must change the hash")
	}
	rNewAdd := []Step{{Stage: SystemSetup, Op: Restack, Module: "sec", Names: []string{"sec", "extra"}, Changes: []string{"+ /etc/sudoers.d/10-wheel", "+ /etc/other.conf"}}}
	rNewBak := []Step{{Stage: SystemSetup, Op: Restack, Module: "sec", Names: []string{"sec", "extra"}, Changes: []string{"+ /etc/sudoers.d/10-wheel", "! /etc/other.conf (kept as .arcus/other.conf/orig)"}}}
	if Hash(rNewAdd) != Hash(rNewBak) {
		t.Error("new-layer replacement lines in a restack must canonicalize to added lines in Hash")
	}
}

func localSteps(names ...string) []Step {
	var steps []Step
	for _, n := range names {
		steps = append(steps, Step{Stage: LocalPackages, Op: InstallLocal, Module: "m", Names: []string{n}})
	}
	return steps
}

// localBatches plans every batch with nextBatch, installing each one.
func localBatches(pending []Step, incoming, installed map[string]system.Package) ([][]string, error) {
	installed = maps.Clone(installed)
	var out [][]string
	for len(pending) > 0 {
		batch, err := nextBatch(pending, incoming, installed)
		if err != nil {
			return nil, err
		}
		var names []string
		for _, s := range batch {
			names = append(names, s.Names[0])
			installed[s.Names[0]] = incoming[s.Names[0]]
		}
		pending = slices.DeleteFunc(pending, func(s Step) bool { return slices.Contains(names, s.Names[0]) })
		out = append(out, names)
	}
	return out, nil
}

// Own builds wait for the pending own builds they need to build, by name
// or through what those provide, in as few batches as that allows.
func TestLocalBatches(t *testing.T) {
	for _, c := range []struct {
		name     string
		order    []string
		incoming map[string]system.Package
		want     [][]string
		err      string
	}{
		{"unrelated", []string{"a", "b"}, map[string]system.Package{"a": {BuildDepends: []string{"glibc"}}}, [][]string{{"a", "b"}}, ""},
		{"chain", []string{"c", "b", "a"}, map[string]system.Package{
			"c": {BuildDepends: []string{"b>=1"}}, "b": {BuildDepends: []string{"a"}},
		}, [][]string{{"a"}, {"b"}, {"c"}}, ""},
		{"diamond", []string{"top", "left", "right", "root", "other"}, map[string]system.Package{
			"top": {BuildDepends: []string{"left", "right"}}, "left": {BuildDepends: []string{"root"}}, "right": {BuildDepends: []string{"root"}},
		}, [][]string{{"root", "other"}, {"left", "right"}, {"top"}}, ""},
		{"provides", []string{"consumer", "libfoo-git"}, map[string]system.Package{
			"consumer": {BuildDepends: []string{"libfoo>=1"}}, "libfoo-git": {Provides: []string{"libfoo=1.2"}},
		}, [][]string{{"libfoo-git"}, {"consumer"}}, ""},
		{"own provide", []string{"a"}, map[string]system.Package{"a": {Provides: []string{"a-virtual"}, BuildDepends: []string{"a-virtual"}}}, [][]string{{"a"}}, ""},
		{"already built", []string{"a", "b"}, map[string]system.Package{"a": {}, "b": {BuildDepends: nil}}, [][]string{{"a", "b"}}, ""},
		{"provided already", []string{"consumer", "libfoo-git"}, map[string]system.Package{
			"consumer": {BuildDepends: []string{"libbar"}}, "libfoo-git": {Provides: []string{"libbar"}},
		}, [][]string{{"consumer", "libfoo-git"}}, ""},
		{"installed older", []string{"consumer", "base"}, map[string]system.Package{"consumer": {BuildDepends: []string{"base"}}}, [][]string{{"base"}, {"consumer"}}, ""},
		{"cycle", []string{"x", "a", "b", "c"}, map[string]system.Package{
			"x": {BuildDepends: []string{"a"}}, "a": {BuildDepends: []string{"b"}, Provides: []string{"virt"}},
			"b": {BuildDepends: []string{"c"}}, "c": {BuildDepends: []string{"virt"}},
		}, nil, "own builds need each other in a cycle: a → b → c → a"},
		{"any provider", []string{"consumer", "provider1", "provider2"}, map[string]system.Package{
			"consumer":  {BuildDepends: []string{"virt"}},
			"provider1": {Provides: []string{"virt"}, BuildDepends: []string{"consumer"}},
			"provider2": {Provides: []string{"virt"}},
		}, [][]string{{"provider2"}, {"consumer"}, {"provider1"}}, ""},
		{"installed too old", []string{"consumer", "upgrade"}, map[string]system.Package{
			"consumer": {BuildDepends: []string{"libbar>=3"}}, "upgrade": {Provides: []string{"libbar=3"}},
		}, [][]string{{"upgrade"}, {"consumer"}}, ""},
		{"install with what it needs", []string{"app", "lib", "tool"}, map[string]system.Package{
			"app": {Depends: []string{"lib"}}, "lib": {BuildDepends: []string{"tool"}},
		}, [][]string{{"tool"}, {"app", "lib"}}, ""},
		{"install needs each other", []string{"a", "b"}, map[string]system.Package{
			"a": {Depends: []string{"b"}}, "b": {Depends: []string{"a"}},
		}, [][]string{{"a", "b"}}, ""},
		{"install waits for a build", []string{"app", "lib", "tool"}, map[string]system.Package{
			"app": {Depends: []string{"lib"}}, "lib": {BuildDepends: []string{"tool"}}, "tool": {BuildDepends: []string{"app"}},
		}, nil, "own builds need each other in a cycle: app → lib → tool → app"},
	} {
		t.Run(c.name, func(t *testing.T) {
			installed := map[string]system.Package{"base": {}, "libbar-bin": {Provides: []string{"libbar=2"}}}
			got, err := localBatches(localSteps(c.order...), c.incoming, installed)
			if c.err != "" {
				if err == nil || err.Error() != c.err {
					t.Fatalf("err = %v, want %s", err, c.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("batches = %v, want %v", got, c.want)
			}
		})
	}
}

// Each batch is built, then installed after the removal of what it
// conflicts with, as the earlier stages and batches leave the system: a
// package that the AUR removal or package stage removes or installs, or
// that an earlier batch installs, counts as such.
func TestLocal(t *testing.T) {
	m := &module.Module{Name: "m"}
	m.Packages.Local = []string{"a", "replacement"}
	in := Input{Desired: []string{"m"}, Modules: module.Set{"m": m}}
	h := Half{
		Packages: map[string]system.Package{"old": {}, "gone": {Conflicts: []string{"a"}}, "old-aur": {Provides: []string{"virt"}}},
		Incoming: map[string]system.Package{
			"term":        {Conflicts: []string{"a"}},
			"a":           {BuildDepends: []string{"old", "virt"}},
			"virt-git":    {Provides: []string{"virt"}},
			"replacement": {BuildDepends: []string{"a"}, Provides: []string{"old"}, Conflicts: []string{"old", "term"}},
		},
	}
	user := Step{Stage: AURInstall, Op: Install, Module: "m", Names: []string{"aur"}}
	aur := Step{Stage: AURRemove, Op: Remove, Names: []string{"old-aur"}}
	remove := Step{Stage: Packages, Op: Remove, Names: []string{"gone"}}
	install := Step{Stage: Packages, Op: Install, Module: "m", Names: []string{"term"}}
	stale := Step{Stage: LocalPackages, Op: RemoveConflicting, Names: []string{"stale"}}
	m.Packages.Local = append(m.Packages.Local, "virt-git")
	local := localSteps("replacement", "a", "virt-git")
	steps := slices.Concat([]Step{aur, remove, install, stale}, local, []Step{user})
	got, err := Local(in, h, steps)
	if err != nil {
		t.Fatal(err)
	}
	build := func(s Step) Step { s.Stage, s.Op = Build, BuildLocal; return s }
	want := []Step{
		aur, remove, install,
		build(local[2]),
		local[2],
		build(local[1]),
		{Stage: LocalPackages, Op: RemoveConflicting, Names: []string{"term"}, Changes: []string{"x term: conflicts with a"}},
		local[1],
		build(local[0]),
		{Stage: LocalPackages, Op: RemoveConflicting, Names: []string{"old"}, Changes: []string{"x old: conflicts with replacement"}},
		local[0],
		user,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	if _, ok := h.Packages["a"]; ok {
		t.Error("Local changed the caller's packages")
	}

	if got, _ := Local(in, h, []Step{user}); !reflect.DeepEqual(got, []Step{user}) {
		t.Fatalf("no own builds: %+v", got)
	}
}

// What pacman installs along with a repository package is there for the own
// builds, and so is what an earlier step removed if that needs it again.
func TestLocalAfterDependencies(t *testing.T) {
	m := &module.Module{Name: "m"}
	m.Packages.Local = []string{"own"}
	in := Input{Desired: []string{"m"}, Modules: module.Set{"m": m}}
	h := Half{
		Packages: map[string]system.Package{
			"back": {Depends: []string{"back2"}}, "back2": {}, "replaced": {}, "unneeded": {},
			"old": {RequiredBy: []string{"steam"}}, "steam": {},
		},
		Incoming: map[string]system.Package{
			"new":   {Depends: []string{"along>=1", "along<2", "back", "replaced"}},
			"along": {Depends: []string{"old=2", "virt2"}, Provides: []string{"replaced=3"}},
			"pick":  {Provides: []string{"virt2"}},
			"old":   {},
			"own":   {Conflicts: []string{"along", "back", "back2", "old", "pick", "replaced", "unneeded"}},
		},
	}
	local := localSteps("own")
	got, err := Local(in, h, append([]Step{
		{Stage: Packages, Op: Remove, Names: []string{"back", "back2", "replaced", "unneeded"}},
		{Stage: Packages, Op: Install, Module: "m", Names: []string{"new"}},
	}, local...))
	if err != nil {
		t.Fatal(err)
	}
	want := Step{Stage: LocalPackages, Op: RemoveConflicting, Names: []string{"along", "back", "back2", "old", "pick"}, Changes: []string{
		"x along: conflicts with own; needed by new",
		"x back: conflicts with own; needed by new",
		"x back2: conflicts with own; needed by back",
		"x old: conflicts with own; needed by steam along",
		"x pick: conflicts with own; needed by along",
	}}
	if i := slices.IndexFunc(got, func(s Step) bool { return s.Op == RemoveConflicting }); i < 0 || !reflect.DeepEqual(got[i], want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	if len(h.Packages["old"].RequiredBy) != 1 {
		t.Error("Local changed the caller's packages")
	}
}

func TestOwnBuilds(t *testing.T) {
	dir := t.TempDir()
	recipe := filepath.Join(dir, "pkg", "waylock-arcus")
	if err := os.MkdirAll(recipe, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(recipe, "PKGBUILD"), []byte("pkgname=waylock-arcus\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := &module.Module{Name: "wl-base", Dir: dir}
	m.Packages.Local = []string{"waylock-arcus"}
	in := Input{Desired: []string{"wl-base"}, Modules: module.Set{"wl-base": m}}
	h := Half{State: &state.State{}, Layer: layer.NewSystem(t.TempDir(), t.TempDir(), nil)}
	hash, err := module.RecipeHash(recipe)
	if err != nil {
		t.Fatal(err)
	}

	steps, err := System(in, h)
	if err != nil {
		t.Fatal(err)
	}
	install := Step{Stage: LocalPackages, Op: InstallLocal, Module: "wl-base", Names: []string{"waylock-arcus"}, Recipe: hash}
	if !reflect.DeepEqual(steps, []Step{install}) {
		t.Fatalf("missing build: %+v", steps)
	}
	merged, err := Local(in, Half{Incoming: map[string]system.Package{"waylock-arcus": {}}}, Merge(steps, nil))
	if err != nil {
		t.Fatal(err)
	}
	build := Step{Stage: Build, Op: BuildLocal, Module: "wl-base", Names: []string{"waylock-arcus"}, Recipe: hash}
	if !reflect.DeepEqual(merged, []Step{build, install}) {
		t.Fatalf("merged: %+v", merged)
	}

	// Installed with a matching Built hash but no Local owner (legacy stale Built):
	// still plans InstallLocal, and MarkAdopted if not explicit.
	h.Installed = set("waylock-arcus")
	h.Explicit = set("waylock-arcus")
	h.State.Built = map[string]string{"waylock-arcus": hash}
	over := install
	over.Look = []string{"replaces the installed waylock-arcus"}
	if steps, _ := System(in, h); !reflect.DeepEqual(steps, []Step{over}) {
		t.Fatalf("stale unowned Built: %+v, want %+v", steps, []Step{over})
	}

	// Installed, owned under Local, and built from this recipe: nothing to do,
	// unless a rebuild is asked for.
	h.State.Own(state.Local, "wl-base", []string{"waylock-arcus"})
	if steps, _ := System(in, h); len(steps) != 0 {
		t.Fatalf("current build: %+v", steps)
	}
	in.Rebuild = []string{"waylock-arcus"}
	if steps, _ := System(in, h); !reflect.DeepEqual(steps, []Step{install}) {
		t.Fatalf("rebuild: %+v", steps)
	}
	in.Rebuild = nil

	// Transferring an owned build to another module with the same recipe only hands over.
	m2 := &module.Module{Name: "wl-alt", Dir: dir}
	m2.Packages.Local = []string{"waylock-arcus"}
	inTransfer := Input{Desired: []string{"wl-alt"}, Modules: module.Set{"wl-base": m, "wl-alt": m2}}
	if steps, err := System(inTransfer, h); err != nil || !reflect.DeepEqual(steps, []Step{{Stage: Packages, Op: HandOver, Of: state.Local, Changes: []string{"waylock-arcus: wl-base → wl-alt"}}}) {
		t.Fatalf("local-to-local transfer: %+v, err=%v", steps, err)
	}

	// A changed recipe is rebuilt.
	if err := os.WriteFile(filepath.Join(recipe, "bordercolors.patch"), []byte("+color"), 0o644); err != nil {
		t.Fatal(err)
	}
	if steps, _ := System(in, h); len(steps) != 1 || steps[0].Recipe == hash {
		t.Fatalf("changed recipe: %+v", steps)
	}

	// Turned off: an owned build is removed.
	in.Desired = nil
	if steps, _ := System(in, h); !reflect.DeepEqual(steps, []Step{{Stage: Packages, Op: RemoveLocal, Names: []string{"waylock-arcus"}}}) {
		t.Fatalf("off: %+v", steps)
	}
}

// What stays installed decides what goes with the packages to remove, as with
// pacman -Rns: "a b" means that a needs b.
func TestCascade(t *testing.T) {
	for _, tt := range []struct {
		name     string
		remove   []string
		requires []string
		explicit []string
		keep     []string
		want     []string
	}{
		{"nothing needs them", []string{"a", "b"}, nil, nil, nil, []string{"a", "b"}},
		{"needed by one that stays", []string{"a", "b"}, []string{"steam a"}, nil, nil, []string{"b"}},
		{"needed by one that goes", []string{"a", "b"}, []string{"b a"}, nil, nil, []string{"a", "b"}},
		{"needed through one that stays", []string{"a", "b"}, []string{"b a", "steam b"}, nil, nil, nil},
		{"dependency", []string{"a"}, []string{"a x", "x y"}, nil, nil, []string{"a", "x", "y"}},
		{"explicit dependency", []string{"a"}, []string{"a x", "x y"}, []string{"x"}, nil, []string{"a"}},
		{"kept dependency", []string{"a"}, []string{"a x", "x y"}, nil, []string{"x"}, []string{"a"}},
		{"dependency needed elsewhere", []string{"a"}, []string{"a x", "x y", "steam y"}, nil, nil, []string{"a", "x"}},
		{"needed by a dependency that goes along", []string{"a", "b"}, []string{"a x", "x b"}, []string{"b"}, nil, []string{"a", "b", "x"}},
		{"needed by a dependency that stays", []string{"a", "b"}, []string{"a x", "x b", "steam x"}, nil, nil, []string{"a"}},
		{"dependencies that need each other", []string{"a"}, []string{"a x", "x y", "y x"}, nil, nil, []string{"a", "x", "y"}},
		{"orphan of something else", []string{"a"}, []string{"y x"}, nil, nil, []string{"a"}},
		{"dependency of one that stays", []string{"a", "b"}, []string{"steam a", "a x"}, nil, nil, []string{"b"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			installed := map[string]system.Package{}
			for _, n := range []string{"a", "b", "x", "y", "steam"} {
				installed[n] = system.Package{Explicit: n == "steam" || slices.Contains(tt.explicit, n)}
			}
			for _, r := range tt.requires {
				by, n, _ := strings.Cut(r, " ")
				p := installed[n]
				p.RequiredBy = append(p.RequiredBy, by)
				installed[n] = p
			}
			if got := slices.Sorted(maps.Keys(cascade(tt.remove, installed, set(tt.keep...)))); !slices.Equal(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

// An installed package that a package to install conflicts with, either
// way round and through what it provides, is removed right before that
// install; a versioned conflict is left to pacman.
func TestConflicts(t *testing.T) {
	m := &module.Module{Name: "stream"}
	m.Packages.Pacman = []string{"river", "foot"}
	m.Packages.Local = []string{"waylock-arcus"}
	in := Input{Desired: []string{"stream"}, Modules: module.Set{"stream": m}}
	h := Half{
		Packages: map[string]system.Package{
			"river-classic": {Conflicts: []string{"river"}},
			"waylock":       {RequiredBy: []string{"pg-lock"}},
			"alacritty":     {},
			"old-term":      {Provides: []string{"terminal=1"}},
			"pg-lock":       {},
		},
		Incoming: map[string]system.Package{
			"river":         {},
			"foot":          {Conflicts: []string{"terminal<2"}},
			"waylock-arcus": {Provides: []string{"waylock=1.6.0"}, Conflicts: []string{"waylock"}},
		},
	}
	install := Step{Stage: Packages, Op: Install, Module: "stream", Names: []string{"river", "foot"}}
	local := Step{Stage: LocalPackages, Op: InstallLocal, Module: "stream", Names: []string{"waylock-arcus"}}
	got, err := Conflicts(in, h, []Step{install, local})
	if err != nil {
		t.Fatal(err)
	}
	want := []Step{
		{Stage: Packages, Op: RemoveConflicting, Names: []string{"river-classic"}, Changes: []string{"x river-classic: conflicts with river"}},
		install,
		{Stage: LocalPackages, Op: RemoveConflicting, Names: []string{"waylock"}, Changes: []string{"x waylock: conflicts with waylock-arcus; needed by pg-lock"}},
		local,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}

	// A package that a desired module lists is never removed for another.
	h.Packages["alacritty"] = system.Package{Conflicts: []string{"foot"}}
	m.Packages.Pacman = append(m.Packages.Pacman, "alacritty")
	if _, err := Conflicts(in, h, []Step{install}); err == nil || err.Error() != "foot conflicts with alacritty, which module stream lists" {
		t.Fatalf("got %v", err)
	}

	// When a package is replaced in the same transaction, check conflicts
	// against its incoming metadata rather than its obsolete installed copy.
	bm := &module.Module{Name: "b"}
	bm.Packages.Local = []string{"base", "app"}
	bin := Input{Desired: []string{"b"}, Modules: module.Set{"b": bm}}
	batch := []Step{
		{Stage: LocalPackages, Op: InstallLocal, Module: "b", Names: []string{"base"}},
		{Stage: LocalPackages, Op: InstallLocal, Module: "b", Names: []string{"app"}},
	}
	bh := Half{
		Packages: map[string]system.Package{"base": {Provides: []string{"old-api"}}},
		Incoming: map[string]system.Package{
			"base": {},
			"app":  {Conflicts: []string{"old-api"}},
		},
	}
	got, err = Conflicts(bin, bh, batch)
	if err != nil {
		t.Fatalf("same-batch replacement should not conflict with dropped provide: %v", err)
	}
	if !reflect.DeepEqual(got, batch) {
		t.Fatalf("got  %+v\nwant %+v", got, batch)
	}
	bh.Incoming["base"] = system.Package{Provides: []string{"old-api"}}
	if _, err := Conflicts(bin, bh, batch); err == nil || err.Error() != "app conflicts with base, which module b lists" {
		t.Fatalf("same-batch genuine conflict: got %v", err)
	}
}

// A provider that an earlier batch removes for a conflict no longer
// satisfies what a later build needs.
func TestLocalRemovedProvider(t *testing.T) {
	m := &module.Module{Name: "m"}
	m.Packages.Local = []string{"consumer", "provider", "remover"}
	in := Input{Desired: []string{"m"}, Modules: module.Set{"m": m}}
	h := Half{
		Packages: map[string]system.Package{"old": {Provides: []string{"virt"}}},
		Incoming: map[string]system.Package{
			"consumer": {BuildDepends: []string{"remover", "virt"}},
			"provider": {BuildDepends: []string{"remover"}, Provides: []string{"virt"}},
			"remover":  {Conflicts: []string{"old"}},
		},
	}
	got, err := Local(in, h, localSteps("consumer", "provider", "remover"))
	if err != nil {
		t.Fatal(err)
	}
	var installs []string
	for _, s := range got {
		if s.Op == InstallLocal {
			installs = append(installs, s.Names[0])
		}
	}
	if want := []string{"remover", "provider", "consumer"}; !reflect.DeepEqual(installs, want) {
		t.Fatalf("installs = %v, want %v", installs, want)
	}
}

// pkg is a test package: "p:virt" provides virt, "c:x" conflicts with x,
// "d:virt" depends on it, "b:base" needs it to build.
func pkg(fields ...string) system.Package {
	var p system.Package
	for _, f := range fields {
		k, v, _ := strings.Cut(f, ":")
		switch k {
		case "p":
			p.Provides = append(p.Provides, v)
		case "c":
			p.Conflicts = append(p.Conflicts, v)
		case "d":
			p.Depends = append(p.Depends, v)
		case "b":
			p.BuildDepends = append(p.BuildDepends, v)
		}
	}
	return p
}

// batchesOf plans own builds with Local, conflict removals included, and
// returns the installs of each batch, sorted within a batch.
func batchesOf(installed, incoming map[string]system.Package, order []string) ([][]string, error) {
	m := &module.Module{Name: "m"}
	m.Packages.Local = order
	in := Input{Desired: []string{"m"}, Modules: module.Set{"m": m}}
	steps, err := Local(in, Half{Packages: installed, Incoming: incoming}, localSteps(order...))
	if err != nil {
		return nil, err
	}
	var out [][]string
	building := true
	for _, s := range steps {
		switch s.Op {
		case BuildLocal:
			if !building {
				building = true
			}
		case InstallLocal:
			if building {
				out = append(out, nil)
				building = false
			}
			out[len(out)-1] = append(out[len(out)-1], s.Names[0])
		}
	}
	for _, b := range out {
		slices.Sort(b)
	}
	return out, nil
}

// permutations returns every order of names.
func permutations(names []string) [][]string {
	if len(names) <= 1 {
		return [][]string{slices.Clone(names)}
	}
	var out [][]string
	for i := range names {
		rest := slices.Concat(names[:i], names[i+1:])
		for _, p := range permutations(rest) {
			out = append(out, append([]string{names[i]}, p...))
		}
	}
	return out
}

// A batch never removes an installed package one of its installs needs
// unless something in the batch provides it again; the consumer waits
// instead. Each case gives the same batches in every pending order, unless
// it is a fixed-order case.
func TestLocalKeepsWhatABatchNeeds(t *testing.T) {
	type world map[string]system.Package
	for _, c := range []struct {
		name      string
		installed world
		incoming  world
		want      string // batches, "|"-separated; "cycle" for a refusal
		fixed     []string
	}{
		{"remover is not the provider",
			world{"x": pkg("p:virt")},
			world{"c": pkg("d:virt"), "r": pkg("c:x"), "p": pkg("p:virt", "b:b"), "b": {}},
			"b r|c p", nil},
		{"the installed package declares the conflict",
			world{"x": pkg("p:virt", "c:r")},
			world{"c": pkg("d:virt"), "r": {}, "p": pkg("p:virt", "b:b"), "b": {}},
			"b r|c p", nil},
		{"the replacement builds with what needs the replaced",
			world{"x": pkg("p:virt")},
			world{"c": pkg("d:virt"), "p": pkg("p:virt", "c:x", "b:c")},
			"c|p", nil},
		{"order case: the remover waits with its dependency",
			world{"x": pkg("p:virt")},
			world{"c": pkg("d:virt"), "r": pkg("c:x", "d:b"), "b": pkg("b:c"), "p": pkg("p:virt", "b:c")},
			"c|b p r", nil},
		{"order case: an upgrade that stops providing",
			world{"x": pkg("p:w")},
			world{"x": pkg("d:a"), "a": pkg("p:w", "d:v"), "b": pkg("p:v", "d:c", "b:c"), "c": pkg("d:w")},
			"c|a b x", nil},
		{"own provides is no need",
			world{},
			world{"e": pkg("p:virt", "d:virt"), "b": pkg("p:virt", "b:e")},
			"e|b", nil},
		{"own provides is still a build need",
			world{},
			world{"e": pkg("p:virt", "b:virt"), "p": pkg("p:virt")},
			"p|e", nil},
		{"a build has what its own install will remove",
			world{"x": pkg("p:virt")},
			world{"c": pkg("b:virt", "c:x"), "p": pkg("p:virt", "b:c")},
			"c|p", nil},
		{"versioned own provides waits",
			world{},
			world{"e": pkg("p:virt", "d:virt>=2"), "b": pkg("p:virt=2", "b:z"), "z": {}},
			"z|b e", nil},
		{"a dropped consumer comes back when its remover has to wait",
			world{"x": pkg("p:virt")},
			world{"c": pkg("d:virt"), "r": pkg("c:x", "d:c"), "p": pkg("p:virt", "b:b"), "b": {}},
			"b c|p r", nil},
		{"drop order",
			world{"x": pkg("p:virt")},
			world{"a": pkg("d:b", "d:virt"), "b": pkg("d:a"), "r": pkg("c:x", "d:p"), "p": pkg("p:virt", "b:b")},
			"a b|p r", nil},
		{"a pending build's name comes first",
			world{"p": {}},
			world{"c": pkg("d:p"), "p": pkg("b:b"), "b": {}},
			"b|c p", nil},
		{"the consumer removes its own satisfier",
			world{"x": pkg("p:virt")},
			world{"c": pkg("d:virt", "c:x"), "p": pkg("p:virt", "b:b"), "b": {}},
			"b|c p", nil},
		{"an upgrade that stops providing what it needs",
			world{"x": pkg("p:virt")},
			world{"x": pkg("d:virt"), "p": pkg("p:virt", "b:b"), "b": {}},
			"b|p x", nil},
		{"an upgrade that stops providing what another needs",
			world{"x": pkg("p:virt")},
			world{"x": {}, "c": pkg("d:virt"), "p": pkg("p:virt", "b:b"), "b": {}},
			"b x|c p", nil},
		// Open cases, pinned as they behave now (see localNeeds).
		{"open: a later removal breaks an earlier install",
			world{"x": pkg("p:virt")},
			world{"c": pkg("d:virt"), "r": pkg("c:x", "b:c")},
			"c|r", nil},
		{"open: a versioned build need waits for a pending provider",
			world{"x": pkg("p:virt=2")},
			world{"p": pkg("p:virt=1", "c:x"), "q": pkg("b:virt>=2")},
			"p|q", nil},
		{"open: two builds that need each other aren't re-added",
			world{"x": pkg("p:virt")},
			world{"a": pkg("d:b", "d:virt"), "b": pkg("d:a"), "r": pkg("c:x", "d:a"), "p": pkg("p:virt", "b:a")},
			"cycle", nil},
		{"open: of two blocking consumers the first waits",
			world{"x": pkg("p:v", "p:w"), "y": pkg("p:v", "c:b")},
			world{"x": pkg("d:v"), "b": pkg("d:v"), "c": pkg("p:v", "b:b"), "d": pkg("d:c", "b:b"), "a": pkg("d:b", "b:d")},
			"cycle", []string{"b", "x", "c", "d", "a"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			orders := [][]string{c.fixed}
			if c.fixed == nil {
				orders = permutations(slices.Sorted(maps.Keys(c.incoming)))
			}
			for _, order := range orders {
				got, err := batchesOf(c.installed, c.incoming, order)
				var s string
				if err != nil {
					if !strings.Contains(err.Error(), "cycle") {
						t.Fatalf("%v: %v", order, err)
					}
					s = "cycle"
				} else {
					var parts []string
					for _, b := range got {
						parts = append(parts, strings.Join(b, " "))
					}
					s = strings.Join(parts, "|")
				}
				if s != c.want {
					t.Fatalf("order %v: got %q, want %q", order, s, c.want)
				}
			}
		})
	}
}

// The root stage refuses a batch whose built packages need what the batch
// removes, and one with an install it has no package for.
func TestCheckBatch(t *testing.T) {
	type world map[string]system.Package
	install := func(names ...string) []Step { return localSteps(names...) }
	removes := func(names ...string) Step { return Step{Stage: LocalPackages, Op: RemoveConflicting, Names: names} }
	for _, c := range []struct {
		name      string
		installed world
		incoming  world
		steps     []Step
		rebuild   []string
		want      string // part of the error, or "" for none
	}{
		{"no package for an install", world{}, world{"a": {}},
			install("a", "b"), nil, "own build b has no package"},
		{"a dependency .SRCINFO missed loses its provider",
			world{"x": pkg("p:virt")}, world{"c": pkg("d:virt"), "r": pkg("c:x")},
			append([]Step{removes("x")}, install("c", "r")...), nil, "c needs virt, which this batch would remove; this batch was not installed, run the command again"},
		{"under rebuild the recipe has to list it",
			world{"x": pkg("p:virt")}, world{"c": pkg("d:virt"), "r": pkg("c:x")},
			append([]Step{removes("x")}, install("c", "r")...), []string{"c"}, "add it to depends in the PKGBUILD"},
		{"a soname dependency counts by name",
			world{"lib": pkg("p:libfoo.so=1-64")}, world{"c": pkg("d:libfoo.so=1-64"), "r": pkg("c:lib")},
			append([]Step{removes("lib")}, install("c", "r")...), nil, "c needs libfoo.so=1-64, which this batch would remove and nothing in it provides; this batch was not installed: run the command again if an own build provides libfoo.so, otherwise install a provider of it first"},
		{"a same-name upgrade stops providing what another install needs",
			world{"x": pkg("p:virt"), "y": pkg("p:virt")}, world{"x": {}, "c": pkg("d:virt"), "r": pkg("c:y")},
			append([]Step{removes("y")}, install("x", "c", "r")...), nil, "c needs virt"},
		{"a same-name upgrade stops providing what it needs itself",
			world{"x": pkg("p:v"), "z": pkg("p:v")}, world{"x": pkg("d:v"), "b": pkg("c:z")},
			append([]Step{removes("z")}, install("b", "x")...), nil, "x needs v"},
		{"a provider in the batch", world{"x": pkg("p:virt")}, world{"c": pkg("d:virt"), "p": pkg("p:virt", "c:x")},
			append([]Step{removes("x")}, install("c", "p")...), nil, ""},
		{"the consumer removes its own only provider: pacman decides",
			world{"x": pkg("p:virt")}, world{"c": pkg("d:virt", "c:x")},
			append([]Step{removes("x")}, install("c")...), nil, ""},
		{"not met before the batch: pacman decides", world{}, world{"c": pkg("d:virt")},
			install("c"), nil, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := CheckBatch(Half{Packages: c.installed, Incoming: c.incoming}, c.steps, c.rebuild)
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("CheckBatch = %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("CheckBatch = %v, want %q", err, c.want)
			}
		})
	}
}

// appImageFixture is a home with module desk declaring AppImages and
// module old, which is being turned off, owning some. record writes a file
// and records it as arcus installed it; place writes one arcus doesn't know.
type appImageFixture struct {
	t     *testing.T
	home  string
	in    Input
	st    *state.State
	notes []string
}

func newAppImageFixture(t *testing.T) *appImageFixture {
	root := t.TempDir()
	f := &appImageFixture{t: t, home: filepath.Join(root, "home"), st: &state.State{}}
	f.in = Input{Desired: []string{"desk"}, Modules: module.Set{
		"desk": {Name: "desk", Dir: filepath.Join(root, "desk")},
		"old":  {Name: "old", Dir: filepath.Join(root, "old")},
	}}
	f.in.Modules["desk"].AppImages = map[string]module.AppImage{}
	if err := os.MkdirAll(f.home, 0o755); err != nil {
		t.Fatal(err)
	}
	return f
}

func sum(content string) string {
	s := sha256.Sum256([]byte(content))
	return hex.EncodeToString(s[:])
}

func (f *appImageFixture) declare(p, content string) {
	f.in.Modules["desk"].AppImages[p] = module.AppImage{URL: "https://x.org/" + p, SHA256: sum(content), Path: p}
}

func (f *appImageFixture) place(p, content string) {
	f.t.Helper()
	path := filepath.Join(f.home, p)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

func (f *appImageFixture) record(owner, p, content string) {
	f.t.Helper()
	f.place(p, content)
	f.st.SetAppImage(owner, p, sum(content))
}

func (f *appImageFixture) user() ([]Step, error) {
	f.notes = nil
	h := Half{State: f.st, Layer: layer.NewHome(f.home, filepath.Join(f.home, ".state"), nil), Note: func(n string) { f.notes = append(f.notes, n) }}
	return User(f.in, h)
}

func (f *appImageFixture) plan() []Step {
	f.t.Helper()
	steps, err := f.user()
	if err != nil {
		f.t.Fatal(err)
	}
	return steps
}

func (f *appImageFixture) refused(want string) {
	f.t.Helper()
	if _, err := f.user(); err == nil || !strings.Contains(err.Error(), want) {
		f.t.Fatalf("err = %v, want %q", err, want)
	}
}

// Each case of the AppImage decision table becomes its step, and a changed
// file is left alone with a note rather than a step.
func TestAppImagePlan(t *testing.T) {
	f := newAppImageFixture(t)
	f.declare("missing", "v1")
	f.declare("pinned", "v1")
	f.place("pinned", "v1")
	f.declare("bumped", "v2")
	f.record("desk", "bumped", "v1")
	f.declare("fine", "v1")
	f.record("desk", "fine", "v1")
	f.declare("updated", "v2")
	f.record("desk", "updated", "v1")
	f.place("updated", "v3 from the app")

	f.record("old", "a-unchanged", "v1")
	f.record("old", "b-modified", "v1")
	f.place("b-modified", "edited")
	f.record("old", "c-vanished", "v1")
	if err := os.Remove(filepath.Join(f.home, "c-vanished")); err != nil {
		t.Fatal(err)
	}

	want := []Step{
		{Stage: UserTeardown, Op: RemoveAppImage, Names: []string{"a-unchanged"}, Kept: []string{"b-modified", "c-vanished"}, Changes: []string{
			"= ~/b-modified: changed since arcus installed it, so it stays", "= ~/c-vanished: already gone",
		}},
		{Stage: UserSetup, Op: Adopt, Of: state.HomeAppImages, Module: "desk", Names: []string{"pinned"}},
		{Stage: UserSetup, Op: InstallAppImage, Module: "desk", Names: []string{"bumped"}, Changes: []string{"from https://x.org/bumped"}},
		{Stage: UserSetup, Op: InstallAppImage, Module: "desk", Names: []string{"missing"}, Changes: []string{"from https://x.org/missing"}},
	}
	steps := f.plan()
	if !reflect.DeepEqual(steps, want) {
		t.Fatalf("got  %+v\nwant %+v", steps, want)
	}
	if !slices.Equal(f.notes, []string{"~/updated: changed since arcus installed it, so it stays; remove it to get the pinned version"}) {
		t.Errorf("notes = %q", f.notes)
	}
	if len(f.st.Owned[state.HomeAppImages]["old"]) != 3 {
		t.Error("planning must not change the state")
	}
}

// A changed AppImage whose declaration moves to another module is handed
// over with its record, not dropped and then refused.
func TestAppImageHandOverOfAChangedFile(t *testing.T) {
	f := newAppImageFixture(t)
	f.declare("app", "v2")
	f.record("old", "app", "v1")
	f.place("app", "v3 from the app")
	want := []Step{{Stage: UserTeardown, Op: HandOver, Of: state.HomeAppImages, Changes: []string{"app: old → desk"}}}
	if got := f.plan(); !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	if len(f.notes) != 1 {
		t.Errorf("notes = %q", f.notes)
	}
}

// Removing a file below a symlinked directory would follow the link, into
// a dotfiles checkout say: it stays.
func TestAppImageBelowASymlinkedParentStays(t *testing.T) {
	f := newAppImageFixture(t)
	f.record("old", "linked/app", "v1")
	checkout := filepath.Join(filepath.Dir(f.home), "checkout")
	if err := os.Rename(filepath.Join(f.home, "linked"), checkout); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(checkout, filepath.Join(f.home, "linked")); err != nil {
		t.Fatal(err)
	}
	want := []Step{{Stage: UserTeardown, Op: RemoveAppImage, Kept: []string{"linked/app"}, Changes: []string{
		"= ~/linked/app: parent " + filepath.Join(f.home, "linked") + " is a symlink, so it stays",
	}}}
	if got := f.plan(); !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}

func TestAppImagePlanRefuses(t *testing.T) {
	t.Run("another file", func(t *testing.T) {
		f := newAppImageFixture(t)
		f.declare("app", "v1")
		f.place("app", "mine")
		f.refused("isn't the pinned AppImage: move it away")
	})
	t.Run("a directory", func(t *testing.T) {
		f := newAppImageFixture(t)
		f.declare("app", "v1")
		if err := os.MkdirAll(filepath.Join(f.home, "app"), 0o755); err != nil {
			t.Fatal(err)
		}
		f.refused("isn't a regular file")
	})
	t.Run("a leftover download", func(t *testing.T) {
		f := newAppImageFixture(t)
		f.declare("app", "v1")
		f.place("app.arcus-tmp", "half")
		f.refused("left by an interrupted download")
	})
	t.Run("arcus's own data", func(t *testing.T) {
		f := newAppImageFixture(t)
		f.declare(".state/state.json", "v1")
		f.refused("inside arcus's own data")
	})
	t.Run("arcus's own data through a link", func(t *testing.T) {
		f := newAppImageFixture(t)
		state := filepath.Join(f.home, ".state")
		if err := os.MkdirAll(state, 0o755); err != nil {
			t.Fatal(err)
		}
		// $HOME reaches the state directory under another name too.
		if err := os.Symlink(state, filepath.Join(filepath.Dir(f.home), "elsewhere")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(filepath.Dir(f.home), "elsewhere"), filepath.Join(f.home, "s")); err != nil {
			t.Fatal(err)
		}
		f.declare("s/state.json", "v1")
		f.refused("inside arcus's own data")
	})
	t.Run("a symlinked parent", func(t *testing.T) {
		f := newAppImageFixture(t)
		checkout := filepath.Join(filepath.Dir(f.home), "checkout")
		if err := os.MkdirAll(checkout, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(checkout, filepath.Join(f.home, ".apps")); err != nil {
			t.Fatal(err)
		}
		f.declare(".apps/bin/app.AppImage", "v1")
		f.refused("parent " + filepath.Join(f.home, ".apps") + " is a symlink")
	})
	t.Run("two modules, one path", func(t *testing.T) {
		f := newAppImageFixture(t)
		f.declare("Applications/app", "v1")
		f.in.Desired = append(f.in.Desired, "old")
		f.in.Modules["old"].AppImages = map[string]module.AppImage{"x": {URL: "https://x.org/x", SHA256: sum("v1"), Path: "Applications/app/inner"}}
		f.refused("both put an AppImage at ~/Applications/app or inside it")
	})
	t.Run("a home link above it", func(t *testing.T) {
		f := newAppImageFixture(t)
		f.declare("Applications/app", "v1")
		f.in.Modules["desk"].Links = map[string]string{"Applications": "Sync/apps"}
		f.refused("module desk links ~/Applications")
	})
	t.Run("a home file of a module", func(t *testing.T) {
		f := newAppImageFixture(t)
		f.declare("Applications/app", "v1")
		home := filepath.Join(f.in.Modules["desk"].Dir, "home", "Applications", "app")
		if err := os.MkdirAll(home, 0o755); err != nil {
			t.Fatal(err)
		}
		f.refused("module desk deploys a file at or above that path from its home/")
	})
}

// Moving a package between pacman and AUR releases ownership via HandOver
// without removing it, while protected packages still report protected.
func TestCrossKindHandOver(t *testing.T) {
	t.Run("aur to pacman", func(t *testing.T) {
		modules := module.Set{"a": {Name: "a"}, "b": {Name: "b"}}
		modules["b"].Packages.Pacman = []string{"foo"}
		st := &state.State{}
		st.Own(state.AUR, "a", []string{"foo"})
		in := Input{Desired: []string{"b"}, Modules: modules}
		h := Half{State: st, Layer: layer.NewHome(t.TempDir(), t.TempDir(), nil), Installed: set("foo")}
		steps, err := User(in, h)
		if err != nil {
			t.Fatal(err)
		}
		want := []Step{{Stage: AURRemove, Op: HandOver, Of: state.AUR, Changes: []string{"foo: a, kept for pacman, forgotten"}}}
		if !reflect.DeepEqual(steps, want) {
			t.Fatalf("got  %+v\nwant %+v", steps, want)
		}
	})

	t.Run("same module pacman to aur", func(t *testing.T) {
		modules := module.Set{"a": {Name: "a"}}
		modules["a"].Packages.AUR = []string{"foo"}
		st := &state.State{}
		st.Own(state.Pacman, "a", []string{"foo"})
		in := Input{Desired: []string{"a"}, Modules: modules}
		h := Half{State: st, Layer: layer.NewSystem(t.TempDir(), t.TempDir(), nil), Installed: set("foo"), Explicit: set("foo")}
		steps, err := System(in, h)
		if err != nil {
			t.Fatal(err)
		}
		want := []Step{{Stage: Packages, Op: HandOver, Of: state.Pacman, Changes: []string{"foo: a, kept for aur, forgotten"}}}
		if !reflect.DeepEqual(steps, want) {
			t.Fatalf("got  %+v\nwant %+v", steps, want)
		}
	})

	t.Run("protected takes precedence over cross-kind", func(t *testing.T) {
		modules := module.Set{"a": {Name: "a"}, "b": {Name: "b"}}
		modules["b"].Packages.Pacman = []string{"foo"}
		st := &state.State{}
		st.Own(state.AUR, "a", []string{"foo"})
		in := Input{Desired: []string{"b"}, Modules: modules, Protected: []string{"foo"}}
		h := Half{State: st, Layer: layer.NewHome(t.TempDir(), t.TempDir(), nil), Installed: set("foo")}
		steps, err := User(in, h)
		if err != nil {
			t.Fatal(err)
		}
		want := []Step{{Stage: AURRemove, Op: HandOver, Of: state.AUR, Changes: []string{"foo: a, protected and kept, forgotten"}}}
		if !reflect.DeepEqual(steps, want) {
			t.Fatalf("got  %+v\nwant %+v", steps, want)
		}
	})

	t.Run("Adopted deduplicates a package in both pacman and aur", func(t *testing.T) {
		modules := module.Set{"a": {Name: "a"}}
		modules["a"].Packages.Pacman = []string{"foo"}
		modules["a"].Packages.AUR = []string{"foo"}
		in := Input{Desired: []string{"a"}, Modules: modules}
		h := Half{State: &state.State{}, User: &state.State{}, Installed: set("foo")}
		if got := Adopted(in, h); !slices.Equal(got, []string{"foo"}) {
			t.Fatalf("adopted = %v, want [foo]", got)
		}
	})
}

// Cross-kind moves between local own builds and pacman/AUR hand ownership over
// without uninstalling or demoting, surface the custom-build caveat on local
// releases, and protect --asdeps movers with MarkAdopted in SystemTeardown.
func TestLocalCrossKindHandOver(t *testing.T) {
	recipeDir := func(t *testing.T, pkg string) (string, string) {
		t.Helper()
		dir := t.TempDir()
		rdir := filepath.Join(dir, "pkg", pkg)
		if err := os.MkdirAll(rdir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(rdir, "PKGBUILD"), []byte("pkgname="+pkg+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		hash, err := module.RecipeHash(rdir)
		if err != nil {
			t.Fatal(err)
		}
		return dir, hash
	}

	t.Run("local to pacman hands over with caveat and adopts", func(t *testing.T) {
		modules := module.Set{"a": {Name: "a"}, "b": {Name: "b"}}
		modules["b"].Packages.Pacman = []string{"foo"}
		st := &state.State{}
		st.Own(state.Local, "a", []string{"foo"})
		in := Input{Desired: []string{"b"}, Modules: modules}
		h := Half{State: st, Layer: layer.NewSystem(t.TempDir(), t.TempDir(), nil), Installed: set("foo"), Explicit: set("foo")}
		steps, err := System(in, h)
		if err != nil {
			t.Fatal(err)
		}
		want := []Step{
			{Stage: Packages, Op: HandOver, Of: state.Local, Changes: []string{"foo: a, kept for pacman (own build stays until replaced; 'sudo pacman -S foo' replaces it now), forgotten"}},
			{Stage: Packages, Op: Adopt, Of: state.Pacman, Module: "b", Names: []string{"foo"}},
		}
		if !reflect.DeepEqual(steps, want) {
			t.Fatalf("got  %+v\nwant %+v", steps, want)
		}
	})

	t.Run("local to aur hands over and marks explicit even if protected", func(t *testing.T) {
		modules := module.Set{"a": {Name: "a"}, "b": {Name: "b"}}
		modules["b"].Packages.AUR = []string{"foo"}
		st := &state.State{}
		st.Own(state.Local, "a", []string{"foo"})
		in := Input{Desired: []string{"b"}, Modules: modules, Protected: []string{"foo"}}
		h := Half{State: st, Layer: layer.NewSystem(t.TempDir(), t.TempDir(), nil), Installed: set("foo")}
		steps, err := System(in, h)
		if err != nil {
			t.Fatal(err)
		}
		want := []Step{
			{Stage: SystemTeardown, Op: MarkAdopted, Names: []string{"foo"}},
			{Stage: Packages, Op: HandOver, Of: state.Local, Changes: []string{"foo: a, protected and kept for aur (own build stays until replaced), forgotten"}},
		}
		if !reflect.DeepEqual(steps, want) {
			t.Fatalf("got  %+v\nwant %+v", steps, want)
		}
	})

	t.Run("mixed RemoveLocal and local to pacman appends caveat notice", func(t *testing.T) {
		modules := module.Set{"a": {Name: "a"}, "b": {Name: "b"}}
		modules["b"].Packages.Pacman = []string{"foo"}
		st := &state.State{}
		st.Own(state.Local, "a", []string{"bar", "foo"})
		in := Input{Desired: []string{"b"}, Modules: modules}
		h := Half{State: st, Layer: layer.NewSystem(t.TempDir(), t.TempDir(), nil), Installed: set("bar", "foo"), Explicit: set("bar", "foo")}
		steps, err := System(in, h)
		if err != nil {
			t.Fatal(err)
		}
		want := []Step{
			{Stage: Packages, Op: RemoveLocal, Names: []string{"bar"}, Changes: []string{"= foo: a, kept for pacman (own build stays until replaced; 'sudo pacman -S foo' replaces it now), forgotten"}},
			{Stage: Packages, Op: Adopt, Of: state.Pacman, Module: "b", Names: []string{"foo"}},
		}
		if !reflect.DeepEqual(steps, want) {
			t.Fatalf("got  %+v\nwant %+v", steps, want)
		}
	})

	t.Run("pacman to local hands over, marks explicit if dep, and installs local", func(t *testing.T) {
		dir, hash := recipeDir(t, "foo")
		modules := module.Set{"a": {Name: "a"}, "b": {Name: "b", Dir: dir}}
		modules["b"].Packages.Local = []string{"foo"}
		st := &state.State{}
		st.Own(state.Pacman, "a", []string{"foo"})
		in := Input{Desired: []string{"b"}, Modules: modules, Protected: []string{"foo"}}
		h := Half{State: st, Layer: layer.NewSystem(t.TempDir(), t.TempDir(), nil), Installed: set("foo")}
		steps, err := System(in, h)
		if err != nil {
			t.Fatal(err)
		}
		want := []Step{
			{Stage: SystemTeardown, Op: MarkAdopted, Names: []string{"foo"}},
			{Stage: Packages, Op: HandOver, Of: state.Pacman, Changes: []string{"foo: a, protected and kept, forgotten"}},
			{Stage: LocalPackages, Op: InstallLocal, Module: "b", Names: []string{"foo"}, Recipe: hash, Look: []string{"replaces the installed foo"}},
		}
		if !reflect.DeepEqual(steps, want) {
			t.Fatalf("got  %+v\nwant %+v", steps, want)
		}
	})

	t.Run("aur to local hands over in User without Remove", func(t *testing.T) {
		modules := module.Set{"a": {Name: "a"}, "b": {Name: "b"}}
		modules["b"].Packages.Local = []string{"foo"}
		st := &state.State{}
		st.Own(state.AUR, "a", []string{"foo"})
		in := Input{Desired: []string{"b"}, Modules: modules}
		h := Half{State: st, Layer: layer.NewHome(t.TempDir(), t.TempDir(), nil), Installed: set("foo")}
		steps, err := User(in, h)
		if err != nil {
			t.Fatal(err)
		}
		want := []Step{{Stage: AURRemove, Op: HandOver, Of: state.AUR, Changes: []string{"foo: a, kept for local, forgotten"}}}
		if !reflect.DeepEqual(steps, want) {
			t.Fatalf("got  %+v\nwant %+v", steps, want)
		}
	})

	t.Run("legacy dual-owned AUR and local package still emits MarkAdopted", func(t *testing.T) {
		dir, hash := recipeDir(t, "foo")
		modules := module.Set{"b": {Name: "b", Dir: dir}}
		modules["b"].Packages.Local = []string{"foo"}
		in := Input{
			Repository: state.Pacman,
			Desired:    []string{"b"},
			Modules:    modules,
		}
		h := Half{
			State: &state.State{
				Owned: map[string]map[string][]string{state.Local: {"b": {"foo"}}},
				Built: map[string]string{"foo": hash},
			},
			User:      &state.State{Owned: map[string]map[string][]string{state.AUR: {"a": {"foo"}}}},
			Layer:     layer.NewSystem(t.TempDir(), t.TempDir(), nil),
			Installed: map[string]bool{"foo": true},
			Explicit:  map[string]bool{},
		}
		steps, err := System(in, h)
		if err != nil {
			t.Fatal(err)
		}
		want := []Step{{Stage: SystemTeardown, Op: MarkAdopted, Names: []string{"foo"}}}
		if !reflect.DeepEqual(steps, want) {
			t.Fatalf("got  %+v\nwant %+v", steps, want)
		}
	})
}

// Listing the same package under packages.local and packages.pacman/aur in the
// desired Arch selection is refused at plan time.
func TestRefusesLocalOverlap(t *testing.T) {
	for _, tc := range []struct {
		name    string
		repo    string
		desired []string
		local   map[string][]string
		pacman  map[string][]string
		aur     map[string][]string
		wantErr string
	}{
		{"same module local and pacman", state.Pacman, []string{"a"}, map[string][]string{"a": {"foo"}}, map[string][]string{"a": {"foo"}}, nil, "both packages.local and packages.pacman of module a"},
		{"same module local and aur", state.Pacman, []string{"a"}, map[string][]string{"a": {"foo"}}, nil, map[string][]string{"a": {"foo"}}, "both packages.local and packages.aur of module a"},
		{"cross module local and pacman", state.Pacman, []string{"a", "b"}, map[string][]string{"a": {"foo"}}, map[string][]string{"b": {"foo"}}, nil, "packages.local of module a and packages.pacman of module b"},
		{"cross module local and aur", state.Pacman, []string{"a", "b"}, map[string][]string{"a": {"foo"}}, nil, map[string][]string{"b": {"foo"}}, "packages.local of module a and packages.aur of module b"},
		{"apt host ignores arch overlap", state.Apt, []string{"a"}, map[string][]string{"a": {"foo"}}, map[string][]string{"a": {"foo"}}, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			modules := module.Set{"a": {Name: "a"}, "b": {Name: "b"}}
			for m, pkgs := range tc.local {
				modules[m].Packages.Local = pkgs
			}
			for m, pkgs := range tc.pacman {
				modules[m].Packages.Pacman = pkgs
			}
			for m, pkgs := range tc.aur {
				modules[m].Packages.AUR = pkgs
			}
			in := Input{Repository: tc.repo, Desired: tc.desired, Modules: modules}
			h := Half{State: &state.State{}, Layer: layer.NewSystem(t.TempDir(), t.TempDir(), nil)}
			_, err := System(in, h)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("unexpected err: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestHomeLinkCollisions(t *testing.T) {
	setup := func(t *testing.T) (string, string, map[string]string, module.Set) {
		t.Helper()
		root := t.TempDir()
		home := filepath.Join(root, "home")
		stateDir := filepath.Join(root, "state")
		mustMkdir := func(p string) {
			if err := os.MkdirAll(p, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		mustMkdir(home)
		mustMkdir(stateDir)
		dirs := map[string]string{
			"a": filepath.Join(root, "mods", "a"),
			"b": filepath.Join(root, "mods", "b"),
			"c": filepath.Join(root, "mods", "c"),
		}
		for _, d := range dirs {
			mustMkdir(d)
		}
		mods := module.Set{
			"a": {Name: "a", Dir: dirs["a"]},
			"b": {Name: "b", Dir: dirs["b"]},
			"c": {Name: "c", Dir: dirs["c"]},
		}
		return home, stateDir, dirs, mods
	}
	writeFile := func(t *testing.T, p, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("desired home file below link", func(t *testing.T) {
		home, stateDir, dirs, mods := setup(t)
		writeFile(t, filepath.Join(dirs["a"], "home", ".config/app/rc"), "x")
		mods["b"].Links = map[string]string{".config/app": "Sync/app"}
		in := Input{Desired: []string{"a", "b"}, Modules: mods}
		h := Half{State: &state.State{}, Layer: layer.NewHome(home, stateDir, dirs)}
		if _, err := User(in, h); err == nil || !strings.Contains(err.Error(), "deploys files there from its home/") {
			t.Fatalf("err = %v, want home/ clash", err)
		}
	})

	t.Run("desired home file above link", func(t *testing.T) {
		home, stateDir, dirs, mods := setup(t)
		writeFile(t, filepath.Join(dirs["a"], "home", ".config/app"), "x")
		mods["b"].Links = map[string]string{".config/app/sub": "Sync/sub"}
		in := Input{Desired: []string{"a", "b"}, Modules: mods}
		h := Half{State: &state.State{}, Layer: layer.NewHome(home, stateDir, dirs)}
		if _, err := User(in, h); err == nil || !strings.Contains(err.Error(), "deploys files there from its home/") {
			t.Fatalf("err = %v, want home/ clash", err)
		}
	})

	t.Run("empty dir and pycache only do not false-positive", func(t *testing.T) {
		home, stateDir, dirs, mods := setup(t)
		writeFile(t, filepath.Join(dirs["a"], "home", ".config/app/__pycache__/m.cpython-314.pyc"), "pyc")
		if err := os.MkdirAll(filepath.Join(dirs["a"], "home", ".config/empty"), 0o755); err != nil {
			t.Fatal(err)
		}
		// A regular file named home/ must not look like a file deployed at $HOME.
		if err := os.WriteFile(filepath.Join(dirs["c"], "home"), []byte("not a dir"), 0o644); err != nil {
			t.Fatal(err)
		}
		mods["b"].Links = map[string]string{".config/app": "Sync/app", ".config/empty": "Sync/empty"}
		in := Input{Desired: []string{"a", "b", "c"}, Modules: mods}
		h := Half{State: &state.State{}, Layer: layer.NewHome(home, stateDir, dirs)}
		if _, err := User(in, h); err != nil {
			t.Fatalf("unexpected err for empty/pycache/non-dir home: %v", err)
		}
	})

	t.Run("symlinked parent alias still collides with deployed files", func(t *testing.T) {
		home, stateDir, dirs, mods := setup(t)
		writeFile(t, filepath.Join(dirs["a"], "home", "real/app/rc"), "from a")
		st := &state.State{Modules: []string{"a"}}
		l := layer.NewHome(home, stateDir, dirs)
		if err := l.Activate(context.Background(), "a", nil); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(home, "real"), filepath.Join(home, "alias")); err != nil {
			t.Fatal(err)
		}
		mods["b"].Links = map[string]string{"alias/app": "Sync/app"}
		in := Input{Desired: []string{"a", "b"}, Modules: mods}
		h := Half{State: st, Layer: l}
		if _, err := User(in, h); err == nil || !strings.Contains(err.Error(), "deploys files there from its home/") {
			t.Fatalf("tree alias clash err = %v, want home/ clash", err)
		}
		// Remove a/home so only the ledger records real/app/rc.
		if err := os.RemoveAll(filepath.Join(dirs["a"], "home")); err != nil {
			t.Fatal(err)
		}
		if _, err := User(in, h); err == nil || !strings.Contains(err.Error(), "still has files deployed there") {
			t.Fatalf("ledger alias clash err = %v, want ledger clash", err)
		}
	})

	t.Run("ledger entry behind moved symlink collides with link on real target", func(t *testing.T) {
		home, stateDir, dirs, mods := setup(t)
		writeFile(t, filepath.Join(home, "managed/rc"), "orig")
		writeFile(t, filepath.Join(dirs["a"], "home", "managed/rc"), "from a")
		st := &state.State{Modules: []string{"a"}}
		l := layer.NewHome(home, stateDir, dirs)
		if err := l.Activate(context.Background(), "a", nil); err != nil {
			t.Fatal(err)
		}
		// Move managed -> real and link managed -> real; ledger still records managed/.arcus/rc/orig.
		if err := os.Rename(filepath.Join(home, "managed"), filepath.Join(home, "real")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(home, "real"), filepath.Join(home, "managed")); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(filepath.Join(dirs["a"], "home")); err != nil {
			t.Fatal(err)
		}
		mods["b"].Links = map[string]string{"real/.arcus/rc/orig": "Sync/orig"}
		in := Input{Desired: []string{"a", "b"}, Modules: mods}
		h := Half{State: st, Layer: l}
		if _, err := User(in, h); err == nil || !strings.Contains(err.Error(), "still has files deployed there") {
			t.Fatalf("moved-ledger backup clash err = %v, want ledger clash", err)
		}

		// Moving real -> sync leaves managed -> real dangling; claiming real -> sync must still collide.
		if err := os.Rename(filepath.Join(home, "real"), filepath.Join(home, "sync")); err != nil {
			t.Fatal(err)
		}
		mods["b"].Links = map[string]string{"real": "sync"}
		if _, err := User(in, h); err == nil || !strings.Contains(err.Error(), "still has files deployed there") {
			t.Fatalf("dangling-parent ledger clash err = %v, want ledger clash", err)
		}

		// Symlink target with ".." after another symlink resolves through the symlinked parent.
		if err := os.Remove(filepath.Join(home, "managed")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(home, "nested", "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("nested/sub", filepath.Join(home, "jump")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("jump/../real", filepath.Join(home, "managed")); err != nil {
			t.Fatal(err)
		}
		mods["b"].Links = map[string]string{"nested/real": "sync"}
		if _, err := User(in, h); err == nil || !strings.Contains(err.Error(), "still has files deployed there") {
			t.Fatalf("nested .. symlink-target ledger clash err = %v, want ledger clash", err)
		}
	})

	t.Run("staying ledger Host and Backup clash, Link vs Adopt wording", func(t *testing.T) {
		home, stateDir, dirs, mods := setup(t)
		writeFile(t, filepath.Join(home, ".config/app/rc"), "orig")
		writeFile(t, filepath.Join(dirs["a"], "home", ".config/app/rc"), "from a")
		st := &state.State{Modules: []string{"a"}}
		l := layer.NewHome(home, stateDir, dirs)
		if err := l.Activate(context.Background(), "a", nil); err != nil {
			t.Fatal(err)
		}
		// Drop home file from a so only the ledger (restacking after Link) holds it.
		if err := os.RemoveAll(filepath.Join(dirs["a"], "home")); err != nil {
			t.Fatal(err)
		}
		mods["b"].Links = map[string]string{".config/app": "Sync/app"}
		in := Input{Desired: []string{"a", "b"}, Modules: mods}
		h := Half{State: st, Layer: l}
		if _, err := User(in, h); err == nil || !strings.Contains(err.Error(), "apply once without the link") {
			t.Fatalf("Link clash err = %v, want restack/ledger message", err)
		}

		// Link colliding only with a's recorded Backup path.
		mods["b"].Links = map[string]string{".config/app/.arcus/rc/orig": "Sync/orig"}
		if _, err := User(in, h); err == nil || !strings.Contains(err.Error(), "apply once without the link") {
			t.Fatalf("Backup clash err = %v, want ledger backup clash", err)
		}

		// When the link already exists on disk (Adopt), advise turning it back into a real directory.
		mods["b"].Links = map[string]string{".config/app": "Sync/app"}
		h.Links = set(".config/app -> Sync/app")
		if _, err := User(in, h); err == nil || !strings.Contains(err.Error(), "real directory") || strings.Contains(err.Error(), "apply once without the link") {
			t.Fatalf("Adopt clash err = %v, want real-directory message", err)
		}

		// Already-owned broken link does not block unrelated applies.
		st.Own(state.HomeLinks, "b", []string{".config/app -> Sync/app"})
		if _, err := User(in, h); err != nil {
			t.Fatalf("already-owned link should not block unrelated plan: %v", err)
		}
	})

	t.Run("swap turning off conflicting module is allowed", func(t *testing.T) {
		home, stateDir, dirs, mods := setup(t)
		writeFile(t, filepath.Join(dirs["a"], "home", ".config/app/rc"), "from a")
		st := &state.State{Modules: []string{"a"}}
		l := layer.NewHome(home, stateDir, dirs)
		if err := l.Activate(context.Background(), "a", nil); err != nil {
			t.Fatal(err)
		}
		mods["b"].Links = map[string]string{".config/app": "Sync/app"}
		in := Input{Desired: []string{"b"}, Modules: mods}
		h := Half{State: st, Layer: l}
		if _, err := User(in, h); err != nil {
			t.Fatalf("swap should be allowed: %v", err)
		}
	})
}

func TestUnitAlsoRemovals(t *testing.T) {
	newSys := func(t *testing.T) (module.Set, *state.State, *layer.Stacker) {
		t.Helper()
		mods := module.Set{
			"stay":  {Name: "stay"},
			"leave": {Name: "leave"},
		}
		st := &state.State{}
		return mods, st, layer.NewSystem(t.TempDir(), t.TempDir(), nil)
	}

	t.Run("leaving unit in S is kept", func(t *testing.T) {
		mods, st, l := newSys(t)
		mods["stay"].Units.System = []string{"homed.service"}
		mods["leave"].Units.System = []string{"homed-activate.service"}
		mods["leave"].Units.Now = true
		st.Own(state.SystemUnits, "stay", []string{"homed.service"})
		st.Own(state.SystemUnits, "leave", []string{"homed-activate.service"})

		steps, err := System(Input{Desired: []string{"stay"}, Modules: mods}, Half{
			State:    st,
			Layer:    l,
			Units:    set("homed.service", "homed-activate.service"),
			UnitAlso: map[string][]string{"homed.service": {"homed-activate.service"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		want := []Step{{
			Stage:   SystemTeardown,
			Op:      Disable,
			Module:  "leave",
			Now:     true,
			Kept:    []string{"homed-activate.service"},
			Changes: []string{"= homed-activate.service: enabled with homed.service (stay) through Also="},
		}}
		if !reflect.DeepEqual(steps, want) {
			t.Fatalf("got  %+v\nwant %+v", steps, want)
		}
	})

	t.Run("mixed disable keeps covered unit and preserves Now", func(t *testing.T) {
		mods, st, l := newSys(t)
		mods["stay"].Units.System = []string{"m.service"}
		mods["leave"].Units.System = []string{"a.service", "b.service"}
		mods["leave"].Units.Now = true
		st.Own(state.SystemUnits, "stay", []string{"m.service"})
		st.Own(state.SystemUnits, "leave", []string{"a.service", "b.service"})

		steps, err := System(Input{Desired: []string{"stay"}, Modules: mods}, Half{
			State:    st,
			Layer:    l,
			Units:    set("m.service", "a.service", "b.service"),
			UnitAlso: map[string][]string{"m.service": {"b.service"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		want := []Step{{
			Stage:   SystemTeardown,
			Op:      Disable,
			Module:  "leave",
			Names:   []string{"a.service"},
			Now:     true,
			Kept:    []string{"b.service"},
			Changes: []string{"= b.service: enabled with m.service (stay) through Also="},
		}}
		if !reflect.DeepEqual(steps, want) {
			t.Fatalf("got  %+v\nwant %+v", steps, want)
		}
	})

	t.Run("collateral emits ReEnable in teardown before LayerOff without Now", func(t *testing.T) {
		root := t.TempDir()
		leaveDir := filepath.Join(root, "modules/leave")
		if err := os.MkdirAll(filepath.Join(leaveDir, "system/etc"), 0o755); err != nil {
			t.Fatal(err)
		}
		mods := module.Set{
			"stay":  {Name: "stay"},
			"leave": {Name: "leave", Dir: leaveDir},
		}
		mods["stay"].Units.System = []string{"b.service"}
		mods["leave"].Units.System = []string{"a.service"}
		mods["leave"].Units.Now = true
		l := layer.NewSystem(filepath.Join(root, "sysroot"), filepath.Join(root, "state"), map[string]string{"leave": leaveDir})
		st := &state.State{Modules: []string{"leave"}}
		st.Own(state.SystemUnits, "stay", []string{"b.service"})
		st.Own(state.SystemUnits, "leave", []string{"a.service"})

		steps, err := System(Input{Desired: []string{"stay"}, Modules: mods}, Half{
			State:           st,
			Layer:           l,
			Units:           set("a.service", "b.service"),
			UnitDisable:     map[string]system.DisableImpact{"a.service": {Units: []string{"b.service"}, ByEnable: []string{"b.service"}}},
			UnitInstallable: map[string]bool{"b.service": true},
		})
		if err != nil {
			t.Fatal(err)
		}
		want := []Step{
			{Stage: SystemTeardown, Op: Disable, Module: "leave", Names: []string{"a.service"}, Now: true},
			{Stage: SystemTeardown, Op: ReEnable, Names: []string{"b.service"}, Changes: []string{"+ b.service: disabled with a.service; wanted by stay"}},
			{Stage: SystemTeardown, Op: LayerOff, Module: "leave"},
		}
		if !reflect.DeepEqual(steps, want) {
			t.Fatalf("got  %+v\nwant %+v", steps, want)
		}
		if steps[1].Kind() != state.SystemUnits {
			t.Errorf("ReEnable.Kind() = %q, want %q", steps[1].Kind(), state.SystemUnits)
		}
	})

	t.Run("bare template classification: staying restored, leaving/ByEnable allowed, unmanaged refused", func(t *testing.T) {
		mods, st, l := newSys(t)
		mods["stay"].Units.System = []string{"worker@kept.service"}
		st.Own(state.SystemUnits, "stay", []string{"worker@kept.service"})
		st.Own(state.SystemUnits, "leave", []string{"parent.service", "worker@leaving.service"})

		baseHalf := func(tplInsts []string) Half {
			return Half{
				State: st,
				Layer: l,
				Units: set("parent.service", "worker@kept.service", "worker@leaving.service", "worker@def.service", "worker@hand.service"),
				UnitDisable: map[string]system.DisableImpact{
					"parent.service": {
						Units:     tplInsts,
						ByEnable:  []string{"worker@def.service"},
						Templates: map[string][]string{"worker@.service": tplInsts},
					},
				},
				UnitInstallable: map[string]bool{"worker@kept.service": true},
			}
		}

		// With unmanaged sibling -> refused.
		_, err := System(Input{Desired: []string{"stay"}, Modules: mods}, baseHalf([]string{"worker@def.service", "worker@hand.service", "worker@kept.service", "worker@leaving.service"}))
		if err == nil || !strings.Contains(err.Error(), "worker@hand.service") || !strings.Contains(err.Error(), "systemctl disable worker@hand.service") {
			t.Fatalf("unmanaged sibling err = %v", err)
		}

		// Without unmanaged sibling -> allowed and restores worker@kept.service.
		steps, err := System(Input{Desired: []string{"stay"}, Modules: mods}, baseHalf([]string{"worker@def.service", "worker@kept.service", "worker@leaving.service"}))
		if err != nil {
			t.Fatalf("unexpected err without unmanaged sibling: %v", err)
		}
		if len(steps) != 2 || steps[1].Op != ReEnable || !slices.Equal(steps[1].Names, []string{"worker@kept.service"}) {
			t.Fatalf("steps = %+v, want Disable + ReEnable [worker@kept.service]", steps)
		}
	})

	t.Run("collateral refusals: linked and not installable", func(t *testing.T) {
		mods, st, l := newSys(t)
		mods["stay"].Units.System = []string{"b.service"}
		st.Own(state.SystemUnits, "stay", []string{"b.service"})
		st.Own(state.SystemUnits, "leave", []string{"a.service"})
		in := Input{Desired: []string{"stay"}, Modules: mods}
		imp := map[string]system.DisableImpact{"a.service": {Units: []string{"b.service"}, ByEnable: []string{"b.service"}}}

		if _, err := System(in, Half{
			State: st, Layer: l, Units: set("a.service", "b.service"),
			UnitDisable: imp, UnitInstallable: map[string]bool{"b.service": true}, UnitLinked: map[string]bool{"b.service": true},
		}); err == nil || !strings.Contains(err.Error(), "linked unit file") {
			t.Errorf("linked err = %v", err)
		}

		if _, err := System(in, Half{
			State: st, Layer: l, Units: set("a.service", "b.service"),
			UnitDisable: imp, UnitInstallable: map[string]bool{"b.service": false},
		}); err == nil || !strings.Contains(err.Error(), "no [Install] directives") {
			t.Errorf("not-installable err = %v", err)
		}
	})

	t.Run("indirect collateral skips ReEnable and installability check but keeps linked refusal", func(t *testing.T) {
		mods, st, l := newSys(t)
		mods["stay"].Units.System = []string{"wrap.service"}
		st.Own(state.SystemUnits, "stay", []string{"wrap.service"})
		st.Own(state.SystemUnits, "leave", []string{"a.service"})
		in := Input{Desired: []string{"stay"}, Modules: mods}

		// Staying indirect wrapper + its real Also= target: re-enable only the target.
		steps, err := System(in, Half{
			State: st, Layer: l,
			Units:           set("a.service", "wrap.service", "leaf.socket"),
			UnitAlso:        map[string][]string{"wrap.service": {"leaf.socket"}},
			UnitDisable:     map[string]system.DisableImpact{"a.service": {Units: []string{"leaf.socket", "wrap.service"}, ByEnable: []string{"leaf.socket"}}},
			UnitInstallable: map[string]bool{"wrap.service": false, "leaf.socket": true},
			UnitIndirect:    map[string]bool{"wrap.service": true},
		})
		if err != nil {
			t.Fatalf("indirect collateral with target err = %v", err)
		}
		if len(steps) != 2 || steps[1].Op != ReEnable || !slices.Equal(steps[1].Names, []string{"leaf.socket"}) {
			t.Fatalf("steps = %+v, want Disable + ReEnable [leaf.socket]", steps)
		}

		// Indirect-only collateral with no direct targets emits no empty ReEnable step.
		steps, err = System(in, Half{
			State: st, Layer: l,
			Units:           set("a.service", "wrap.service"),
			UnitDisable:     map[string]system.DisableImpact{"a.service": {Units: []string{"wrap.service"}}},
			UnitInstallable: map[string]bool{"wrap.service": false},
			UnitIndirect:    map[string]bool{"wrap.service": true},
		})
		if err != nil {
			t.Fatalf("indirect-only collateral err = %v", err)
		}
		if len(steps) != 1 || steps[0].Op != Disable {
			t.Fatalf("steps = %+v, want only Disable", steps)
		}

		// Linked indirect collateral is still refused.
		if _, err := System(in, Half{
			State: st, Layer: l,
			Units:           set("a.service", "wrap.service", "leaf.socket"),
			UnitAlso:        map[string][]string{"wrap.service": {"leaf.socket"}},
			UnitDisable:     map[string]system.DisableImpact{"a.service": {Units: []string{"leaf.socket", "wrap.service"}, ByEnable: []string{"leaf.socket"}}},
			UnitInstallable: map[string]bool{"wrap.service": false, "leaf.socket": true},
			UnitLinked:      map[string]bool{"wrap.service": true},
			UnitIndirect:    map[string]bool{"wrap.service": true},
		}); err == nil || !strings.Contains(err.Error(), "linked unit file") {
			t.Errorf("linked indirect collateral err = %v, want linked unit file refusal", err)
		}

		// Bare template reaching an externally linked staying indirect instance is refused
		// even when DisableClosure's Units/Templates contain no direct instances.
		modsTpl, stTpl, lTpl := newSys(t)
		modsTpl["stay"].Units.System = []string{"wrap@two.service"}
		stTpl.Own(state.SystemUnits, "stay", []string{"wrap@two.service"})
		stTpl.Own(state.SystemUnits, "leave", []string{"a.service"})
		inTpl := Input{Desired: []string{"stay"}, Modules: modsTpl}
		for _, linked := range []string{"wrap@.service", "wrap@two.service"} {
			if _, err := System(inTpl, Half{
				State:        stTpl,
				Layer:        lTpl,
				Units:        set("a.service", "wrap@two.service", "leaf.socket"),
				UnitAlso:     map[string][]string{"wrap@two.service": {"leaf.socket"}},
				UnitDisable:  map[string]system.DisableImpact{"a.service": {Templates: map[string][]string{"wrap@.service": nil}}},
				UnitLinked:   map[string]bool{linked: true},
				UnitIndirect: map[string]bool{"wrap@two.service": true},
			}); err == nil || !strings.Contains(err.Error(), "linked unit file") {
				t.Errorf("bare template with linked %s err = %v, want linked unit file refusal", linked, err)
			}
			// Even when wrap@two.service's targets are all disabled (absent from Units/UnitIndirect).
			if _, err := System(inTpl, Half{
				State:       stTpl,
				Layer:       lTpl,
				Units:       set("a.service"),
				UnitAlso:    map[string][]string{"wrap@two.service": {"leaf.socket"}},
				UnitDisable: map[string]system.DisableImpact{"a.service": {Templates: map[string][]string{"wrap@.service": nil}}},
				UnitLinked:  map[string]bool{linked: true},
			}); err == nil || !strings.Contains(err.Error(), "linked unit file") {
				t.Errorf("bare template with disabled linked %s err = %v, want linked unit file refusal", linked, err)
			}
		}

		// Partially disabled wrapper (in UnitIndirect, absent from Units):
		// staying apply repairs it without HandOver; turning it off still runs Disable.
		modsPart, stPart, lPart := newSys(t)
		modsPart["leave"].Units.System = []string{"wrap.service"}
		stPart.Own(state.SystemUnits, "leave", []string{"wrap.service"})
		partHalf := Half{
			State:        stPart,
			Layer:        lPart,
			Units:        set("a.socket"),
			UnitIndirect: map[string]bool{"wrap.service": true},
		}
		applySteps, err := System(Input{Desired: []string{"leave"}, Modules: modsPart}, partHalf)
		if err != nil {
			t.Fatalf("partial wrapper apply err = %v", err)
		}
		if len(applySteps) != 1 || applySteps[0].Op != Enable || !slices.Equal(applySteps[0].Names, []string{"wrap.service"}) {
			t.Fatalf("partial wrapper apply steps = %+v, want only Enable [wrap.service]", applySteps)
		}
		offSteps, err := System(Input{Desired: nil, Modules: modsPart}, partHalf)
		if err != nil {
			t.Fatalf("partial wrapper off err = %v", err)
		}
		if len(offSteps) != 1 || offSteps[0].Op != Disable || !slices.Equal(offSteps[0].Names, []string{"wrap.service"}) {
			t.Fatalf("partial wrapper off steps = %+v, want Disable [wrap.service]", offSteps)
		}
	})
}

func TestLayerStepsHasTreeError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory mode bits")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "mod")
	if err := os.MkdirAll(filepath.Join(dir, "home"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	st := &state.State{}
	l := layer.NewHome(filepath.Join(root, "home"), filepath.Join(root, "state"), map[string]string{"mod": dir})
	mods := module.Set{"mod": {Name: "mod", Dir: dir}}
	if _, err := User(Input{Desired: []string{"mod"}, Modules: mods}, Half{State: st, Layer: l}); err == nil || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("User() err = %v, want permission error from HasTree", err)
	}
}

func TestRestackAddedFileHashStability(t *testing.T) {
	root := t.TempDir()
	modDir := filepath.Join(root, "modules", "sec")
	baseSrc := filepath.Join(modDir, "system", "etc", "base.conf")
	if err := os.MkdirAll(filepath.Dir(baseSrc), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(baseSrc, []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(root, "target")
	if err := os.MkdirAll(filepath.Join(target, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	l := layer.NewSystem(target, filepath.Join(root, "state"), map[string]string{"sec": modDir})
	st := &state.State{}
	if err := l.Activate(context.Background(), "sec", nil); err != nil {
		t.Fatal(err)
	}
	st.Modules = []string{"sec"}

	addedSrc := filepath.Join(modDir, "system", "etc", "sudoers.d", "10-wheel")
	if err := os.MkdirAll(filepath.Dir(addedSrc), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(addedSrc, []byte("%wheel ALL=(ALL) ALL\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	in := Input{Desired: []string{"sec"}, Modules: module.Set{"sec": {Name: "sec", Dir: modDir}}}
	h := Half{State: st, Layer: l}

	// Host file absent -> "+ <host>".
	stepsAbsent, err := System(in, h)
	if err != nil {
		t.Fatal(err)
	}
	hostPath := filepath.Join(target, "etc", "sudoers.d", "10-wheel")
	if len(stepsAbsent) != 1 || stepsAbsent[0].Op != Restack || !slices.Equal(stepsAbsent[0].Changes, []string{"+ " + hostPath}) {
		t.Fatalf("stepsAbsent = %+v", stepsAbsent)
	}

	// Host file exists -> "! <host> (the file there is kept as a backup)", identical hash.
	if err := os.MkdirAll(filepath.Dir(hostPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hostPath, []byte("existing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stepsPresent, err := System(in, h)
	if err != nil {
		t.Fatal(err)
	}
	wantLine := "! " + hostPath + keptAsBackup
	if len(stepsPresent) != 1 || !slices.Equal(stepsPresent[0].Changes, []string{wantLine}) {
		t.Fatalf("stepsPresent = %+v, want change %q", stepsPresent, wantLine)
	}
	if Hash(stepsAbsent) != Hash(stepsPresent) {
		t.Fatalf("Hash mismatch: absent=%s present=%s", Hash(stepsAbsent), Hash(stepsPresent))
	}

	// Unreadable host parent dir (EACCES) also hashes identically.
	if os.Geteuid() != 0 {
		dir := filepath.Dir(hostPath)
		if err := os.Chmod(dir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		stepsDenied, err := System(in, h)
		if err != nil {
			t.Fatal(err)
		}
		if Hash(stepsDenied) != Hash(stepsPresent) {
			t.Fatalf("Hash mismatch: denied=%s present=%s", Hash(stepsDenied), Hash(stepsPresent))
		}
	}
}

func TestRestackPreFlightKeptModules(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	stateDir := filepath.Join(root, "state")
	k1Dir := filepath.Join(root, "mods", "k1")
	k2Dir := filepath.Join(root, "mods", "k2")
	for _, p := range []string{home, filepath.Join(k1Dir, "home/foo"), filepath.Join(k2Dir, "home")} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(k1Dir, "home/foo/bar"), []byte("bar\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(k2Dir, "home/other"), []byte("o\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hl := layer.NewHome(home, stateDir, map[string]string{"k1": k1Dir, "k2": k2Dir})
	if err := hl.Activate(context.Background(), "k1", nil); err != nil {
		t.Fatal(err)
	}
	if err := hl.Activate(context.Background(), "k2", []string{"k1"}); err != nil {
		t.Fatal(err)
	}

	// k1 drops foo/bar; k2 adds file foo.
	if err := os.RemoveAll(filepath.Join(k1Dir, "home/foo")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(k2Dir, "home/foo"), []byte("file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	in := Input{
		Desired: []string{"k1", "k2"},
		Modules: module.Set{"k1": {Name: "k1", Dir: k1Dir}, "k2": {Name: "k2", Dir: k2Dir}},
	}
	h := Half{State: &state.State{Modules: []string{"k1", "k2"}}, Layer: hl}
	steps, err := User(in, h)
	if err != nil {
		t.Fatalf("User(k1/k2 held-dir handoff) failed: %v", err)
	}
	wantPlus := "+ " + filepath.Join(home, "foo")
	if len(steps) != 1 || steps[0].Op != Restack || !slices.Contains(steps[0].Changes, wantPlus) {
		t.Fatalf("steps = %+v, want %q without backup annotation", steps, wantPlus)
	}
}

// Root may find less to disable or remove than the plan showed, never more.
func TestStageHash(t *testing.T) {
	disable := func(names, kept []string) Step {
		return Step{Stage: SystemTeardown, Op: Disable, Module: "a", Names: names, Kept: kept, Changes: kept}
	}
	conflict := func(names ...string) Step {
		return Step{Stage: Packages, Op: RemoveConflicting, Names: names, Changes: names}
	}
	stop := Step{Stage: SystemTeardown, Op: Disable, Module: "a", Names: []string{"a"}, Now: true}
	restore := Step{Stage: SystemTeardown, Op: ReEnable, Names: []string{"c.service"}}
	unwant := func(names ...string) Step {
		return Step{Stage: Packages, Op: Unwant, Of: state.SystemUnits, Names: names}
	}
	install := Step{Stage: Packages, Op: Install, Names: []string{"foo"}}
	handOver := Step{Stage: SystemTeardown, Op: HandOver, Of: state.SystemUnits, Changes: []string{"a"}}
	for _, tc := range []struct {
		name       string
		user, root []Step
		shown      []string
		same       bool
	}{
		{"unit kept by root", []Step{disable([]string{"a", "b"}, nil)}, []Step{disable([]string{"b"}, []string{"a"})}, []string{"a", "b"}, true},
		{"unit kept by the plan", []Step{disable([]string{"a"}, []string{"b"})}, []Step{disable([]string{"a", "b"}, nil)}, []string{"a"}, false},
		{"unit that wasn't shown", []Step{disable([]string{"a"}, nil)}, []Step{disable([]string{"a", "b"}, nil)}, []string{"a"}, false},
		{"units all gone", []Step{disable([]string{"a"}, nil)}, []Step{handOver}, []string{"a"}, true},
		{"units to stop all gone", []Step{stop}, []Step{handOver}, []string{"now/a"}, true},
		{"unit to stop, not shown", []Step{disable([]string{"a"}, nil)}, []Step{stop}, []string{"a"}, false},
		{"unit only root sees enabled", []Step{handOver}, []Step{disable([]string{"a"}, nil)}, nil, false},
		{"unit enabled again", []Step{disable([]string{"a"}, nil)}, []Step{disable([]string{"a"}, nil), restore}, []string{"a"}, true},
		{"conflict gone", []Step{conflict("lib", "old"), install}, []Step{conflict("old"), install}, []string{"lib", "old"}, true},
		{"conflicts all gone", []Step{conflict("lib"), install}, []Step{install}, []string{"lib"}, true},
		{"conflict that wasn't shown", []Step{conflict("lib"), install}, []Step{conflict("lib", "new"), install}, []string{"lib"}, false},
		{"only a conflict that wasn't shown", []Step{install}, []Step{conflict("new"), install}, nil, false},
		{"link gone", []Step{unwant("a", "b")}, []Step{unwant("b")}, []string{LinkPrefix + "a", LinkPrefix + "b"}, false},
		{"link that wasn't shown", []Step{unwant("a")}, []Step{unwant("a", "b")}, []string{LinkPrefix + "a"}, false},
		{"another install", []Step{conflict("lib"), install}, []Step{conflict("lib")}, []string{"lib"}, false},
	} {
		root := slices.Clone(tc.root[0].Names)
		if got := StageHash(tc.user, tc.shown) == StageHash(tc.root, tc.shown); got != tc.same {
			t.Errorf("%s: same StageHash %v, want %v", tc.name, got, tc.same)
		}
		if !slices.Equal(tc.root[0].Names, root) {
			t.Errorf("%s: StageHash changed its input: %v", tc.name, tc.root[0].Names)
		}
	}
}
