package cli

import (
	"errors"
	iofs "io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
		{name: "only the target left that was removed by hand, with an Also=",
			old:     files{"s.service": wanted + "WantedBy=graphical.target\nAlso=s.socket\n", "s.socket": socket},
			new:     files{"s.service": wanted + "Also=s.socket\n", "s.socket": socket},
			without: multi, remove: graphical, enable: true, want: []string{multi, "sockets.target.wants/s.socket"}},
		{name: "a target of an unlisted unit that was removed by hand",
			old:     files{"s.service": wanted + "Also=t.service\n", "t.service": wanted + "WantedBy=graphical.target\n"},
			new:     files{"s.service": wanted + "Also=t.service\n", "t.service": wanted},
			without: "multi-user.target.wants/t.service", remove: "graphical.target.wants/t.service", enable: true,
			want: []string{multi, "multi-user.target.wants/t.service"}},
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
		{name: "only Also= now, with a target that was removed by hand",
			old:     files{"s.service": wanted + "Also=s.socket t.socket\n", "s.socket": socket, "t.socket": socket},
			new:     files{"s.service": service + "Also=s.socket t.socket\n", "s.socket": socket, "t.socket": socket},
			without: "sockets.target.wants/t.socket", remove: multi, enable: true,
			want: []string{"sockets.target.wants/s.socket", "sockets.target.wants/t.socket"}},
		{name: "quoted, and named twice",
			old:    files{"s.service": service + "WantedBy=\"multi-user.target\" 'rescue.target' graphical.target graphical.target\n"},
			new:    files{"s.service": wanted},
			remove: graphical + " rescue.target.wants/s.service", want: []string{multi}},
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
		{"another change with an Also=", both + "Also=l.socket\n", wanted + "Also=l.socket\n", []string{graphical, multi}, []string{multi}},
		{"a specifier", both, wanted + "WantedBy=%p.target\n", []string{graphical, multi}, []string{graphical, multi}},
		{"only an unknown target", both, service + "Also=gone.socket\n", []string{graphical}, []string{graphical}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.sys.RealSystemctl()
			list := unitList("system", "s.service")
			e.systemUnit("l.socket", socket, 0o644)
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

// systemctl can point the alias directly at the external file or at the
// unit's link in /etc. In both cases the next plan should be empty, and
// turning the module off should disable the unit.
func TestLinkedAliasOnlyUnit(t *testing.T) {
	e := newEnv(t)
	e.sys.RealSystemctl()
	e.writeUnit("opt/ext", "ext.service", service+"Alias=ext-alias.service\n")
	dir := filepath.Join(e.root, "etc/systemd/system")
	must(t, os.MkdirAll(dir, 0o755))
	must(t, os.Symlink("/opt/ext/ext.service", filepath.Join(dir, "ext.service")))
	e.module("a", unitList("system", "ext.service"), nil)

	must(t, e.run("on", "-y", "a"))
	e.hasLinks(false, "ext.service", "ext-alias.service")
	e.nothingToDo()
	must(t, e.run("off", "-y", "a"))
	e.hasLinks(false)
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

	// Also if the module's file asked for the same one until an edit.
	e.module("over", "", map[string]string{unitEtc + "s.service": "# over\n" + wanted + "WantedBy=graphical.target\n"})
	must(t, e.run("on", "-y", "over"))
	e.module("over", "", map[string]string{unitEtc + "s.service": service + "WantedBy=graphical.target\n"})
	must(t, e.run("apply", "-y"))
	e.hasLinks(false, graphical, multi)
	e.nothingToDo()
}

// The user can't tell what the package's file asks for if only root can read it.
func TestUnitLinksOfAHiddenPackageFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	e := newEnv(t)
	e.sys.RealSystemctl()
	unit := e.systemUnit("s.service", wanted, 0o644)
	e.module("b", unitList("system", "s.service"), nil)
	e.module("over", "", map[string]string{unitEtc + "s.service": wanted + "WantedBy=graphical.target\n"})
	must(t, e.run("on", "-y", "b"))
	must(t, e.run("on", "-y", "over"))
	must(t, os.Chmod(unit, 0))
	e.module("over", "", map[string]string{unitEtc + "s.service": service + "WantedBy=graphical.target\n"})
	must(t, e.run("apply", "-y"))
	e.hasLinks(false, "graphical.target.wants/s.service", "multi-user.target.wants/s.service")
	e.nothingToDo()
}

// A file that another module's comes from under is that module's, though the run
// also installs a package.
func TestUnitLinksOfAnUncoveredLayer(t *testing.T) {
	e := newEnv(t)
	e.sys.RealSystemctl()
	e.module("a", unitList("system", "s.service"), map[string]string{unitEtc + "s.service": wanted})
	e.module("over", "", map[string]string{unitEtc + "s.service": service + "WantedBy=graphical.target\n"})
	e.module("d", "conflicts = [\"over\"]\n[packages]\npacman = [\"foo\"]\n", nil)
	must(t, e.run("on", "-y", "a"))
	must(t, e.run("on", "-y", "over"))
	must(t, e.run("on", "-y", "d"))
	e.hasLinks(false, "multi-user.target.wants/s.service")
	e.nothingToDo()
}

// A run that stops before the new files are in place leaves the units enabled.
func TestUnitLinksOfAStoppedRun(t *testing.T) {
	const multi, graphical = "multi-user.target.wants/s.service", "graphical.target.wants/s.service"
	const next = service + "WantedBy=graphical.target\n"
	const userEtc = "system/etc/systemd/user/"
	type files = map[string]string
	pkg := "[packages]\npacman = [\"foo\"]\n"
	for _, tt := range []struct {
		name     string
		user     bool
		old, new files
		swap     bool
		stage    plan.Stage // that fails
		want     []string
		then     []string // after the next run
	}{
		{name: "edit", old: files{unitEtc + "s.service": wanted}, new: files{unitEtc + "s.service": next},
			stage: plan.Packages, want: []string{multi}, then: []string{graphical}},
		// The next run can't tell any more what the old file asked for.
		{name: "swap", old: files{unitEtc + "s.service": wanted}, new: files{unitEtc + "s.service": next},
			swap: true, stage: plan.Packages, want: []string{multi}, then: []string{graphical, multi}},
		{name: "user unit in a system/ tree", user: true, old: files{userEtc + "s.service": wanted}, new: files{userEtc + "s.service": next},
			swap: true, stage: plan.SystemTeardown, want: []string{multi}, then: []string{graphical}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.sys.RealSystemctl()
			list := unitList(scopeName(tt.user), "s.service")
			e.module("a", list, tt.old)
			must(t, e.run("on", "-y", "a"))
			args := []string{"apply", "-y"}
			if tt.swap {
				e.module("c", "conflicts = [\"a\"]\n"+pkg+list, tt.new)
				args = []string{"on", "-y", "c"}
			} else {
				e.module("a", pkg+list, tt.new)
			}
			a := e.app("")
			sudo := a.sudo
			a.sudo = func(args []string) error {
				if cmd, err := rootProtocol.Parse(args); err == nil && cmd.Op == "stage" && cmd.Operands[0] == strconv.Itoa(int(tt.stage)) {
					return errors.New("sudo fails")
				}
				return sudo(args)
			}
			if err := a.run(args); err == nil || !strings.Contains(err.Error(), "sudo fails") {
				t.Fatalf("err = %v, want one of the stage", err)
			}
			e.hasLinks(tt.user, tt.want...)
			must(t, e.run(args...))
			e.hasLinks(tt.user, tt.then...)
			e.nothingToDo()
		})
	}
}

