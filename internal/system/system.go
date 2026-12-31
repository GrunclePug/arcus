// Package system runs the tools arcus changes the system with: pacman, the
// AUR helper and makepkg on Arch, apt-get, apt-mark, apt-cache, apt-config
// and dpkg on Debian and Ubuntu, plus systemctl and gpasswd. Names passed in
// are validated by the module loader and never start with "-", so they can't
// be read as options.
package system

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// Runner runs commands with the terminal attached, so password, provider
// and confirmation prompts work. Commands are deliberately not tied to a
// context: a child shares arcus's process group and gets a terminal Ctrl-C
// itself, and arcus waits for it rather than killing a package transaction
// halfway.
type Runner struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	// NoConfirm passes --noconfirm to pacman and the AUR helper (arcus -y).
	NoConfirm bool
	// NonInteractive enables unattended subprocess behavior: closed stdin,
	// EPIPE-tolerant output draining, and non-interactive dpkg/ucf conffile defaults.
	NonInteractive bool
	// waitDelay overrides the default WaitDelay in NonInteractive mode (for tests).
	waitDelay time.Duration
}

// DrainWriter wraps an io.Writer so exec.Command creates an intermediate pipe
// that Go keeps draining even if the underlying writer fails with EPIPE (for
// example when an SSH channel closes mid-transaction).
type DrainWriter struct {
	w      io.Writer
	broken bool
}

// NewDrainWriter returns a non-*os.File io.Writer that forwards to w until the
// first write error and silently discards subsequent writes.
func NewDrainWriter(w io.Writer) *DrainWriter {
	return &DrainWriter{w: w}
}

func (d *DrainWriter) Write(p []byte) (int, error) {
	if d.broken || d.w == nil {
		return len(p), nil
	}
	if _, err := d.w.Write(p); err != nil {
		d.broken = true
	}
	return len(p), nil
}

func (r *Runner) run(name string, args ...string) error {
	return r.runIn("", nil, name, args...)
}

// runIn runs a command in dir with extra environment variables.
func (r *Runner) runIn(dir string, env []string, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	if r.NonInteractive {
		cmd.Stdin = nil
		cmd.Stdout = NewDrainWriter(r.Stdout)
		cmd.Stderr = NewDrainWriter(r.Stderr)
		cmd.WaitDelay = r.waitDelay
		if cmd.WaitDelay == 0 {
			cmd.WaitDelay = 5 * time.Second
		}
	} else {
		cmd.Stdin, cmd.Stdout, cmd.Stderr = r.Stdin, r.Stdout, r.Stderr
	}
	if err := cmd.Run(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return nil
}

func rejectOptionNames(kind string, names []string) error {
	for _, n := range names {
		if n == "" || strings.HasPrefix(n, "-") || strings.ContainsRune(n, 0) {
			return fmt.Errorf("invalid %s name %q", kind, n)
		}
	}
	return nil
}

func (r *Runner) pkgArgs(op string, extra, names []string, endOpts bool) []string {
	args := []string{op}
	if op == "-S" {
		args = append(args, "--needed")
	}
	args = append(args, extra...)
	if r.NoConfirm {
		args = append(args, "--noconfirm")
	}
	if endOpts {
		args = append(args, "--")
	}
	return append(args, names...)
}

// PacmanInstall installs packages from the repositories.
func (r *Runner) PacmanInstall(pkgs []string) error {
	if err := rejectOptionNames("package", pkgs); err != nil {
		return err
	}
	return r.run("pacman", r.pkgArgs("-S", nil, pkgs, true)...)
}

// PacmanRemove removes packages and the dependencies nothing else needs.
func (r *Runner) PacmanRemove(pkgs []string) error {
	if err := rejectOptionNames("package", pkgs); err != nil {
		return err
	}
	return r.run("pacman", r.pkgArgs("-Rns", nil, pkgs, true)...)
}

// PacmanMark sets the install reason of packages: explicitly installed, or
// installed as a dependency.
func (r *Runner) PacmanMark(explicit bool, pkgs []string) error {
	if err := rejectOptionNames("package", pkgs); err != nil {
		return err
	}
	reason := "--asdeps"
	if explicit {
		reason = "--asexplicit"
	}
	return r.run("pacman", append([]string{"-D", reason, "--"}, pkgs...)...)
}

// PacmanInstallFiles installs package files built by makepkg. Unlike -S it
// has no --needed: a rebuilt package of the same version is reinstalled.
// They are explicitly installed even if they replace a package that was
// installed as a dependency.
func (r *Runner) PacmanInstallFiles(files []string) error {
	for _, f := range files {
		if f == "" || strings.ContainsRune(f, 0) {
			return fmt.Errorf("invalid package file %q", f)
		}
	}
	return r.run("pacman", r.pkgArgs("-U", []string{"--asexplicit"}, files, true)...)
}

// PacmanRemoveConflicting removes installed packages that packages about
// to be installed conflict with. Dependency checks are skipped: what needs
// a conflicting package is usually satisfied by its replacement, which is
// installed next, in the same root stage.
func (r *Runner) PacmanRemoveConflicting(pkgs []string) error {
	if err := rejectOptionNames("package", pkgs); err != nil {
		return err
	}
	return r.run("pacman", r.pkgArgs("-Rdd", nil, pkgs, true)...)
}

// InstallBuildDeps installs what a build needs through sudo, as dependencies.
// It is for what the user agreed to, so pacman doesn't ask; where it would have
// to remove another package, it refuses.
func (r *Runner) InstallBuildDeps(deps []string) error {
	if err := rejectOptionNames("package", deps); err != nil {
		return err
	}
	return r.run("sudo", append([]string{"pacman", "-S", "--needed", "--asdeps", "--noconfirm", "--"}, deps...)...)
}

// RemoveBuildDeps removes exactly these packages through sudo, less those that
// another package needs by now.
func (r *Runner) RemoveBuildDeps(pkgs []string) error {
	if err := rejectOptionNames("package", pkgs); err != nil {
		return err
	}
	return r.run("sudo", append([]string{"pacman", "-Rnu", "--noconfirm", "--"}, pkgs...)...)
}

// Makepkg builds the PKGBUILD in dir, as the user, writing the package to
// pkgdest and downloads to srcdest. Interactive runs install missing build
// dependencies through sudo (--syncdeps --rmdeps). Non-interactive runs omit
// --syncdeps so makepkg never invokes sudo; missing dependencies fail closed.
// profile, if not empty, is read first, as makepkg does itself after it
// installed dependencies: they can extend PATH there.
func (r *Runner) Makepkg(dir, pkgdest, srcdest, profile string) error {
	args := []string{"--force", "--clean"}
	if !r.NonInteractive {
		args = append([]string{"--syncdeps", "--rmdeps"}, args...)
	}
	if r.NoConfirm {
		args = append(args, "--noconfirm")
	}
	name := "makepkg"
	if profile != "" {
		const script = `if [ -r "$0" ]; then source "$0" &>/dev/null; umask 0022; fi; exec makepkg "$@"`
		name, args = "bash", append([]string{"-c", script, profile}, args...)
	}
	err := r.runIn(dir, []string{"PKGDEST=" + pkgdest, "SRCDEST=" + srcdest}, name, args...)
	var status *exec.ExitError
	if profile != "" && errors.As(err, &status) {
		return fmt.Errorf("makepkg: %w", status) // without the script
	}
	if err != nil && r.NonInteractive {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 8 {
			return fmt.Errorf("needs review: missing build dependencies (add makedepends to module packages or build locally): %w", err)
		}
	}
	return err
}

// AURInstall installs packages with the AUR helper, as the user, and
// removes the packages it installed only to build them.
func (r *Runner) AURInstall(helper string, pkgs []string) error {
	if err := rejectOptionNames("package", pkgs); err != nil {
		return err
	}
	return r.run(helper, append([]string{"--removemake"}, r.pkgArgs("-S", nil, pkgs, false)...)...)
}

// AURRemove removes packages with the AUR helper, as the user.
func (r *Runner) AURRemove(helper string, pkgs []string) error {
	if err := rejectOptionNames("package", pkgs); err != nil {
		return err
	}
	return r.run(helper, r.pkgArgs("-Rns", nil, pkgs, false)...)
}

// AURMarkDeps marks packages as installed as a dependency, through the AUR
// helper, which asks sudo for pacman itself.
func (r *Runner) AURMarkDeps(helper string, pkgs []string) error {
	if err := rejectOptionNames("package", pkgs); err != nil {
		return err
	}
	return r.run(helper, append([]string{"-D", "--asdeps"}, pkgs...)...)
}

// userScope is how arcus addresses user units: through the unit files
// (--root=/), which needs no running user manager. The installer's chroot
// and shells outside a login session have none. Queries read the unit
// directories directly, for the same reason.
var userScope = []string{"--user", "--root=/"}

// userManager reports whether the user's systemd instance is reachable, so
// user units can be started and stopped, not only enabled and disabled.
func userManager() bool {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(dir, "bus"))
	return err == nil
}

