package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

// typed is app with somebody at a terminal who types answers. They come from a
// file, as from a terminal: anything else would be fed to the first child.
func (e *env) typed(answers string) *app {
	e.t.Helper()
	e.out.Reset()
	a := e.app("")
	r, w, err := os.Pipe()
	must(e.t, err)
	e.t.Cleanup(func() { r.Close() })
	_, err = w.WriteString(answers)
	must(e.t, err)
	must(e.t, w.Close())
	a.stdin, a.terminal = r, true
	return a
}

// calls returns the logged calls that change packages, without the paths of
// package files.
func (e *env) calls() []string {
	var out []string
	for _, line := range e.sys.Log() {
		tool, args, _ := strings.Cut(strings.TrimPrefix(line, "sudo "), " ")
		op, _, _ := strings.Cut(args, " ")
		switch {
		case strings.HasPrefix(line, "sudo "): // the command it runs logs itself
		case tool == "makepkg":
			out = append(out, line)
		case !slices.Contains([]string{"pacman", "aurlock", "yay", "paru"}, tool):
		case strings.HasPrefix(op, "-Q") || op == "-Si" || op == "-Sp" || op == "-Rsp" || op == "-T":
		case op == "-U":
			out = append(out, args[:strings.Index(args, "/")])
		default:
			out = append(out, line)
		}
	}
	return out
}

func (e *env) clearLog() { must(e.t, os.Remove(filepath.Join(e.sys.Dir, "log"))) }

func (e *env) questions() int {
	return strings.Count(e.out.String(), "[y/N]") + strings.Count(e.out.String(), "[Y/n]")
}