// What disables the units that go can take along one that stays, with all its links.
func TestUnitLinksTakenAlong(t *testing.T) {
	const multi, graphical = "multi-user.target.wants/", "graphical.target.wants/"
	const next = service + "WantedBy=graphical.target\n"
	for _, user := range []bool{false, true} {
		kind := scopeName(user)
		_, dir, lib, _ := scope(user)
		// s.service is enabled again by the old file, but has a link of the new one now.
		for _, args := range [][]string{{"off", "-y", "a"}, {"on", "-y", "d"}, {"apply", "-y"}} {
			t.Run(kind+", "+args[0], func(t *testing.T) {
				e := newEnv(t)
				e.sys.RealSystemctl()
				e.writeUnit(lib, "s.service", wanted)
				e.module("b", unitList(kind, "s.service"), nil)
				e.module("a", unitList(kind, "s.socket"), map[string]string{dir + "s.service": next, dir + "s.socket": socket + "Also=s.service\n"})
				e.module("d", "conflicts = [\"a\"]\n", map[string]string{"system/etc/d.conf": "d"})
				must(t, e.run("on", "-y", "b"))
				must(t, e.run("on", "-y", "a"))
				e.hasLinks(user, graphical+"s.service", multi+"s.service", "sockets.target.wants/s.socket")
				if args[0] == "apply" {
					e.module("a", "", map[string]string{dir + "s.service": wanted})
				}
				must(t, e.run(args...))
				e.hasLinks(user, multi+"s.service")
				e.nothingToDo()
			})
		}
	}
	t.Run("nothing enables it again", func(t *testing.T) {
		e := newEnv(t)
		e.sys.RealSystemctl()
		list := unitList("system", "s.service")
		e.module("a", list, map[string]string{unitEtc + "s.service": wanted + "Also=q.service\n", unitEtc + "q.service": wanted + "WantedBy=graphical.target\n"})
		e.module("x", unitList("system", "x.service"), map[string]string{unitEtc + "x.service": wanted + "Also=q.service\n"})
		must(t, e.run("on", "-y", "a"))
		must(t, e.run("on", "-y", "x"))
		e.module("a", list, map[string]string{unitEtc + "s.service": wanted, unitEtc + "q.service": wanted})
		must(t, e.run("off", "-y", "x"))
		if strings.Contains(e.out.String(), "remove links") {
			t.Errorf("the plan removes links that are gone by then:\n%s", e.out.String())
		}
		e.hasLinks(false, multi+"s.service")
		e.nothingToDo()
	})
}

