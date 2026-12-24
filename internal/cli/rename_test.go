package cli

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type mvCrash struct{}

// mvUntilCrash runs 'arcus mv old new' and crashes it at the n-th change of
// either half, the module directory or the host file.
func (e *env) mvUntilCrash(n int) (crashed bool, err error) {
	a, count := e.app(""), 0
	a.crashHook = func() {
		if count++; count == n {
			panic(mvCrash{})
		}
	}
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(mvCrash); !ok {
				panic(r)
			}
			crashed = true
		}
	}()
	return false, a.run([]string{"mv", "old", "new"})
}

// 'arcus mv' that crashes at any point is finished by the same command, also
// after edits to the module, and nothing else touches the layers until then.
func TestMvCrashPoints(t *testing.T) {
	const manifest = "groups = [\"audio\", \"video\"]\n"
	for n := 1; ; n++ {
		e := newEnv(t)
		must(t, os.WriteFile(filepath.Join(e.home, ".rc"), []byte("ORIGINAL"), 0o644))
		must(t, os.WriteFile(filepath.Join(e.root, "etc/x.conf"), []byte("ORIGINAL"), 0o644))
		before := e.snapshot()
		oldDir := e.module("old", manifest, map[string]string{
			"home/.rc": "old", "home/.dropped": "old",
			"system/etc/x.conf": "old", "system/etc/dropped.conf": "old",
		})
		e.module("top", "", map[string]string{"home/.rc": "top", "system/etc/x.conf": "top"})
		apply := func(modules string) {
			must(t, os.WriteFile(e.hostPath(), []byte("modules = ["+modules+"]\n"), 0o644))
			must(t, e.run("apply", "-y"))
		}
		apply(`"old", "top"`)
		newDir := filepath.Join(filepath.Dir(oldDir), "new")

		crashed, err := e.mvUntilCrash(n)
		if !crashed {
			must(t, err)
			// Both records, the relinked home file, a backup and its ledger
			// in each half, the new ledgers, the old ones, both states, the
			// directory, the host file and both records again.
			t.Logf("%d crash points", n-1)
			if n < 18 {
				t.Errorf("only %d crash points", n-1)
			}
			break
		}

		pending := false
		for _, system := range []bool{false, true} {
			pending = pending || e.loadedHalf(system).layer.CheckRenaming() != nil
		}
		if pending {
			dir := oldDir
			if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
				dir = newDir
			}
			for _, args := range [][]string{
				{"apply", "-y"}, {"plan"}, {"off", "-y", "top"}, {"clean", "-n"},
				{"rm", "-y", filepath.Base(dir)}, {"new", "other"}, {"mv", "top", "new"}, {"mv", "old", "other"},
			} {
				if err := e.run(args...); err == nil || !strings.Contains(err.Error(), "'arcus mv old new'") {
					t.Fatalf("crash %d: %v = %v, want the command that finishes the rename", n, args, err)
				}
			}
			if err := e.run("doctor", "--fix"); err == nil || !strings.Contains(e.out.String(), "'arcus mv old new'") || strings.Contains(e.out.String(), "arcus apply") {
				t.Fatalf("crash %d: doctor --fix = %v:\n%s", n, err, e.out.String())
			}

			// Edits the interrupted run knew nothing about.
			must(t, os.WriteFile(filepath.Join(dir, "module.toml"), []byte(strings.Replace(manifest, `"audio", `, "", 1)), 0o644))
			must(t, os.Remove(filepath.Join(dir, "home/.dropped")))
			must(t, os.Remove(filepath.Join(dir, "system/etc/dropped.conf")))
			if err := e.run("mv", "old", "new"); err != nil {
				t.Fatalf("crash %d: finishing mv: %v", n, err)
			}
		}

		if got := e.hostModules(); !slices.Equal(got, []string{"new", "top"}) {
			t.Fatalf("crash %d: host modules = %v", n, got)
		}
		for _, system := range []bool{false, true} {
			if st := e.state(system); !slices.Equal(st.Modules, []string{"new", "top"}) || st.Has("old") {
				t.Fatalf("crash %d: state = %+v", n, st)
			}
			if err := e.loadedHalf(system).layer.CheckInterrupted(); err != nil {
				t.Fatalf("crash %d: %v", n, err)
			}
		}
		must(t, e.run("apply", "-y"))
		must(t, e.run("doctor"))
		if pending {
			lacks(t, e.sys.Groups(), "audio")
		}
		apply("")
		assertSame(t, before, e.snapshot())
		lacks(t, e.sys.Groups(), "audio", "video")
	}
}

