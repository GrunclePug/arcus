package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/grunclepug/arcus/internal/config"
	"github.com/grunclepug/arcus/internal/machine"
	"github.com/grunclepug/arcus/internal/module"
	"github.com/grunclepug/arcus/internal/plan"
	"github.com/grunclepug/arcus/internal/state"
	"github.com/grunclepug/arcus/internal/system"
	"github.com/grunclepug/rig/execsys"
	"github.com/grunclepug/rig/selfupdate"
	"github.com/grunclepug/rig/tty"
)

// Keep the privileged search path limited to system tool directories.
const rootPath = "/usr/sbin:/usr/bin:/sbin:/bin"

func scrubRootEnv() {
	execsys.ScrubEnv("SUDO_GID", "TERM", "TZ", "NO_COLOR",
		"http_proxy", "https_proxy", "ftp_proxy", "all_proxy", "no_proxy",
		"HTTP_PROXY", "HTTPS_PROXY", "FTP_PROXY", "ALL_PROXY", "NO_PROXY")
	_ = os.Setenv("PATH", rootPath)
}

// The operation prefix is matched by sudoers on unattended hosts.
var rootProtocol = execsys.Spec{
	Protocol:  "1",
	ProtoFlag: "--proto",
	OpFlag:    "--op",
	Ops: map[string]execsys.OpMode{
		"stage": execsys.OpOperands, "claim": execsys.OpOperands,
		"clean": execsys.OpOperands, "doctor": execsys.OpOperands,
		"machine": execsys.OpOperands, "mv": execsys.OpOperands,
		"update": execsys.OpOperands,
	},
}

func rootArgs(op string, operands ...string) []string {
	args := []string{rootProtocol.ProtoFlag, rootProtocol.Protocol, rootProtocol.OpFlag, op, "--"}
	return append(args, operands...)
}

func parseRootStage(arg string) (plan.Stage, error) {
	n, err := strconv.Atoi(arg)
	stage := plan.Stage(n)
	if err != nil || !stage.Root() || strconv.Itoa(n) != arg {
		return 0, fmt.Errorf("exec-system: %q is not a root stage", arg)
	}
	return stage, nil
}

// execSystem recomputes the system half from the confirmed inputs and
// verifies the plan hash before executing a root stage.
func (a *app) execSystem(args []string) error {
	sudoUser := a.getenv("SUDO_USER")
	if a.euid != 0 || sudoUser == "" {
		return errors.New("exec-system is internal; arcus runs it through sudo")
	}
	if !execsys.ValidUsername(sudoUser) {
		return fmt.Errorf("exec-system: invalid SUDO_USER %q", sudoUser)
	}
	a.user = sudoUser
	a.sudoUID = 0
	if raw := a.getenv("SUDO_UID"); raw != "" {
		uid, err := strconv.ParseUint(raw, 10, 32)
		if err != nil || uid == 0 {
			return fmt.Errorf("exec-system: invalid SUDO_UID %q", raw)
		}
		a.sudoUID = int(uid)
	} else if os.Geteuid() == 0 {
		return errors.New("exec-system: missing SUDO_UID")
	}
	cmd, err := rootProtocol.Parse(args)
	if err != nil {
		return fmt.Errorf("exec-system: %w", err)
	}
	args = cmd.Operands
	switch cmd.Op {
	case "update":
		if len(args) != 2 || !selfupdate.IsSHA256Hex(args[0]) || !filepath.IsAbs(args[1]) {
			return errors.New("exec-system update: want <sha256> <absolute file>")
		}
		return a.installUpdate(args[0], args[1])
	case "stage":
		return a.execRootStage(args)
	}

	want := map[string]int{"claim": 3, "doctor": 3, "machine": 4, "mv": 7, "clean": 4}[cmd.Op]
	if len(args) < want || (cmd.Op != "clean" && len(args) != want) {
		return fmt.Errorf("exec-system %s: invalid operand count", cmd.Op)
	}
	if err := a.loadRootPaths(args[0], args[1], "", args[2]); err != nil {
		return err
	}
	h := a.systemHalf()
	lock, err := h.lock(true)
	if err != nil {
		return err
	}
	defer lock.Close()
	if cmd.Op == "claim" {
		owner := a.runOwner()
		h.owner = &owner
		return h.saveOwner()
	}
	if err := a.checkRootOwner(h); err != nil {
		return err
	}
	switch cmd.Op {
	case "doctor":
		st, err := h.loadState()
		if err != nil {
			return err
		}
		if err := h.saveOwner(); err != nil {
			return err
		}
		r := &report{w: a.stdout, ctx: a.ctx}
		fmt.Fprintln(a.stdout, "System half:")
		a.doctorHalf(h, st, true, r)
		return r.err()
	case "machine":
		return a.writeMachine(h, args[3])
	case "mv":
		oldName, newName, oldDir, newDir := args[3], args[4], args[5], args[6]
		m := a.modules[oldName]
		if m == nil {
			return fmt.Errorf("exec-system mv: unknown module %q", oldName)
		}
		if filepath.Dir(m.Dir) == a.paths.Machine {
			return fmt.Errorf("exec-system mv: %q is under the machine module directory", oldName)
		}
		if a.modules[newName] != nil || a.profiles[newName] != nil {
			return fmt.Errorf("exec-system mv: %q already exists", newName)
		}
		if oldDir != m.Dir {
			return fmt.Errorf("exec-system mv: old directory %q does not match module %q (%q)", oldDir, oldName, m.Dir)
		}
		if err := a.renameHalf(h, oldName, newName, oldDir, newDir); err != nil {
			return err
		}
		return h.layer.FinishRename()
	case "clean":
		in, err := a.resolvedRootInput(args[4:])
		if err != nil {
			return err
		}
		shown := strings.HasPrefix(args[3], wasShown)
		steps, err := a.clean(in, shown)
		if err != nil {
			return err
		}
		if cleanHash(steps, shown) != args[3] {
			return errors.New("the packages to clean changed since the plan was shown; nothing was done, run the command again")
		}
		if err := h.saveOwner(); err != nil {
			return err
		}
		return a.runClean(steps, shown, &system.Runner{Stdin: a.stdin, Stdout: a.stdout, Stderr: a.stderr, NoConfirm: true})
	}
	return fmt.Errorf("exec-system: unknown operation %q", cmd.Op)
}

