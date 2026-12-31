package layer

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func (sb *sandbox) redeploy(names []string, force bool) error {
	return sb.s.Redeploy(context.Background(), sb.stack, 0, names, nil, force, sb.record)
}

func (sb *sandbox) record(stack []string) error {
	sb.stack = stack
	return nil
}

// An interrupted redeploy can be finished, also if that is cut short again, and
// leaves the same behind as one that wasn't.
func TestFinishRedeployAfterACrashAtAnyPoint(t *testing.T) {
	for _, h := range halves {
		t.Run(h.name, func(t *testing.T) {
			start := func() *sandbox {
				sb := newSandbox(t, h)
				sb.hostFile("both", "original")
				sb.moduleFile("a", "both", "a")
				sb.moduleFile("a", "dir/x", "a")
				sb.moduleFile("a", "gone/x", "a")
				sb.moduleFile("b", "both", "b")
				must(t, sb.activate("a"))
				must(t, sb.activate("b"))
				must(t, os.RemoveAll(filepath.Join(sb.module("a"), sb.s.Subdir, "etc/dir")))
				must(t, os.RemoveAll(filepath.Join(sb.module("a"), sb.s.Subdir, "etc/gone")))
				sb.moduleFile("a", "dir", "a file now")
				sb.moduleFile("a", "new/x", "a")
				sb.moduleFile("c", "both", "c")
				return sb
			}
			names := []string{"b", "c", "a"}
			ref := start()
			before := ref.snapshot()
			must(t, ref.redeploy(names, false))
			want := ref.snapshot()
			for n := 1; ; n++ {
				for m := 1; ; m++ {
					sb := start()
					if crashed, err := runUntilCrash(sb, n, func() error { return sb.redeploy(names, false) }); !crashed {
						must(t, err)
						return
					}
					finish := func() error { return sb.s.FinishRedeploy(sb.record) }
					again, err := runUntilCrash(sb, m, finish)
					must(t, err)
					must(t, finish())
					if got := sb.snapshot(); !maps.Equal(got, want) && !maps.Equal(got, before) {
						t.Fatalf("crash at %d, then at %d: %q", n, m, got)
					}
					must(t, sb.redeploy(names, false))
					assertSame(t, want, sb.snapshot())
					if !again {
						break
					}
				}
			}
		})
	}
}

// The original can hold the same as the copy that replaced it.
func TestRedeployKeepsAnOriginalThatWasPutBack(t *testing.T) {
	for _, covered := range []bool{false, true} {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			host := sb.hostFile("f", "same")
			sb.moduleFile("a", "f", "same")
			sb.moduleFile("b", "f", "b")
			must(t, sb.activate("a"))
			must(t, os.Rename(filepath.Join(sb.host, ".arcus/f/orig"), host))
			if covered {
				must(t, sb.activate("b"))
			}
			sb.moduleFile("a", "f", "new")
			must(t, sb.redeploy(sb.stack, false))
			if covered {
				must(t, sb.deactivate("b", false))
			}
			if got := sb.read("f"); got != "new" {
				t.Errorf("f = %q", got)
			}
			must(t, sb.deactivate("a", false))
			if got := sb.read("f"); got != "same" {
				t.Errorf("f after off = %q", got)
			}
		})
	}
}

// A covered deployment whose backup is gone goes, unless it can be the original.
func TestRedeployOfALinkWithoutItsBackup(t *testing.T) {
	sb := newSandbox(t, halves[0])
	sb.hostFile("f", "original")
	sb.moduleFile("a", "g", "a")
	src := sb.moduleFile("a", "f", "a")
	sb.moduleFile("b", "f", "b")
	must(t, sb.activate("a"))
	must(t, sb.activate("b"))
	must(t, os.Remove(filepath.Join(sb.host, ".arcus/f/orig")))
	must(t, os.Remove(src))
	must(t, sb.redeploy(sb.stack, false))
	must(t, sb.deactivate("b", false))
	if got, ok := sb.snapshot()["f"]; ok {
		t.Errorf("f after off = %q", got)
	}
}

