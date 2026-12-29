package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/grunclepug/arcus/internal/state"
)

func useApt(e *env) {
	e.t.Helper()
	must(e.t, os.WriteFile(filepath.Join(e.root, "etc/os-release"), []byte("ID=debian\n"), 0o644))
}

func TestAptOwnership(t *testing.T) {
	e := newEnv(t)
	useApt(e)
	e.sys.SetPackages("apt", "adopted", "unrelated")
	e.sys.SetDeps("adopted")
	e.module("first", "[packages]\napt = ['adopted', 'shared', 'single']\n", nil)
	e.module("second", "[packages]\napt = ['shared']\n", nil)

	must(t, e.run("plan", "first"))
	for _, line := range []string{
		"mark the packages to take over as explicitly installed: adopted",
		"take over apt packages for first (already there): adopted",
		"install apt packages for first: shared single",
	} {
		if !strings.Contains(e.out.String(), line) {
			t.Fatalf("missing %q in:\n%s", line, e.out.String())
		}
	}
	must(t, e.run("on", "-y", "first"))
	must(t, e.run("on", "-y", "second"))
	if deps := e.sys.Deps(); len(deps) != 0 {
		t.Fatalf("adopted package is still automatic: %v", deps)
	}
	must(t, e.run("off", "-y", "first"))
	got := e.sys.Packages()
	if want := []string{"apt", "shared", "unrelated"}; !slices.Equal(got, want) {
		t.Fatalf("installed = %v, want %v", got, want)
	}
	st, err := state.Load(filepath.Join(e.root, "var/lib/arcus/state.json"))
	must(t, err)
	if want := []string{"shared"}; !slices.Equal(st.Owned[state.Apt]["second"], want) || len(st.Owned[state.Pacman]) != 0 {
		t.Fatalf("ownership = %v, want shared package owned by second under apt", st.Owned)
	}
	must(t, e.run("off", "-y", "second"))
	if got, want := e.sys.Packages(), []string{"apt", "unrelated"}; !slices.Equal(got, want) {
		t.Fatalf("installed = %v, want %v", got, want)
	}
}

func TestMixedPackages(t *testing.T) {
	for _, apt := range []bool{false, true} {
		label := "pacman"
		if apt {
			label = "apt"
		}
		t.Run(label, func(t *testing.T) {
			e := newEnv(t)
			if apt {
				useApt(e)
			}
			files := map[string]string{
				"home/.test":              "contents",
				"pkg/local-tool/PKGBUILD": "pkgname=local-tool\npkgver=1\npkgrel=1\n",
			}
			e.module("mixed", "[packages]\npacman = ['arch-tool']\naur = ['aur-tool']\nlocal = ['local-tool']\napt = ['deb-tool']\n", files)
			want := []string{"arch-tool", "aur-tool", "local-tool"}
			if apt {
				want = []string{"deb-tool"}
			}
			for _, args := range [][]string{{"plan", "mixed"}, {"ls"}} {
				must(t, e.run(args...))
				if strings.Contains(e.out.String(), " = mixed:") {
					t.Fatalf("%s unexpectedly noted shared module mixed:\n%s", args[0], e.out.String())
				}
			}
			must(t, e.run("on", "-y", "mixed"))
			if strings.Contains(e.out.String(), " = mixed:") {
				t.Fatalf("on unexpectedly noted shared module mixed:\n%s", e.out.String())
			}
			if got := e.sys.Packages(); !slices.Equal(got, want) {
				t.Fatalf("installed = %v, want %v", got, want)
			}
			data, err := os.ReadFile(filepath.Join(e.home, ".test"))
			must(t, err)
			if string(data) != "contents" {
				t.Fatalf("home file = %q", data)
			}

			// A module listing packages only for the other backend emits a
			// compact note on plan/on, never dumps package names, and stays
			// quiet on ls and steady-state plan/apply/off.
			var otherManifest, wantNote, hiddenPkg string
			if apt {
				otherManifest = "[packages]\npacman = ['arch-only-a']\naur = ['arch-only-b']\n"
				wantNote = "= other-os: no packages.apt (lists packages.pacman, packages.aur)"
				hiddenPkg = "arch-only-a"
			} else {
				otherManifest = "[packages]\napt = ['deb-only-a']\n"
				wantNote = "= other-os: no Arch packages (lists packages.apt)"
				hiddenPkg = "deb-only-a"
			}
			e.module("other-os", otherManifest, nil)
			must(t, e.run("ls"))
			if strings.Contains(e.out.String(), " = other-os:") {
				t.Fatalf("ls should not print skipped-package notes:\n%s", e.out.String())
			}
			must(t, e.run("plan", "other-os"))
			if out := e.out.String(); !strings.Contains(out, wantNote) || strings.Contains(out, hiddenPkg) {
				t.Fatalf("plan other-os:\n%s\nwant %q without %q", out, wantNote, hiddenPkg)
			}
			must(t, e.run("on", "-y", "other-os"))
			if out := e.out.String(); !strings.Contains(out, wantNote) || strings.Contains(out, hiddenPkg) {
				t.Fatalf("on other-os:\n%s\nwant %q without %q", out, wantNote, hiddenPkg)
			}
			for _, args := range [][]string{{"plan"}, {"apply", "-y"}, {"off", "-y", "mixed"}} {
				must(t, e.run(args...))
				if strings.Contains(e.out.String(), " = other-os:") {
					t.Fatalf("%v should not repeat note for unchanged other-os:\n%s", args, e.out.String())
				}
			}
		})
	}
}

