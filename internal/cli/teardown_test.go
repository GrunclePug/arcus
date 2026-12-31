package cli

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/grunclepug/arcus/internal/layer"
	"github.com/grunclepug/arcus/internal/plan"
	"github.com/grunclepug/arcus/internal/state"
	"github.com/grunclepug/arcus/internal/system"
)

// Before 0.19.0 a package could be recorded as a repository package and as an
// own build at once. Releasing both removes it once and forgets both.
func TestOffRemovesAPackageOwnedTwiceOnce(t *testing.T) {
	for _, tc := range []struct {
		name           string
		packages, deps []string
		requires       []string
		pacman         []string // recorded besides the own build foo
	}{
		{"recorded twice", []string{"foo"}, nil, nil, []string{"foo"}},
		{"recorded twice, among others", []string{"foo", "app"}, nil, nil, []string{"app", "foo"}},
		{"needed by a package that goes first", []string{"foo", "app"}, nil, []string{"app foo"}, []string{"app", "foo"}},
		{"taken along as a dependency", []string{"foo", "app"}, []string{"foo"}, []string{"app foo"}, []string{"app"}},
		{"needed by one that stays", []string{"foo", "app"}, nil, []string{"app foo"}, []string{"foo"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			t.Setenv("XDG_CACHE_HOME", "")
			e.module("a", "[packages]\nlocal = [\"foo\"]\n", map[string]string{
				"pkg/foo/PKGBUILD": "pkgname=foo\npkgver=1\npkgrel=1\n",
			})
			must(t, e.run("on", "-y", "a"))
			st := e.state(true)
			st.Own(state.Pacman, "a", tc.pacman)
			must(t, st.Save(filepath.Join(e.root, "var/lib/arcus/state.json")))
			e.sys.SetPackages(tc.packages...)
			e.sys.SetDeps(tc.deps...)
			e.sys.SetRequires(tc.requires...)

			must(t, e.run("off", "-y", "a"))
			if slices.Contains(tc.pacman, "app") || len(tc.requires) == 0 {
				lacks(t, e.sys.Packages(), "foo", "app")
			} else {
				contains(t, e.sys.Packages(), "foo", "app")
				contains(t, e.sys.Deps(), "foo")
			}
			if st := e.state(true); len(st.Owned) != 0 || len(st.Built) != 0 {
				t.Errorf("still recorded: owned=%v built=%v", st.Owned, st.Built)
			}
			e.nothingToDo()
		})
	}
}

// Repository packages and own builds that need each other, either way round,
// go together: pacman removes neither first.
func TestOffRemovesRepositoryPackagesWithOwnBuilds(t *testing.T) {
	for _, tc := range []struct {
		name, packages string
		others         []string // installed besides, all as dependencies but stay
		requires       []string
		left, kept     []string // what stays, and what the plan says stays
	}{
		{"own build that a repository package needs", `pacman = ["app"]`, nil, []string{"app foo"}, nil, nil},
		{"repository package that an own build needs", `pacman = ["lib"]`, nil, []string{"foo lib"}, nil, nil},
		{"both ways", `pacman = ["app", "lib"]`, nil, []string{"app foo", "foo lib"}, nil, nil},
		{"through a dependency", `pacman = ["app"]`, []string{"mid"}, []string{"app mid", "mid foo"}, nil, nil},
		{"through an AUR package", "pacman = [\"app\"]\naur = [\"mid\"]", nil, []string{"app mid", "mid foo"}, nil, []string{"mid"}},
		{"needed by one that stays", `pacman = ["app", "lib"]`, []string{"stay"}, []string{"app foo", "foo lib", "stay foo"}, []string{"foo", "lib", "stay"}, []string{"foo", "lib"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			t.Setenv("XDG_CACHE_HOME", "")
			e.module("a", "[packages]\nlocal = [\"foo\"]\n"+tc.packages+"\n", map[string]string{
				"pkg/foo/PKGBUILD": "pkgname=foo\npkgver=1\npkgrel=1\n",
			})
			must(t, e.run("on", "-y", "a"))
			e.sys.SetPackages(append(e.sys.Packages(), tc.others...)...)
			e.sys.SetDeps(slices.DeleteFunc(slices.Clone(tc.others), func(n string) bool { return n == "stay" })...)
			e.sys.SetRequires(tc.requires...)

			must(t, e.run("off", "-y", "a"))
			for _, n := range []string{"app", "foo", "lib", "mid"} {
				if got := strings.Contains(e.out.String(), "= "+n+": needed by"); got != slices.Contains(tc.kept, n) {
					t.Errorf("the plan keeps %s: %v, want %v:\n%s", n, got, !got, e.out.String())
				}
			}
			if got := e.sys.Packages(); !slices.Equal(got, tc.left) {
				t.Errorf("installed: %v, want %v", got, tc.left)
			}
			for _, system := range []bool{true, false} {
				if st := e.state(system); len(st.Owned) != 0 || len(st.Built) != 0 {
					t.Errorf("still recorded: owned=%v built=%v", st.Owned, st.Built)
				}
			}
			e.nothingToDo()
		})
	}
}

