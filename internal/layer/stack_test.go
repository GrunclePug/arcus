package layer

import (
	"context"
	"errors"
	"fmt"
	iofs "io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// sandbox is a throwaway target tree, module directories and state
// directory, all inside t.TempDir(). Test paths are relative to <target>/etc
// so the same test runs on both halves (the system half only allows /etc and
// /usr/local).
type sandbox struct {
	t       *testing.T
	root    string
	host    string // <target>/etc
	s       *Stacker
	stack   []string
	warns   []string
	profDir string
}

type half struct {
	name string
	new  func(target, stateDir string, dirs map[string]string) *Stacker
}

var halves = []half{{"home", NewHome}, {"system", NewSystem}}

func newSandbox(t *testing.T, h half) *sandbox {
	t.Helper()
	root := t.TempDir()
	target := filepath.Join(root, "target")
	sb := &sandbox{t: t, root: root, host: filepath.Join(target, "etc"), profDir: filepath.Join(root, "modules")}
	sb.s = h.new(target, filepath.Join(root, "state"), map[string]string{})
	sb.s.Warn = func(format string, args ...any) { sb.warns = append(sb.warns, fmt.Sprintf(format, args...)) }
	must(t, os.MkdirAll(sb.host, 0o755))
	return sb
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// hostFile writes a file into the target tree.
func (sb *sandbox) hostFile(rel, content string) string {
	p := filepath.Join(sb.host, rel)
	must(sb.t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(sb.t, os.WriteFile(p, []byte(content), 0o644))
	return p
}

// module registers a module directory and returns it.
func (sb *sandbox) module(name string) string {
	dir := filepath.Join(sb.profDir, name)
	sb.s.Dirs[name] = dir
	return dir
}

// moduleFile adds a file to the half's tree of a module, targeting etc/<rel>.
func (sb *sandbox) moduleFile(module, rel, content string) string {
	p := filepath.Join(sb.module(module), sb.s.Subdir, "etc", rel)
	must(sb.t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(sb.t, os.WriteFile(p, []byte(content), 0o644))
	return p
}

func (sb *sandbox) activate(module string) error {
	sb.module(module)
	err := sb.s.Activate(context.Background(), module, sb.stack)
	if err == nil {
		sb.stack = append(sb.stack, module)
	}
	return err
}

func (sb *sandbox) deactivate(module string, force bool) error {
	err := sb.s.Deactivate(context.Background(), module, sb.stack, force)
	if err == nil {
		sb.stack = slices.DeleteFunc(sb.stack, func(s string) bool { return s == module })
	}
	return err
}

// topDown returns the whole stack in the order it goes off.
func (sb *sandbox) topDown() []string {
	off := slices.Clone(sb.stack)
	slices.Reverse(off)
	return off
}

func (sb *sandbox) read(rel string) string {
	data, err := os.ReadFile(filepath.Join(sb.host, rel))
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(data)
}

// snapshot captures every node under the target tree: type, mode, and
// content or link target.
func (sb *sandbox) snapshot() map[string]string {
	sb.t.Helper()
	snap := map[string]string{}
	err := filepath.WalkDir(sb.host, func(p string, d iofs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(sb.host, p)
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			// Relative to the sandbox, so snapshots of two sandboxes compare.
			target, _ := os.Readlink(p)
			snap[rel] = "link:" + strings.Replace(target, sb.root, "$ROOT", 1)
		case info.IsDir():
			snap[rel] = fmt.Sprintf("dir:%v", info.Mode().Perm())
		default:
			data, _ := os.ReadFile(p)
			snap[rel] = fmt.Sprintf("file:%v:%s", info.Mode().Perm(), data)
		}
		return nil
	})
	must(sb.t, err)
	return snap
}

func assertSame(t *testing.T, want, got map[string]string) {
	t.Helper()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: want %q, got %q", k, v, got[k])
		}
	}
	for k, v := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("unexpected leftover %s (%s)", k, v)
		}
	}
}

func (sb *sandbox) assertNoLedgers() {
	sb.t.Helper()
	names, err := sb.s.ListLedgers()
	must(sb.t, err)
	if len(names) != 0 {
		sb.t.Errorf("leftover ledgers: %v", names)
	}
}

func eachHalf(t *testing.T, fn func(t *testing.T, sb *sandbox)) {
	for _, h := range halves {
		t.Run(h.name, func(t *testing.T) { fn(t, newSandbox(t, h)) })
	}
}

func TestSingleLayerRoundTrip(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("foot/foot.ini", "host original")
		sb.moduleFile("A", "foot/foot.ini", "from A")
		sb.moduleFile("A", "new/deep/cfg", "new file")
		before := sb.snapshot()

		must(t, sb.activate("A"))
		if got := sb.read("foot/foot.ini"); got != "from A" {
			t.Fatalf("foot.ini = %q", got)
		}
		if got := sb.read("foot/.arcus/foot.ini/orig"); got != "host original" {
			t.Fatalf("backup = %q", got)
		}

		must(t, sb.deactivate("A", false))
		assertSame(t, before, sb.snapshot()) // also proves created dirs were removed
		sb.assertNoLedgers()
	})
}

// Every teardown order of three layers sharing files, including removing one
// from the middle, restores the host exactly.
func TestStackedLayersAnyTeardownOrder(t *testing.T) {
	layers := []string{"a", "b", "c"}
	perms := [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}

	for _, h := range halves {
		for _, perm := range perms {
			order := []string{layers[perm[0]], layers[perm[1]], layers[perm[2]]}
			t.Run(h.name+"/"+strings.Join(order, ""), func(t *testing.T) {
				sb := newSandbox(t, h)
				sb.hostFile("shared.ini", "ORIGINAL")
				sb.hostFile("only-host", "untouched")
				sb.moduleFile("a", "shared.ini", "a")
				sb.moduleFile("b", "shared.ini", "b")
				sb.moduleFile("c", "shared.ini", "c")
				sb.moduleFile("a", "ab.conf", "a")
				sb.moduleFile("b", "ab.conf", "b")
				sb.moduleFile("c", "c-only/x", "c")
				before := sb.snapshot()

				for _, l := range layers {
					must(t, sb.activate(l))
				}

				for i, l := range order {
					must(t, sb.deactivate(l, false))
					// The highest remaining layer must be visible after each removal.
					if want := topmost(sb.stack, "ORIGINAL"); sb.read("shared.ini") != want {
						t.Fatalf("after removing %v: shared.ini = %q, want %q", order[:i+1], sb.read("shared.ini"), want)
					}
				}

				assertSame(t, before, sb.snapshot())
				sb.assertNoLedgers()
			})
		}
	}
}

func topmost(stack []string, fallback string) string {
	if len(stack) == 0 {
		return fallback
	}
	return stack[len(stack)-1]
}

// After any sequence of layers going on and off, every file shows the topmost
// layer that provides it, and the original comes back byte for byte once all
// are off.
func TestRandomOnOffSequences(t *testing.T) {
	provides := map[string][]string{
		"p": {"shared", "pq", "p-only/x"},
		"q": {"shared", "pq", "qr/y"},
		"r": {"shared", "qr/y", "new"},
		"s": {"shared", "p-only/x"},
	}
	names := []string{"p", "q", "r", "s"}

	for _, h := range halves {
		for seed := range uint64(5) {
			t.Run(fmt.Sprintf("%s/seed=%d", h.name, seed), func(t *testing.T) {
				sb := newSandbox(t, h)
				sb.hostFile("shared", "ORIGINAL")
				sb.hostFile("pq", "ORIGINAL")
				for p, files := range provides {
					for _, f := range files {
						sb.moduleFile(p, f, p)
					}
				}
				before := sb.snapshot()
				rng := rand.New(rand.NewPCG(seed, 0))

				check := func(step int) {
					t.Helper()
					for _, f := range []string{"shared", "pq", "qr/y", "p-only/x", "new"} {
						want := "<missing>"
						if f == "shared" || f == "pq" {
							want = "ORIGINAL"
						}
						for i := len(sb.stack) - 1; i >= 0; i-- {
							if slices.Contains(provides[sb.stack[i]], f) {
								want = sb.stack[i]
								break
							}
						}
						got := sb.read(f)
						if strings.HasPrefix(got, "<") {
							got = "<missing>"
						}
						if got != want {
							t.Fatalf("step %d, stack %v: %s = %q, want %q", step, sb.stack, f, got, want)
						}
					}
				}

				for step := range 200 {
					p := names[rng.IntN(len(names))]
					if slices.Contains(sb.stack, p) {
						must(t, sb.deactivate(p, false))
					} else {
						must(t, sb.activate(p))
					}
					check(step)
				}
				for len(sb.stack) > 0 {
					must(t, sb.deactivate(sb.stack[rng.IntN(len(sb.stack))], false))
				}
				assertSame(t, before, sb.snapshot())
				sb.assertNoLedgers()
			})
		}
	}
}

// Removing an unrelated lower layer first must not make the upper layer look
// for ".orig" and delete the host file.
func TestUnrelatedLowerLayerLeavesFirst(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("foot.ini", "ORIGINAL")
		sb.moduleFile("x", "other", "x")
		sb.moduleFile("b", "foot.ini", "b")
		before := sb.snapshot()

		must(t, sb.activate("x"))
		must(t, sb.activate("b"))
		must(t, sb.deactivate("x", false))
		must(t, sb.deactivate("b", false))
		assertSame(t, before, sb.snapshot())
	})
}

// A pre-existing foo.orig (e.g. from patch(1)) is never mistaken for arcus's
// backup.
func TestPreexistingOrigFileIsNotConfused(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("c.conf", "REAL")
		sb.hostFile("c.conf.orig", "PATCH LEFTOVER")
		sb.moduleFile("c", "c.conf", "arcus")
		before := sb.snapshot()

		must(t, sb.activate("c"))
		must(t, sb.deactivate("c", false))
		assertSame(t, before, sb.snapshot())
	})
}

// A file edited after deployment blocks teardown; -f moves it to
// <dir>/.arcus/<file>/foreign and never deletes it. For the system half this
// is also "a changed hash blocks teardown" (same-size edit).
func TestForeignModificationIsProtected(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("g.cfg", "ORIGINAL")
		sb.moduleFile("g", "g.cfg", "AAAA")
		must(t, sb.activate("g"))

		hostPath := filepath.Join(sb.host, "g.cfg")
		must(t, os.Remove(hostPath))
		must(t, os.WriteFile(hostPath, []byte("BBBB"), 0o644)) // same size, user's own content

		err := sb.deactivate("g", false)
		if !errors.Is(err, ErrForeign) {
			t.Fatalf("want ErrForeign, got %v", err)
		}
		if sb.read("g.cfg") != "BBBB" || sb.read(".arcus/g.cfg/orig") != "ORIGINAL" {
			t.Fatal("refused teardown must not change anything")
		}

		must(t, sb.deactivate("g", true))
		if sb.read("g.cfg") != "ORIGINAL" {
			t.Errorf("original not restored: %q", sb.read("g.cfg"))
		}
		if sb.read(".arcus/g.cfg/foreign") != "BBBB" {
			t.Errorf("user edit not preserved: %q", sb.read(".arcus/g.cfg/foreign"))
		}
		if len(sb.warns) == 0 {
			t.Error("moving a file aside must warn")
		}
	})
}

func TestFailedActivationRollsBackExactly(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission checks are bypassed as root")
	}
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("a.conf", "ORIGINAL")
		sb.moduleFile("p", "a.conf", "p")
		sb.moduleFile("p", "new/dir/file", "p")
		sb.moduleFile("p", "ro/blocked", "p")
		ro := filepath.Join(sb.host, "ro")
		must(t, os.MkdirAll(ro, 0o555))
		t.Cleanup(func() { os.Chmod(ro, 0o755) })
		before := sb.snapshot()

		err := sb.activate("p")
		if err == nil || !strings.Contains(err.Error(), "pre-flight") {
			t.Fatalf("want pre-flight failure, got %v", err)
		}
		assertSame(t, before, sb.snapshot())
		sb.assertNoLedgers()
	})
}

// Ctrl-C or SIGTERM (a cancelled context) during activation rolls back
// exactly, whether it arrives before the first change or after some files
// were already deployed.
func TestCancelledActivationRollsBack(t *testing.T) {
	for _, h := range halves {
		for _, when := range []string{"before", "midway"} {
			t.Run(h.name+"/"+when, func(t *testing.T) {
				sb := newSandbox(t, h)
				sb.hostFile("a.conf", "ORIGINAL")
				sb.moduleFile("p", "a.conf", "p")
				sb.moduleFile("p", "b/c.conf", "p")
				before := sb.snapshot()

				ctx, cancel := context.WithCancel(context.Background())
				if when == "before" {
					cancel()
				} else {
					var n int
					sb.s.CrashHook = func() {
						if n++; n == 3 { // after the first file is deployed
							cancel()
						}
					}
				}
				err := sb.s.Activate(ctx, "p", nil)
				cancel()
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("want context.Canceled, got %v", err)
				}
				assertSame(t, before, sb.snapshot())
				sb.assertNoLedgers()
			})
		}
	}
}

type crash struct{}

// runUntilCrash runs op with a crash injected at the n-th crash point and
// reports whether it crashed. A panic runs deferred functions, which a real
// crash doesn't, so they must not change the disk.
func runUntilCrash(sb *sandbox, n int, op func() error) (crashed bool, err error) {
	count := 0
	var disk map[string]string
	sb.s.CrashHook = func() {
		if count++; count == n {
			disk = sb.snapshot()
			panic(crash{})
		}
	}
	defer func() {
		sb.s.CrashHook = nil
		if r := recover(); r != nil {
			if _, ok := r.(crash); !ok {
				panic(r)
			}
			crashed = true
			assertSame(sb.t, disk, sb.snapshot())
		}
	}()
	return false, op()
}

// assertLedgerCovers checks the crash guarantee: every node that is new or
// changed compared with before is described by a ledger (a deployment, a
// backup or a created directory), and no file of the pristine host is lost.
// Nodes arcus removed need no record: they were its own deployments.
func (sb *sandbox) assertLedgerCovers(before, pristine map[string]string) {
	sb.t.Helper()
	known := map[string]bool{}
	names, err := sb.s.ListLedgers()
	must(sb.t, err)
	for _, name := range names {
		l, err := sb.s.LoadLedger(name)
		must(sb.t, err)
		for _, e := range l.Entries {
			known[e.Host], known[e.Backup] = true, true
			if e.Backup != "" {
				known[backupRoot(e.Host)] = true
				known[backupBucket(e.Host)] = true
			}
		}
		for _, d := range l.CreatedDirs {
			known[d] = true
		}
	}

	now := sb.snapshot()
	present := map[string]bool{}
	for rel, v := range now {
		present[v] = true
		if v != before[rel] && !known[filepath.Join(sb.host, rel)] {
			sb.t.Errorf("%s changed (%q -> %q) but no ledger describes it", rel, before[rel], v)
		}
	}
	for rel, v := range pristine {
		if strings.HasPrefix(v, "file:") && !present[v] {
			sb.t.Errorf("host file %s (%q) was lost", rel, v)
		}
	}
}

