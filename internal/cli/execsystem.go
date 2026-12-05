package cli

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/grunclepug/arcus/internal/config"
	"github.com/grunclepug/arcus/internal/machine"
	"github.com/grunclepug/arcus/internal/module"
	"github.com/grunclepug/arcus/internal/plan"
	"github.com/grunclepug/arcus/internal/state"
	"github.com/grunclepug/arcus/internal/system"
)

// Login names as useradd accepts them, except a leading digit or dot.
var userNameRegex = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*\$?$`)

// execSystem is the root side of arcus. The user's arcus runs it through
// sudo for one root stage: it recomputes the system half of the plan from
// the same inputs and refuses unless the stage's steps hash to what the user
// confirmed. With -doctor it repairs the system half; with -mv it renames a
// module's system layer and records; with -update it replaces its own binary
// with the release the user's arcus downloaded and verified.
func (a *app) execSystem(args []string) error {
	fs := flag.NewFlagSet("exec-system", flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	stage := fs.Int("stage", 0, "root stage to run")
	hash := fs.String("hash", "", "hash of the confirmed steps")
	home := fs.String("home", "", "the user's home")
	configDir := fs.String("config", "", "the user's arcus config directory")
	cacheDir := fs.String("cache", "", "the user's arcus cache directory (own builds)")
	stateDir := fs.String("state", "", "the user's arcus state directory (the AUR packages it takes over)")
	local := fs.String("local", "", "comma-separated own builds of the install batch (own build install stage)")
	rebuild := fs.String("rebuild", "", "comma-separated own builds to rebuild")
	force := fs.Bool("f", false, "move edited files aside")
	nonInteractive := fs.Bool("non-interactive", false, "unattended root execution")
	safe := fs.Bool("safe", false, "enforce safe-policy allowlist on root steps under exclusive lock")
	probe := fs.Bool("probe", false, "verify passwordless root stage access without changing anything")
	doctor := fs.Bool("doctor", false, "repair the system half")
	mv := fs.Bool("mv", false, "rename: <old> <new> <old dir> <new dir>")
	clean := fs.Bool("clean", false, "run arcus clean")
	writeMachine := fs.Bool("machine", false, "write the machine module")
	update := fs.Bool("update", false, "replace this binary: <file>")
	if err := fs.Parse(args); err != nil {
		return err
	}

	stageSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "stage" {
			stageSet = true
		}
	})
	if stageSet {
		if *update || *doctor || *mv || *clean || *writeMachine {
			return errors.New("exec-system: -stage cannot be combined with maintenance modes")
		}
		if !plan.Stage(*stage).Root() {
			return fmt.Errorf("exec-system: %d is not a root stage", *stage)
		}
	}

	sudoUser := a.getenv("SUDO_USER")
	if a.euid != 0 || sudoUser == "" {
		return errors.New("exec-system is internal; arcus runs it through sudo")
	}
	if !userNameRegex.MatchString(sudoUser) || sudoUser == "root" {
		return fmt.Errorf("exec-system: invalid SUDO_USER %q", sudoUser)
	}
	a.user = sudoUser
	a.sudoUID = 0
	if raw := a.getenv("SUDO_UID"); raw != "" {
		uid, err := strconv.Atoi(raw)
		if err != nil || uid <= 0 {
			return fmt.Errorf("exec-system: invalid SUDO_UID %q", raw)
		}
		a.sudoUID = uid
	} else if os.Geteuid() == 0 {
		return errors.New("exec-system: missing SUDO_UID")
	}
	if *probe {
		if !stageSet || !plan.Stage(*stage).Root() {
			return errors.New("exec-system -probe requires a root -stage")
		}
		if fs.NArg() != 0 {
			return errors.New("exec-system -probe takes no positional arguments")
		}
		return nil
	}
	if *nonInteractive {
		signal.Ignore(syscall.SIGPIPE)
		a.nonInteractive = true
	}
	if *update {
		return a.installUpdate(*hash, fs.Args())
	}
	for _, dir := range []string{*home, *configDir} {
		if !filepath.IsAbs(dir) {
			return fmt.Errorf("exec-system: %q is not an absolute path", dir)
		}
	}
	paths := config.UserPaths(*home, a.root, func(string) string { return "" })
	paths.Config = *configDir
	if *cacheDir != "" {
		if !filepath.IsAbs(*cacheDir) {
			return fmt.Errorf("exec-system: %q is not an absolute path", *cacheDir)
		}
		paths.Cache = *cacheDir
	}
	if *stateDir != "" {
		if !filepath.IsAbs(*stateDir) {
			return fmt.Errorf("exec-system: %q is not an absolute path", *stateDir)
		}
		paths.UserState = *stateDir
	}
	if *rebuild != "" {
		a.rebuild = strings.Split(*rebuild, ",")
	}
	if err := a.loadPaths(paths); err != nil {
		return err
	}

	h := a.systemHalf()
	lock, err := h.lock(true)
	if err != nil {
		return err
	}
	defer lock.Release()

	switch {
	case *doctor:
		st, err := h.loadState()
		if err != nil {
			return err
		}
		r := &report{w: a.stdout, ctx: a.ctx}
		fmt.Fprintln(a.stdout, "System half:")
		a.doctorHalf(h, st, true, r)
		return r.err()
	case *writeMachine:
		return a.writeMachine(*hash)
	case *mv:
		if fs.NArg() != 4 {
			return errors.New("exec-system -mv: want <old> <new> <old dir> <new dir>")
		}
		oldName, newName, oldDir, newDir := fs.Arg(0), fs.Arg(1), fs.Arg(2), fs.Arg(3)
		m := a.modules[oldName]
		if m == nil {
			return fmt.Errorf("exec-system -mv: unknown module %q", oldName)
		}
		if filepath.Dir(m.Dir) == a.paths.Machine {
			return fmt.Errorf("exec-system -mv: %q is under the machine module directory", oldName)
		}
		if a.modules[newName] != nil || a.profiles[newName] != nil {
			return fmt.Errorf("exec-system -mv: %q already exists", newName)
		}
		if oldDir != m.Dir {
			return fmt.Errorf("exec-system -mv: old directory %q does not match module %q (%q)", oldDir, oldName, m.Dir)
		}
		return a.renameHalf(h, oldName, newName, oldDir, newDir)
	}

	in, err := a.input(fs.Args())
	if err != nil {
		return err
	}
	if !slices.Equal(in.Desired, fs.Args()) {
		return errors.New("exec-system: the desired modules must be passed resolved")
	}
	r := &system.Runner{
		Stdin:          a.stdin,
		Stdout:         a.stdout,
		Stderr:         a.stderr,
		NoConfirm:      true,
		NonInteractive: *nonInteractive,
	}
	if *nonInteractive {
		r.Stdin = nil
	}
	if *clean {
		steps, err := a.clean(in)
		if err != nil {
			return err
		}
		if plan.Hash(steps) != *hash {
			return errors.New("the packages to clean changed since the plan was shown; nothing was done, run the command again")
		}
		return a.runClean(steps, r)
	}

	s := plan.Stage(*stage)
	if !s.Root() {
		return fmt.Errorf("exec-system: %d is not a root stage", *stage)
	}
	// Checked again under the exclusive lock: another run, with its own user
	// lock, may have left a hold since this one planned.
	if err := h.layer.CheckHold(); err != nil {
		return err
	}
	var batch []string
	if s == plan.LocalPackages {
		batch = strings.Split(*local, ",")
		stageDir, err := a.stageLocalBatch(in, batch)
		if err != nil {
			return err
		}
		defer os.RemoveAll(stageDir)
	}
	// Root never projects unexecuted AUR removals: SystemTeardown only inspects
	// Adopted (packages being taken over or moving to/from local, all disjoint
	// from AURRemove), and later stages verify the live system.
	sit, steps, err := a.systemPlan(in, h, s, batch, nil)
	if err != nil {
		return err
	}
	if *safe && *force {
		return errors.New("exec-system: -safe cannot be combined with -f")
	}
	steps = plan.Filter(steps, s)
	if *safe {
		if reasons := plan.ReviewReasons(steps, in, a.paths.Home, a.root); len(reasons) > 0 {
			return fmt.Errorf("needs review: %s", strings.Join(reasons, "; "))
		}
	}
	if plan.Hash(steps) != *hash {
		return errors.New("the root steps changed since the plan was shown; nothing was done, run the command again")
	}
	if err := plan.CheckBatch(sit, steps, a.rebuild); err != nil {
		return err
	}
	return a.runSteps(h, sit.State, steps, in, r, *force)
}

// renameHalf moves a module's layer and records in one half.
func (a *app) renameHalf(h *half, oldName, newName, oldDir, newDir string) error {
	for _, name := range []string{oldName, newName} {
		if err := module.ValidateName(name); err != nil {
			return err
		}
		if name == machine.Name {
			return fmt.Errorf("%q is the machine module and cannot be renamed", name)
		}
	}
	for _, dir := range []string{oldDir, newDir} {
		if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
			return fmt.Errorf("invalid module directory %q", dir)
		}
	}
	if newDir != filepath.Join(filepath.Dir(oldDir), newName) {
		return fmt.Errorf("new directory %q does not match %q in %q", newDir, newName, filepath.Dir(oldDir))
	}
	st, err := h.loadState()
	if err != nil {
		return err
	}
	if err := h.layer.CheckRename(oldName, newName, oldDir, newDir, st.Modules); err != nil {
		return err
	}
	if st.Has(newName) {
		return fmt.Errorf("the %s half still records resources of %q; run 'arcus apply' or 'arcus doctor -fix' first", h.name, newName)
	}
	if err := h.layer.Rename(oldName, newName, oldDir, newDir, st.Modules); err != nil {
		return fmt.Errorf("renaming the %s layer (run 'arcus doctor'): %w", h.name, err)
	}
	st.Rename(oldName, newName)
	return st.Save(h.statePath())
}

// hasRecords reports whether a half still records anything for a module.
func hasRecords(h *half, st *state.State, name string) (bool, error) {
	l, err := h.layer.LoadLedger(name)
	return st.Has(name) || l != nil, err
}