// A removal takes the dependencies along that nothing else needs, but never one
// that a module still lists, or a protected one, however it was marked.
func TestOffLeavesListedDependencies(t *testing.T) {
	for _, tc := range []struct {
		name, a, b string
		deps       []string // of these, lib is what b lists
		requires   []string
	}{
		{"both repository packages", `pacman = ["app"]`, `pacman = ["lib"]`, []string{"lib"}, []string{"app lib"}},
		{"AUR package needs it", `aur = ["app"]`, `pacman = ["lib"]`, []string{"lib"}, []string{"app lib"}},
		{"AUR package is needed", `pacman = ["app"]`, `aur = ["lib"]`, []string{"lib"}, []string{"app lib"}},
		{"both AUR packages", `aur = ["app"]`, `aur = ["lib"]`, []string{"lib"}, []string{"app lib"}},
		{"through a dependency", `aur = ["app"]`, `pacman = ["lib"]`, []string{"lib", "mid"}, []string{"app mid", "mid lib"}},
		{"after an AUR package that stays until then", "aur = [\"foo\"]\npacman = [\"app\"]", `pacman = ["lib"]`, []string{"lib"}, []string{"app foo", "foo lib"}},
		{"needs a package that goes", "aur = [\"app\"]\npacman = [\"foo\"]", `pacman = ["lib"]`, []string{"lib"}, []string{"app lib", "lib foo"}},
		{"needs an AUR package that goes", `aur = ["app", "foo"]`, `pacman = ["lib"]`, []string{"lib"}, []string{"app lib", "lib foo"}},
		{"protected", `pacman = ["app"]`, ``, []string{"lib"}, []string{"app lib"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.module("a", "[packages]\n"+tc.a+"\n", nil)
			e.module("b", "[packages]\n"+tc.b+"\n", nil)
			if tc.b == "" {
				must(t, os.WriteFile(filepath.Join(e.home, ".config/arcus/config.toml"), []byte("protected = [\"lib\"]\n"), 0o644))
			}
			must(t, e.run("on", "-y", "b"))
			must(t, e.run("on", "-y", "a"))
			for _, n := range tc.deps {
				if !slices.Contains(e.sys.Packages(), n) {
					e.sys.SetPackages(append(e.sys.Packages(), n)...)
				}
			}
			e.sys.SetDeps(tc.deps...)
			e.sys.SetRequires(tc.requires...)

			must(t, e.run("off", "-y", "a"))
			if out := e.out.String(); !strings.Contains(out, "root  mark as explicitly installed, so that no removal takes them along: lib\n") {
				t.Errorf("the plan doesn't say what happens to lib:\n%s", out)
			}
			left := []string{"lib"}
			if slices.Contains(tc.requires, "lib foo") {
				left = []string{"foo", "lib"} // lib needs it
			}
			if got := e.sys.Packages(); !slices.Equal(got, left) {
				t.Errorf("installed: %v, want %v", got, left)
			}
			if got, want := e.sys.Deps(), left[:len(left)-1]; !slices.Equal(got, want) {
				t.Errorf("dependencies: %v, want %v", got, want)
			}
			e.nothingToDo()
			must(t, e.run("doctor"))
		})
	}
}