// A crash at any point leaves a ledger describing a superset of the disk, and
// the doctor --fix repairs (rollback of an interrupted activation, re-running
// an interrupted deactivation) converge exactly.
func TestCrashAtAnyPointConverges(t *testing.T) {
	setup := func(sb *sandbox) {
		sb.hostFile("shared", "ORIGINAL")
		sb.hostFile("keep", "host only")
		sb.moduleFile("a", "shared", "a")
		sb.moduleFile("a", "a-dir/deep/x", "a")
		sb.moduleFile("b", "shared", "b")
		sb.moduleFile("b", "a-dir/deep/y", "b")
		sb.moduleFile("b", "b-only", "b")
	}

	for _, h := range halves {
		t.Run(h.name+"/activation", func(t *testing.T) {
			for n := 1; ; n++ {
				sb := newSandbox(t, h)
				setup(sb)
				original := sb.snapshot()
				must(t, sb.activate("a"))
				withA := sb.snapshot()

				crashed, err := runUntilCrash(sb, n, func() error { return sb.s.Activate(context.Background(), "b", sb.stack) })
				must(t, err)
				if !crashed {
					if n == 1 {
						t.Fatal("no crash points were hit")
					}
					t.Logf("crashed at each of %d points", n-1)
					break
				}
				sb.assertLedgerCovers(withA, original)

				must(t, sb.s.Rollback("b"))
				assertSame(t, withA, sb.snapshot())
				must(t, sb.deactivate("a", false))
				assertSame(t, original, sb.snapshot())
				sb.assertNoLedgers()
			}
		})

		t.Run(h.name+"/deactivation", func(t *testing.T) {
			// Reference: the target after a clean removal of a from under b.
			ref := newSandbox(t, h)
			setup(ref)
			must(t, ref.activate("a"))
			must(t, ref.activate("b"))
			must(t, ref.deactivate("a", false))
			onlyB := ref.snapshot()

			for n := 1; ; n++ {
				sb := newSandbox(t, h)
				setup(sb)
				original := sb.snapshot()
				must(t, sb.activate("a"))
				must(t, sb.activate("b"))
				both := sb.snapshot()

				crashed, err := runUntilCrash(sb, n, func() error { return sb.deactivate("a", false) })
				must(t, err)
				if !crashed {
					assertSame(t, onlyB, sb.snapshot())
					t.Logf("crashed at each of %d points", n-1)
					break
				}
				sb.assertLedgerCovers(both, original)

				must(t, sb.deactivate("a", false))
				assertSame(t, onlyB, sb.snapshot())
				must(t, sb.deactivate("b", false))
				assertSame(t, original, sb.snapshot())
				sb.assertNoLedgers()
			}
		})
	}
}

// A file that appears where a module's file goes, after the last check, is
// kept.
func TestActivationKeepsAFileThatAppears(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.moduleFile("p", "f", "module")
		sb.s.CrashHook = func() { sb.hostFile("f", "the user's") }
		if err := sb.activate("p"); !errors.Is(err, iofs.ErrExist) {
			t.Fatalf("Activate = %v, want a refusal", err)
		}
		if got := sb.read("f"); got != "the user's" {
			t.Errorf("f = %q, want the user's file", got)
		}
	})
}

func TestDirectoryCollisionRejected(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("conf/inner", "x")
		sb.moduleFile("p", "conf", "file where host has a dir")
		before := sb.snapshot()
		if err := sb.activate("p"); err == nil {
			t.Fatal("expected collision error")
		}
		assertSame(t, before, sb.snapshot())
	})
}

// Simulates crashes in the middle of a teardown by replaying ledger states:
// re-running Deactivate from a partially applied state must converge.
func TestDeactivationIsResumable(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("shared", "ORIGINAL")
		sb.moduleFile("a", "shared", "a")
		sb.moduleFile("b", "shared", "b")
		before := sb.snapshot()
		must(t, sb.activate("a"))
		must(t, sb.activate("b"))

		// Crash in the middle of splicing a out: a's file at shared.a was
		// removed but b's ledger was not yet updated and a's entry is still
		// recorded.
		b, _ := sb.s.LoadLedger("b")
		must(t, os.Remove(b.Entries[0].Backup))

		must(t, sb.deactivate("a", false))
		must(t, sb.deactivate("b", false))
		assertSame(t, before, sb.snapshot())
	})

	eachHalf(t, func(t *testing.T, sb *sandbox) {
		// Crash after restoring the original but before the ledger was trimmed.
		sb.hostFile("f", "ORIGINAL")
		sb.moduleFile("p", "f", "p")
		before := sb.snapshot()
		must(t, sb.activate("p"))
		l, _ := sb.s.LoadLedger("p")
		must(t, os.Remove(l.Entries[0].Host))
		must(t, os.Rename(l.Entries[0].Backup, l.Entries[0].Host))
		must(t, sb.deactivate("p", false))
		assertSame(t, before, sb.snapshot())
	})
}

func TestDeletedDeploymentStillRestoresBackup(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("f", "ORIGINAL")
		sb.moduleFile("p", "f", "p")
		before := sb.snapshot()
		must(t, sb.activate("p"))
		must(t, os.Remove(filepath.Join(sb.host, "f"))) // user deleted our deployment
		must(t, sb.deactivate("p", false))
		assertSame(t, before, sb.snapshot())
	})
}

func TestSharedCreatedDirectoryIsHandedOver(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.moduleFile("a", "fresh/a", "a")
		sb.moduleFile("b", "fresh/b", "b")
		before := sb.snapshot()
		must(t, sb.activate("a"))
		must(t, sb.activate("b"))
		must(t, sb.deactivate("a", false)) // fresh/ still holds b
		if _, err := os.Stat(filepath.Join(sb.host, "fresh")); err != nil {
			t.Fatal("dir removed while b still uses it")
		}
		must(t, sb.deactivate("b", false))
		assertSame(t, before, sb.snapshot())
	})
}

func TestUnregisteredModuleIsRejected(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		if err := sb.s.Activate(context.Background(), "ghost", nil); err == nil || !strings.Contains(err.Error(), "does not exist") {
			t.Fatalf("got %v", err)
		}
		sb.assertNoLedgers()
	})
}

func TestOwnDataIsRefused(t *testing.T) {
	sb := newSandbox(t, halves[0])
	// A home tree that would deploy into the state directory and into a module.
	sb.s.Target = sb.root
	sb.s.StateDir = filepath.Join(sb.root, "state")
	dir := sb.module("p")
	for _, rel := range []string{"state/ledger/x.json", "modules/p/home/loop"} {
		p := filepath.Join(dir, "home", rel)
		must(t, os.MkdirAll(filepath.Dir(p), 0o755))
		must(t, os.WriteFile(p, nil, 0o644))
	}
	err := sb.s.Activate(context.Background(), "p", nil)
	if err == nil || strings.Count(err.Error(), "own data") != 2 {
		t.Fatalf("want both paths refused, got %v", err)
	}
}

func TestRenameRelinksAndRetagsBackups(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("f", "ORIGINAL")
		sb.moduleFile("old", "f", "old")
		sb.moduleFile("top", "f", "top")
		// A module whose name starts with the old one must keep its backup.
		sb.moduleFile("oldx", "g", "oldx")
		sb.moduleFile("top", "g", "top")
		before := sb.snapshot()
		must(t, sb.activate("old"))
		must(t, sb.activate("oldx"))
		must(t, sb.activate("top"))
		if sb.read(".arcus/f/old") != "old" || sb.read(".arcus/g/oldx") != "oldx" {
			t.Fatalf("expected backups tagged with owner, got %q, %q", sb.read(".arcus/f/old"), sb.read(".arcus/g/oldx"))
		}

		oldDir, newDir := sb.s.Dirs["old"], filepath.Join(sb.profDir, "new")
		must(t, os.Rename(oldDir, newDir))
		delete(sb.s.Dirs, "old")
		sb.s.Dirs["new"] = newDir
		must(t, sb.s.Rename("old", "new", oldDir, newDir, sb.stack))
		sb.stack = []string{"new", "oldx", "top"}

		if sb.read(".arcus/f/new") != "old" {
			t.Errorf("backup not retagged / relinked: %q", sb.read(".arcus/f/new"))
		}
		if sb.read(".arcus/g/oldx") != "oldx" {
			t.Errorf("unrelated backup .arcus/g/oldx was touched: %q", sb.read(".arcus/g/oldx"))
		}
		must(t, sb.deactivate("new", false))
		must(t, sb.deactivate("top", false))
		must(t, sb.deactivate("oldx", false))
		assertSame(t, before, sb.snapshot())
	})
}

func TestDanglingBackupsAndAudit(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("f", "x")
		sb.hostFile("f.orig", "stray from a crash")
		sb.hostFile("f.unrelated", "not ours")
		sb.moduleFile("p", "f", "p")

		got, foreign, err := sb.s.DanglingBackups()
		must(t, err)
		if len(got) != 1 || !strings.HasSuffix(got[0], "f.orig") || len(foreign) != 0 {
			t.Fatalf("dangling = %v, foreign = %v", got, foreign)
		}

		must(t, sb.activate("p")) // backs up to .arcus/f/orig
		got, foreign, err = sb.s.DanglingBackups()
		must(t, err)
		if len(got) != 1 || len(foreign) != 0 {
			t.Fatalf("referenced backup reported as dangling: %v (foreign=%v)", got, foreign)
		}

		findings, _, err := sb.s.Audit("p", sb.stack)
		must(t, err)
		if len(findings) != 0 {
			t.Fatalf("fresh layer has findings: %v", findings)
		}

		sb.moduleFile("p", "later", "added after activation")
		findings, _, err = sb.s.Audit("p", sb.stack)
		must(t, err)
		if len(findings) != 1 || !strings.Contains(findings[0], "added to") {
			t.Fatalf("findings = %v", findings)
		}
	})
}

func TestPythonBytecodeCachesAreNotDeployed(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.moduleFile("p", "bin/tool", "tool")
		sb.moduleFile("p", "bin/__pycache__/tool.cpython-314.pyc", "cache")
		must(t, sb.activate("p"))
		if _, err := os.Lstat(filepath.Join(sb.host, "bin/__pycache__")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("cache directory deployed: %v", err)
		}
		if sb.read("bin/tool") != "tool" {
			t.Fatal("module file not deployed")
		}
		// Running the module's scripts writes new caches; they are not drift.
		sb.moduleFile("p", "lib/__pycache__/mod.cpython-314.pyc", "cache")
		findings, _, err := sb.s.Audit("p", sb.stack)
		must(t, err)
		if len(findings) != 0 {
			t.Fatalf("cache reported as drift: %v", findings)
		}
		changes, err := sb.s.Stale("p")
		must(t, err)
		if len(changes) != 0 {
			t.Fatalf("cache reported as stale: %v", changes)
		}
	})
}

// pycBytes is content laid out like a CPython bytecode cache: magic number,
// flags, source stamp, then a marshalled code object.
func pycBytes(s string) string {
	return "\x2b\x0e\r\n" + "\x00\x00\x00\x00" + "\x00\x00\x00\x00\x00\x00\x00\x00" + "\xe3" + s
}

// deployOldCache adds bin/__pycache__/<name> to module p's ledger and host
// the way a version before 0.8.2 deployed it, after p was turned on with
// bin/tool. With backup, the file already at the host path is moved aside
// first. It returns the host and source paths.
func (sb *sandbox) deployOldCache(name string, backup bool) (host, src string) {
	t := sb.t
	src = sb.moduleFile("p", "bin/__pycache__/"+name, pycBytes("module cache"))
	host = filepath.Join(sb.host, "bin/__pycache__", name)
	l, err := sb.s.LoadLedger("p")
	must(t, err)
	e := l.Entries[0]
	e.Host, e.Src, e.Backup = host, src, ""
	if e.Kind == KindCopy {
		e.SHA256, err = hashFile(src)
		must(t, err)
	}
	if dir := filepath.Dir(host); !exists(dir) {
		must(t, os.MkdirAll(dir, 0o755))
		l.CreatedDirs = append(l.CreatedDirs, dir)
	}
	if backup {
		e.Backup = host + ".orig"
		must(t, os.Rename(host, e.Backup))
	}
	must(t, sb.s.deployEntry(sb.s.tree("p"), e))
	l.Entries = append(l.Entries, e)
	must(t, sb.s.saveLedger(l))
	return host, src
}

// pythonRewrite replaces path the way Python writes a cache: a new file
// renamed over it, so a deployed link becomes a regular file.
func pythonRewrite(t *testing.T, path, content string) {
	t.Helper()
	tmp := path + ".tmp"
	must(t, os.WriteFile(tmp, []byte(content), 0o644))
	must(t, os.Rename(tmp, path))
}

func TestCachesDeployedBeforeTheSkipAreStale(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.moduleFile("p", "bin/tool", "tool")
		must(t, sb.activate("p"))
		host, src := sb.deployOldCache("tool.cpython-314.pyc", false)
		changes, err := sb.s.Stale("p")
		must(t, err)
		if len(changes) != 1 || changes[0].Op != '-' || changes[0].Host != host || changes[0].Src != src {
			t.Fatalf("changes = %v", changes)
		}

		// What the restack apply plans for a stale layer runs.
		must(t, sb.deactivate("p", false))
		must(t, sb.activate("p"))
		if exists(filepath.Dir(host)) {
			t.Fatal("cache directory still deployed")
		}
		if sb.read("bin/tool") != "tool" {
			t.Fatal("module file not redeployed")
		}
		changes, err = sb.s.Stale("p")
		must(t, err)
		if len(changes) != 0 {
			t.Fatalf("stale after the restack: %v", changes)
		}
	})
}

func TestRewrittenCacheIsRemoved(t *testing.T) {
	for _, name := range []string{"tool.cpython-314.pyc", "tool.cpython-314.opt-1.pyc", "tool..helper.cpython-314.pyc"} {
		t.Run(name, func(t *testing.T) {
			sb := newSandbox(t, halves[0])
			pristine := sb.snapshot()
			sb.moduleFile("p", "bin/tool", "tool")
			must(t, sb.activate("p"))
			host, _ := sb.deployOldCache(name, false)
			pythonRewrite(t, host, pycBytes("rewritten"))

			findings, _, err := sb.s.Audit("p", sb.stack)
			must(t, err)
			if len(findings) != 0 {
				t.Fatalf("findings = %v", findings)
			}
			must(t, sb.deactivate("p", false))
			assertSame(t, pristine, sb.snapshot())
		})
	}
}

func TestRewrittenCacheRestoresBackup(t *testing.T) {
	const rel = "bin/__pycache__/tool.cpython-314.pyc"
	for n := 1; ; n++ {
		sb := newSandbox(t, halves[0])
		// A valid cache, so a teardown that misjudged the restored original
		// as Python's rewrite would delete it.
		sb.hostFile(rel, pycBytes("original"))
		sb.moduleFile("p", "bin/tool", "tool")
		must(t, sb.activate("p"))
		host, _ := sb.deployOldCache("tool.cpython-314.pyc", true)
		pythonRewrite(t, host, pycBytes("rewritten"))

		crashed, err := runUntilCrash(sb, n, func() error { return sb.s.Deactivate(context.Background(), "p", sb.stack, false) })
		if crashed {
			err = sb.s.Deactivate(context.Background(), "p", sb.stack, false)
		}
		must(t, err)
		if got := sb.read(rel); got != pycBytes("original") {
			t.Fatalf("crash %d: original = %q", n, got)
		}
		sb.assertNoLedgers()
		if !crashed {
			if n == 1 {
				t.Fatal("no crash points were hit")
			}
			break
		}
	}
}

