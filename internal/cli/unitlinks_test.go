package cli

import (
	iofs "io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/grunclepug/arcus/internal/plan"
)

// unitLinks returns the symlinks where systemctl enable puts them, without the
// unit files that home layers link there.
func (e *env) unitLinks(user bool) []string {
	e.t.Helper()
	dir := filepath.Join(e.root, "etc/systemd/system")
	if user {
		dir = filepath.Join(e.root, "home/u/.config/systemd/user")
	}
	links := []string{}
	must(e.t, filepath.WalkDir(dir, func(p string, d iofs.DirEntry, err error) error {
		if err != nil || d.Type()&iofs.ModeSymlink == 0 {
			return err
		}
		if target, _ := os.Readlink(p); !strings.Contains(target, "/modules/") || filepath.Dir(p) != dir {
			links = append(links, strings.TrimPrefix(p, dir+"/"))
		}
		return nil
	}))
	return links
}

func (e *env) hasLinks(user bool, want ...string) {
	e.t.Helper()
	if got := e.unitLinks(user); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
		e.t.Errorf("links = %q, want %q\n%s", got, want, e.out.String())
	}
}

// When a run changes the file of an enabled unit, the unit gets the links that
// the new file asks for, and loses those that only the old one asked for.
func TestUnitLinksFollowTheFile(t *testing.T) {
	const multi, graphical = "multi-user.target.wants/s.service", "graphical.target.wants/s.service"
	type files = map[string]string
	for _, tt := range []struct {
		name     string
		unit     string // s.service if empty
		old, new files
		byHand   string // a link that neither file asks for
		without  string // a link of the old file that was removed by hand
		remove   string // what the plan says that it removes
		enable   bool
		want     []string
	}{
		{name: "another target",
			old: files{"s.service": wanted}, new: files{"s.service": service + "WantedBy=graphical.target\n"},
			remove: multi, enable: true, want: []string{graphical}},
		{name: "a target more",
			old: files{"s.service": wanted}, new: files{"s.service": wanted + "WantedBy=graphical.target\n"},
			enable: true, want: []string{graphical, multi}},
		{name: "a target less",
			old: files{"s.service": wanted + "WantedBy=graphical.target\n"}, new: files{"s.service": wanted},
			remove: graphical, want: []string{multi}},
		{name: "only the target left that was removed by hand",
			old: files{"s.service": wanted + "WantedBy=graphical.target\n"}, new: files{"s.service": wanted},
			without: multi, remove: graphical, enable: true, want: []string{multi}},
		{name: "all kinds of links",
			old:    files{"s.service": wanted + "RequiredBy=a.target\nUpheldBy=b.target\nAlias=x.service y.service\n"},
			new:    files{"s.service": wanted + "Alias=y.service\n"},
			remove: "a.target.requires/s.service b.target.upholds/s.service x.service", want: []string{multi, "y.service"}},
		{name: "a link made by hand", byHand: "rescue.target.wants/s.service",
			old: files{"s.service": wanted}, new: files{"s.service": service + "WantedBy=graphical.target\n"},
			remove: multi, enable: true, want: []string{graphical, "rescue.target.wants/s.service"}},
		{name: "no Also= any more",
			old:    files{"s.service": wanted + "Also=s.socket\n", "s.socket": socket},
			new:    files{"s.service": wanted},
			remove: "sockets.target.wants/s.socket", want: []string{multi}},
		{name: "a service and a socket that name each other",
			old:    files{"s.service": wanted + "Also=s.socket\n", "s.socket": socket + "Also=s.service\n"},
			new:    files{"s.service": wanted},
			remove: "sockets.target.wants/s.socket", want: []string{multi}},
		{name: "only Also= now",
			old:    files{"s.service": wanted},
			new:    files{"s.service": service + "Also=s.socket\n", "s.socket": socket},
			remove: multi, enable: true, want: []string{"sockets.target.wants/s.socket"}},
		{name: "of an instance", unit: "s@i.service",
			old:    files{"s@.service": service + "WantedBy=a@%i.target\n"},
			new:    files{"s@.service": service + "WantedBy=b@%i.target\n"},
			remove: "a@i.target.wants/s@i.service", enable: true, want: []string{"b@i.target.wants/s@i.service"}},
		{name: "an Also= target without a file",
			old: files{"s.service": wanted}, new: files{"s.service": service + "WantedBy=graphical.target\nAlso=gone.socket\n"},
			remove: multi, enable: true, want: []string{graphical}},
		// Nothing would enable the unit, which the module lists.
		{name: "no [Install] any more",
			old: files{"s.service": wanted}, new: files{"s.service": "[Service]\nExecStart=/bin/true\n"},
			want: []string{multi}},
	} {
		unit := tt.unit
		if unit == "" {
			unit = "s.service"
		}
		for _, in := range []struct {
			name, dir string
			user      bool
		}{
			{"system unit", unitEtc, false},
			{"user unit", unitConfig, true},
			{"user unit in a system/ tree", "system/etc/systemd/user/", true},
		} {
			for _, swap := range []bool{false, true} {
				t.Run(strings.Join([]string{tt.name, in.name, map[bool]string{true: "swap", false: "edit"}[swap]}, ", "), func(t *testing.T) {
					e := newEnv(t)
					e.sys.RealSystemctl()
					tree := func(fs files) files {
						out := files{}
						for n, content := range fs {
							out[in.dir+n] = content
						}
						return out
					}
					base := filepath.Join(e.root, "etc/systemd/system")
					if in.user {
						base = filepath.Join(e.root, "home/u/.config/systemd/user")
					}
					list := unitList(scopeName(in.user), unit)
					dir := e.module("a", list, tree(tt.old))
					must(t, e.run("on", "-y", "a"))
					if tt.byHand != "" {
						p := filepath.Join(base, tt.byHand)
						must(t, os.MkdirAll(filepath.Dir(p), 0o755))
						must(t, os.Symlink("/usr/lib/systemd/system/"+unit, p))
					}
					if tt.without != "" {
						must(t, os.Remove(filepath.Join(base, tt.without)))
					}
					if swap {
						e.module("c", "conflicts = [\"a\"]\n"+list, tree(tt.new))
						must(t, e.run("on", "-y", "c"))
					} else {
						for n := range tree(tt.old) {
							must(t, os.Remove(filepath.Join(dir, n)))
						}
						e.module("a", list, tree(tt.new))
						must(t, e.run("apply", "-y"))
					}
					who := map[bool]string{true: "user", false: "root"}[in.user]
					if line := who + "  remove links of " + scopeName(in.user) + " units that their new files don't ask for: "; tt.remove != "" {
						e.planned(line+tt.remove, true)
					} else if strings.Contains(e.out.String(), line) {
						t.Errorf("the plan removes links:\n%s", e.out.String())
					}
					// A swap always enables the unit again.
					if strings.Contains(e.out.String(), " enable ") != (tt.enable || swap) {
						t.Errorf("enabled again: %v, want %v\n%s", !tt.enable, tt.enable, e.out.String())
					}
					e.hasLinks(in.user, tt.want...)
					for _, l := range strings.Fields(tt.remove) {
						if left, err := os.ReadDir(filepath.Dir(filepath.Join(base, l))); err == nil && len(left) == 0 {
							t.Errorf("the directory of %s is left empty", l)
						}
					}
					e.nothingToDo()
				})
			}
		}
	}
}