// Enter is a yes for a plan that only adds or updates, and a no for one that
// removes or replaces something, which the question then says.
func TestEnterGoesByThePlan(t *testing.T) {
	const routine = "Proceed? [Y/n] "
	for _, tt := range []struct {
		name  string
		setup func(e *env)
		args  []string
		ask   string
	}{
		{"additions", func(e *env) {
			e.module("m", "groups = [\"video\"]\ndirs = [\"d\"]\nlinks = { l = \"d\" }\n[packages]\npacman = [\"foot\"]\naur = [\"app\"]\n[units]\nsystem = [\"s.service\"]\nuser = [\"u.service\"]\n",
				map[string]string{"home/.mrc": "1", "system/etc/m.conf": "1"})
		}, []string{"on", "m"}, routine},
		{"a changed file", func(e *env) {
			dir := e.module("m", "", map[string]string{"system/etc/m.conf": "1"})
			must(t, e.run("on", "-y", "m"))
			must(t, os.WriteFile(filepath.Join(dir, "system/etc/m.conf"), []byte("2"), 0o644))
		}, []string{"apply"}, routine},
		{"files off", func(e *env) {
			e.module("m", "dirs = [\"d\"]\nlinks = { l = \"d\" }\n", map[string]string{"home/.mrc": "1", "system/etc/m.conf": "1"})
			must(t, e.run("on", "-y", "m"))
		}, []string{"off", "m"}, routine},
		{"a package that only gets another mark", func(e *env) {
			e.module("m", "[packages]\npacman = [\"foot\"]\n", nil)
			must(t, e.run("on", "-y", "m"))
			e.sys.SetPackages("foot", "tool")
			e.sys.SetRequires("tool foot")
		}, []string{"off", "m"}, routine},
		{"a file over another module's", func(e *env) {
			e.module("base", "", map[string]string{"home/.mrc": "1"})
			e.module("theme", "requires = [\"base\"]\n", map[string]string{"home/.mrc": "2"})
			must(t, e.run("on", "-y", "base"))
		}, []string{"on", "theme"}, routine},
		{"a link that becomes a file", func(e *env) {
			dir := e.module("m", "links = { \".mrc\" = \"d\" }\n", nil)
			must(t, e.run("on", "-y", "m"))
			must(t, os.WriteFile(filepath.Join(dir, "module.toml"), nil, 0o644))
			must(t, os.MkdirAll(filepath.Join(dir, "home"), 0o755))
			must(t, os.WriteFile(filepath.Join(dir, "home/.mrc"), []byte("1"), 0o644))
		}, []string{"apply"}, "This touches files that arcus didn't put there, that changed since or that you can't read. Proceed? [y/N] "},
		{"a link that becomes a directory", func(e *env) {
			dir := e.module("m", "links = { \".config/app\" = \"Sync/app\" }\n", nil)
			must(t, os.MkdirAll(filepath.Join(e.home, "Sync/app"), 0o755))
			must(t, os.WriteFile(filepath.Join(e.home, "Sync/app/conf"), []byte("mine"), 0o644))
			must(t, e.run("on", "-y", "m"))
			must(t, os.WriteFile(filepath.Join(dir, "module.toml"), nil, 0o644))
			must(t, os.MkdirAll(filepath.Join(dir, "home/.config/app"), 0o755))
			must(t, os.WriteFile(filepath.Join(dir, "home/.config/app/conf"), []byte("1"), 0o644))
		}, []string{"apply"}, "This touches files that arcus didn't put there, that changed since or that you can't read. Proceed? [y/N] "},
		{"a change below a sudoers file that stays the same", func(e *env) {
			dir := e.module("a", "", map[string]string{"system/etc/a.conf": "1"})
			e.module("b", "", map[string]string{"system/etc/sudoers.d/b": "1"})
			must(t, e.run("on", "-y", "a"))
			must(t, e.run("on", "-y", "b"))
			must(t, os.WriteFile(filepath.Join(dir, "system/etc/a.conf"), []byte("2"), 0o644))
		}, []string{"apply"}, routine},

		{"a removal", func(e *env) {
			e.module("m", "[packages]\npacman = [\"foot\"]\n", nil)
			must(t, e.run("on", "-y", "m"))
		}, []string{"off", "m"}, "This removes packages. Proceed? [y/N] "},
		{"a replaced package", func(e *env) {
			e.module("m", "[packages]\npacman = [\"river\"]\n", nil)
			e.sys.SetPackages("river-classic")
			e.sys.SetMeta("river conflicts river-classic")
		}, []string{"on", "m"}, "This replaces packages. Proceed? [y/N] "},
		{"an own build over an installed package", func(e *env) {
			t.Setenv("XDG_CACHE_HOME", "")
			e.module("m", "[packages]\nlocal = [\"tool\"]\n", map[string]string{"pkg/tool/PKGBUILD": "pkgname=tool\npkgver=1\npkgrel=1\n"})
			e.sys.SetPackages("tool")
		}, []string{"on", "m"}, "This replaces the installed tool. Proceed? [y/N] "},
		{"a file of the user's", func(e *env) {
			e.module("m", "", map[string]string{"home/.mrc": "1"})
			must(t, os.WriteFile(filepath.Join(e.home, ".mrc"), []byte("mine"), 0o644))
		}, []string{"on", "m"}, "This touches files that arcus didn't put there, that changed since or that you can't read. Proceed? [y/N] "},
		{"a file of the user's in place of a module's", func(e *env) {
			e.module("base", "", map[string]string{"home/.mrc": "1"})
			e.module("theme", "requires = [\"base\"]\n", map[string]string{"home/.mrc": "2"})
			must(t, e.run("on", "-y", "base"))
			must(t, os.Remove(filepath.Join(e.home, ".mrc")))
			must(t, os.WriteFile(filepath.Join(e.home, ".mrc"), []byte("mine"), 0o644))
		}, []string{"on", "theme"}, "This touches files that arcus didn't put there, that changed since or that you can't read. Proceed? [y/N] "},
		{"the user's keys", func(e *env) {
			e.module("m", "", map[string]string{"home/.ssh/authorized_keys": "1"})
			must(t, os.MkdirAll(filepath.Join(e.home, ".ssh"), 0o755))
			must(t, os.WriteFile(filepath.Join(e.home, ".ssh/authorized_keys"), []byte("mine"), 0o644))
		}, []string{"on", "m"}, "This touches files that arcus didn't put there, that changed since or that you can't read and touches files that decide who can log in or use sudo. Proceed? [y/N] "},
		{"the user's file back from the backup", func(e *env) {
			dir := e.module("a", "", map[string]string{"home/.mrc": "1"})
			must(t, os.WriteFile(filepath.Join(e.home, ".mrc"), []byte("mine"), 0o644))
			must(t, e.run("on", "-y", "a"))
			must(t, os.Rename(filepath.Join(e.home, ".arcus/.mrc/orig"), filepath.Join(e.home, ".mrc")))
			must(t, os.WriteFile(filepath.Join(dir, "home/.new"), nil, 0o644))
		}, []string{"apply"}, "This touches files that arcus didn't put there, that changed since or that you can't read. Proceed? [y/N] "},
		{"a file of the user's below a layer that stays", func(e *env) {
			e.module("bottom", "", map[string]string{"home/.mrc": "1"})
			e.module("middle", "", map[string]string{"home/.mrc": "2"})
			e.module("top", "conflicts = [\"bottom\"]\n", map[string]string{"home/.mrc": "3"})
			must(t, e.run("on", "-y", "bottom"))
			must(t, e.run("on", "-y", "middle"))
			must(t, os.Remove(filepath.Join(e.home, ".mrc")))
			must(t, os.WriteFile(filepath.Join(e.home, ".mrc"), []byte("mine"), 0o644))
		}, []string{"on", "top"}, "This touches files that arcus didn't put there, that changed since or that you can't read. Proceed? [y/N] "},
		{"keys that somebody deleted", func(e *env) {
			dir := e.module("a", "", map[string]string{"home/.arc": "1"})
			e.module("b", "", map[string]string{"home/.ssh/authorized_keys": "k"})
			must(t, e.run("on", "-y", "a"))
			must(t, e.run("on", "-y", "b"))
			must(t, os.Remove(filepath.Join(e.home, ".ssh/authorized_keys")))
			must(t, os.WriteFile(filepath.Join(dir, "home/.new"), nil, 0o644))
		}, []string{"apply"}, "This touches files that arcus didn't put there, that changed since or that you can't read and touches files that decide who can log in or use sudo. Proceed? [y/N] "},
		{"a link in place of ~/.ssh", func(e *env) {
			e.module("m", "links = { \".ssh\" = \"d\" }\n", nil)
		}, []string{"on", "m"}, "This touches files that decide who can log in or use sudo. Proceed? [y/N] "},
		{"an account file", func(e *env) {
			e.module("m", "", map[string]string{"system/etc/group": "wheel"})
		}, []string{"on", "m"}, "This touches files that decide who can log in or use sudo. Proceed? [y/N] "},
		{"an edited file", func(e *env) {
			e.module("m", "", map[string]string{"system/etc/m.conf": "1"})
			must(t, e.run("on", "-y", "m"))
			must(t, os.WriteFile(filepath.Join(e.root, "etc/m.conf"), []byte("mine"), 0o644))
		}, []string{"off", "-f", "m"}, "This touches files that arcus didn't put there, that changed since or that you can't read. Proceed? [y/N] "},
		{"an edited file below another module's", func(e *env) {
			e.module("a", "", map[string]string{"system/etc/m.conf": "1"})
			e.module("b", "", map[string]string{"system/etc/m.conf": "2"})
			must(t, e.run("on", "-y", "a"))
			must(t, os.WriteFile(filepath.Join(e.root, "etc/m.conf"), []byte("mine"), 0o644))
			must(t, e.run("on", "-y", "b"))
		}, []string{"off", "-f", "a"}, "This touches files that arcus didn't put there, that changed since or that you can't read. Proceed? [y/N] "},
		{"a file with another mode below another module's", func(e *env) {
			dir := e.module("a", "", map[string]string{"system/etc/m.conf": "1"})
			e.module("b", "", map[string]string{"system/etc/m.conf": "2"})
			must(t, e.run("on", "-y", "a"))
			must(t, os.Chmod(filepath.Join(e.root, "etc/m.conf"), 0o600))
			must(t, e.run("on", "-y", "b"))
			must(t, os.WriteFile(filepath.Join(dir, "system/etc/new.conf"), []byte("1"), 0o644))
		}, []string{"apply"}, "This touches files that arcus didn't put there, that changed since or that you can't read. Proceed? [y/N] "},
		{"a new file below another module's", func(e *env) {
			dir := e.module("a", "", map[string]string{"system/etc/m.conf": "1"})
			e.module("b", "", map[string]string{"system/etc/m.conf": "2"})
			must(t, os.WriteFile(filepath.Join(e.root, "etc/m.conf"), []byte("mine"), 0o644))
			must(t, e.run("on", "-y", "a"))
			must(t, e.run("on", "-y", "b"))
			must(t, os.WriteFile(filepath.Join(dir, "system/etc/new.conf"), []byte("1"), 0o644))
		}, []string{"apply"}, routine},
		{"an edited file below a module that goes", func(e *env) {
			e.module("a", "", map[string]string{"system/etc/m.conf": "1"})
			e.module("b", "", map[string]string{"system/etc/m.conf": "2"})
			must(t, e.run("on", "-y", "a"))
			must(t, os.WriteFile(filepath.Join(e.root, "etc/m.conf"), []byte("mine"), 0o644))
			must(t, e.run("on", "-y", "b"))
		}, []string{"off", "b"}, routine},
		{"a file that somebody made setuid", func(e *env) {
			dir := e.module("m", "", map[string]string{"system/usr/local/bin/m": "1"})
			must(t, e.run("on", "-y", "m"))
			must(t, os.Chmod(filepath.Join(e.root, "usr/local/bin/m"), 0o644|os.ModeSetuid))
			must(t, os.WriteFile(filepath.Join(dir, "system/usr/local/bin/m"), []byte("2"), 0o644))
		}, []string{"apply"}, "This touches files that arcus didn't put there, that changed since or that you can't read. Proceed? [y/N] "},
		{"units and groups off", func(e *env) {
			e.module("m", "groups = [\"video\"]\n[units]\nsystem = [\"s.service\"]\n", nil)
			must(t, e.run("on", "-y", "m"))
		}, []string{"off", "m"}, "This takes you out of groups and disables units. Proceed? [y/N] "},
		{"a sudoers file", func(e *env) {
			e.module("m", "", map[string]string{"system/etc/sudoers.d/m": "1"})
		}, []string{"on", "m"}, "This touches files that decide who can log in or use sudo. Proceed? [y/N] "},
		{"a sudoers file off", func(e *env) {
			e.module("m", "", map[string]string{"system/etc/sudoers.d/m": "1"})
			must(t, e.run("on", "-y", "m"))
		}, []string{"off", "m"}, "This touches files that decide who can log in or use sudo. Proceed? [y/N] "},
		{"a sudoers file off that its module dropped", func(e *env) {
			dir := e.module("m", "", map[string]string{"system/etc/sudoers.d/m": "1", "system/etc/m.conf": "1"})
			must(t, e.run("on", "-y", "m"))
			must(t, os.Remove(filepath.Join(dir, "system/etc/sudoers.d/m")))
		}, []string{"off", "m"}, "This touches files that decide who can log in or use sudo. Proceed? [y/N] "},
		{"a changed sudoers file", func(e *env) {
			dir := e.module("m", "", map[string]string{"system/etc/sudoers.d/m": "1"})
			must(t, e.run("on", "-y", "m"))
			must(t, os.WriteFile(filepath.Join(dir, "system/etc/sudoers.d/m"), []byte("2"), 0o644))
		}, []string{"apply"}, "This touches files that decide who can log in or use sudo. Proceed? [y/N] "},
		{"another module's sudoers file on top", func(e *env) {
			e.module("a", "", map[string]string{"system/etc/sudoers.d/m": "1"})
			e.module("b", "", map[string]string{"system/etc/sudoers.d/m": "2"})
			must(t, e.run("on", "-y", "a"))
			must(t, e.run("on", "-y", "b"))
			must(t, os.WriteFile(e.hostPath(), []byte("modules = [\"b\", \"a\"]\n"), 0o644))
		}, []string{"apply"}, "This touches files that decide who can log in or use sudo. Proceed? [y/N] "},
		{"keys from a new module below", func(e *env) {
			dir := e.module("z", "", map[string]string{"home/.z": "1"})
			e.module("a", "", map[string]string{"home/.ssh/authorized_keys": "1"})
			must(t, e.run("on", "-y", "z"))
			must(t, os.WriteFile(filepath.Join(dir, "module.toml"), []byte("requires = [\"a\"]\n"), 0o644))
		}, []string{"apply"}, "This touches files that decide who can log in or use sudo. Proceed? [y/N] "},
		{"a link to keys off", func(e *env) {
			e.module("m", "links = { \".ssh/authorized_keys\" = \"keys\" }\n", nil)
			must(t, e.run("on", "-y", "m"))
		}, []string{"off", "m"}, "This touches files that decide who can log in or use sudo. Proceed? [y/N] "},
		{"files of a module that is gone", func(e *env) {
			dir := e.module("m", "", map[string]string{"system/etc/m.conf": "1"})
			must(t, e.run("on", "-y", "m"))
			must(t, os.RemoveAll(dir))
			must(t, os.WriteFile(e.hostPath(), []byte("modules = []\n"), 0o644))
		}, []string{"apply"}, "This removes the files of a module that no longer exists. Proceed? [y/N] "},
		{"nobody knows what comes along", func(e *env) {
			e.module("m", "[packages]\npacman = [\"foot\"]\n", nil)
			e.sys.Fail("pacman -Sp")
		}, []string{"on", "m"}, "This may bring packages along that it doesn't show. Proceed? [y/N] "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			tt.setup(e)
			before := e.snapshot()
			answers := []struct {
				answer   string
				terminal bool
			}{{"n\n", true}, {"", true}, {"\n", false}, {"", false}}
			if tt.name != "additions" && tt.name != "a removal" {
				answers = nil // the same for every plan
			}
			for _, no := range answers {
				a := e.typed(no.answer)
				a.terminal = no.terminal
				if err := a.run(tt.args); err == nil || !strings.Contains(err.Error(), "cancelled") {
					t.Fatalf("answer %q, terminal %v: %v\n%s", no.answer, no.terminal, err, e.out.String())
				}
				assertSame(t, before, e.snapshot())
				if !no.terminal && !strings.HasSuffix(e.out.String(), "[y/N] ") {
					t.Errorf("not a terminal, but Enter is offered:\n%s", e.out.String())
				}
			}

			err := e.typed("\n").run(tt.args)
			if !strings.Contains(e.out.String(), tt.ask) || e.questions() != 1 {
				t.Errorf("asked otherwise than %q:\n%s", tt.ask, e.out.String())
			}
			odd, login := strings.Contains(tt.ask, "arcus didn't put there"), strings.Contains(tt.ask, "log in")
			login = login && !strings.Contains(e.out.String(), " home links ") // the step names those
			if (odd || login) != strings.Contains(e.out.String(), "Files that need a look:\n        /") {
				t.Errorf("the plan has to name files if the question is about some, and only then:\n%s", e.out.String())
			}
			if yes := tt.ask == routine; yes && err != nil || !yes && (err == nil || !strings.Contains(err.Error(), "cancelled")) {
				t.Fatalf("Enter: %v\n%s", err, e.out.String())
			}
			if tt.ask != routine {
				assertSame(t, before, e.snapshot())
				must(t, e.typed("y\n").run(tt.args))
			}
			must(t, e.run("plan"))
			if !strings.Contains(e.out.String(), "Nothing to do.") {
				t.Errorf("a yes didn't do it:\n%s", e.out.String())
			}
		})
	}
}