// The new file of s.service, which comes with a system/ tree, names a user unit of
// the module that goes, so that one stays.
func TestUserUnitThatANewFileNames(t *testing.T) {
	const dir = "system/etc/systemd/user/"
	e := newEnv(t)
	e.sys.RealSystemctl()
	e.writeUnit("usr/lib/systemd/user", "s.service", wanted)
	e.writeUnit("usr/lib/systemd/user", "t.service", wanted)
	e.module("b", unitList("user", "s.service"), nil)
	e.module("a", unitList("user", "t.service"), nil)
	e.module("c", "conflicts = [\"a\"]\n", map[string]string{dir + "s.service": wanted + "WantedBy=graphical.target\nAlso=t.service\n"})
	must(t, e.run("on", "-y", "b"))
	must(t, e.run("on", "-y", "a"))
	must(t, e.run("on", "-y", "c"))
	e.planned("user  keep user units of a that another module's units enable: t.service", true)
	e.hasLinks(true, "graphical.target.wants/s.service", "multi-user.target.wants/s.service", "multi-user.target.wants/t.service")
	e.nothingToDo()
}

// t.service, which goes, leads to s.service, which stays and has only Also= now.
func TestUnitLinksOfAUnitThatAnotherLedTo(t *testing.T) {
	e := newEnv(t)
	e.sys.RealSystemctl()
	m := unitList("system", "s.service", "s.socket")
	e.module("m", m, map[string]string{unitEtc + "s.service": service + "WantedBy=graphical.target\n", unitEtc + "s.socket": socket})
	e.module("a", unitList("system", "t.service"), map[string]string{unitEtc + "t.service": wanted + "Also=s.service\n"})
	e.module("c", "conflicts = [\"a\"]\n"+unitList("system", "t.service"), map[string]string{unitEtc + "t.service": wanted})
	must(t, e.run("on", "-y", "m"))
	must(t, e.run("on", "-y", "a"))
	e.module("m", m, map[string]string{unitEtc + "s.service": service + "Also=s.socket\n"})
	must(t, e.run("on", "-y", "c"))
	e.hasLinks(false, "multi-user.target.wants/t.service", "sockets.target.wants/s.socket")
	e.nothingToDo()
}

// A unit that only the new files lead to loses the links of its old file too.
func TestUnitLinksOfAUnitThatANewFileNames(t *testing.T) {
	for _, in := range []struct {
		name, dir string
		user      bool
	}{
		{"system unit", unitEtc, false},
		{"user unit", unitConfig, true},
		{"user unit in a system/ tree", "system/etc/systemd/user/", true},
	} {
		for _, args := range [][]string{{"apply", "-y"}, {"on", "-y", "c"}} {
			t.Run(in.name+", "+args[0], func(t *testing.T) {
				e := newEnv(t)
				e.sys.RealSystemctl()
				kind := scopeName(in.user)
				e.module("a", unitList(kind, "s.service", "s.socket"), map[string]string{in.dir + "s.service": wanted, in.dir + "s.socket": socket})
				must(t, e.run("on", "-y", "a"))
				next := map[string]string{in.dir + "s.service": service + "WantedBy=graphical.target\n", in.dir + "s.socket": socket + "Also=s.service\n"}
				if args[0] == "apply" {
					e.module("a", unitList(kind, "s.socket"), next)
				} else {
					e.module("c", "conflicts = [\"a\"]\n"+unitList(kind, "s.socket"), next)
				}
				must(t, e.run(args...))
				e.hasLinks(in.user, "graphical.target.wants/s.service", "sockets.target.wants/s.socket")
				e.nothingToDo()
			})
		}
	}
}