// An edit leaves alone what was done by hand as far as it can, and the links of a
// file that the plan can't tell the links of.
func TestUnitLinksThatStay(t *testing.T) {
	const multi, graphical, rescue = "multi-user.target.wants/s.service", "graphical.target.wants/s.service", "rescue.target.wants/s.service"
	both := wanted + "WantedBy=graphical.target\n"
	for _, tt := range []struct {
		name, old, new string
		links          []string // before the edit
		want           []string
	}{
		{"same [Install]", both, "# new\n" + both, []string{rescue}, []string{rescue}},
		{"another change", both + "Alias=x.service\n", both, []string{multi, "x.service"}, []string{multi}},
		{"a specifier", both, wanted + "WantedBy=%p.target\n", []string{graphical, multi}, []string{graphical, multi}},
		{"only an unknown target", both, service + "Also=gone.socket\n", []string{graphical}, []string{graphical}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.sys.RealSystemctl()
			list := unitList("system", "s.service")
			e.module("a", list, map[string]string{unitEtc + "s.service": tt.old})
			must(t, e.run("on", "-y", "a"))
			dir := filepath.Join(e.root, "etc/systemd/system")
			for _, l := range e.unitLinks(false) {
				must(t, os.Remove(filepath.Join(dir, l)))
			}
			for _, l := range tt.links {
				must(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, l)), 0o755))
				must(t, os.Symlink("/etc/systemd/system/s.service", filepath.Join(dir, l)))
			}
			e.module("a", list, map[string]string{unitEtc + "s.service": tt.new})
			must(t, e.run("apply", "-y"))
			if strings.Contains(e.out.String(), " enable ") {
				t.Errorf("enabled again:\n%s", e.out.String())
			}
			e.hasLinks(false, tt.want...)
			e.nothingToDo()
		})
	}

	// Nothing could enable s.socket, which the module lists.
	t.Run("an Also= target without [Install]", func(t *testing.T) {
		e := newEnv(t)
		e.sys.RealSystemctl()
		list := unitList("system", "s.service", "s.socket")
		e.module("a", list, map[string]string{unitEtc + "s.service": wanted + "Also=s.socket\n", unitEtc + "s.socket": socket})
		must(t, e.run("on", "-y", "a"))
		e.module("a", list, map[string]string{unitEtc + "s.socket": "[Socket]\nListenStream=/run/s\n"})
		must(t, e.run("apply", "-y"))
		e.hasLinks(false, multi, "sockets.target.wants/s.socket")
		e.nothingToDo()
	})
}