// The plan ends with the files that make it ask, and why. That is only for whoever
// reads it: the JSON and its hash stay the same.
func TestPlanNamesFilesThatNeedALook(t *testing.T) {
	for tree, dir := range map[string]string{"home": "home/u", "system/etc": "etc"} {
		t.Run(tree, func(t *testing.T) {
			e := newEnv(t)
			at, changed := filepath.Join(e.root, dir), "changed since arcus put it there"
			if tree == "home" {
				changed = "no longer the link that arcus put there"
			}
			must(t, os.WriteFile(at+"/back", []byte("mine"), 0o644))
			must(t, os.WriteFile(at+"/taken", []byte("mine"), 0o644))
			e.module("a", "", map[string]string{tree + "/back": "1", tree + "/gone": "1", tree + "/covered": "1", tree + "/same": "1"})
			e.module("b", "", map[string]string{tree + "/covered": "2"})
			must(t, e.run("on", "-y", "a"))
			must(t, os.Remove(at+"/covered"))
			must(t, e.run("on", "-y", "b"))
			must(t, os.Rename(at+"/.arcus/back/orig", at+"/back"))
			must(t, os.Remove(at+"/gone"))
			e.module("a", "", map[string]string{tree + "/new": "1", tree + "/taken": "1"})

			must(t, e.run("plan"))
			want := "Files that need a look:"
			for _, f := range []string{
				"covered (deleted before another module's file came there)",
				"back (" + changed + ")",
				"gone (deleted since arcus put it there)",
				"taken (something is in the way)",
			} {
				want += "\n        " + at + "/" + f
			}
			if out := e.out.String(); !strings.HasSuffix(out, want+"\n") {
				t.Errorf("got\n%s\nwant at the end\n%s", out, want)
			}
			must(t, e.run("apply", "-n", "--json"))
			if strings.Contains(e.out.String(), "arcus put") {
				t.Errorf("in the JSON:\n%s", e.out.String())
			}
		})
	}
	t.Run("unreadable", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can read everything")
		}
		e := newEnv(t)
		dir := filepath.Join(e.root, "etc/sudoers.d")
		e.module("a", "", map[string]string{"system/etc/sudoers.d/a": "1"})
		must(t, e.run("on", "-y", "a"))
		e.module("a", "", map[string]string{"system/etc/sudoers.d/new": "1"})
		must(t, os.Chmod(dir, 0))
		t.Cleanup(func() { os.Chmod(dir, 0o755) })
		must(t, e.run("plan"))
		if out := e.out.String(); !strings.HasSuffix(out, "look:\n        "+dir+"/a (you can't read it)\n        "+dir+"/new (you can't read it)\n        "+dir+"/a (decides who can log in or use sudo)\n        "+dir+"/new (decides who can log in or use sudo)\n") {
			t.Errorf("got\n%s", out)
		}
	})
}