func TestOnlyRewrittenCachesAreRemoved(t *testing.T) {
	const name = "tool.cpython-314.pyc"
	// Each case fails exactly one of the checks; Deactivate must refuse.
	cases := []struct {
		name  string
		half  half
		file  string
		after func(t *testing.T, sb *sandbox, host string)
	}{
		{"system copy", halves[1], name, func(t *testing.T, sb *sandbox, host string) {
			pythonRewrite(t, host, pycBytes("rewritten"))
		}},
		{"not bytecode", halves[0], name, func(t *testing.T, sb *sandbox, host string) {
			// Long enough for a header, with \r\n where the magic number ends.
			pythonRewrite(t, host, "OK\r\nplain text, not bytecode")
		}},
		{"not a cache name", halves[0], "tool.pyc", func(t *testing.T, sb *sandbox, host string) {
			pythonRewrite(t, host, pycBytes("rewritten"))
		}},
		{"empty tag", halves[0], "tool..pyc", func(t *testing.T, sb *sandbox, host string) {
			pythonRewrite(t, host, pycBytes("rewritten"))
		}},
		{"symlink elsewhere", halves[0], name, func(t *testing.T, sb *sandbox, host string) {
			other := filepath.Join(sb.root, "other.pyc")
			must(t, os.WriteFile(other, []byte(pycBytes("other")), 0o644))
			must(t, os.Remove(host))
			must(t, os.Symlink(other, host))
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sb := newSandbox(t, c.half)
			sb.moduleFile("p", "bin/tool", "tool")
			must(t, sb.activate("p"))
			host, _ := sb.deployOldCache(c.file, false)
			c.after(t, sb, host)
			before := sb.snapshot()
			if err := sb.deactivate("p", false); !errors.Is(err, ErrForeign) {
				t.Fatalf("deactivate = %v, want ErrForeign", err)
			}
			assertSame(t, before, sb.snapshot())
		})
	}

	// A rewritten-looking cache behind a symlinked parent isn't removed:
	// teardown refuses the entry before it looks through the link.
	t.Run("symlinked parent", func(t *testing.T) {
		sb := newSandbox(t, halves[0])
		sb.moduleFile("p", "bin/tool", "tool")
		must(t, sb.activate("p"))
		host, _ := sb.deployOldCache(name, false)
		other := filepath.Join(sb.root, "other", "__pycache__")
		must(t, os.MkdirAll(other, 0o755))
		must(t, os.WriteFile(filepath.Join(other, name), []byte(pycBytes("other")), 0o644))
		must(t, os.RemoveAll(filepath.Dir(host)))
		must(t, os.Symlink(other, filepath.Dir(host)))
		before := sb.snapshot()
		wantSymlinkRefusal(t, sb.deactivate("p", false))
		assertSame(t, before, sb.snapshot())
		data, err := os.ReadFile(filepath.Join(other, name))
		if err != nil || string(data) != pycBytes("other") {
			t.Fatalf("file behind the symlink: %q, %v", data, err)
		}
	})

	t.Run("rollback removes a rewritten cache", func(t *testing.T) {
		sb := newSandbox(t, halves[0])
		pristine := sb.snapshot()
		sb.moduleFile("p", "bin/tool", "tool")
		must(t, sb.activate("p"))
		host, _ := sb.deployOldCache(name, false)
		pythonRewrite(t, host, pycBytes("rewritten"))
		must(t, sb.s.Rollback("p"))
		assertSame(t, pristine, sb.snapshot())
		sb.assertNoLedgers()
	})
}

func TestCacheNamesOutsideACacheDirectory(t *testing.T) {
	cases := []struct {
		name  string
		setup func(sb *sandbox)
	}{
		{"module directory under __pycache__", func(sb *sandbox) {
			sb.profDir = filepath.Join(sb.root, "__pycache__", "modules")
		}},
		{"target under __pycache__", func(sb *sandbox) {
			s := *sb.s
			s.Target = filepath.Join(sb.root, "__pycache__", "target")
			sb.s, sb.host = &s, filepath.Join(s.Target, "etc")
			must(sb.t, os.MkdirAll(sb.host, 0o755))
		}},
		{"file named __pycache__", func(sb *sandbox) {
			sb.moduleFile("p", "lib/__pycache__", "not a directory")
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			eachHalf(t, func(t *testing.T, sb *sandbox) {
				c.setup(sb)
				sb.moduleFile("p", "bin/tool", "tool")
				must(t, sb.activate("p"))
				if sb.read("bin/tool") != "tool" {
					t.Fatal("module file not deployed")
				}
				if c.name == "file named __pycache__" && sb.read("lib/__pycache__") != "not a directory" {
					t.Fatal("file named __pycache__ not deployed")
				}
				changes, err := sb.s.Stale("p")
				must(t, err)
				if len(changes) != 0 {
					t.Fatalf("stale right after activation: %v", changes)
				}
			})
		})
	}
}

func TestVerifyWritePrivilegeAcceptsMissingParents(t *testing.T) {
	dir := t.TempDir()
	if err := VerifyWritePrivilege(filepath.Join(dir, "a", "b", "c", "file")); err != nil {
		t.Fatal(err)
	}
	must(t, os.WriteFile(filepath.Join(dir, "plain"), nil, 0o644))
	if err := VerifyWritePrivilege(filepath.Join(dir, "plain", "child")); err == nil {
		t.Fatal("expected error when an ancestor is a regular file")
	}
}

func inode(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	must(t, err)
	return info.Sys().(*syscall.Stat_t).Ino
}

// A restack turns layers off and on again. Directories that programs watch
// (a shell's plugin folder, an app's preset folder) must survive it rather
// than be replaced by new ones the watchers never see.
func TestRestackKeepsCreatedDirs(t *testing.T) {
	for _, h := range halves {
		t.Run(h.name, func(t *testing.T) {
			sb := newSandbox(t, h)
			sb.moduleFile("a", "plugins/eq/plugin.json", "{}")
			sb.moduleFile("b", "other/b.conf", "b")
			must(t, sb.activate("a"))
			must(t, sb.activate("b"))
			plugins, eq := filepath.Join(sb.host, "plugins"), filepath.Join(sb.host, "plugins/eq")
			before := []uint64{inode(t, plugins), inode(t, eq)}

			// b dropped its file; its directory has no reason to stay.
			must(t, os.Remove(filepath.Join(sb.profDir, "b", sb.s.Subdir, "etc/other/b.conf")))
			must(t, sb.s.Hold())
			must(t, sb.deactivate("b", false))
			must(t, sb.deactivate("a", false))
			must(t, sb.activate("a"))
			must(t, sb.activate("b"))
			must(t, sb.s.Release())

			if got := []uint64{inode(t, plugins), inode(t, eq)}; !slices.Equal(got, before) {
				t.Errorf("plugin directories were replaced: inodes %v, then %v", before, got)
			}
			if exists(filepath.Join(sb.host, "other")) {
				t.Error("a directory no layer needs any more was kept")
			}
			if l, err := sb.s.LoadLedger(HoldLedger); err != nil || l != nil {
				t.Errorf("hold ledger left behind: %v, %v", l, err)
			}

			// The directories are a's again: turning it off removes them.
			must(t, sb.deactivate("b", false))
			must(t, sb.deactivate("a", false))
			if exists(plugins) {
				t.Error("a's directories outlived its layer")
			}
		})
	}
}

// A restack interrupted while its layers are off leaves the hold behind;
// releasing it removes the directories nothing uses, as the deactivation
// would have.
func TestReleaseAfterInterruptedRestack(t *testing.T) {
	for _, h := range halves {
		t.Run(h.name, func(t *testing.T) {
			sb := newSandbox(t, h)
			sb.moduleFile("a", "plugins/eq/plugin.json", "{}")
			must(t, sb.activate("a"))
			must(t, sb.s.Hold())
			must(t, sb.deactivate("a", false))
			if !exists(filepath.Join(sb.host, "plugins/eq")) {
				t.Fatal("held directory removed")
			}
			must(t, sb.s.Release())
			if exists(filepath.Join(sb.host, "plugins")) {
				t.Error("unused held directory kept after release")
			}
		})
	}
}

// doctor repairs the layers the way `arcus doctor --fix` does, in its order
// (the hold first), in a new process (no hold in effect).
func (sb *sandbox) doctor() {
	sb.t.Helper()
	sb.s.holding = false
	names, err := sb.s.ListLedgers()
	must(sb.t, err)
	if slices.Contains(names, HoldLedger) {
		must(sb.t, sb.s.Release())
	}
	for _, name := range names {
		if name == HoldLedger {
			continue
		}
		l, err := sb.s.LoadLedger(name)
		must(sb.t, err)
		switch {
		case l == nil:
		case !slices.Contains(sb.stack, name):
			must(sb.t, sb.s.Rollback(name))
		case l.Status == StatusDeactivating:
			must(sb.t, sb.deactivate(name, false))
		case l.Status != StatusActive:
			must(sb.t, sb.s.Rollback(name))
			sb.stack = slices.DeleteFunc(sb.stack, func(s string) bool { return s == name })
		}
	}
}

// A crash anywhere in a restack leaves every change described by a ledger,
// and doctor's repairs leave nothing behind once the layers are off. Module
// names sort on both sides of the hold ledger, the upper layer sorts first in
// one case, and in the nested layout the upper layer creates a directory
// inside one the lower layer created.
func TestRestackCrashAtAnyPointConverges(t *testing.T) {
	for _, h := range halves {
		for _, nested := range []bool{false, true} {
			for _, names := range [][2]string{{"a", "b"}, {"0a", "0b"}, {"z", "b"}} {
				t.Run(fmt.Sprintf("%s/%s/nested=%v", h.name, names[0], nested), func(t *testing.T) {
					restackCrashes(t, h, names[0], names[1], nested)
				})
			}
		}
	}
}

func restackCrashes(t *testing.T, h half, a, b string, nested bool) {
	for n := 1; ; n++ {
		sb := newSandbox(t, h)
		sb.hostFile("keep", "host only")
		sb.moduleFile(a, "plugins/eq/x", "a")
		sb.moduleFile(b, "plugins/eq/y", "b")
		sb.moduleFile(b, "other/deep/b", "b")
		if nested {
			sb.moduleFile(b, "plugins/eq/deep/y", "b")
		}
		original := sb.snapshot()
		must(t, sb.activate(a))
		must(t, sb.activate(b))
		sb.moduleFile(a, "plugins/eq/z", "new in a")
		before := sb.snapshot()

		crashed, err := runUntilCrash(sb, n, func() error {
			must(t, sb.s.Hold())
			must(t, sb.deactivate(b, false))
			must(t, sb.deactivate(a, false))
			must(t, sb.activate(a))
			must(t, sb.activate(b))
			return sb.s.Release()
		})
		must(t, err)
		if !crashed {
			if got := sb.read("plugins/eq/z"); got != "new in a" {
				t.Errorf("after the restack, z = %q", got)
			}
			t.Logf("crashed at each of %d points", n-1)
			return
		}
		sb.assertLedgerCovers(before, original)

		sb.doctor()
		for i := len(sb.stack) - 1; i >= 0; i-- {
			must(t, sb.deactivate(sb.stack[i], false))
		}
		assertSame(t, original, sb.snapshot())
		sb.assertNoLedgers()
	}
}

// A module that turned a directory it created into a file restacks: the
// held directory, empty, makes way for the file.
func TestRestackFileReplacesHeldDir(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		bar := sb.moduleFile("a", "foo/bar", "bar")
		must(t, sb.activate("a"))
		must(t, os.RemoveAll(filepath.Dir(bar)))
		sb.moduleFile("a", "foo", "now a file")

		must(t, sb.s.Hold())
		must(t, sb.deactivate("a", false))
		must(t, sb.activate("a"))
		must(t, sb.s.Release())
		if got := sb.read("foo"); got != "now a file" {
			t.Errorf("foo = %q", got)
		}
		must(t, sb.deactivate("a", false))
		if exists(filepath.Join(sb.host, "foo")) {
			t.Error("foo outlived its layer")
		}
		sb.assertNoLedgers()
	})
}

// A hold an interrupted restack left applies to no turn-off but a restack's.
func TestStaleHoldOnlyAppliesToRestacks(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.moduleFile("a", "a-dir/x", "a")
		sb.moduleFile("b", "b-dir/y", "b")
		must(t, sb.activate("a"))
		must(t, sb.activate("b"))
		must(t, sb.s.Hold())
		must(t, sb.deactivate("b", false))
		sb.s.holding = false // the process died here

		must(t, sb.deactivate("a", false))
		if exists(filepath.Join(sb.host, "a-dir")) {
			t.Error("a plain turn-off kept its directory for a stale hold")
		}
		must(t, sb.s.Release())
		if exists(filepath.Join(sb.host, "b-dir")) {
			t.Error("releasing the stale hold kept b's empty directory")
		}
		sb.assertNoLedgers()
	})
}

// A hold an interrupted restack left must be released by doctor before the
// next restack can hold.
func TestHoldRefusesALeftoverHold(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		must(t, sb.s.Hold())
		sb.s.holding = false // the process died here
		if err := sb.s.Hold(); err == nil || !strings.Contains(err.Error(), "doctor --fix") {
			t.Fatalf("Hold over a leftover hold = %v", err)
		}
		must(t, sb.s.Release())
		must(t, sb.s.Hold())
		must(t, sb.s.Release())
	})
}

// A crash in the rollback of an interrupted activation, after its last file
// entry went and before it removed the directory it created inside a held
// one, leaves the held directory to that ledger rather than stranding it.
func TestReleaseHandsHeldDirsToNestedCreatedDirs(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		original := sb.snapshot()
		sb.moduleFile("a", "app/x", "a")
		must(t, sb.activate("a"))
		must(t, sb.s.Hold())
		must(t, sb.deactivate("a", false))
		app := filepath.Join(sb.host, "app")
		deep := filepath.Join(app, "deep")
		must(t, os.Mkdir(deep, 0o755))
		must(t, sb.s.saveLedger(&Ledger{Module: "b", Status: StatusActivating, CreatedDirs: []string{deep}}))

		sb.doctor()
		assertSame(t, original, sb.snapshot())
		sb.assertNoLedgers()
	})
}

// Removing a directory arcus recorded never removes a file or a symlink that
// took its place, nor anything below a parent replaced by a symlink.
func TestRemovingDirsLeavesOtherThingsAlone(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		replace := func(dir, content string) {
			must(t, os.RemoveAll(dir))
			must(t, os.WriteFile(dir, []byte(content), 0o644))
		}

		// A held directory replaced by a file.
		sb.moduleFile("a", "held/x", "a")
		must(t, sb.activate("a"))
		must(t, sb.s.Hold())
		must(t, sb.deactivate("a", false))
		replace(filepath.Join(sb.host, "held"), "user data")
		must(t, sb.s.Release())
		if got := sb.read("held"); got != "user data" {
			t.Errorf("held = %q after Release", got)
		}

		// A created directory replaced by a file, without a hold.
		sb.moduleFile("b", "made/y", "b")
		must(t, sb.activate("b"))
		replace(filepath.Join(sb.host, "made"), "user data")
		must(t, sb.deactivate("b", false))
		if got := sb.read("made"); got != "user data" {
			t.Errorf("made = %q after turn-off", got)
		}

		// A held directory replaced by a file where the module now ships one:
		// the file is backed up, not deleted, and comes back on turn-off.
		bar := sb.moduleFile("c", "foo/bar", "bar")
		must(t, sb.activate("c"))
		must(t, sb.s.Hold())
		must(t, sb.deactivate("c", false))
		replace(filepath.Join(sb.host, "foo"), "user data")
		must(t, os.RemoveAll(filepath.Dir(bar)))
		sb.moduleFile("c", "foo", "from c")
		must(t, sb.activate("c"))
		must(t, sb.s.Release())
		if got, orig := sb.read("foo"), sb.read(".arcus/foo/orig"); got != "from c" || orig != "user data" {
			t.Errorf("foo = %q, .arcus/foo/orig = %q", got, orig)
		}
		must(t, sb.deactivate("c", false))
		if got := sb.read("foo"); got != "user data" {
			t.Errorf("foo = %q after turn-off", got)
		}

		// A held directory whose parent became a symlink to another tree.
		sb.moduleFile("d", "p/q/x", "d")
		must(t, sb.activate("d"))
		must(t, sb.s.Hold())
		must(t, sb.deactivate("d", false))
		other := filepath.Join(sb.root, "other")
		must(t, os.MkdirAll(filepath.Join(other, "q"), 0o755))
		must(t, os.RemoveAll(filepath.Join(sb.host, "p")))
		must(t, os.Symlink(other, filepath.Join(sb.host, "p")))
		must(t, sb.s.Release())
		if !exists(filepath.Join(other, "q")) {
			t.Error("Release removed a directory below a symlinked parent")
		}
		sb.assertNoLedgers()
	})
}

