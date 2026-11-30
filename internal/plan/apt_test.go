package plan

import (
	"slices"
	"testing"

	"github.com/grunclepug/arcus/internal/layer"
	"github.com/grunclepug/arcus/internal/module"
	"github.com/grunclepug/arcus/internal/state"
)

func TestDeclaresOnlyHostPackages(t *testing.T) {
	m := &module.Module{Name: "mixed"}
	m.Packages.Pacman = []string{"repo-tool"}
	m.Packages.AUR = []string{"aur-tool"}
	m.Packages.Local = []string{"local-tool"}
	m.Packages.Apt = []string{"deb-tool"}
	for _, repo := range []string{state.Pacman, state.Apt} {
		in := Input{Repository: repo, Desired: []string{m.Name}, Modules: module.Set{m.Name: m}}
		for _, kind := range []string{state.Pacman, state.AUR, state.Local, state.Apt} {
			used := (repo == state.Apt) == (kind == state.Apt)
			if got := in.Declares(kind); (len(got[m.Name]) > 0) != used {
				t.Errorf("%s host declares %s as %v", repo, kind, got)
			}
			if !used {
				st := &state.State{}
				st.Own(kind, "old", []string{"old-tool"})
				if remove := in.Reconcile(st, kind, set("old-tool")); len(remove) != 0 || len(st.Owned[kind]["old"]) != 1 {
					t.Errorf("%s host reconciled %s: removals=%v state=%v", repo, kind, remove, st.Owned)
				}
			}
		}
	}
}

func TestAptPlanKinds(t *testing.T) {
	m := &module.Module{Name: "editor"}
	m.Packages.Apt = []string{"adopted", "incoming"}
	in := Input{Repository: state.Apt, Desired: []string{m.Name}, Modules: module.Set{m.Name: m}}
	st := &state.State{}
	st.Own(state.Apt, "outgoing", []string{"removed"})
	h := Half{State: st, Layer: layer.NewSystem(t.TempDir(), t.TempDir(), nil), Installed: set("adopted", "removed")}
	steps, err := System(in, h)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{MarkAdopted: "", Adopt: state.Apt, Install: state.Apt, Remove: state.Apt}
	for _, step := range steps {
		if of, ok := want[step.Op]; !ok || step.Of != of {
			t.Errorf("unexpected step %+v", step)
		}
		delete(want, step.Op)
	}
	if len(want) != 0 {
		t.Fatalf("missing steps: %v", want)
	}
}

func TestAptCleanOnePass(t *testing.T) {
	in := Input{Repository: state.Apt, Protected: []string{"keep"}}
	p := Installed{
		All:        set("keep", "dependency", "manual", "orphan"),
		Explicit:   set("manual"),
		Unrequired: set("orphan"),
	}
	steps := Clean(in, p)
	if len(steps) != 2 {
		t.Fatalf("clean plan = %+v, want MarkExplicit and RemoveUnlisted", steps)
	}
	if steps[0].Op != MarkExplicit || steps[0].Of != "" || !slices.Equal(steps[0].Names, []string{"keep"}) || len(steps[0].Changes) != 0 {
		t.Fatalf("step 0 = %+v, want plain MarkExplicit for keep", steps[0])
	}
	if steps[1].Op != RemoveUnlisted || steps[1].Of != state.Apt || !slices.Equal(steps[1].Names, []string{"orphan"}) {
		t.Fatalf("step 1 = %+v, want RemoveUnlisted(apt) for orphan", steps[1])
	}
}