func TestAptModuleWithOnlyArchPackages(t *testing.T) {
	e := newEnv(t)
	useApt(e)
	e.module("files", "[packages]\nlocal = ['arch-only']\n", map[string]string{
		"home/.test":             "contents",
		"pkg/arch-only/PKGBUILD": "pkgname=arch-only\npkgver=1\npkgrel=1\n",
	})
	must(t, e.run("on", "-y", "files"))
	if e.sudos != 0 || len(e.sys.Log()) != 0 {
		t.Fatalf("file-only module ran system commands: %v", e.sys.Log())
	}
	if _, err := os.Stat(filepath.Join(e.home, ".test")); err != nil {
		t.Fatal(err)
	}
}

func TestAptRemovalKeepsNeededPackages(t *testing.T) {
	e := newEnv(t)
	useApt(e)
	e.module("first", "[packages]\napt = ['library', 'indirect', 'removable']\n",
		map[string]string{"home/.test": "contents"})
	must(t, e.run("on", "-y", "first"))
	e.sys.SetPackages("consumer", "library", "indirect", "removable")
	e.sys.SetRequires("consumer library", "library indirect")

	must(t, e.run("off", "-y", "first"))
	if got, want := e.sys.Packages(), []string{"consumer", "indirect", "library"}; !slices.Equal(got, want) {
		t.Fatalf("installed = %v, want %v", got, want)
	}
	if got, want := e.sys.Deps(), []string{"indirect", "library"}; !slices.Equal(got, want) {
		t.Fatalf("automatic = %v, want %v", got, want)
	}
	if _, err := os.Lstat(filepath.Join(e.home, ".test")); !os.IsNotExist(err) {
		t.Fatalf("home file should be gone: %v", err)
	}
	if got := e.state(true).Owned[state.Apt]; len(got) != 0 {
		t.Fatalf("released ownership = %v", got)
	}
}