// Like systemctl disable, arcus leaves what is behind a linked directory alone:
// here the link of s.service that stays.
func TestUnitLinksInALinkedDirectory(t *testing.T) {
	e := newEnv(t)
	e.sys.RealSystemctl()
	list := unitList("system", "s.service")
	e.module("a", list, map[string]string{unitEtc + "s.service": wanted + "WantedBy=graphical.target\n"})
	must(t, e.run("on", "-y", "a"))
	dir := filepath.Join(e.root, "etc/systemd/system/graphical.target.wants")
	must(t, os.RemoveAll(dir))
	must(t, os.Symlink("multi-user.target.wants", dir))
	e.module("a", list, map[string]string{unitEtc + "s.service": wanted})
	must(t, e.run("apply", "-y"))
	e.hasLinks(false, "graphical.target.wants", "multi-user.target.wants/s.service")
	e.nothingToDo()
}

// Root removes the links that were shown, though by then the files may not lead to
// the unit any more.
func TestRootRemovesTheShownUnitLinks(t *testing.T) {
	e := newEnv(t)
	e.sys.RealSystemctl()
	e.systemUnit("s.service", wanted+"Also=q.service\n", 0o644)
	e.module("b", unitList("system", "s.service"), nil)
	e.module("a", "", map[string]string{unitEtc + "q.service": wanted + "WantedBy=graphical.target\n"})
	must(t, e.run("on", "-y", "a"))
	must(t, e.run("on", "-y", "b"))
	e.module("a", "[packages]\npacman = [\"foo\"]\n", map[string]string{unitEtc + "q.service": wanted})
	must(t, e.onStage(plan.Packages, nil, func() { e.systemUnit("s.service", wanted, 0o644) }, "apply", "-y"))
	e.planned("root  remove links of system units that their new files don't ask for: graphical.target.wants/q.service", true)
	e.hasLinks(false, "multi-user.target.wants/q.service", "multi-user.target.wants/s.service")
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

	// Once it is there, it doesn't matter to another unit.
	e.module("over", "", map[string]string{unitConfig + "s.service": wanted + "WantedBy=over.target\nAlso=q.socket\n"})
	must(t, e.run("on", "-y", "over"))
	must(t, e.run("off", "-y", "over"))
	e.hasLinks(true, "multi-user.target.wants/s.service", "old.target.wants/q.socket", "q.socket", "sockets.target.wants/q.socket")
	e.nothingToDo()
}

// The user can't read the old file, so the plan doesn't show the links that only
// that one asked for. Root can, and leaves them alone.
func TestRootRemovesOnlyShownUnitLinks(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	e := newEnv(t)
	e.sys.RealSystemctl()
	list := unitList("system", "s.service")
	e.module("a", list, map[string]string{unitEtc + "s.service": wanted})
	must(t, e.run("on", "-y", "a"))
	unit := filepath.Join(e.root, "etc/systemd/system/s.service")
	must(t, os.Chmod(unit, 0))
	e.module("a", list, map[string]string{unitEtc + "s.service": service + "WantedBy=graphical.target\n"})
	must(t, e.onStage(plan.SystemSetup, func() { must(t, os.Chmod(unit, 0o644)) }, nil, "apply", "-y"))
	if strings.Contains(e.out.String(), "remove links") {
		t.Errorf("the plan knows the links:\n%s", e.out.String())
	}
	e.hasLinks(false, "graphical.target.wants/s.service", "multi-user.target.wants/s.service")
}

// A unit that the module going off lists too is disabled. If the two name each
// other in Also=, that would take s.service along, and enabling it again by its old
// file would bring the link of s.socket back. So only that link goes, later on.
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
				e.planned(who+"  disable "+scopeName(user)+" units of a: s.socket", also == "")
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

