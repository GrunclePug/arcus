package layer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// legacyBackup moves the backup of module's entry for etc/<rel> to the
// sidecar path arcus used before 0.17.0.
func (sb *sandbox) legacyBackup(module, rel, tag string) {
	sb.t.Helper()
	l, err := sb.s.LoadLedger(module)
	must(sb.t, err)
	i := l.find(filepath.Join(sb.host, rel))
	legacy := filepath.Join(sb.host, rel+"."+tag)
	must(sb.t, os.Rename(l.Entries[i].Backup, legacy))
	l.Entries[i].Backup = legacy
	must(sb.t, sb.s.saveLedger(l))
}

// A rename that crashes at any point is finished by running it again, on both
// halves and for both backup layouts, even when the module lost a file in
// between. No temporary link stays, and what the user has under such a name
// does.
func TestRenameCrashPoints(t *testing.T) {
	for _, h := range halves {
		t.Run(h.name, func(t *testing.T) {
			crashes := 0
			for n := 1; ; n++ {
				sb := newSandbox(t, h)
				sb.hostFile("f", "ORIGINAL")
				sb.hostFile("g", "ORIGINAL")
				sb.hostFile("own.arcus-tmp", "the user's")
				must(t, os.Symlink("own", filepath.Join(sb.host, "own.arcus-tmp.1")))
				sb.moduleFile("old", "f", "old")
				sb.moduleFile("old", "g", "old")
				dropped := sb.moduleFile("old", "own", "old")
				sb.moduleFile("top", "f", "top")
				sb.moduleFile("top2", "g", "top2")
				before := sb.snapshot()
				for _, m := range []string{"old", "top", "top2"} {
					must(t, sb.activate(m))
				}
				sb.legacyBackup("top2", "g", "old")

				oldDir, newDir := sb.s.Dirs["old"], filepath.Join(sb.profDir, "new")
				rename := func() error { return sb.s.Rename("old", "new", oldDir, newDir, sb.stack) }
				crashed, err := runUntilCrash(sb, n, rename)
				if !crashed {
					must(t, err)
					break
				}
				crashes++
				if err := sb.s.CheckRenaming(); err == nil || !strings.Contains(err.Error(), "arcus mv old new") {
					t.Fatalf("crash %d: CheckRenaming = %v, want the command that finishes it", n, err)
				}
				must(t, os.Remove(dropped))
				must(t, rename())
				must(t, sb.s.FinishRename())
				must(t, sb.s.CheckRenaming())

				if l, err := sb.s.LoadLedger("old"); err != nil || l != nil {
					t.Fatalf("crash %d: old ledger left behind: %v %v", n, l, err)
				}
				for module, want := range map[string]string{"top": ".arcus/f/new", "top2": "g.new"} {
					l, err := sb.s.LoadLedger(module)
					must(t, err)
					want = filepath.Join(sb.host, want)
					if got := l.Entries[0].Backup; got != want || !exists(want) {
						t.Fatalf("crash %d: %s records backup %s (on disk: %v), want %s", n, module, got, exists(got), want)
					}
				}
				if dangling, _, err := sb.s.DanglingBackups(); err != nil || len(dangling) != 0 {
					t.Fatalf("crash %d: dangling backups %v (%v)", n, dangling, err)
				}

				must(t, os.Rename(oldDir, newDir))
				delete(sb.s.Dirs, "old")
				sb.s.Dirs["new"] = newDir
				sb.stack[0] = "new"
				for _, m := range []string{"new", "top2", "top"} {
					must(t, sb.deactivate(m, false))
				}
				assertSame(t, before, sb.snapshot())
			}
			// The record, two backups, two ledgers holding them, the new
			// ledger and the old one; home links on top.
			if crashes < 7 {
				t.Errorf("only %d crash points", crashes)
			}
		})
	}
}

func TestRenameRecord(t *testing.T) {
	setup := func(t *testing.T) (sb *sandbox, oldDir, newDir string) {
		sb = newSandbox(t, halves[0])
		sb.moduleFile("old", "f", "old")
		sb.moduleFile("top", "f", "top")
		must(t, sb.activate("old"))
		must(t, sb.activate("top"))
		return sb, sb.s.Dirs["old"], filepath.Join(sb.profDir, "new")
	}

	t.Run("another rename is refused until the first is finished", func(t *testing.T) {
		sb, oldDir, newDir := setup(t)
		_, err := sb.s.BeginRename("old", "new", oldDir, newDir, sb.stack)
		must(t, err)
		for _, to := range []string{"other", "new"} {
			err := sb.s.Rename("top", to, sb.s.Dirs["top"], filepath.Join(sb.profDir, to), sb.stack)
			if err == nil || !strings.Contains(err.Error(), "arcus mv old new") {
				t.Errorf("Rename(top, %s) = %v, want the interrupted rename", to, err)
			}
		}
		if err := sb.s.CheckInterrupted(); err == nil {
			t.Error("CheckInterrupted ignores the rename")
		}
	})

	t.Run("a file that took a planned backup path is kept", func(t *testing.T) {
		sb, oldDir, newDir := setup(t)
		_, err := sb.s.BeginRename("old", "new", oldDir, newDir, sb.stack)
		must(t, err)
		sb.hostFile(".arcus/f/new", "someone else's")
		before := sb.snapshot()
		if err := sb.s.Rename("old", "new", oldDir, newDir, sb.stack); err == nil || !strings.Contains(err.Error(), "move it away") {
			t.Fatalf("Rename = %v, want a refusal naming the file", err)
		}
		assertSame(t, before, sb.snapshot())
	})

	t.Run("unknown format refused", func(t *testing.T) {
		sb, oldDir, newDir := setup(t)
		must(t, os.WriteFile(sb.s.RenamingPath(), []byte(`{"version": 2, "old": "old", "new": "new"}`), 0o644))
		for _, err := range []error{sb.s.CheckInterrupted(), sb.s.Rename("old", "new", oldDir, newDir, sb.stack)} {
			if err == nil || !strings.Contains(err.Error(), "format 2") {
				t.Errorf("err = %v, want the format refused", err)
			}
		}
	})
}