// An alias that leads to another unit by now isn't the old file's.
func TestUnitLinkToAnotherUnitStays(t *testing.T) {
	e := newEnv(t)
	e.sys.RealSystemctl()
	list := unitList("system", "s.service")
	e.systemUnit("other.service", wanted, 0o644)
	e.module("a", list, map[string]string{unitEtc + "s.service": wanted + "Alias=x.service\n"})
	must(t, e.run("on", "-y", "a"))
	alias := filepath.Join(e.root, "etc/systemd/system/x.service")
	must(t, os.Remove(alias))
	must(t, os.Symlink("/etc/systemd/system/other.service", alias))
	e.module("a", list, map[string]string{unitEtc + "s.service": wanted})
	must(t, e.run("apply", "-y"))
	e.hasLinks(false, "multi-user.target.wants/s.service", "x.service")
	e.nothingToDo()
}

// Only what an old file of a module asked for goes: the link that a package's
// file asked for may be the package's.
func TestUnitLinksOfAPackageStay(t *testing.T) {
	const multi, graphical = "multi-user.target.wants/s.service", "graphical.target.wants/s.service"
	e := newEnv(t)
	e.sys.RealSystemctl()
	e.systemUnit("s.service", wanted, 0o644)
	e.module("b", unitList("system", "s.service"), nil)
	e.module("over", "", map[string]string{unitEtc + "s.service": service + "WantedBy=graphical.target\nAlias=x.service\n"})
	must(t, e.run("on", "-y", "b"))
	must(t, e.run("on", "-y", "over"))
	e.planned("root  enable system units for b: s.service", true)
	e.hasLinks(false, graphical, multi, "x.service")
	must(t, e.run("off", "-y", "over"))
	e.hasLinks(false, multi)
	e.nothingToDo()
	must(t, e.run("doctor"))
}

// A run that stops before the new file is in place leaves the unit enabled.
func TestUnitLinksOfAStoppedRun(t *testing.T) {
	e := newEnv(t)
	e.sys.RealSystemctl()
	list := unitList("system", "s.service")
	e.module("a", list, map[string]string{unitEtc + "s.service": wanted})
	must(t, e.run("on", "-y", "a"))
	e.module("a", "[packages]\npacman = [\"foo\"]\n"+list, map[string]string{unitEtc + "s.service": service + "WantedBy=graphical.target\n"})
	if err := e.onStage(plan.Packages, func() { e.sys.Fail("pacman") }, nil, "apply", "-y"); err == nil {
		t.Fatal("the packages stage didn't fail")
	}
	e.hasLinks(false, "multi-user.target.wants/s.service")
}

// Only the file that s.service's Also= leads to goes at the teardown.
func TestUnitLinksOfAStoppedRunWithAlso(t *testing.T) {
	e := newEnv(t)
	e.sys.RealSystemctl()
	list := unitList("system", "s.service")
	e.module("x", "", map[string]string{unitEtc + "q.service": wanted})
	e.module("a", list, map[string]string{unitEtc + "s.service": wanted + "Also=q.service\n"})
	must(t, e.run("on", "-y", "x"))
	must(t, e.run("on", "-y", "a"))
	e.module("a", "[packages]\npacman = [\"foo\"]\n"+list, map[string]string{unitEtc + "s.service": service + "WantedBy=graphical.target\nAlso=q.service\n"})
	if err := e.onStage(plan.Packages, func() { e.sys.Fail("pacman") }, nil, "off", "-y", "x"); err == nil {
		t.Fatal("the packages stage didn't fail")
	}
	e.hasLinks(false, "multi-user.target.wants/q.service", "multi-user.target.wants/s.service")
}

