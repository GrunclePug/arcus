package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/grunclepug/arcus/internal/plan"
	"github.com/grunclepug/arcus/internal/state"
	"github.com/grunclepug/arcus/internal/system"
	"github.com/grunclepug/rig/selfupdate"
)

func TestStatusJSONOfflineAndBusy(t *testing.T) {
	e := newEnv(t)
	e.version = "0.20.0-test"
	e.exe = "/usr/local/bin/arcus"
	e.history = true

	// Point releases at a server that fails the test if contacted: status must stay offline.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("status -json must not hit releases URL (%s)", r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	e.releases = srv.URL

	// Initialize a tracked git repository at ~/.config/arcus.
	cfgDir := filepath.Join(e.home, ".config", "arcus")
	must(t, os.MkdirAll(cfgDir, 0o755))
	e.module("base", "description = \"Base\"\ncategory = \"system\"\n", map[string]string{
		"home/.baserc": "v1\n",
	})
	gitRun := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = cfgDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	gitRun("init", "-q", "-b", "master")
	gitRun("add", ".")
	gitRun("commit", "-q", "-m", "initial")

	must(t, e.run("on", "-y", "base"))

	// Status with -probe-sudo on standard /usr/local/bin/arcus exe path.
	must(t, e.run("status", "-json", "-probe-sudo"))
	var st statusJSON
	if err := json.Unmarshal(e.out.Bytes(), &st); err != nil {
		t.Fatalf("unmarshal status JSON: %v\nraw: %s", err, e.out.String())
	}
	if st.SchemaVersion != 1 || st.Busy {
		t.Fatalf("unexpected header: %+v", st)
	}
	if !st.SudoProbed || !st.SudoReady {
		t.Fatalf("expected sudo_probed=true sudo_ready=true, got probed=%v ready=%v", st.SudoProbed, st.SudoReady)
	}
	if !st.Dot.Tracked || st.Dot.Dirty || len(st.Dot.Commit) != 40 || st.Dot.Branch != "master" {
		t.Fatalf("unexpected dot status: %+v", st.Dot)
	}
	if !st.HostFile.Exists || !slices.Equal(st.HostFile.Modules, []string{"base"}) {
		t.Fatalf("unexpected host_file: %+v", st.HostFile)
	}
	if len(st.History) == 0 || st.History[0].ArcusVersion != "0.20.0-test" {
		t.Fatalf("expected history entry with arcus version, got %+v", st.History)
	}

	// So does a packaged arcus.
	e.exe = "/usr/bin/arcus"
	must(t, e.run("status", "-json", "-probe-sudo"))
	st = statusJSON{}
	must(t, json.Unmarshal(e.out.Bytes(), &st))
	if !st.SudoProbed || !st.SudoReady {
		t.Fatalf("expected sudo_ready=true for a packaged arcus, got %+v", st)
	}

	// Non-standard exe path must report sudo_ready=false even if probe would succeed.
	e.exe = "/tmp/other-arcus"
	must(t, e.run("status", "-json", "-probe-sudo"))
	st = statusJSON{}
	must(t, json.Unmarshal(e.out.Bytes(), &st))
	if !st.SudoProbed || st.SudoReady {
		t.Fatalf("expected sudo_ready=false for non-standard exe, got %+v", st)
	}

	// While an exclusive user lock is held, status -json exits 0 with busy=true.
	lockPath := filepath.Join(e.home, ".local", "state", "arcus", ".lock")
	lock, err := state.AcquireLock(lockPath, true)
	must(t, err)
	defer lock.Close()

	must(t, e.run("status", "-json"))
	st = statusJSON{}
	must(t, json.Unmarshal(e.out.Bytes(), &st))
	if !st.Busy {
		t.Fatalf("expected busy=true while exclusive lock is held, got %+v", st)
	}
}