// --yes-to-routine is a yes to what Enter would be a yes to, and asks about the
// rest.
func TestYesToRoutine(t *testing.T) {
	e := newEnv(t)
	e.module("m", "[packages]\npacman = [\"foot\"]\n", nil)
	must(t, os.WriteFile(e.hostPath(), []byte("modules = [\"m\"]\n"), 0o644))
	must(t, e.app("").run([]string{"apply", "--yes-to-routine"}))
	contains(t, e.sys.Packages(), "foot")
	if e.questions() != 0 {
		t.Errorf("asked about a routine plan:\n%s", e.out.String())
	}

	must(t, os.WriteFile(e.hostPath(), []byte("modules = []\n"), 0o644))
	for _, answer := range []string{"\n", ""} {
		if err := e.typed(answer).run([]string{"apply", "--yes-to-routine"}); err == nil || !strings.Contains(err.Error(), "cancelled") {
			t.Fatalf("a removal, answer %q: %v", answer, err)
		}
	}
	contains(t, e.sys.Packages(), "foot")
	must(t, e.typed("y\n").run([]string{"apply", "--yes-to-routine"}))
	lacks(t, e.sys.Packages(), "foot")
	if e.questions() != 1 {
		t.Errorf("a removal is asked about once:\n%s", e.out.String())
	}
}

// After a yes to the plan, nothing asks again about removing packages, unless
// pacman would take more along than the plan showed.
func TestRemovalAsksOnce(t *testing.T) {
	setup := func(t *testing.T) *env {
		e := newEnv(t)
		must(t, os.MkdirAll(filepath.Join(e.home, ".config/arcus"), 0o755))
		must(t, os.WriteFile(filepath.Join(e.home, ".config/arcus/config.toml"), []byte("aur_helper = \"aurlock\"\n"), 0o644))
		e.module("m", "[packages]\npacman = [\"foot\"]\naur = [\"app\"]\n", nil)
		must(t, e.run("on", "-y", "m"))
		e.sys.SetPackages("foot", "app", "foot-lib", "app-lib")
		e.sys.SetDeps("foot-lib", "app-lib")
		e.sys.SetRequires("foot foot-lib", "app app-lib")
		e.clearLog()
		return e
	}
	removals := []string{"aurlock -Rns --noconfirm app", "pacman -Rns --noconfirm -- foot"}

	e := setup(t)
	must(t, e.typed("y\n").run([]string{"off", "m"}))
	for _, want := range []string{
		"remove AUR packages: app\n        - with the dependencies nothing else needs: app-lib\n",
		"remove packages: foot\n        - with the dependencies nothing else needs: foot-lib\n",
	} {
		if !strings.Contains(e.out.String(), want) {
			t.Errorf("the plan lacks %q:\n%s", want, e.out.String())
		}
	}
	if got := e.calls(); !slices.Equal(got, removals) || len(e.sys.Packages()) != 0 || e.questions() != 1 {
		t.Errorf("calls %q, left %v:\n%s", got, e.sys.Packages(), e.out.String())
	}

	e = setup(t)
	e.sys.SetAlsoGoing("base")
	for _, answers := range []string{"y\nn\n", "y\n\n", "y\n"} {
		err := e.typed(answers).run([]string{"off", "m"})
		if err == nil || !strings.Contains(err.Error(), "cancelled before the removal") || !strings.Contains(e.out.String(), "the plan didn't show: base\nRemove that too? [y/N]") {
			t.Fatalf("answers %q: %v\n%s", answers, err, e.out.String())
		}
	}
	if got := e.calls(); len(got) != 0 || len(e.hostModules()) != 1 {
		t.Errorf("removed without a yes: %q", got)
	}
	must(t, e.typed("y\ny\ny\n").run([]string{"off", "m"}))
	if got := e.calls(); !slices.Equal(got, removals) || e.questions() != 3 {
		t.Errorf("calls %q:\n%s", got, e.out.String())
	}

	// -y takes what pacman does, as before.
	e = setup(t)
	e.sys.SetAlsoGoing("base")
	must(t, e.run("off", "-y", "m"))
	if got := e.calls(); !slices.Equal(got, removals) || e.count("pacman -Rsp") != 0 {
		t.Errorf("-y: calls %q", got)
	}
}

// The AUR helper still asks about what it installs: a yes to the plan isn't a
// review.
func TestAURInstallStillAsks(t *testing.T) {
	e := newEnv(t)
	e.module("m", "[packages]\naur = [\"app\"]\n", nil)
	must(t, e.typed("y\n").run([]string{"on", "m"}))
	if got := e.calls(); !slices.Equal(got, []string{"yay --removemake -S --needed app"}) {
		t.Errorf("calls %q", got)
	}
}

// The plan says what an install brings along.
func TestPlanShowsDependencies(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	e.module("m", "[packages]\npacman = [\"foot\", \"mako\"]\nlocal = [\"tool\", \"user\"]\n", map[string]string{
		"pkg/tool/PKGBUILD": "pkgname=tool\npkgver=1\npkgrel=1\n",
		"pkg/user/PKGBUILD": "pkgname=user\npkgver=1\npkgrel=1\n",
	})
	e.sys.SetPackages("libc")
	e.sys.SetMeta("foot depends fcft", "fcft depends pixman", "foot depends libc",
		"tool makedepends meson", "meson depends python>=3", "tool makedepends pixman", "tool pkgdepends lua",
		"user makedepends tool", "user pkgdepends tool>=1")
	must(t, e.run("plan", "m"))
	want := `root  install packages for m: foot mako
        + with the dependencies: fcft pixman
user  build tool from m/pkg/tool
        + for the build, and removed after it if new: meson python
root  install own build for m: tool
        + with the dependencies: lua
user  build user from m/pkg/user
root  install own build for m: user
`
	if got := e.out.String(); got != want {
		t.Errorf("plan:\n%s\nwant:\n%s", got, want)
	}

	// The JSON plan and its hash are for unattended runs and don't change.
	e.clearLog()
	must(t, e.run("on", "-n", "--json", "m"))
	if strings.Contains(e.out.String(), "meson") || strings.Contains(e.out.String(), "pixman") || e.count("pacman -T") != 0 || e.count("pacman -Sp --print-format %n") != 0 {
		t.Errorf("the JSON plan looked for dependencies:\n%s\n%s", strings.Join(e.sys.Log(), "\n"), e.out.String())
	}
}

