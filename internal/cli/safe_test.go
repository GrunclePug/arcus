package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/grunclepug/arcus/internal/plan"
)

// However a file that decides who can log in or use sudo gets into the plan, or one
// that isn't as arcus left it, apply --safe-dot-rev leaves it to somebody who looks
// at it.
func TestSafeDotRevRefusesSensitiveFilesOfARedeploy(t *testing.T) {
	const keys, sudoers = "home/.ssh/authorized_keys", "system/etc/sudoers.d/x"
	const look = "arcus didn't put there, that changed since or that you can't read"
	for _, tt := range []struct {
		name          string
		before, after map[string]string // files under modules/
		on            []string
		refused       string       // the path or the reason, or "" if the apply is routine
		first         func(e *env) // before the modules are on
		meanwhile     func(e *env) // before the apply
	}{
		{"keys of a new module below", map[string]string{"app/module.toml": "", "app/home/.apprc": "1"},
			map[string]string{"app/module.toml": "requires = [\"new\"]\n", "new/module.toml": "", "new/" + keys: "k"},
			[]string{"app"}, ".ssh/authorized_keys", nil, nil},
		{"the first home file of a module below", map[string]string{"app/module.toml": "requires = [\"new\"]\n", "app/home/.apprc": "1", "new/module.toml": "", "new/system/etc/new.conf": "1"},
			map[string]string{"new/" + keys: "k"},
			[]string{"app"}, ".ssh/authorized_keys", nil, nil},
		{"a sudoers file of a new module below", map[string]string{"app/module.toml": "", "app/system/etc/app.conf": "1"},
			map[string]string{"app/module.toml": "requires = [\"new\"]\n", "new/module.toml": "", "new/" + sudoers: "s"},
			[]string{"app"}, "etc/sudoers.d/x", nil, nil},
		{"keys of a new module that one above covers", map[string]string{"app/module.toml": "", "app/" + keys: "1"},
			map[string]string{"app/module.toml": "requires = [\"new\"]\n", "new/module.toml": "", "new/" + keys: "k"},
			[]string{"app"}, ".ssh/authorized_keys", nil, nil},
		{"keys that come from another module in the new order",
			map[string]string{"a/module.toml": "", "a/" + keys: "a", "b/module.toml": "", "b/" + keys: "b"},
			map[string]string{"a/module.toml": "requires = [\"b\"]\n"},
			[]string{"a", "b"}, ".ssh/authorized_keys", nil, nil},
		{"a link in place of ~/.ssh", map[string]string{"app/module.toml": "", "app/home/.apprc": "1"},
			map[string]string{"app/module.toml": "links = { \".ssh\" = \"Documents\" }\n"},
			[]string{"app"}, ".ssh", nil, nil},
		{"a home file that is a link in place of ~/.ssh", map[string]string{"app/module.toml": "", "app/home/.apprc": "1"},
			map[string]string{"app/module.toml": "requires = [\"new\"]\n", "new/module.toml": "", "new/home/.ssh": "-> /tmp"},
			[]string{"app"}, ".ssh", nil, nil},
		{"a directory for ~/.ssh", map[string]string{"app/module.toml": "", "app/home/.apprc": "1"},
			map[string]string{"app/module.toml": "dirs = [\".ssh\"]\n"},
			[]string{"app"}, "", nil, nil},
		{"a new module below", map[string]string{"app/module.toml": "", "app/home/.apprc": "1"},
			map[string]string{"app/module.toml": "requires = [\"new\"]\n", "new/module.toml": "", "new/home/.newrc": "1", "new/system/etc/new.conf": "1"},
			[]string{"app"}, "", nil, nil},
		{"a new module below keys that stay the same", map[string]string{"app/module.toml": "", "app/" + keys: "1", "app/" + sudoers: "1"},
			map[string]string{"app/module.toml": "requires = [\"new\"]\n", "new/module.toml": "", "new/home/.newrc": "1", "new/system/etc/new.conf": "1"},
			[]string{"app"}, "", nil, nil},
		{"keys that somebody deleted", map[string]string{"app/module.toml": "", "app/home/.apprc": "1", "app/" + keys: "1"},
			map[string]string{"app/home/.newrc": "1"},
			[]string{"app"}, ".ssh/authorized_keys", nil,
			func(e *env) { must(e.t, os.Remove(filepath.Join(e.home, ".ssh/authorized_keys"))) }},
		{"keys that the user put back", map[string]string{"app/module.toml": "", "app/" + keys: "1"},
			map[string]string{"app/home/.newrc": "1"},
			[]string{"app"}, ".ssh/authorized_keys",
			func(e *env) {
				must(e.t, os.MkdirAll(filepath.Join(e.home, ".ssh"), 0o755))
				must(e.t, os.WriteFile(filepath.Join(e.home, ".ssh/authorized_keys"), []byte("mine"), 0o600))
			},
			func(e *env) {
				must(e.t, os.Rename(filepath.Join(e.home, ".ssh/.arcus/authorized_keys/orig"), filepath.Join(e.home, ".ssh/authorized_keys")))
			}},
		{"keys that an older arcus linked", map[string]string{"app/module.toml": "", "app/" + keys: "1"},
			map[string]string{"other/module.toml": ""},
			[]string{"app"}, ".ssh/authorized_keys", nil,
			func(e *env) { e.linkInstead("app", ".ssh/authorized_keys") }},
		{"a sudoers file that somebody put back, for root's eyes only", map[string]string{"app/module.toml": "", "app/" + sudoers: "1"},
			map[string]string{"app/system/etc/new.conf": "1"},
			[]string{"app"}, "etc/sudoers.d/x",
			func(e *env) {
				must(e.t, os.MkdirAll(filepath.Join(e.root, "etc/sudoers.d"), 0o755))
				must(e.t, os.WriteFile(filepath.Join(e.root, "etc/sudoers.d/x"), []byte("mine"), 0o644))
			},
			func(e *env) {
				must(e.t, os.Rename(filepath.Join(e.root, "etc/sudoers.d/.arcus/x/orig"), filepath.Join(e.root, "etc/sudoers.d/x")))
				must(e.t, os.Chmod(filepath.Join(e.root, "etc/sudoers.d/x"), 0))
			}},
		{"a tightened sshd_config", map[string]string{"app/module.toml": "", "app/system/etc/ssh/sshd_config": "1"},
			map[string]string{"app/system/etc/new.conf": "1"},
			[]string{"app"}, "etc/ssh/sshd_config", nil,
			func(e *env) { must(e.t, os.Chmod(filepath.Join(e.root, "etc/ssh/sshd_config"), 0o600)) }},
		{"an sshd_config with a bit that arcus never sets", map[string]string{"app/module.toml": "", "app/system/etc/ssh/sshd_config": "1"},
			map[string]string{"app/system/etc/new.conf": "1"},
			[]string{"app"}, "etc/ssh/sshd_config", nil,
			func(e *env) { must(e.t, os.Chmod(filepath.Join(e.root, "etc/ssh/sshd_config"), 0o644|os.ModeSticky)) }},
		{"a changed account file", map[string]string{"app/module.toml": "", "app/system/etc/group": "1"},
			map[string]string{"app/system/etc/group": "2"},
			[]string{"app"}, "etc/group", nil, nil},
		{"an access.conf", map[string]string{"app/module.toml": ""},
			map[string]string{"app/system/etc/security/access.conf": "-:ALL:ALL"},
			[]string{"app"}, "etc/security/access.conf", nil, nil},
		{"limits", map[string]string{"app/module.toml": ""},
			map[string]string{"app/system/etc/security/limits.d/app.conf": "1"},
			[]string{"app"}, "", nil, nil},
		{"a changed file that somebody edited", map[string]string{"app/module.toml": "", "app/system/etc/app.conf": "1"},
			map[string]string{"app/system/etc/app.conf": "2"},
			[]string{"app"}, look, nil,
			func(e *env) { must(e.t, os.Chmod(filepath.Join(e.root, "etc/app.conf"), 0o600)) }},
		{"a file that somebody deleted", map[string]string{"app/module.toml": "", "app/home/.apprc": "1"},
			map[string]string{"app/home/.newrc": "1"},
			[]string{"app"}, look, nil,
			func(e *env) { must(e.t, os.Remove(filepath.Join(e.home, ".apprc"))) }},
		{"a polkit rule where only root can look", map[string]string{"app/module.toml": "", "app/system/etc/app.conf": "1"},
			map[string]string{"app/system/etc/polkit-1/rules.d/app.rules": "1"},
			[]string{"app"}, look, nil,
			func(e *env) {
				if os.Geteuid() == 0 {
					e.t.Skip("root can read everything")
				}
				dir := filepath.Join(e.root, "etc/polkit-1/rules.d")
				must(e.t, os.MkdirAll(dir, 0o755))
				must(e.t, os.Chmod(dir, 0))
				e.t.Cleanup(func() { os.Chmod(dir, 0o755) })
			}},
		{"an own build of what a new package brings along", map[string]string{"app/module.toml": ""},
			map[string]string{"app/module.toml": "[packages]\npacman = [\"foo\"]\nlocal = [\"lib\"]\n", "app/pkg/lib/PKGBUILD": "pkgname=lib\npkgver=1\npkgrel=1\n"},
			[]string{"app"}, "replaces lib from the repositories",
			func(e *env) { e.sys.SetMeta("foo depends lib") }, nil},
		{"an AppImage in place of the keys", map[string]string{"app/module.toml": ""},
			map[string]string{"app/module.toml": "[appimages.app]\nurl = \"https://x.org/app\"\nsha256 = \"" + strings.Repeat("0", 64) + "\"\npath = \".ssh/authorized_keys\"\n"},
			[]string{"app"}, ".ssh/authorized_keys", nil, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			commit := e.dotfiles()
			commit(tt.before)
			if tt.first != nil {
				tt.first(e)
			}
			for _, name := range tt.on {
				must(t, e.run("on", "-y", name))
			}
			rev := commit(tt.after)
			if tt.meanwhile != nil {
				tt.meanwhile(e)
			}

			err := e.run("apply", "--non-interactive", "--safe-dot-rev", rev)
			if tt.refused == "" {
				must(t, err)
				must(t, e.run("plan"))
				if !strings.Contains(e.out.String(), "Nothing to do.") {
					t.Errorf("after the apply:\n%s", e.out.String())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "needs review") || !strings.Contains(err.Error(), tt.refused) {
				t.Errorf("got %v, want a refusal that names %s", err, tt.refused)
			}
			must(t, e.run("plan"))
			if strings.Contains(e.out.String(), "Nothing to do.") {
				t.Error("it was applied")
			}
		})
	}
}