// What somebody put where a layer had a file is kept.
func TestRedeployKeepsWhatIsntArcuss(t *testing.T) {
	for _, tt := range []struct {
		name  string
		edit  string
		force bool
	}{
		{"on top", "f", true},
		{"covered by another layer", ".arcus/f/a", true},
		{"in a file whose backups are gone", "f", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			eachHalf(t, func(t *testing.T, sb *sandbox) {
				sb.hostFile("f", "original")
				sb.moduleFile("a", "f", "a1")
				sb.moduleFile("b", "f", "b1")
				must(t, sb.activate("a"))
				must(t, sb.activate("b"))
				if !tt.force {
					must(t, os.RemoveAll(filepath.Join(sb.host, ".arcus")))
				}
				must(t, os.Remove(filepath.Join(sb.host, tt.edit)))
				edited := sb.hostFile(tt.edit, "edited")
				sb.moduleFile("a", "f", "a2")
				sb.moduleFile("b", "f", "b2")

				if tt.force {
					before := sb.snapshot()
					if err := sb.redeploy(sb.stack, false); !errors.Is(err, ErrForeign) || !strings.Contains(err.Error(), edited) {
						t.Errorf("without -f: %v", err)
					}
					assertSame(t, before, sb.snapshot())
				}
				must(t, sb.redeploy(sb.stack, tt.force))
				if got := sb.read("f"); got != "b2" {
					t.Errorf("f = %q", got)
				}
				aside := ".arcus/f/orig"
				if tt.force {
					aside = ".arcus/f/foreign"
				}
				if got := sb.read(aside); got != "edited" {
					t.Errorf("%s = %q", aside, got)
				}
			})
		})
	}
}

// Modules that don't go together are refused before anything changes.
func TestRedeployRefusesAFileInTheWayOfADirectory(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.moduleFile("a", "x", "a")
		must(t, sb.activate("a"))
		before := sb.snapshot()
		sb.moduleFile("a", "d", "a file")
		sb.moduleFile("b", "d/x", "in a directory")
		if err := sb.redeploy([]string{"a", "b"}, false); err == nil || !strings.Contains(err.Error(), `"a" has a file at`) {
			t.Errorf("err = %v", err)
		}
		assertSame(t, before, sb.snapshot())
		must(t, sb.s.CheckRedeploy())
	})
}

// arcus 0.27 and older recorded only the directories of an interrupted redeploy.
func TestFinishRedeployOfAnOlderArcus(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		held := func(rel string) string { return filepath.Join(sb.host, rel) }
		must(t, os.MkdirAll(held("held"), 0o755))
		sb.hostFile("a-file-now", "mine")
		must(t, os.MkdirAll(filepath.Join(sb.root, "other/dir"), 0o755))
		must(t, os.Symlink(filepath.Join(sb.root, "other"), held("a-link-now")))
		must(t, sb.s.saveLedger(&Ledger{Module: RedeployLedger, Status: StatusActive, CreatedDirs: []string{held("held"), held("a-file-now"), held("a-link-now/dir")}}))
		if err := sb.s.CheckRedeploy(); err == nil || !strings.Contains(err.Error(), "doctor --fix") {
			t.Errorf("err = %v", err)
		}
		must(t, sb.s.FinishRedeploy(nil))
		if exists(held("held")) {
			t.Error("the directory stayed")
		}
		if sb.read("a-file-now") != "mine" || !exists(held("a-link-now/dir")) {
			t.Error("something else went")
		}
		sb.assertNoLedgers()
	})
}

// Whatever is at a path that isn't what a layer put there is kept, also if it comes
// while the redeploy runs or before doctor finishes one that was cut short.
func TestRedeployKeepsWhatAppears(t *testing.T) {
	for _, tt := range []struct {
		name   string
		module string // a's file now, if it still has one
		cut    bool
	}{
		{"during the run", "a2", false},
		{"during the run, and the file goes", "", false},
		{"after a crash", "a2", true},
		{"after a crash, and the file goes", "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			eachHalf(t, func(t *testing.T, sb *sandbox) {
				sb.hostFile("over", "original")
				src := []string{sb.moduleFile("a", "f", "a1"), sb.moduleFile("a", "over", "a1")}
				must(t, sb.activate("a"))
				for _, p := range src {
					must(t, os.Remove(p))
				}
				want := []string{"new"}
				sb.moduleFile("a", "new", "a2")
				if tt.module != "" {
					want = []string{"f", "new", "over"}
					sb.moduleFile("a", "f", tt.module)
					sb.moduleFile("a", "over", tt.module)
				}
				appear := func() {
					for _, f := range []string{"f", "new", "over"} {
						_ = os.Remove(filepath.Join(sb.host, f))
						sb.hostFile(f, "mine "+f)
					}
				}
				sb.s.CrashHook = func() {
					l, err := sb.s.LoadLedger(RedeployLedger)
					must(t, err)
					if l != nil && l.Status == StatusActive {
						sb.s.CrashHook = nil
						if tt.cut {
							panic(crash{})
						}
						appear()
					}
				}
				func() {
					defer func() { _ = recover() }()
					must(t, sb.redeploy([]string{"a"}, false))
				}()
				if tt.cut {
					appear()
					must(t, sb.s.FinishRedeploy(sb.record))
				}
				all := sb.snapshot()
				for _, f := range []string{"f", "new", "over"} {
					kept := false
					for _, v := range all {
						kept = kept || strings.HasSuffix(v, "mine "+f)
					}
					if !kept {
						t.Errorf("%s is lost: %q", f, all)
					}
				}
				for _, f := range want {
					if got := sb.read(f); got != "a2" && (sb.s.Copy || f == "new") { // a link didn't change
						t.Errorf("%s = %q", f, got)
					}
				}
			})
		})
	}
}