func TestDryRunJSONPlanHashAndDriftGuards(t *testing.T) {
	e := newEnv(t)
	e.module("app", "description = \"App\"\n", map[string]string{
		"home/.apprc": "hello\n",
	})
	// Add a symlink inside home/ to verify non-following Lstat hashing.
	modHome := filepath.Join(e.home, ".config", "arcus", "modules", "app", "home")
	must(t, os.Symlink("target-a", filepath.Join(modHome, ".applink")))

	// -json without -n must fail.
	if err := e.run("on", "-json", "app"); err == nil {
		t.Fatal("expected error for -json without -n")
	}
	// -non-interactive without -plan-hash must fail.
	if err := e.run("on", "-non-interactive", "app"); err == nil {
		t.Fatal("expected error for -non-interactive without -plan-hash")
	}

	// Preview on -n -json.
	must(t, e.run("on", "-n", "-json", "app"))
	var prev previewJSON
	must(t, json.Unmarshal(e.out.Bytes(), &prev))
	if prev.Action != "on" || prev.Target != "app" || !selfupdate.IsSHA256Hex(prev.PlanHash) {
		t.Fatalf("unexpected preview: %+v", prev)
	}

	// Mutating a home file must invalidate the plan hash.
	must(t, os.WriteFile(filepath.Join(modHome, ".apprc"), []byte("changed\n"), 0o644))
	if err := e.run("on", "-non-interactive", "-plan-hash", prev.PlanHash, "app"); err == nil || !strings.Contains(err.Error(), "plan hash mismatch") {
		t.Fatalf("expected plan hash mismatch after home file edit, got %v", err)
	}

	// Re-preview after edit, then mutate only the symlink target inside home/.
	must(t, e.run("on", "-n", "-json", "app"))
	must(t, json.Unmarshal(e.out.Bytes(), &prev))
	must(t, os.Remove(filepath.Join(modHome, ".applink")))
	must(t, os.Symlink("target-b", filepath.Join(modHome, ".applink")))
	if err := e.run("on", "-non-interactive", "-plan-hash", prev.PlanHash, "app"); err == nil || !strings.Contains(err.Error(), "plan hash mismatch") {
		t.Fatalf("expected plan hash mismatch after home symlink target edit, got %v", err)
	}

	// Re-preview and apply with matching hash.
	must(t, e.run("on", "-n", "-json", "app"))
	must(t, json.Unmarshal(e.out.Bytes(), &prev))
	must(t, e.run("on", "-non-interactive", "-plan-hash", prev.PlanHash, "app"))

	// AppImage SHA-256 change must invalidate plan hash too.
	sha1 := strings.Repeat("a", 64)
	sha2 := strings.Repeat("b", 64)
	e.module("img", "[appimages.tool]\nurl = \"https://example.org/tool.AppImage\"\nsha256 = \""+sha1+"\"\n", nil)
	must(t, e.run("on", "-n", "-json", "img"))
	var imgPrev previewJSON
	must(t, json.Unmarshal(e.out.Bytes(), &imgPrev))
	e.module("img", "[appimages.tool]\nurl = \"https://example.org/tool.AppImage\"\nsha256 = \""+sha2+"\"\n", nil)
	if err := e.run("on", "-n", "-json", "img"); err != nil {
		t.Fatal(err)
	}
	var imgPrev2 previewJSON
	must(t, json.Unmarshal(e.out.Bytes(), &imgPrev2))
	if imgPrev.PlanHash == imgPrev2.PlanHash {
		t.Fatal("expected AppImage sha256 change to change PlanHash")
	}
}