// Root may find a link that was shown gone or not for it to remove, or remove it at
// another stage. The run goes on, as it does for units that root doesn't disable.
func TestRootRemovesFewerUnitLinks(t *testing.T) {
	const multi, graphical = "multi-user.target.wants/", "graphical.target.wants/"
	const both = wanted + "WantedBy=graphical.target\n"
	type files = map[string]string
	list := unitList("system", "s.service")
	run := func(name string, reads bool, test func(e *env)) {
		t.Run(name, func(t *testing.T) {
			if reads && os.Geteuid() == 0 {
				t.Skip("root reads every file")
			}
			e := newEnv(t)
			e.sys.RealSystemctl()
			test(e)
			e.nothingToDo()
		})
	}
	// rootReads runs args while only root can read the file p.
	rootReads := func(e *env, p string, args ...string) {
		e.t.Helper()
		must(e.t, os.Chmod(p, 0))
		must(e.t, e.onStage(plan.SystemTeardown, func() { must(e.t, os.Chmod(p, 0o644)) }, func() { must(e.t, os.Chmod(p, 0)) }, args...))
	}
	run("a disable takes it along", false, func(e *env) {
		e.module("a", list, files{unitEtc + "s.service": wanted + "Also=q.service\n", unitEtc + "q.service": both})
		e.module("x", unitList("system", "x.service"), files{unitEtc + "x.service": wanted + "Also=q.service\n"})
		must(e.t, e.run("on", "-y", "a"))
		must(e.t, e.run("on", "-y", "x"))
		e.module("a", list, files{unitEtc + "s.service": wanted, unitEtc + "q.service": wanted})
		must(e.t, e.run("off", "-y", "x"))
		e.hasLinks(false, multi+"s.service")
	})
	run("a package changes what leads to it", false, func(e *env) {
		e.systemUnit("s.service", wanted+"Also=q.service\n", 0o644)
		e.module("b", list, nil)
		e.module("a", "", files{unitEtc + "q.service": both})
		must(e.t, e.run("on", "-y", "a"))
		must(e.t, e.run("on", "-y", "b"))
		e.module("a", "[packages]\npacman = [\"foo\"]\n", files{unitEtc + "q.service": wanted})
		must(e.t, e.onStage(plan.Packages, nil, func() { e.systemUnit("s.service", wanted, 0o644) }, "apply", "-y"))
		e.hasLinks(false, graphical+"q.service", multi+"q.service", multi+"s.service")
	})
	run("another stage", true, func(e *env) {
		p := e.systemUnit("p.service", wanted+"Also=q.service\n", 0o644)
		e.module("a", list, files{unitEtc + "s.service": both + "Also=p.service\n"})
		e.module("x", "", files{unitEtc + "q.service": wanted})
		must(e.t, e.run("on", "-y", "x"))
		must(e.t, e.run("on", "-y", "a"))
		e.module("a", list, files{unitEtc + "s.service": wanted + "Also=p.service\n"})
		rootReads(e, p, "off", "-y", "x")
		e.hasLinks(false, multi+"p.service", multi+"q.service", multi+"s.service")
	})
	run("another disable", true, func(e *env) {
		p := e.systemUnit("p.service", wanted+"Also=x.service\n", 0o644)
		e.module("m", "", files{unitEtc + "x.service": wanted + "Also=s.service\n"})
		e.module("b", unitList("system", "p.service"), nil)
		e.module("a", unitList("system", "s.service", "n.socket", "x.service"), files{
			unitEtc + "s.service": wanted + "Also=n.socket\n", unitEtc + "n.socket": socket})
		e.module("c", "conflicts = [\"a\"]\n"+list, files{unitEtc + "s.service": wanted})
		must(e.t, e.run("on", "-y", "m"))
		must(e.t, e.run("on", "-y", "a"))
		must(e.t, e.run("on", "-y", "b"))
		rootReads(e, p, "on", "-y", "c")
		e.hasLinks(false, multi+"p.service", multi+"s.service", multi+"x.service")
	})
}

