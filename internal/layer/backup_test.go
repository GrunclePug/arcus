package layer

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseAndRetagBackupPath(t *testing.T) {
	host := "/home/u/.config/foo/bar.conf"

	tests := []struct {
		backup      string
		wantTag     string
		wantGrouped bool
		wantOK      bool
	}{
		{"/home/u/.config/foo/.arcus/bar.conf/orig", "orig", true, true},
		{"/home/u/.config/foo/.arcus/bar.conf/desktop", "desktop", true, true},
		{"/home/u/.config/foo/.arcus/bar.conf/gaming.2", "gaming", true, true},
		{"/home/u/.config/foo/.arcus/bar.conf/foreign", "foreign", true, true},
		{"/home/u/.config/foo/.arcus/bar.conf/foreign.3", "foreign", true, true},
		{"/home/u/.config/foo/.arcus/bar.conf/.1", "", false, false},
		{"/home/u/.config/foo/.arcus/bar.conf/sub/orig", "", false, false},
		{"/home/u/.config/foo/bar.conf.orig", "orig", false, true},
		{"/home/u/.config/foo/bar.conf.desktop.2", "desktop", false, true},
		{"/home/u/.config/foo/bar.conf.other/x", "", false, false},
		{"/home/u/.config/foo/other.conf.orig", "", false, false},
	}
	for _, tc := range tests {
		tag, grouped, ok := parseBackupPath(host, tc.backup)
		if tag != tc.wantTag || grouped != tc.wantGrouped || ok != tc.wantOK {
			t.Errorf("parseBackupPath(%q) = (%q, %v, %v), want (%q, %v, %v)",
				tc.backup, tag, grouped, ok, tc.wantTag, tc.wantGrouped, tc.wantOK)
		}
	}

	if got := retagBackupBase(host, "/home/u/.config/foo/.arcus/bar.conf/old.2", "new"); got != "/home/u/.config/foo/.arcus/bar.conf/new" {
		t.Errorf("retagBackupBase(grouped) = %q", got)
	}
	if got := retagBackupBase(host, "/home/u/.config/foo/bar.conf.old.2", "new"); got != "/home/u/.config/foo/bar.conf.new" {
		t.Errorf("retagBackupBase(legacy) = %q", got)
	}
}

func TestIsLegacyForeignAside(t *testing.T) {
	host := "/etc/app.conf"
	tags := map[string]bool{"orig": true, "lower": true}

	for _, yes := range []string{
		"/etc/app.conf.arcus-foreign",
		"/etc/app.conf.arcus-foreign.2",
		"/etc/app.conf.lower.arcus-foreign",
		"/etc/app.conf.lower.1.arcus-foreign.2",
		"/etc/app.conf.orig.arcus-foreign",
	} {
		if !isLegacyForeignAside(host, yes, tags) {
			t.Errorf("isLegacyForeignAside(%q) = false, want true", yes)
		}
	}
	for _, no := range []string{
		"/etc/app.conf.orig",
		"/etc/app.conf.lower",
		"/etc/app.conf.unknown.arcus-foreign",
		"/etc/app.conf.arcus-foreign/sub",
		"/etc/other.conf.arcus-foreign",
	} {
		if isLegacyForeignAside(host, no, tags) {
			t.Errorf("isLegacyForeignAside(%q) = true, want false", no)
		}
	}
}

