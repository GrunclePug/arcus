// Package cli implements the arcus commands.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	iofs "io/fs"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/grunclepug/arcus/internal/config"
	"github.com/grunclepug/arcus/internal/history"
	"github.com/grunclepug/arcus/internal/layer"
	"github.com/grunclepug/arcus/internal/module"
	"github.com/grunclepug/arcus/internal/plan"
	"github.com/grunclepug/arcus/internal/profile"
	"github.com/grunclepug/arcus/internal/state"
	"github.com/grunclepug/arcus/internal/system"
	"github.com/grunclepug/rig/flock"
	"github.com/grunclepug/rig/tty"
)

const usage = `usage: arcus <command> [flags] [arguments]

  ls                       list profiles and modules: status, stack rank, files
  status [--json]          show machine summary: dot, modules, plan, doctor, history
  plan [name...]           show what apply (or on <name...>) would do
  on <name>                turn a module or profile on; record it in the host file
  off [-f] <name>          turn a module or profile off; remove it from the host file
  apply [-f]               make the system match the host file
  doctor [--fix]           check state, ledgers and deployed files; --fix applies safe repairs
  new [--unlisted] <name>  create a user module; --unlisted lists what no module that's on lists
  rm <name>                delete a user module that is off
  mv <old> <new>           rename a user module
  rebuild <package...>     build and reinstall own builds even if their recipes didn't change
  clean                    remove packages no module lists; mark the rest's install reasons
  machine                  write this machine's module (kernel, bootloader, filesystems, swap)
  claim                    manage this machine's system state from this account and home
  update                   replace arcus with the latest release from GitHub
  history [count]          list the latest entries of the state history
  rollback [-f] <entry>    put the host file's lists back as of an entry and apply them
  --version                print the version

Flags (before arguments, or anywhere for on and off):
  -y                       don't ask for confirmation
  --yes-to-routine         apply: ask only about a plan for which Enter isn't a yes
  -n                       only show the plan
  -f                       off: also turn off modules that require it; off, apply, rollback:
                        move files edited since deployment aside to <dir>/.arcus/<file>/foreign
  --json                   machine-readable output (status; apply/on/off/rollback with -n)
  --probe-sudo             status: check passwordless sudo for root stages
  --plan-hash <sha256>     refuse execution if the live plan differs from the reviewed JSON plan
  --non-interactive        run unattended (implies -y; requires --plan-hash or --safe-dot-rev)
  --safe-dot-rev <sha1> apply: allow routine unattended changes from a clean dotfiles commit

arcus runs as your user and asks sudo for the root steps.
`

// app carries one invocation. Tests build it with a root prefix, fake
// tools on PATH and an in-process sudo.
type app struct {
	ctx            context.Context
	stdin          io.Reader
	stdout, stderr io.Writer
	root           string // root prefix, "/" outside tests
	euid           int
	uid            int  // the real uid: the owner the history must have
	sudoUID        int  // positive SUDO_UID when parsed in exec-system; 0 when unset
	history        bool // git is on PATH: the state history is on
	getenv         func(string) string
	hostname       func() (string, error)
	// sudo runs "arcus exec-system <args>" as root.
	sudo func(args []string) error
	// sudoProbe verifies passwordless sudo for a root stage without modifying state.
	sudoProbe func(stage plan.Stage) error
	// exe returns the path of the running binary, which update replaces.
	exe          func() (string, error)
	version      string // the running version, "dev" unless built by make
	updateClient *http.Client
	releases     string // the latest-release URL; empty skips doctor's check

	user       string // the main user's login name
	paths      config.Paths
	cfg        *config.Config
	modules    module.Set
	profiles   profile.Set
	packages   system.Packages
	rebuild    []string             // own builds to build again even if unchanged
	stagedPkgs map[stagedPkg]string // root stage 6: {pkg, recipe} -> root-owned staged archive path

	subject        string      // the history entry's subject: the command line
	userLock       *flock.Lock // the exclusive user lock, which git children inherit
	rec            recorder
	confirmHost    bool     // rollback: a host file change alone is confirmed too
	recreateHost   bool     // rollback: the host file is missing and is saved anyway
	nonInteractive bool     // --non-interactive: sudo -n, closed stdin, EPIPE-draining output
	noLocalExec    bool     // skip makepkg --printsrcinfo during read/preview/non-interactive plans
	actionName     string   // apply | on | off | rollback (bound into PlanDigest)
	actionTarget   string   // target module/profile or rollback ref for JSON output
	rollbackRev    string   // full 40-char commit hash for rollback (bound into PlanDigest)
	hostChanges    []string // structured host.toml change lines for JSON preview
	terminal       bool     // questions show up on a terminal and are answered there, so Enter can be an answer
	showAlong      bool     // plans look up what comes along with installs and builds
	unknownAlong   bool     // the plan can't tell that

	// crashHook, when set, runs between the individual changes of mv, in the
	// layers too. Tests panic from it to simulate a crash at that point.
	crashHook func()
}