// The plan disables n.socket, so it doesn't list the link, and root disables it too:
// it doesn't keep it as a unit that enabling s.service again would bring back.
func TestUnitLinksOfAShownDisable(t *testing.T) {
	e := newEnv(t)
	e.sys.RealSystemctl()
	e.module("m", "", map[string]string{unitEtc + "x.service": wanted + "Also=s.service\n"})
	e.module("a", unitList("system", "s.service", "x.service", "n.socket"), map[string]string{
		unitEtc + "s.service": wanted + "Also=x.service n.socket\n", unitEtc + "n.socket": socket})
	e.module("c", "conflicts = [\"a\"]\n"+unitList("system", "s.service"), map[string]string{unitEtc + "s.service": wanted})
	must(t, e.run("on", "-y", "m"))
	must(t, e.run("on", "-y", "a"))
	must(t, e.run("on", "-y", "c"))
	e.planned("root  disable system units of a: n.socket; keep x.service, which another module's units enable", true)
	e.hasLinks(false, "multi-user.target.wants/s.service", "multi-user.target.wants/x.service")
	e.nothingToDo()
}

// systemd doesn't enable a unit through Also= if its file is a link, and deletes the
// link when it disables one. So a unit whose new file comes with [links] is left as
// it is.
func TestUnitFileFromALink(t *testing.T) {
	e := newEnv(t)
	e.sys.RealSystemctl()
	e.writeUnit("home/u/.local/share/systemd/user", "s.service", wanted+"Also=q.socket\n")
	e.writeUnit("home/u/src", "q.socket", socket)
	e.module("b", unitList("user", "s.service"), nil)
	e.module("a", unitList("user", "q.socket"), map[string]string{unitConfig + "q.socket": socket + "WantedBy=old.target\n"})
	e.module("c", "conflicts = [\"a\"]\n[links]\n\".config/systemd/user/q.socket\" = \"src/q.socket\"\n", nil)
	must(t, e.run("on", "-y", "a"))
	must(t, e.run("on", "-y", "b"))
	must(t, e.run("on", "-y", "c"))
	e.hasLinks(true, "multi-user.target.wants/s.service", "old.target.wants/q.socket", "q.socket", "sockets.target.wants/q.socket")
	e.nothingToDo()
}

// The user can't read the old file, so the plan doesn't show the links that only
// that one asked for. Root can, and leaves them alone.
func TestRootRemovesOnlyShownUnitLinks(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	for _, swap := range []bool{false, true} {
		t.Run(map[bool]string{true: "swap", false: "edit"}[swap], func(t *testing.T) {
			e := newEnv(t)
			e.sys.RealSystemctl()
			list := unitList("system", "s.service")
			next := map[string]string{unitEtc + "s.service": service + "WantedBy=graphical.target\n"}
			e.module("a", list, map[string]string{unitEtc + "s.service": wanted})
			must(t, e.run("on", "-y", "a"))
			unit := filepath.Join(e.root, "etc/systemd/system/s.service")
			must(t, os.Chmod(unit, 0))
			stage, args := plan.SystemSetup, []string{"apply", "-y"}
			if swap {
				e.module("c", "conflicts = [\"a\"]\n"+list, next)
				stage, args = plan.SystemTeardown, []string{"on", "-y", "c"}
			} else {
				e.module("a", list, next)
			}
			must(t, e.onStage(stage, func() { must(t, os.Chmod(unit, 0o644)) }, nil, args...))
			if strings.Contains(e.out.String(), "remove links") {
				t.Errorf("the plan knows the links:\n%s", e.out.String())
			}
			e.hasLinks(false, "graphical.target.wants/s.service", "multi-user.target.wants/s.service")
		})
	}
}

