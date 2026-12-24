package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/grunclepug/arcus/internal/state"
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