// dotfiles makes ~/.config/arcus a git checkout and returns a function that commits
// files under modules/ there.
func (e *env) dotfiles() func(files map[string]string) string {
	t := e.t
	t.Helper()
	repo := t.TempDir()
	cfg := filepath.Join(repo, "config", "arcus")
	link := filepath.Join(e.home, ".config", "arcus")
	must(t, os.RemoveAll(link))
	must(t, os.Symlink(cfg, link))
	return func(files map[string]string) string {
		for name, data := range files {
			name = filepath.Join(cfg, "modules", name)
			must(t, os.MkdirAll(filepath.Dir(name), 0o755))
			if to, ok := strings.CutPrefix(data, "-> "); ok {
				must(t, os.Symlink(to, name))
			} else {
				must(t, os.WriteFile(name, []byte(data), 0o644))
			}
		}
		var out []byte
		for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"commit", "-qm", "x"}, {"rev-parse", "HEAD"}} {
			cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
			cmd.Dir = repo
			var err error
			if out, err = cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		return strings.TrimSpace(string(out))
	}
}

// A file that the packages of a run bring along, or whose mode they change, doesn't
// stop the run halfway, unless it decides who can log in or use sudo.
func TestSafeDotRevAfterThePackages(t *testing.T) {
	const login = "etc/ssh/sshd_config.d/app.conf"
	for from, stage := range map[string]plan.Stage{"pacman": plan.Packages, "local": plan.LocalPackages} {
		for _, gone := range []bool{false, true} {
			e := newEnv(t)
			commit := e.dotfiles()
			commit(map[string]string{"app/module.toml": "", "app/system/etc/app.conf": "1", "app/system/" + login: "1"})
			must(t, e.run("on", "-y", "app"))
			rev := commit(map[string]string{
				"app/module.toml": "[packages]\n" + from + " = [\"foo\"]\n", "app/pkg/foo/PKGBUILD": "pkgname=foo\npkgver=1\npkgrel=1\n",
				"app/system/etc/foo.conf": "ours",
			})
			err := e.onStage(stage, nil, func() {
				must(t, os.WriteFile(filepath.Join(e.root, "etc/foo.conf"), []byte("packaged"), 0o644))
				must(t, os.Chmod(filepath.Join(e.root, "etc/app.conf"), 0o600))
				if gone {
					must(t, os.Remove(filepath.Join(e.root, login)))
				}
			}, "apply", "--non-interactive", "--safe-dot-rev", rev)
			if gone {
				if err == nil || !strings.Contains(err.Error(), "needs review") || !strings.Contains(err.Error(), login) {
					t.Errorf("%s: got %v, want a refusal that names %s", from, err, login)
				}
				continue
			}
			must(t, err)
			if got, kept := e.read("etc/foo.conf"), e.read("etc/.arcus/foo.conf/orig"); got != "ours" || kept != "packaged" {
				t.Errorf("%s: foo.conf = %q, kept = %q", from, got, kept)
			}
			e.nothingToDo()
		}
	}
}

// An own build that replaces what came along with a package says so if the plan couldn't.
func TestSafeDotRevWarnsOfAnUnforeseenReplacement(t *testing.T) {
	e := newEnv(t)
	commit := e.dotfiles()
	commit(map[string]string{"app/module.toml": ""})
	must(t, e.run("on", "-y", "app"))
	rev := commit(map[string]string{
		"app/module.toml":      "[packages]\npacman = [\"foo\"]\nlocal = [\"lib\"]\n",
		"app/pkg/lib/PKGBUILD": "pkgname=lib\npkgver=1\npkgrel=1\n",
	})
	must(t, e.onStage(plan.Packages, nil, func() { e.sys.SetPackages(append(e.sys.Packages(), "lib")...) },
		"apply", "--non-interactive", "--safe-dot-rev", rev))
	if out := e.out.String(); strings.Count(out, "warning: the own build replaces the installed lib, which the plan didn't show\n") != 1 {
		t.Errorf("no warning, or more than one:\n%s", out)
	}
	e.nothingToDo()
}