// A hand-over that fails to save keeps the hold, so doctor can retry it.
func TestReleaseKeepsTheHoldWhenAHandOverFails(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.moduleFile("b", "d/y", "b")
		sb.moduleFile("a", "d/x", "a")
		must(t, sb.activate("b"))
		must(t, sb.activate("a"))
		must(t, sb.s.Hold())
		must(t, sb.deactivate("b", false))

		injected := errors.New("disk full")
		sb.s.saveHook = func(module string) error {
			if module == "a" {
				return injected
			}
			return nil
		}
		if err := sb.s.Release(); !errors.Is(err, injected) {
			t.Fatalf("Release = %v, want the failed save", err)
		}
		if !exists(sb.s.HoldPath()) {
			t.Fatal("the hold was dropped after a failed hand-over")
		}
		sb.s.saveHook = nil
		must(t, sb.s.Release())
		must(t, sb.deactivate("a", false))
		if exists(filepath.Join(sb.host, "d")) {
			t.Error("d outlived the layers that used it")
		}
		sb.assertNoLedgers()
	})
}

// Under a parent that can't be written, an empty held directory keeps the
// hold; one with a layer's files goes to that layer; one with only other
// files is left, as a plain turn-off leaves it. A retry counts a directory
// already handed over as taken.
func TestReleaseUnderAReadOnlyParent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		readOnly := func(dir string) {
			must(t, os.Chmod(dir, 0o555))
			t.Cleanup(func() { os.Chmod(dir, 0o755) })
		}

		// p/used holds a's files; q/empty is empty: both under read-only parents.
		sb.moduleFile("a", "p/used/x", "a")
		sb.moduleFile("c", "p/used/z", "c")
		sb.moduleFile("c", "q/empty/w", "c")
		must(t, sb.activate("c"))
		must(t, sb.activate("a"))
		must(t, sb.s.Hold())
		must(t, sb.deactivate("c", false))
		readOnly(filepath.Join(sb.host, "p"))
		readOnly(filepath.Join(sb.host, "q"))

		if err := sb.s.Release(); !errors.Is(err, syscall.EACCES) {
			t.Fatalf("Release = %v, want EACCES for the empty directory", err)
		}
		if !exists(sb.s.HoldPath()) {
			t.Fatal("the hold was dropped while an empty directory stayed")
		}
		l, err := sb.s.LoadLedger("a")
		must(t, err)
		if !slices.Contains(l.CreatedDirs, filepath.Join(sb.host, "p/used")) {
			t.Errorf("a's created dirs = %v, want p/used", l.CreatedDirs)
		}

		must(t, os.Chmod(filepath.Join(sb.host, "q"), 0o755))
		sb.warns = nil
		must(t, sb.s.Release())
		if len(sb.warns) != 0 {
			t.Errorf("retry warned: %v", sb.warns)
		}
		if exists(filepath.Join(sb.host, "q/empty")) {
			t.Error("q/empty survived the retry")
		}

		// Only another program's file in a held directory: left, with a warning.
		sb.moduleFile("e", "r/state/x", "e")
		must(t, sb.activate("e"))
		must(t, sb.s.Hold())
		must(t, sb.deactivate("e", false))
		sb.hostFile("r/state/app.json", "{}")
		readOnly(filepath.Join(sb.host, "r"))
		sb.warns = nil
		must(t, sb.s.Release())
		if sb.read("r/state/app.json") != "{}" || len(sb.warns) != 1 {
			t.Errorf("app.json = %q, warnings %v", sb.read("r/state/app.json"), sb.warns)
		}
		if exists(sb.s.HoldPath()) {
			t.Error("the hold stayed for a directory with only other files")
		}
	})
}

// A restack of a module with an unreadable bytecode cache doesn't fail: the
// walk that frees held directories skips caches like every other walk.
func TestRestackSkipsAnUnreadableCache(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any directory")
	}
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.moduleFile("a", "d/x", "a")
		cache := filepath.Dir(sb.moduleFile("a", "d/__pycache__/x.cpython-314.pyc", "cache"))
		must(t, os.Chmod(cache, 0))
		t.Cleanup(func() { os.Chmod(cache, 0o755) })
		must(t, sb.activate("a"))
		must(t, sb.s.Hold())
		must(t, sb.deactivate("a", false))
		must(t, sb.activate("a"))
		must(t, sb.s.Release())
	})
}

// snapDir is snapshot for any directory, such as the target of a symlink
// the sandbox's own snapshot doesn't follow.
func (sb *sandbox) snapDir(dir string) map[string]string {
	sb.t.Helper()
	saved := sb.host
	sb.host = dir
	defer func() { sb.host = saved }()
	return sb.snapshot()
}

// moveAndLink moves <host>/rel to elsewhere and puts a symlink to it in its
// place, as a user moving a config directory into a synced folder does.
func (sb *sandbox) moveAndLink(rel, elsewhere string) {
	sb.t.Helper()
	must(sb.t, os.MkdirAll(filepath.Dir(elsewhere), 0o755))
	must(sb.t, os.Rename(filepath.Join(sb.host, rel), elsewhere))
	must(sb.t, os.Symlink(elsewhere, filepath.Join(sb.host, rel)))
}

// moveBack undoes moveAndLink.
func (sb *sandbox) moveBack(rel, elsewhere string) {
	sb.t.Helper()
	must(sb.t, os.Remove(filepath.Join(sb.host, rel)))
	must(sb.t, os.Rename(elsewhere, filepath.Join(sb.host, rel)))
}

func wantSymlinkRefusal(t *testing.T, err error) {
	t.Helper()
	if err == nil || errors.Is(err, ErrForeign) || !strings.Contains(err.Error(), "is a symlink") {
		t.Fatalf("err = %v, want the symlinked-parent refusal", err)
	}
}

func (sb *sandbox) wantEntries(module string, n int) {
	sb.t.Helper()
	l, err := sb.s.LoadLedger(module)
	must(sb.t, err)
	if l == nil || len(l.Entries) != n {
		sb.t.Fatalf("ledger of %s = %+v, want %d entries", module, l, n)
	}
}

func TestTeardownRefusesASymlinkedParent(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("foo/rc", "original")
		sb.moduleFile("p", "foo/rc", "from p")
		must(t, sb.activate("p"))
		sync := filepath.Join(sb.root, "sync", "foo")
		sb.moveAndLink("foo", sync)
		before := sb.snapDir(sync)

		wantSymlinkRefusal(t, sb.deactivate("p", false))
		wantSymlinkRefusal(t, sb.deactivate("p", true))
		assertSame(t, before, sb.snapDir(sync))
		sb.wantEntries("p", 1)

		sb.moveBack("foo", sync)
		must(t, sb.deactivate("p", false))
		if got := sb.read("foo/rc"); got != "original" {
			t.Fatalf("rc = %q, want the original back", got)
		}
		sb.assertNoLedgers()
	})
}

func TestTeardownRefusesASymlinkedParentWithAnEdit(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("foo/rc", "original")
		sb.moduleFile("p", "foo/rc", "from p")
		must(t, sb.activate("p"))
		must(t, os.Remove(filepath.Join(sb.host, "foo/rc")))
		sb.hostFile("foo/rc", "edited")
		sync := filepath.Join(sb.root, "sync", "foo")
		sb.moveAndLink("foo", sync)
		before := sb.snapDir(sync)

		wantSymlinkRefusal(t, sb.deactivate("p", true))
		assertSame(t, before, sb.snapDir(sync))

		sb.moveBack("foo", sync)
		if err := sb.deactivate("p", false); !errors.Is(err, ErrForeign) {
			t.Fatalf("deactivate = %v, want ErrForeign once the directory is back", err)
		}
		must(t, sb.deactivate("p", true))
		if got := sb.read("foo/rc"); got != "original" {
			t.Fatalf("rc = %q, want the original back", got)
		}
		if got := sb.read("foo/.arcus/rc/foreign"); got != "edited" {
			t.Fatalf("foo/.arcus/rc/foreign = %q, want the edit kept", got)
		}
	})
}

// With the real directory elsewhere and the link pointing at an empty one,
// planStep would see the backup as restored and drop the entry, stranding
// the original.
func TestTeardownRefusesALinkToAnEmptyDirectory(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("foo/rc", "original")
		sb.moduleFile("p", "foo/rc", "from p")
		must(t, sb.activate("p"))
		saved := filepath.Join(sb.root, "saved", "foo")
		must(t, os.MkdirAll(filepath.Dir(saved), 0o755))
		must(t, os.Rename(filepath.Join(sb.host, "foo"), saved))
		empty := filepath.Join(sb.root, "empty")
		must(t, os.Mkdir(empty, 0o755))
		must(t, os.Symlink(empty, filepath.Join(sb.host, "foo")))

		wantSymlinkRefusal(t, sb.deactivate("p", false))
		sb.wantEntries("p", 1)

		sb.moveBack("foo", saved)
		must(t, sb.deactivate("p", false))
		if got := sb.read("foo/rc"); got != "original" {
			t.Fatalf("rc = %q, want the original back", got)
		}
		sb.assertNoLedgers()
	})
}

func TestTeardownRefusesASymlinkedParentInASplice(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("foo/rc", "original")
		sb.moduleFile("a", "foo/rc", "from a")
		sb.moduleFile("b", "foo/rc", "from b")
		must(t, sb.activate("a"))
		must(t, sb.activate("b"))
		upper, err := os.ReadFile(sb.s.ledgerPath("b"))
		must(t, err)
		sync := filepath.Join(sb.root, "sync", "foo")
		sb.moveAndLink("foo", sync)
		before := sb.snapDir(sync)

		wantSymlinkRefusal(t, sb.deactivate("a", false))
		assertSame(t, before, sb.snapDir(sync))
		if after, err := os.ReadFile(sb.s.ledgerPath("b")); err != nil || string(after) != string(upper) {
			t.Fatalf("upper ledger changed: %v", err)
		}
	})
}

// A link that appears after the pre-flight still stops teardown before it
// changes anything.
func TestTeardownRechecksForASymlinkedParent(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("foo/rc", "original")
		sb.moduleFile("p", "foo/rc", "from p")
		must(t, sb.activate("p"))
		sync := filepath.Join(sb.root, "sync", "foo")
		sb.s.CrashHook = func() {
			sb.s.CrashHook = nil
			sb.moveAndLink("foo", sync)
		}
		before := sb.snapshot()
		wantSymlinkRefusal(t, sb.deactivate("p", false))
		if sb.s.CrashHook != nil {
			t.Fatal("the hook never ran")
		}
		sb.moveBack("foo", sync)
		assertSame(t, before, sb.snapshot())
		sb.wantEntries("p", 1)
		must(t, sb.deactivate("p", false))
		if got := sb.read("foo/rc"); got != "original" {
			t.Fatalf("rc = %q, want the original back", got)
		}
	})
}

func TestRollbackRefusesASymlinkedParent(t *testing.T) {
	for _, edited := range []bool{false, true} {
		t.Run(fmt.Sprintf("edited=%v", edited), func(t *testing.T) {
			eachHalf(t, func(t *testing.T, sb *sandbox) {
				sb.hostFile("foo/rc", "original")
				sb.moduleFile("p", "foo/rc", "from p")
				must(t, sb.activate("p"))
				if edited {
					must(t, os.Remove(filepath.Join(sb.host, "foo/rc")))
					sb.hostFile("foo/rc", "edited")
				}
				sync := filepath.Join(sb.root, "sync", "foo")
				sb.moveAndLink("foo", sync)
				before := sb.snapDir(sync)

				err := sb.s.Rollback("p")
				wantSymlinkRefusal(t, err)
				if strings.Contains(err.Error(), "was modified") {
					t.Fatalf("rollback blamed an edit: %v", err)
				}
				assertSame(t, before, sb.snapDir(sync))
				sb.wantEntries("p", 1)
			})
		})
	}
}

// A link where no directory existed before: removing it is the way out.
func TestRollbackRefusesALinkWhereNoDirectoryWas(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.moduleFile("p", "new/rc", "from p")
		must(t, sb.activate("p"))
		must(t, os.RemoveAll(filepath.Join(sb.host, "new")))
		elsewhere := filepath.Join(sb.root, "elsewhere")
		must(t, os.Mkdir(elsewhere, 0o755))
		must(t, os.Symlink(elsewhere, filepath.Join(sb.host, "new")))

		wantSymlinkRefusal(t, sb.s.Rollback("p"))
		sb.wantEntries("p", 1)

		must(t, os.Remove(filepath.Join(sb.host, "new")))
		must(t, sb.s.Rollback("p"))
		sb.assertNoLedgers()
	})
}

func TestAuditReportsASymlinkedParent(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("foo/rc", "original")
		src := sb.moduleFile("p", "foo/rc", "from p")
		must(t, sb.activate("p"))
		sync := filepath.Join(sb.root, "sync", "foo")
		sb.moveAndLink("foo", sync)

		findings, _, err := sb.s.Audit("p", sb.stack)
		must(t, err)
		if len(findings) != 1 || !strings.Contains(findings[0], "is a symlink") {
			t.Fatalf("findings = %q, want only the symlinked parent", findings)
		}

		// With the deployment gone behind the link, too, only the parent
		// and the source are reported: Audit doesn't look through the link.
		must(t, os.Remove(filepath.Join(sync, "rc")))
		must(t, os.Remove(src))
		findings, _, err = sb.s.Audit("p", sb.stack)
		must(t, err)
		if len(findings) != 2 || !strings.Contains(findings[0], "is a symlink") || !strings.Contains(findings[1], "was deleted from the module") {
			t.Fatalf("findings = %q, want the symlinked parent and the deleted source", findings)
		}
	})
}

// The pre-flight refuses the whole layer before teardown starts, so the
// module's other files stay deployed.
func TestTeardownRefusalLeavesTheLayerWhole(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("foo/rc", "original")
		sb.moduleFile("p", "foo/rc", "from p")
		sb.moduleFile("p", "zz/other", "other from p")
		must(t, sb.activate("p"))
		sb.moveAndLink("foo", filepath.Join(sb.root, "sync", "foo"))
		before := sb.snapshot()

		for _, force := range []bool{false, true} {
			wantSymlinkRefusal(t, sb.deactivate("p", force))
			assertSame(t, before, sb.snapshot())
			sb.wantEntries("p", 2)
		}
	})
}

