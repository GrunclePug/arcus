package cli

import (
	"context"
	"encoding/json"
	"fmt"
	iofs "io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/grunclepug/arcus/internal/layer"
)

type cutShort struct{}

// live returns what is at each path of the root that isn't a directory, without
// arcus's own data, backups and modules.
func (e *env) live() map[string]string {
	e.t.Helper()
	files := map[string]string{}
	must(e.t, filepath.WalkDir(e.root, func(p string, d iofs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(e.root, p)
		if d.IsDir() {
			switch {
			case d.Name() == ".arcus", rel == "home/u/.config/arcus", rel == "home/u/.local/state", rel == "var":
				return filepath.SkipDir
			}
			return nil
		}
		content := ""
		if d.Type()&os.ModeSymlink != 0 {
			content, _ = os.Readlink(p)
			content = "-> " + strings.ReplaceAll(content, e.root, "")
		}
		data, _ := os.ReadFile(p)
		files[rel] = content + "|" + string(data)
		return nil
	}))
	return files
}

type redeploy struct {
	name    string
	modules string // the host file's, before
	then    string // and after, if it changes
	setup   func(e *env)
	change  func(e *env)
	args    []string // besides apply -y
}

func (r redeploy) start(t *testing.T) *env {
	e := newEnv(t)
	r.setup(e)
	must(t, os.WriteFile(e.hostPath(), []byte("modules = ["+r.modules+"]\n"), 0o644))
	must(t, e.run("apply", "-y"))
	return e
}

func (r redeploy) edit(e *env) {
	if r.change != nil {
		r.change(e)
	}
	if r.then != "" {
		must(e.t, os.WriteFile(e.hostPath(), []byte("modules = ["+r.then+"]\n"), 0o644))
	}
}

func (r redeploy) apply(e *env, hook func(cancel func())) (crashed bool, err error) {
	e.out.Reset()
	a := e.app("")
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	a.ctx = ctx
	a.crashHook = func() { hook(cancel) }
	defer func() {
		if v := recover(); v != nil {
			if _, ok := v.(cutShort); !ok {
				panic(v)
			}
			crashed = true
		}
	}()
	return false, a.run(append([]string{"apply", "-y"}, r.args...))
}