// What an AUR removal takes along is planned for: the packages of the module
// that only a dependency of it needed go in the same run, and those that went
// with it are only forgotten.
func TestOffPlansForWhatAnAURRemovalTakesAlong(t *testing.T) {
	for _, tc := range []struct {
		name           string
		packages, deps []string
		requires       []string
		plan           string // a line of it
	}{
		{"needed by a dependency", []string{"app", "helper", "lib"}, []string{"lib"}, []string{"app lib", "lib helper"}, "root  remove packages: helper\n"},
		{"needed by a chain of them", []string{"app", "helper", "lib", "mid"}, []string{"lib", "mid"}, []string{"app mid", "mid lib", "lib helper"}, "root  remove packages: helper\n"},
		{"needed by dependencies that need each other", []string{"app", "helper", "lib", "mid"}, []string{"lib", "mid"}, []string{"app mid", "mid lib", "lib mid", "lib helper"}, "root  remove packages: helper\n"},
		{"needed by a dependency that stays", []string{"app", "helper", "lib", "stay"}, []string{"lib"}, []string{"app lib", "lib helper", "stay lib"}, "        = helper: needed by lib\n"},
		{"itself a dependency", []string{"app", "helper"}, []string{"helper"}, []string{"app helper"}, "        - with the dependencies nothing else needs: helper\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.module("a", "[packages]\naur = [\"app\"]\npacman = [\"helper\"]\n", nil)
			must(t, e.run("on", "-y", "a"))
			e.sys.SetPackages(tc.packages...)
			e.sys.SetDeps(tc.deps...)
			e.sys.SetRequires(tc.requires...)

			must(t, e.run("off", "-y", "a"))
			if out := e.out.String(); !strings.Contains(out, tc.plan) {
				t.Errorf("the plan lacks %q:\n%s", tc.plan, out)
			}
			var left []string
			if slices.Contains(tc.packages, "stay") {
				left = []string{"helper", "lib", "stay"}
			}
			if got := e.sys.Packages(); !slices.Equal(got, left) {
				t.Errorf("installed: %v, want %v", got, left)
			}
			for _, system := range []bool{true, false} {
				if st := e.state(system); len(st.Owned) != 0 {
					t.Errorf("still recorded: %v", st.Owned)
				}
			}
			e.nothingToDo()
		})
	}
}

// A removal that fails leaves the packages of the module as they were, so they
// aren't marked as dependencies while it's still on.
func TestFailedRemovalMarksNothing(t *testing.T) {
	for _, tc := range []struct{ kind, tool string }{{"pacman", "pacman"}, {"aur", "yay"}} {
		t.Run(tc.kind, func(t *testing.T) {
			e := newEnv(t)
			e.module("a", "[packages]\n"+tc.kind+" = [\"app\", \"lib\"]\n", nil)
			must(t, e.run("on", "-y", "a"))
			e.sys.SetPackages("app", "lib", "stay")
			e.sys.SetRequires("stay lib")

			e.sys.Fail(tc.tool + " -Rns")
			if err := e.run("off", "-y", "a"); err == nil {
				t.Fatal("off succeeded")
			}
			if got := e.sys.Deps(); len(got) != 0 {
				t.Errorf("marked as dependencies: %v", got)
			}
			e.nothingToDo()

			e.sys.Fail("")
			must(t, e.run("off", "-y", "a"))
			if got, deps := e.sys.Packages(), e.sys.Deps(); !slices.Equal(got, []string{"lib", "stay"}) || !slices.Equal(deps, []string{"lib"}) {
				t.Errorf("installed %v, of these dependencies %v", got, deps)
			}
			e.nothingToDo()
		})
	}
}