// The check goes by what the layers above leave behind, not by what they still
// have in place.
func TestCheckTeardownLooksPastTheLayersAbove(t *testing.T) {
	all := []string{"home", "system"}
	for _, tc := range []struct {
		name    string
		prepare func(sb *sandbox)
		refuses []string // halves in which layer a can't go off
		force   bool
	}{
		{"a link of b's where a had a directory", func(sb *sandbox) {
			sb.moduleFile("a", "d/x", "a")
			must(sb.t, sb.activate("a"))
			must(sb.t, os.RemoveAll(filepath.Join(sb.host, "d")))
			sb.moduleFile("b", "d", "b")
			must(sb.t, sb.activate("b"))
		}, nil, false},
		{"the owner's link that b covers comes back", func(sb *sandbox) {
			sb.moduleFile("a", "d/x", "a")
			must(sb.t, sb.activate("a"))
			sb.moveAndLink("d", filepath.Join(sb.root, "moved"))
			sb.moduleFile("b", "d", "b")
			must(sb.t, sb.activate("b"))
		}, all, false},
		{"the owner's link comes back above a path of c's", func(sb *sandbox) {
			sb.moduleFile("a", "d/e/x", "a")
			must(sb.t, sb.activate("a"))
			sb.moveAndLink("d", filepath.Join(sb.root, "moved"))
			sb.moduleFile("b", "d", "b")
			must(sb.t, sb.activate("b"))
			must(sb.t, os.Remove(filepath.Join(sb.host, "d")))
			sb.moduleFile("c", "d/e", "c")
			must(sb.t, sb.activate("c"))
		}, all, true},
		// b's copy stays when its backup is gone, and then it is in a's way.
		{"b's backup is gone", func(sb *sandbox) {
			sb.moduleFile("a", "f", "a")
			sb.moduleFile("b", "f", "b")
			must(sb.t, sb.activate("a"))
			must(sb.t, sb.activate("b"))
			must(sb.t, os.RemoveAll(filepath.Join(sb.host, ".arcus")))
		}, []string{"system"}, false},
		{"a file of a's that b covers was replaced", func(sb *sandbox) {
			sb.moduleFile("a", "f", "a")
			sb.moduleFile("b", "f", "b")
			must(sb.t, sb.activate("a"))
			must(sb.t, os.Remove(filepath.Join(sb.host, "f")))
			sb.hostFile("f", "mine")
			must(sb.t, sb.activate("b"))
		}, all, false},
		{"an edited file of a's in a directory that isn't safe for a backup", func(sb *sandbox) {
			sb.moduleFile("a", "d/f", "a")
			sb.moduleFile("b", "g", "b")
			must(sb.t, sb.activate("a"))
			must(sb.t, os.Remove(filepath.Join(sb.host, "d/f")))
			sb.hostFile("d/f", "mine")
			must(sb.t, sb.activate("b"))
			must(sb.t, os.Chmod(filepath.Join(sb.host, "d"), 0o777))
		}, []string{"system"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachHalf(t, func(t *testing.T, sb *sandbox) {
				tc.prepare(sb)
				refuses := slices.Contains(tc.refuses, sb.s.Subdir)
				before := sb.snapshot()
				if err := sb.s.CheckTeardown(sb.topDown(), sb.stack, tc.force); (err != nil) != refuses {
					t.Errorf("check = %v, want a refusal: %v", err, refuses)
				}
				assertSame(t, before, sb.snapshot())

				for len(sb.stack) > 1 {
					must(t, sb.deactivate(sb.stack[len(sb.stack)-1], tc.force))
				}
				if err := sb.deactivate("a", tc.force); (err != nil) != refuses {
					t.Errorf("a's teardown = %v, want a refusal: %v", err, refuses)
				}
			})
		})
	}

	t.Run("after an interrupted turn-off", func(t *testing.T) {
		for _, h := range halves {
			for n := 1; ; n++ {
				sb := newSandbox(t, h)
				for _, m := range []string{"a", "b", "c"} {
					sb.moduleFile(m, "f", m)
					sb.moduleFile(m, "only-"+m, m)
					must(t, sb.activate(m))
				}
				crashed, err := runUntilCrash(sb, n, func() error { return sb.deactivate("b", false) })
				must(t, err)
				if !crashed {
					break
				}
				if l, err := sb.s.LoadLedger("b"); err != nil || l == nil {
					must(t, err)
					continue // b was off, only the caller didn't hear of it
				}
				check := sb.s.CheckTeardown(sb.topDown(), sb.stack, false)
				for _, m := range []string{"c", "b", "a"} {
					if err = sb.deactivate(m, false); err != nil {
						break
					}
				}
				if (check != nil) != (err != nil) {
					t.Errorf("%s, crash %d: check = %v, teardown = %v", h.name, n, check, err)
				}
			}
		}
	})

	// A lower layer is judged by what is left once the upper ones are gone, so
	// it can't be when one of them can't go.
	t.Run("stops at the first layer that can't go", func(t *testing.T) {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			for _, m := range []string{"a", "b"} {
				sb.moduleFile(m, "f", m)
				must(t, sb.activate(m))
			}
			sb.moveAndLink(".arcus", filepath.Join(sb.root, "moved"))
			err := sb.s.CheckTeardown(sb.topDown(), sb.stack, false)
			wantSymlinkRefusal(t, err)
			if strings.Contains(err.Error(), `"a"`) {
				t.Errorf("check = %v, want only b's problem", err)
			}
		})
	})
}

// Layers can go off from anywhere in the stack, in any order. The check says
// beforehand how that ends, whichever file was replaced or is gone.
func TestCheckTeardownInAnyOrder(t *testing.T) {
	orders := [][]string{{"a"}, {"b"}, {"c"}, {"a", "b"}, {"a", "c"}, {"b", "a"}, {"b", "c"}, {"c", "a"}, {"c", "b"},
		{"a", "b", "c"}, {"a", "c", "b"}, {"b", "a", "c"}, {"b", "c", "a"}, {"c", "a", "b"}, {"c", "b", "a"}}
	run := func(t *testing.T, h half, order []string, file string, gone, force bool) {
		sb := newSandbox(t, h)
		sb.hostFile("f", "ORIGINAL")
		for _, m := range []string{"a", "b", "c"} {
			sb.moduleFile(m, "f", m)
			sb.moduleFile(m, "only-"+m, m)
			must(t, sb.activate(m))
		}
		if file != "" {
			must(t, os.Remove(filepath.Join(sb.host, file)))
			if !gone {
				sb.hostFile(file, "mine")
			}
		}
		before := sb.snapshot()
		check := sb.s.CheckTeardown(order, sb.stack, force)
		preview := sb.s.PreviewTeardown(order, sb.stack, force)
		assertSame(t, before, sb.snapshot())

		var err error
		for _, m := range order {
			if err = sb.deactivate(m, force); err != nil {
				break
			}
		}
		if (check != nil) != (err != nil) || errors.Is(check, ErrForeign) != errors.Is(err, ErrForeign) {
			t.Errorf("%q gone=%v force=%v: check = %v, teardown = %v", file, gone, force, check, err)
		}
		if fmt.Sprint(preview) != fmt.Sprint(check) {
			t.Errorf("%q gone=%v force=%v: preview = %v, check = %v", file, gone, force, preview, check)
		}
		if check != nil && !gone && !strings.Contains(check.Error(), filepath.Join(sb.host, file)) {
			t.Errorf("%q force=%v: check = %v, want it to name the file", file, force, check)
		}
	}
	for _, h := range halves {
		for _, order := range orders {
			t.Run(h.name+"/"+strings.Join(order, ""), func(t *testing.T) {
				for _, force := range []bool{false, true} {
					run(t, h, order, "", false, force)
					for _, file := range []string{"f", ".arcus/f/a", ".arcus/f/b", ".arcus/f/orig", "only-b"} {
						run(t, h, order, file, false, force)
						run(t, h, order, file, true, force)
					}
				}
			})
		}
	}
}

// -f moves aside what was changed in every layer, so the refusal names it all.
func TestCheckTeardownNamesTheChangedFilesOfEveryLayer(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		for _, m := range []string{"a", "b"} {
			sb.moduleFile(m, "only-"+m, m)
			must(t, sb.activate(m))
			must(t, os.Remove(filepath.Join(sb.host, "only-"+m)))
			sb.hostFile("only-"+m, "mine")
		}
		err := sb.s.CheckTeardown(sb.topDown(), sb.stack, false)
		if !errors.Is(err, ErrForeign) || !strings.Contains(err.Error(), "only-a") || !strings.Contains(err.Error(), "only-b") {
			t.Errorf("check = %v, want both files", err)
		}
	})
}

// A user who isn't root can't look everywhere in the system half, nor write
// there. A plan passes over that and still finds what they can see.
func TestPreviewTeardownWithoutRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file mode bits")
	}
	for _, h := range halves {
		t.Run(h.name, func(t *testing.T) {
			sb := newSandbox(t, h)
			sb.hostFile("private/f", "ORIGINAL")
			sb.hostFile("g", "ORIGINAL")
			sb.moduleFile("a", "private/f", "a")
			sb.moduleFile("a", "g", "a")
			must(t, sb.activate("a"))
			// Group-writable, .arcus is refused like one that someone else owns:
			// to the user, root's looks like that.
			for dir, mode := range map[string]os.FileMode{"private": 0, ".arcus/g": 0o555, ".arcus": 0o575, ".": 0o555} {
				p := filepath.Join(sb.host, dir)
				must(t, os.Chmod(p, mode))
				t.Cleanup(func() { _ = os.Chmod(p, 0o755) })
			}
			for _, force := range []bool{false, true} {
				if err := sb.s.CheckTeardown([]string{"a"}, sb.stack, force); err == nil || errors.Is(err, ErrForeign) {
					t.Errorf("check(force=%v) = %v, want a lookup error", force, err)
				}
				err := sb.s.PreviewTeardown([]string{"a"}, sb.stack, force)
				if h.name == "home" && err == nil {
					t.Errorf("preview(force=%v) succeeded, but the home half is the user's own", force)
				}
				if h.name == "system" && err != nil {
					t.Errorf("preview(force=%v) = %v, want what only root sees passed over", force, err)
				}
			}
			if h.name == "home" {
				return
			}

			must(t, os.WriteFile(filepath.Join(sb.host, "g"), []byte("mine"), 0o644))
			err := sb.s.PreviewTeardown([]string{"a"}, sb.stack, false)
			if !errors.Is(err, ErrForeign) || !strings.Contains(err.Error(), filepath.Join(sb.host, "g")) || strings.Contains(err.Error(), "private") {
				t.Errorf("preview = %v, want only g", err)
			}
			must(t, sb.s.PreviewTeardown([]string{"a"}, sb.stack, true))
		})
	}
}

func TestTeardownRefusesLookupError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory mode bits")
	}
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("private/foo/rc", "original")
		sb.moduleFile("p", "private/foo/rc", "from p")
		must(t, sb.activate("p"))

		priv := filepath.Join(sb.host, "private")
		must(t, os.Chmod(priv, 0))
		t.Cleanup(func() { _ = os.Chmod(priv, 0o755) })

		for _, force := range []bool{false, true} {
			if err := sb.deactivate("p", force); err == nil {
				t.Fatalf("deactivate(force=%v) succeeded despite unreadable parent", force)
			}
			sb.wantEntries("p", 1)
		}
		if err := sb.s.Rollback("p"); err == nil {
			t.Fatal("rollback succeeded despite unreadable parent")
		}
		sb.wantEntries("p", 1)

		findings, notes, err := sb.s.Audit("p", sb.stack)
		must(t, err)
		if sb.s.Copy {
			if len(findings) != 0 {
				t.Fatalf("unprivileged system audit reported findings = %v, want notes only", findings)
			}
			if len(notes) != 1 || !strings.Contains(notes[0], "cannot inspect without root") {
				t.Fatalf("unprivileged system audit notes = %v, want one root-only note", notes)
			}
		} else {
			if len(notes) != 0 {
				t.Fatalf("home audit reported notes = %v, want findings only", notes)
			}
			if len(findings) == 0 {
				t.Fatal("home audit reported no finding for unreadable parent")
			}
			for _, f := range findings {
				if strings.Contains(f, "deployment is missing") || strings.Contains(f, "was modified") {
					t.Errorf("audit misclassified lookup error: %s", f)
				}
			}
		}

		must(t, os.Chmod(priv, 0o755))
		must(t, sb.deactivate("p", false))
		if got := sb.read("private/foo/rc"); got != "original" {
			t.Fatalf("rc = %q, want original restored", got)
		}
		sb.assertNoLedgers()
	})

	// Unreadable deployed copy with missing backup must not look finished.
	t.Run("unreadable copy with missing backup", func(t *testing.T) {
		sb := newSandbox(t, halves[1])
		sb.hostFile("conf", "original")
		sb.moduleFile("p", "conf", "from p")
		must(t, sb.activate("p"))
		must(t, os.Remove(filepath.Join(sb.host, ".arcus/conf/orig")))
		conf := filepath.Join(sb.host, "conf")
		must(t, os.Chmod(conf, 0))
		t.Cleanup(func() { _ = os.Chmod(conf, 0o644) })

		for _, force := range []bool{false, true} {
			if err := sb.deactivate("p", force); err == nil {
				t.Fatalf("deactivate(force=%v) succeeded on unreadable copy", force)
			}
			sb.wantEntries("p", 1)
		}
		must(t, os.Chmod(conf, 0o644))
		must(t, sb.deactivate("p", false))
		sb.assertNoLedgers()
	})
}

func TestTeardownConvergesOnENOTDIR(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("foo/rc", "original")
		sb.moduleFile("p", "foo/rc", "from p")
		must(t, sb.activate("p"))
		must(t, os.RemoveAll(filepath.Join(sb.host, "foo")))
		sb.hostFile("foo", "now a file")

		must(t, sb.deactivate("p", false))
		sb.assertNoLedgers()
		if got := sb.read("foo"); got != "now a file" {
			t.Fatalf("foo = %q, want user file kept", got)
		}
	})
}

func TestRenameRefusesSymlinkedParent(t *testing.T) {
	t.Run("home link below symlinked parent", func(t *testing.T) {
		sb := newSandbox(t, halves[0])
		sb.moduleFile("old", "foo/rc", "from old")
		must(t, sb.activate("old"))
		sync := filepath.Join(sb.root, "sync", "foo")
		sb.moveAndLink("foo", sync)
		before := sb.snapDir(sync)

		oldDir := sb.s.Dirs["old"]
		newDir := filepath.Join(filepath.Dir(oldDir), "new")
		wantSymlinkRefusal(t, sb.s.Rename("old", "new", oldDir, newDir, sb.stack))
		assertSame(t, before, sb.snapDir(sync))
		sb.wantEntries("old", 1)
	})

	t.Run("other layer backup below symlinked parent", func(t *testing.T) {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			sb.moduleFile("old", "foo/rc", "from old")
			sb.moduleFile("top", "foo/rc", "from top")
			must(t, sb.activate("old"))
			must(t, sb.activate("top"))
			topLedger, err := os.ReadFile(sb.s.ledgerPath("top"))
			must(t, err)

			sync := filepath.Join(sb.root, "sync", "foo")
			sb.moveAndLink("foo", sync)
			before := sb.snapDir(sync)

			oldDir := sb.s.Dirs["old"]
			newDir := filepath.Join(filepath.Dir(oldDir), "new")
			wantSymlinkRefusal(t, sb.s.Rename("old", "new", oldDir, newDir, sb.stack))
			assertSame(t, before, sb.snapDir(sync))
			if got, err := os.ReadFile(sb.s.ledgerPath("top")); err != nil || string(got) != string(topLedger) {
				t.Fatalf("upper ledger changed on refusal: %v", err)
			}
			sb.wantEntries("old", 1)

			// Once restored, Rename succeeds and retags the backup cleanly.
			sb.moveBack("foo", sync)
			must(t, os.Rename(oldDir, newDir))
			sb.s.Dirs["new"] = newDir
			delete(sb.s.Dirs, "old")
			must(t, sb.s.Rename("old", "new", oldDir, newDir, sb.stack))
			sb.stack[0] = "new"
			if !exists(filepath.Join(sb.host, "foo/.arcus/rc/new")) {
				t.Fatal("backup was not renamed to .arcus/rc/new")
			}
		})
	})

	t.Run("read-only and unreadable-for-fsync deployment dirs caught in CheckRename", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory mode bits")
		}
		for _, mode := range []os.FileMode{0o555, 0o300} {
			sb := newSandbox(t, halves[0])
			sb.moduleFile("old", "ro/rc", "from old")
			must(t, sb.activate("old"))
			ro := filepath.Join(sb.host, "ro")
			must(t, os.Chmod(ro, mode))
			t.Cleanup(func() { _ = os.Chmod(ro, 0o755) })

			oldDir := sb.s.Dirs["old"]
			newDir := filepath.Join(filepath.Dir(oldDir), "new")
			if err := sb.s.CheckRename("old", "new", oldDir, newDir, sb.stack); err == nil {
				t.Fatalf("CheckRename succeeded on %04o deployment dir", mode)
			}
		}
	})

	t.Run("overlong arcus-tmp path caught in CheckRename", func(t *testing.T) {
		sb := newSandbox(t, halves[0])
		// Legacy sidecar backup at 248 bytes (<244>.old): legal on its own,
		// but "<244>.old.arcus-tmp" (258) exceeds NAME_MAX.
		longName := strings.Repeat("a", 244)
		sb.moduleFile("old", longName, "from old")
		sb.moduleFile("top", longName, "from top")
		must(t, sb.activate("old"))
		must(t, sb.activate("top"))
		topL, err := sb.s.LoadLedger("top")
		must(t, err)
		legacy := filepath.Join(sb.host, longName+".old")
		must(t, os.Rename(topL.Entries[0].Backup, legacy))
		topL.Entries[0].Backup = legacy
		must(t, sb.s.saveLedger(topL))

		oldDir := sb.s.Dirs["old"]
		newDir := filepath.Join(filepath.Dir(oldDir), "new")
		if err := sb.s.CheckRename("old", "new", oldDir, newDir, sb.stack); err == nil {
			t.Fatal("CheckRename succeeded when relink .arcus-tmp exceeds NAME_MAX")
		}
	})
}

