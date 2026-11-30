package layer

import (
	"os"
	"path/filepath"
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

		// Symlink-to-dir at .arcus.
		outside := filepath.Join(sb.root, "outside")
		must(t, os.MkdirAll(outside, 0o755))
		must(t, os.Symlink(outside, backupRoot(host)))
		if link, err := sb.s.checkBackupDirs(host, true); link != backupRoot(host) || err != nil {
			t.Fatalf("checkBackupDirs(symlink .arcus) = %q, %v; want symlink hit", link, err)
		}
		if err := sb.s.ensureBackupDir(host); err == nil {
			t.Fatal("ensureBackupDir succeeded over symlink .arcus")
		}
		// pruneBackupDirs never removes or follows a symlink .arcus.
		sb.s.pruneBackupDirs(host)
		if !exists(backupRoot(host)) || !exists(outside) {
			t.Fatal("pruneBackupDirs touched symlink .arcus")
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