func (a *app) loadRootPaths(home, configDir, cacheDir, stateDir string) error {
	for _, dir := range []string{home, configDir, stateDir} {
		if !filepath.IsAbs(dir) {
			return fmt.Errorf("exec-system: %q is not an absolute path", dir)
		}
	}
	paths, err := config.UserPaths(home, a.root, func(string) string { return "" })
	if err != nil {
		return err
	}
	paths.Config, paths.UserState = configDir, stateDir
	if cacheDir != "" {
		if !filepath.IsAbs(cacheDir) {
			return fmt.Errorf("exec-system: %q is not an absolute path", cacheDir)
		}
		paths.Cache = cacheDir
	}
	return a.loadPaths(paths)
}

func (a *app) resolvedRootInput(names []string) (plan.Input, error) {
	in, err := a.input(names)
	if err == nil && !slices.Equal(in.Desired, names) {
		err = errors.New("exec-system: the desired modules must be passed resolved")
	}
	return in, err
}

func (a *app) execRootStage(args []string) error {
	// A check comes before any stage and goes as far as the first change.
	check := args[0] == "check"
	if check {
		args[0] = strconv.Itoa(int(plan.SystemSetup))
	}
	stage, err := parseRootStage(args[0])
	if err != nil {
		return err
	}
	// Probe uses the same stage prefix as execution, so the same sudoers
	// rule can authorize both without approving any maintenance operations.
	if len(args) == 2 && args[1] == "probe" {
		return nil
	}
	// Fixed operands precede the resolved module list: stage, hash, paths,
	// three booleans, and three comma-separated lists that may be empty.
	if len(args) < 12 {
		return errors.New("exec-system stage: missing operands")
	}
	hash := args[1]
	if !selfupdate.IsSHA256Hex(hash) {
		return errors.New("exec-system stage: invalid plan hash")
	}
	for _, value := range args[6:9] {
		if value != "true" && value != "false" {
			return fmt.Errorf("exec-system stage: invalid boolean %q", value)
		}
	}
	force, nonInteractive, safe := args[6] == "true", args[7] == "true", args[8] == "true"
	if safe && force {
		return errors.New("exec-system stage: safe execution cannot be combined with force")
	}
	local, localOK := strings.CutPrefix(args[9], "local=")
	rebuild, rebuildOK := strings.CutPrefix(args[10], "rebuild=")
	shownList, shownOK := strings.CutPrefix(args[11], "shown=")
	if !localOK || !rebuildOK || !shownOK || (stage == plan.LocalPackages) != (local != "") {
		return errors.New("exec-system stage: invalid lists")
	}
	if nonInteractive {
		stop := tty.CatchSIGPIPE()
		defer stop()
	}
	if rebuild != "" {
		a.rebuild = strings.Split(rebuild, ",")
	}
	if err := a.loadRootPaths(args[2], args[3], args[4], args[5]); err != nil {
		return err
	}
	h := a.systemHalf()
	lock, err := h.lock(true)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := a.checkRootOwner(h); err != nil {
		return err
	}
	in, err := a.resolvedRootInput(args[12:])
	if err != nil {
		return err
	}
	var shown []string // see plan.StageHash
	if shownList != "" {
		shown = strings.Split(shownList, ",")
	}
	in.Unwant = []string{}
	for _, n := range shown {
		if link, ok := strings.CutPrefix(n, plan.LinkPrefix); ok {
			in.Unwant = append(in.Unwant, link)
		}
	}
	if stage == plan.SystemSetup {
		in.Enable = append([]string{}, shown...)
	}
	r := &system.Runner{
		Stdin:          a.stdin,
		Stdout:         a.stdout,
		Stderr:         a.stderr,
		NoConfirm:      true,
		NonInteractive: nonInteractive,
	}
	// Checked again under the exclusive lock: another run, with its own user
	// lock, may have been interrupted since this one planned.
	if err := h.layer.CheckInterrupted(); err != nil {
		return err
	}
	var batch []string
	if stage == plan.LocalPackages {
		batch = strings.Split(local, ",")
		stageDir, err := a.stageLocalBatch(in, batch)
		if err != nil {
			return err
		}
		defer os.RemoveAll(stageDir)
	}
	sit, steps, err := a.systemPlan(in, h, stage, batch, nil)
	if err != nil {
		return err
	}
	// The user may not have seen every file. This covers the layers of later
	// stages too, so that the first root stage already refuses.
	if err := h.layer.CheckTeardown(layersOff(steps, sit.State.Modules), sit.State.Modules, force); err != nil {
		return err
	}
	if check {
		steps = plan.Filter(steps, plan.SystemTeardown, plan.SystemSetup)
	} else {
		steps = plan.Filter(steps, stage)
	}
	if plan.StageHash(steps, shown) != hash {
		return errors.New("the root steps changed since the plan was shown; this stage did not run, run the command again")
	}
	if safe {
		// The review before the run had neither of these, so they came up meanwhile.
		for _, s := range steps {
			if len(s.Sensitive) > 0 {
				return fmt.Errorf("needs review: touches sensitive path: %s", strings.Join(s.Sensitive, ", "))
			}
			if s.Op == plan.InstallLocal && len(s.Look) > 0 {
				fmt.Fprintf(a.stderr, "warning: the own build %s, which the plan didn't show\n", strings.Join(s.Look, ", "))
			}
		}
	}
	if err := plan.CheckBatch(sit, steps, a.rebuild); err != nil || check {
		return err
	}
	if err := h.saveOwner(); err != nil {
		return err
	}
	return a.runSteps(h, sit.State, steps, in, r, force)
}