func TestEnsureCheckAndPruneBackupDir(t *testing.T) {
	t.Run("inherits parent perms without group/other write and prunes cleanly", func(t *testing.T) {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			for _, tc := range []struct {
				parentMode os.FileMode
				wantMode   os.FileMode
			}{
				{0o755, 0o755},
				{0o775, 0o755},
				{0o750, 0o750},
				{0o700, 0o700},
				{0o711, 0o711},
			} {
				dir := filepath.Join(sb.host, "m-"+tc.parentMode.String())
				must(t, os.MkdirAll(dir, 0o755))
				must(t, os.Chmod(dir, tc.parentMode))
				host := filepath.Join(dir, "bar.conf")

				must(t, sb.s.ensureBackupDir(host))
				for _, d := range []string{backupRoot(host), backupBucket(host)} {
					fi, err := os.Lstat(d)
					must(t, err)
					if fi.Mode().Perm() != tc.wantMode {
						t.Errorf("parent %04o -> %s mode = %04o, want %04o", tc.parentMode, d, fi.Mode().Perm(), tc.wantMode)
					}
				}
				if link, err := sb.s.checkBackupDirs(host, sb.s.Copy); link != "" || err != nil {
					t.Errorf("checkBackupDirs after ensure = %q, %v; want clean", link, err)
				}

				// User file inside bucket keeps both dirs intact; removing it allows prune.
				keep := filepath.Join(backupBucket(host), "user-note")
				must(t, os.WriteFile(keep, []byte("keep"), 0o644))
				sb.s.pruneBackupDirs(host)
				if !exists(keep) {
					t.Fatal("pruneBackupDirs removed non-empty bucket")
				}
				must(t, os.Remove(keep))
				sb.s.pruneBackupDirs(host)
				if exists(backupRoot(host)) {
					t.Errorf("pruneBackupDirs left empty %s behind", backupRoot(host))
				}
			}
		})
	})

	t.Run("obstructions and unsafe system dir modes refused", func(t *testing.T) {
		sb := newSandbox(t, halves[1])
		host := filepath.Join(sb.host, "sub", "bar.conf")
		must(t, os.MkdirAll(filepath.Dir(host), 0o755))

		// Regular file at .arcus.
		must(t, os.WriteFile(backupRoot(host), []byte("file"), 0o644))
		if link, err := sb.s.checkBackupDirs(host, true); link != "" || err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("checkBackupDirs(file .arcus) = %q, %v", link, err)
		}
		if err := sb.s.ensureBackupDir(host); err == nil {
			t.Fatal("ensureBackupDir succeeded over file .arcus")
		}
		must(t, os.Remove(backupRoot(host)))

		// Symlink-to-dir at .arcus containing an empty dir matching filepath.Base(host).
		outside := filepath.Join(sb.root, "outside")
		outsideBucket := filepath.Join(outside, filepath.Base(host))
		must(t, os.MkdirAll(outsideBucket, 0o755))
		must(t, os.Symlink(outside, backupRoot(host)))
		if link, err := sb.s.checkBackupDirs(host, true); link != backupRoot(host) || err != nil {
			t.Fatalf("checkBackupDirs(symlink .arcus) = %q, %v; want symlink hit", link, err)
		}
		if err := sb.s.ensureBackupDir(host); err == nil {
			t.Fatal("ensureBackupDir succeeded over symlink .arcus")
		}
		// pruneBackupDirs never follows a symlink .arcus or removes directories inside its target.
		sb.s.pruneBackupDirs(host)
		if !exists(backupRoot(host)) || !exists(outsideBucket) {
			t.Fatal("pruneBackupDirs followed symlink .arcus and touched target")
		}
		must(t, os.Remove(backupRoot(host)))

		// Group-writable .arcus refused in system half when checkOwner=true.
		must(t, os.Mkdir(backupRoot(host), 0o755))
		must(t, os.Chmod(backupRoot(host), 0o775))
		if _, err := sb.s.checkBackupDirs(host, true); err == nil || !strings.Contains(err.Error(), "group/world writable") {
			t.Fatalf("checkBackupDirs(0775) err = %v", err)
		}
		if err := sb.s.ensureBackupDir(host); err == nil || !strings.Contains(err.Error(), "group/world writable") {
			t.Fatalf("ensureBackupDir(0775) err = %v", err)
		}
	})
}