// What stops a lower layer from going off stops the redeploy before the layers
// above it are off.
func TestRestackChecksEveryLayerFirst(t *testing.T) {
	for _, half := range []struct {
		name, tree, live string
		system           bool
	}{
		{"home", "home", "home/u", false},
		{"system", "system/etc", "etc", true},
	} {
		for _, tc := range []struct {
			name    string
			block   func(t *testing.T, dir string)
			want    string
			byForce bool // -f moves it aside
		}{
			{"replaced file", func(t *testing.T, dir string) {
				p := filepath.Join(dir, "app/a")
				must(t, os.Remove(p))
				must(t, os.WriteFile(p, []byte("mine"), 0o644))
			}, "use -f", true},
			{"replaced file below another layer's", func(t *testing.T, dir string) {
				p := filepath.Join(dir, ".arcus/both/a")
				must(t, os.Remove(p))
				must(t, os.WriteFile(p, []byte("mine"), 0o644))
			}, "use -f", true},
			{"directory moved and linked back", func(t *testing.T, dir string) {
				must(t, os.Rename(filepath.Join(dir, "app"), filepath.Join(dir, "moved")))
				must(t, os.Symlink("moved", filepath.Join(dir, "app")))
			}, "app", false},
			{"backup directory moved and linked back", func(t *testing.T, dir string) {
				must(t, os.Rename(filepath.Join(dir, "sub/.arcus"), filepath.Join(dir, "moved")))
				must(t, os.Symlink("../moved", filepath.Join(dir, "sub/.arcus")))
			}, ".arcus", false},
			{"backup's directory is read-only", func(t *testing.T, dir string) {
				bucket := filepath.Join(dir, "sub/.arcus/orig")
				must(t, os.Chmod(bucket, 0o555))
				t.Cleanup(func() { _ = os.Chmod(bucket, 0o755) })
			}, "orig", false},
		} {
			t.Run(half.name+", "+tc.name, func(t *testing.T) {
				if tc.name == "backup's directory is read-only" && os.Geteuid() == 0 {
					t.Skip("root bypasses file mode bits")
				}
				e := newEnv(t)
				live := filepath.Join(e.root, half.live)
				must(t, os.MkdirAll(filepath.Join(live, "app"), 0o755))
				must(t, os.MkdirAll(filepath.Join(live, "sub"), 0o755))
				must(t, os.WriteFile(filepath.Join(live, "sub/orig"), []byte("ORIGINAL"), 0o644))
				files := func(name string, paths ...string) map[string]string {
					m := map[string]string{}
					for _, p := range paths {
						m[half.tree+"/"+p] = name
					}
					return m
				}
				e.module("a", "", files("a", "both", "app/a", "sub/orig"))
				e.module("b", "", files("b", "both", "b"))
				must(t, e.run("on", "-y", "a"))
				must(t, e.run("on", "-y", "b"))
				tc.block(t, live)
				before := e.snapshot()

				e.module("a", "", files("a", "new")) // so a has to be redeployed
				if err := e.run("apply", "-y"); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("apply = %v, want it to name %q", err, tc.want)
				}
				if got := e.state(half.system).Modules; !slices.Equal(got, []string{"a", "b"}) {
					t.Errorf("layers = %v, want both still on", got)
				}
				if got := e.read(half.live + "/both"); got != "b" {
					t.Errorf("both = %q, want b's", got)
				}
				assertSame(t, before, e.snapshot())

				err := e.run("apply", "-y", "-f")
				if !tc.byForce {
					if err == nil || !strings.Contains(err.Error(), tc.want) {
						t.Fatalf("apply -f = %v, want it to name %q", err, tc.want)
					}
					assertSame(t, before, e.snapshot())
					return
				}
				must(t, err)
				if got := e.read(half.live + "/new"); got != "a" {
					t.Errorf("new = %q, want a redeployed", got)
				}
				must(t, e.run("doctor"))
				e.nothingToDo()
			})
		}
	}
}