func TestAptUnlistedAndClean(t *testing.T) {
	e := newEnv(t)
	useApt(e)
	e.sys.SetPackages("apt", "promoted", "dep", "extra", "foreign:i386", "orphan")
	e.sys.SetDeps("dep", "orphan")
	e.sys.SetRequires("promoted dep")
	e.module("keep", "[packages]\napt = ['promoted']\npacman = ['extra']\n", nil)
	must(t, e.run("on", "-y", "keep"))
	// Simulate promoted becoming automatic after activation so clean must
	// promote it and remove only the unrelated orphan in one pass.
	e.sys.SetDeps("promoted", "dep", "orphan")

	must(t, e.run("doctor"))
	if out := e.out.String(); !strings.Contains(out, "no module lists these and nothing needs them: orphan") ||
		strings.Contains(out, "promoted") || strings.Contains(out, "dep") {
		t.Fatalf("expected only orphan in doctor output:\n%s", out)
	}
	if err := e.run("new", "-unlisted", "capture"); err == nil || !strings.Contains(err.Error(), "only available on Arch") {
		t.Fatalf("new -unlisted on apt: %v", err)
	}
	must(t, e.run("new", "starter"))
	tpl, err := os.ReadFile(filepath.Join(e.home, ".config", "arcus", "modules", "starter", "module.toml"))
	must(t, err)
	if !strings.Contains(string(tpl), "apt    = []") {
		t.Fatalf("module template missing apt list:\n%s", tpl)
	}

	must(t, e.run("clean", "-y"))
	if got, want := e.sys.Packages(), []string{"apt", "dep", "extra", "foreign:i386", "promoted"}; !slices.Equal(got, want) {
		t.Fatalf("installed = %v, want %v", got, want)
	}
	if got, want := e.sys.Deps(), []string{"dep"}; !slices.Equal(got, want) {
		t.Fatalf("deps = %v, want %v", got, want)
	}
	must(t, e.run("clean", "-n"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Fatalf("second clean should be a no-op:\n%s", e.out.String())
	}
	if log := strings.Join(e.sys.Log(), "\n"); strings.Contains(log, "pacman ") {
		t.Fatalf("apt host ran pacman:\n%s", log)
	}
}

func TestAptRefusesUnfinishedDesiredPackages(t *testing.T) {
	e := newEnv(t)
	useApt(e)
	e.module("base", "[packages]\napt = ['editor', 'viewer']\n", nil)
	must(t, e.run("on", "-y", "base"))
	status := filepath.Join(e.sys.Dir, "status")
	must(t, os.WriteFile(status, []byte("editor iF \nviewer iU \n"), 0o644))
	before := e.sudos
	for _, args := range [][]string{{"plan"}, {"apply", "-y"}, {"apply", "-n"}, {"apply", "-n", "--json"}, {"clean", "-y"}} {
		err := e.run(args...)
		if err == nil || !strings.Contains(err.Error(), "editor (iF), viewer (iU)") ||
			!strings.Contains(err.Error(), "sudo dpkg --configure -a") {
			t.Errorf("%v should name the unfinished packages and the recovery command, got %v\n%s", args, err, e.out.String())
		}
	}
	if e.sudos != before {
		t.Fatal("started a root stage while a desired package was unfinished")
	}
	must(t, e.run("status", "--json"))
	var st statusJSON
	must(t, json.Unmarshal(e.out.Bytes(), &st))
	if !strings.Contains(st.Plan.Error, "editor (iF), viewer (iU)") {
		t.Errorf("status has the plan %+v", st.Plan)
	}
	must(t, e.run("status"))
	if out := e.out.String(); !strings.Contains(out, "plan: packages in an unfinished dpkg state: editor (iF), viewer (iU)") {
		t.Errorf("status doesn't name the unfinished packages:\n%s", out)
	}

	// A pending trigger and an unrelated unfinished package are not blockers.
	e.sys.SetPackages("editor", "viewer", "other", "editor:i386")
	must(t, os.WriteFile(status, []byte("editor it \nviewer iW \nother iH \neditor:i386 iF \n"), 0o644))
	must(t, e.run("plan"))
	must(t, e.run("apply", "-y"))
}

func TestAptDoctorUnfinishedAndOff(t *testing.T) {
	e := newEnv(t)
	useApt(e)
	e.module("broken", "[packages]\napt = ['broken-pkg']\n", nil)
	must(t, e.run("on", "-y", "broken"))
	must(t, os.WriteFile(filepath.Join(e.sys.Dir, "status"), []byte("broken-pkg iF \n"), 0o644))

	err := e.run("doctor")
	if err == nil {
		t.Fatalf("expected doctor to report unfinished dpkg state:\n%s", e.out.String())
	}
	out := e.out.String()
	if !strings.Contains(out, "packages in an unfinished dpkg state: broken-pkg (iF)") ||
		!strings.Contains(out, "sudo dpkg --configure -a") ||
		strings.Contains(out, "--fix-broken") {
		t.Fatalf("unexpected doctor output:\n%s", out)
	}
	// doctor -fix must NOT forget ownership of a half-configured package.
	_ = e.run("doctor", "-fix")
	if got := e.state(true).Owned[state.Apt]["broken"]; !slices.Equal(got, []string{"broken-pkg"}) {
		t.Fatalf("doctor -fix dropped unfinished package ownership: %v", got)
	}
	// Half-installed / reinst-required also advises apt-get install --fix-broken.
	must(t, os.WriteFile(filepath.Join(e.sys.Dir, "status"), []byte("broken-pkg iHR\n"), 0o644))
	_ = e.run("doctor")
	if out := e.out.String(); !strings.Contains(out, "broken-pkg (iHR)") || !strings.Contains(out, "sudo apt-get install --fix-broken") {
		t.Fatalf("expected --fix-broken hint for iHR:\n%s", out)
	}
	// Turning the module off still removes the broken package.
	must(t, e.run("off", "-y", "broken"))
	if got := e.sys.Packages(); len(got) != 0 {
		t.Fatalf("installed after off = %v, want empty", got)
	}
}

func TestUnsupportedDistributionRefused(t *testing.T) {
	e := newEnv(t)
	must(t, os.WriteFile(filepath.Join(e.root, "etc/os-release"), []byte("ID=fedora\n"), 0o644))
	if err := e.run("ls"); err == nil || !strings.Contains(err.Error(), `unsupported distribution "fedora"`) {
		t.Fatalf("ls on fedora: %v", err)
	}
}

func TestAptArchOnlyCommands(t *testing.T) {
	e := newEnv(t)
	useApt(e)
	// Before any host file exists, rebuild still reports Arch-only.
	if err := e.run("rebuild", "tool"); err == nil || !strings.Contains(err.Error(), "'arcus rebuild' is only available on Arch") {
		t.Fatalf("rebuild without host file: %v", err)
	}
	e.module("local", "[packages]\nlocal = ['tool']\n", map[string]string{
		"pkg/tool/PKGBUILD": "pkgname=tool\npkgver=1\npkgrel=1\n",
	})
	must(t, e.run("on", "-y", "local"))
	if err := e.run("rebuild", "tool"); err == nil || !strings.Contains(err.Error(), "'arcus rebuild' is only available on Arch") {
		t.Fatalf("rebuild with active module: %v", err)
	}
	if err := e.run("machine"); err == nil || !strings.Contains(err.Error(), "only available on Arch") {
		t.Fatalf("machine: %v", err)
	}
	pdir := filepath.Join(e.home, ".config/arcus/profiles")
	must(t, os.MkdirAll(pdir, 0o755))
	must(t, os.WriteFile(filepath.Join(pdir, "host.toml"), []byte("modules = ['machine']\n"), 0o644))
	if err := e.run("plan", "host"); err == nil || strings.Contains(err.Error(), "'arcus machine' writes") {
		t.Fatalf("plan profile listing missing machine on APT should not suggest arcus machine: %v", err)
	}
}

func TestAptDoctorIgnoresAurlockApprovals(t *testing.T) {
	e := newEnv(t)
	useApt(e)
	e.module("base", "", nil)
	must(t, os.WriteFile(filepath.Join(e.home, ".config/arcus/config.toml"), []byte("aur_helper = 'aurlock'\n"), 0o644))
	dir := filepath.Join(e.home, ".config", "aurlock")
	must(t, os.MkdirAll(dir, 0o755))
	must(t, os.WriteFile(filepath.Join(dir, "approved"), []byte("stray-aur-pkg deadbeef\n"), 0o644))
	must(t, e.run("on", "-y", "base"))

	must(t, e.run("doctor"))
	if strings.Contains(e.out.String(), "aurlock") {
		t.Fatalf("doctor on APT reported aurlock approvals:\n%s", e.out.String())
	}
}

func TestAptHeldRemovalRefusesBeforeTeardown(t *testing.T) {
	e := newEnv(t)
	useApt(e)
	e.module("held", "[packages]\napt = ['held-tool']\n", map[string]string{"home/.test": "contents"})
	must(t, e.run("on", "-y", "held"))
	must(t, os.WriteFile(filepath.Join(e.sys.Dir, "held"), []byte("held-tool\n"), 0o644))

	sudos := e.sudos
	err := e.run("off", "-y", "held")
	if err == nil || !strings.Contains(err.Error(), "Held packages were changed") {
		t.Fatalf("off: %v", err)
	}
	if e.sudos != sudos {
		t.Fatal("off reached sudo")
	}
	if _, err := os.Stat(filepath.Join(e.home, ".test")); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(e.hostModules(), []string{"held"}) {
		t.Fatalf("host modules = %v", e.hostModules())
	}
}

// swapSetup turns on module old, which owns mawk, the only awk that the
// unowned base-files needs, and then selects module new with gawk instead.
func swapSetup(e *env, conflicts ...string) {
	e.t.Helper()
	useApt(e)
	e.sys.SetPackages("base-files", "mawk")
	e.sys.SetRequires("base-files awk")
	e.sys.SetMeta(append([]string{"mawk provides awk", "gawk provides awk"}, conflicts...)...)
	e.module("old", "[packages]\napt = ['mawk', 'tool']\n", map[string]string{"home/.old": "old"})
	e.module("new", "[packages]\napt = ['gawk']\n", map[string]string{"home/.new": "new"})
	must(e.t, e.run("on", "-y", "old"))
	must(e.t, os.WriteFile(e.hostPath(), []byte("modules = ['new']\n"), 0o644))
}

// aptChanges returns the transactions that apt-get ran, without simulations.
func (e *env) aptChanges() []string {
	return slices.DeleteFunc(e.sys.Log(), func(l string) bool {
		return !strings.HasPrefix(l, "apt-get ") || strings.Contains(l, " -s ")
	})
}

func TestAptSwapsProviders(t *testing.T) {
	for _, tc := range []struct {
		name      string
		conflicts []string
	}{
		{"side by side", nil},
		{"conflicting", []string{"mawk conflicts awk", "gawk conflicts awk"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			swapSetup(e, tc.conflicts...)
			before := len(e.aptChanges())
			must(t, e.run("apply", "-y"))
			for _, line := range []string{"remove apt packages: mawk tool", "install apt packages for new: gawk"} {
				if !strings.Contains(e.out.String(), line) {
					t.Errorf("missing %q in:\n%s", line, e.out.String())
				}
			}
			if got, want := e.sys.Packages(), []string{"base-files", "gawk"}; !slices.Equal(got, want) {
				t.Errorf("installed = %v, want %v", got, want)
			}
			changes := e.aptChanges()[before:]
			if len(changes) != 1 || !strings.HasSuffix(changes[0], " install -- gawk:native=1 mawk:native- tool:native-") {
				t.Errorf("transactions = %q, want one", changes)
			}
			owned := e.state(true).Owned[state.Apt]
			if len(owned) != 1 || !slices.Equal(owned["new"], []string{"gawk"}) {
				t.Errorf("ownership = %v, want gawk for new only", owned)
			}
			must(t, e.run("plan"))
			if !strings.Contains(e.out.String(), "Nothing to do.") {
				t.Errorf("second plan:\n%s", e.out.String())
			}
		})
	}
}

func TestAptSwapKeepsWhatIsNeeded(t *testing.T) {
	e := newEnv(t)
	swapSetup(e)
	// gawk stands in for mawk, but nothing does for tool.
	e.sys.SetRequires("base-files awk", "base-files tool")
	must(t, e.run("apply", "-y"))
	if line := "remove apt packages: mawk; keep tool, which other packages need, as dependencies"; !strings.Contains(e.out.String(), line) {
		t.Errorf("missing %q in:\n%s", line, e.out.String())
	}
	if got, want := e.sys.Packages(), []string{"base-files", "gawk", "tool"}; !slices.Equal(got, want) {
		t.Errorf("installed = %v, want %v", got, want)
	}
	if got := e.sys.Deps(); !slices.Equal(got, []string{"tool"}) {
		t.Errorf("automatic = %v, want tool", got)
	}
}

func TestAptSwapRefusesUnplannedRemoval(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		setup      func(*env)
	}{
		{"conflict with an unowned package", "remove is disabled", func(e *env) {
			e.sys.SetPackages("base-files", "mawk", "tool", "rival")
			e.sys.SetMeta("mawk provides awk", "gawk provides awk", "gawk conflicts rival")
		}},
		{"conflict with a package that has to stay", "checking installation of gawk", func(e *env) {
			e.sys.SetRequires("base-files mawk")
			e.sys.SetMeta("gawk conflicts mawk")
		}},
		{"held", "Held packages were changed", func(e *env) {
			must(e.t, os.WriteFile(filepath.Join(e.sys.Dir, "held"), []byte("mawk\n"), 0o644))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			swapSetup(e)
			tc.setup(e)
			packages, sudos := e.sys.Packages(), e.sudos
			for _, args := range [][]string{{"plan"}, {"apply", "-y"}} {
				if err := e.run(args...); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("%v: %v, want %q", args, err, tc.want)
				}
			}
			if got := e.sys.Packages(); !slices.Equal(got, packages) || e.sudos != sudos {
				t.Errorf("installed = %v after %d sudo calls, want %v and none", got, e.sudos-sudos, packages)
			}
			if _, err := os.Stat(filepath.Join(e.home, ".old")); err != nil {
				t.Error("home teardown ran:", err)
			}
		})
	}
}