func TestBackupDirObstructionsRefused(t *testing.T) {
	obstruct := func(t *testing.T, sb *sandbox, path, kind string) {
		t.Helper()
		must(t, os.RemoveAll(path))
		switch kind {
		case "file":
			must(t, os.WriteFile(path, []byte("not a dir"), 0o644))
		case "symlink":
			outside := filepath.Join(sb.root, "outside-"+filepath.Base(path))
			must(t, os.MkdirAll(outside, 0o755))
			must(t, os.Symlink(outside, path))
		}
	}

	for _, kind := range []string{"file", "symlink"} {
		for _, where := range []string{"root", "bucket"} {
			t.Run(kind+" at "+where, func(t *testing.T) {
				eachHalf(t, func(t *testing.T, sb *sandbox) {
					sb.hostFile("sub/rc", "original")
					sb.moduleFile("a", "sub/rc", "from a")
					host := filepath.Join(sb.host, "sub/rc")
					target := backupRoot(host)
					if where == "bucket" {
						must(t, os.MkdirAll(backupRoot(host), 0o755))
						target = backupBucket(host)
					}
					obstruct(t, sb, target, kind)

					if _, err := sb.s.Preview("a", nil, nil, nil, nil, nil); err == nil {
						t.Fatalf("Preview succeeded with %s obstructing %s", kind, where)
					}
					if err := sb.activate("a"); err == nil {
						t.Fatalf("Activate succeeded with %s obstructing %s", kind, where)
					}
					sb.assertNoLedgers()

					// Clear obstruction, activate cleanly, then replace .arcus or bucket.
					// Deactivate (normal and -f), Rollback, and Audit must refuse instead
					// of treating ENOTDIR as a missing/restored backup.
					must(t, os.RemoveAll(backupRoot(host)))
					must(t, sb.activate("a"))
					saved := filepath.Join(sb.root, "saved-arcus")
					must(t, os.Rename(backupRoot(host), saved))
					if where == "bucket" {
						must(t, os.MkdirAll(backupRoot(host), 0o755))
					}
					obstruct(t, sb, target, kind)

					for _, force := range []bool{false, true} {
						if err := sb.deactivate("a", force); err == nil {
							t.Fatalf("Deactivate(force=%v) succeeded with %s at %s", force, kind, where)
						}
						sb.wantEntries("a", 1)
					}
					if err := sb.s.Rollback("a"); err == nil {
						t.Fatalf("Rollback succeeded with %s at %s", kind, where)
					}
					sb.wantEntries("a", 1)

					findings, _, err := sb.s.Audit("a", sb.stack)
					must(t, err)
					if len(findings) == 0 {
						t.Fatalf("Audit reported no findings for %s at %s", kind, where)
					}

					// Restore real .arcus and verify teardown converges.
					must(t, os.RemoveAll(backupRoot(host)))
					must(t, os.Rename(saved, backupRoot(host)))
					must(t, sb.deactivate("a", false))
					if got := sb.read("sub/rc"); got != "original" {
						t.Fatalf("rc = %q, want original restored", got)
					}
					sb.assertNoLedgers()
				})
			})
		}
	}

	t.Run("force deactivate with no prior backup refuses obstructed .arcus", func(t *testing.T) {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			sb.moduleFile("p", "rc", "from p")
			must(t, sb.activate("p"))
			must(t, os.Remove(filepath.Join(sb.host, "rc")))
			sb.hostFile("rc", "edited")
			must(t, os.WriteFile(filepath.Join(sb.host, BackupDir), []byte("file"), 0o644))

			if err := sb.deactivate("p", true); err == nil || !strings.Contains(err.Error(), "not a directory") {
				t.Fatalf("Deactivate(-f) err = %v, want not-a-directory refusal", err)
			}
			if got := sb.read("rc"); got != "edited" {
				t.Fatalf("rc changed on refusal: %q", got)
			}
			sb.wantEntries("p", 1)
		})
	})

	t.Run("CheckRename refuses obstructed grouped backup", func(t *testing.T) {
		for _, kind := range []string{"file", "symlink"} {
			t.Run(kind, func(t *testing.T) {
				eachHalf(t, func(t *testing.T, sb *sandbox) {
					sb.moduleFile("old", "rc", "from old")
					sb.moduleFile("top", "rc", "from top")
					must(t, sb.activate("old"))
					must(t, sb.activate("top"))
					host := filepath.Join(sb.host, "rc")
					obstruct(t, sb, backupRoot(host), kind)

					oldDir := sb.s.Dirs["old"]
					newDir := filepath.Join(filepath.Dir(oldDir), "new")
					err := sb.s.CheckRename("old", "new", oldDir, newDir, sb.stack)
					if err == nil {
						t.Fatalf("CheckRename succeeded with %s obstructing .arcus", kind)
					}
					if kind == "file" && !strings.Contains(err.Error(), "not a directory") {
						t.Fatalf("CheckRename err = %v, want not-a-directory refusal", err)
					}
					if kind == "symlink" && !strings.Contains(err.Error(), "is a symlink") {
						t.Fatalf("CheckRename err = %v, want symlink refusal", err)
					}
				})
			})
		}
	})
}

func TestBuriedForeignAsideUsesHostBucket(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("foo/rc", "original")
		sb.moduleFile("a", "foo/rc", "from a")
		sb.moduleFile("b", "foo/rc", "from b")
		must(t, sb.activate("a"))
		must(t, sb.activate("b"))

		// Modify a's buried deployment inside foo/.arcus/rc/a.
		buried := filepath.Join(sb.host, "foo/.arcus/rc/a")
		must(t, os.Remove(buried))
		must(t, os.WriteFile(buried, []byte("user buried edit"), 0o644))

		must(t, sb.deactivate("a", true))
		if got := sb.read("foo/.arcus/rc/foreign"); got != "user buried edit" {
			t.Fatalf("buried aside = %q, want user buried edit at foo/.arcus/rc/foreign", got)
		}
		if exists(filepath.Join(sb.host, "foo/.arcus/rc/.arcus")) {
			t.Fatal("buried -f aside nested a second .arcus directory inside the bucket")
		}
		if got := sb.read("foo/rc"); got != "from b" {
			t.Fatalf("foo/rc = %q, want from b", got)
		}

		// Turning b off restores original and keeps the foreign aside intact.
		must(t, sb.deactivate("b", false))
		if got := sb.read("foo/rc"); got != "original" {
			t.Fatalf("foo/rc = %q, want original", got)
		}
		if got := sb.read("foo/.arcus/rc/foreign"); got != "user buried edit" {
			t.Fatalf("foreign aside lost after b teardown: %q", got)
		}
		sb.assertNoLedgers()
	})
}