func (a *app) crashPoint() {
	if a.crashHook != nil {
		a.crashHook()
	}
}

// Run runs one arcus command; version is the running arcus's.
func Run(ctx context.Context, version string, args []string) error {
	if len(args) > 0 && args[0] == "exec-system" && os.Geteuid() == 0 {
		scrubRootEnv()
	}
	a := &app{
		ctx:   ctx,
		stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr,
		root:     "/",
		euid:     os.Geteuid(),
		uid:      os.Getuid(),
		history:  history.Available(),
		getenv:   os.Getenv,
		hostname: os.Hostname,
		exe:      os.Executable,
		version:  version,
		releases: Releases,
		terminal: tty.IsTerminal(os.Stdin) && tty.IsTerminal(os.Stdout),
	}
	a.sudo = a.execSudo
	a.sudoProbe = a.execSudoProbe
	return a.run(args)
}

func (a *app) run(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(a.stderr, usage)
		return errors.New("no command given")
	}
	cmd, args := args[0], args[1:]
	a.subject = subjectOf(append([]string{cmd}, args...))

	if cmd == "exec-system" {
		return a.execSystem(args)
	}
	if a.euid == 0 {
		return errors.New("don't run arcus as root; it runs as your user and asks sudo for the root steps")
	}
	u, err := user.Current()
	if err != nil {
		return fmt.Errorf("looking up the current user: %w", err)
	}
	a.user = u.Username

	err = a.runUserCommand(cmd, args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	return err
}

func (a *app) runUserCommand(cmd string, args []string) error {
	switch cmd {
	case "ls":
		return a.cmdLs(args)
	case "status":
		return a.cmdStatus(args)
	case "plan":
		return a.cmdPlan(args)
	case "on":
		return a.cmdOn(args)
	case "off":
		return a.cmdOff(args)
	case "apply":
		return a.cmdApply(args)
	case "doctor":
		return a.cmdDoctor(args)
	case "new":
		return a.cmdNew(args)
	case "rm":
		return a.cmdRm(args)
	case "mv":
		return a.cmdMv(args)
	case "rebuild":
		return a.cmdRebuild(args)
	case "clean":
		return a.cmdClean(args)
	case "machine":
		return a.cmdMachine(args)
	case "claim":
		return a.cmdClaim(args)
	case "update":
		return a.cmdUpdate(args)
	case "history":
		return a.cmdHistory(args)
	case "rollback":
		return a.cmdRollback(args)
	case "help", "-h", "-help", "--help":
		fmt.Fprint(a.stdout, usage)
		return nil
	}
	fmt.Fprint(a.stderr, usage)
	return fmt.Errorf("unknown command %q", cmd)
}

// opts are the flags shared by the commands.
type opts struct {
	yes, dry, force, fix           bool
	routine                        bool // apply: -y, but only for a plan without surprises
	jsonOut, nonInteractive, probe bool
	planHash, safeDotRev           string
}