func TestDiffJSONSecretAndBinarySafety(t *testing.T) {
	e := newEnv(t)
	e.module("cfg", "", map[string]string{
		"system/etc/public.conf": "line1\n",
		"system/etc/secret.conf": "topsecret1\n",
		"system/etc/binary.dat":  "abc\x00def",
	})
	modDir := filepath.Join(e.home, ".config", "arcus", "modules", "cfg")
	must(t, os.Chmod(filepath.Join(modDir, "system/etc/secret.conf"), 0o600))
	must(t, e.run("on", "-y", "cfg"))
	must(t, os.Chmod(filepath.Join(e.root, "etc/secret.conf"), 0o600))

	// Modify all three source files to trigger Restack diffs.
	must(t, os.WriteFile(filepath.Join(modDir, "system/etc/public.conf"), []byte("line1\nline2\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(modDir, "system/etc/secret.conf"), []byte("topsecret2\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(modDir, "system/etc/binary.dat"), []byte("xyz\x00123"), 0o644))

	must(t, e.run("apply", "-n", "-json"))
	var prev previewJSON
	must(t, json.Unmarshal(e.out.Bytes(), &prev))

	byBase := map[string]DiffEntry{}
	for _, d := range prev.Diffs {
		byBase[filepath.Base(d.Path)] = d
	}
	if d := byBase["public.conf"]; d.Status != "diff" || !strings.Contains(d.Diff, "+ line2") {
		t.Fatalf("expected diff for public.conf, got %+v", d)
	}
	if d := byBase["secret.conf"]; d.Status != "omitted_private" || d.Diff != "" {
		t.Fatalf("expected omitted_private with empty diff for secret.conf, got %+v", d)
	}
	if d := byBase["binary.dat"]; d.Status != "omitted_binary" || d.Diff != "" {
		t.Fatalf("expected omitted_binary with empty diff for binary.dat, got %+v", d)
	}
}

func TestNonInteractiveRefusesAURAndOwnBuildsWithoutExecutingPKGBUILD(t *testing.T) {
	e := newEnv(t)

	// AUR module: preview flags requires_interactive and non-interactive refuses before begin().
	e.module("aurmod", "[packages]\naur = [\"yay-pkg\"]\n", map[string]string{
		"home/.aurrc": "x\n",
	})
	must(t, e.run("on", "-n", "-json", "aurmod"))
	var prev previewJSON
	must(t, json.Unmarshal(e.out.Bytes(), &prev))
	if !prev.RequiresInteractive || len(prev.InteractiveReasons) == 0 {
		t.Fatalf("expected requires_interactive=true for AUR module, got %+v", prev)
	}
	if err := e.run("on", "-non-interactive", "-plan-hash", prev.PlanHash, "aurmod"); err == nil || !strings.Contains(err.Error(), "interactive terminal") {
		t.Fatalf("expected interactive refusal for AUR module, got %v", err)
	}
	if _, err := os.Lstat(filepath.Join(e.home, ".aurrc")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("user files must not be deployed when -non-interactive refuses AUR plan")
	}

	// Own-build module with a poisoned PKGBUILD that would write a marker if sourced.
	// Dry-run -n -json must never source the PKGBUILD, while non-interactive apply
	// no longer classifies own-builds as interactive-only.
	marker := filepath.Join(t.TempDir(), "pwned")
	e.module("localmod", "[packages]\nlocal = [\"customtool\"]\n", map[string]string{
		"pkg/customtool/PKGBUILD": "touch " + marker + "\npkgname=customtool\npkgver=1\npkgrel=1\narch=(any)\n",
	})
	must(t, e.run("on", "-n", "-json", "localmod"))
	prev = previewJSON{}
	must(t, json.Unmarshal(e.out.Bytes(), &prev))
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("makepkg --printsrcinfo executed PKGBUILD during dry-run -json")
	}
	if prev.RequiresInteractive {
		t.Fatalf("expected requires_interactive=false for own-build module, got %+v", prev)
	}
	if len(prev.ReviewReasons) != 0 {
		t.Fatalf("expected routine own-build to have no review_reasons, got %+v", prev.ReviewReasons)
	}
}