func TestMvFailuresKeepOrDropTheRecord(t *testing.T) {
	recorded := func(e *env) bool { return e.loadedHalf(false).layer.CheckRenaming() != nil }
	setup := func(t *testing.T) *env {
		e := newEnv(t)
		e.module("old", "", map[string]string{"home/.rc": "old", "system/etc/x.conf": "old"})
		must(t, e.run("on", "-y", "old"))
		return e
	}

	t.Run("cancelled sudo changes nothing", func(t *testing.T) {
		e := setup(t)
		a := e.app("")
		a.sudo = func([]string) error { return errors.New("sudo: a password is required") }
		if err := a.run([]string{"mv", "old", "new"}); err == nil || !strings.Contains(err.Error(), "nothing was changed") {
			t.Fatalf("mv = %v", err)
		}
		if recorded(e) {
			t.Fatal("the rename is still recorded")
		}
		must(t, e.run("apply", "-y"))
	})

	t.Run("sudo that fails after renaming keeps it", func(t *testing.T) {
		e := setup(t)
		a := e.app("")
		run := a.sudo
		a.sudo = func(args []string) error { return errors.Join(run(args), errors.New("killed")) }
		if err := a.run([]string{"mv", "old", "new"}); err == nil || !strings.Contains(err.Error(), "re-run 'arcus mv old new'") {
			t.Fatalf("mv = %v", err)
		}
		if !recorded(e) {
			t.Fatal("the rename is no longer recorded")
		}
		sudos := e.sudos
		must(t, e.run("mv", "old", "new"))
		if e.sudos != sudos {
			t.Error("the finished system half asked for sudo again")
		}
		must(t, e.run("doctor"))
	})

	t.Run("killed sudo leaves root running", func(t *testing.T) {
		e := setup(t)
		a := e.app("")
		run, late := a.sudo, func() error { return nil }
		a.sudo = func(args []string) error {
			late = func() error { return run(args) }
			return exec.Command("sh", "-c", "kill -9 $$").Run()
		}
		if err := a.run([]string{"mv", "old", "new"}); err == nil || !strings.Contains(err.Error(), "re-run 'arcus mv old new'") {
			t.Fatalf("mv = %v", err)
		}
		// Root still holds the lock when the rename is resumed.
		a = e.app("")
		a.sudo = func([]string) error { return errors.New("locked") }
		if err := a.run([]string{"mv", "old", "new"}); err == nil || !recorded(e) {
			t.Fatalf("mv = %v, recorded = %v", err, recorded(e))
		}
		must(t, late())
		must(t, e.run("mv", "old", "new"))
		must(t, e.run("doctor"))
	})

	t.Run("lost module directory", func(t *testing.T) {
		e := setup(t)
		if crashed, err := e.mvUntilCrash(3); !crashed {
			t.Fatalf("no crash: %v", err)
		}
		dir := filepath.Join(e.home, ".config/arcus/modules")
		must(t, os.Rename(filepath.Join(dir, "old"), filepath.Join(e.root, "away")))
		if err := e.run("mv", "old", "new"); err == nil || !strings.Contains(err.Error(), "put it back") {
			t.Fatalf("mv = %v", err)
		}
		must(t, os.Rename(filepath.Join(e.root, "away"), filepath.Join(dir, "old")))
		must(t, e.run("mv", "old", "new"))
		must(t, e.run("doctor"))
	})
}