// Without what the plan removes, an install can need more than on the system as
// it is.
func TestPlanShowsWhatASwapBrings(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	e.module("old", "[packages]\npacman = [\"old\"]\n", nil)
	e.module("new", "conflicts = [\"old\"]\n[packages]\npacman = [\"new\"]\nlocal = [\"tool\"]\n", map[string]string{"pkg/tool/PKGBUILD": "pkgname=tool\npkgver=1\npkgrel=1\n"})
	e.sys.SetMeta("old provides virt", "new depends virt", "virt depends extra", "extra depends old-lib", "old depends old-lib",
		"old provides meson", "tool makedepends meson")
	e.sys.SetRequires("old old-lib")
	must(t, e.run("on", "-y", "old"))
	must(t, e.typed("y\n").run([]string{"on", "new"}))
	if out := e.out.String(); !strings.Contains(out, "+ with the dependencies: virt extra old-lib\n") ||
		!strings.Contains(out, "+ for the build, and removed after it if new: meson\n") {
		t.Errorf("plan:\n%s", out)
	}
	if got := e.sys.Packages(); !slices.Equal(got, []string{"extra", "new", "old-lib", "tool", "virt"}) {
		t.Errorf("installed %v", got)
	}
}

// The same goes for what a build and an own package need, and a build can need an
// older version of what it makes.
func TestPlanShowsWhatABuildBringsAfterASwap(t *testing.T) {
	const recipe = "pkgname=tool-git\npkgver=1\npkgrel=1\n"
	for _, tt := range []struct {
		name  string
		meta  []string
		shown string
	}{
		{"build", []string{"old provides virt", "tool-git makedepends meson", "meson depends virt", "virt depends extra"},
			"+ for the build, and removed after it if new: meson virt extra\n"},
		{"own package", []string{"old provides virt", "tool-git pkgdepends lib", "lib depends virt", "virt depends extra"},
			"+ with the dependencies: lib virt extra\n"},
		{"an own build that comes later", []string{"tool-git makedepends meson", "meson depends other"},
			"+ for the build, and removed after it if new: meson other\n"},
		{"itself", []string{"tool-git makedepends tool", "tool-git provides tool", "tool depends extra"},
			"+ for the build, and removed after it if new: tool extra\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			t.Setenv("XDG_CACHE_HOME", "")
			e.module("old", "[packages]\npacman = [\"old\"]\n", nil)
			e.module("new", "conflicts = [\"old\"]\n[packages]\nlocal = [\"tool-git\", \"other\"]\n", map[string]string{"pkg/tool-git/PKGBUILD": recipe,
				"pkg/other/PKGBUILD": strings.ReplaceAll(recipe, "tool-git", "other")})
			e.sys.SetMeta(tt.meta...)
			must(t, e.run("on", "-y", "old"))
			must(t, e.run("on", "-n", "new"))
			if out := e.out.String(); !strings.Contains(out, tt.shown) {
				t.Errorf("plan:\n%s", out)
			}
			if tt.name == "own package" {
				return // pacman -U installs these, but the fake one doesn't
			}
			must(t, e.typed("y\n").run([]string{"on", "new"}))
			if e.questions() != 1 {
				t.Errorf("asked more than once:\n%s", e.out.String())
			}
			contains(t, e.sys.Packages(), "tool-git")
		})
	}
}

// A package that the plan removes can't be what provides something after that.
func TestPlanDoesNotCountOnAProviderThatGoes(t *testing.T) {
	e := newEnv(t)
	e.module("old", "[packages]\npacman = [\"old\"]\n", nil)
	e.module("new", "conflicts = [\"old\"]\n[packages]\npacman = [\"foo\"]\n", nil)
	e.sys.SetMeta("old provides virt", "virt resolves old", "foo depends virt")
	must(t, e.run("on", "-y", "old"))
	must(t, e.run("on", "-n", "new"))
	const note = "can't tell which packages come along: old goes, and something else has to provide virt"
	if out := e.out.String(); !strings.Contains(out, note) || strings.Contains(out, "with the dependencies") {
		t.Errorf("plan:\n%s", out)
	}
	if err := e.typed("\n").run([]string{"on", "new"}); err == nil || !strings.Contains(e.out.String(), "may bring packages along that it doesn't show") {
		t.Errorf("%v\n%s", err, e.out.String())
	}
	e.sys.SetMeta("foo depends old") // only its mark went, so it comes back
	must(t, e.run("on", "-n", "new"))
	if out := e.out.String(); !strings.Contains(out, "+ with the dependencies: old\n") {
		t.Errorf("plan:\n%s", out)
	}
}

// What one step brings along is there for the next ones.
func TestPlanShowsWhatComesAlongOnce(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	e.module("old", "[packages]\npacman = [\"old\"]\n", nil)
	e.module("new", "conflicts = [\"old\"]\n[packages]\npacman = [\"foo\"]\nlocal = [\"a\", \"b\"]\n", map[string]string{
		"pkg/a/PKGBUILD": "pkgname=a\npkgver=1\npkgrel=1\n", "pkg/b/PKGBUILD": "pkgname=b\npkgver=1\npkgrel=1\n"})
	e.sys.SetMeta("old provides virt", "old provides feat", "foo provides feat", "lib depends feat", "foo depends virt", "virt depends extra",
		"a makedepends extra", "a pkgdepends lib", "b pkgdepends lib", "b pkgdepends extra")
	must(t, e.run("on", "-y", "old"))
	must(t, e.run("on", "-n", "new"))
	out := e.out.String()
	if !strings.Contains(out, "+ with the dependencies: virt extra\n") || !strings.Contains(out, "+ with the dependencies: lib\n") ||
		strings.Count(out, "with the dependencies") != 2 || strings.Contains(out, "for the build") {
		t.Errorf("plan:\n%s", out)
	}
}

// What one step brings along can't provide something once a later step replaces it.
func TestPlanDoesNotCountOnWhatALaterStepReplaces(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	e.module("m", "[packages]\npacman = [\"foo\"]\nlocal = [\"new\"]\n", map[string]string{"pkg/new/PKGBUILD": "pkgname=new\npkgver=1\npkgrel=1\n"})
	e.sys.SetMeta("foo depends old", "old provides feat", "feat depends extra", "new provides old", "new conflicts old", "new pkgdepends feat")
	must(t, e.run("on", "-n", "m"))
	if out := e.out.String(); !strings.Contains(out, "+ with the dependencies: old\n") || !strings.Contains(out, "+ with the dependencies: feat extra\n") {
		t.Errorf("plan:\n%s", out)
	}
}

// An own build that a later batch installs isn't there yet.
func TestPlanDoesNotCountOnALaterOwnBuild(t *testing.T) {
	for _, tt := range []struct{ meta, shown string }{
		{"b makedepends a", "+ with the dependencies: lib b\n"},
		{"b pkgdepends foot", "+ with the dependencies: lib\n"}, // in the same transaction
	} {
		e := newEnv(t)
		t.Setenv("XDG_CACHE_HOME", "")
		e.sys.SetPackages("foot")
		e.module("m", "[packages]\nlocal = [\"a\", \"b\"]\n", map[string]string{
			"pkg/a/PKGBUILD": "pkgname=a\npkgver=1\npkgrel=1\n", "pkg/b/PKGBUILD": "pkgname=b\npkgver=1\npkgrel=1\n"})
		e.sys.SetMeta("a pkgdepends lib", "lib depends b", tt.meta)
		must(t, e.run("on", "-n", "m"))
		if out := e.out.String(); !strings.Contains(out, tt.shown) {
			t.Errorf("%s: plan:\n%s", tt.meta, out)
		}
	}
}