func TestExecSystemMixedFlagsAndRootPreflight(t *testing.T) {
	e := newEnv(t)

	runRoot := func(args ...string) error {
		a := &app{
			ctx: e.ctx, stdin: strings.NewReader(""), stdout: &e.out, stderr: &e.out,
			root: e.root, euid: 0,
			getenv: func(k string) string {
				if k == "SUDO_USER" {
					return "u"
				}
				return ""
			},
			hostname: func() (string, error) { return "testhost", nil },
		}
		return a.run(append([]string{"exec-system"}, args...))
	}

	for _, bad := range [][]string{
		{"-stage", "2", "-probe"},
		{"--op", "stage", "--proto", "1", "--", "2", "probe"},
		{"--proto", "2", "--op", "stage", "--", "2", "probe"},
		{"--proto", "1", "--op", "stage", "2", "probe"},
		{"--proto", "1", "--op", "stage", "--", "2", "probe", "--op", "update"},
		rootArgs("stage", "1", "probe"),
		rootArgs("stage", "2", "probe", "update"),
		rootArgs("stage", "2", "update"),
		rootArgs("doctor", e.home),
	} {
		if err := runRoot(bad...); err == nil {
			t.Errorf("expected exec-system %v to fail", bad)
		}
	}
	if err := runRoot("--proto", "1", "--op", "stage", "--", "2", "probe"); err != nil {
		t.Fatalf("expected root-stage probe to succeed, got %v", err)
	}

	// Failing root preflight must abort before any user-half changes.
	e.module("combo", "", map[string]string{
		"home/.comborc":        "u\n",
		"system/etc/combo.cfg": "s\n",
	})
	must(t, e.run("on", "-n", "-json", "combo"))
	var prev previewJSON
	must(t, json.Unmarshal(e.out.Bytes(), &prev))

	a := e.app("")
	a.sudoProbe = func(stage plan.Stage) error {
		return errors.New("password required")
	}
	if err := a.run([]string{"on", "-non-interactive", "-plan-hash", prev.PlanHash, "combo"}); err == nil || !strings.Contains(err.Error(), "root preflight failed") {
		t.Fatalf("expected root preflight failure, got %v", err)
	}
	if _, err := os.Lstat(filepath.Join(e.home, ".comborc")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("user half was mutated despite failed root preflight")
	}
}

type failingWriter struct {
	calls int
}

func (f *failingWriter) Write(p []byte) (int, error) {
	f.calls++
	return 0, syscall.EPIPE
}

func TestDrainWriterToleratesEPIPE(t *testing.T) {
	fw := &failingWriter{}
	dw := system.NewDrainWriter(fw)
	for range 5 {
		n, err := dw.Write([]byte("hello\n"))
		if err != nil || n != 6 {
			t.Fatalf("DrainWriter returned (%d, %v), want (6, nil)", n, err)
		}
	}
	if fw.calls != 1 {
		t.Fatalf("expected underlying writer to be called once before latching broken, got %d", fw.calls)
	}
}

func TestDrainWriterForwardsHealthyOutput(t *testing.T) {
	var buf bytes.Buffer
	dw := system.NewDrainWriter(&buf)
	if _, err := dw.Write([]byte("ok")); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "ok" {
		t.Fatalf("got %q, want ok", buf.String())
	}
}

