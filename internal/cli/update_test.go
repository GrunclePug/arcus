package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/grunclepug/arcus/internal/state"
)

// releaseServer serves a latest release tag with an arcus binary and its
// sha256sums.txt; sums overrides the checksum file when set.
func releaseServer(t *testing.T, tag, bin, sums string) *httptest.Server {
	t.Helper()
	if sums == "" {
		h := sha256.Sum256([]byte(bin))
		sums = hex.EncodeToString(h[:]) + "  arcus\n" + strings.Repeat("0", 64) + "  arcus-install\n"
	}
	mux := http.NewServeMux()
	var srv *httptest.Server
	mux.HandleFunc("GET /latest", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"tag_name": %q, "assets": [
			{"name": "arcus", "browser_download_url": "%s/arcus"},
			{"name": "sha256sums.txt", "browser_download_url": "%s/sums"}]}`, tag, srv.URL, srv.URL)
	})
	mux.HandleFunc("GET /arcus", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, bin) })
	mux.HandleFunc("GET /sums", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, sums) })
	srv = httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// updateEnv is an env whose running arcus is version at a writable path.
func updateEnv(t *testing.T, version string, srv *httptest.Server) *env {
	e := newEnv(t)
	t.Setenv("TMPDIR", t.TempDir())
	e.exe = filepath.Join(e.root, "usr/local/bin/arcus")
	must(t, os.MkdirAll(filepath.Dir(e.exe), 0o755))
	must(t, os.WriteFile(e.exe, []byte("old"), 0o755))
	e.version = version
	if srv != nil {
		e.releases = srv.URL + "/latest"
		e.updateClient = srv.Client()
	}
	return e
}

func TestUpdate(t *testing.T) {
	tests := []struct {
		name, version, tag, sums string
		args                     []string
		want                     string // the binary afterwards
		out, err                 string
	}{
		{name: "newer", version: "0.1.0", tag: "v0.2.0", args: []string{"-y"}, want: "new", out: "Updated to arcus 0.2.0."},
		{name: "minor beats patch", version: "0.1.9", tag: "v0.2.0", args: []string{"-y"}, want: "new", out: "Updated"},
		{name: "up to date", version: "0.2.0", tag: "v0.2.0", args: []string{"-y"}, want: "old", out: "arcus 0.2.0 is up to date."},
		{name: "ahead of the release", version: "0.3.0", tag: "v0.2.0", args: []string{"-y"}, want: "old", out: "up to date"},
		{name: "plan only", version: "0.1.0", tag: "v0.2.0", args: []string{"-n"}, want: "old", out: "from 0.1.0 to 0.2.0"},
		{name: "declined", version: "0.1.0", tag: "v0.2.0", want: "old", err: "aborted"},
		{name: "dev build", version: "dev", tag: "v0.2.0", args: []string{"-y"}, want: "old", err: "update it from its clone"},
		{name: "bad checksum", version: "0.1.0", tag: "v0.2.0", sums: strings.Repeat("a", 64) + "  arcus\n", args: []string{"-y"}, want: "old", err: "doesn't match"},
		{name: "no checksum", version: "0.1.0", tag: "v0.2.0", sums: "\n", args: []string{"-y"}, want: "old", err: "lists no arcus"},
		{name: "odd tag", version: "0.1.0", tag: "latest", args: []string{"-y"}, want: "old", err: "unexpected tag"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := updateEnv(t, tt.version, releaseServer(t, tt.tag, "new", tt.sums))
			e.out.Reset()
			err := e.app("n\n").run(append([]string{"update"}, tt.args...))
			switch {
			case tt.err == "" && err != nil:
				t.Fatalf("update: %v\n%s", err, e.out.String())
			case tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)):
				t.Fatalf("update: got %v, want %q", err, tt.err)
			}
			if !strings.Contains(e.out.String(), tt.out) {
				t.Errorf("output %q lacks %q", e.out.String(), tt.out)
			}
			if got := e.read("usr/local/bin/arcus"); got != tt.want {
				t.Errorf("binary = %q, want %q", got, tt.want)
			}
			if e.sudos != 0 {
				t.Errorf("sudo ran %d times for a writable directory", e.sudos)
			}
		})
	}
}

// A binary in a directory the user can't write goes through exec-system,
// which installs the file only while it has the verified hash.
func TestUpdateThroughSudo(t *testing.T) {
	e := updateEnv(t, "0.1.0", releaseServer(t, "v0.2.0", "new", ""))
	dir := filepath.Dir(e.exe)
	must(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { os.Chmod(dir, 0o755) })

	a := e.app("")
	var got []string
	a.sudo = func(args []string) error {
		got = args
		must(t, os.Chmod(dir, 0o755)) // root can write there
		return e.app("").sudo(args)
	}
	must(t, a.run([]string{"update", "-y"}))
	if len(got) != 7 || strings.Join(got[:5], " ") != "--proto 1 --op update --" {
		t.Fatalf("sudo args = %q", got)
	}
	if b := e.read("usr/local/bin/arcus"); b != "new" {
		t.Errorf("binary = %q, want new", b)
	}

	// The root side refuses a file whose content changed after the check.
	file := filepath.Join(t.TempDir(), "arcus")
	must(t, os.WriteFile(file, []byte("swapped"), 0o644))
	if err := e.app("").sudo(rootArgs("update", got[5], file)); err == nil || !strings.Contains(err.Error(), "changed after it was verified") {
		t.Errorf("exec-system update with a changed file: %v", err)
	}
	if b := e.read("usr/local/bin/arcus"); b != "new" {
		t.Errorf("binary = %q after a refused update", b)
	}
}

// On Arch, update leaves a binary that pacman owns alone, whatever its
// version, and mentions the AUR for one it doesn't. Elsewhere it never asks
// pacman, not even on a distribution arcus doesn't manage.
func TestUpdatePackaged(t *testing.T) {
	const aur = "also on the AUR"
	for _, tt := range []struct {
		name, id, version string
		owned             bool
		err, want         string // want: the binary afterwards
	}{
		{"packaged", "arch", "0.1.0", true, "belongs to the package arcus-bin", "old"},
		{"packaged dev build", "arch", "dev", true, "belongs to the package arcus-bin", "old"},
		{"standalone on Arch", "arch", "0.1.0", false, "", "new"},
		{"Debian", "debian", "0.1.0", true, "", "new"},
		{"unmanaged distribution", "fedora", "0.1.0", true, "", "new"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := updateEnv(t, tt.version, releaseServer(t, "v0.2.0", "new", ""))
			must(t, os.WriteFile(filepath.Join(e.root, "etc/os-release"), []byte("ID="+tt.id+"\n"), 0o644))
			if tt.owned {
				e.sys.SetOwners(e.exe + " arcus-bin")
			}
			err := e.run("update", "-y")
			switch {
			case tt.err == "" && err != nil:
				t.Fatalf("update: %v\n%s", err, e.out.String())
			case tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)):
				t.Fatalf("update: got %v, want %q", err, tt.err)
			}
			if got := e.read("usr/local/bin/arcus"); got != tt.want {
				t.Errorf("binary = %q, want %q", got, tt.want)
			}
			if got, want := strings.Contains(e.out.String(), aur), tt.id == "arch" && !tt.owned; got != want {
				t.Errorf("AUR note = %v, want %v:\n%s", got, want, e.out.String())
			}
			if tt.id != "arch" && len(e.sys.Log()) > 0 {
				t.Errorf("asked pacman on %s: %q", tt.id, e.sys.Log())
			}
		})
	}
}

// doctor notes a newer release and stays quiet when GitHub can't be reached.
func TestDoctorVersion(t *testing.T) {
	srv := releaseServer(t, "v0.2.0", "new", "")
	e := updateEnv(t, "0.1.0", srv)
	e.wlBase()
	must(t, e.run("on", "-y", "wl-base"))
	must(t, e.run("doctor"))
	if !strings.Contains(e.out.String(), "arcus 0.2.0 is out; this is 0.1.0") {
		t.Errorf("doctor output lacks the release note:\n%s", e.out.String())
	}
	if !strings.Contains(e.out.String(), "No problems found.") {
		t.Errorf("a newer release counted as a problem:\n%s", e.out.String())
	}

	srv.Close()
	must(t, e.run("doctor"))
	if strings.Contains(e.out.String(), "is out") {
		t.Errorf("doctor offline:\n%s", e.out.String())
	}
}

// On Arch, doctor flags every arcus that comes before the packaged one on
// PATH, and leaves a packaged one's upgrades to the AUR helper.
func TestDoctorPackage(t *testing.T) {
	const newer, unpackaged = "arcus 0.2.0 is out", "arcus belongs to no package"
	for _, tt := range []struct {
		name, id     string
		path         string // the PATH directories, below the root
		running      string
		want, wantNo []string
		problem      bool
	}{
		{name: "packaged", id: "arch", path: "usr/bin", running: "usr/bin",
			wantNo: []string{newer, unpackaged, "hides"}},
		{name: "standalone", id: "arch", path: "usr/local/bin", running: "usr/local/bin",
			want: []string{newer, unpackaged}, wantNo: []string{"hides"}},
		{name: "hidden", id: "arch", path: "opt:usr/local/bin:opt:usr/bin", running: "usr/local/bin", problem: true,
			want: []string{newer, "opt/arcus ROOT/usr/local/bin/arcus belongs to no package and hides ROOT/usr/bin/arcus, from the package arcus-bin", "→ sudo rm ROOT/opt/arcus ROOT/usr/local/bin/arcus"}},
		{name: "hidden, packaged one running", id: "arch", path: "usr/local/bin:usr/bin", running: "usr/bin", problem: true,
			want: []string{"→ sudo rm ROOT/usr/local/bin/arcus\n"}, wantNo: []string{newer}},
		{name: "packaged first", id: "arch", path: "usr/bin:usr/local/bin", running: "usr/bin",
			wantNo: []string{newer, unpackaged, "hides"}},
		{name: "link to the packaged one first", id: "arch", path: "links:usr/bin", running: "usr/bin",
			wantNo: []string{newer, unpackaged, "hides"}},
		{name: "Debian", id: "debian", path: "usr/local/bin:usr/bin", running: "usr/local/bin",
			want: []string{newer}, wantNo: []string{unpackaged, "hides"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := updateEnv(t, "0.1.0", releaseServer(t, "v0.2.0", "new", ""))
			e.module("a", "", nil)
			must(t, os.WriteFile(filepath.Join(e.root, "etc/os-release"), []byte("ID="+tt.id+"\n"), 0o644))
			for _, dir := range []string{"usr/bin", "opt", "links"} {
				must(t, os.MkdirAll(filepath.Join(e.root, dir), 0o755))
			}
			packaged := filepath.Join(e.root, "usr/bin/arcus")
			must(t, os.WriteFile(packaged, []byte("old"), 0o755))
			must(t, os.WriteFile(filepath.Join(e.root, "opt/arcus"), []byte("old"), 0o755))
			must(t, os.Symlink(packaged, filepath.Join(e.root, "links/arcus")))
			e.sys.SetOwners(packaged + " arcus-bin")
			must(t, e.run("on", "-y", "a"))

			// The fakes come first; the machine's own arcus, if any, last.
			dirs := strings.Split(tt.path, ":")
			for i, dir := range dirs {
				dirs[i] = filepath.Join(e.root, dir)
			}
			fakes, rest, _ := strings.Cut(os.Getenv("PATH"), ":")
			t.Setenv("PATH", strings.Join(append(append([]string{fakes}, dirs...), rest), ":"))
			e.exe = filepath.Join(e.root, tt.running, "arcus")

			if err := e.run("doctor"); (err != nil) != tt.problem {
				t.Fatalf("doctor = %v, want a problem: %v\n%s", err, tt.problem, e.out.String())
			}
			out := strings.ReplaceAll(e.out.String(), e.root, "ROOT")
			for _, want := range tt.want {
				if !strings.Contains(out, want) {
					t.Errorf("doctor lacks %q:\n%s", want, out)
				}
			}
			for _, no := range tt.wantNo {
				if strings.Contains(out, no) {
					t.Errorf("doctor says %q:\n%s", no, out)
				}
			}
			if tt.id != "arch" && strings.Contains(strings.Join(e.sys.Log(), "\n"), "pacman") {
				t.Errorf("asked pacman on %s: %q", tt.id, e.sys.Log())
			}
		})
	}
}

func TestUpdateHardening(t *testing.T) {
	t.Run("rejects redirect to non-HTTPS URL", func(t *testing.T) {
		plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "plain")
		}))
		defer plain.Close()

		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, plain.URL+"/arcus", http.StatusFound)
		}))
		defer tlsSrv.Close()

		e := updateEnv(t, "0.1.0", tlsSrv)
		if err := e.run("update", "-y"); err == nil || !strings.Contains(err.Error(), "non-HTTPS") {
			t.Fatalf("update across HTTPS->HTTP redirect = %v, want non-HTTPS refusal", err)
		}
	})

	t.Run("rejects non-HTTPS asset URL under HTTPS releases", func(t *testing.T) {
		plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "new")
		}))
		defer plain.Close()

		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"tag_name":"v0.2.0","assets":[
				{"name":"sha256sums.txt","browser_download_url":"%s/sums"},
				{"name":"arcus","browser_download_url":"%s/arcus"}]}`, plain.URL, plain.URL)
		}))
		defer tlsSrv.Close()

		e := updateEnv(t, "0.1.0", tlsSrv)
		if err := e.run("update", "-y"); err == nil || !strings.Contains(err.Error(), "non-HTTPS") {
			t.Fatalf("update with http asset URL = %v, want non-HTTPS refusal", err)
		}
	})

	t.Run("rejects response exceeding size limit", func(t *testing.T) {
		saved := maxUpdateBytes
		maxUpdateBytes = 4
		t.Cleanup(func() { maxUpdateBytes = saved })

		e := updateEnv(t, "0.1.0", releaseServer(t, "v0.2.0", "12345", ""))
		if err := e.run("update", "-y"); err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("oversized update = %v, want size limit error", err)
		}
	})

	t.Run("installUpdate checks hash, symlink, size, and system lock", func(t *testing.T) {
		e := updateEnv(t, "0.1.0", nil)
		file := filepath.Join(t.TempDir(), "arcus")
		must(t, os.WriteFile(file, []byte("newbin"), 0o600))
		sum := sha256.Sum256([]byte("newbin"))
		goodHash := hex.EncodeToString(sum[:])

		// Invalid hash rejected.
		if err := e.app("").sudo(rootArgs("update", "not-a-hash", file)); err == nil {
			t.Fatal("expected invalid hash to be refused")
		}

		// Symlinked file rejected via O_NOFOLLOW.
		link := filepath.Join(t.TempDir(), "link")
		must(t, os.Symlink(file, link))
		if err := e.app("").sudo(rootArgs("update", goodHash, link)); err == nil {
			t.Fatal("expected symlinked update file to be refused")
		}

		// Oversized staged file rejected.
		saved := maxUpdateBytes
		maxUpdateBytes = 3
		err := e.app("").sudo(rootArgs("update", goodHash, file))
		maxUpdateBytes = saved
		if err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("oversized staged file = %v, want size limit error", err)
		}

		// Held exclusive system lock blocks installUpdate.
		stateDir := filepath.Join(e.root, "var/lib/arcus")
		must(t, os.MkdirAll(stateDir, 0o755))
		lock, err := state.AcquireLock(filepath.Join(stateDir, ".lock"), true)
		must(t, err)
		defer lock.Close()
		if err := e.app("").sudo(rootArgs("update", goodHash, file)); err == nil || !strings.Contains(err.Error(), "another arcus process") {
			t.Fatalf("installUpdate under held lock = %v, want lock error", err)
		}
	})
}