// A unit that the module going off lists too is disabled. If the two name each
// other in Also=, that takes s.service along, and enabling it again by its old file
// brings the link of s.socket back, so that one goes after that.
func TestUnitLinksOfAListedAlso(t *testing.T) {
	for name, also := range map[string]string{"": "", ", each names the other": "Also=s.service\n"} {
		for _, user := range []bool{false, true} {
			t.Run(scopeName(user)+name, func(t *testing.T) {
				e := newEnv(t)
				e.sys.RealSystemctl()
				_, dir, _, who := scope(user)
				e.module("a", unitList(scopeName(user), "s.service", "s.socket"), map[string]string{
					dir + "s.service": wanted + "Also=s.socket\n", dir + "s.socket": socket + also})
				e.module("c", "conflicts = [\"a\"]\n"+unitList(scopeName(user), "s.service"), map[string]string{dir + "s.service": wanted})
				must(t, e.run("on", "-y", "a"))
				must(t, e.run("on", "-y", "c"))
				e.planned(who+"  disable "+scopeName(user)+" units of a: s.socket", true)
				if got := strings.Contains(e.out.String(), "remove links"); got != (also != "") {
					t.Errorf("the plan removes links: %v\n%s", got, e.out.String())
				}
				e.hasLinks(user, "multi-user.target.wants/s.service")
				e.nothingToDo()
				must(t, e.run("doctor"))
			})
		}
	}
}

// An edit removes the link only at the setup, but the disable that this makes
// possible is one of the teardown.
func TestUnitLinksOfAnEditedAlso(t *testing.T) {
	e := newEnv(t)
	e.sys.RealSystemctl()
	dir := e.module("a", unitList("system", "s.service", "s.socket"), map[string]string{
		unitEtc + "s.service": wanted + "Also=s.socket\n", unitEtc + "s.socket": socket + "Also=s.service\n"})
	must(t, e.run("on", "-y", "a"))
	e.module("a", unitList("system", "s.service"), map[string]string{unitEtc + "s.service": wanted})
	must(t, os.Remove(filepath.Join(dir, unitEtc, "s.socket")))
	must(t, e.run("apply", "-y"))
	e.planned("root  disable system units of a: s.socket", true)
	if e.count("systemctl disable -- s.socket") != 1 {
		t.Error("root didn't disable s.socket")
	}
	e.hasLinks(false, "multi-user.target.wants/s.service")
	e.nothingToDo()
}

// A file in the home/ tree of a module is a link too, and goes with that module.
func TestUnitLinksOfALayerStay(t *testing.T) {
	const multi, graphical = "multi-user.target.wants/s.service", "graphical.target.wants/s.service"
	e := newEnv(t)
	e.sys.RealSystemctl()
	list := unitList("user", "s.service")
	e.module("l", "", map[string]string{unitConfig + graphical: wanted})
	e.module("a", list, map[string]string{unitConfig + "s.service": wanted})
	must(t, e.run("on", "-y", "l"))
	must(t, e.run("on", "-y", "a"))
	for _, content := range []string{wanted + "WantedBy=graphical.target\n", wanted} {
		e.module("a", list, map[string]string{unitConfig + "s.service": content})
		must(t, e.run("apply", "-y"))
		e.hasLinks(true, graphical, multi)
		e.nothingToDo()
	}
}