var redeploys = []redeploy{
	{
		name: "another file changes", modules: `"m"`,
		setup: func(e *env) {
			e.module("m", "", map[string]string{"system/etc/sudoers.d/10-me": "me", "system/etc/other.conf": "1", "home/.rc": "rc", "home/.config/systemd/user/u.service": "[Service]", "home/.config/systemd/user/v.service": "1"})
		},
		change: func(e *env) {
			e.module("m", "", map[string]string{"system/etc/other.conf": "2", "home/.config/systemd/user/v.service": "2"})
		},
	},
	{
		name: "the file itself changes, over one of the user's, below another module", modules: `"m", "n"`,
		setup: func(e *env) {
			e.writeUnit("etc/sudoers.d", "10-me", "the user's")
			e.writeUnit("home/u", ".rc", "the user's")
			e.module("m", "", map[string]string{"system/etc/sudoers.d/10-me": "m1", "system/etc/both": "m", "home/.rc": "rc", "home/.both": "m"})
			e.module("n", "", map[string]string{"system/etc/both": "n", "home/.both": "n", "home/.config/n/n": "n"})
		},
		change: func(e *env) {
			e.module("m", "", map[string]string{"system/etc/sudoers.d/10-me": "m2", "system/etc/both": "m2", "home/.new": "new"})
		},
	},
	{
		name: "a file moves up to another module", modules: `"m", "n"`,
		setup: func(e *env) {
			e.module("m", "", map[string]string{"system/etc/sudoers.d/10-me": "m", "system/etc/m": "m", "home/.rc": "m", "home/.m": "m"})
			e.module("n", "", map[string]string{"system/etc/n": "n", "home/.n": "n"})
		},
		change: func(e *env) {
			d := filepath.Join(e.home, ".config/arcus/modules/m")
			must(e.t, os.Remove(filepath.Join(d, "system/etc/sudoers.d/10-me")))
			must(e.t, os.Remove(filepath.Join(d, "home/.rc")))
			e.module("n", "", map[string]string{"system/etc/sudoers.d/10-me": "n", "home/.rc": "n"})
		},
	},
	{
		name: "a file moves down to another module", modules: `"n", "m"`,
		setup: func(e *env) {
			e.module("m", "", map[string]string{"system/etc/sudoers.d/10-me": "m", "system/etc/m": "m", "home/.rc": "m", "home/.m": "m"})
			e.module("n", "", map[string]string{"system/etc/n": "n", "home/.n": "n"})
		},
		change: func(e *env) {
			d := filepath.Join(e.home, ".config/arcus/modules/m")
			must(e.t, os.Remove(filepath.Join(d, "system/etc/sudoers.d/10-me")))
			must(e.t, os.Remove(filepath.Join(d, "home/.rc")))
			e.module("n", "", map[string]string{"system/etc/sudoers.d/10-me": "n", "home/.rc": "n"})
		},
	},
	{
		name: "a new module comes in below", modules: `"n"`, then: `"m", "n"`,
		setup: func(e *env) {
			e.writeUnit("etc", "both", "the user's")
			e.module("m", "", map[string]string{"system/etc/both": "m", "system/etc/m": "m", "home/.both": "m"})
			e.module("n", "", map[string]string{"system/etc/both": "n", "system/etc/n": "n", "home/.both": "n", "home/.n": "n"})
		},
	},
	{
		name: "the order changes", modules: `"m", "n"`, then: `"n", "m"`,
		setup: func(e *env) {
			e.writeUnit("etc", "both", "the user's")
			e.module("m", "", map[string]string{"system/etc/both": "m", "system/etc/m": "m", "home/.both": "m", "home/.m": "m"})
			e.module("n", "", map[string]string{"system/etc/both": "n", "system/etc/n": "n", "home/.both": "n", "home/.n": "n"})
		},
	},
	{
		name: "directories become files and the other way round", modules: `"m", "n"`,
		setup: func(e *env) {
			e.module("m", "", map[string]string{"system/etc/keep": "m", "system/etc/d/x": "m", "system/etc/f": "m", "home/.keep": "m", "home/.d/x": "m", "home/.f": "m"})
			e.module("n", "", map[string]string{"system/etc/d/y": "n", "home/.d/y": "n"})
		},
		change: func(e *env) {
			for _, d := range []string{"m/system/etc/d", "m/system/etc/f", "m/home/.d", "m/home/.f", "n/system/etc/d", "n/home/.d"} {
				must(e.t, os.RemoveAll(filepath.Join(e.home, ".config/arcus/modules", d)))
			}
			e.module("m", "", map[string]string{"system/etc/d": "now a file", "system/etc/f/x": "in f", "home/.d": "now a file", "home/.f/x": "in f"})
		},
	},
	{
		name: "a deployed copy was edited, with -f", modules: `"m"`, args: []string{"-f"},
		setup: func(e *env) {
			e.module("m", "", map[string]string{"system/etc/sudoers.d/10-me": "m1", "home/.config/systemd/user/u.service": "1"})
		},
		change: func(e *env) {
			e.writeUnit("etc/sudoers.d", "10-me", "edited")
			e.writeUnit("home/u/.config/systemd/user", "u.service", "edited")
			e.module("m", "", map[string]string{"system/etc/sudoers.d/10-me": "m2", "home/.config/systemd/user/u.service": "2"})
		},
	},
	{
		name: "the keys that may log in change, and the last run linked them", modules: `"m"`,
		setup: func(e *env) {
			e.module("m", "", map[string]string{"home/.ssh/authorized_keys": "k1", "home/.ssh/authorized_keys2": "k1"})
		},
		change: func(e *env) {
			e.linkInstead("m", ".ssh/authorized_keys")
			e.module("m", "", map[string]string{"home/.ssh/authorized_keys": "k2", "home/.ssh/authorized_keys2": "k2"})
		},
	},
}