// renameHalf moves a module's layer and records in one half, or finishes
// moving them. The rename stays recorded in the half: the caller ends it with
// FinishRename once nothing else is left to rename.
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
	begun, err := h.layer.LoadRenaming()
	if err != nil {
		return err
	}
	if err := h.layer.CheckRename(oldName, newName, oldDir, newDir, st.Modules); err != nil {
		return err
	}
	if begun == nil && st.Has(newName) {
		return fmt.Errorf("the %s half still records resources of %q; run 'arcus apply' or 'arcus doctor --fix' first", h.name, newName)
	}
	if err := h.saveOwner(); err != nil {
		return err
	}
	if err := h.layer.Rename(oldName, newName, oldDir, newDir, st.Modules); err != nil {
		return fmt.Errorf("renaming the %s layer: %w", h.name, err)
	}
	st.Rename(oldName, newName)
	if err := st.Save(h.statePath()); err != nil {
		return err
	}
	a.crashPoint()
	return nil
}

// hasRecords reports whether a half still records anything for a module.
func hasRecords(h *half, st *state.State, name string) (bool, error) {
	l, err := h.layer.LoadLedger(name)
	return st.Has(name) || l != nil, err
}

// unrenamed reports whether a half still records name and no rename has
// begun in it.
func unrenamed(h *half, name string) (bool, error) {
	if r, err := h.layer.LoadRenaming(); err != nil || r != nil {
		return false, err
	}
	st, err := h.loadState()
	if err != nil {
		return false, err
	}
	return hasRecords(h, st, name)
}