func TestCheckRenameRefusesLedgerAnomalies(t *testing.T) {
	t.Run("orphan old ledger refused", func(t *testing.T) {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			sb.moduleFile("old", "rc", "from old")
			must(t, sb.activate("old"))
			raw, err := os.ReadFile(sb.s.ledgerPath("old"))
			must(t, err)
			oldDir := sb.s.Dirs["old"]
			newDir := filepath.Join(filepath.Dir(oldDir), "new")

			// Active stack omits "old", leaving an orphan ledger on disk.
			if err := sb.s.CheckRename("old", "new", oldDir, newDir, nil); err == nil || !strings.Contains(err.Error(), "doctor --fix") {
				t.Fatalf("CheckRename orphan err = %v, want doctor --fix refusal", err)
			}
			if err := sb.s.Rename("old", "new", oldDir, newDir, nil); err == nil {
				t.Fatal("Rename succeeded with orphan old ledger")
			}
			if got, err := os.ReadFile(sb.s.ledgerPath("old")); err != nil || string(got) != string(raw) {
				t.Fatalf("orphan ledger changed on refusal: %v", err)
			}
		})
	})

	t.Run("interrupted old ledger and missing ledger for stack entry refused", func(t *testing.T) {
		for _, status := range []string{StatusActivating, StatusDeactivating} {
			sb := newSandbox(t, halves[0])
			sb.moduleFile("old", "rc", "from old")
			must(t, sb.activate("old"))
			l, err := sb.s.LoadLedger("old")
			must(t, err)
			l.Status = status
			must(t, sb.s.saveLedger(l))

			oldDir := sb.s.Dirs["old"]
			newDir := filepath.Join(filepath.Dir(oldDir), "new")
			if err := sb.s.CheckRename("old", "new", oldDir, newDir, sb.stack); err == nil || !strings.Contains(err.Error(), "doctor --fix") {
				t.Fatalf("CheckRename(%s) err = %v, want doctor --fix refusal", status, err)
			}
		}

		sb := newSandbox(t, halves[0])
		if err := sb.s.CheckRename("old", "new", "/a", "/b", []string{"old"}); err == nil || !strings.Contains(err.Error(), "doctor --fix") {
			t.Fatalf("CheckRename missing ledger err = %v, want doctor --fix refusal", err)
		}
	})

	t.Run("hold ledger refused", func(t *testing.T) {
		sb := newSandbox(t, halves[0])
		must(t, sb.s.Hold())
		if err := sb.s.CheckRename("old", "new", "/a", "/b", nil); err == nil || !strings.Contains(err.Error(), "doctor --fix") {
			t.Fatalf("CheckRename with hold err = %v, want doctor --fix refusal", err)
		}
	})

	t.Run("destination ledger checks", func(t *testing.T) {
		sb := newSandbox(t, halves[0])
		sb.moduleFile("old", "a", "from old")
		sb.moduleFile("new", "b", "from new")
		must(t, sb.activate("old"))
		must(t, sb.activate("new"))
		oldDir := sb.s.Dirs["old"]
		newDir := sb.s.Dirs["new"]

		// Active new ledger is refused by CheckRename / Rename.
		if err := sb.s.CheckRename("old", "new", oldDir, newDir, sb.stack); err == nil || !strings.Contains(err.Error(), "already has an active") {
			t.Fatalf("CheckRename onto active new ledger err = %v", err)
		}

		// Also with old gone: only a rename that has begun may find it there.
		must(t, sb.deactivate("old", false))
		if err := sb.s.CheckRenameLedgers("old", "new", sb.stack); err == nil {
			t.Fatal("CheckRenameLedgers succeeded with active new ledger")
		}

		// Orphan and interrupted new ledgers are refused with the repair.
		if err := sb.s.CheckRenameLedgers("old", "new", nil); err == nil || !strings.Contains(err.Error(), "doctor --fix") {
			t.Fatalf("CheckRenameLedgers orphan new err = %v, want doctor --fix refusal", err)
		}
		newL, err := sb.s.LoadLedger("new")
		must(t, err)
		newL.Status = StatusActivating
		must(t, sb.s.saveLedger(newL))
		if err := sb.s.CheckRenameLedgers("old", "new", sb.stack); err == nil || !strings.Contains(err.Error(), "doctor --fix") {
			t.Fatalf("CheckRenameLedgers interrupted new err = %v, want doctor --fix refusal", err)
		}
	})

	t.Run("orphan other ledger referencing old backup refused", func(t *testing.T) {
		sb := newSandbox(t, halves[0])
		sb.moduleFile("old", "rc", "from old")
		sb.moduleFile("top", "rc", "from top")
		must(t, sb.activate("old"))
		must(t, sb.activate("top"))
		oldDir := sb.s.Dirs["old"]
		newDir := filepath.Join(filepath.Dir(oldDir), "new")

		// top is left as an orphan ledger while activeStack only has old.
		if err := sb.s.CheckRename("old", "new", oldDir, newDir, []string{"old"}); err == nil || !strings.Contains(err.Error(), "doctor --fix") {
			t.Fatalf("CheckRename with orphan backup holder err = %v, want doctor --fix refusal", err)
		}
	})

	t.Run("clean module without layer succeeds", func(t *testing.T) {
		sb := newSandbox(t, halves[0])
		if err := sb.s.CheckRename("old", "new", "/a", "/b", nil); err != nil {
			t.Fatalf("CheckRename clean err = %v", err)
		}
		if err := sb.s.Rename("old", "new", "/a", "/b", nil); err != nil {
			t.Fatalf("Rename clean err = %v", err)
		}
	})
}

func TestActivationReservesBackupPaths(t *testing.T) {
	t.Run("foo symlink and foo.orig/rc", func(t *testing.T) {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			outside := filepath.Join(sb.root, "outside")
			must(t, os.MkdirAll(outside, 0o755))
			must(t, os.Symlink(outside, filepath.Join(sb.host, "foo")))

			sb.moduleFile("p", "foo", "from p")
			sb.moduleFile("p", "foo.orig/rc", "rc from p")
			must(t, sb.activate("p"))

			if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
				t.Fatalf("wrote into symlink target %s: %v %v", outside, entries, err)
			}
			if got := sb.read("foo.orig/rc"); got != "rc from p" {
				t.Fatalf("foo.orig/rc = %q", got)
			}
			if target, err := os.Readlink(filepath.Join(sb.host, ".arcus/foo/orig")); err != nil || target != outside {
				t.Fatalf("backup .arcus/foo/orig = %q (%v), want symlink to %s", target, err, outside)
			}
			if dangling, foreign, err := sb.s.DanglingBackups(); err != nil || len(dangling) != 0 || len(foreign) != 0 {
				t.Fatalf("DanglingBackups = %v, %v (%v), want empty", dangling, foreign, err)
			}

			must(t, sb.deactivate("p", false))
			if target, err := os.Readlink(filepath.Join(sb.host, "foo")); err != nil || target != outside {
				t.Fatalf("restored foo = %q (%v), want symlink to %s", target, err, outside)
			}
			if exists(filepath.Join(sb.host, "foo.orig")) || exists(filepath.Join(sb.host, ".arcus")) {
				t.Fatal("leftovers remain after deactivate")
			}
			sb.assertNoLedgers()
		})
	})

	t.Run("foo and foo.orig file", func(t *testing.T) {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			sb.hostFile("foo", "original")
			sb.moduleFile("p", "foo", "from p")
			sb.moduleFile("p", "foo.orig", "orig from p")
			must(t, sb.activate("p"))

			if got := sb.read("foo"); got != "from p" {
				t.Fatalf("foo = %q", got)
			}
			if got := sb.read("foo.orig"); got != "orig from p" {
				t.Fatalf("foo.orig = %q", got)
			}
			if got := sb.read(".arcus/foo/orig"); got != "original" {
				t.Fatalf(".arcus/foo/orig = %q", got)
			}
			if dangling, foreign, err := sb.s.DanglingBackups(); err != nil || len(dangling) != 0 || len(foreign) != 0 {
				t.Fatalf("DanglingBackups = %v, %v (%v), want empty", dangling, foreign, err)
			}
			must(t, sb.deactivate("p", false))
			if got := sb.read("foo"); got != "original" {
				t.Fatalf("restored foo = %q", got)
			}
			sb.assertNoLedgers()
		})
	})

	t.Run("existing ledger missing backup reserved", func(t *testing.T) {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			sb.hostFile("foo", "old orig")
			sb.moduleFile("a", "foo", "from a")
			must(t, sb.activate("a"))
			// Remove a's deployment and its recorded backup .arcus/foo/orig from disk,
			// then activate b without a in below (e.g. a is an orphan ledger)
			// so b's ownerTag is "orig" and would otherwise reuse .arcus/foo/orig.
			must(t, os.Remove(filepath.Join(sb.host, "foo")))
			must(t, os.Remove(filepath.Join(sb.host, ".arcus/foo/orig")))
			sb.hostFile("foo", "new host")
			sb.moduleFile("b", "foo", "from b")
			must(t, sb.s.Activate(context.Background(), "b", nil))

			l, err := sb.s.LoadLedger("b")
			must(t, err)
			if l.Entries[0].Backup == filepath.Join(sb.host, ".arcus/foo/orig") {
				t.Fatalf("b reused backup path %s still referenced by a's ledger", l.Entries[0].Backup)
			}
		})
	})
}

func TestDanglingBackupsSkipsSymlinkedParent(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.moduleFile("p", "foo/rc", "from p")
		outside := filepath.Join(sb.root, "outside")
		must(t, os.MkdirAll(outside, 0o755))
		must(t, os.WriteFile(filepath.Join(outside, "rc.orig"), []byte("unrelated"), 0o644))
		must(t, os.Symlink(outside, filepath.Join(sb.host, "foo")))

		got, foreign, err := sb.s.DanglingBackups()
		must(t, err)
		if len(got) != 0 || len(foreign) != 0 {
			t.Fatalf("DanglingBackups scanned through symlinked parent: %v, %v", got, foreign)
		}
	})
}

func TestSymlinkedParentRefusalsGroupedByDirectory(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		elsewhere := filepath.Join(sb.root, "elsewhere")
		must(t, os.MkdirAll(elsewhere, 0o755))
		for _, name := range []string{"a", "b", "c"} {
			sb.moduleFile("p", "foo/"+name, "from p")
		}
		// Activation refusal grouped into one header for foo.
		must(t, os.Symlink(elsewhere, filepath.Join(sb.host, "foo")))
		err := sb.activate("p")
		wantSymlinkRefusal(t, err)
		if n := strings.Count(err.Error(), "is a symlink"); n != 1 {
			t.Fatalf("activation repeated symlink header %d times:\n%v", n, err)
		}
		for _, name := range []string{"foo/a", "foo/b", "foo/c"} {
			if !strings.Contains(err.Error(), name) {
				t.Errorf("activation refusal missing %s:\n%v", name, err)
			}
		}

		// Activate cleanly, move foo behind a symlink, check Deactivate, Rollback, and Audit.
		must(t, os.Remove(filepath.Join(sb.host, "foo")))
		must(t, sb.activate("p"))
		sync := filepath.Join(sb.root, "sync", "foo")
		sb.moveAndLink("foo", sync)

		err = sb.deactivate("p", false)
		wantSymlinkRefusal(t, err)
		if n := strings.Count(err.Error(), "is a symlink"); n != 1 {
			t.Fatalf("deactivate repeated symlink header %d times:\n%v", n, err)
		}
		for _, name := range []string{"foo/a", "foo/b", "foo/c"} {
			if !strings.Contains(err.Error(), name) {
				t.Errorf("deactivate refusal missing %s:\n%v", name, err)
			}
		}

		err = sb.s.Rollback("p")
		wantSymlinkRefusal(t, err)
		if n := strings.Count(err.Error(), "is a symlink"); n != 1 {
			t.Fatalf("rollback repeated symlink header %d times:\n%v", n, err)
		}

		findings, _, err := sb.s.Audit("p", sb.stack)
		must(t, err)
		if len(findings) != 1 {
			t.Fatalf("audit findings = %d (%q), want 1 grouped finding", len(findings), findings)
		}
		for _, name := range []string{"foo/a", "foo/b", "foo/c"} {
			if !strings.Contains(findings[0], name) {
				t.Errorf("audit finding missing %s:\n%s", name, findings[0])
			}
		}
	})
}

func TestCopyDirs(t *testing.T) {
	newHomeCopy := func(t *testing.T) (*sandbox, string, string) {
		t.Helper()
		sb := newSandbox(t, halves[0])
		cfgDir := filepath.Join(sb.s.Target, ".config/systemd/user")
		dataDir := filepath.Join(sb.s.Target, ".local/share/systemd/user")
		sb.s.CopyDirs = []string{cfgDir, dataDir}
		return sb, cfgDir, dataDir
	}
	writeHomeMod := func(t *testing.T, sb *sandbox, mod, rel, content string) string {
		t.Helper()
		dir := sb.module(mod)
		p := filepath.Join(dir, "home", rel)
		must(t, os.MkdirAll(filepath.Dir(p), 0o755))
		must(t, os.WriteFile(p, []byte(content), 0o644))
		return p
	}

	t.Run("copies direct children and links drop-ins and other files", func(t *testing.T) {
		sb, cfgDir, dataDir := newHomeCopy(t)
		writeHomeMod(t, sb, "u", ".config/systemd/user/a.service", "[Unit]\n")
		writeHomeMod(t, sb, "u", ".local/share/systemd/user/b.service", "[Unit]\n")
		writeHomeMod(t, sb, "u", ".config/systemd/user/a.service.d/override.conf", "[Service]\n")
		writeHomeMod(t, sb, "u", ".bashrc", "export A=1\n")

		must(t, sb.activate("u"))
		for _, p := range []string{filepath.Join(cfgDir, "a.service"), filepath.Join(dataDir, "b.service")} {
			if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
				t.Errorf("%s: fi=%v err=%v, want regular file copy", p, fi, err)
			}
		}
		for _, p := range []string{
			filepath.Join(cfgDir, "a.service.d/override.conf"),
			filepath.Join(sb.s.Target, ".bashrc"),
		} {
			if fi, err := os.Lstat(p); err != nil || fi.Mode()&os.ModeSymlink == 0 {
				t.Errorf("%s: fi=%v err=%v, want symlink", p, fi, err)
			}
		}
		stale, err := sb.s.Stale("u")
		must(t, err)
		if len(stale) != 0 {
			t.Errorf("Stale after clean activate = %v, want empty", stale)
		}
		findings, _, err := sb.s.Audit("u", sb.stack)
		must(t, err)
		if len(findings) != 0 {
			t.Errorf("Audit after clean activate = %v, want empty", findings)
		}
	})

	t.Run("non-regular files refused in Activate and Stale and reported in Audit", func(t *testing.T) {
		sb, cfgDir, _ := newHomeCopy(t)
		dir := sb.module("bad")
		p := filepath.Join(dir, "home/.config/systemd/user/mask.service")
		must(t, os.MkdirAll(filepath.Dir(p), 0o755))
		must(t, os.Symlink("/dev/null", p))
		if err := sb.activate("bad"); err == nil || !strings.Contains(err.Error(), "not a regular file") || strings.Contains(err.Error(), "system files") {
			t.Fatalf("Activate symlink in CopyDirs err = %v", err)
		}
		if _, err := os.Lstat(filepath.Join(cfgDir, "mask.service")); !os.IsNotExist(err) {
			t.Errorf("refused activation deployed file: %v", err)
		}

		// Recorded KindCopy source replaced by symlink: Stale refuses before restack, Audit reports safely.
		src := writeHomeMod(t, sb, "ok", ".config/systemd/user/ok.service", "[Unit]\n")
		must(t, sb.activate("ok"))
		must(t, os.Remove(src))
		must(t, os.Symlink("/dev/null", src))
		if _, err := sb.s.Stale("ok"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("Stale on recorded symlink err = %v", err)
		}
		findings, _, err := sb.s.Audit("ok", sb.stack)
		must(t, err)
		if len(findings) != 1 || !strings.Contains(findings[0], "no longer a regular file") {
			t.Fatalf("Audit on non-regular KindCopy source = %v", findings)
		}

		// Restore regular file, then add a new (+) symlink in CopyDirs -> Stale refuses.
		must(t, os.Remove(src))
		must(t, os.WriteFile(src, []byte("[Unit]\n"), 0o644))
		added := filepath.Join(filepath.Dir(src), "added.service")
		must(t, os.Symlink("/dev/null", added))
		if _, err := sb.s.Stale("ok"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("Stale on newly added symlink err = %v", err)
		}
		must(t, os.Remove(added))

		// Replacing a deployed copy source with a directory yields '-' removal, not a non-regular error.
		must(t, os.Remove(src))
		must(t, os.Mkdir(src, 0o755))
		changes, err := sb.s.Stale("ok")
		must(t, err)
		if len(changes) != 1 || changes[0].Op != '-' {
			t.Fatalf("Stale after replacing source with dir = %v, want single '-'", changes)
		}
	})
}

