package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/grunclepug/arcus/internal/state"
	"github.com/grunclepug/arcus/internal/system"
	"github.com/grunclepug/rig/atomicfile"
	"github.com/grunclepug/rig/selfupdate"
)

// Releases is where arcus looks up its latest release.
const Releases = "https://api.github.com/repos/grunclepug/arcus/releases/latest"

var maxUpdateBytes = selfupdate.DefaultMaxBytes

func (a *app) updater() (*selfupdate.Updater, error) {
	return selfupdate.New(selfupdate.Config{
		ReleaseURL: a.releases, AssetName: "arcus", ChecksumsName: "sha256sums.txt",
		UserAgent: "arcus/" + a.version, MaxBytes: maxUpdateBytes, HTTPClient: a.updateClient,
	})
}

// cmdUpdate replaces the running binary with the latest release, verified
// against the release's sha256sums.txt. A build from a clone is updated
// from the clone instead; update only knows releases. One that pacman owns
// is left to the AUR helper: replacing it would overwrite a packaged file.
func (a *app) cmdUpdate(args []string) error {
	var o opts
	fs := a.flags("update", &o, true, false)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return errors.New("update takes no arguments")
	}
	exe, err := a.binaryPath()
	if err != nil {
		return err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return err
	}
	// Any other distribution, even one arcus doesn't manage, has no AUR.
	packages, err := system.DetectPackages(a.root)
	arch := err == nil && packages.Name() == state.Pacman
	if arch {
		pkg, err := system.Owner(exe)
		if err != nil {
			return err
		}
		if pkg != "" {
			return fmt.Errorf("%s belongs to the package %s; upgrade it with your AUR helper", exe, pkg)
		}
	}
	if _, ok := selfupdate.ParseVersion(a.version); !ok {
		return fmt.Errorf("this arcus is version %q, not a release; update it from its clone", a.version)
	}
	if arch {
		fmt.Fprintln(a.stdout, "arcus is also on the AUR, as arcus-bin: installed from there, your AUR helper upgrades it.")
	}
	ctx, cancel := context.WithTimeout(a.ctx, 2*time.Minute)
	defer cancel()
	updater, err := a.updater()
	if err != nil {
		return err
	}
	check, err := updater.Check(ctx, a.version)
	if err != nil {
		return err
	}
	if !check.UpdateAvailable {
		fmt.Fprintf(a.stdout, "arcus %s is up to date.\n", a.version)
		return nil
	}
	fmt.Fprintf(a.stdout, "Update %s from %s to %s.\n", exe, a.version, check.Latest)
	if o.dry {
		return nil
	}
	if !o.yes && !a.confirm("Proceed?") {
		return errors.New("aborted")
	}

	bin, want, err := updater.Download(ctx, check.Release)
	if errors.Is(err, selfupdate.ErrChecksumMismatch) {
		return fmt.Errorf("the downloaded arcus doesn't match sha256sums.txt of %s; nothing was changed", check.Tag)
	}
	if err != nil {
		return err
	}

	if syscall.Access(filepath.Dir(exe), accessW) == nil {
		if err := atomicfile.Write(exe, bin, 0o755); err != nil {
			return err
		}
	} else {
		dir, err := os.MkdirTemp("", "arcus-update-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		file := filepath.Join(dir, "arcus")
		if err := os.WriteFile(file, bin, 0o600); err != nil {
			return err
		}
		if err := a.sudo(rootArgs("update", want, file)); err != nil {
			return err
		}
	}
	fmt.Fprintf(a.stdout, "Updated to arcus %s.\n", check.Latest)
	return nil
}

const accessW = 0x2 // access(2) W_OK

func isHexLen(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// installUpdate opens the staged binary without following symlinks and checks
// its ownership and digest under the system lock before replacing arcus.
func (a *app) installUpdate(hash, file string) error {
	stateDir := filepath.Join(a.root, "var", "lib", "arcus")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return fmt.Errorf("creating %s: %w", stateDir, err)
	}
	lock, err := state.AcquireLock(filepath.Join(stateDir, ".lock"), true)
	if err != nil {
		return err
	}
	defer lock.Close()

	f, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s: not a regular file", file)
	}
	if a.euid == 0 && a.sudoUID > 0 {
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(stat.Uid) != a.sudoUID {
			return fmt.Errorf("%s: not owned by invoking user (uid %d)", file, a.sudoUID)
		}
	}
	bin, err := io.ReadAll(io.LimitReader(f, maxUpdateBytes+1))
	if err != nil {
		return err
	}
	if int64(len(bin)) > maxUpdateBytes {
		return fmt.Errorf("%s: exceeds %d bytes", file, maxUpdateBytes)
	}
	if err := selfupdate.VerifySHA256(bin, hash); err != nil {
		return errors.New("the downloaded arcus changed after it was verified; nothing was changed")
	}
	exe, err := a.exe()
	if err != nil {
		return err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return err
	}
	uid, gid := -1, -1
	if os.Geteuid() == 0 {
		uid, gid = 0, 0
	}
	return atomicfile.WriteOwned(exe, bin, 0o755, uid, gid)
}

// doctorVersion notes a newer release. It says nothing when GitHub can't be
// reached, arcus isn't a release build or a pacman package brought it.
func (a *app) doctorVersion(r *report) {
	if a.releases == "" {
		return
	}
	if _, ok := selfupdate.ParseVersion(a.version); !ok {
		return
	}
	if a.packages.Name() == state.Pacman {
		exe, err := a.binaryPath()
		if err != nil {
			return
		}
		if pkg, err := packageOf(exe); err != nil || pkg != "" {
			return
		}
	}
	ctx, cancel := context.WithTimeout(a.ctx, 3*time.Second)
	defer cancel()
	updater, err := a.updater()
	if err != nil {
		return
	}
	check, err := updater.Check(ctx, a.version)
	if err != nil || !check.UpdateAvailable {
		return
	}
	fmt.Fprintln(r.w, "Version:")
	fmt.Fprintf(r.w, "  · arcus %s is out; this is %s\n", check.Latest, a.version)
	fmt.Fprintln(r.w, "    → 'arcus update', or in a clone: git pull && make build && sudo make install")
}