func TestMixedLegacyAndGroupedStack(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("f", "orig f")
		sb.hostFile("g", "orig g")
		sb.moduleFile("old", "f", "old f")
		sb.moduleFile("old", "g", "old g")
		sb.moduleFile("top", "f", "top f")
		sb.moduleFile("top", "g", "top g")
		before := sb.snapshot()

		must(t, sb.activate("old"))
		must(t, sb.activate("top"))

		// Rewrite old's f backup and top's f backup to pre-0.17.0 legacy sidecars,
		// while leaving g in the grouped .arcus/g/ layout.
		oldL, err := sb.s.LoadLedger("old")
		must(t, err)
		for i := range oldL.Entries {
			if filepath.Base(oldL.Entries[i].Host) == "f" {
				legacy := filepath.Join(sb.host, "f.orig")
				must(t, os.Rename(oldL.Entries[i].Backup, legacy))
				oldL.Entries[i].Backup = legacy
			}
		}
		must(t, sb.s.saveLedger(oldL))

		topL, err := sb.s.LoadLedger("top")
		must(t, err)
		for i := range topL.Entries {
			if filepath.Base(topL.Entries[i].Host) == "f" {
				legacy := filepath.Join(sb.host, "f.old")
				must(t, os.Rename(topL.Entries[i].Backup, legacy))
				sb.s.pruneBackupDirs(topL.Entries[i].Host)
				topL.Entries[i].Backup = legacy
			}
		}
		must(t, sb.s.saveLedger(topL))

		// Rename retags f.old -> f.new in-place and .arcus/g/old -> .arcus/g/new in-place.
		oldDir, newDir := sb.s.Dirs["old"], filepath.Join(sb.profDir, "new")
		must(t, os.Rename(oldDir, newDir))
		delete(sb.s.Dirs, "old")
		sb.s.Dirs["new"] = newDir
		must(t, sb.s.Rename("old", "new", oldDir, newDir, sb.stack))
		sb.stack = []string{"new", "top"}

		if got := sb.read("f.new"); got != "old f" {
			t.Errorf("legacy backup not retagged in-place: f.new = %q", got)
		}
		if exists(filepath.Join(sb.host, ".arcus/f")) {
			t.Error("Rename migrated legacy backup into .arcus/f instead of retagging in-place")
		}
		if got := sb.read(".arcus/g/new"); got != "old g" {
			t.Errorf("grouped backup not retagged in-place: .arcus/g/new = %q", got)
		}

		// Splicing new out under top transfers both legacy f.orig and grouped .arcus/g/orig cleanly.
		must(t, sb.deactivate("new", false))
		must(t, sb.deactivate("top", false))
		assertSame(t, before, sb.snapshot())
		sb.assertNoLedgers()
	})
}

func TestUnprivilegedSystemPreviewAndAuditWithRestrictedBackupDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory mode bits")
	}
	sb := newSandbox(t, halves[1])
	sb.hostFile("a.conf", "orig a")
	sb.hostFile("b.conf", "orig b")
	sb.moduleFile("a", "a.conf", "from a")
	sb.moduleFile("b", "b.conf", "from b")
	must(t, sb.activate("a"))

	// Make .arcus unreadable/unsearchable as if owned 0700 by root.
	arcusDir := filepath.Join(sb.host, BackupDir)
	must(t, os.Chmod(arcusDir, 0o000))
	t.Cleanup(func() { _ = os.Chmod(arcusDir, 0o755) })

	entries, err := sb.s.Preview("b", sb.stack, sb.stack, nil, nil, nil)
	if err != nil {
		t.Fatalf("unprivileged system Preview failed on restricted .arcus: %v", err)
	}
	if len(entries) != 1 || entries[0].Backup != filepath.Join(sb.host, ".arcus/b.conf/orig") {
		t.Fatalf("Preview entries = %+v", entries)
	}

	findings, notes, err := sb.s.Audit("a", sb.stack)
	must(t, err)
	if len(findings) != 0 {
		t.Errorf("Audit on restricted .arcus reported findings: %v", findings)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "cannot inspect without root") {
		t.Errorf("Audit notes = %v, want 1 root-only note", notes)
	}
}