// A redeploy never leaves a file missing that is there before and after it, or with
// other contents than one of the two, also when it is cut short at any point.
func TestRedeployKeepsFilesInPlace(t *testing.T) {
	for _, r := range redeploys {
		t.Run(r.name, func(t *testing.T) {
			ref := r.start(t)
			r.edit(ref)
			before := ref.live()
			if _, err := r.apply(ref, func(func()) {}); err != nil {
				t.Fatalf("apply: %v\n%s", err, ref.out.String())
			}
			after := ref.live()
			ref.nothingToDo()
			check := func(e *env, when string) {
				t.Helper()
				now := e.live()
				for p := range before {
					if _, ok := after[p]; ok && now[p] != before[p] && now[p] != after[p] {
						t.Errorf("%s: %s = %q", when, p, now[p])
					}
				}
			}
			for _, how := range []string{"Ctrl-C", "crash"} {
				for n := 1; ; n++ {
					e := r.start(t)
					r.edit(e)
					i := 0
					crashed, err := r.apply(e, func(cancel func()) {
						i++
						check(e, fmt.Sprintf("at %d", i))
						if i == n && how == "crash" {
							panic(cutShort{})
						} else if i == n {
							cancel()
						}
					})
					if i < n {
						must(t, err)
						break
					}
					when := fmt.Sprintf("%s at %d", how, n)
					check(e, when)
					if crashed && e.run("plan") != nil {
						if err := e.run("plan"); !strings.Contains(err.Error(), "doctor --fix") {
							t.Errorf("%s: plan: %v", when, err)
						}
						_ = e.run("doctor", "--fix") // fails while the host file still needs an apply
						check(e, when+", after doctor --fix")
					}
					if err := e.run(append([]string{"apply", "-y"}, r.args...)...); err != nil {
						t.Fatalf("%s: apply: %v\n%s", when, err, e.out.String())
					}
					if got := e.live(); !maps.Equal(got, after) {
						t.Errorf("%s: after apply: %q\nwant %q", when, got, after)
					}
					e.nothingToDo()
				}
			}
		})
	}
}

// linkInstead makes a deployed copy of a home file the link that an arcus from
// before it was copied left there.
func (e *env) linkInstead(module, rel string) {
	h := e.loadedHalf(false)
	l, err := h.layer.LoadLedger(module)
	must(e.t, err)
	for i, entry := range l.Entries {
		if host := filepath.Join(e.home, rel); entry.Host == host {
			l.Entries[i] = layer.Entry{Host: host, Src: entry.Src, Kind: layer.KindLink}
			must(e.t, os.Remove(host))
			must(e.t, os.Symlink(entry.Src, host))
		}
	}
	data, err := json.Marshal(l)
	must(e.t, err)
	must(e.t, os.WriteFile(filepath.Join(h.layer.StateDir, "ledger", module+".json"), data, 0o644))
}

// The keys that may log in are copied, so new ones wait for an apply, and an edit
// of the deployed file isn't lost.
func TestAuthorizedKeysAreCopied(t *testing.T) {
	for _, name := range []string{".ssh/authorized_keys", ".ssh/authorized_keys2"} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			keys := filepath.Join(e.home, name)
			e.module("m", "", map[string]string{"home/" + name: "k1"})
			must(t, e.run("on", "-y", "m"))
			if info, err := os.Lstat(keys); err != nil || info.Mode() != 0o644 {
				t.Errorf("mode %v, %v", info, err)
			}
			if info, err := os.Stat(filepath.Dir(keys)); err != nil || info.Mode().Perm() != 0o700 {
				t.Errorf(".ssh: %v, %v", info, err)
			}

			e.module("m", "", map[string]string{"home/" + name: "k2"})
			if got := e.read("home/u/" + name); got != "k1" {
				t.Errorf("before the apply: %q", got)
			}
			must(t, e.run("apply", "-y"))
			if got := e.read("home/u/" + name); got != "k2" {
				t.Errorf("after the apply: %q", got)
			}

			// ssh-copy-id adds a key, and it goes into the module after that.
			must(t, os.WriteFile(keys, []byte("k2 and k3"), 0o600))
			e.module("m", "", map[string]string{"home/" + name: "k2 and k3"})
			if err := e.run("apply", "-y"); err == nil || !strings.Contains(err.Error(), "-f") {
				t.Errorf("apply over an edited file: %v", err)
			}
			must(t, e.run("apply", "-y", "-f"))
			e.nothingToDo()
			if got := e.read("home/u/" + name); got != "k2 and k3" {
				t.Errorf("after ssh-copy-id: %q", got)
			}

			must(t, os.WriteFile(keys, []byte("k3 and mine"), 0o600))
			if err := e.run("off", "-y", "m"); err == nil || !strings.Contains(err.Error(), "-f") {
				t.Errorf("off over an edited file: %v", err)
			}
			must(t, e.run("off", "-y", "-f", "m"))
			if got := e.read("home/u/.ssh/.arcus/" + filepath.Base(name) + "/foreign.1"); got != "k3 and mine" {
				t.Errorf("kept %q", got)
			}
		})
	}
}