// flags returns a flag set with -y and -n for changing commands and -f when
// force is wanted.
func (a *app) flags(name string, o *opts, changing, force bool) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	fs.Usage = func() {
		fmt.Fprintf(a.stderr, "Usage of arcus %s:\n", name)
		var defaults strings.Builder
		fs.SetOutput(&defaults)
		fs.PrintDefaults()
		fs.SetOutput(a.stderr)
		for line := range strings.Lines(defaults.String()) {
			if rest, ok := strings.CutPrefix(line, "  -"); ok && strings.IndexAny(rest, " \t\n") > 1 {
				line = "  -" + strings.TrimPrefix(line, "  ")
			}
			fmt.Fprint(a.stderr, line)
		}
	}
	if changing {
		fs.BoolVar(&o.yes, "y", false, "don't ask for confirmation")
		fs.BoolVar(&o.dry, "n", false, "only show the plan")
	}
	if force {
		fs.BoolVar(&o.force, "f", false, "force (see 'arcus help')")
	}
	return fs
}

// addRemoteFlags registers --json, --plan-hash and --non-interactive on
// apply, on, off and rollback.
func addRemoteFlags(fs *flag.FlagSet, o *opts) {
	fs.BoolVar(&o.jsonOut, "json", false, "emit machine-readable JSON (requires -n)")
	fs.StringVar(&o.planHash, "plan-hash", "", "require the live plan digest to match this SHA-256")
	requires := "--plan-hash"
	if fs.Name() == "apply" {
		requires += " or --safe-dot-rev"
	}
	fs.BoolVar(&o.nonInteractive, "non-interactive", false, "run unattended (implies -y, requires "+requires+")")
}

// resolvePaths derives arcus's user and system paths from HOME without reading
// config or module manifests yet, so the user lock can be taken before scanning.
func (a *app) resolvePaths() (config.Paths, error) {
	home := a.getenv("HOME")
	if !filepath.IsAbs(home) {
		return config.Paths{}, errors.New("HOME must be set to an absolute path")
	}
	return config.UserPaths(home, a.root, a.getenv)
}

// load resolves the paths and loads config.toml and every module.
func (a *app) load(o *opts) error {
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	return a.loadPaths(paths)
}

func (a *app) loadPaths(paths config.Paths) error {
	packages, err := system.DetectPackages(a.root)
	if err != nil {
		return err
	}
	arch := packages.Name() == state.Pacman
	cfg, err := config.LoadForHost(filepath.Join(paths.Config, "config.toml"), paths.Home, arch)
	if err != nil {
		return err
	}
	modules, err := module.Scan(paths.ModuleDirs(cfg)...)
	if err != nil {
		return err
	}
	profiles, err := profile.Scan(filepath.Join(paths.Config, "profiles"))
	if err != nil {
		return err
	}
	// One namespace, so `arcus on <name>` is never ambiguous.
	for name := range profiles {
		if modules[name] != nil {
			return fmt.Errorf("%q is both a module (%s) and a profile (%s); rename one", name, modules[name].Dir, profiles[name].Path)
		}
	}
	a.paths, a.cfg, a.modules, a.profiles = paths, cfg, modules, profiles
	a.packages = packages
	return nil
}

// hostPath returns the host file. Before 0.2.0 it was
// hosts/<hostname>.toml in the config directory; one left there is refused
// with the command that moves it, so on doesn't start a new, empty one.
func (a *app) hostPath() (string, error) {
	path := a.paths.HostFile()
	if _, err := os.Stat(path); !errors.Is(err, iofs.ErrNotExist) {
		return path, nil
	}
	name, err := a.hostname()
	if err != nil {
		return path, nil
	}
	old := filepath.Join(a.paths.Config, "hosts", name+".toml")
	if _, err := os.Stat(old); err == nil {
		return "", fmt.Errorf("the host file moved out of the config directory; move it with: mkdir -p %s && mv %s %s", filepath.Dir(path), old, path)
	}
	return path, nil
}

// half is the user or the system half: its state directory and layer.
type half struct {
	name  string
	dir   string
	layer *layer.Stacker
	kinds []string     // ownership kinds of this half that doctor prunes
	owner *state.Owner // on the root side: the owner to record, if it isn't yet
}

func (h *half) statePath() string { return filepath.Join(h.dir, "state.json") }