func TestReservedBackupDirRejectedInTreeAndStale(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.moduleFile("bad", "sub/.arcus/foo", "bad")
		if _, err := sb.s.Preview("bad", nil, nil, nil, nil, nil); err == nil || !strings.Contains(err.Error(), `reserved directory ".arcus"`) {
			t.Fatalf("Preview(.arcus) err = %v, want reserved directory error", err)
		}
		if err := sb.activate("bad"); err == nil || !strings.Contains(err.Error(), `reserved directory ".arcus"`) {
			t.Fatalf("Activate(.arcus) err = %v, want reserved directory error", err)
		}

		// A pre-0.17.0 ledger with a .arcus entry refuses Stale while the file
		// remains in the module, and drops it cleanly via '-' once deleted.
		src := sb.moduleFile("legacy", "sub/.arcus/old", "old")
		host := filepath.Join(sb.host, "sub/.arcus/old")
		must(t, sb.s.saveLedger(&Ledger{
			Version: LedgerVersion,
			Module:  "legacy",
			Status:  StatusActive,
			Entries: []Entry{{Host: host, Src: src, Kind: KindLink}},
		}))
		if _, err := sb.s.Stale("legacy"); err == nil || !strings.Contains(err.Error(), `reserved directory ".arcus"`) {
			t.Fatalf("Stale(existing .arcus) err = %v, want reserved directory error", err)
		}
		must(t, os.Remove(src))
		changes, err := sb.s.Stale("legacy")
		must(t, err)
		if len(changes) != 1 || changes[0].Op != '-' || changes[0].Host != host {
			t.Fatalf("Stale(deleted .arcus) = %+v, want single '-' removal", changes)
		}
	})
}

func TestCrashInsideEnsureAndPruneBackupDirConverges(t *testing.T) {
	for _, h := range halves {
		t.Run(h.name+"/activate-fresh-arcus", func(t *testing.T) {
			for n := 1; ; n++ {
				sb := newSandbox(t, h)
				sb.hostFile("fresh", "ORIGINAL")
				sb.moduleFile("a", "fresh", "from a")
				before := sb.snapshot()

				crashed, err := runUntilCrash(sb, n, func() error { return sb.s.Activate(context.Background(), "a", nil) })
				must(t, err)
				if !crashed {
					if n == 1 {
						t.Fatal("no crash points hit")
					}
					break
				}
				sb.assertLedgerCovers(before, before)
				must(t, sb.s.Rollback("a"))
				assertSame(t, before, sb.snapshot())
				sb.assertNoLedgers()
			}
		})

		t.Run(h.name+"/deactivate-prunes-arcus", func(t *testing.T) {
			for n := 1; ; n++ {
				sb := newSandbox(t, h)
				sb.hostFile("fresh", "ORIGINAL")
				sb.moduleFile("a", "fresh", "from a")
				before := sb.snapshot()
				must(t, sb.activate("a"))

				crashed, err := runUntilCrash(sb, n, func() error { return sb.deactivate("a", false) })
				must(t, err)
				if !crashed {
					assertSame(t, before, sb.snapshot())
					break
				}
				sb.assertLedgerCovers(before, before)
				must(t, sb.deactivate("a", false))
				assertSame(t, before, sb.snapshot())
				sb.assertNoLedgers()
			}
		})
	}
}