func TestSourceLookupErrors(t *testing.T) {
	t.Run("Stale returns error on unreadable source parent instead of removal", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory mode bits")
		}
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			src := sb.moduleFile("p", "sub/a", "data")
			must(t, sb.activate("p"))

			sub := filepath.Dir(src)
			must(t, os.Chmod(sub, 0o000))
			t.Cleanup(func() { _ = os.Chmod(sub, 0o755) })

			if changes, err := sb.s.Stale("p"); err == nil {
				t.Fatalf("Stale = %v, nil; want permission error", changes)
			} else if !errors.Is(err, os.ErrPermission) {
				t.Errorf("Stale err = %v, want permission error", err)
			}
		})
	})

	t.Run("Stale returns error on unreadable copy source instead of change", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses file mode bits")
		}
		sb := newSandbox(t, halves[1])
		src := sb.moduleFile("p", "app.conf", "data")
		must(t, sb.activate("p"))

		must(t, os.Chmod(src, 0o000))
		t.Cleanup(func() { _ = os.Chmod(src, 0o644) })

		if changes, err := sb.s.Stale("p"); err == nil {
			t.Fatalf("Stale = %v, nil; want permission error", changes)
		} else if !errors.Is(err, os.ErrPermission) {
			t.Errorf("Stale err = %v, want permission error", err)
		}
	})

	t.Run("Stale still reports removal on deleted file, dir-became-file, and non-dir tree", func(t *testing.T) {
		sb := newSandbox(t, halves[0])
		srcA := sb.moduleFile("p", "sub/a", "one")
		srcB := sb.moduleFile("p", "b", "two")
		must(t, sb.activate("p"))

		// Delete b directly, and replace sub/ with a regular file (ENOTDIR for sub/a).
		must(t, os.Remove(srcB))
		sub := filepath.Dir(srcA)
		must(t, os.RemoveAll(sub))
		must(t, os.WriteFile(sub, []byte("now a file"), 0o644))

		changes, err := sb.s.Stale("p")
		must(t, err)
		var removed, added int
		for _, c := range changes {
			switch c.Op {
			case '-':
				removed++
			case '+':
				added++
			}
		}
		if removed != 2 || added != 1 {
			t.Fatalf("Stale = %v, want 2 removals and 1 addition (sub)", changes)
		}

		// Replacing the tree root itself with a regular file removes entries without emitting + Target.
		tree := filepath.Join(sb.module("p"), "home")
		must(t, os.RemoveAll(tree))
		must(t, os.WriteFile(tree, []byte("not a dir"), 0o644))
		changes, err = sb.s.Stale("p")
		must(t, err)
		for _, c := range changes {
			if c.Op != '-' {
				t.Errorf("unexpected non-removal change when tree is a file: %+v", c)
			}
		}
		if len(changes) != 2 {
			t.Errorf("Stale with file tree = %v, want 2 removals", changes)
		}
	})

	t.Run("HasTree and Activate surface non-absence stat errors", func(t *testing.T) {
		sb := newSandbox(t, halves[0])
		if ok, err := sb.s.HasTree("unknown"); err != nil || ok {
			t.Errorf("HasTree(unknown) = %v, %v; want false, nil", ok, err)
		}
		must(t, os.MkdirAll(sb.module("empty"), 0o755))
		if ok, err := sb.s.HasTree("empty"); err != nil || ok {
			t.Errorf("HasTree(empty) = %v, %v; want false, nil", ok, err)
		}
		fileDir := sb.module("filetree")
		must(t, os.MkdirAll(fileDir, 0o755))
		must(t, os.WriteFile(filepath.Join(fileDir, "home"), []byte("x"), 0o644))
		if ok, err := sb.s.HasTree("filetree"); err != nil || ok {
			t.Errorf("HasTree(filetree) = %v, %v; want false, nil", ok, err)
		}
		sb.moduleFile("present", "a", "one")
		if ok, err := sb.s.HasTree("present"); err != nil || !ok {
			t.Errorf("HasTree(present) = %v, %v; want true, nil", ok, err)
		}

		if os.Geteuid() == 0 {
			return
		}
		sb.moduleFile("locked", "a", "one")
		locked := sb.module("locked")
		must(t, os.Chmod(locked, 0o000))
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

		if ok, err := sb.s.HasTree("locked"); err == nil || ok {
			t.Fatalf("HasTree(locked) = %v, %v; want false, permission error", ok, err)
		} else if !errors.Is(err, os.ErrPermission) {
			t.Errorf("HasTree(locked) err = %v, want permission error", err)
		}
		if err := sb.activate("locked"); err == nil || !errors.Is(err, os.ErrPermission) {
			t.Errorf("Activate(locked) err = %v, want permission error", err)
		}
	})

	t.Run("Audit surfaces unreadable source subdirectories alongside other findings", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory mode bits")
		}
		sb := newSandbox(t, halves[0])
		sb.moduleFile("p", "a", "one")
		must(t, sb.activate("p"))

		// Delete the deployed host link (one finding) and add an unreadable source subdir (second finding).
		must(t, os.Remove(filepath.Join(sb.host, "a")))
		secret := filepath.Join(sb.module("p"), "home", "etc", "secret")
		must(t, os.MkdirAll(secret, 0o755))
		must(t, os.WriteFile(filepath.Join(secret, "hidden"), []byte("x"), 0o644))
		must(t, os.Chmod(secret, 0o000))
		t.Cleanup(func() { _ = os.Chmod(secret, 0o755) })

		findings, _, err := sb.s.Audit("p", sb.stack)
		must(t, err)
		joined := strings.Join(findings, "\n")
		if !strings.Contains(joined, "deployment is missing") {
			t.Errorf("Audit lost missing-deployment finding:\n%s", joined)
		}
		if !strings.Contains(joined, "cannot inspect source") || !strings.Contains(joined, secret) {
			t.Errorf("Audit missed unreadable source subdir %s:\n%s", secret, joined)
		}
	})
}

func TestActivationRefusesOtherLayerBackupCollision(t *testing.T) {
	// moveBackupToLegacy rewrites a module's recorded backup to a pre-0.17.0
	// sidecar path (and removes any empty .arcus dirs left behind) so legacy
	// cross-layer backup collision checks remain covered under the grouped layout.
	moveBackupToLegacy := func(t *testing.T, sb *sandbox, mod string, legacyRel string) string {
		t.Helper()
		l, err := sb.s.LoadLedger(mod)
		must(t, err)
		dst := filepath.Join(sb.host, legacyRel)
		must(t, os.Rename(l.Entries[0].Backup, dst))
		sb.s.pruneBackupDirs(l.Entries[0].Host)
		l.Entries[0].Backup = dst
		must(t, sb.s.saveLedger(l))
		return dst
	}

	t.Run("exact path collision refused and backup stays intact", func(t *testing.T) {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			sb.hostFile("foo", "host original")
			sb.moduleFile("a", "foo", "from a")
			must(t, sb.activate("a"))
			backup := moveBackupToLegacy(t, sb, "a", "foo.orig")
			before := sb.snapshot()
			aLedger, err := os.ReadFile(sb.s.ledgerPath("a"))
			must(t, err)

			sb.moduleFile("b", "foo.orig", "from b")

			if _, err := sb.s.Preview("b", sb.stack, sb.stack, nil, nil, nil); err == nil || !strings.Contains(err.Error(), "kept by a") || !strings.Contains(err.Error(), backup) || strings.Contains(err.Error(), "remove it first") {
				t.Fatalf("Preview err = %v, want backup collision naming a without removal advice", err)
			}
			if err := sb.activate("b"); err == nil || !strings.Contains(err.Error(), "kept by a") || !strings.Contains(err.Error(), backup) || strings.Contains(err.Error(), "remove it first") {
				t.Fatalf("Activate err = %v, want backup collision naming a without removal advice", err)
			}
			assertSame(t, before, sb.snapshot())
			if got, err := os.ReadFile(sb.s.ledgerPath("a")); err != nil || string(got) != string(aLedger) {
				t.Fatalf("a's ledger changed on refusal: %v", err)
			}

			// Turning a off restores the original and frees foo.orig for b.
			must(t, sb.deactivate("a", false))
			if got := sb.read("foo"); got != "host original" {
				t.Fatalf("foo = %q, want host original restored", got)
			}
			must(t, sb.activate("b"))
			if got := sb.read("foo.orig"); got != "from b" {
				t.Fatalf("foo.orig = %q, want from b", got)
			}
		})
	})

	t.Run("backup-as-parent symlink collision refuses without removal advice", func(t *testing.T) {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			outside := filepath.Join(sb.root, "outside")
			must(t, os.MkdirAll(outside, 0o755))
			must(t, os.Symlink(outside, filepath.Join(sb.host, "foo")))

			sb.moduleFile("a", "foo", "from a")
			must(t, sb.activate("a"))
			backup := moveBackupToLegacy(t, sb, "a", "foo.orig")
			before := sb.snapshot()

			sb.moduleFile("b", "foo.orig/rc", "from b")
			for name, err := range map[string]error{
				"Preview":  func() error { _, err := sb.s.Preview("b", sb.stack, sb.stack, nil, nil, nil); return err }(),
				"Activate": sb.activate("b"),
			} {
				if err == nil {
					t.Fatalf("%s succeeded deploying below a's symlink backup", name)
				}
				msg := err.Error()
				if !strings.Contains(msg, "kept by a") || !strings.Contains(msg, backup) {
					t.Errorf("%s err = %q, want backup collision naming a and %s", name, msg, backup)
				}
				if strings.Contains(msg, "is a symlink") || strings.Contains(msg, "remove it first") {
					t.Errorf("%s err gave dangerous symlink removal advice:\n%s", name, msg)
				}
			}
			assertSame(t, before, sb.snapshot())
			if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
				t.Fatalf("wrote into outside dir %s: %v %v", outside, entries, err)
			}
		})
	})

	t.Run("ancestor collision refused even when recorded backup is missing from disk", func(t *testing.T) {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			sb.hostFile("dir/foo", "host original")
			sb.moduleFile("a", "dir/foo", "from a")
			must(t, sb.activate("a"))
			// Remove dir externally so host no longer has a directory at dir.
			must(t, os.RemoveAll(filepath.Join(sb.host, "dir")))

			sb.moduleFile("b", "dir", "file at dir")
			if err := sb.activate("b"); err == nil || !strings.Contains(err.Error(), "kept by a") {
				t.Fatalf("Activate ancestor collision err = %v, want backup collision naming a", err)
			}
		})
	})

	t.Run("orphan ledger backup refused and normal stacking unaffected", func(t *testing.T) {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			sb.hostFile("foo", "host original")
			sb.moduleFile("a", "foo", "from a")
			must(t, sb.activate("a"))
			moveBackupToLegacy(t, sb, "a", "foo.orig")

			// Normal stacking over foo still works (using grouped backup .arcus/foo/a).
			sb.moduleFile("top", "foo", "from top")
			must(t, sb.activate("top"))
			if !exists(filepath.Join(sb.host, ".arcus/foo/a")) {
				t.Fatal("normal stacking did not back up a's file as .arcus/foo/a")
			}

			// Even if a is omitted from activeStack (orphan), b cannot deploy onto a's legacy backup foo.orig.
			sb.moduleFile("b", "foo.orig", "from b")
			if err := sb.s.Activate(context.Background(), "b", nil); err == nil || !strings.Contains(err.Error(), "kept by a") {
				t.Fatalf("Activate onto orphan backup err = %v, want backup collision naming a", err)
			}
		})
	})

	t.Run("Preview accounts for departing layers and splice hand-over", func(t *testing.T) {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			outside := filepath.Join(sb.root, "outside")
			must(t, os.MkdirAll(outside, 0o755))
			must(t, os.Symlink(outside, filepath.Join(sb.host, "foo")))

			sb.moduleFile("a", "foo", "from a")
			must(t, sb.activate("a"))
			moveBackupToLegacy(t, sb, "a", "foo.orig")

			// Turning a off frees foo.orig (even though it's currently a symlink on disk).
			sb.moduleFile("b", "foo.orig/rc", "from b")
			entries, err := sb.s.Preview("b", nil, sb.stack, nil, map[string]bool{"a": true}, nil)
			if err != nil {
				t.Fatalf("Preview with a turning off failed: %v", err)
			}
			if len(entries) != 1 || entries[0].Backup != "" {
				t.Fatalf("Preview entries = %+v, want single clean deploy with no backup", entries)
			}

			// Add c on top of a on foo (with legacy backup foo.a).
			// Now turning only a off splices foo.orig into c and removes foo.a.
			sb.moduleFile("c", "foo", "from c")
			must(t, sb.activate("c"))
			moveBackupToLegacy(t, sb, "c", "foo.a")

			if _, err := sb.s.Preview("b", []string{"c"}, sb.stack, nil, map[string]bool{"a": true}, nil); err == nil || !strings.Contains(err.Error(), "kept by c") || strings.Contains(err.Error(), "remove it first") {
				t.Fatalf("Preview with spliced backup err = %v, want collision naming c", err)
			}

			// Meanwhile foo.a is removed when a tears down, so deploying foo.a is allowed.
			sb.moduleFile("d", "foo.a", "from d")
			if entries, err := sb.s.Preview("d", []string{"c"}, sb.stack, nil, map[string]bool{"a": true}, nil); err != nil {
				t.Fatalf("Preview onto departing spliced-out backup foo.a failed: %v", err)
			} else if len(entries) != 1 || entries[0].Backup != "" {
				t.Fatalf("Preview onto foo.a entries = %+v, want no backup", entries)
			}
		})
	})

	t.Run("Preview frees spliced-out backup when lower departing layer had no backup", func(t *testing.T) {
		sb := newSandbox(t, halves[0])
		sb.moduleFile("a", "foo", "from a")
		sb.moduleFile("c", "foo", "from c")
		must(t, sb.activate("a")) // no backup
		must(t, sb.activate("c"))
		moveBackupToLegacy(t, sb, "c", "foo.a")

		sb.moduleFile("b", "foo.a", "from b")
		if _, err := sb.s.Preview("b", []string{"c"}, sb.stack, nil, map[string]bool{"a": true}, nil); err != nil {
			t.Fatalf("Preview onto foo.a when a had no backup failed: %v", err)
		}
	})

	t.Run("Preview does not treat surviving upper symlink as freed and reuses departing backup names", func(t *testing.T) {
		sb := newSandbox(t, halves[0])
		outside := filepath.Join(sb.root, "outside")
		must(t, os.MkdirAll(outside, 0o755))
		sb.moduleFile("a", "foo", "from a")
		must(t, sb.activate("a")) // no backup

		// c stacks a symlink-to-dir over a's foo (backing up a's foo as .arcus/foo/a).
		cFoo := filepath.Join(sb.module("c"), "home/etc/foo")
		must(t, os.MkdirAll(filepath.Dir(cFoo), 0o755))
		must(t, os.Symlink(outside, cFoo))
		must(t, sb.activate("c"))

		// Turning a off leaves c's symlink foo in place; even though Frees("a") marks foo,
		// Preview must refuse b deploying foo/rc.
		freed := map[string]bool{}
		must(t, sb.s.Frees("a", nil, freed))
		sb.moduleFile("b", "foo/rc", "from b")
		if _, err := sb.s.Preview("b", []string{"c"}, sb.stack, freed, map[string]bool{"a": true}, nil); err == nil || !strings.Contains(err.Error(), "is a symlink") {
			t.Fatalf("Preview through surviving upper symlink err = %v, want symlink refusal", err)
		}

		// On a clean swap where a backed up bar -> .arcus/bar/orig, Preview for a new module
		// replacing bar reuses departing .arcus/bar/orig instead of advertising orig.1.
		sb2 := newSandbox(t, halves[0])
		sb2.hostFile("bar", "host original")
		sb2.moduleFile("a", "bar", "from a")
		must(t, sb2.activate("a"))
		sb2.moduleFile("b", "bar", "from b")
		entries, err := sb2.s.Preview("b", nil, sb2.stack, nil, map[string]bool{"a": true}, nil)
		must(t, err)
		wantBackup := filepath.Join(sb2.host, ".arcus/bar/orig")
		if len(entries) != 1 || entries[0].Backup != wantBackup {
			t.Fatalf("Preview swap backup = %+v, want %q", entries, wantBackup)
		}
	})

	t.Run("Pass 2 avoids other ledgers' host paths and symlink-aliased backups", func(t *testing.T) {
		// Missing host file recorded in another ledger (e.g. a pre-0.17.0
		// ledger whose host path sits at .arcus/foo/orig) is still reserved in Pass 2.
		sb := newSandbox(t, halves[0])
		must(t, sb.s.saveLedger(&Ledger{
			Version: LedgerVersion,
			Module:  "a",
			Status:  StatusActive,
			Entries: []Entry{{
				Host: filepath.Join(sb.host, ".arcus/foo/orig"),
				Src:  filepath.Join(sb.module("a"), "home/etc/.arcus/foo/orig"),
				Kind: KindLink,
			}},
		}))
		sb.stack = []string{"a"}
		sb.hostFile("foo", "host original")
		sb.moduleFile("b", "foo", "from b")
		must(t, sb.activate("b"))
		l, err := sb.s.LoadLedger("b")
		must(t, err)
		if want := filepath.Join(sb.host, ".arcus/foo/orig.1"); len(l.Entries) != 1 || l.Entries[0].Backup != want {
			t.Fatalf("b backup = %+v, want %q (skipping a's recorded host .arcus/foo/orig)", l.Entries, want)
		}

		// Symlink-aliased recorded backup missing from disk is still reserved in Pass 2.
		sb2 := newSandbox(t, halves[0])
		sb2.hostFile("alias/foo", "host original")
		sb2.moduleFile("a", "alias/foo", "from a")
		must(t, sb2.activate("a"))
		realDir := filepath.Join(sb2.host, "real")
		must(t, os.Rename(filepath.Join(sb2.host, "alias"), realDir))
		must(t, os.Symlink(realDir, filepath.Join(sb2.host, "alias")))
		must(t, os.Remove(filepath.Join(realDir, ".arcus/foo/orig")))

		sb2.hostFile("real/foo", "new original")
		sb2.moduleFile("b", "real/foo", "from b")
		must(t, sb2.activate("b"))
		l2, err := sb2.s.LoadLedger("b")
		must(t, err)
		if want := filepath.Join(sb2.host, "real/.arcus/foo/orig.1"); len(l2.Entries) != 1 || l2.Entries[0].Backup != want {
			t.Fatalf("b aliased backup = %+v, want %q (avoiding a's alias/.arcus/foo/orig)", l2.Entries, want)
		}
	})
}