// If something has to provide what goes, the plan still names what it knows.
func TestPlanShowsWhatItKnows(t *testing.T) {
	for _, needs := range []string{"makedepends", "pkgdepends"} {
		e := newEnv(t)
		t.Setenv("XDG_CACHE_HOME", "")
		e.module("m", "[packages]\npacman = [\"foo\"]\nlocal = [\"new\", \"tool\"]\n", map[string]string{
			"pkg/new/PKGBUILD": "pkgname=new\npkgver=1\npkgrel=1\n", "pkg/tool/PKGBUILD": "pkgname=tool\npkgver=1\npkgrel=1\n"})
		e.sys.SetMeta("foo depends old", "old provides feat", "feat depends old", "extra depends third", "new provides old", "new conflicts old",
			"tool makedepends new", "tool "+needs+" feat", "tool "+needs+" extra")
		must(t, e.run("on", "-n", "m"))
		if out := e.out.String(); !strings.Contains(out, "can't tell which packages come along") || !strings.Contains(out, ": feat extra third\n") {
			t.Errorf("%s: plan:\n%s", needs, out)
		}
	}
}

// What goes only after an installation or a build is still there for it.
func TestPlanCountsOnlyWhatGoesBefore(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	e.sys.SetPackages("river")
	e.sys.SetMeta("foo depends river", "river depends wlroots", "river-git provides river", "river-git conflicts river", "river-git makedepends river")
	e.module("m", "[packages]\npacman = [\"foo\"]\nlocal = [\"river-git\"]\n",
		map[string]string{"pkg/river-git/PKGBUILD": "pkgname=river-git\npkgver=1\npkgrel=1\n"})
	must(t, e.run("on", "-n", "m"))
	if out := e.out.String(); !strings.Contains(out, "river\n") || strings.Contains(out, "wlroots") || strings.Contains(out, "with the dependencies") || strings.Contains(out, "for the build") {
		t.Errorf("plan:\n%s", out)
	}
}

// Root finds what the user can't see in a directory only root can read.
func TestEnterIsNoForUnreadablePlaces(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read everything")
	}
	e := newEnv(t)
	dir := filepath.Join(e.root, "etc/wireguard")
	must(t, os.MkdirAll(dir, 0o755))
	must(t, os.WriteFile(filepath.Join(dir, "wg0.conf"), []byte("mine"), 0o600))
	must(t, os.Chmod(dir, 0))
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	e.module("vpn", "", map[string]string{"system/etc/wireguard/wg0.conf": "module's"})
	err := e.typed("\n").run([]string{"on", "vpn"})
	if err == nil || !strings.Contains(e.out.String(), "This touches files that arcus didn't put there, that changed since or that you can't read. Proceed? [y/N] ") {
		t.Errorf("%v\n%s", err, e.out.String())
	}
}

// Nobody but root can tell whether a sudoers file was deleted on purpose.
func TestEnterIsNoForSudoersThatMayBeGone(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read everything")
	}
	e := newEnv(t)
	dir := e.module("a", "", map[string]string{"system/etc/a.conf": "1"})
	e.module("b", "", map[string]string{"system/etc/sudoers.d/b": "1"})
	must(t, e.run("on", "-y", "a"))
	must(t, e.run("on", "-y", "b"))
	must(t, os.WriteFile(filepath.Join(dir, "system/etc/a.conf"), []byte("2"), 0o644))
	sudoers := filepath.Join(e.root, "etc/sudoers.d")
	must(t, os.Remove(filepath.Join(sudoers, "b")))
	must(t, os.Chmod(sudoers, 0))
	t.Cleanup(func() { os.Chmod(sudoers, 0o755) })
	if err := e.typed("\n").run([]string{"apply"}); err == nil || !strings.Contains(e.out.String(), "This touches files that arcus didn't put there, that changed since or that you can't read and touches files that decide who can log in or use sudo. Proceed? [y/N] ") {
		t.Errorf("%v\n%s", err, e.out.String())
	}
}

// arcus can't tell whether a file that only root can read is still its own.
func TestEnterIsNoForUnreadableFilesOfArcus(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read everything")
	}
	e := newEnv(t)
	dir := e.module("vpn", "", map[string]string{"system/etc/wg0.conf": "1"})
	must(t, e.run("on", "-y", "vpn"))
	must(t, os.WriteFile(filepath.Join(dir, "system/etc/wg0.conf"), []byte("2"), 0o644))
	must(t, os.Chmod(filepath.Join(e.root, "etc/wg0.conf"), 0))
	if err := e.typed("\n").run([]string{"apply"}); err == nil || !strings.Contains(e.out.String(), "This touches files that arcus didn't put there, that changed since or that you can't read. Proceed? [y/N] ") {
		t.Errorf("%v\n%s", err, e.out.String())
	}
}