func TestDanglingBackupsDualLayoutAndForeignAsides(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("f", "original")
		sb.moduleFile("p", "f", "from p")
		must(t, sb.activate("p")) // references .arcus/f/orig

		// The record of a redeploy is no module, so its name is no backup tag.
		must(t, sb.s.saveLedger(&Ledger{Module: RedeployLedger, Status: StatusActive}))

		// Plant grouped dangling backups, grouped foreign asides (including a dir),
		// legacy dangling backups, legacy direct + buried foreign asides, and
		// noise files that must be ignored.
		wantDangling := []string{
			sb.hostFile(".arcus/f/p.2", "stray grouped"),
			sb.hostFile("f.orig", "stray legacy orig"),
			sb.hostFile("f.p.1", "stray legacy p"),
		}
		foreignDir := filepath.Join(sb.host, ".arcus/f/foreign.2")
		must(t, os.MkdirAll(filepath.Join(foreignDir, "inner"), 0o755))
		wantForeign := []string{
			sb.hostFile(".arcus/f/foreign", "grouped aside"),
			sb.hostFile(".arcus/f/foreign.1", "grouped aside 1"),
			foreignDir,
			sb.hostFile("f.arcus-foreign", "legacy aside"),
			sb.hostFile("f.arcus-foreign.1", "legacy aside 1"),
			sb.hostFile("f.p.arcus-foreign", "legacy buried aside"),
			sb.hostFile("f.p.1.arcus-foreign.2", "legacy buried aside 2"),
		}
		// Ignored: user files, temp links, RedeployLedger name, unrelated sidecars.
		sb.hostFile(".arcus/f/notes.txt", "user note")
		sb.hostFile(".arcus/f/p.arcus-tmp", "temp")
		sb.hostFile(".arcus/f/"+RedeployLedger, "not a module tag")
		sb.hostFile("f.foreign", "not a legacy aside")
		sb.hostFile("f.unrelated", "unrelated")

		// Also verify a ledger-only host whose source was removed from the module
		// is still scanned.
		removedSrc := sb.moduleFile("q", "removed", "from q")
		must(t, sb.activate("q"))
		must(t, os.Remove(removedSrc))
		wantDangling = append(wantDangling, sb.hostFile(".arcus/removed/orig", "stray for removed"))

		slices.Sort(wantDangling)
		slices.Sort(wantForeign)

		gotDangling, gotForeign, err := sb.s.DanglingBackups()
		must(t, err)
		if !slices.Equal(gotDangling, wantDangling) {
			t.Errorf("dangling:\n got  %v\n want %v", gotDangling, wantDangling)
		}
		if !slices.Equal(gotForeign, wantForeign) {
			t.Errorf("foreign:\n got  %v\n want %v", gotForeign, wantForeign)
		}
	})

	t.Run("skips symlinked and unreadable .arcus directories silently", func(t *testing.T) {
		sb := newSandbox(t, halves[1])
		outside := filepath.Join(sb.root, "outside")
		must(t, os.MkdirAll(filepath.Join(outside, "rc"), 0o755))
		must(t, os.WriteFile(filepath.Join(outside, "rc/orig"), []byte("outside"), 0o644))
		must(t, os.WriteFile(filepath.Join(outside, "rc/foreign"), []byte("outside"), 0o644))

		// Symlinked .arcus
		sb.moduleFile("p", "symroot/rc", "p")
		must(t, os.MkdirAll(filepath.Join(sb.host, "symroot"), 0o755))
		must(t, os.Symlink(outside, filepath.Join(sb.host, "symroot/.arcus")))

		// Symlinked .arcus/<base>
		sb.moduleFile("p", "symbucket/rc", "p")
		must(t, os.MkdirAll(filepath.Join(sb.host, "symbucket/.arcus"), 0o755))
		must(t, os.Symlink(filepath.Join(outside, "rc"), filepath.Join(sb.host, "symbucket/.arcus/rc")))

		// Unreadable .arcus (EACCES)
		if os.Geteuid() != 0 {
			sb.moduleFile("p", "priv/rc", "p")
			privArcus := filepath.Join(sb.host, "priv/.arcus")
			must(t, os.MkdirAll(filepath.Join(privArcus, "rc"), 0o755))
			must(t, os.WriteFile(filepath.Join(privArcus, "rc/orig"), []byte("hidden"), 0o644))
			must(t, os.Chmod(privArcus, 0o000))
			t.Cleanup(func() { _ = os.Chmod(privArcus, 0o755) })
		}

		dangling, foreign, err := sb.s.DanglingBackups()
		must(t, err)
		if len(dangling) != 0 || len(foreign) != 0 {
			t.Fatalf("got dangling=%v foreign=%v, want empty", dangling, foreign)
		}
	})
}

func TestPruneDoesNotFollowSymlinkedArcusOnDeactivate(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		// Entry with no backup (e.Backup == ""): Deactivate still runs
		// pruneBackupDirs and must never follow sub/.arcus -> outside to
		// remove outside/rc.
		sb.moduleFile("p", "sub/rc", "from p")
		must(t, sb.activate("p"))

		outside := filepath.Join(sb.root, "outside")
		outsideChild := filepath.Join(outside, "rc")
		must(t, os.MkdirAll(outsideChild, 0o755))
		must(t, os.Symlink(outside, filepath.Join(sb.host, "sub", BackupDir)))

		must(t, sb.deactivate("p", false))
		if !exists(outsideChild) {
			t.Fatal("Deactivate pruned empty directory through symlinked .arcus")
		}
		if !exists(filepath.Join(sb.host, "sub", BackupDir)) {
			t.Fatal("Deactivate removed symlinked .arcus")
		}
		sb.assertNoLedgers()
	})
}