// A file edited since it was deployed stops every command that would remove it
// before anything changes and before it asks, whichever half it's in.
func TestEditedFileRefusesInThePlan(t *testing.T) {
	const manifest = "[units]\nuser = [\"half.service\"]\nsystem = [\"half.service\"]\n"
	const unit, conf, rc = "home/u/.config/systemd/user/half.service", "etc/half.conf", "home/u/.halfrc"
	files := map[string]string{
		"home/.config/systemd/user/half.service": "[Install]\nWantedBy=default.target\n",
		"home/.halfrc":                           "rc",
		"system/etc/half.conf":                   "conf",
		"system/etc/other.conf":                  "other",
	}
	for _, edited := range [][]string{{unit}, {rc}, {conf}, {unit, conf}} {
		for _, tc := range []struct {
			name    string
			prepare func(e *env)
			args    []string
			force   []string // what gets past it
		}{
			{"off", nil, []string{"off", "half"}, []string{"off", "-y", "-f", "half"}},
			{"apply without it", func(e *env) {
				must(e.t, os.WriteFile(e.hostPath(), []byte("modules = [\"above\"]\n"), 0o644))
			}, []string{"apply"}, []string{"apply", "-y", "-f"}},
			{"apply redeploys it", func(e *env) {
				e.module("half", manifest, map[string]string{"home/.new": "new", "system/etc/new.conf": "new"})
			}, []string{"apply"}, []string{"apply", "-y", "-f"}},
			{"on swaps it out", func(e *env) {
				e.module("rival", "conflicts = [\"half\"]\n", map[string]string{"home/.rival": "rival"})
			}, []string{"on", "rival"}, []string{"off", "-y", "-f", "half"}},
		} {
			t.Run(tc.name+", "+strings.Join(edited, " and "), func(t *testing.T) {
				e := newEnv(t)
				e.module("half", manifest, files)
				e.module("above", "", map[string]string{"home/.above": "above", "system/etc/half.conf": "above's"})
				must(t, e.run("on", "-y", "half"))
				must(t, e.run("on", "-y", "above"))
				// Another layer is above, so half's own half.conf is below it.
				at := func(rel string) string {
					if rel == conf {
						rel = "etc/.arcus/half.conf/half"
					}
					return filepath.Join(e.root, rel)
				}
				for _, rel := range edited {
					must(t, os.Remove(at(rel)))
					must(t, os.WriteFile(at(rel), []byte("mine"), 0o644))
				}
				if tc.prepare != nil {
					tc.prepare(e)
				}
				before, hostFile, sudos := e.snapshot(), e.read("home/u/.local/state/arcus/host.toml"), e.sudos

				for _, how := range []string{"", "-n", "-y"} {
					args := slices.Clone(tc.args)
					if how != "" {
						args = slices.Insert(args, 1, how)
					}
					e.out.Reset()
					err := e.app("y\n").run(args)
					if !errors.Is(err, layer.ErrForeign) {
						t.Fatalf("%v = %v, want a refusal", args, err)
					}
					for _, rel := range edited {
						if !strings.Contains(err.Error(), at(rel)) {
							t.Errorf("%v = %v, want it to name %s", args, err, at(rel))
						}
					}
					if strings.Contains(e.out.String(), "Proceed?") {
						t.Errorf("%v asked first:\n%s", args, e.out.String())
					}
				}
				assertSame(t, before, e.snapshot())
				if got := e.read("home/u/.local/state/arcus/host.toml"); got != hostFile || e.sudos != sudos {
					t.Errorf("host file = %q, want %q; %d sudo calls", got, hostFile, e.sudos-sudos)
				}
				contains(t, e.sys.Units(true), "half.service")
				contains(t, e.sys.Units(false), "half.service")

				must(t, e.run(tc.force...))
				for _, rel := range edited {
					aside := filepath.Join(filepath.Dir(rel), ".arcus", filepath.Base(rel), "foreign")
					if got := e.read(aside); got != "mine" {
						t.Errorf("%s = %q, want the edited file", aside, got)
					}
				}
				if got := e.read(conf); got != "above's" {
					t.Errorf("%s = %q, want the layer above untouched", conf, got)
				}
				if tc.name == "on swaps it out" {
					must(t, e.run("on", "-y", "rival"))
				}
				must(t, e.run("doctor"))
				e.nothingToDo()
			})
		}
	}
}

// Only the layers that go off are checked.
func TestEditedFileOfALayerThatStays(t *testing.T) {
	e := newEnv(t)
	for _, m := range []string{"a", "b"} {
		e.module(m, "", map[string]string{"home/." + m: m, "system/etc/" + m + ".conf": m})
		must(t, e.run("on", "-y", m))
	}
	must(t, os.Remove(filepath.Join(e.home, ".a")))
	must(t, os.WriteFile(filepath.Join(e.home, ".a"), []byte("mine"), 0o644))
	must(t, os.WriteFile(filepath.Join(e.root, "etc/a.conf"), []byte("mine"), 0o644))

	e.module("b", "", map[string]string{"home/.new": "b", "system/etc/new.conf": "b"})
	must(t, e.run("apply", "-y"))
	must(t, e.run("off", "-y", "b"))
	if rc, conf := e.read("home/u/.a"), e.read("etc/a.conf"); rc != "mine" || conf != "mine" {
		t.Errorf(".a = %q, a.conf = %q, want the edited files", rc, conf)
	}
}

// A file edited while the steps run stops the redeploy before any layer is off.
func TestEditedFileDuringTheRun(t *testing.T) {
	e := newEnv(t)
	for _, m := range []string{"a", "b"} {
		e.module(m, "", map[string]string{"home/." + m: m, "system/etc/" + m + ".conf": m})
		must(t, e.run("on", "-y", m))
	}
	e.module("a", "", map[string]string{"home/.new": "a", "system/etc/new.conf": "a"})
	err := e.onStage(plan.SystemSetup, nil, func() {
		must(t, os.Remove(filepath.Join(e.home, ".a")))
		must(t, os.WriteFile(filepath.Join(e.home, ".a"), []byte("mine"), 0o644))
	}, "apply", "-y")
	if !errors.Is(err, layer.ErrForeign) || !strings.Contains(err.Error(), "user setup steps failed (already done: system setup): ") {
		t.Errorf("apply = %v, want a refusal that says what was done", err)
	}
	if got := e.state(false).Modules; !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("home layers = %v, want both still on", got)
	}
	if got := e.read("home/u/.b"); got != "b" {
		t.Errorf(".b = %q, want it still deployed", got)
	}
}