func (h *half) loadState() (*state.State, error) {
	st, err := state.Load(h.statePath())
	if err == nil && h.owner != nil {
		st.Owner = h.owner
	}
	return st, err
}

// saveOwner records a new owner. It comes right before the first change, when
// nothing can refuse the run any more.
func (h *half) saveOwner() error {
	if h.owner == nil {
		return nil
	}
	st, err := h.loadState()
	if err != nil {
		return err
	}
	return st.Save(h.statePath())
}

// lock takes the half's lock. An exclusive lock creates the state directory.
func (h *half) lock(exclusive bool) (*flock.Lock, error) {
	if exclusive {
		if err := os.MkdirAll(h.dir, 0o755); err != nil {
			return nil, fmt.Errorf("creating %s: %w", h.dir, err)
		}
	}
	return state.AcquireLock(filepath.Join(h.dir, ".lock"), exclusive)
}

func (a *app) dirs() map[string]string {
	dirs := make(map[string]string, len(a.modules))
	for name, m := range a.modules {
		dirs[name] = m.Dir
	}
	return dirs
}

func (a *app) userHalf() *half {
	st := layer.NewHome(a.paths.Home, a.paths.UserState, a.dirs())
	st.CrashHook = a.crashHook
	st.ProtectedDirs = []string{a.paths.Config, a.paths.Cache}
	if a.cfg != nil {
		st.ProtectedDirs = append(st.ProtectedDirs, a.paths.ModuleDirs(a.cfg)...)
	}
	st.CopyDirs = []string{
		filepath.Join(a.paths.XDG.Config, "systemd/user"),
		filepath.Join(a.paths.XDG.Data, "systemd/user"),
	}
	// A link would let a new key in as soon as the dotfiles are pulled.
	st.CopyFiles = []string{
		filepath.Join(a.paths.Home, ".ssh/authorized_keys"),
		filepath.Join(a.paths.Home, ".ssh/authorized_keys2"),
	}
	return &half{
		name:  "user",
		dir:   a.paths.UserState,
		layer: st,
		// Not AppImages: one that changed isn't gone, and its record is
		// what tells arcus it may still act on it.
		kinds: []string{state.AUR, state.UserUnits, state.HomeDirs, state.HomeLinks},
	}
}

func (a *app) systemHalf() *half {
	st := layer.NewSystem(a.root, a.paths.SystemState, a.dirs())
	st.CrashHook = a.crashHook
	st.ProtectedDirs = []string{a.paths.Machine}
	if a.cfg != nil {
		st.ProtectedDirs = append(st.ProtectedDirs, a.paths.ModuleDirs(a.cfg)...)
	}
	if a.exe != nil {
		if exe, err := a.exe(); err == nil && exe != "" {
			st.ProtectedFiles = append(st.ProtectedFiles, exe)
			if real, err := filepath.EvalSymlinks(exe); err == nil && real != "" && real != exe {
				st.ProtectedFiles = append(st.ProtectedFiles, real)
			}
		}
	}
	if a.euid == 0 && a.sudoUID > 0 {
		wantUID := a.sudoUID
		st.SourceReadable = func(path string, info os.FileInfo) error {
			if info.Mode().Perm()&0o004 != 0 {
				return nil
			}
			if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) == wantUID {
				return nil
			}
			return fmt.Errorf("%s: not owned by invoking user (uid %d) or world-readable; fix ownership or permissions before deploying", path, wantUID)
		}
	}
	return &half{
		name:  "system",
		dir:   a.paths.SystemState,
		layer: st,
		kinds: []string{a.packages.Name(), state.Local, state.SystemUnits, state.Groups},
	}
}