// Enable enables units; with now it also starts them. User units start only
// when the user's manager is reachable; otherwise they start at the next
// login.
func (r *Runner) Enable(user bool, units []string, now bool) error {
	if err := rejectOptionNames("unit", units); err != nil {
		return err
	}
	if !user {
		args := []string{"enable"}
		if now {
			args = append(args, "--now")
		}
		return r.run("systemctl", append(append(args, "--"), units...)...)
	}
	if err := r.run("systemctl", append(slices.Concat(userScope, []string{"enable", "--"}), units...)...); err != nil {
		return err
	}
	if now && userManager() {
		return r.run("systemctl", append([]string{"--user", "start", "--"}, units...)...)
	}
	return nil
}

// Disable disables units; with now it also stops them.
func (r *Runner) Disable(user bool, units []string, now bool) error {
	if err := rejectOptionNames("unit", units); err != nil {
		return err
	}
	if !user {
		args := []string{"disable"}
		if now {
			args = append(args, "--now")
		}
		return r.run("systemctl", append(append(args, "--"), units...)...)
	}
	if now && userManager() {
		if err := r.run("systemctl", append([]string{"--user", "stop", "--"}, units...)...); err != nil {
			return err
		}
	}
	return r.run("systemctl", append(slices.Concat(userScope, []string{"disable", "--"}), units...)...)
}

// JoinGroup adds user to a supplementary group.
func (r *Runner) JoinGroup(user, group string) error {
	if err := rejectOptionNames("user", []string{user}); err != nil {
		return err
	}
	if err := rejectOptionNames("group", []string{group}); err != nil {
		return err
	}
	return r.run("gpasswd", "-a", user, "--", group)
}

// LeaveGroup removes user from a supplementary group.
func (r *Runner) LeaveGroup(user, group string) error {
	if err := rejectOptionNames("user", []string{user}); err != nil {
		return err
	}
	if err := rejectOptionNames("group", []string{group}); err != nil {
		return err
	}
	return r.run("gpasswd", "-d", user, "--", group)
}

// output runs a read-only command and returns what it prints. pacman and
// systemctl exit 1 when nothing matches, which is no output, not an error.
func output(name string, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 && stdout.Len() == 0 && stderr.Len() == 0 {
			return "", nil
		}
		return "", fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// query runs a read-only command and returns the whitespace-separated
// fields of its output.
func query(name string, args ...string) (map[string]bool, error) {
	out, err := output(name, args...)
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	for line := range strings.Lines(out) {
		for _, f := range strings.Fields(line) {
			set[f] = true
		}
	}
	return set, nil
}

// Installed returns every installed package, from the repositories or the AUR.
func Installed() (map[string]bool, error) {
	return query("pacman", "-Qq")
}

// Explicit returns the packages installed explicitly, not as a dependency.
func Explicit() (map[string]bool, error) {
	return query("pacman", "-Qqe")
}

// Foreign returns the installed packages that no sync repository has:
// from the AUR or built by hand. pacman decides that from its sync
// databases, and when one is missing, corrupt or unusable it still lists
// packages, wrongly, and only says so on stderr, whatever its exit status.
// So any error there, or the warning that a database is missing, fails
// this; other warnings, such as an outdated pacman.conf directive, don't.
// Exit 1 without output is no foreign package. pacman runs untranslated so
// its messages can be recognised.
func Foreign() (map[string]bool, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.Command("pacman", "-Qqm")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	for line := range strings.Lines(stderr.String()) {
		if !strings.HasPrefix(line, "warning:") || strings.Contains(line, "database file for") {
			return nil, fmt.Errorf("pacman -Qqm: %s", strings.TrimSpace(line))
		}
	}
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1 && stdout.Len() == 0) {
		return nil, fmt.Errorf("pacman -Qqm: %w", err)
	}
	set := map[string]bool{}
	for _, f := range strings.Fields(stdout.String()) {
		set[f] = true
	}
	return set, nil
}

// Unrequired returns the installed packages that no installed package
// depends on.
func Unrequired() (map[string]bool, error) {
	return query("pacman", "-Qqt")
}

// Package is what pacman reports about a package, as far as arcus needs
// it. Provides, Conflicts, Depends and BuildDepends keep their version
// constraints ("foo=1.2", "bar<2").
type Package struct {
	Provides, Conflicts, RequiredBy []string
	Explicit                        bool     // installed explicitly, not as a dependency
	Depends                         []string // what it needs installed
	// BuildDepends, only from a PKGBUILD, is what makepkg --syncdeps
	// needs installed to build it: see SrcInfo.
	BuildDepends []string
}

// Info returns what pacman reports about packages, by name: installed ones
// with -Qi (all of them when no names are given), ones in the repositories
// with -Si, and package files with -Qip.
func Info(op string, names ...string) (map[string]Package, error) {
	args := []string{op}
	if len(names) > 0 {
		if op != "-Qip" {
			if err := rejectOptionNames("package", names); err != nil {
				return nil, err
			}
		}
		args = append(append(args, "--"), names...)
	}
	return info(args)
}

// Resolve returns what pacman -S would install now for packages, by name: them
// and the dependencies that come along. pacman resolves them itself, as with
// --noconfirm, so it picks the same provider where several would do. A name that
// it would install something else for, such as a group, is an error, as for Info.
func Resolve(names []string) (map[string]Package, error) {
	if err := rejectOptionNames("package", names); err != nil {
		return nil, err
	}
	const format = "Name : %n\nProvides : %P\nConflicts With : %H\nDepends On : %D"
	out, err := info(append([]string{"-Sp", "--print-format", format, "--"}, names...))
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		if _, ok := out[n]; !ok {
			return nil, fmt.Errorf("pacman -Sp: no package is named %s", n)
		}
	}
	return out, nil
}

// Coming returns the names of what pacman -S would install now for deps, which
// are packages or dependencies such as "foo>=1.2": them and what comes along.
// Like Resolve, it picks what --noconfirm does.
func Coming(deps []string) ([]string, error) {
	if len(deps) == 0 {
		return nil, nil
	}
	if err := rejectOptionNames("package", deps); err != nil {
		return nil, err
	}
	return simulate("-Sp", deps)
}

// Going returns the names of what pacman -Rns would remove now for packages:
// them and the dependencies that nothing else needs.
func Going(pkgs []string) ([]string, error) {
	if err := rejectOptionNames("package", pkgs); err != nil {
		return nil, err
	}
	// -n only decides about backups of configuration files, and pacman
	// doesn't take it together with -p.
	return simulate("-Rsp", pkgs)
}

// simulate returns the names of the packages of a pacman transaction that it
// only prints.
func simulate(op string, names []string) ([]string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.Command("pacman", append([]string{op, "--print-format", "%n", "--"}, names...)...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("pacman %s: %w: %s", op, err, strings.TrimSpace(stderr.String()))
	}
	return strings.Fields(stdout.String()), nil
}