func TestHashHomeTreeIncludesPycacheFileAndSymlink(t *testing.T) {
	dir := t.TempDir()
	// A __pycache__ directory is ignored (matching internal/layer.walkTree).
	cacheDir := filepath.Join(dir, "__pycache__")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheDir, "a.pyc"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	h1, err := hashHomeTree(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheDir, "a.pyc"), []byte("2"), 0o644); err != nil {
		t.Fatal(err)
	}
	h2, err := hashHomeTree(dir)
	if err != nil {
		t.Fatal(err)
	}
	if h1 != h2 {
		t.Fatal("expected __pycache__ directory contents to be ignored")
	}

	// A regular file named __pycache__ IS deployed by layer.walkTree and MUST affect the hash!
	sub1 := filepath.Join(dir, "subfile")
	if err := os.MkdirAll(sub1, 0o755); err != nil {
		t.Fatal(err)
	}
	fPath := filepath.Join(sub1, "__pycache__")
	if err := os.WriteFile(fPath, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	hf1, err := hashHomeTree(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fPath, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	hf2, err := hashHomeTree(dir)
	if err != nil {
		t.Fatal(err)
	}
	if hf1 == hf2 {
		t.Fatal("expected regular file named __pycache__ to change hashHomeTree digest")
	}

	// A symlink named __pycache__ IS deployed by layer.walkTree and MUST affect the hash!
	sub2 := filepath.Join(dir, "sublink")
	if err := os.MkdirAll(sub2, 0o755); err != nil {
		t.Fatal(err)
	}
	lPath := filepath.Join(sub2, "__pycache__")
	if err := os.Symlink("/target/a", lPath); err != nil {
		t.Fatal(err)
	}
	hl1, err := hashHomeTree(dir)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(lPath)
	if err := os.Symlink("/target/b", lPath); err != nil {
		t.Fatal(err)
	}
	hl2, err := hashHomeTree(dir)
	if err != nil {
		t.Fatal(err)
	}
	if hl1 == hl2 {
		t.Fatal("expected symlink named __pycache__ to change hashHomeTree digest")
	}
}

func TestJSONDiffShadowedLowerLayerRestack(t *testing.T) {
	e := newEnv(t)
	e.module("lower", "description = \"Lower\"\n", map[string]string{
		"system/etc/layered.conf": "lower-v1\n",
	})
	e.module("upper", "description = \"Upper\"\n", map[string]string{
		"system/etc/layered.conf": "upper-v1\n",
	})
	must(t, e.run("on", "-y", "lower"))
	must(t, e.run("on", "-y", "upper"))

	lowerSrc := filepath.Join(e.home, ".config", "arcus", "modules", "lower", "system", "etc", "layered.conf")
	hostPath := filepath.Join(e.root, "etc", "layered.conf")

	// Modify only the shadowed lower layer; upper layer remains unchanged on disk.
	must(t, os.WriteFile(lowerSrc, []byte("lower-v2\n"), 0o644))
	must(t, e.run("apply", "-n", "-json"))
	var prev previewJSON
	must(t, json.Unmarshal(e.out.Bytes(), &prev))
	var found *DiffEntry
	for i := range prev.Diffs {
		if prev.Diffs[i].Path == hostPath {
			found = &prev.Diffs[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("expected diff entry for %s in %+v", hostPath, prev.Diffs)
	}
	if found.Status != "unavailable" || found.Diff != "" {
		t.Fatalf("shadowed lower-layer restack: got %+v, want status=unavailable with empty diff", *found)
	}

	// If the shadowed lower source is private (0600), report omitted_private instead of unavailable.
	must(t, os.Chmod(lowerSrc, 0o600))
	must(t, e.run("apply", "-n", "-json"))
	prev = previewJSON{}
	must(t, json.Unmarshal(e.out.Bytes(), &prev))
	found = nil
	for i := range prev.Diffs {
		if prev.Diffs[i].Path == hostPath {
			found = &prev.Diffs[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("expected diff entry for private lower layer %s in %+v", hostPath, prev.Diffs)
	}
	if found.Status != "omitted_private" || found.Diff != "" {
		t.Fatalf("private shadowed lower-layer restack: got %+v, want status=omitted_private", *found)
	}
}

func TestSafeDotRevApplyAllowsRoutineAndRefusesSensitiveOrDirty(t *testing.T) {
	e := newEnv(t)
	e.history = true
	repo := t.TempDir()
	cfgDir := filepath.Join(repo, "config", "arcus")
	must(t, os.MkdirAll(filepath.Join(cfgDir, "modules", "app", "home"), 0o755))
	must(t, os.WriteFile(filepath.Join(cfgDir, "modules", "app", "module.toml"), []byte("description = \"App\"\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(cfgDir, "modules", "app", "home", ".apprc"), []byte("v1\n"), 0o644))

	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
			"GIT_CONFIG_NOSYSTEM=1",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-q")
	runGit("add", ".")
	runGit("commit", "-q", "-m", "init")
	sha1 := runGit("rev-parse", "HEAD")

	// Point ~/.config/arcus to git-tracked dot checkout.
	arcusCfgLink := filepath.Join(e.home, ".config", "arcus")
	must(t, os.RemoveAll(arcusCfgLink))
	must(t, os.Symlink(cfgDir, arcusCfgLink))

	must(t, e.run("on", "-y", "app"))

	// Commit a routine managed-file + own-build update -> -safe-dot-rev applies cleanly without --syncdeps.
	must(t, os.MkdirAll(filepath.Join(cfgDir, "modules", "app", "pkg", "mytool"), 0o755))
	must(t, os.WriteFile(filepath.Join(cfgDir, "modules", "app", "module.toml"), []byte("description = \"App\"\n[packages]\nlocal = [\"mytool\"]\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(cfgDir, "modules", "app", "pkg", "mytool", "PKGBUILD"), []byte("pkgname=mytool\npkgver=1\npkgrel=1\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(cfgDir, "modules", "app", "home", ".apprc2"), []byte("v2\n"), 0o644))
	runGit("add", ".")
	runGit("commit", "-q", "-m", "v2")
	sha2 := runGit("rev-parse", "HEAD")

	// Wrong SHA must fail.
	if err := e.run("apply", "-non-interactive", "-safe-dot-rev", sha1); err == nil || !strings.Contains(err.Error(), "commit mismatch") {
		t.Fatalf("expected commit mismatch error, got %v", err)
	}
	// Clean matching SHA applies routine file + own-build cleanly without --syncdeps.
	must(t, e.run("apply", "-non-interactive", "-safe-dot-rev", sha2))
	got, err := os.ReadFile(filepath.Join(e.home, ".apprc2"))
	must(t, err)
	if string(got) != "v2\n" {
		t.Fatalf(".apprc2 = %q, want v2", got)
	}
	contains(t, e.sys.Packages(), "mytool")
	var sawMakepkg bool
	for _, entry := range e.sys.Log() {
		if strings.HasPrefix(entry, "makepkg ") && !strings.Contains(entry, "--printsrcinfo") {
			sawMakepkg = true
			if strings.Contains(entry, "--syncdeps") {
				t.Fatalf("non-interactive makepkg must not pass --syncdeps: %s", entry)
			}
		}
	}
	if !sawMakepkg {
		t.Fatalf("expected non-interactive makepkg invocation in log: %v", e.sys.Log())
	}

	// Dirty tracked file must refuse safe-dot-rev.
	must(t, os.WriteFile(filepath.Join(cfgDir, "modules", "app", "home", ".apprc"), []byte("dirty\n"), 0o644))
	if err := e.run("apply", "-non-interactive", "-safe-dot-rev", sha2); err == nil || !strings.Contains(err.Error(), "uncommitted changes") {
		t.Fatalf("expected dirty refusal, got %v", err)
	}
	runGit("checkout", "--", ".")

	// Sensitive path (/.ssh/authorized_keys) must refuse all-or-nothing with needs review + plan_hash.
	must(t, os.MkdirAll(filepath.Join(cfgDir, "modules", "app", "home", ".ssh"), 0o755))
	must(t, os.WriteFile(filepath.Join(cfgDir, "modules", "app", "home", ".ssh", "authorized_keys"), []byte("ssh-ed25519 AAAA\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(cfgDir, "modules", "app", "home", ".apprc3"), []byte("v3\n"), 0o644))
	runGit("add", ".")
	runGit("commit", "-q", "-m", "sensitive")
	sha3 := runGit("rev-parse", "HEAD")

	err = e.run("apply", "-non-interactive", "-safe-dot-rev", sha3)
	if err == nil || !strings.Contains(err.Error(), "needs review") || !strings.Contains(err.Error(), "plan_hash=") || !strings.Contains(err.Error(), "sensitive path") {
		t.Fatalf("expected sensitive path needs review refusal, got %v", err)
	}
	// All-or-nothing: neither authorized_keys nor .apprc3 may be deployed.
	if _, statErr := os.Lstat(filepath.Join(e.home, ".ssh", "authorized_keys")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("authorized_keys must not be deployed when safe-dot-rev refuses")
	}
	if _, statErr := os.Lstat(filepath.Join(e.home, ".apprc3")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("all-or-nothing violated: .apprc3 was deployed despite sensitive path refusal")
	}
}