// A module can bring the link of a unit too, from its home/ tree or with [links].
func TestUnitLinksOfAModuleStay(t *testing.T) {
	const multi, graphical = "multi-user.target.wants/s.service", "graphical.target.wants/s.service"
	for _, links := range []bool{false, true} {
		t.Run(map[bool]string{true: "[links]", false: "home/"}[links], func(t *testing.T) {
			e := newEnv(t)
			e.sys.RealSystemctl()
			list := unitList("user", "s.service")
			if links {
				e.writeUnit("home/u/src", "s.service", wanted)
				e.module("l", "[links]\n\".config/systemd/user/"+graphical+"\" = \"src/s.service\"\n", nil)
			} else {
				e.module("l", "", map[string]string{unitConfig + graphical: wanted})
			}
			e.module("a", list, map[string]string{unitConfig + "s.service": wanted})
			must(t, e.run("on", "-y", "l"))
			must(t, e.run("on", "-y", "a"))
			for _, content := range []string{wanted + "WantedBy=graphical.target\n", wanted} {
				e.module("a", list, map[string]string{unitConfig + "s.service": content})
				must(t, e.run("apply", "-y"))
				e.hasLinks(true, graphical, multi)
				e.nothingToDo()
			}
		})
	}
	// The link that a module brought goes in the run in which [Install] asks for it.
	for _, links := range []bool{false, true} {
		t.Run(map[bool]string{true: "[links], goes", false: "home/, goes"}[links], func(t *testing.T) {
			e := newEnv(t)
			e.sys.RealSystemctl()
			list := unitList("user", "s.service")
			e.writeUnit("home/u/src", "s.service", wanted)
			if links {
				e.module("l", "[links]\n\".config/systemd/user/"+graphical+"\" = \"src/s.service\"\n", nil)
			} else {
				e.module("l", "", map[string]string{unitConfig + graphical: wanted})
			}
			e.module("a", list, map[string]string{unitConfig + "s.service": wanted})
			must(t, e.run("on", "-y", "l"))
			must(t, e.run("on", "-y", "a"))
			e.module("a", list, map[string]string{unitConfig + "s.service": service + "WantedBy=graphical.target\n"})
			must(t, e.run("off", "-y", "l"))
			e.hasLinks(true, graphical)
			e.nothingToDo()
		})
	}
	t.Run("home/, comes", func(t *testing.T) {
		e := newEnv(t)
		e.sys.RealSystemctl()
		list := unitList("user", "s.service")
		e.module("a", list, map[string]string{unitConfig + "s.service": wanted})
		e.module("l", "", map[string]string{unitConfig + graphical: wanted})
		must(t, e.run("on", "-y", "a"))
		e.module("a", list, map[string]string{unitConfig + "s.service": wanted + "WantedBy=graphical.target\n"})
		must(t, e.run("on", "-y", "l"))
		e.hasLinks(true, graphical, multi)
		// Enabling s.service again would replace it.
		if got, err := os.Readlink(filepath.Join(e.root, "home/u/.config/systemd/user", graphical)); !strings.Contains(got, "/modules/l/") {
			t.Errorf("the link leads to %q, not into the module: %v", got, err)
		}
		e.nothingToDo()
	})
	t.Run("home/, in the same run", func(t *testing.T) {
		e := newEnv(t)
		e.sys.RealSystemctl()
		list := unitList("user", "s.service")
		e.module("a", list, map[string]string{unitConfig + "s.service": wanted + "WantedBy=graphical.target\n"})
		e.module("l", "", map[string]string{unitConfig + graphical: wanted})
		must(t, e.run("on", "-y", "a"))
		e.module("a", list, map[string]string{unitConfig + "s.service": wanted})
		must(t, e.run("on", "-y", "l"))
		// The old one is kept like any file that a layer covers.
		e.hasLinks(true, graphical, "graphical.target.wants/.arcus/s.service/orig", multi)
		e.nothingToDo()
	})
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

	for _, user := range []bool{false, true} {
		t.Run("a package brings its file, and another unit names it, "+scopeName(user), func(t *testing.T) {
			e := newEnv(t)
			e.sys.RealSystemctl()
			_, dir, lib, _ := scope(user)
			kind := scopeName(user)
			e.writeUnit(lib, "t.service", also)
			e.module("b", unitList(kind, "t.service"), nil)
			e.module("a", unitList(kind, "s.service"), map[string]string{dir + "s.service": also, dir + "s.socket": socket})
			e.module("c", "conflicts = [\"a\"]\n[packages]\npacman = [\"foo\"]\n"+unitList(kind, "s.service"), map[string]string{dir + "s.service": wanted})
			must(t, e.run("on", "-y", "a"))
			must(t, e.run("on", "-y", "b"))
			must(t, e.onStage(plan.Packages, nil, func() { e.writeUnit(lib, "s.socket", socket) }, "on", "-y", "c"))
			e.hasLinks(user, multi, "multi-user.target.wants/t.service", sock)
			e.nothingToDo()
		})
	}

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