func TestSystemTeardownAndRollbackRefuseWritableBackupDir(t *testing.T) {
	sb := newSandbox(t, halves[1])
	sb.hostFile("rc", "original")
	sb.moduleFile("p", "rc", "from p")
	must(t, sb.activate("p"))

	arcusDir := filepath.Join(sb.host, BackupDir)
	must(t, os.Chmod(arcusDir, 0o775))
	t.Cleanup(func() { _ = os.Chmod(arcusDir, 0o755) })

	for _, force := range []bool{false, true} {
		if err := sb.deactivate("p", force); err == nil || !strings.Contains(err.Error(), "group/world writable") {
			t.Fatalf("Deactivate(force=%v) on 0775 .arcus err = %v", force, err)
		}
		sb.wantEntries("p", 1)
	}
	if err := sb.s.Rollback("p"); err == nil || !strings.Contains(err.Error(), "group/world writable") {
		t.Fatalf("Rollback on 0775 .arcus err = %v", err)
	}
	sb.wantEntries("p", 1)
	if got := sb.read("rc"); got != "from p" {
		t.Fatalf("live file changed on refusal: %q", got)
	}

	must(t, os.Chmod(arcusDir, 0o755))
	must(t, sb.deactivate("p", false))
	if got := sb.read("rc"); got != "original" {
		t.Fatalf("rc = %q, want original", got)
	}
	sb.assertNoLedgers()
}

func TestDeactivateRefusesReadOnlyBackupBucketBeforeRemovingLiveFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory mode bits")
	}
	for _, mode := range []os.FileMode{0o555, 0o300} {
		t.Run(mode.String(), func(t *testing.T) {
			eachHalf(t, func(t *testing.T, sb *sandbox) {
				sb.hostFile("rc", "original")
				sb.moduleFile("p", "rc", "from p")
				must(t, sb.activate("p"))

				bucket := filepath.Join(sb.host, BackupDir, "rc")
				must(t, os.Chmod(bucket, mode))
				t.Cleanup(func() { _ = os.Chmod(bucket, 0o755) })

				if err := sb.deactivate("p", false); err == nil {
					t.Fatalf("Deactivate succeeded with %04o backup bucket", mode)
				}
				if got := sb.read("rc"); got != "from p" {
					t.Fatalf("live rc was removed or altered despite %04o backup bucket: %q", mode, got)
				}
				sb.wantEntries("p", 1)

				if err := sb.s.Rollback("p"); err == nil {
					t.Fatalf("Rollback succeeded with %04o backup bucket", mode)
				}
				if got := sb.read("rc"); got != "from p" {
					t.Fatalf("live rc was removed or altered by Rollback despite %04o backup bucket: %q", mode, got)
				}
				sb.wantEntries("p", 1)

				must(t, os.Chmod(bucket, 0o755))
				must(t, sb.deactivate("p", false))
				if got := sb.read("rc"); got != "original" {
					t.Fatalf("rc = %q, want original restored", got)
				}
				sb.assertNoLedgers()
			})
		})
	}
}

func TestSameHostMixedLegacyOriginalUnderGroupedUpperBackup(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("h", "ORIGINAL")
		sb.moduleFile("a", "h", "from a")
		sb.moduleFile("b", "h", "from b")
		before := sb.snapshot()

		must(t, sb.activate("a"))
		// Rewrite a's backup to a pre-0.17.0 legacy sidecar h.orig.
		aL, err := sb.s.LoadLedger("a")
		must(t, err)
		legacy := filepath.Join(sb.host, "h.orig")
		must(t, os.Rename(aL.Entries[0].Backup, legacy))
		sb.s.pruneBackupDirs(aL.Entries[0].Host)
		aL.Entries[0].Backup = legacy
		must(t, sb.s.saveLedger(aL))

		// Stack b on top of the SAME host path h -> grouped .arcus/h/a.
		must(t, sb.activate("b"))
		if got := sb.read(".arcus/h/a"); got != "from a" {
			t.Fatalf(".arcus/h/a = %q, want from a", got)
		}

		// Deactivate a first: splices legacy h.orig into b and removes .arcus/h/a + empty .arcus.
		must(t, sb.deactivate("a", false))
		if exists(filepath.Join(sb.host, BackupDir)) {
			t.Fatal("empty .arcus left behind after splicing out grouped upper backup")
		}
		if got := sb.read("h"); got != "from b" {
			t.Fatalf("h = %q, want from b", got)
		}

		// Deactivate b: restores legacy h.orig back to h.
		must(t, sb.deactivate("b", false))
		assertSame(t, before, sb.snapshot())
		sb.assertNoLedgers()
	})
}