// A yes to the plan covers the build dependencies that it showed: they come and
// go without a question. For anything else pacman asks, through makepkg.
func TestBuildDependenciesAskOnce(t *testing.T) {
	const recipe = "pkgname=tool\npkgver=1\npkgrel=1\n[ -z \"$PKGDEST\" ] || echo \"${FROM_PROFILE:-none}\" > \"$HOME/profile\"\n"
	const install, uninstall = "pacman -S --needed --asdeps --noconfirm -- ", "pacman -Rnu --noconfirm -- "
	const asking = "makepkg --syncdeps --rmdeps --force --clean in tool"
	setup := func(t *testing.T) *env {
		e := newEnv(t)
		t.Setenv("XDG_CACHE_HOME", "")
		must(t, os.WriteFile(filepath.Join(e.root, "etc/profile"), []byte("export FROM_PROFILE=read\n"), 0o644))
		e.module("m", "[packages]\nlocal = [\"tool\"]\n", map[string]string{"pkg/tool/PKGBUILD": recipe})
		e.sys.SetMeta("tool makedepends meson>=1", "meson depends python")
		return e
	}
	installs := "-U --asexplicit --noconfirm -- "

	t.Run("as shown", func(t *testing.T) {
		e := setup(t)
		must(t, e.typed("\n").run([]string{"on", "m"}))
		want := []string{install + "meson>=1", asking, uninstall + "meson python", installs}
		if got := e.calls(); !slices.Equal(got, want) || e.count("sudo pacman") != 2 || e.questions() != 1 {
			t.Errorf("calls %q\nwant %q\n%s", got, want, e.out.String())
		}
		if got := e.sys.Packages(); !slices.Equal(got, []string{"tool"}) {
			t.Errorf("left %v", got)
		}
		if got := e.read("home/u/profile"); got != "read\n" {
			t.Errorf("/etc/profile wasn't read after installing dependencies: %q", got)
		}
	})
	t.Run("nothing missing", func(t *testing.T) {
		e := setup(t)
		e.sys.SetPackages("meson")
		must(t, e.typed("\n").run([]string{"on", "m"}))
		if got := e.calls(); !slices.Equal(got, []string{asking, installs}) {
			t.Errorf("calls %q", got)
		}
		if got := e.read("home/u/profile"); got != "none\n" {
			t.Errorf("profile: %q", got)
		}
		contains(t, e.sys.Packages(), "meson")
	})
	// Between the plan and the build.
	during := func(e *env, change func()) error {
		a := e.typed("")
		answer := strings.NewReader("y\n")
		a.stdin = readerFunc(func(p []byte) (int, error) {
			if change != nil {
				change()
				change = nil
			}
			return answer.Read(p)
		})
		return a.run([]string{"on", "m"})
	}
	t.Run("more than shown", func(t *testing.T) {
		e := setup(t)
		err := during(e, func() { e.sys.SetMeta("tool makedepends meson>=1", "meson depends python", "python depends tk") })
		// The makepkg of these tests installs nothing itself.
		if err == nil || !strings.Contains(e.out.String(), "tool now also needs what the plan didn't show, so pacman asks: tk\n") {
			t.Fatalf("%v\n%s", err, e.out.String())
		}
		if got := e.calls(); !slices.Equal(got, []string{asking}) {
			t.Errorf("calls %q", got)
		}
	})
	t.Run("pacman refuses", func(t *testing.T) {
		e := setup(t)
		err := during(e, func() { e.sys.Fail("pacman -S") })
		if err == nil || !strings.Contains(e.out.String(), "makepkg tries again, and pacman asks") {
			t.Fatalf("%v\n%s", err, e.out.String())
		}
		if got := e.calls(); !slices.Equal(got, []string{install + "meson>=1", asking}) || len(e.sys.Packages()) != 0 {
			t.Errorf("calls %q", got)
		}
	})
	t.Run("the build fails", func(t *testing.T) {
		e := setup(t)
		e.sys.Fail("makepkg")
		if err := e.typed("\n").run([]string{"on", "m"}); err == nil || !strings.HasSuffix(err.Error(), "building tool: makepkg: exit status 1") {
			t.Fatal(err)
		}
		if got := e.sys.Packages(); len(got) != 0 {
			t.Errorf("left %v", got)
		}
	})
	t.Run("wanted meanwhile", func(t *testing.T) {
		e := setup(t)
		e.module("m", "[packages]\nlocal = [\"tool\"]\n", map[string]string{"pkg/tool/PKGBUILD": recipe +
			fmt.Sprintf("[ -z \"$PKGDEST\" ] || { grep -vx python '%[1]s/deps' > '%[1]s/d'; mv '%[1]s/d' '%[1]s/deps'; }\n", e.sys.Dir)})
		must(t, e.typed("\n").run([]string{"on", "m"}))
		if got := e.sys.Packages(); !slices.Equal(got, []string{"python", "tool"}) {
			t.Errorf("left %v, want what was installed explicitly during the build to stay", got)
		}
	})
	t.Run("-y", func(t *testing.T) {
		e := setup(t)
		e.sys.SetPackages("meson")
		must(t, e.run("on", "-y", "m"))
		if got := e.calls(); !slices.Equal(got, []string{"makepkg --syncdeps --rmdeps --force --clean --noconfirm in tool", installs}) || e.count("pacman -T") != 0 {
			t.Errorf("calls %q", got)
		}
	})
}

// Runs that nobody answers call what they called before, whatever the plan
// shows to somebody who reads it.
func TestUnattendedRunsStayAsTheyWere(t *testing.T) {
	for _, flags := range [][]string{{"-y"}, {"--non-interactive", "--plan-hash"}} {
		t.Run(flags[0], func(t *testing.T) {
			e := newEnv(t)
			t.Setenv("XDG_CACHE_HOME", "")
			e.module("old", "[packages]\npacman = [\"gone\"]\n", nil)
			must(t, e.run("on", "-y", "old"))
			e.sys.SetPackages("gone", "gone-lib", "river-classic", "meson")
			e.sys.SetDeps("gone-lib")
			e.sys.SetRequires("gone gone-lib")
			e.sys.SetAlsoGoing("base")
			e.module("new", "conflicts = [\"old\"]\n[packages]\npacman = [\"river\"]\nlocal = [\"tool\"]\n", map[string]string{
				"pkg/tool/PKGBUILD": "pkgname=tool\npkgver=1\npkgrel=1\n",
			})
			e.sys.SetMeta("river conflicts river-classic", "river depends wlroots", "tool makedepends meson")
			args := append([]string{"on"}, flags...)
			makepkg := "makepkg --syncdeps --rmdeps --force --clean --noconfirm in tool"
			if flags[0] != "-y" {
				must(t, e.run("on", "-n", "--json", "new"))
				var prev previewJSON
				must(t, json.Unmarshal(e.out.Bytes(), &prev))
				args = append(args, prev.PlanHash)
				makepkg = "makepkg --force --clean --noconfirm in tool"
			}
			e.clearLog()
			must(t, e.run(append(args, "new")...))
			want := []string{"pacman -Rns --noconfirm -- gone", "pacman -Rdd --noconfirm -- river-classic",
				"pacman -S --needed --noconfirm -- river", makepkg, "-U --asexplicit --noconfirm -- "}
			if got := e.calls(); !slices.Equal(got, want) {
				t.Errorf("calls %q\nwant  %q", got, want)
			}
			for _, call := range []string{"sudo", "pacman -T", "pacman -Rsp", "pacman -Sp --print-format %n"} {
				if e.count(call) != 0 {
					t.Errorf("%s was called", call)
				}
			}
			if e.questions() != 0 || strings.Contains(e.out.String(), "wlroots") {
				t.Errorf("output:\n%s", e.out.String())
			}
		})
	}
}

// clean names everything that goes, and stops if pacman would remove more.
func TestCleanShowsWhatGoes(t *testing.T) {
	e := newEnv(t)
	e.module("m", "[packages]\npacman = [\"foot\"]\n", nil)
	must(t, e.run("on", "-y", "m"))
	// lib was installed by hand, but only tool needs it. An earlier version said
	// that it stays as a dependency, and then removed it with tool.
	e.sys.SetPackages("foot", "tool", "lib", "lib-data", "shared", "x")
	e.sys.SetDeps("lib-data")
	e.sys.SetRequires("tool lib", "lib lib-data", "tool shared", "foot shared")
	must(t, e.run("clean", "-n"))
	want := `root  mark as dependencies (no module lists them; other packages need them): shared
root  remove packages no module lists, with the dependencies nothing else needs: lib tool x
        - these dependencies: lib-data
`
	if got := e.out.String(); got != want {
		t.Errorf("clean -n:\n%s\nwant:\n%s", got, want)
	}

	if err := e.typed("\n").run([]string{"clean"}); err == nil || !strings.Contains(e.out.String(), "This removes packages. Proceed? [y/N]") {
		t.Fatalf("Enter: %v\n%s", err, e.out.String())
	}
	e.sys.SetAlsoGoing("base", "linux")
	if err := e.typed("y\n").run([]string{"clean"}); err == nil || !strings.Contains(err.Error(), "didn't show: base linux; nothing was removed") {
		t.Fatalf("more than shown: %v", err)
	}
	contains(t, e.sys.Packages(), "tool", "lib", "x")
	e.sys.SetAlsoGoing()
	must(t, e.typed("y\n").run([]string{"clean"}))
	if got := e.sys.Packages(); !slices.Equal(got, []string{"foot", "shared"}) {
		t.Errorf("left %v", got)
	}

	// Nothing comes along by the plan, and root still looks.
	e.sys.SetPackages("foot", "x")
	e.sys.SetAlsoGoing("base")
	if err := e.typed("y\n").run([]string{"clean"}); err == nil || !strings.Contains(err.Error(), "didn't show: base; nothing was removed") {
		t.Fatalf("more than nothing: %v", err)
	}
	e.sys.SetAlsoGoing()

	// Only marks.
	e.sys.SetPackages("foot", "shared")
	e.sys.SetRequires("foot shared")
	e.sys.SetDeps("foot", "shared")
	must(t, e.typed("\n").run([]string{"clean"}))
	lacks(t, e.sys.Deps(), "foot")
}