func TestSymlinkedTreeRootRefusedAndSymlinkedModuleDirAllowed(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		shared := filepath.Join(sb.root, "shared")
		must(t, os.MkdirAll(filepath.Join(shared, "etc"), 0o755))
		must(t, os.WriteFile(filepath.Join(shared, "etc/rc"), []byte("shared\n"), 0o644))

		// Symlinked home/ or system/ root itself is refused everywhere.
		modDir := sb.module("symtree")
		must(t, os.MkdirAll(modDir, 0o755))
		must(t, os.Symlink(shared, filepath.Join(modDir, sb.s.Subdir)))

		if ok, err := sb.s.HasTree("symtree"); err == nil || ok || !strings.Contains(err.Error(), "is a symlink") {
			t.Fatalf("HasTree(symtree) = %v, %v; want symlink error", ok, err)
		}
		if err := sb.activate("symtree"); err == nil || !strings.Contains(err.Error(), "is a symlink") {
			t.Fatalf("Activate(symtree) err = %v, want symlink error", err)
		}
		sb.assertNoLedgers()

		// Symlinked module directory containing a real tree directory still works.
		realMod := filepath.Join(sb.root, "realmod")
		must(t, os.MkdirAll(filepath.Join(realMod, sb.s.Subdir, "etc"), 0o755))
		must(t, os.WriteFile(filepath.Join(realMod, sb.s.Subdir, "etc/ok"), []byte("ok\n"), 0o644))
		linkMod := sb.module("symmod")
		must(t, os.MkdirAll(filepath.Dir(linkMod), 0o755))
		must(t, os.Symlink(realMod, linkMod))

		if ok, err := sb.s.HasTree("symmod"); err != nil || !ok {
			t.Fatalf("HasTree(symmod) = %v, %v; want true, nil", ok, err)
		}
		must(t, sb.activate("symmod"))
		if got := sb.read("ok"); got != "ok\n" {
			t.Fatalf("symmod deployed = %q, want ok", got)
		}

		// Replacing an active module's tree root with a symlink fails Stale and Audit.
		tree := filepath.Join(realMod, sb.s.Subdir)
		must(t, os.RemoveAll(tree))
		must(t, os.Symlink(shared, tree))
		if _, err := sb.s.Stale("symmod"); err == nil || !strings.Contains(err.Error(), "is a symlink") {
			t.Fatalf("Stale(symmod) err = %v, want symlink error", err)
		}
		findings, _, err := sb.s.Audit("symmod", sb.stack)
		must(t, err)
		if joined := strings.Join(findings, "\n"); !strings.Contains(joined, "is a symlink") {
			t.Fatalf("Audit(symmod) findings = %v, want symlink finding", findings)
		}

		// Regular file as module directory (ENOTDIR) returns false, nil in HasTree.
		fileMod := sb.module("notadir")
		must(t, os.WriteFile(fileMod, []byte("x"), 0o644))
		if ok, err := sb.s.HasTree("notadir"); err != nil || ok {
			t.Fatalf("HasTree(notadir) = %v, %v; want false, nil", ok, err)
		}
	})
}

func TestAuditReportsVisibleModeDriftOnUnreadableCopy(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file mode bits")
	}
	sb := newSandbox(t, halves[1])
	sb.hostFile("app.conf", "original\n")
	sb.moduleFile("p", "app.conf", "from p\n")
	must(t, sb.activate("p"))

	// Make deployed copy 0000 in a searchable dir and remove its backup:
	// content hash is unreadable (note), but mode drift and missing backup are visible (findings).
	conf := filepath.Join(sb.host, "app.conf")
	must(t, os.Chmod(conf, 0o000))
	t.Cleanup(func() { _ = os.Chmod(conf, 0o644) })
	must(t, os.Remove(filepath.Join(sb.host, ".arcus/app.conf/orig")))

	findings, notes, err := sb.s.Audit("p", sb.stack)
	must(t, err)
	joined := strings.Join(findings, "\n")
	if !strings.Contains(joined, "mode/owner is 0000") {
		t.Errorf("Audit missed visible mode drift on 0000 copy:\nfindings=%v\nnotes=%v", findings, notes)
	}
	if !strings.Contains(joined, "recorded backup") || !strings.Contains(joined, "is missing") {
		t.Errorf("Audit missed missing backup on 0000 copy:\nfindings=%v", findings)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "cannot inspect without root") {
		t.Errorf("Audit notes = %v, want 1 root-only content note", notes)
	}
}

func TestPreviewRestackKeptModule(t *testing.T) {
	t.Run("dirWillClear handles returning layers, .arcus backups, foreign asides, and non-deactivating layers", func(t *testing.T) {
		sb := newSandbox(t, halves[0])
		sb.moduleFile("a", "foo/bar", "from a")
		sb.moduleFile("b", "foo/bar", "from b")
		must(t, sb.activate("a"))
		must(t, sb.activate("b")) // creates foo/.arcus/bar/a

		// Returning upper b still deploys foo/bar: preview of a replacing foo with a file must refuse.
		must(t, os.RemoveAll(filepath.Join(sb.module("a"), "home/etc/foo")))
		sb.moduleFile("a", "foo", "file a")
		freed := map[string]bool{}
		must(t, sb.s.Frees("a", nil, freed))
		must(t, sb.s.Frees("b", nil, freed))
		off := map[string]bool{"a": true, "b": true}
		restacked := map[string]bool{"a": true, "b": true}
		if _, err := sb.s.Preview("a", nil, sb.stack, freed, off, restacked); err == nil || !strings.Contains(err.Error(), "host has a directory") {
			t.Fatalf("returning upper layer should block dirWillClear, got: %v", err)
		}

		// Once b also drops foo/bar, foo/.arcus/bar/a departs and foo clears.
		must(t, os.RemoveAll(filepath.Join(sb.module("b"), "home/etc/foo")))
		if _, err := sb.s.Preview("a", nil, sb.stack, freed, off, restacked); err != nil {
			t.Fatalf("held dir with departing .arcus backup should clear: %v", err)
		}

		// Leftover foreign aside inside foo/.arcus/bar refuses.
		foreign := filepath.Join(sb.host, "foo/.arcus/bar/foreign")
		must(t, os.WriteFile(foreign, []byte("user"), 0o644))
		if _, err := sb.s.Preview("a", nil, sb.stack, freed, off, restacked); err == nil || !strings.Contains(err.Error(), "host has a directory") {
			t.Fatalf("leftover foreign aside should block dirWillClear, got: %v", err)
		}
		must(t, os.Remove(foreign))

		// Unmanaged file inside foo refuses.
		extra := filepath.Join(sb.host, "foo/keep")
		must(t, os.WriteFile(extra, []byte("mine"), 0o644))
		if _, err := sb.s.Preview("a", nil, sb.stack, freed, off, restacked); err == nil || !strings.Contains(err.Error(), "host has a directory") {
			t.Fatalf("unmanaged file inside held dir should refuse, got: %v", err)
		}
		must(t, os.Remove(extra))

		// A non-deactivating lower layer's CreatedDirs must not be treated as departingDirs.
		sbStay := newSandbox(t, halves[0])
		sbStay.moduleFile("stay", "held/sub/f", "from stay")
		must(t, sbStay.activate("stay"))
		must(t, os.Remove(filepath.Join(sbStay.host, "held/sub/f")))
		sbStay.moduleFile("top", "held", "file top")
		if _, err := sbStay.s.Preview("top", sbStay.stack, sbStay.stack, nil, nil, nil); err == nil || !strings.Contains(err.Error(), "host has a directory") {
			t.Fatalf("non-deactivating lower layer CreatedDirs should not clear, got: %v", err)
		}
	})

	t.Run("missing restored host and ancestor still refuse", func(t *testing.T) {
		// Missing host with a bottom-most departing backup (restoredHosts) blocks dirWillClear.
		sb := newSandbox(t, halves[0])
		sb.moduleFile("a", "foo/bar", "from a")
		must(t, sb.activate("a"))
		sb.hostFile("foo/origfile", "orig")
		sb.moduleFile("b", "foo/origfile", "from b")
		must(t, sb.activate("b"))
		must(t, os.Remove(filepath.Join(sb.host, "foo/origfile")))
		must(t, os.RemoveAll(filepath.Join(sb.module("a"), "home/etc/foo")))
		sb.moduleFile("a", "foo", "file a")
		freed := map[string]bool{}
		must(t, sb.s.Frees("a", nil, freed))
		must(t, sb.s.Frees("b", nil, freed))
		if _, err := sb.s.Preview("a", nil, sb.stack, freed, map[string]bool{"a": true, "b": true}, map[string]bool{"a": true}); err == nil || !strings.Contains(err.Error(), "host has a directory") {
			t.Fatalf("restored missing host should block dirWillClear, got: %v", err)
		}

		// Restored missing ancestor refuses even when currently absent on disk.
		sb2 := newSandbox(t, halves[0])
		sb2.hostFile("anc", "orig")
		sb2.moduleFile("a", "anc", "from a")
		must(t, sb2.activate("a"))
		must(t, os.Remove(filepath.Join(sb2.host, "anc")))
		sb2.moduleFile("b", "anc/sub", "from b")
		if _, err := sb2.s.Preview("b", nil, sb2.stack, nil, map[string]bool{"a": true}, nil); err == nil || !strings.Contains(err.Error(), "is not a directory") {
			t.Fatalf("restored missing ancestor err = %v, want not-a-directory", err)
		}
	})
}

// A snapshot previews a restack like the stacker it copies, and keeps to what
// it read first.
func TestSnapshot(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("shared", "original")
		sb.hostFile("real/f", "original")
		must(t, os.Symlink("real", filepath.Join(sb.host, "alias")))
		names := []string{"a", "b", "c"}
		for _, name := range names {
			sb.moduleFile(name, "shared", name)
			sb.moduleFile(name, "real/"+name, name)
			must(t, sb.activate(name))
		}
		sb.moduleFile("b", "real/f", "new in b")
		sb.moduleFile("c", "alias/f", "new in c") // refused: below a symlink

		snap := sb.s.Snapshot()
		restacked := map[string]bool{"a": true, "b": true, "c": true}
		for i, name := range names {
			preview := func(s *Stacker) string {
				freed, off := map[string]bool{}, map[string]bool{}
				for _, above := range names[i:] {
					off[above] = true
					must(t, s.Frees(above, nil, freed))
				}
				entries, err := s.Preview(name, names[:i], names, freed, off, restacked)
				return fmt.Sprintf("%+v, err = %v", entries, err)
			}
			if got, want := preview(snap), preview(sb.s); got != want {
				t.Errorf("%s: snapshot previews\n%s\nwant\n%s", name, got, want)
			}
		}

		alias := filepath.Join(sb.host, "alias")
		before := sb.s.resolved(alias) + sb.s.followSymlinks(alias)
		if got := snap.resolved(alias) + snap.followSymlinks(alias); got != before {
			t.Errorf("snapshot resolved %s, want %s", got, before)
		}
		must(t, os.Remove(alias))
		if got := snap.resolved(alias) + snap.followSymlinks(alias); got != before {
			t.Errorf("snapshot resolved a path twice: %s, first %s", got, before)
		}
		if sb.s.resolved(alias)+sb.s.followSymlinks(alias) == before {
			t.Error("only a snapshot may remember a path")
		}

		must(t, os.RemoveAll(sb.s.ledgerDir()))
		if l, err := snap.LoadLedger("a"); err != nil || l == nil {
			t.Errorf("snapshot read a ledger twice: %v, %v", l, err)
		}
		if l, err := sb.s.LoadLedger("a"); err != nil || l != nil {
			t.Errorf("only a snapshot may remember a ledger, got %v, %v", l, err)
		}
	})
}