func TestCrashInsideForceDeactivateAndMidLoopObstruction(t *testing.T) {
	for _, h := range halves {
		t.Run(h.name+"/force-deactivate-crash-points", func(t *testing.T) {
			for n := 1; ; n++ {
				sb := newSandbox(t, h)
				sb.hostFile("fresh", "ORIGINAL")
				sb.moduleFile("a", "fresh", "from a")
				must(t, sb.activate("a"))
				must(t, os.Remove(filepath.Join(sb.host, "fresh")))
				sb.hostFile("fresh", "USER EDIT")

				crashed, err := runUntilCrash(sb, n, func() error { return sb.deactivate("a", true) })
				must(t, err)
				if !crashed {
					if n == 1 {
						t.Fatal("no crash points hit")
					}
					break
				}
				must(t, sb.deactivate("a", true))
				if got := sb.read("fresh"); got != "ORIGINAL" {
					t.Fatalf("crash %d: fresh = %q, want ORIGINAL", n, got)
				}
				if got := sb.read(".arcus/fresh/foreign"); got != "USER EDIT" {
					t.Fatalf("crash %d: foreign aside = %q, want USER EDIT", n, got)
				}
				if exists(filepath.Join(sb.host, ".arcus/fresh/foreign.1")) {
					t.Fatalf("crash %d: duplicate foreign.1 aside created on retry", n)
				}
				sb.assertNoLedgers()
			}
		})

		t.Run(h.name+"/activate-mid-loop-backup-obstruction-rolls-back", func(t *testing.T) {
			sb := newSandbox(t, h)
			sb.hostFile("dir1/f1", "orig 1")
			sb.hostFile("dir2/f2", "orig 2")
			sb.moduleFile("p", "dir1/f1", "from p 1")
			sb.moduleFile("p", "dir2/f2", "from p 2")
			before := sb.snapshot()

			// Obstruct dir2/.arcus right after dir1/f1 is deployed (mid-loop).
			dir2Arcus := filepath.Join(sb.host, "dir2", BackupDir)
			obstructed := false
			sb.s.CrashHook = func() {
				if !obstructed && exists(filepath.Join(sb.host, "dir1", BackupDir, "f1", "orig")) {
					obstructed = true
					_ = os.WriteFile(dir2Arcus, []byte("mid-loop blocker"), 0o644)
				}
			}
			err := sb.activate("p")
			sb.s.CrashHook = nil
			if !obstructed {
				t.Fatal("mid-loop hook never fired")
			}
			if err == nil || !strings.Contains(err.Error(), "not a directory") {
				t.Fatalf("Activate err = %v, want mid-loop not-a-directory refusal", err)
			}
			must(t, os.Remove(dir2Arcus))
			assertSame(t, before, sb.snapshot())
			sb.assertNoLedgers()
		})
	}
}

func TestSymlinkedTargetTopLevelBackupAndPrune(t *testing.T) {
	root := t.TempDir()
	realHome := filepath.Join(root, "real-home")
	must(t, os.MkdirAll(realHome, 0o755))
	linkHome := filepath.Join(root, "link-home")
	must(t, os.Symlink(realHome, linkHome))

	modDir := filepath.Join(root, "modules", "shell")
	must(t, os.MkdirAll(filepath.Join(modDir, "home"), 0o755))
	must(t, os.WriteFile(filepath.Join(modDir, "home", ".bashrc"), []byte("from shell\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(realHome, ".bashrc"), []byte("original\n"), 0o644))

	s := NewHome(linkHome, filepath.Join(root, "state"), map[string]string{"shell": modDir})
	must(t, s.Activate(context.Background(), "shell", nil))

	if data, err := os.ReadFile(filepath.Join(linkHome, ".bashrc")); err != nil || string(data) != "from shell\n" {
		t.Fatalf(".bashrc = %q (%v), want from shell", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(linkHome, BackupDir, ".bashrc", "orig")); err != nil || string(data) != "original\n" {
		t.Fatalf("backup = %q (%v), want original", data, err)
	}

	// Normal deactivate restores original and prunes .arcus even though linkHome is a symlink.
	must(t, s.Deactivate(context.Background(), "shell", []string{"shell"}, false))
	if data, err := os.ReadFile(filepath.Join(linkHome, ".bashrc")); err != nil || string(data) != "original\n" {
		t.Fatalf("restored .bashrc = %q (%v), want original", data, err)
	}
	if exists(filepath.Join(linkHome, BackupDir)) {
		t.Fatal("empty .arcus left behind under symlinked Target")
	}

	// Forced -f deactivate also succeeds under symlinked Target.
	must(t, s.Activate(context.Background(), "shell", nil))
	must(t, os.Remove(filepath.Join(linkHome, ".bashrc")))
	must(t, os.WriteFile(filepath.Join(linkHome, ".bashrc"), []byte("edited\n"), 0o644))
	must(t, s.Deactivate(context.Background(), "shell", []string{"shell"}, true))
	if data, err := os.ReadFile(filepath.Join(linkHome, BackupDir, ".bashrc", ForeignTag)); err != nil || string(data) != "edited\n" {
		t.Fatalf("foreign aside = %q (%v), want edited", data, err)
	}
}