func TestAptSwapFailsHalfway(t *testing.T) {
	e := newEnv(t)
	swapSetup(e)
	e.sys.Fail("apt-get-midway")
	if err := e.run("apply", "-y"); err == nil {
		t.Fatal("apply succeeded")
	}
	owned := e.state(true).Owned[state.Apt]
	if !slices.Equal(owned["new"], []string{"gawk"}) || !slices.Equal(owned["old"], []string{"mawk", "tool"}) {
		t.Fatalf("ownership = %v, want what was installed and what is left to remove", owned)
	}
	e.sys.Fail("")
	// The replacement was unpacked but its configuration failed. Don't
	// remove the previous provider until the replacement is ready.
	status := filepath.Join(e.sys.Dir, "status")
	must(t, os.WriteFile(status, []byte("gawk iF \n"), 0o644))
	before := len(e.aptChanges())
	if err := e.run("apply", "-y"); err == nil || !strings.Contains(err.Error(), "gawk (iF)") {
		t.Fatalf("retry with an unfinished replacement: %v", err)
	}
	if got := e.aptChanges()[before:]; len(got) > 0 {
		t.Fatalf("changed packages before recovery: %v", got)
	}
	must(t, os.Remove(status))
	must(t, e.run("apply", "-y"))
	if got, want := e.sys.Packages(), []string{"base-files", "gawk"}; !slices.Equal(got, want) {
		t.Errorf("installed = %v, want %v", got, want)
	}
	if owned := e.state(true).Owned[state.Apt]; len(owned) != 1 || !slices.Equal(owned["new"], []string{"gawk"}) {
		t.Errorf("ownership = %v, want gawk for new only", owned)
	}
}

func TestAptUsesSharedModuleValidation(t *testing.T) {
	e := newEnv(t)
	useApt(e)
	e.module("broken", "[packages]\nlocal = ['missing-recipe']\n", nil)
	if err := e.run("ls"); err == nil || !strings.Contains(err.Error(), "has no recipe") {
		t.Fatalf("ls: %v", err)
	}
}