// The links of a unit follow its own file. What names it in Also= only decides
// whether arcus looks at it.
func TestUnitLinksFollowTheOwnFile(t *testing.T) {
	const multi, sock = "multi-user.target.wants/s.service", "sockets.target.wants/s.socket"
	also := wanted + "Also=s.socket\n"

	// A unit that another one of the module doesn't name any more.
	for _, user := range []bool{false, true} {
		t.Run("its file stays, "+scopeName(user), func(t *testing.T) {
			e := newEnv(t)
			e.sys.RealSystemctl()
			_, dir, _, _ := scope(user)
			e.module("m", "", map[string]string{dir + "s.socket": socket})
			e.module("a", unitList(scopeName(user), "s.service"), map[string]string{dir + "s.service": also})
			e.module("c", "conflicts = [\"a\"]\n"+unitList(scopeName(user), "s.service"), map[string]string{dir + "s.service": wanted})
			must(t, e.run("on", "-y", "m"))
			must(t, e.run("on", "-y", "a"))
			must(t, e.run("on", "-y", "c"))
			e.hasLinks(user, multi, sock)
			e.nothingToDo()
		})
	}

	for _, listed := range []bool{false, true} {
		for _, user := range []bool{false, true} {
			t.Run(map[bool]string{true: "a package brings its file, listed, ", false: "a package brings its file, "}[listed]+scopeName(user), func(t *testing.T) {
				e := newEnv(t)
				e.sys.RealSystemctl()
				_, dir, lib, _ := scope(user)
				units := []string{"s.service"}
				if listed {
					units = append(units, "s.socket")
				}
				e.module("a", unitList(scopeName(user), "s.service", "s.socket"), map[string]string{dir + "s.service": also, dir + "s.socket": socket})
				e.module("c", "conflicts = [\"a\"]\n[packages]\npacman = [\"foo\"]\n"+unitList(scopeName(user), units...), map[string]string{dir + "s.service": wanted})
				must(t, e.run("on", "-y", "a"))
				must(t, e.onStage(plan.Packages, nil, func() { e.writeUnit(lib, "s.socket", socket) }, "on", "-y", "c"))
				if listed {
					e.hasLinks(user, multi, sock)
				} else {
					e.hasLinks(user, multi)
				}
				e.nothingToDo()
			})
		}
	}

	t.Run("a package brings its file, and another unit names it", func(t *testing.T) {
		e := newEnv(t)
		e.sys.RealSystemctl()
		e.systemUnit("t.service", also, 0o644)
		e.module("b", unitList("system", "t.service"), nil)
		e.module("a", unitList("system", "s.service"), map[string]string{unitEtc + "s.service": also, unitEtc + "s.socket": socket})
		e.module("c", "conflicts = [\"a\"]\n[packages]\npacman = [\"foo\"]\n"+unitList("system", "s.service"), map[string]string{unitEtc + "s.service": wanted})
		must(t, e.run("on", "-y", "a"))
		must(t, e.run("on", "-y", "b"))
		must(t, e.onStage(plan.Packages, nil, func() { e.systemUnit("s.socket", socket, 0o644) }, "on", "-y", "c"))
		e.hasLinks(false, multi, "multi-user.target.wants/t.service", sock)
		e.nothingToDo()
	})

	for _, swap := range []bool{false, true} {
		t.Run("an alias moves to another unit, "+map[bool]string{true: "swap", false: "edit"}[swap], func(t *testing.T) {
			e := newEnv(t)
			e.sys.RealSystemctl()
			list := unitList("system", "s1.service", "s2.service")
			next := map[string]string{unitEtc + "s1.service": wanted, unitEtc + "s2.service": wanted + "Alias=dm.service\n"}
			e.module("a", list, map[string]string{unitEtc + "s1.service": wanted + "Alias=dm.service\n", unitEtc + "s2.service": wanted})
			must(t, e.run("on", "-y", "a"))
			if swap {
				e.module("c", "conflicts = [\"a\"]\n"+list, next)
				must(t, e.run("on", "-y", "c"))
			} else {
				e.module("a", list, next)
				must(t, e.run("apply", "-y"))
			}
			e.hasLinks(false, "dm.service", "multi-user.target.wants/s1.service", "multi-user.target.wants/s2.service")
			if got, err := os.Readlink(filepath.Join(e.root, "etc/systemd/system/dm.service")); filepath.Base(got) != "s2.service" {
				t.Errorf("dm.service leads to %q: %v", got, err)
			}
			e.nothingToDo()
		})
	}
}

// An own build that is built again can bring the file, though it is installed.
func TestUnitLinksWithARebuild(t *testing.T) {
	e := newEnv(t)
	e.sys.RealSystemctl()
	e.systemUnit("t.service", wanted+"Also=s.socket\n", 0o644)
	e.module("b", unitList("system", "t.service"), nil)
	manifest := "[packages]\nlocal = [\"tool\"]\n" + unitList("system", "s.service")
	recipe := "pkgname=tool\npkgver=1\npkgrel="
	dir := e.module("a", manifest, map[string]string{"pkg/tool/PKGBUILD": recipe + "1\n",
		unitEtc + "s.service": wanted + "Also=s.socket\n", unitEtc + "s.socket": socket})
	must(t, e.run("on", "-y", "a"))
	must(t, e.run("on", "-y", "b"))
	e.module("a", manifest, map[string]string{"pkg/tool/PKGBUILD": recipe + "2\n", unitEtc + "s.service": wanted})
	must(t, os.Remove(filepath.Join(dir, unitEtc, "s.socket")))
	must(t, e.onStage(plan.LocalPackages, nil, func() { e.systemUnit("s.socket", socket, 0o644) }, "apply", "-y"))
	if strings.Contains(e.out.String(), "remove links") {
		t.Errorf("the plan removes links:\n%s", e.out.String())
	}
	e.hasLinks(false, "multi-user.target.wants/s.service", "multi-user.target.wants/t.service", "sockets.target.wants/s.socket")
	e.nothingToDo()
}