// With -y, clean and the doctor output of status do what they always did.
func TestUnattendedCleanStaysAsItWas(t *testing.T) {
	e := newEnv(t)
	e.module("m", "[packages]\npacman = [\"foot\"]\n", nil)
	must(t, e.run("on", "-y", "m"))
	e.sys.SetPackages("foot", "tool", "lib")
	e.sys.SetRequires("tool lib")
	e.sys.SetAlsoGoing("base")
	must(t, e.run("status", "--json"))
	if out := e.out.String(); !strings.Contains(out, ": lib\\n") || !strings.Contains(out, ": tool\\n") {
		t.Errorf("status:\n%s", out)
	}
	e.clearLog()
	must(t, e.run("clean", "-y"))
	want := []string{"pacman -D --asdeps -- lib", "pacman -Rns --noconfirm -- tool"}
	if got := e.calls(); !slices.Equal(got, want) || e.count("pacman -Rsp") != 0 || e.count("pacman -Qi") != 0 {
		t.Errorf("calls %q, want %q\n%q", got, want, e.sys.Log())
	}
	if want := `root  mark as dependencies (no module lists them; other packages need them): lib
root  remove packages no module lists, with the dependencies nothing else needs: tool
`; !strings.HasPrefix(e.out.String(), want) {
		t.Errorf("clean -y:\n%s", e.out.String())
	}
	if got := e.sys.Packages(); !slices.Equal(got, []string{"foot"}) {
		t.Errorf("left %v", got)
	}
}

func TestEnterForTheMachineModule(t *testing.T) {
	e := newEnv(t)
	must(t, os.MkdirAll(filepath.Join(e.root, "proc/self"), 0o755))
	must(t, os.WriteFile(filepath.Join(e.root, "proc/self/mounts"), []byte("/dev/sda2 / ext4 rw 0 0\n"), 0o644))
	e.sys.SetPackages("linux")
	must(t, e.typed("\n").run([]string{"machine"}))

	const ask = "This removes lines or files, which can be your own. Proceed? [y/N]"
	manifest := filepath.Join(e.root, "etc/arcus/modules/machine/module.toml")
	data, err := os.ReadFile(manifest)
	must(t, err)
	must(t, os.WriteFile(manifest, append(data, "# mine\n"...), 0o644))
	if err := e.typed("\n").run([]string{"machine"}); err == nil || !strings.Contains(e.out.String(), ask) {
		t.Fatalf("an edited file: %v\n%s", err, e.out.String())
	}
	must(t, e.typed("y\n").run([]string{"machine"}))

	must(t, os.WriteFile(manifest, bytes.Repeat([]byte("\n"), 1_000_000), 0o644))
	if err := e.typed("\n").run([]string{"machine"}); err == nil || !strings.Contains(e.out.String(), "too large") || !strings.Contains(e.out.String(), ask) {
		t.Fatalf("too large for a diff: %v\n%s", err, e.out.String())
	}
	must(t, e.typed("y\n").run([]string{"machine"}))

	extra := filepath.Join(e.root, "etc/arcus/modules/machine/system/etc/mine")
	must(t, os.MkdirAll(filepath.Dir(extra), 0o755))
	must(t, os.WriteFile(extra, nil, 0o644))
	// A link to nothing doesn't hide what comes after it.
	must(t, os.Symlink("missing", filepath.Join(e.root, "etc/arcus/modules/machine/dangling")))
	if err := e.typed("\n").run([]string{"machine"}); err == nil || !strings.Contains(e.out.String(), ask) ||
		!strings.Contains(e.out.String(), "- system/etc/mine\n") || !strings.Contains(e.out.String(), "- dangling\n") {
		t.Fatalf("%v\n%s", err, e.out.String())
	}
	must(t, e.typed("y\n").run([]string{"machine"}))

	// A link with the right contents is replaced only along with something else.
	mine := filepath.Join(e.root, "mine.toml")
	must(t, os.Rename(manifest, mine))
	must(t, os.Symlink(mine, manifest))
	must(t, e.typed("\n").run([]string{"machine"}))
	if !strings.Contains(e.out.String(), "is up to date") {
		t.Fatal(e.out.String())
	}
	withoutLast := data[:bytes.LastIndexByte(data[:len(data)-1], '\n')+1]
	must(t, os.WriteFile(mine, withoutLast, 0o644))
	if err := e.typed("\n").run([]string{"machine"}); err == nil || !strings.Contains(e.out.String(), ask) || !strings.Contains(e.out.String(), "- module.toml (as a link)\n") {
		t.Fatalf("a link: %v\n%s", err, e.out.String())
	}
}

// Deleting a module and claiming a home take a typed yes.
func TestEnterIsNoForRmAndClaim(t *testing.T) {
	e := newEnv(t)
	dir := e.module("m", "", nil)
	if err := e.typed("\n").run([]string{"rm", "m"}); err == nil || !strings.Contains(e.out.String(), "[y/N]") {
		t.Errorf("rm: %v\n%s", err, e.out.String())
	}
	if _, err := os.Stat(dir); err != nil {
		t.Error(err)
	}
	if err := e.typed("\n").run([]string{"claim"}); err == nil || !strings.Contains(e.out.String(), "[y/N]") {
		t.Errorf("claim: %v\n%s", err, e.out.String())
	}
}

// An Enter from before the question isn't an answer to it.
func TestTypedAheadEnterDoesNotCount(t *testing.T) {
	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skip(err)
	}
	defer ptmx.Close()
	var n, unlock uint32
	for req, arg := range map[uintptr]*uint32{syscall.TIOCGPTN: &n, syscall.TIOCSPTLCK: &unlock} {
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, ptmx.Fd(), req, uintptr(unsafe.Pointer(arg))); errno != 0 {
			t.Fatal(errno)
		}
	}
	terminal, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()

	for answer, want := range map[string]bool{"n\n": false, "\n": true} {
		ptmx.WriteString("\n\n")
		out, w := io.Pipe()
		go func() {
			buf := make([]byte, 256)
			for seen := ""; !strings.Contains(seen, "[Y/n]"); {
				n, err := out.Read(buf)
				if err != nil {
					return
				}
				seen += string(buf[:n])
			}
			ptmx.WriteString(answer)
			_, _ = io.Copy(io.Discard, out)
		}()
		a := &app{ctx: t.Context(), stdin: terminal, stdout: w, terminal: true}
		if got := a.confirm("Proceed?", true); got != want {
			t.Errorf("answer %q = %v, want %v", answer, got, want)
		}
		w.Close()
	}
}