// An edit survives where the layers' files were moved around by hand first.
func TestRedeployKeepsAnEditOverAMovedBackup(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("f", "original")
		src := []string{sb.moduleFile("a", "f", "a"), sb.moduleFile("b", "f", "b")}
		must(t, sb.activate("a"))
		must(t, sb.activate("b"))
		must(t, os.Remove(filepath.Join(sb.host, ".arcus/f/a")))
		must(t, os.Remove(filepath.Join(sb.host, "f")))
		sb.hostFile("f", "edited")
		for _, p := range src {
			must(t, os.Remove(p))
		}
		must(t, sb.redeploy([]string{"a", "b"}, true))
		if f, kept := sb.read("f"), sb.read(".arcus/f/foreign"); f != "original" || kept != "edited" {
			t.Errorf("f = %q, kept %q", f, kept)
		}
	})
}

// A link that becomes a directory isn't followed into the module.
func TestRedeployOfALinkThatBecomesADirectory(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		src := sb.moduleFile("a", "x", "a file")
		must(t, sb.activate("a"))
		must(t, os.Remove(src))
		sb.moduleFile("a", "x/sub/cfg", "in a directory")
		before := sb.snapDir(sb.module("a"))
		must(t, sb.redeploy([]string{"a"}, false))
		if got := sb.read("x/sub/cfg"); got != "in a directory" {
			t.Errorf("cfg = %q", got)
		}
		assertSame(t, before, sb.snapDir(sb.module("a")))
		must(t, sb.deactivate("a", false))
		if exists(filepath.Join(sb.host, "x")) {
			t.Error("the directory outlived its layer")
		}
	})
}

// Undoing a redeploy removes only what it wrote, whatever the user's files are
// called.
func TestUndoneRedeployKeepsAFileNamedLikeAStagedOne(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.moduleFile("a", "f", "a")
		must(t, sb.activate("a"))
		sb.hostFile("_new", "mine")
		sb.moduleFile("a", "_new", "a")
		before := sb.snapshot()
		crashed, err := runUntilCrash(sb, 3, func() error { return sb.redeploy([]string{"a"}, false) })
		if must(t, err); !crashed {
			t.Fatal("no crash")
		}
		must(t, sb.s.FinishRedeploy(sb.record))
		assertSame(t, before, sb.snapshot())
	})
}

// An edit while the new files are prepared stops the redeploy, as the docs say, and
// so does a directory that nobody may write in.
func TestRedeployStopsBeforeItReplacesAnything(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("d/f", "original")
		sb.moduleFile("a", "d/f", "a1")
		sb.moduleFile("a", "g", "a1")
		must(t, sb.activate("a"))
		sb.moduleFile("a", "d/f", "a2")
		sb.moduleFile("a", "d/new", "a2")
		dir := filepath.Join(sb.host, "d")
		if os.Geteuid() != 0 {
			must(t, os.Chmod(dir, 0o555))
			before := sb.snapshot()
			if err := sb.redeploy([]string{"a"}, false); err == nil {
				t.Error("redeployed into a directory without write access")
			}
			assertSame(t, before, sb.snapshot())
			must(t, sb.s.CheckRedeploy())
			must(t, os.Chmod(dir, 0o755))
		}

		var before map[string]string
		sb.s.CrashHook = func() {
			if before == nil {
				must(t, os.Remove(filepath.Join(sb.host, "g")))
				sb.hostFile("g", "edited")
				before = map[string]string{"d/f": sb.read("d/f"), "g": "edited"}
			}
		}
		if err := sb.redeploy([]string{"a"}, false); !errors.Is(err, ErrForeign) {
			t.Errorf("redeploy over an edit: %v", err)
		}
		must(t, sb.s.CheckRedeploy())
		for f, want := range before {
			if got := sb.read(f); got != want {
				t.Errorf("%s = %q, want %q", f, got, want)
			}
		}
		if exists(filepath.Join(sb.host, "d/new")) {
			t.Error("d/new was placed")
		}
	})
}