// Missing returns the dependencies that no installed package meets.
func Missing(deps []string) ([]string, error) {
	if len(deps) == 0 {
		return nil, nil
	}
	if err := rejectOptionNames("package", deps); err != nil {
		return nil, err
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.Command("pacman", append([]string{"-T", "--"}, deps...)...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 127) { // some are missing
		return nil, fmt.Errorf("pacman -T: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return strings.Fields(stdout.String()), nil
}

func info(args []string) (map[string]Package, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.Command("pacman", args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C") // the field names, untranslated
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("pacman %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return parseInfo(stdout.String()), nil
}

// parseInfo reads the fields that Package has from pacman -Qi or -Si output.
// A long value may go on over indented lines. -Si prints a package that several
// repositories have once for each; the first is the one pacman installs.
func parseInfo(info string) map[string]Package {
	out := map[string]Package{}
	var name, field string
	again := false
	for line := range strings.Lines(info) {
		value := line
		if line != "" && line[0] != ' ' && line[0] != '\t' {
			k, v, ok := strings.Cut(line, ":")
			if !ok {
				field = ""
				continue
			}
			field, value = strings.TrimSpace(k), v
		}
		if field == "Name" {
			name = strings.TrimSpace(value)
			if _, again = out[name]; !again {
				out[name] = Package{}
			}
			continue
		}
		if again {
			continue
		}
		p := out[name]
		if field == "Install Reason" {
			p.Explicit = strings.TrimSpace(value) == "Explicitly installed"
		}
		for _, f := range strings.Fields(value) {
			if f == "None" {
				continue
			}
			switch field {
			case "Provides":
				p.Provides = append(p.Provides, f)
			case "Conflicts With":
				p.Conflicts = append(p.Conflicts, f)
			case "Depends On":
				p.Depends = append(p.Depends, f)
			case "Required By":
				p.RequiredBy = append(p.RequiredBy, f)
			}
		}
		out[name] = p
	}
	return out
}

// SrcInfo returns what the PKGBUILD in dir declares for pkg, from makepkg
// --printsrcinfo: what the package provides, conflicts with and depends on,
// and what makepkg --syncdeps needs installed to build it. It runs the
// PKGBUILD, so only as the user.
func SrcInfo(dir, pkg string) (Package, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.Command("makepkg", "--printsrcinfo")
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return Package{}, fmt.Errorf("makepkg --printsrcinfo in %s: %w: %s", dir, err, strings.TrimSpace(stderr.String()))
	}
	return parseSrcInfo(stdout.String(), pkg, carch()), nil
}

// carch is the architecture makepkg builds for: $CARCH when it is set,
// which makepkg prefers to makepkg.conf, otherwise the machine's, which is
// what the stock /etc/makepkg.conf sets. A CARCH set only in a makepkg.conf
// file isn't seen; then the _<arch> lists of another architecture are read.
// Exporting CARCH makes arcus use it too.
func carch() string {
	if a := os.Getenv("CARCH"); a != "" {
		return a
	}
	var u syscall.Utsname
	if syscall.Uname(&u) != nil {
		return ""
	}
	var b []byte
	for _, c := range u.Machine { // int8 or uint8, by platform
		if c == 0 {
			break
		}
		b = append(b, byte(c))
	}
	return string(b)
}

// parseSrcInfo reads what .SRCINFO text declares for pkg the way makepkg
// builds it. Provides, Conflicts and Depends: the list pkg's own section
// sets, otherwise the pkgbase list with its _<arch> variant, then pkg's own
// _<arch> variant (makepkg merges the pkgbase variants after sourcing the
// PKGBUILD and a package's own after its package function). BuildDepends:
// the pkgbase depends, makedepends and checkdepends with their variants,
// which makepkg --syncdeps installs; checkdepends always count, even when
// no check() runs. An emptied list prints as "depends = " and sets it to
// nothing.
//
// .SRCINFO can't tell everything makepkg does: "depends+=(x)" in a package
// function prints like an override, so the pkgbase depends_<arch> it keeps
// is dropped here; an arch "+=" next to a plain override can list a
// dependency the built package doesn't have; and for an arch=(any) recipe
// makepkg omits makedepends_<arch>, which the build still needs.
func parseSrcInfo(info, pkg, arch string) Package {
	base, own := map[string][]string{}, map[string][]string{}
	section := base
	for line := range strings.Lines(info) {
		line = strings.TrimSpace(line)
		k, v, ok := strings.Cut(line, " = ")
		if !ok {
			if k, ok = strings.CutSuffix(line, " ="); !ok {
				continue
			}
			v = ""
		}
		switch k {
		case "pkgbase":
			section = base
			continue
		case "pkgname":
			section = nil
			if v == pkg {
				section = own
			}
			continue
		}
		if section == nil {
			continue
		}
		if _, set := section[k]; !set {
			section[k] = []string{}
		}
		if v != "" {
			section[k] = append(section[k], v)
		}
	}
	field := func(k string) []string {
		list, set := own[k]
		if !set {
			list = slices.Concat(base[k], base[k+"_"+arch])
		}
		return slices.Concat(list, own[k+"_"+arch])
	}
	build := func(k string) []string { return slices.Concat(base[k], base[k+"_"+arch]) }
	return Package{
		Provides:     field("provides"),
		Conflicts:    field("conflicts"),
		Depends:      field("depends"),
		BuildDepends: slices.Concat(build("depends"), build("makedepends"), build("checkdepends")),
	}
}

// EnabledUnits returns the concrete units enabled in dirs[0] (from UnitDirs):
// symlinks inside *.wants, *.requires and *.upholds directories, plus
// top-level non-template alias symlinks named in the target unit's [Install]
// Alias= section, or any if only root can read that. Masks (/dev/null or
// 0-byte unit files) and dangling links whose unit file or template does not
// exist in dirs are skipped. Alias-only template instances are not supported.
// All symlink resolution is confined to root (empty defaults to "/").
func EnabledUnits(root string, dirs []string) (map[string]bool, error) {
	enabled := map[string]bool{}
	if len(dirs) == 0 {
		return enabled, nil
	}
	root = cleanRoot(root)
	dir0, fi, devNull, err := resolveInRoot(root, dirs[0])
	if errors.Is(err, iofs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || devNull {
		return enabled, nil
	}
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return enabled, nil
	}
	entries, err := os.ReadDir(dir0)
	if err != nil {
		return nil, err
	}

	// Pass 1: *.wants, *.requires, *.upholds directories (stat-only, so a
	// root-only 0600 unit file in /etc/systemd/system never breaks non-root
	// callers).
	if err := walkDepLinks(root, dir0, entries, func(name, _ string, devNull, _ bool) error {
		if devNull || IsTemplate(name) {
			return nil
		}
		_, st, err := unitFile(root, dirs, name)
		if err != nil {
			return err
		}
		if st == unitFound {
			enabled[name] = true
		}
		return nil
	}); err != nil {
		return nil, err
	}

	// Pass 2: top-level non-template alias symlinks in dirs[0]. Resolve the
	// first-hop parent inside root to recognize merged-/usr targets too.
	dirSet := unitDirSet(root, dirs)
	dir0Rel := toRelInRoot(root, dir0)
	for _, e := range entries {
		if e.Type()&iofs.ModeSymlink == 0 {
			continue
		}
		linkName := e.Name()
		linkPath := filepath.Join(dir0, linkName)
		targetBase, inTree, ok, err := topLinkFirstHop(root, dir0Rel, linkPath, dirSet)
		if err != nil {
			return nil, err
		}
		if !ok || filepath.Ext(linkName) != filepath.Ext(targetBase) || targetBase == linkName || IsTemplate(targetBase) {
			continue
		}
		if enabled[targetBase] {
			continue
		}
		unitPath, st, err := unitFile(root, dirs, targetBase)
		if err != nil {
			return nil, err
		}
		if st != unitFound {
			continue
		}
		// systemd 255 points an alias straight at the external file of a
		// linked unit. A matching basename alone could be another unit.
		if !inTree {
			target, _, devNull, err := resolveInRoot(root, linkPath)
			if devNull || isBrokenLink(err) {
				continue
			}
			if err != nil && !errors.Is(err, iofs.ErrPermission) {
				return nil, err
			}
			if target != unitPath {
				continue
			}
		}
		inst, err := readInstall(unitPath, "", false)
		if err != nil && !errors.Is(err, iofs.ErrPermission) {
			return nil, err
		}
		// If only root can read the file, the link has to do, as in pass 1.
		if err != nil || inst.rootOnly || slices.Contains(inst.alias, linkName) {
			enabled[targetBase] = true
		}
	}
	return enabled, nil
}

func unitDirSet(root string, dirs []string) map[string]bool {
	dirSet := map[string]bool{}
	for _, d := range dirs {
		clean := filepath.Clean(d)
		dirSet[clean] = true
		if rd, rfi, rdev, rerr := resolveInRoot(root, d); rerr == nil && !rdev && rfi.IsDir() {
			dirSet[rd] = true
		}
	}
	return dirSet
}

// topLinkFirstHop inspects the first hop of symlink linkPath in dirs[0] and
// reports its target basename and whether its first-hop parent directory lies
// inside dirSet, where it may be missing. Masks (/dev/null) and other missing
// ones return ok = false.
func topLinkFirstHop(root, dir0Rel, linkPath string, dirSet map[string]bool) (targetBase string, inTree, ok bool, err error) {
	rawTarget, err := os.Readlink(linkPath)
	if errors.Is(err, iofs.ErrNotExist) {
		return "", false, false, nil
	}
	if err != nil {
		return "", false, false, err
	}
	var firstRel string
	if filepath.IsAbs(rawTarget) {
		firstRel = toRelInRoot(root, filepath.Clean(rawTarget))
	} else {
		firstRel = filepath.Clean(filepath.Join(dir0Rel, rawTarget))
	}
	if firstRel == "/dev/null" {
		return "", false, false, nil
	}
	parentPath := fromRelInRoot(root, filepath.Dir(firstRel))
	resolvedParent, pfi, pdev, perr := resolveInRoot(root, parentPath)
	if isBrokenLink(perr) && dirSet[parentPath] {
		return filepath.Base(firstRel), true, true, nil // gone with its last file
	}
	if pdev || isBrokenLink(perr) {
		return "", false, false, nil
	}
	if perr != nil && !errors.Is(perr, iofs.ErrPermission) {
		return "", false, false, perr
	}
	inTree = perr == nil && pfi.IsDir() && (dirSet[resolvedParent] || dirSet[parentPath])
	return filepath.Base(firstRel), inTree, true, nil
}

func walkDepLinks(root, dir0 string, entries []iofs.DirEntry, fn func(name, linkPath string, devNull, broken bool) error) error {
	for _, e := range entries {
		if !e.IsDir() || !isDepDir(e.Name()) {
			continue
		}
		depDir := filepath.Join(dir0, e.Name())
		subs, err := os.ReadDir(depDir)
		if err != nil {
			return err
		}
		for _, sub := range subs {
			if sub.Type()&iofs.ModeSymlink == 0 {
				continue
			}
			linkPath := filepath.Join(depDir, sub.Name())
			_, _, depDevNull, rerr := resolveInRoot(root, linkPath)
			broken := isBrokenLink(rerr)
			if rerr != nil && !broken && !errors.Is(rerr, iofs.ErrPermission) {
				return rerr
			}
			if err := fn(sub.Name(), linkPath, depDevNull, broken); err != nil {
				return err
			}
		}
	}
	return nil
}

// DanglingUnitLink is a broken systemd enablement or unit symlink in a
// scope's configuration directory (dirs[0]).
type DanglingUnitLink struct {
	Path   string
	Target string
}

// DanglingUnitLinks returns dangling systemd symlinks in dirs[0] (from
// UnitDirs), sorted by Path:
//   - Inside *.wants, *.requires and *.upholds directories: non-mask
//     unit-typed symlinks whose target is broken inside root and whose unit
//     name does not resolve to an existing or masked unit in dirs (skipping
//     relocated working units, masked units such as apt-get remove leftovers,
//     and working units outside UnitDirs such as system.attached or /run).
//   - At top level in dirs[0]: non-mask unit-typed symlinks whose target does
//     not resolve inside root (broken aliases and external linked units). An
//     alias of a unit that is in another of dirs, or masked, is skipped:
//     systemd goes by the name of its target.
//
// Symlinked dependency directories, /dev/null masks, drop-in directories and
// targets behind unreadable external directories are skipped.
func DanglingUnitLinks(root string, dirs []string) ([]DanglingUnitLink, error) {
	if len(dirs) == 0 {
		return nil, nil
	}
	root = cleanRoot(root)
	dir0, fi, devNull, err := resolveInRoot(root, dirs[0])
	if errors.Is(err, iofs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || devNull {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, nil
	}
	entries, err := os.ReadDir(dir0)
	if err != nil {
		return nil, err
	}

	var out []DanglingUnitLink
	add := func(linkPath string) error {
		target, err := os.Readlink(linkPath)
		if errors.Is(err, iofs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		out = append(out, DanglingUnitLink{Path: linkPath, Target: target})
		return nil
	}

	gone := func(name string) (bool, error) {
		_, st, err := unitFile(root, dirs, name)
		if errors.Is(err, iofs.ErrPermission) {
			return false, nil
		}
		return st == unitNotFound || st == unitBroken, err
	}

	if err := walkDepLinks(root, dir0, entries, func(name, linkPath string, devNull, broken bool) error {
		if devNull || !broken || !isUnitFileName(name) {
			return nil
		}
		if gone, err := gone(name); err != nil || !gone {
			return err
		}
		return add(linkPath)
	}); err != nil {
		return nil, err
	}

	dirSet, dir0Rel := unitDirSet(root, dirs), toRelInRoot(root, dir0)
	for _, e := range entries {
		if e.Type()&iofs.ModeSymlink == 0 || !isUnitFileName(e.Name()) {
			continue
		}
		linkPath := filepath.Join(dir0, e.Name())
		_, _, topDevNull, rerr := resolveInRoot(root, linkPath)
		if topDevNull || rerr == nil || errors.Is(rerr, iofs.ErrPermission) {
			continue
		}
		if !isBrokenLink(rerr) {
			return nil, rerr
		}
		unit, inTree, ok, err := topLinkFirstHop(root, dir0Rel, linkPath, dirSet)
		if err != nil {
			return nil, err
		}
		// systemd takes no file with a slash after it, or ".." after a missing directory.
		if to, _ := os.Readlink(linkPath); ok && inTree && to == filepath.Clean(to) {
			if gone, err := gone(unit); err != nil {
				return nil, err
			} else if !gone {
				continue
			}
		}
		if err := add(linkPath); err != nil {
			return nil, err
		}
	}

	slices.SortFunc(out, func(a, b DanglingUnitLink) int {
		return strings.Compare(a.Path, b.Path)
	})
	return out, nil
}

func isUnitFileName(name string) bool {
	if name == "" || name[0] == '.' {
		return false
	}
	dot := strings.LastIndexByte(name, '.')
	if dot <= 0 {
		return false
	}
	switch name[dot:] {
	case ".service", ".socket", ".device", ".mount", ".automount", ".swap", ".target", ".path", ".timer", ".slice", ".scope":
		return true
	}
	return false
}

// IndirectEnabled inspects candidates (not already in enabled) whose [Install]
// section contains only Also= (no WantedBy=, RequiredBy=, UpheldBy=, or Alias=)
// and whose installable Also= closure (DisableClosure's ByEnable) is non-empty:
//   - all holds those whose installable Also= targets are all present in enabled
//     (used for additions, adoption and convergence checks);
//   - any holds those with at least one installable Also= target present in
//     enabled (a superset of all, used for teardown, hand-over and ownership
//     pruning so turning off a partially disabled wrapper still cleans up its
//     remaining targets).
//
// systemd reports "indirect" even when those targets are disabled, so
// distinguishing full vs partial target presence gives both clean convergence
// and clean teardown. Missing or masked auxiliary targets are ignored when
// other installable targets exist, matching systemctl enable; cycles and
// static-only closures never count as enabled. Unreadable (permission denied)
// unit files are skipped.
func IndirectEnabled(root string, dirs []string, enabled map[string]bool, candidates []string) (all, any map[string]bool, err error) {
	root = cleanRoot(root)
	all = map[string]bool{}
	any = map[string]bool{}
	seen := map[string]bool{}
	for _, u := range candidates {
		if u == "" || seen[u] || enabled[u] || IsTemplate(u) {
			continue
		}
		seen[u] = true
		path, st, err := unitFile(root, dirs, u)
		if err != nil {
			if errors.Is(err, iofs.ErrPermission) {
				continue
			}
			return nil, nil, err
		}
		if st != unitFound {
			continue
		}
		inst, err := readInstall(path, instanceOf(u), false)
		if err != nil {
			if errors.Is(err, iofs.ErrPermission) {
				continue
			}
			return nil, nil, err
		}
		if inst.hasDirectInstall() || len(inst.also) == 0 {
			continue
		}
		imp, err := DisableClosure(root, dirs, nil, u)
		if err != nil {
			return nil, nil, err
		}
		if len(imp.ByEnable) == 0 {
			continue
		}
		allEnabled := true
		anyEnabled := false
		for _, target := range imp.ByEnable {
			if enabled[target] {
				anyEnabled = true
			} else {
				allEnabled = false
			}
		}
		if anyEnabled {
			any[u] = true
		}
		if allEnabled {
			all[u] = true
		}
	}
	return all, any, nil
}

// Wanted reports whether a *.wants, *.requires or *.upholds directory in dirs[0]
// has a link for unit.
func Wanted(root string, dirs []string, unit string) (bool, error) {
	root = cleanRoot(root)
	dir0, _, _, err := resolveInRoot(root, dirs[0])
	if err != nil {
		return false, err
	}
	entries, err := os.ReadDir(dir0)
	if err != nil {
		return false, err
	}
	found := false
	err = walkDepLinks(root, dir0, entries, func(name, _ string, devNull, _ bool) error {
		found = found || name == unit && !devNull
		return nil
	})
	return found, err
}

func isDepDir(name string) bool {
	return strings.HasSuffix(name, ".wants") || strings.HasSuffix(name, ".requires") || strings.HasSuffix(name, ".upholds")
}

func isBrokenLink(err error) bool {
	return errors.Is(err, iofs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP)
}

// UnitDirs are the directories systemd reads persistent unit files from,
// most important first: the system's under root, or the user's, with their
// own in configHome (~/.config) and dataHome (~/.local/share). /usr/local
// is where modules deploy their own.
func UnitDirs(root, configHome, dataHome string, user bool) []string {
	if user {
		return []string{
			filepath.Join(configHome, "systemd/user"),
			filepath.Join(root, "etc/systemd/user"),
			filepath.Join(dataHome, "systemd/user"),
			filepath.Join(root, "usr/local/share/systemd/user"),
			filepath.Join(root, "usr/share/systemd/user"),
			filepath.Join(root, "usr/local/lib/systemd/user"),
			filepath.Join(root, "usr/lib/systemd/user"),
		}
	}
	return []string{
		filepath.Join(root, "etc/systemd/system"),
		filepath.Join(root, "usr/local/lib/systemd/system"),
		filepath.Join(root, "usr/lib/systemd/system"),
	}
}

// WithAlso returns units together with what their [Install] sections name
// in Also=, recursively: the units systemctl enable enables with them. Each
// unit file is resolved in dirs inside root (empty defaults to "/") following
// systemd.unit(5) precedence: exact name across dirs, then its template across
// dirs. For bare templates reached through Also=, DefaultInstance= is emitted
// as a concrete instance and updates %i for subsequent Also= lines in that
// template. Unreadable (permission denied) unit files add nothing.
//
// moved, if not nil, looks at the files as they will be: it says where the file
// is now that a path in dirs will have, or "" if it will have none.
func WithAlso(root string, dirs []string, moved map[string]string, units []string) ([]string, error) {
	root = cleanRoot(root)
	var out []string
	emitted := map[string]bool{}
	visited := map[string]bool{}
	emit := func(u string) {
		if !emitted[u] {
			emitted[u] = true
			out = append(out, u)
		}
	}
	type item struct {
		unit    string
		initial bool
	}
	queue := make([]item, len(units))
	for i, u := range units {
		queue[i] = item{unit: u, initial: true}
	}
	for len(queue) > 0 {
		it := queue[0]
		queue = queue[1:]
		u := it.unit
		if it.initial {
			emit(u)
		}
		if visited[u] {
			continue
		}
		visited[u] = true
		tpl := IsTemplate(u)
		if !tpl {
			emit(u)
		}
		path, st, err := unitFileIn(root, dirs, moved, u)
		if err != nil {
			return nil, err
		}
		if st != unitFound {
			continue
		}
		inst, err := readInstall(path, instanceOf(u), tpl)
		if err != nil {
			if errors.Is(err, iofs.ErrPermission) {
				continue
			}
			return nil, err
		}
		if tpl && inst.defaultInstance != "" {
			// Emit the concrete default instance without marking it visited so
			// an explicit override for that instance is still walked if also
			// declared directly.
			emit(instantiate(u, inst.defaultInstance))
		}
		for _, a := range inst.also {
			queue = append(queue, item{unit: a})
		}
	}
	return out, nil
}

// DisableImpact describes what `systemctl disable` on a unit takes along
// through [Install] Also= in addition to the unit itself.
type DisableImpact struct {
	// Units are the concrete units systemctl disable reaches through [Install]
	// Also= (excluding the starting unit itself, sorted), including enabled
	// instances of any bare template reached through Also=.
	Units []string
	// ByEnable are the concrete units systemctl enable would also enable
	// through Also= (installable concrete targets and installable template
	// DefaultInstance= values, neither masked nor broken, excluding the
	// starting unit itself, sorted).
	ByEnable []string
	// Templates maps each non-masked bare template reached through Also= to
	// the currently enabled concrete instances of that template (sorted),
	// including templates with no enabled instances.
	Templates map[string][]string
}

// DisableClosure walks [Install] Also= (including unenabled Also=-only
// intermediate units) starting from unit, returning what
// `systemctl disable unit` would also disable. Bare templates reached via
// Also= (unless masked) record all matching enabled instances without
// recursing into per-instance overrides, while walking the template itself
// with DefaultInstance=. Unreadable (permission denied) unit files are
// skipped.
func DisableClosure(root string, dirs []string, enabled map[string]bool, unit string) (DisableImpact, error) {
	root = cleanRoot(root)
	unitSet := map[string]bool{}
	byEnableSet := map[string]bool{}
	tplSeen := map[string]map[string]bool{}
	visited := map[string]bool{}

	type item struct {
		unit  string
		start bool
	}
	queue := []item{{unit: unit, start: true}}
	for len(queue) > 0 {
		it := queue[0]
		queue = queue[1:]
		u := it.unit
		if visited[u] {
			continue
		}
		visited[u] = true
		tpl := IsTemplate(u)
		path, st, err := unitFile(root, dirs, u)
		if err != nil {
			return DisableImpact{}, err
		}
		var inst installSection
		if st == unitFound {
			inst, err = readInstall(path, instanceOf(u), tpl)
			if err != nil {
				if errors.Is(err, iofs.ErrPermission) {
					st = unitNotFound
				} else {
					return DisableImpact{}, err
				}
			}
		}
		if !it.start {
			if tpl {
				if st != unitMasked && st != unitBroken {
					if tplSeen[u] == nil {
						tplSeen[u] = map[string]bool{}
					}
					for e := range enabled {
						if Template(e) == u {
							tplSeen[u][e] = true
							unitSet[e] = true
						}
					}
					if st == unitFound && inst.defaultInstance != "" {
						def := instantiate(u, inst.defaultInstance)
						unitSet[def] = true
						_, dst, err := unitFile(root, dirs, def)
						if err != nil && !errors.Is(err, iofs.ErrPermission) {
							return DisableImpact{}, err
						}
						if dst != unitMasked && dst != unitBroken && inst.installableFor(def) {
							byEnableSet[def] = true
						}
					}
				}
			} else if u != unit {
				unitSet[u] = true
				if st == unitFound && inst.installableFor(u) {
					byEnableSet[u] = true
				}
			}
		}
		if st == unitFound {
			for _, a := range inst.also {
				queue = append(queue, item{unit: a})
			}
		}
	}

	delete(unitSet, unit)
	delete(byEnableSet, unit)

	var out DisableImpact
	if len(unitSet) > 0 {
		out.Units = slices.Sorted(maps.Keys(unitSet))
	}
	if len(byEnableSet) > 0 {
		out.ByEnable = slices.Sorted(maps.Keys(byEnableSet))
	}
	if len(tplSeen) > 0 {
		out.Templates = make(map[string][]string, len(tplSeen))
		for tpl, insts := range tplSeen {
			if len(insts) > 0 {
				out.Templates[tpl] = slices.Sorted(maps.Keys(insts))
			} else {
				out.Templates[tpl] = nil
			}
		}
	}
	return out, nil
}

// Installable reports whether unit has [Install] directives that
// `systemctl enable` can use to enable it (non-empty WantedBy=, RequiredBy=,
// UpheldBy=, or Alias= for non-instance units; Also= alone does not count).
// Returns iofs.ErrPermission when the unit file cannot be read so callers
// can handle unreadable root-only files according to context. The files are
// moved as in WithAlso.
func Installable(root string, dirs []string, moved map[string]string, unit string) (bool, error) {
	root = cleanRoot(root)
	path, st, err := unitFileIn(root, dirs, moved, unit)
	if err != nil {
		return false, err
	}
	if st != unitFound {
		return false, nil
	}
	inst, err := readInstall(path, instanceOf(unit), false)
	if err != nil {
		return false, err
	}
	return inst.installableFor(unit), nil
}

// InstallLinks returns the links that the [Install] section of unit asks for, as
// paths in dirs[0], without those of what its Also= leads to. file is the unit's,
// or "" if it has none. known is false if the file can't be read, masks the unit
// or uses a specifier other than %i there. The files are moved as in WithAlso.
func InstallLinks(root string, dirs []string, moved map[string]string, unit string) (links []string, file string, known bool, err error) {
	file, st, err := unitFileIn(cleanRoot(root), dirs, moved, unit)
	if err == nil && st == unitNotFound {
		return nil, "", true, nil
	}
	var inst installSection
	if err == nil && st == unitFound {
		inst, err = readInstall(file, instanceOf(unit), false)
	}
	if errors.Is(err, iofs.ErrPermission) || err == nil && st != unitFound {
		return nil, file, false, nil
	}
	if err != nil {
		return nil, "", false, err
	}
	known = true
	add := func(names []string, suffix string) {
		for _, n := range names {
			n, ok := expandAlso(n, instanceOf(unit))
			if !ok {
				known = false
			} else if validUnitName(n) && n != unit {
				links = append(links, n+suffix)
			}
		}
	}
	add(inst.wantedBy, ".wants/"+unit)
	add(inst.requiredBy, ".requires/"+unit)
	add(inst.upheldBy, ".upholds/"+unit)
	if instanceOf(unit) == "" {
		add(inst.alias, "")
	}
	return links, file, known, nil
}

// HasUnitLink reports whether link, a path in dirs[0], is a symlink to a file of
// unit, wherever that is or was.
func HasUnitLink(root string, dirs []string, link, unit string) (bool, error) {
	path, err := unitLink(root, dirs, link)
	if path == "" || err != nil {
		return false, err
	}
	target, err := os.Readlink(path)
	if err != nil {
		return false, err
	}
	name := filepath.Base(target)
	return name == unit || name == Template(unit), nil
}

// RemoveUnitLinks removes those of links, paths in dirs[0], that are symlinks, and
// like systemctl disable the directories that this leaves empty.
func RemoveUnitLinks(root string, dirs, links []string) error {
	for _, l := range links {
		if !filepath.IsLocal(l) {
			return fmt.Errorf("%s isn't the link of a unit", l)
		}
		path, err := unitLink(root, dirs, l)
		if err != nil {
			return err
		}
		if path == "" {
			continue
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		if strings.Contains(l, "/") {
			_ = os.Remove(filepath.Dir(path)) // fails if it isn't empty
		}
	}
	return nil
}

// unitLink returns where link, a path in dirs[0], is, or "" if there is no symlink.
// Like systemctl disable, it doesn't look into a directory that is a symlink.
func unitLink(root string, dirs []string, link string) (string, error) {
	dir, _, _, err := resolveInRoot(cleanRoot(root), dirs[0])
	if isBrokenLink(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, link)
	if parent, err := os.Lstat(filepath.Dir(path)); err == nil && !parent.IsDir() {
		return "", nil
	}
	info, err := os.Lstat(path)
	if isBrokenLink(err) || err == nil && info.Mode()&iofs.ModeSymlink == 0 {
		return "", nil
	}
	return path, err
}

// RootOnly reports whether only root can read the file of unit or of one that
// its Also= leads to, so an ordinary user can't tell if unit is enabled.
func RootOnly(root string, dirs []string, unit string) (bool, error) {
	root = cleanRoot(root)
	units := []string{unit}
	for i := 0; i < len(units); i++ {
		u := units[i]
		path, st, err := unitFile(root, dirs, u)
		if err != nil && !errors.Is(err, iofs.ErrPermission) {
			return false, err
		}
		if st != unitFound {
			continue
		}
		inst, err := readInstall(path, instanceOf(u), IsTemplate(u))
		if errors.Is(err, iofs.ErrPermission) || inst.rootOnly {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		for _, also := range inst.also {
			if !slices.Contains(units, also) {
				units = append(units, also)
			}
		}
	}
	return false, nil
}

func validUnitName(name string) bool {
	if name == "" || name == "." || name == ".." || strings.HasPrefix(name, "-") || strings.Contains(name, "/") || !utf8.ValidString(name) {
		return false
	}
	for _, r := range name {
		if !unicode.IsPrint(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

// IsLinkedUnit reports whether unit has a top-level external symlink in
// dirs[0] whose first-hop parent lies outside systemd's unit search
// directories (such as a `systemctl link` unit).
// `systemctl disable` removes such top-level symlinks and `systemctl enable`
// cannot recreate them.
func IsLinkedUnit(root string, dirs []string, unit string) (bool, error) {
	if len(dirs) == 0 || !validUnitName(unit) {
		return false, nil
	}
	root = cleanRoot(root)
	dir0, fi, devNull, err := resolveInRoot(root, dirs[0])
	if errors.Is(err, iofs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || devNull {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !fi.IsDir() {
		return false, nil
	}
	p := filepath.Join(dir0, unit)
	lfi, lerr := os.Lstat(p)
	if errors.Is(lerr, iofs.ErrNotExist) || errors.Is(lerr, syscall.ENOTDIR) {
		return false, nil
	}
	if lerr != nil {
		return false, lerr
	}
	if lfi.Mode()&iofs.ModeSymlink == 0 {
		return false, nil
	}
	_, inTree, ok, err := topLinkFirstHop(root, toRelInRoot(root, dir0), p, unitDirSet(root, dirs))
	if err != nil {
		return false, err
	}
	return ok && !inTree, nil
}

// Template returns the template of an instance (a@b.service gives
// a@.service) and any other unit unchanged.
func Template(unit string) string {
	at, dot := strings.Index(unit, "@"), strings.LastIndex(unit, ".")
	if at < 0 || dot < at {
		return unit
	}
	return unit[:at+1] + unit[dot:]
}

// IsTemplate reports whether unit is a bare template unit (a@.service), not an
// instance (a@b.service) or plain unit.
func IsTemplate(unit string) bool {
	at, dot := strings.Index(unit, "@"), strings.LastIndex(unit, ".")
	return at > 0 && dot == at+1 && dot < len(unit)-1
}

// instanceOf returns the instance part of an instantiated unit (a@b.service
// gives "b") and "" for plain units and bare templates.
func instanceOf(unit string) string {
	at, dot := strings.Index(unit, "@"), strings.LastIndex(unit, ".")
	if at <= 0 || dot <= at+1 || dot >= len(unit)-1 {
		return ""
	}
	return unit[at+1 : dot]
}

// instantiate splices inst into a bare template (a@.service + "b" -> a@b.service).
func instantiate(tpl, inst string) string {
	at := strings.Index(tpl, "@")
	return tpl[:at+1] + inst + tpl[at+1:]
}

type unitStatus int

const (
	unitNotFound unitStatus = iota
	unitMasked
	unitBroken
	unitFound
)

// unitFile resolves unit across dirs inside root using systemd.unit(5)
// precedence: exact unit name across dirs, then Template(unit) across dirs if
// not found. Stat-only: never opens file contents. A mask (/dev/null or 0-byte
// file), broken/looping symlink, or non-regular file in a higher-priority dir
// returns unitMasked or unitBroken immediately and shadows lower dirs and the
// template.
func unitFile(root string, dirs []string, unit string) (string, unitStatus, error) {
	return unitFileIn(root, dirs, nil, unit)
}

// unitFileIn is unitFile with the files moved as in WithAlso.
func unitFileIn(root string, dirs []string, moved map[string]string, unit string) (string, unitStatus, error) {
	path, st, err := lookupUnit(root, dirs, moved, unit)
	if err != nil || st != unitNotFound {
		return path, st, err
	}
	if tpl := Template(unit); tpl != unit {
		return lookupUnit(root, dirs, moved, tpl)
	}
	return "", unitNotFound, nil
}

// UnitFile returns the path of the file that systemd reads for unit, its
// template's if it has none of its own, or "" if there is none. The files are
// moved as in WithAlso.
func UnitFile(root string, dirs []string, moved map[string]string, unit string) (string, error) {
	path, _, err := unitFileIn(cleanRoot(root), dirs, moved, unit)
	return path, err
}

func lookupUnit(root string, dirs []string, moved map[string]string, name string) (string, unitStatus, error) {
	if !validUnitName(name) {
		return "", unitNotFound, nil
	}
	for _, dir := range dirs {
		p, ok := moved[filepath.Join(dir, name)]
		if !ok {
			rdir, dfi, ddev, derr := resolveInRoot(root, dir)
			if ddev || isBrokenLink(derr) {
				continue
			}
			if derr != nil {
				return "", unitNotFound, derr
			}
			if !dfi.IsDir() {
				continue
			}
			p = filepath.Join(rdir, name)
		} else if p == "" {
			continue
		}
		fi, err := os.Lstat(p)
		if errors.Is(err, iofs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		if err != nil {
			return "", unitNotFound, err
		}
		if fi.Mode()&iofs.ModeSymlink != 0 {
			resolved, rfi, devNull, rerr := resolveInRoot(root, p)
			if devNull {
				return "", unitMasked, nil
			}
			if isBrokenLink(rerr) {
				return "", unitBroken, nil
			}
			if errors.Is(rerr, iofs.ErrPermission) {
				// In a directory that only root can enter, so reading it fails too.
				return resolved, unitFound, nil
			}
			if rerr != nil {
				return "", unitNotFound, rerr
			}
			if !rfi.Mode().IsRegular() || rfi.Size() == 0 {
				return "", unitMasked, nil
			}
			return resolved, unitFound, nil
		}
		if fi.Mode().IsRegular() {
			if fi.Size() == 0 {
				return "", unitMasked, nil
			}
			return p, unitFound, nil
		}
		return "", unitMasked, nil
	}
	return "", unitNotFound, nil
}

func cleanRoot(root string) string {
	if root == "" {
		return "/"
	}
	return filepath.Clean(root)
}

func toRelInRoot(root, p string) string {
	p = filepath.Clean(p)
	if root == "/" {
		return p
	}
	if p == root {
		return "/"
	}
	if strings.HasPrefix(p, root+string(filepath.Separator)) {
		return filepath.Clean("/" + p[len(root):])
	}
	return p
}

func stripRootPrefix(root, p string) string {
	if root == "/" {
		return p
	}
	if p == root {
		return "/"
	}
	if strings.HasPrefix(p, root+string(filepath.Separator)) {
		return "/" + p[len(root)+1:]
	}
	return p
}

func fromRelInRoot(root, rel string) string {
	rel = filepath.Clean(rel)
	if root == "/" {
		return rel
	}
	if rel == "/" {
		return root
	}
	return filepath.Join(root, rel)
}

func splitRawPath(p string) []string {
	var parts []string
	for s := range strings.SplitSeq(p, "/") {
		if s == "" || s == "." {
			continue
		}
		parts = append(parts, s)
	}
	return parts
}

// resolveInRoot resolves every symlink component of p inside root (up to 40
// hops) in filesystem order without collapsing missing/.. segments beforehand,
// clamping relative escapes and prefixing unprefixed absolute targets with
// root so sandboxed roots never touch the host filesystem. Any symlink
// resolving to /dev/null (directly or via relative ..) returns devNull = true.
// If a path can't be looked at, resolved is that path.
func resolveInRoot(root, p string) (resolved string, info os.FileInfo, devNull bool, err error) {
	root = cleanRoot(root)
	rel := stripRootPrefix(root, p)
	const maxHops = 40
	hops := 0
	cur := "/"
	wantDir := strings.HasSuffix(p, "/")
	parts := splitRawPath(rel)
	for len(parts) > 0 {
		comp := parts[0]
		parts = parts[1:]
		if comp == ".." {
			cur = filepath.Dir(cur)
			continue
		}
		// Match /dev/null even in sandboxed roots that don't have a /dev directory.
		if !wantDir && cur == "/" && comp == "dev" && len(parts) == 1 && parts[0] == "null" {
			return "/dev/null", nil, true, nil
		}
		nextRel := filepath.Join(cur, comp)
		if !wantDir && nextRel == "/dev/null" && len(parts) == 0 {
			return "/dev/null", nil, true, nil
		}
		host := fromRelInRoot(root, nextRel)
		fi, lerr := os.Lstat(host)
		if lerr != nil {
			return host, nil, false, lerr
		}
		if fi.Mode()&iofs.ModeSymlink != 0 {
			hops++
			if hops > maxHops {
				return "", nil, false, &os.PathError{Op: "readlink", Path: host, Err: syscall.ELOOP}
			}
			target, rerr := os.Readlink(host)
			if rerr != nil {
				return "", nil, false, rerr
			}
			if len(parts) == 0 && strings.HasSuffix(target, "/") {
				wantDir = true
			}
			var targetParts []string
			if filepath.IsAbs(target) {
				targetParts = splitRawPath(stripRootPrefix(root, target))
				cur = "/"
			} else {
				targetParts = splitRawPath(target)
			}
			parts = append(targetParts, parts...)
			continue
		}
		cur = nextRel
		if len(parts) == 0 {
			if wantDir && !fi.IsDir() {
				return "", nil, false, &os.PathError{Op: "stat", Path: host, Err: syscall.ENOTDIR}
			}
			return host, fi, false, nil
		}
		if !fi.IsDir() {
			return "", nil, false, &os.PathError{Op: "stat", Path: host, Err: syscall.ENOTDIR}
		}
	}
	host := fromRelInRoot(root, cur)
	fi, lerr := os.Lstat(host)
	if lerr != nil {
		return "", nil, false, lerr
	}
	if wantDir && !fi.IsDir() {
		return "", nil, false, &os.PathError{Op: "stat", Path: host, Err: syscall.ENOTDIR}
	}
	return host, fi, false, nil
}

type installSection struct {
	also            []string
	alias           []string
	wantedBy        []string
	requiredBy      []string
	upheldBy        []string
	defaultInstance string
	rootOnly        bool // by the file's mode, so that root gets the same answer
}

func (s installSection) hasDirectInstall() bool {
	if len(s.wantedBy) > 0 || len(s.requiredBy) > 0 || len(s.upheldBy) > 0 {
		return true
	}
	return slices.ContainsFunc(s.alias, func(a string) bool { return a != "" })
}

func (s installSection) installableFor(unit string) bool {
	if len(s.wantedBy) > 0 || len(s.requiredBy) > 0 || len(s.upheldBy) > 0 {
		return true
	}
	return instanceOf(unit) == "" && slices.ContainsFunc(s.alias, func(a string) bool { return a != "" })
}

// hasLineContinuation reports whether s ends with an odd number of backslashes
// (a systemd.syntax(7) continuation, rather than an escaped backslash).
func hasLineContinuation(s string) bool {
	n := 0
	for i := len(s) - 1; i >= 0 && s[i] == '\\'; i-- {
		n++
	}
	return n%2 == 1
}

// logicalLines joins systemd.syntax(7) backslash-continued lines, skipping
// comment lines (including comments embedded inside a continuation).
func logicalLines(data string) []string {
	var lines []string
	var buf strings.Builder
	continuing := false
	for raw := range strings.Lines(data) {
		trimmed := strings.TrimRight(raw, "\r\n")
		t := strings.TrimSpace(trimmed)
		if strings.HasPrefix(t, "#") || strings.HasPrefix(t, ";") {
			continue
		}
		if !continuing && t == "" {
			continue
		}
		if hasLineContinuation(trimmed) {
			buf.WriteString(trimmed[:len(trimmed)-1])
			buf.WriteByte(' ')
			continuing = true
			continue
		}
		if continuing {
			buf.WriteString(trimmed)
			lines = append(lines, strings.TrimSpace(buf.String()))
			buf.Reset()
			continuing = false
		} else {
			lines = append(lines, t)
		}
	}
	if continuing {
		if s := strings.TrimSpace(buf.String()); s != "" {
			lines = append(lines, s)
		}
	}
	return lines
}

const maxUnitBytes = 1 << 20

// readInstall reads the [Install] section of path. When isTemplate is true,
// DefaultInstance= updates the instance used for %i expansion on subsequent
// Also= lines, matching systemd's line-by-line parser; otherwise initialInst
// is fixed throughout.
func readInstall(path, initialInst string, isTemplate bool) (installSection, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return installSection{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return installSection{}, err
	}
	if !fi.Mode().IsRegular() {
		return installSection{}, fmt.Errorf("%s is not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxUnitBytes+1))
	if err != nil {
		return installSection{}, err
	}
	if len(data) > maxUnitBytes {
		return installSection{}, fmt.Errorf("%s exceeds %d bytes", path, maxUnitBytes)
	}
	s := installSection{rootOnly: fi.Mode().Perm()&0o004 == 0}
	curInst := initialInst
	install := false
	for _, line := range logicalLines(string(data)) {
		if strings.HasPrefix(line, "[") {
			install = line == "[Install]"
			continue
		}
		if !install {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "Also":
			for _, raw := range strings.Fields(value) {
				if expanded, ok := expandAlso(raw, curInst); ok && validUnitName(expanded) {
					s.also = append(s.also, expanded)
				}
			}
		case "Alias":
			fields, ok := splitWords(value)
			if !ok {
				continue
			}
			if len(fields) == 0 {
				s.alias = nil
			} else {
				for _, f := range fields {
					if validUnitName(f) {
						s.alias = append(s.alias, f)
					}
				}
			}
		case "WantedBy":
			parseFields(value, &s.wantedBy)
		case "RequiredBy":
			parseFields(value, &s.requiredBy)
		case "UpheldBy":
			parseFields(value, &s.upheldBy)
		case "DefaultInstance":
			v := validInstance(strings.TrimSpace(value))
			s.defaultInstance = v
			if isTemplate {
				curInst = v
			}
		}
	}
	return s, nil
}

func parseFields(value string, dst *[]string) {
	fields, ok := splitWords(value)
	if ok && len(fields) == 0 {
		*dst = nil
	} else {
		*dst = append(*dst, fields...)
	}
}

// expandAlso expands %% -> % and %i -> inst in a single left-to-right pass.
// Any other % specifier, trailing %, or %i with an empty inst fails so no
// unexpanded specifier is ever emitted.
func expandAlso(raw, inst string) (string, bool) {
	if !strings.Contains(raw, "%") {
		return raw, true
	}
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] != '%' {
			b.WriteByte(raw[i])
			continue
		}
		if i+1 >= len(raw) {
			return "", false
		}
		i++
		switch raw[i] {
		case '%':
			b.WriteByte('%')
		case 'i':
			if inst == "" {
				return "", false
			}
			b.WriteString(inst)
		default:
			return "", false
		}
	}
	return b.String(), true
}

func validInstance(v string) string {
	if v == "" || v == "." || v == ".." || strings.Contains(v, "/") || !utf8.ValidString(v) {
		return ""
	}
	for _, r := range v {
		if !unicode.IsPrint(r) || unicode.IsSpace(r) {
			return ""
		}
	}
	return v
}

// splitWords splits the value of a systemd [Install] setting on whitespace
// while unquoting single- and double-quoted words and retaining literal backslashes
// (matching systemd's config_parse_strv: EXTRACT_UNQUOTE | EXTRACT_RETAIN_ESCAPE).
func splitWords(s string) ([]string, bool) {
	var words []string
	i, n := 0, len(s)
	for i < n {
		for i < n && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
			i++
		}
		if i >= n {
			break
		}
		var b strings.Builder
		var quote byte
		for i < n {
			c := s[i]
			if quote != 0 {
				if c == quote {
					quote = 0
					i++
					continue
				}
				b.WriteByte(c)
				i++
				continue
			}
			if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
				break
			}
			if c == '"' || c == '\'' {
				quote = c
				i++
				continue
			}
			b.WriteByte(c)
			i++
		}
		if quote != 0 {
			return nil, false
		}
		words = append(words, b.String())
	}
	return words, true
}

// Groups returns the groups user belongs to. Group names from a directory
// service can hold spaces, so they are read NUL-separated.
func Groups(user string) (map[string]bool, error) {
	if err := rejectOptionNames("user", []string{user}); err != nil {
		return nil, err
	}
	out, err := output("id", "-nGz", "--", user)
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	for g := range strings.SplitSeq(strings.TrimSuffix(out, "\n"), "\x00") {
		if g != "" {
			set[g] = true // as is: a name with odd spaces is refused, not changed
		}
	}
	return set, nil
}

// Home returns the home directory in the passwd entry of uid, which the caller
// can't set as it can $HOME. getent also finds accounts of directory services.
func Home(uid int) (string, error) {
	out, err := output("getent", "passwd", strconv.Itoa(uid))
	if err != nil {
		return "", err
	}
	fields := strings.Split(strings.TrimSpace(out), ":")
	if len(fields) != 7 {
		return "", fmt.Errorf("getent passwd %d: unexpected output %q", uid, out)
	}
	return fields[5], nil
}

// PrimaryGroup returns user's primary group.
func PrimaryGroup(user string) (string, error) {
	if err := rejectOptionNames("user", []string{user}); err != nil {
		return "", err
	}
	out, err := output("id", "-gn", "--", user)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(out, "\n"), nil
}