// execSudo runs this binary's exec-system through sudo with the terminal
// attached. sudo passes a terminal Ctrl-C on to it. In --non-interactive mode
// it passes -n, detaches stdin, and wraps stdout/stderr in EPIPE-draining
// writers so a dropped SSH session cannot kill an in-flight package manager.
func (a *app) execSudo(args []string) error {
	exe, err := a.binaryPath()
	if err != nil {
		return err
	}
	sudoBin := "/usr/bin/sudo"
	if _, err := os.Stat(sudoBin); err != nil {
		sudoBin = "sudo"
	}
	var sudoArgs []string
	if a.nonInteractive {
		sudoArgs = append(sudoArgs, "-n")
	}
	sudoArgs = append(sudoArgs, "--", exe, "exec-system")
	sudoArgs = append(sudoArgs, args...)
	cmd := exec.Command(sudoBin, sudoArgs...)
	if a.nonInteractive {
		cmd.Stdin = nil
		cmd.Stdout = system.NewDrainWriter(a.stdout)
		cmd.Stderr = system.NewDrainWriter(a.stderr)
		cmd.WaitDelay = 5 * time.Second
	} else {
		cmd.Stdin, cmd.Stdout, cmd.Stderr = a.stdin, a.stdout, a.stderr
	}
	if err := cmd.Run(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		return err
	}
	return nil
}

// execSudoProbe verifies passwordless sudo for root stage execution without
// acquiring locks or touching disk.
func (a *app) execSudoProbe(stage plan.Stage) error {
	exe, err := a.binaryPath()
	if err != nil {
		return err
	}
	sudoBin := "/usr/bin/sudo"
	if _, err := os.Stat(sudoBin); err != nil {
		sudoBin = "sudo"
	}
	args := append([]string{"-n", "--", exe, "exec-system"}, rootProbeArgs(stage)...)
	cmd := exec.Command(sudoBin, args...)
	cmd.Stdin = nil
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("passwordless sudo probe failed for %s stage: %w", stage.Name(), err)
	}
	return nil
}

func (a *app) binaryPath() (string, error) {
	if a.exe == nil {
		return os.Executable()
	}
	exe, err := a.exe()
	if err != nil {
		return "", fmt.Errorf("locating the arcus binary: %w", err)
	}
	return exe, nil
}

// proceed asks whether to go on with a plan. Enter is a yes, unless there are
// surprises, which it names (see plan.Surprises).
func (a *app) proceed(surprises []string) bool {
	question := "Proceed?"
	if n := len(surprises); n > 1 {
		question = fmt.Sprintf("This %s and %s. Proceed?", strings.Join(surprises[:n-1], ", "), surprises[n-1])
	} else if n == 1 {
		question = fmt.Sprintf("This %s. Proceed?", surprises[0])
	}
	return a.confirm(question, len(surprises) == 0)
}

// confirm asks a yes/no question. enter is what Enter answers, but only on a
// terminal, and an Enter from before the question doesn't count: elsewhere, and
// at the end of the input, it takes a typed yes. It reads one byte at a time so
// nothing meant for a later prompt (pacman, sudo) is swallowed by a buffer, and
// it gives up when the context is cancelled: arcus traps Ctrl-C, so the prompt
// must not wait for Enter after one.
func (a *app) confirm(question string, enter bool) bool {
	enter = enter && a.terminal
	keys := "[y/N]"
	if enter {
		keys = "[Y/n]"
	}
	a.dropTyped()
	fmt.Fprintf(a.stdout, "%s %s ", question, keys)
	answer := make(chan string, 1)
	go func() {
		var line []byte
		b := make([]byte, 1)
		for {
			n, err := a.stdin.Read(b)
			if n == 1 && b[0] != '\n' {
				line = append(line, b[0])
				continue
			}
			if n == 1 {
				if len(line) == 0 && enter {
					line = []byte("y")
				}
				break
			}
			if err != nil {
				break
			}
		}
		answer <- strings.ToLower(strings.TrimSpace(string(line)))
	}()
	select {
	case got := <-answer:
		return got == "y" || got == "yes"
	case <-a.ctx.Done():
		fmt.Fprintln(a.stdout)
		return false
	}
}

// dropTyped throws away what was typed on the terminal and not read yet. It does
// nothing if stdin isn't one.
func (a *app) dropTyped() {
	f, ok := a.stdin.(*os.File)
	if !ok {
		return
	}
	const tcflsh, tciflush = 0x540b, 0
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), tcflsh, tciflush)
}