// Root looks at what only it can read before anything is turned off.
func TestEditedFileThatOnlyRootReads(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file mode bits")
	}
	e := newEnv(t)
	const manifest = "groups = [\"video\"]\n[units]\nuser = [\"m.service\"]\nsystem = [\"m.service\"]\n"
	e.module("m", manifest, map[string]string{
		"home/.mrc": "rc", "system/etc/private/a.conf": "a", "system/etc/b.conf": "b",
	})
	must(t, e.run("on", "-y", "m"))
	private := filepath.Join(e.root, "etc/private")
	must(t, os.WriteFile(filepath.Join(private, "a.conf"), []byte("mine"), 0o644))
	run := e.closed(private)

	err := run("off", "-y", "m")
	if !errors.Is(err, layer.ErrForeign) {
		t.Fatalf("off = %v, want a refusal", err)
	}
	if !strings.Contains(err.Error(), filepath.Join(private, "a.conf")) || strings.Contains(err.Error(), "already done") {
		t.Errorf("off = %v, want the file named and nothing done", err)
	}
	if got := e.read("home/u/.mrc"); got != "rc" {
		t.Errorf(".mrc = %q, want it still deployed", got)
	}
	contains(t, e.sys.Units(true), "m.service")
	contains(t, e.sys.Units(false), "m.service")
	contains(t, e.sys.Groups(), "video")
	if got := e.read("etc/b.conf"); got != "b" {
		t.Errorf("b.conf = %q, want it still deployed", got)
	}

	// A redeploy comes after the packages, but stops before them.
	for _, from := range []string{"pacman", "aur", "local"} {
		e.module("m", manifest+"[packages]\n"+from+" = [\"foo\"]\n", map[string]string{"system/etc/b.conf": "new", "pkg/foo/PKGBUILD": "pkgname=foo\npkgver=1\npkgrel=1\n"})
		if err := run("apply", "-y"); !errors.Is(err, layer.ErrForeign) || strings.Contains(err.Error(), "already done") {
			t.Errorf("%s: apply = %v, want a refusal with nothing done", from, err)
		}
		lacks(t, e.sys.Packages(), "foo")
	}
	if n := e.count("makepkg --"); n != 0 {
		t.Errorf("built %d times, want no build", n)
	}

	must(t, run("off", "-y", "-f", "m"))
	must(t, os.Chmod(private, 0o755))
	if got := e.read("etc/private/.arcus/a.conf/foreign"); got != "mine" {
		t.Errorf("aside = %q, want the edited file", got)
	}
	lacks(t, e.sys.Units(false), "m.service")
	e.nothingToDo()
}

// closed closes path to all but the root half of the commands that it returns a
// function for.
func (e *env) closed(path string) func(args ...string) error {
	must(e.t, os.Chmod(path, 0))
	e.t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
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

// A unit linked from a directory that only root can enter works like any other, whether
// a module lists it or not.
func TestUnitFromAClosedDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file mode bits")
	}
	for _, install := range []string{"WantedBy=multi-user.target\n", "Alias=al.service\n", "Also=o.service\n"} {
		t.Run(install, func(t *testing.T) {
			e := newEnv(t)
			e.sys.RealSystemctl()
			e.systemUnit("o.service", wanted, 0o644)
			e.writeUnit("opt/p", "x.service", service+install)
			must(t, (&system.Runner{}).Enable(false, []string{"/opt/p/x.service"}, false))
			e.module("x", unitList("system", "x.service"), map[string]string{"home/.xrc": "x"})
			e.module("m", unitList("system", "o.service"), map[string]string{"home/.mrc": "m"})
			run := e.closed(filepath.Join(e.root, "opt/p"))
			links := e.unitLinks(false)
			for _, args := range []string{"on -y m", "off -y m", "on -y x", "on -y m", "off -y m"} {
				must(t, run(strings.Fields(args)...))
			}
			e.hasLinks(false, links...)
			if !strings.HasPrefix(install, "Also") { // which apply enables every time
				e.nothingToDo()
			}
			must(t, run("off", "-y", "x"))
			e.hasLinks(false)
		})
	}
}
