package cli

import (
	"errors"
	"fmt"
	iofs "io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/grunclepug/arcus/internal/appimage"
	"github.com/grunclepug/arcus/internal/history"
	"github.com/grunclepug/arcus/internal/host"
	"github.com/grunclepug/arcus/internal/layer"
	"github.com/grunclepug/arcus/internal/machine"
	"github.com/grunclepug/arcus/internal/module"
	"github.com/grunclepug/arcus/internal/plan"
	"github.com/grunclepug/arcus/internal/profile"
	"github.com/grunclepug/arcus/internal/state"
	"github.com/grunclepug/arcus/internal/system"
	"github.com/grunclepug/rig/flexflag"
	"github.com/grunclepug/rig/selfupdate"
	"github.com/grunclepug/rig/tty"
)

func (a *app) cmdOn(args []string) error {
	var o opts
	fs := a.flags("on", &o, true, false)
	addRemoteFlags(fs, &o)
	if _, err := flexflag.Parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: arcus on [-y] [-n] [--json] [--plan-hash <sha256>] [--non-interactive] <module|profile>")
	}
	name := fs.Arg(0)
	a.actionName, a.actionTarget = "on", name
	return a.change(&o, true, func(f *host.File) error {
		if err := a.swap(f, name, o.jsonOut); err != nil {
			return err
		}
		added, err := a.pick(f, name)
		if err == nil && !added && !o.jsonOut {
			fmt.Fprintf(a.stdout, "%s is already in the host file; applying it.\n", name)
		}
		return err
	})
}

// swap takes out of the host file the modules that conflict with module
// name, such as another theme, so turning name on replaces them; the plan
// shows it and asks as usual. A conflicting module that a profile brings
// in can't be swapped out: the profile has to change.
func (a *app) swap(f *host.File, name string, quiet bool) error {
	m := a.modules[name]
	if m == nil {
		return nil
	}
	selected, via, err := a.profiles.Expand(f.Profiles, f.Modules)
	if err != nil {
		return err
	}
	for _, other := range selected {
		o := a.modules[other]
		if other == name || o == nil || !slices.Contains(m.Conflicts, other) && !slices.Contains(o.Conflicts, name) {
			continue
		}
		if from := via[other]; from != profile.Host {
			return fmt.Errorf("%q conflicts with %q, which profile %q brings in; change the profile", name, other, from)
		}
		f.RemoveModule(other)
		a.hostChanges = append(a.hostChanges, fmt.Sprintf("- module %s (conflicts with %s)", other, name))
		if !quiet {
			fmt.Fprintf(a.stdout, "Swapping %s for %s (they conflict).\n", other, name)
		}
	}
	return nil
}

// pick puts a module or a profile into the host file.
func (a *app) pick(f *host.File, name string) (bool, error) {
	switch {
	case a.profiles[name] != nil:
		return f.AddProfile(name), nil
	case a.modules[name] != nil:
		return f.AddModule(name), nil
	}
	return false, fmt.Errorf("no module or profile named %q", name)
}

func (a *app) cmdOff(args []string) error {
	var o opts
	fs := a.flags("off", &o, true, true)
	addRemoteFlags(fs, &o)
	if _, err := flexflag.Parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: arcus off [-f] [-y] [-n] [--json] [--plan-hash <sha256>] [--non-interactive] <module|profile>")
	}
	name := fs.Arg(0)
	a.actionName, a.actionTarget = "off", name
	return a.change(&o, false, func(f *host.File) error {
		if a.profiles[name] != nil {
			if !f.RemoveProfile(name) {
				return fmt.Errorf("profile %q is not in the host file", name)
			}
			return nil
		}
		return a.offModule(f, name, o.force)
	})
}

// offModule takes a module out of the host file. A module that a profile
// brings in can't be turned off on its own: edit the profile, or turn the
// profile off.
func (a *app) offModule(f *host.File, name string, force bool) error {
	selected, via, err := a.profiles.Expand(f.Profiles, f.Modules)
	if err != nil {
		return err
	}
	desired, err := a.modules.Resolve(selected)
	if err != nil {
		return err
	}
	if !slices.Contains(desired, name) {
		return fmt.Errorf("module %q is not on", name)
	}
	dependents := a.modules.Dependents(name, selected)
	if len(dependents) > 0 && !force {
		return fmt.Errorf("%s require %q; turn them off first, or use -f to turn them off too", strings.Join(dependents, ", "), name)
	}
	for _, m := range append([]string{name}, dependents...) {
		if !slices.Contains(selected, m) {
			continue // only pulled in by requires
		}
		if from := via[m]; from != profile.Host {
			return fmt.Errorf("%q comes from profile %q; remove it from %s, or turn the profile off", m, from, a.profiles[from].Path)
		}
		f.RemoveModule(m)
	}
	if in, err := a.selection(f); err == nil && slices.Contains(in.Desired, name) {
		return fmt.Errorf("module %q is still required by the host file", name)
	}
	return nil
}

func (a *app) cmdApply(args []string) error {
	var o opts
	fs := a.flags("apply", &o, true, true)
	addRemoteFlags(fs, &o)
	fs.StringVar(&o.safeDotRev, "safe-dot-rev", "", "allow unattended apply of routine safe steps at this clean dotfiles commit")
	fs.BoolVar(&o.routine, "yes-to-routine", false, "ask only about a plan for which Enter isn't a yes")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: arcus apply [-f] [-y | --yes-to-routine] [-n] [--json] [--plan-hash <sha256> | --safe-dot-rev <sha1>] [--non-interactive]")
	}
	a.actionName = "apply"
	return a.change(&o, false, nil)
}

// cmdPlan shows what apply would do, or on for the given modules or profiles.
func (a *app) cmdPlan(args []string) error {
	var o opts
	fs := a.flags("plan", &o, false, false)
	if err := fs.Parse(args); err != nil {
		return err
	}
	o.dry = true
	a.actionName = "apply"
	names := fs.Args()
	if len(names) > 0 {
		a.actionName = "on"
	}
	return a.change(&o, len(names) > 0, func(f *host.File) error {
		for _, name := range names {
			if _, err := a.pick(f, name); err != nil {
				return err
			}
		}
		return nil
	})
}

// change is the shared flow of on, off, apply, plan, rebuild and rollback:
// edit the desired set, plan, show, confirm, run, and record the host file
// on success. A missing host file is created only when create is set (on,
// rollback); for apply it would mean turning everything off. Past the
// confirmation, the command gets an entry in the state history.
func (a *app) change(o *opts, create bool, edit func(*host.File) error) (err error) {
	if o.jsonOut && !o.dry {
		return errors.New("--json requires -n on mutating commands")
	}
	if o.planHash != "" && !selfupdate.IsSHA256Hex(o.planHash) {
		return fmt.Errorf("invalid --plan-hash %q (expected 64 lowercase hex characters)", o.planHash)
	}
	if o.safeDotRev != "" {
		if a.actionName != "apply" {
			return errors.New("--safe-dot-rev is only supported on apply")
		}
		if !isHexLen(o.safeDotRev, 40) {
			return fmt.Errorf("invalid --safe-dot-rev %q (expected 40 lowercase hex characters)", o.safeDotRev)
		}
		if !o.nonInteractive {
			return errors.New("--safe-dot-rev requires --non-interactive")
		}
		if o.planHash != "" {
			return errors.New("--safe-dot-rev cannot be combined with --plan-hash")
		}
		if o.force {
			return errors.New("--safe-dot-rev cannot be combined with -f")
		}
		if o.dry || o.jsonOut {
			return errors.New("--safe-dot-rev cannot be combined with -n or --json")
		}
	}
	if o.nonInteractive {
		if o.planHash == "" && o.safeDotRev == "" {
			return errors.New("--non-interactive requires --plan-hash or --safe-dot-rev")
		}
		o.yes = true
		a.nonInteractive = true
		stop := tty.CatchSIGPIPE()
		defer stop()
		if o.planHash != "" {
			a.noLocalExec = true
		}
	}
	if o.jsonOut {
		a.noLocalExec = true
	}
	if a.actionName == "" {
		a.actionName = "apply"
	}

	// Resolve paths before taking the user lock so concurrent manifest edits
	// cannot race between loading and locking.
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	a.paths = paths
	lock, err := a.lockUser(!o.dry)
	if err != nil {
		return err
	}
	defer lock.Close()
	defer func() { a.record(err != nil) }()

	if err := a.loadPaths(paths); err != nil {
		return err
	}
	var dot history.DotStatus
	if o.safeDotRev != "" {
		dot = (history.Git{Euid: a.euid}).DotInfo(a.paths.Config)
		if !dot.Tracked {
			return errors.New("safe-dot-rev requires the arcus config directory to be tracked in git")
		}
		if dot.Dirty {
			return fmt.Errorf("dotfiles repository has uncommitted changes (%s); refusing safe-dot-rev apply", strings.Join(dot.DirtyFiles, ", "))
		}
		if dot.Commit != o.safeDotRev {
			return fmt.Errorf("dotfiles commit mismatch: HEAD is %s, want %s", dot.Commit, o.safeDotRev)
		}
	}
	if len(a.rebuild) > 0 && a.packages.Name() != state.Pacman {
		return errors.New("'arcus rebuild' is only available on Arch")
	}

	path, err := a.hostPath()
	if err != nil {
		return err
	}
	f, err := host.Load(path)
	switch {
	case errors.Is(err, iofs.ErrNotExist) && create:
		f = host.New(path)
	case errors.Is(err, iofs.ErrNotExist):
		return fmt.Errorf("no host file at %s ('arcus on <module>' creates it)", path)
	case err != nil:
		return err
	}

	// Before planning, so plan and -n say so too.
	if err := a.checkInterrupted(); err != nil {
		return err
	}

	beforeProfiles, beforeModules := slices.Clone(f.Profiles), slices.Clone(f.Modules)
	beforeDesired := map[string]bool{}
	if prev, err := a.selection(f); err == nil {
		for _, name := range prev.Desired {
			beforeDesired[name] = true
		}
	}
	if edit != nil {
		if err := edit(f); err != nil {
			return err
		}
	}
	in, err := a.selection(f)
	if err != nil {
		return err
	}
	var notes []string
	// What comes along is looked up for somebody who reads the plan. An
	// unattended run does without.
	a.showAlong = !o.jsonOut && (o.dry || !o.yes)
	steps, err := a.plan(in, o.force, func(n string) { notes = append(notes, n) })
	if err != nil {
		return err
	}
	touched := map[string]bool{}
	for _, s := range steps {
		if s.Module != "" && s.Op != plan.LayerOff && (s.Op != plan.Restack || len(s.Changes) > 0) {
			touched[s.Module] = true
		}
	}
	for _, name := range in.Desired {
		if !beforeDesired[name] || touched[name] {
			if msg := missingHostPackagesNote(in.Modules[name], in.RepositoryKind()); msg != "" {
				notes = append(notes, msg)
			}
		}
	}

	var planDigest, stepsHash string
	if o.jsonOut || o.planHash != "" || o.safeDotRev != "" {
		if o.safeDotRev == "" && a.history {
			dot = (history.Git{Euid: a.euid}).DotInfo(a.paths.Config)
		}
		planDigest, stepsHash, err = a.computePlanDigest(planDigestInput{
			Action:         a.actionName,
			Force:          o.force,
			RecreateHost:   a.recreateHost,
			RollbackRev:    a.rollbackRev,
			BeforeProfiles: beforeProfiles,
			BeforeModules:  beforeModules,
			AfterProfiles:  f.Profiles,
			AfterModules:   f.Modules,
			Dot:            dot,
			Input:          in,
			Steps:          steps,
		})
		if err != nil {
			return err
		}
	}
	var refused error // of a real run
	if slices.ContainsFunc(steps, func(s plan.Step) bool {
		return s.Stage.Root() || s.Stage == plan.AURRemove || s.Stage == plan.AURInstall
	}) {
		refused = a.checkOwner()
	}
	if o.dry && refused != nil {
		notes = append(notes, "only a plan, a real run is refused: "+refused.Error())
	}
	reasons := interactiveReasons(steps)
	reviewReasons := plan.ReviewReasons(steps, in, a.paths.Home, a.root)

	if o.dry && o.jsonOut {
		return a.writeJSON(previewJSON{
			SchemaVersion:       jsonSchemaVersion,
			Action:              a.actionName,
			Target:              a.actionTarget,
			Force:               o.force,
			RollbackRev:         a.rollbackRev,
			PlanHash:            planDigest,
			StepsHash:           stepsHash,
			RequiresInteractive: len(reasons) > 0,
			InteractiveReasons:  reasons,
			ReviewReasons:       reviewReasons,
			Dot:                 dot,
			HostBefore:          hostListsJSON{Profiles: nonNilStrings(beforeProfiles), Modules: nonNilStrings(beforeModules)},
			HostAfter:           hostListsJSON{Profiles: nonNilStrings(f.Profiles), Modules: nonNilStrings(f.Modules)},
			HostChanges:         hostChangeSummary(beforeProfiles, beforeModules, f.Profiles, f.Modules, a.hostChanges),
			Steps:               formatStepsJSON(steps),
			Diffs:               a.collectPlanDiffs(steps),
			Notes:               nonNilStrings(notes),
		})
	}

	a.printPlan(steps)
	for _, n := range notes {
		fmt.Fprintf(a.stdout, "  = %s\n", sanitizeTerminal(n))
	}
	if o.dry {
		return nil
	}
	if refused != nil {
		return refused
	}

	if o.planHash != "" && planDigest != o.planHash {
		return fmt.Errorf("plan hash mismatch: system or dotfiles changed since plan was reviewed (got %s, want %s); nothing was changed", planDigest, o.planHash)
	}
	if o.nonInteractive {
		if len(reasons) > 0 {
			return fmt.Errorf("plan requires an interactive terminal (%s); run locally", strings.Join(reasons, "; "))
		}
		if o.safeDotRev != "" && len(reviewReasons) > 0 {
			return fmt.Errorf("needs review (plan_hash=%s): %s", planDigest, strings.Join(reviewReasons, "; "))
		}
		if err := a.preflightRootStages(steps); err != nil {
			return err
		}
	}

	hostChanged := !slices.Equal(beforeProfiles, f.Profiles) || !slices.Equal(beforeModules, f.Modules) || a.recreateHost
	if len(steps) > 0 || a.confirmHost && hostChanged {
		surprises := plan.Surprises(steps, in, a.paths.Home, a.root)
		if a.unknownAlong {
			surprises = append(surprises, "may bring packages along that it doesn't show")
		}
		if !o.yes && !(o.routine && len(surprises) == 0) && !a.proceed(surprises) {
			return errors.New("cancelled, nothing was changed")
		}
	}
	// Before begin, so that a refused run has no entry in the history.
	if err := a.checkAsRoot(steps, in, o); err != nil {
		return err
	}
	if len(steps) > 0 || hostChanged {
		if err := a.begin(); err != nil {
			return err
		}
	}
	if len(steps) > 0 {
		if err := a.execute(steps, in, o); err != nil {
			return err
		}
		fmt.Fprintln(a.stdout, "Done.")
	}
	if hostChanged {
		if err := f.Save(); err != nil {
			return err
		}
		fmt.Fprintf(a.stdout, "Updated %s.\n", path)
	}
	return nil
}

// checkInterrupted reports a restack or rename that was interrupted in
// either half. It must be sorted out before any layer or module changes.
func (a *app) checkInterrupted() error {
	for _, h := range []*half{a.systemHalf(), a.userHalf()} {
		if err := h.layer.CheckInterrupted(); err != nil {
			return err
		}
	}
	return nil
}

// hostSelection loads this machine's host file and resolves what it selects.
func (a *app) hostSelection(o *opts) (plan.Input, error) {
	path, err := a.hostPath()
	if err != nil {
		return plan.Input{}, err
	}
	f, err := host.Load(path)
	if errors.Is(err, iofs.ErrNotExist) {
		return plan.Input{}, fmt.Errorf("no host file at %s ('arcus on <module>' creates it)", path)
	}
	if err != nil {
		return plan.Input{}, err
	}
	in, err := a.selection(f)
	if err != nil {
		return plan.Input{}, fmt.Errorf("%s: %w", path, err)
	}
	return in, nil
}

// selection expands the host file's profiles and modules and resolves
// their requirements.
func (a *app) selection(f *host.File) (plan.Input, error) {
	selected, _, err := a.profiles.Expand(f.Profiles, f.Modules)
	if err != nil {
		return plan.Input{}, err
	}
	return a.input(selected)
}

// input resolves the requirements of selected modules.
func (a *app) input(selected []string) (plan.Input, error) {
	desired, err := a.modules.Resolve(selected)
	if err != nil {
		if a.packages.Name() == state.Pacman && slices.Contains(selected, machine.Name) && a.modules[machine.Name] == nil {
			return plan.Input{}, fmt.Errorf("%w; 'arcus machine' writes the machine module", err)
		}
		return plan.Input{}, err
	}
	return plan.Input{Desired: desired, Modules: a.modules, Protected: a.cfg.Protected, Repository: a.packages.Name(), Rebuild: a.rebuild}, nil
}

// needs reports whether kind has to be queried: something declares or owns it.
func needs(in plan.Input, st *state.State, kind string) bool {
	if !in.Supports(kind) {
		return false
	}
	if len(st.Owned[kind]) > 0 {
		return true
	}
	for _, names := range in.Declares(kind) {
		if len(names) > 0 {
			return true
		}
	}
	return false
}

// present queries what of kind is on the system right now.
func (a *app) present(kind string) (map[string]bool, error) {
	switch kind {
	case state.Pacman, state.Apt, state.AUR, state.Local:
		return a.packages.Installed()
	case state.SystemUnits, state.UserUnits:
		direct, indirectAll, _, err := a.enabledUnits(kind == state.UserUnits, nil)
		if err != nil {
			return nil, err
		}
		maps.Copy(direct, indirectAll)
		return direct, nil
	case state.Groups:
		return system.Groups(a.user)
	case state.HomeDirs:
		return a.homeDirs()
	case state.HomeLinks:
		return a.homeLinks()
	case state.HomeAppImages:
		// Every recorded AppImage counts as present, so one that changed is
		// handed over rather than dropped; the plan sorts out which go.
		return nil, nil
	}
	return nil, fmt.Errorf("unknown kind %q", kind)
}

// homeDirs reports which of the home directories that a module lists or
// the user half records exist.
func (a *app) homeDirs() (map[string]bool, error) {
	st, err := a.userHalf().loadState()
	if err != nil {
		return nil, err
	}
	var names []string
	for _, m := range a.modules {
		names = append(names, m.Dirs...)
	}
	for _, owned := range st.Owned[state.HomeDirs] {
		names = append(names, owned...)
	}
	present := map[string]bool{}
	for _, n := range names {
		if info, err := os.Stat(filepath.Join(a.paths.Home, n)); err == nil && info.IsDir() {
			present[n] = true
		}
	}
	return present, nil
}

// homeLinks reports which of the home links that a module lists or the
// user half records exist and point at their target.
func (a *app) homeLinks() (map[string]bool, error) {
	st, err := a.userHalf().loadState()
	if err != nil {
		return nil, err
	}
	var names []string
	for _, m := range a.modules {
		names = append(names, m.LinkNames()...)
	}
	for _, owned := range st.Owned[state.HomeLinks] {
		names = append(names, owned...)
	}
	present := map[string]bool{}
	for _, n := range names {
		p, target, ok := module.SplitLink(n)
		if !ok {
			continue
		}
		if got, err := os.Readlink(filepath.Join(a.paths.Home, p)); err == nil && got == filepath.Join(a.paths.Home, target) {
			present[n] = true
		}
	}
	return present, nil
}

// presentForRemoval queries what of kind still has state on the system to undo
// or hand over. For units, this includes Also=-only wrappers with at least one
// directly enabled target so turning off or pruning a partially disabled
// wrapper does not orphan its remaining targets.
func (a *app) presentForRemoval(kind string) (map[string]bool, error) {
	if kind == state.SystemUnits || kind == state.UserUnits {
		direct, _, indirectAny, err := a.enabledUnits(kind == state.UserUnits, nil)
		if err != nil {
			return nil, err
		}
		maps.Copy(direct, indirectAny)
		return direct, nil
	}
	return a.present(kind)
}

// enabledUnits returns directly enabled units and Also=-only units (among
// those declared by loaded modules or recorded in state): indirectAll holds
// those with every installable Also= target enabled, and indirectAny holds
// those with at least one installable Also= target enabled. A recorded system
// unit that isn't enabled directly is also in indirectAny if only root can tell
// (see system.RootOnly), so turning its module off disables it either way.
func (a *app) enabledUnits(user bool, st *state.State) (direct, indirectAll, indirectAny map[string]bool, err error) {
	kind := state.SystemUnits
	if user {
		kind = state.UserUnits
	}
	if st == nil {
		h := a.systemHalf()
		if user {
			h = a.userHalf()
		}
		if st, err = h.loadState(); err != nil {
			return nil, nil, nil, err
		}
	}
	dirs := a.unitDirs(user)
	direct, err = system.EnabledUnits(a.root, dirs)
	if err != nil {
		return nil, nil, nil, err
	}
	var candidates []string
	for _, m := range a.modules {
		if user {
			candidates = append(candidates, m.Units.User...)
		} else {
			candidates = append(candidates, m.Units.System...)
		}
	}
	for _, owned := range st.Owned[kind] {
		candidates = append(candidates, owned...)
	}
	indirectAll, indirectAny, err = system.IndirectEnabled(a.root, dirs, direct, candidates)
	if err != nil {
		return nil, nil, nil, err
	}
	if !user {
		for _, owned := range st.Owned[kind] {
			for _, u := range owned {
				hidden, err := system.RootOnly(a.root, dirs, u)
				if err != nil {
					return nil, nil, nil, err
				}
				if hidden && !direct[u] {
					indirectAny[u] = true
				}
			}
		}
	}
	return direct, indirectAll, indirectAny, nil
}

// situation loads a half's state and queries what its plan depends on.
func (a *app) situation(in plan.Input, h *half) (plan.Half, error) {
	st, err := h.loadState()
	if err != nil {
		return plan.Half{}, err
	}
	s := plan.Half{State: st, Layer: h.layer}
	records := []*state.State{st}
	if h.name == "system" && in.Supports(state.AUR) {
		if s.User, err = a.userHalf().loadState(); err != nil {
			return plan.Half{}, err
		}
		records = append(records, s.User)
	}
	// Each query runs only if one of its kinds is declared or owned.
	// System includes AUR, whose packages root marks before the user half
	// takes them over or removes others. The user half includes what root
	// installs, as that can bring the file of a user unit.
	type query struct {
		kinds []string
		into  *map[string]bool
	}
	packages := []string{in.RepositoryKind(), state.Local, state.AUR}
	queries := []query{{packages, &s.Installed},
		{[]string{state.HomeDirs}, &s.Dirs}, {[]string{state.HomeLinks}, &s.Links}}
	if h.name == "system" {
		queries = []query{{packages, &s.Installed},
			{[]string{state.Groups}, &s.Groups}}
	}
	for _, q := range queries {
		if !slices.ContainsFunc(q.kinds, func(k string) bool {
			return slices.ContainsFunc(records, func(st *state.State) bool { return needs(in, st, k) })
		}) {
			continue
		}
		m, err := a.present(q.kinds[0])
		if err != nil {
			return plan.Half{}, err
		}
		*q.into = m
	}
	unitKind, user := state.UserUnits, true
	if h.name == "system" {
		unitKind, user = state.SystemUnits, false
	}
	var directUnits, removalUnits map[string]bool
	if needs(in, st, unitKind) {
		var indirectAll map[string]bool
		directUnits, indirectAll, s.UnitIndirect, err = a.enabledUnits(user, st)
		if err != nil {
			return plan.Half{}, err
		}
		s.Units = maps.Clone(directUnits)
		if s.Units == nil {
			s.Units = map[string]bool{}
		}
		maps.Copy(s.Units, indirectAll)
		if !user {
			// What only root can tell counts as not enabled for root too, so
			// that both plan to enable it. Doing so again is harmless.
			for u := range indirectAll {
				hidden, err := system.RootOnly(a.root, a.unitDirs(user), u)
				if err != nil {
					return plan.Half{}, err
				}
				if hidden {
					delete(s.Units, u)
				}
			}
		}
		removalUnits = maps.Clone(directUnits)
		if removalUnits == nil {
			removalUnits = map[string]bool{}
		}
		maps.Copy(removalUnits, s.UnitIndirect)
		if err := a.unitFiles(in, &s, unitKind, a.unitDirs(user), directUnits); err != nil {
			return plan.Half{}, err
		}
	}
	// What needs the packages this plan removes, and what goes along.
	if slices.ContainsFunc(records, func(st *state.State) bool {
		return slices.ContainsFunc([]string{state.Pacman, state.AUR, state.Local}, func(k string) bool {
			return len(in.Removals(st, k, s.Installed)) > 0
		})
	}) {
		if s.Packages, err = system.Info("-Qi"); err != nil {
			return plan.Half{}, err
		}
	}
	if h.name == "system" {
		if err := a.adoptInfo(in, &s); err != nil {
			return plan.Half{}, err
		}
	}
	if leavingUnits := in.Removals(st, unitKind, removalUnits); len(leavingUnits) > 0 {
		if err := a.unitTeardownInfo(in, &s, a.unitDirs(user), directUnits, removalUnits, unitKind, leavingUnits); err != nil {
			return plan.Half{}, err
		}
	}
	return s, nil
}

// unitFiles fills the unit files of a half whose Units are known.
func (a *app) unitFiles(in plan.Input, s *plan.Half, kind string, dirs []string, directUnits map[string]bool) error {
	s.UnitRoot, s.UnitDirs = a.root, dirs
	s.UnitFiles, s.UnitWanted = map[string]map[string]string{}, map[string]bool{}
	for _, listed := range in.Declares(kind) {
		for _, u := range listed {
			if !s.Units[u] || s.UnitFiles[u] != nil {
				continue
			}
			units := []string{u}
			var err error
			if directUnits[u] {
				if s.UnitWanted[u], err = system.Wanted(a.root, dirs, u); err != nil {
					return err
				}
			} else if units, err = system.WithAlso(a.root, dirs, nil, units); err != nil {
				return err
			}
			s.UnitFiles[u] = map[string]string{}
			for _, n := range units {
				file, err := system.UnitFile(a.root, dirs, nil, n)
				if err != nil && !errors.Is(err, iofs.ErrPermission) {
					return err
				}
				s.UnitFiles[u][n] = file
			}
		}
	}
	return nil
}

// unitTeardownInfo fills the Also= and installability metadata plan.unitRemovals
// needs when a half is releasing units. It over-approximates over leavingUnits
// rather than duplicating S so only package plan defines staying coverage.
func (a *app) unitTeardownInfo(in plan.Input, s *plan.Half, dirs []string, directUnits, removalUnits map[string]bool, kind string, leaving []string) error {
	s.UnitAlso = map[string][]string{}
	s.UnitDisable = map[string]system.DisableImpact{}
	s.UnitInstallable = map[string]bool{}
	s.UnitLinked = map[string]bool{}

	declares := in.Declares(kind)
	for _, mod := range in.Desired {
		for _, u := range declares[mod] {
			if _, ok := s.UnitAlso[u]; ok {
				continue
			}
			all, err := system.WithAlso(a.root, dirs, nil, []string{u})
			if err != nil {
				return err
			}
			if len(all) > 1 {
				s.UnitAlso[u] = all[1:]
			} else {
				s.UnitAlso[u] = nil
			}
		}
	}
	for _, u := range leaving {
		imp, err := system.DisableClosure(a.root, dirs, directUnits, u)
		if err != nil {
			return err
		}
		s.UnitDisable[u] = imp
	}
	checkLinked := func(unit string) error {
		if _, ok := s.UnitLinked[unit]; ok {
			return nil
		}
		linked, err := system.IsLinkedUnit(a.root, dirs, unit)
		if err != nil {
			return err
		}
		s.UnitLinked[unit] = linked
		return nil
	}
	// On permission errors in non-root planning, treat collateral as
	// installable so user-side planning doesn't falsely block while root
	// exec-system re-checks with full sight.
	for _, u := range leaving {
		for tpl := range s.UnitDisable[u].Templates {
			if err := checkLinked(tpl); err != nil {
				return err
			}
			for cand := range removalUnits {
				if cand != tpl && system.Template(cand) == tpl {
					if err := checkLinked(cand); err != nil {
						return err
					}
				}
			}
			for _, mod := range in.Desired {
				for _, cand := range declares[mod] {
					if cand != tpl && system.Template(cand) == tpl {
						if err := checkLinked(cand); err != nil {
							return err
						}
					}
				}
			}
		}
		for _, cand := range s.UnitDisable[u].Units {
			if !removalUnits[cand] {
				continue
			}
			if _, ok := s.UnitInstallable[cand]; !ok {
				inst, err := system.Installable(a.root, dirs, nil, cand)
				if errors.Is(err, iofs.ErrPermission) {
					inst = true
				} else if err != nil {
					return err
				}
				s.UnitInstallable[cand] = inst
			}
			if err := checkLinked(cand); err != nil {
				return err
			}
		}
	}
	return nil
}

// adoptInfo queries which packages are explicitly installed, when anything is
// taken over or moving across own builds.
func (a *app) adoptInfo(in plan.Input, s *plan.Half) error {
	if len(plan.Adopted(in, *s)) == 0 {
		return nil
	}
	var err error
	s.Explicit, err = a.packages.Explicit()
	return err
}

// systemPlan plans the system half, including the removal of installed
// packages that the packages it installs conflict with. When stage is
// SystemTeardown or SystemSetup, conflict queries are skipped because those
// stages never emit RemoveConflicting. Own-build conflict checks are deferred
// to per-batch planning (plan.Local, and LocalPackages replans when batch
// names the batch to install). usr are the user half's steps, while planning
// both: the AUR packages they remove are gone by the time others conflict.
func (a *app) systemPlan(in plan.Input, h *half, stage plan.Stage, batch []string, usr []plan.Step) (plan.Half, []plan.Step, error) {
	sit, err := a.situation(in, h)
	if err != nil {
		return sit, nil, err
	}
	steps, err := plan.System(in, sit)
	if err != nil {
		return sit, nil, err
	}
	if stage == plan.SystemTeardown || stage == plan.SystemSetup {
		return sit, steps, nil
	}
	if batch != nil {
		steps = slices.DeleteFunc(steps, func(s plan.Step) bool {
			return s.Op == plan.InstallLocal && !slices.Contains(batch, s.Names[0])
		})
	}
	var repo, release []string
	var removal *plan.Step
	var local []*plan.Step
	for i := range steps {
		s := &steps[i]
		switch s.Op {
		case plan.Install:
			repo = append(repo, s.Names...)
		case plan.Remove:
			removal, release = s, s.Names
		case plan.InstallLocal:
			local = append(local, s)
		}
	}
	kept, err := a.packages.Check(repo, release)
	if err != nil {
		return sit, nil, err
	}
	if removal != nil && len(kept) > 0 {
		removal.Kept = append(removal.Kept, kept...)
		slices.Sort(removal.Kept)
		removal.Names = slices.DeleteFunc(removal.Names, func(n string) bool { return slices.Contains(kept, n) })
	}
	if !in.Supports(state.Pacman) {
		return sit, steps, nil
	}
	if stage == plan.Packages {
		local = nil
	}
	if len(repo) == 0 && len(local) == 0 {
		return sit, steps, nil
	}
	if sit.Packages == nil {
		if sit.Packages, err = system.Info("-Qi"); err != nil {
			return sit, nil, err
		}
	}
	for _, s := range usr {
		if s.Stage == plan.AURRemove && s.Op == plan.Remove {
			for _, n := range s.Names {
				delete(sit.Packages, n)
			}
		}
	}
	sit.Incoming = map[string]system.Package{}
	if len(repo) > 0 {
		// An own build can also conflict with what pacman installs along. pacman
		// resolves that on the system as it is, with the packages that this run
		// removes first: plan.Local adds those that come back, and if one makes
		// pacman fail, the plan does without, as the install may still work.
		if len(local) > 0 {
			sit.Incoming, err = system.Resolve(repo)
		}
		if len(local) == 0 || err != nil {
			sit.Incoming, err = system.Info("-Si", repo...)
		}
		if err != nil {
			return sit, nil, err
		}
	}
	for _, s := range local {
		pkg := s.Names[0]
		if _, ok := sit.Incoming[pkg]; ok && !sit.Installed[pkg] { // one from the repositories comes first
			s.Look = []string{"replaces " + pkg + " from the repositories"}
		}
		info, ok, err := a.localInfo(*s)
		if err != nil {
			return sit, nil, err
		}
		if ok {
			sit.Incoming[pkg] = info
		}
	}
	if stage == plan.LocalPackages {
		steps, err = plan.Conflicts(in, sit, steps)
		return sit, steps, err
	}
	// Defer own-build conflict checks to per-batch planning (plan.Local and
	// LocalPackages replans) so an earlier batch can replace a conflicting
	// package before a later batch checks conflicts.
	var deferred []plan.Step
	nonLocal := slices.DeleteFunc(slices.Clone(steps), func(s plan.Step) bool {
		if s.Op == plan.InstallLocal {
			deferred = append(deferred, s)
			return true
		}
		return false
	})
	nonLocal, err = plan.Conflicts(in, sit, nonLocal)
	if err != nil {
		return sit, nil, err
	}
	if len(deferred) > 0 {
		// plan.System emits steps in stage order, so a stable sort restores
		// deferred LocalPackages steps to their original slot.
		nonLocal = append(nonLocal, deferred...)
		slices.SortStableFunc(nonLocal, func(a, b plan.Step) int { return int(a.Stage) - int(b.Stage) })
	}
	return sit, nonLocal, nil
}

// localInfo returns what an own build will provide, conflict with and
// need: from its package when it is already built from this recipe and
// won't be rebuilt, otherwise from its PKGBUILD, with what building it
// needs. The root process doesn't run a PKGBUILD, so before the build it
// reports nothing; only the stage after the build installs it, from the
// package.
func (a *app) localInfo(s plan.Step) (system.Package, bool, error) {
	pkg := s.Names[0]
	rebuilt := a.euid != 0 && slices.Contains(a.rebuild, pkg)
	if file, err := a.localPackageFile(pkg, s.Recipe); err == nil && !rebuilt {
		info, err := system.Info("-Qip", file)
		if err != nil {
			return system.Package{}, false, err
		}
		p, ok := info[pkg]
		return p, ok, nil
	}
	if a.euid == 0 || a.noLocalExec {
		return system.Package{}, false, nil
	}
	m := a.modules[s.Module]
	if m == nil {
		return system.Package{}, false, fmt.Errorf("module %q does not exist", s.Module)
	}
	p, err := system.SrcInfo(m.RecipeDir(pkg), pkg)
	return p, err == nil, err
}

// plan computes the steps of both halves. The system half is read without a
// lock; root re-plans under the exclusive system lock before acting. It refuses
// if a listed APT package is unfinished, or if a layer can't go off, which files
// edited since only do without force. note, if not nil, receives what the user
// plan leaves alone that is worth saying, as plan.Half.Note describes.
func (a *app) plan(in plan.Input, force bool, note func(string)) ([]plan.Step, error) {
	uh, sh := a.userHalf(), a.systemHalf()

	if apt, ok := a.packages.(system.Apt); ok {
		if err := checkAptReady(apt, in); err != nil {
			return nil, err
		}
	}
	us, err := a.situation(in, uh)
	if err != nil {
		return nil, err
	}
	us.Note = note
	if needs(in, us.State, state.UserUnits) {
		st, err := sh.loadState()
		if err != nil {
			return nil, err
		}
		us.System = &plan.Half{State: st, Layer: sh.layer}
	}
	usr, err := plan.User(in, us)
	if err != nil {
		return nil, err
	}
	sit, sys, err := a.systemPlan(in, sh, 0, nil, usr)
	if err != nil {
		return nil, err
	}
	// Both halves at once, as -f is for both.
	if err := errors.Join(
		uh.layer.PreviewTeardown(layersOff(usr, us.State.Modules), us.State.Modules, force),
		sh.layer.PreviewTeardown(layersOff(sys, sit.State.Modules), sit.State.Modules, force),
	); err != nil {
		return nil, err
	}
	steps, err := plan.Local(in, sit, plan.Merge(sys, usr))
	if err == nil && a.showAlong {
		a.unknownAlong = false
		if err := a.along(steps, sit.Incoming); err != nil {
			a.unknownAlong = true
			if note != nil {
				note("can't tell which packages come along: " + err.Error())
			}
		}
	}
	return steps, err
}

// along fills in what the packages to install and build bring along, going by
// the system without what the plan removes before that and by coming, which knows
// the own builds and what pacman installs before them.
func (a *app) along(steps []plan.Step, coming map[string]system.Package) error {
	var install, remove []string
	pending := map[string]bool{} // own builds that aren't installed yet
	first, removes := -1, false
	for i, s := range steps {
		switch s.Op {
		case plan.Install:
			if s.Stage != plan.Packages {
				continue
			}
			if first < 0 {
				first = i
			}
			install = append(install, s.Names...)
		case plan.Remove:
			if s.Stage == plan.Packages {
				remove = append(remove, s.Names...)
			}
			removes = true
		case plan.RemoveLocal, plan.RemoveConflicting:
			removes = true
		case plan.InstallLocal:
			pending[s.Names[0]] = true
		}
	}
	var left map[string]system.Package // of the installed packages, if any go
	if removes && a.packages.Name() == state.Pacman {
		var err error
		if left, err = system.Info("-Qi"); err != nil {
			return err
		}
	}
	gone := map[string]system.Package{}
	// brings is system.Coming for dependencies. pacman prefers a provider that is
	// still installed, and if that one goes, nobody knows what comes instead: then
	// it returns an error with the others.
	brings := func(deps []string) ([]string, error) {
		names, err := system.Coming(deps)
		names = slices.DeleteFunc(names, func(n string) bool {
			_, goes := gone[n]
			if !goes || slices.ContainsFunc(deps, func(dep string) bool { return plan.Meets(map[string]system.Package{n: {}}, dep) }) {
				return false
			}
			err = fmt.Errorf("%s goes, and something else has to provide %s", n, strings.Join(deps, " or "))
			return true
		})
		return names, err
	}
	missing := func(deps []string) ([]string, error) {
		out, err := system.Missing(deps)
		for _, dep := range deps {
			if left != nil && !plan.Meets(left, dep) && !slices.Contains(out, dep) {
				out = append(out, dep)
			}
		}
		return out, err
	}
	// pacman resolves dependencies on the system as it still is. rest adds what
	// all needs of the packages that are gone by then, unless before meets it.
	rest := func(all []string, before map[string]system.Package) ([]string, error) {
		for left != nil && len(all) > 0 {
			info, err := system.Info("-Si", all...)
			if err != nil {
				return all, err
			}
			var more []string
			for _, n := range slices.Sorted(maps.Keys(info)) {
				for _, dep := range info[n].Depends {
					if !plan.Meets(left, dep) && !plan.Meets(info, dep) && !plan.Meets(before, dep) {
						more = append(more, dep)
					}
				}
			}
			more, err = brings(more)
			more = slices.DeleteFunc(more, func(n string) bool { return slices.Contains(all, n) })
			all = append(all, more...)
			if err != nil || len(more) == 0 {
				return all, err
			}
		}
		return all, nil
	}
	// comes adds what a step installs to coming, for the steps after it.
	coming = maps.Clone(coming)
	comes := func(names []string) error {
		names = slices.DeleteFunc(slices.Clone(names), func(n string) bool { _, ok := coming[n]; return ok })
		if len(names) == 0 || a.packages.Name() != state.Pacman {
			return nil
		}
		info, err := system.Info("-Si", names...)
		maps.Copy(coming, info)
		return err
	}
	var errs []error
	for i := range steps {
		s := &steps[i]
		switch s.Op {
		case plan.Remove, plan.RemoveLocal, plan.RemoveConflicting:
			for _, n := range slices.Concat(s.Names, s.Along) {
				gone[n] = left[n]
				delete(left, n)
				if !pending[n] {
					delete(coming, n) // an earlier step brought it
				}
			}
		case plan.Install:
			if i != first { // one transaction carries all of them out
				continue
			}
			all, err := a.packages.Coming(install, remove)
			if err == nil {
				all, err = rest(all, nil)
			}
			errs = append(errs, err, comes(all))
			s.Along = slices.DeleteFunc(all, func(n string) bool { return slices.Contains(install, n) })
		case plan.BuildLocal, plan.InstallLocal:
			needs := coming[s.Names[0]].BuildDepends
			if s.Op == plan.InstallLocal {
				needs = coming[s.Names[0]].Depends
				for _, t := range steps[i:] { // one transaction installs all of a batch
					if t.Op != plan.InstallLocal {
						break
					}
					delete(pending, t.Names[0])
				}
			}
			before := maps.Clone(coming)
			maps.DeleteFunc(before, func(n string, _ system.Package) bool { return pending[n] })
			deps, err := missing(needs)
			if err == nil {
				deps = slices.DeleteFunc(deps, func(dep string) bool { return plan.Meets(before, dep) })
				s.Along, err = brings(deps)
			}
			if err == nil {
				s.Along, err = rest(s.Along, before)
			}
			s.Along = slices.DeleteFunc(s.Along, func(n string) bool { _, ok := before[n]; return ok })
			if err == nil && s.Op == plan.InstallLocal {
				err = comes(s.Along)
			}
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// layersOff returns the layers of stack that steps of one half take off, in
// that order.
func layersOff(steps []plan.Step, stack []string) []string {
	var off []string
	for _, s := range steps {
		switch s.Op {
		case plan.LayerOff:
			off = append(off, s.Module)
		case plan.Restack:
			for _, name := range slices.Backward(stack[max(slices.Index(stack, s.Module), 0):]) {
				if !slices.Contains(off, name) {
					off = append(off, name)
				}
			}
		}
	}
	return off
}

// Unfinished packages count as installed for ownership. Refuse to call a
// desired one done, but still allow turning off the module that listed it.
func checkAptReady(apt system.Apt, in plan.Input) error {
	wanted := map[string]bool{}
	for _, names := range in.Declares(state.Apt) {
		for _, name := range names {
			wanted[name] = true
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	bad, err := apt.Unfinished(wanted)
	if err != nil {
		return fmt.Errorf("querying dpkg state: %w", err)
	}
	if len(bad) > 0 {
		return fmt.Errorf("packages in an unfinished dpkg state: %s; %s", strings.Join(bad, ", "), dpkgRecovery(bad))
	}
	return nil
}

// missingHostPackagesNote returns a compact one-line note when a module lists
// packages only for the other backend and none for this host.
func missingHostPackagesNote(m *module.Module, kind string) string {
	if m == nil {
		return ""
	}
	var other []string
	add := func(field string, names []string) {
		if len(names) > 0 {
			other = append(other, "packages."+field)
		}
	}
	if kind == state.Apt {
		if len(m.Packages.Apt) > 0 {
			return ""
		}
		add(state.Pacman, m.Packages.Pacman)
		add(state.AUR, m.Packages.AUR)
		add(state.Local, m.Packages.Local)
		if len(other) == 0 {
			return ""
		}
		return fmt.Sprintf("%s: no packages.apt (lists %s)", m.Name, strings.Join(other, ", "))
	}
	if len(m.Packages.Pacman) > 0 || len(m.Packages.AUR) > 0 || len(m.Packages.Local) > 0 {
		return ""
	}
	add(state.Apt, m.Packages.Apt)
	if len(other) == 0 {
		return ""
	}
	return fmt.Sprintf("%s: no Arch packages (lists %s)", m.Name, strings.Join(other, ", "))
}

func (a *app) printPlan(steps []plan.Step) {
	if len(steps) == 0 {
		fmt.Fprintln(a.stdout, "Nothing to do.")
		return
	}
	for _, s := range steps {
		who := "user"
		if s.Stage.Root() {
			who = "root"
		}
		fmt.Fprintf(a.stdout, "%s  %s\n", who, sanitizeTerminal(describe(s)))
		if len(s.Along) > 0 {
			switch s.Op {
			case plan.Install, plan.InstallLocal:
				fmt.Fprintf(a.stdout, "        + with the dependencies: %s\n", sanitizeTerminal(strings.Join(s.Along, " ")))
			case plan.BuildLocal:
				fmt.Fprintf(a.stdout, "        + for the build, and removed after it if new: %s\n", sanitizeTerminal(strings.Join(s.Along, " ")))
			}
		}
		var diffHalf *half
		if s.Op == plan.Restack {
			if s.Stage.Root() {
				diffHalf = a.systemHalf()
			} else {
				diffHalf = a.userHalf()
			}
		}
		for _, c := range s.Changes {
			fmt.Fprintf(a.stdout, "        %s\n", sanitizeTerminal(c))
			if diffHalf != nil && strings.HasPrefix(c, "~ ") {
				a.printDiff(diffHalf, c[2:])
			}
		}
	}
}

var kindNames = map[string]string{
	state.Pacman: "packages", state.Apt: "apt packages", state.AUR: "AUR packages", state.Local: "own builds",
	state.SystemUnits: "system units", state.UserUnits: "user units", state.Groups: "groups", state.HomeDirs: "home directories", state.HomeLinks: "home links",
	state.HomeAppImages: "AppImages",
}

func describe(s plan.Step) string {
	files, units := "home files", "user units"
	if s.Stage.Root() {
		files, units = "system files", "system units"
	}
	pkgs := "AUR packages"
	if name := kindNames[s.Kind()]; name != "" {
		pkgs = name
	}
	names := strings.Join(s.Names, " ")
	now := ""
	switch {
	case s.Now && s.Op == plan.Enable:
		now = " (and start them)"
	case s.Now && s.Op == plan.Disable:
		now = " (and stop them)"
	}

	switch s.Op {
	case plan.LayerOff:
		return fmt.Sprintf("remove the %s of %s", files, s.Module)
	case plan.LayerOn:
		return fmt.Sprintf("deploy the %s of %s", files, s.Module)
	case plan.Restack:
		return fmt.Sprintf("redeploy the %s from %s up, in order: %s", files, s.Module, names)
	case plan.Remove, plan.RemoveLocal:
		what := pkgs
		if s.Op == plan.RemoveLocal {
			what = "own builds"
		}
		if len(s.Names) == 0 {
			return fmt.Sprintf("keep %s that other packages need, marked as dependencies: %s", what, strings.Join(s.Kept, " "))
		}
		desc := fmt.Sprintf("remove %s: %s", what, names)
		if len(s.Kept) > 0 {
			desc += fmt.Sprintf("; keep %s, which other packages need, as dependencies", strings.Join(s.Kept, " "))
		}
		return desc
	case plan.Install:
		return fmt.Sprintf("install %s for %s: %s", pkgs, s.Module, names)
	case plan.Disable:
		if len(s.Names) == 0 {
			return fmt.Sprintf("keep %s of %s that another module's units enable: %s", units, s.Module, strings.Join(s.Kept, " "))
		}
		desc := fmt.Sprintf("disable %s of %s: %s%s", units, s.Module, names, now)
		if len(s.Kept) > 0 {
			desc += fmt.Sprintf("; keep %s, which another module's units enable", strings.Join(s.Kept, " "))
		}
		return desc
	case plan.Unwant:
		return fmt.Sprintf("remove links of %s that their new files don't ask for: %s", units, names)
	case plan.ReEnable:
		return fmt.Sprintf("re-enable %s disabled with another unit: %s", units, names)
	case plan.Enable:
		return fmt.Sprintf("enable %s for %s: %s%s", units, s.Module, names, now)
	case plan.Leave:
		return fmt.Sprintf("remove you from groups: %s", names)
	case plan.Join:
		return fmt.Sprintf("add you to groups for %s: %s", s.Module, names)
	case plan.Mkdir:
		return fmt.Sprintf("create home directories for %s: %s", s.Module, names)
	case plan.Rmdir:
		return fmt.Sprintf("remove home directories that are empty: %s", names)
	case plan.Link:
		return fmt.Sprintf("create home links for %s: %s", s.Module, strings.Join(s.Names, ", "))
	case plan.Unlink:
		return fmt.Sprintf("remove home links that still point at their target: %s", strings.Join(s.Names, ", "))
	case plan.InstallAppImage:
		return fmt.Sprintf("download the pinned AppImage for %s: %s", s.Module, names)
	case plan.RemoveAppImage:
		if len(s.Names) == 0 {
			return "update the records of AppImages:"
		}
		return fmt.Sprintf("remove AppImages that arcus installed: %s", names)
	case plan.BuildLocal:
		return fmt.Sprintf("build %s from %s/pkg/%s", names, s.Module, names)
	case plan.InstallLocal:
		return fmt.Sprintf("install own build for %s: %s", s.Module, names)
	case plan.RemoveConflicting:
		return fmt.Sprintf("remove packages that conflict with what is installed next: %s", names)
	case plan.HandOver:
		return fmt.Sprintf("update the record of %s that nothing removes:", kindNames[s.Of])
	case plan.Adopt:
		return fmt.Sprintf("take over %s for %s (already there): %s", kindNames[s.Of], s.Module, names)
	case plan.MarkAdopted:
		return fmt.Sprintf("mark the packages to take over as explicitly installed: %s", names)
	case plan.MarkExplicit:
		if s.Stage == plan.SystemTeardown {
			return fmt.Sprintf("mark as explicitly installed, so that no removal takes them along: %s", names)
		}
		return fmt.Sprintf("mark as explicitly installed (a module lists them or they are protected): %s", names)
	case plan.MarkDeps:
		return fmt.Sprintf("mark as dependencies (no module lists them; other packages need them): %s", names)
	case plan.RemoveUnlisted:
		if s.Kind() == state.Apt {
			return fmt.Sprintf("remove autoremovable packages no module lists: %s", names)
		}
		return fmt.Sprintf("remove packages no module lists, with the dependencies nothing else needs: %s", names)
	}
	return s.Op
}

// rootStage runs the steps of one root stage through one sudo call. With "check" for
// the stage, root only plans the system stages.
func (a *app) rootStage(stage string, group []plan.Step, in plan.Input, o *opts) error {
	var local, shown []string
	for _, s := range group {
		switch s.Op {
		case plan.InstallLocal:
			local = append(local, s.Names...)
		case plan.Enable, plan.Disable, plan.RemoveConflicting, plan.Unwant:
			for _, n := range s.Names {
				shown = append(shown, s.Shown(n))
			}
		}
	}
	args := rootArgs("stage", stage, plan.StageHash(group, shown),
		a.paths.Home, a.paths.Config, a.paths.Cache, a.paths.UserState,
		strconv.FormatBool(o.force), strconv.FormatBool(o.nonInteractive), strconv.FormatBool(o.safeDotRev != ""),
		"local="+strings.Join(local, ","), "rebuild="+strings.Join(a.rebuild, ","), "shown="+strings.Join(shown, ","))
	return a.sudo(append(args, in.Desired...))
}

// checkAsRoot has root check its system steps before anything changes, as it may see
// more unit and layer files than the plan could. If a stage of root's comes first, that
// already plans them all and checks the layers.
func (a *app) checkAsRoot(steps []plan.Step, in plan.Input, o *opts) error {
	sys := plan.Filter(steps, plan.SystemTeardown, plan.SystemSetup)
	if len(sys) == 0 || steps[0].Stage.Root() {
		return nil
	}
	if err := a.rootStage("check", sys, in, o); err != nil {
		return fmt.Errorf("root's check failed, so nothing was changed: %w", err)
	}
	return nil
}

// execute runs the steps stage by stage: user stages in this process, root
// stages through one sudo call each. An error names the stages before it, whose
// changes stay.
func (a *app) execute(steps []plan.Step, in plan.Input, o *opts) error {
	uh := a.userHalf()
	var done []string
	failed := func(stage plan.Stage, err error) error {
		if len(done) == 0 {
			return fmt.Errorf("%s steps failed: %w", stage.Name(), err)
		}
		return fmt.Errorf("%s steps failed (already done: %s): %w", stage.Name(), strings.Join(done, ", "), err)
	}
	for _, group := range plan.ByStage(steps) {
		if err := a.ctx.Err(); err != nil {
			return fmt.Errorf("interrupted before %s steps: %w", group[0].Stage.Name(), err)
		}
		stage := group[0].Stage
		if !o.yes {
			if err := a.checkGoing(group); err != nil {
				return failed(stage, err)
			}
		}
		if stage.Root() {
			if err := a.rootStage(strconv.Itoa(int(stage)), group, in, o); err != nil {
				return failed(stage, err)
			}
			done = append(done, stage.Name())
			continue
		}

		st, err := uh.loadState()
		if err != nil {
			return err
		}
		r := &system.Runner{
			Stdin:  a.stdin,
			Stdout: a.stdout,
			Stderr: a.stderr,
			// The plan and checkGoing covered what a removal does. A helper that
			// installs still asks: it shows what no one has reviewed yet.
			NoConfirm:      o.yes || stage == plan.AURRemove,
			NonInteractive: o.nonInteractive,
		}
		if o.nonInteractive {
			r.Stdin = nil
		}
		// Files may have changed since the plan checked them.
		if err := uh.layer.CheckTeardown(layersOff(group, st.Modules), st.Modules, o.force); err != nil {
			return failed(stage, err)
		}
		if err := a.runSteps(uh, st, group, in, r, o.force); err != nil {
			return failed(stage, err)
		}
		done = append(done, stage.Name())
	}
	return nil
}

// checkGoing compares what pacman would remove for the steps of one stage with
// what the plan showed, and asks again if it is more: nothing below asks.
func (a *app) checkGoing(steps []plan.Step) error {
	if a.packages.Name() != state.Pacman {
		return nil // APT removes only what it is told to
	}
	var remove, shown []string
	for _, s := range steps {
		if s.Op == plan.Remove || s.Op == plan.RemoveLocal {
			remove = append(remove, s.Names...)
			shown = append(shown, s.Along...)
		}
	}
	if len(remove) == 0 {
		return nil
	}
	more, err := unshown(remove, shown)
	if err != nil {
		return err
	}
	if len(more) == 0 {
		return nil
	}
	fmt.Fprintf(a.stdout, "pacman would also remove what the plan didn't show: %s\n", sanitizeTerminal(strings.Join(more, " ")))
	if !a.confirm("Remove that too?", false) {
		return errors.New("cancelled before the removal")
	}
	return nil
}

// unshown returns what pacman would remove along with packages besides shown.
func unshown(remove, shown []string) ([]string, error) {
	going, err := system.Going(remove)
	if err != nil {
		return nil, fmt.Errorf("checking what goes along: %w", err)
	}
	return slices.DeleteFunc(going, func(n string) bool { return slices.Contains(remove, n) || slices.Contains(shown, n) }), nil
}

// runSteps carries out the steps of one stage in one half, saving the state
// after every change. CheckTeardown must have passed the layers they take off.
func (a *app) runSteps(h *half, st *state.State, steps []plan.Step, in plan.Input, r *system.Runner, force bool) error {
	save := func() error { return st.Save(h.statePath()) }
	off := func(name string) error {
		if err := h.layer.Deactivate(a.ctx, name, st.Modules, force); err != nil {
			return err
		}
		st.Modules = slices.DeleteFunc(st.Modules, func(p string) bool { return p == name })
		return save()
	}
	on := func(name, digest string) error {
		if err := h.layer.ActivateVerified(a.ctx, name, st.Modules, digest); err != nil {
			return err
		}
		st.Modules = append(st.Modules, name)
		return save()
	}

	going, err := a.homeGoing(h, st, steps, in)
	if err != nil {
		return err
	}
	for i := 0; i < len(steps); i++ {
		if err := a.ctx.Err(); err != nil {
			return err
		}
		s := steps[i]
		if g, ok := going[s.Kind()]; ok {
			if err := a.removeHome(h, st, s, g, in, save); err != nil {
				return err
			}
			continue
		}
		// Consecutive steps of one operation run together, and so do the
		// removals of repository packages and own builds: either can need
		// the other, and pacman refuses to remove what a package still needs.
		j := i + 1
		for j < len(steps) && (steps[j].Op == s.Op || s.Op == plan.Remove && steps[j].Op == plan.RemoveLocal) {
			j++
		}

		switch s.Op {
		case plan.LayerOff:
			if err := off(s.Module); err != nil {
				return err
			}
		case plan.LayerOn:
			if err := on(s.Module, s.Digests[s.Module]); err != nil {
				return err
			}
		case plan.Restack:
			pos := slices.Index(st.Modules, s.Module)
			if pos < 0 {
				return fmt.Errorf("module %q has no %s layer to redeploy", s.Module, h.name)
			}
			upper := slices.Clone(st.Modules[pos:])
			if err := h.layer.Hold(); err != nil {
				return err
			}
			err := func() error {
				for k := len(upper) - 1; k >= 0; k-- {
					if err := off(upper[k]); err != nil {
						return err
					}
				}
				for _, name := range s.Names {
					if err := on(name, s.Digests[name]); err != nil {
						return err
					}
				}
				return nil
			}()
			// Released on failure too, so the directories of the layers that
			// stayed off go as they would have without the hold. Those of an
			// activation whose rollback was incomplete pass to its ledger.
			if err := errors.Join(err, h.layer.Release()); err != nil {
				return err
			}
		case plan.BuildLocal:
			if err := a.build(s, r); err != nil {
				return err
			}
		case plan.InstallLocal:
			if err := a.installLocal(st, steps[i:j], r, save); err != nil {
				return err
			}
			i = j - 1
		case plan.RemoveConflicting:
			// Recorded for no module; the root process planned them again
			// from the system as it is and matched the confirmed hash. A
			// removal just before may have taken some of them along.
			installed, err := a.packages.Installed()
			if err != nil {
				return err
			}
			names := slices.DeleteFunc(slices.Clone(s.Names), func(n string) bool { return !installed[n] })
			if len(names) == 0 {
				continue
			}
			if err := r.PacmanRemoveConflicting(names); err != nil {
				return err
			}
		case plan.Mkdir:
			var err error
			for _, d := range s.Names {
				if err = a.mkdir(st, s.Module, d); err != nil {
					break
				}
				st.Own(state.HomeDirs, s.Module, []string{d}) // maybe made just now, under another name
			}
			if err := errors.Join(err, save()); err != nil {
				return err
			}
		case plan.Install, plan.Enable, plan.Join, plan.Link:
			if err := a.add(st, steps[i:j], nil, r, save); err != nil {
				return err
			}
			i = j - 1
		case plan.InstallAppImage:
			if err := a.appImage(h, st, s, in, save); err != nil {
				return err
			}
		case plan.Disable:
			var reEnable []string
			if j < len(steps) && steps[j].Op == plan.ReEnable {
				reEnable = steps[j].Names
			}
			if err := a.disableUnits(st, steps[i:j], reEnable, in, r, save); err != nil {
				return err
			}
			if len(reEnable) > 0 {
				i = j
			} else {
				i = j - 1
			}
		case plan.Unwant:
			if err := system.RemoveUnitLinks(a.root, a.unitDirs(s.Of == state.UserUnits), s.Names); err != nil {
				return err
			}
		case plan.Remove, plan.RemoveLocal, plan.Leave, plan.RemoveAppImage:
			var installs []plan.Step
			if s.Kind() == state.Apt {
				// What is installed, the last steps of this stage, goes in the
				// transaction that removes.
				k := j
				for k < len(steps) && steps[k].Op != plan.Install {
					k++
				}
				steps, installs = steps[:k], steps[k:]
			}
			if err := a.remove(st, steps[i:j], installs, in, r, save); err != nil {
				return err
			}
			i = j - 1
		case plan.Adopt:
			if s.Of == state.HomeAppImages {
				if err := a.appImage(h, st, s, in, save); err != nil {
					return err
				}
				continue
			}
			present, err := a.present(s.Kind())
			if err != nil {
				return err
			}
			st.Own(s.Kind(), s.Module, slices.DeleteFunc(slices.Clone(s.Names), func(n string) bool { return !present[n] }))
			if err := save(); err != nil {
				return err
			}
		case plan.MarkAdopted, plan.MarkExplicit:
			if err := a.packages.Mark(r, true, s.Names); err != nil {
				return err
			}
		case plan.HandOver:
			present, err := a.presentForRemoval(s.Kind())
			if err != nil {
				return err
			}
			if err := asShown(st, s, in, present); err != nil {
				return err
			}
			in.Reconcile(st, s.Kind(), present)
			if err := save(); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unknown step %q", s.Op)
		}
	}
	return nil
}

// add installs, enables or joins, then records what was actually added
// (absent before, present after) for each step's module. For a completed
// Enable step, every unit present afterwards is recorded so an Also=-only
// unit deployed by an earlier stage whose Also= targets were already enabled
// is owned immediately; on a failed Enable step, partial indirect enablement
// is still recorded so nothing arcus enabled is lost track of. For Link steps,
// every link that succeeded and matches afterwards is recorded so a matching
// symlink restored by UserTeardown is owned without claiming unattempted links
// after a failure. Packages go in one transaction, on APT hosts together with
// the packages to remove.
func (a *app) add(st *state.State, steps []plan.Step, remove []string, r *system.Runner, save func() error) error {
	kind := steps[0].Kind()
	var before, beforeAny, beforeDirect map[string]bool
	var err error
	if steps[0].Op == plan.Enable {
		direct, indAll, indAny, perr := a.enabledUnits(kind == state.UserUnits, st)
		if perr != nil {
			return perr
		}
		beforeDirect = direct
		before = maps.Clone(direct)
		if before == nil {
			before = map[string]bool{}
		}
		maps.Copy(before, indAll)
		beforeAny = maps.Clone(direct)
		if beforeAny == nil {
			beforeAny = map[string]bool{}
		}
		maps.Copy(beforeAny, indAny)
	} else if steps[0].Op != plan.Link {
		before, err = a.present(kind)
		if err != nil {
			return err
		}
	}

	var all []string
	for _, s := range steps {
		all = append(all, s.Names...)
	}
	var runErr error
	enableSucceeded := 0
	var linked map[string]bool
	switch steps[0].Op {
	case plan.Install:
		switch {
		case kind == state.AUR:
			runErr = r.AURInstall(a.cfg.AURHelper, all)
		case len(remove) > 0:
			runErr = system.Apt{}.Exchange(r, all, remove)
		default:
			runErr = a.packages.Install(r, all)
		}
	case plan.Enable:
		for _, s := range steps {
			if runErr = a.enable(kind == state.UserUnits, s, r); runErr != nil {
				break
			}
			enableSucceeded++
		}
	case plan.Join:
		for _, g := range all {
			if runErr = r.JoinGroup(a.user, g); runErr != nil {
				break
			}
		}
	case plan.Link:
		linked = make(map[string]bool, len(all))
	links:
		for _, s := range steps {
			for _, n := range s.Names {
				if runErr = a.link(st, s.Module, n); runErr != nil {
					break links
				}
				linked[n] = true
			}
		}
	}

	var after, afterAny, afterDirect map[string]bool
	if steps[0].Op == plan.Enable {
		direct, indAll, indAny, perr := a.enabledUnits(kind == state.UserUnits, st)
		if perr != nil {
			return errors.Join(runErr, perr)
		}
		afterDirect = direct
		after = maps.Clone(direct)
		if after == nil {
			after = map[string]bool{}
		}
		maps.Copy(after, indAll)
		afterAny = maps.Clone(direct)
		if afterAny == nil {
			afterAny = map[string]bool{}
		}
		maps.Copy(afterAny, indAny)
	} else {
		after, err = a.present(kind)
		if err != nil {
			return errors.Join(runErr, err)
		}
	}
	for i, s := range steps {
		if steps[0].Op == plan.Enable {
			var owned []string
			if i < enableSucceeded {
				for _, n := range s.Names {
					if after[n] {
						owned = append(owned, n)
					}
				}
			} else if i == enableSucceeded {
				dirs := a.unitDirs(kind == state.UserUnits)
				for _, n := range s.Names {
					if (!beforeAny[n] && afterAny[n]) || (!before[n] && after[n]) {
						owned = append(owned, n)
						continue
					}
					if !afterAny[n] || afterDirect[n] {
						continue
					}
					if imp, derr := system.DisableClosure(a.root, dirs, nil, n); derr == nil {
						for _, t := range imp.ByEnable {
							if !beforeDirect[t] && afterDirect[t] {
								owned = append(owned, n)
								break
							}
						}
					}
				}
			}
			st.Own(kind, s.Module, owned)
			continue
		}
		if steps[0].Op == plan.Link {
			var owned []string
			for _, n := range s.Names {
				if linked[n] && after[n] {
					owned = append(owned, n)
				}
			}
			st.Own(kind, s.Module, owned)
			continue
		}
		st.Own(kind, s.Module, state.Added(s.Names, before, after))
	}
	if runErr == nil && steps[0].Op == plan.Install && kind == state.Apt {
		var missing []string
		for _, n := range all {
			if !after[n] && !slices.Contains(missing, n) {
				missing = append(missing, n)
			}
		}
		if len(missing) > 0 {
			runErr = fmt.Errorf("APT did not install %s", strings.Join(missing, " "))
		}
	}
	return errors.Join(runErr, save())
}

// enable enables the units of s. When systemctl can't enable one of them, it
// enables none, so those that have no file or are masked are then left out with a
// warning.
func (a *app) enable(user bool, s plan.Step, r *system.Runner) error {
	runErr := r.Enable(user, s.Names, s.Now)
	if runErr == nil {
		return nil
	}
	var rest []string
	for _, n := range s.Names {
		file, err := system.UnitFile(a.root, a.unitDirs(user), nil, n)
		if err != nil {
			return errors.Join(runErr, err)
		}
		// arcus doesn't look in every directory that systemctl does.
		if file != "" || r.Enable(user, []string{n}, false) == nil {
			rest = append(rest, n)
			continue
		}
		fmt.Fprintf(a.stderr, "warning: %s, which %s lists, has no unit file or is masked; it isn't enabled\n", n, s.Module)
	}
	switch len(rest) {
	case 0:
		return nil
	case len(s.Names):
		return runErr
	}
	return r.Enable(user, rest, s.Now)
}

// asShown refuses a removal step if what reconciling ownership releases is no
// longer exactly what the plan showed.
func asShown(st *state.State, s plan.Step, in plan.Input, present map[string]bool) error {
	got := in.Removals(st, s.Kind(), present)
	if !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(slices.Concat(s.Names, s.Kept)))) {
		return fmt.Errorf("the %s to remove changed since the plan was shown (now %v); run the command again", s.Kind(), got)
	}
	return nil
}

// homeRemoval is what a step removes, or hands over, of one kind in $HOME.
type homeRemoval struct {
	present map[string]bool   // what of the kind was there
	at      map[string]string // where each link or directory that goes is
}

// homeGoing checks and finds the links and directories that the teardown in
// steps removes from $HOME, by kind, before its first step: a link that goes can
// be the way to another one. It also tells the layers which directories to keep,
// and records those that they made for the modules that need them from then on.
func (a *app) homeGoing(h *half, st *state.State, steps []plan.Step, in plan.Input) (map[string]homeRemoval, error) {
	if h.name != "user" {
		return nil, nil
	}
	all := map[string]homeRemoval{}
	var unlinked []string
	for _, s := range steps {
		if k := s.Kind(); s.Stage != plan.UserTeardown || k != state.HomeLinks && k != state.HomeDirs {
			continue
		}
		present, err := a.present(s.Kind())
		if err != nil {
			return nil, err
		}
		if err := asShown(st, s, in, present); err != nil {
			return nil, err
		}
		g := homeRemoval{present, map[string]string{}}
		for _, n := range s.Names {
			p := n
			if s.Kind() == state.HomeLinks {
				p, _, _ = module.SplitLink(n)
				unlinked = append(unlinked, filepath.Join(a.paths.Home, p))
			}
			g.at[n] = h.layer.Place(filepath.Join(a.paths.Home, p))
		}
		all[s.Kind()] = g
	}
	kept, err := in.KeptDirs(h.layer, st.Modules, unlinked)
	h.layer.Keep = slices.Collect(maps.Values(kept))
	h.layer.Kept = func(dir string) error {
		mod, name := in.NeededAt(h.layer, dir)
		if mod == "" {
			return nil // it is only needed as what a link leads to
		}
		st.Own(state.HomeDirs, mod, []string{name})
		return st.Save(h.statePath())
	}
	return all, err
}

// removeHome removes the links that still point at their target, or the
// directories that are empty, and records it. Anything else there now is the
// user's. What an unsafe legacy record names inside arcus's own data is only
// forgotten.
func (a *app) removeHome(h *half, st *state.State, s plan.Step, g homeRemoval, in plan.Input, save func() error) error {
	var dirs []string
	for _, n := range s.Names {
		host := g.at[n]
		if s.Kind() == state.HomeDirs {
			if !h.layer.OwnData(host) {
				dirs = append(dirs, host)
			}
			continue
		}
		_, target, _ := module.SplitLink(n)
		if h.layer.OwnDataOrAncestor(host) {
			continue
		}
		if got, err := os.Readlink(host); err == nil && got == filepath.Join(a.paths.Home, target) {
			if err := os.Remove(host); err != nil {
				return err // the record stays, for the next run
			}
		}
	}
	if err := h.layer.RemoveDirs(dirs, st.Modules); err != nil {
		return err
	}
	in.Reconcile(st, s.Kind(), g.present)
	return save()
}

// remove uninstalls or leaves what reconciling ownership releases, each step
// one kind. It refuses if that is no longer exactly what the plan showed. The
// packages of installs, on APT hosts, are installed in the same transaction.
func (a *app) remove(st *state.State, steps, installs []plan.Step, in plan.Input, r *system.Runner, save func() error) error {
	present, err := a.present(steps[0].Kind()) // all package kinds share one set
	if err != nil {
		return err
	}
	var remove, kept []string
	for _, s := range steps {
		if err := asShown(st, s, in, present); err != nil {
			return err
		}
		remove = append(remove, s.Names...)
		kept = append(kept, s.Kept...)
	}

	switch steps[0].Op {
	case plan.Remove, plan.RemoveLocal:
		// Marked last: if the removal fails, the module that lists them is
		// still on.
		repo := steps[0].Kind() != state.AUR
		switch {
		case len(installs) > 0:
			err = a.add(st, installs, remove, r, save)
		case len(remove) == 0:
		case repo:
			err = a.packages.Remove(r, remove)
		default:
			err = r.AURRemove(a.cfg.AURHelper, remove)
		}
		if err == nil && len(kept) > 0 {
			if repo {
				err = a.packages.Mark(r, false, kept)
			} else {
				err = r.AURMarkDeps(a.cfg.AURHelper, kept)
			}
		}
	case plan.Leave:
		for _, g := range remove {
			if err = r.LeaveGroup(a.user, g); err != nil {
				break
			}
		}
	case plan.RemoveAppImage:
		// Only the names the plan removes, each once more as arcus
		// recorded it; anything else stays. Turning off never stops here:
		// the records go either way.
		h := a.userHalf()
		for _, p := range steps[0].Names {
			path := filepath.Join(a.paths.Home, p)
			if h.layer.SymlinkedParent(path) != "" || !appimage.Removable(path, st.AppImages[p]) {
				if _, err := os.Lstat(path); err == nil {
					fmt.Fprintf(a.stderr, "warning: ~/%s changed since the plan was shown; it stays\n", p)
				}
				continue
			}
			if err := os.Remove(path); err != nil {
				fmt.Fprintf(a.stderr, "warning: removing ~/%s: %v; it stays\n", p, err)
			}
		}
	}
	if err != nil {
		// The record stays; the next run sees what is gone and converges.
		return err
	}
	for _, s := range steps {
		in.Reconcile(st, s.Kind(), present)
	}
	return save()
}

// disableUnits disables released units and unconditionally restores any
// collateral staying units in reEnable once any disable has been attempted,
// even if a later disable fails or context cancellation arrives. Ownership is
// reconciled and saved only after both disable and restoration succeed.
func (a *app) disableUnits(st *state.State, steps []plan.Step, reEnable []string, in plan.Input, r *system.Runner, save func() error) error {
	kind := steps[0].Kind()
	user := kind == state.UserUnits
	present, err := a.presentForRemoval(kind)
	if err != nil {
		return err
	}
	var want []string
	for _, s := range steps {
		want = append(want, s.Names...)
		want = append(want, s.Kept...)
	}
	want = slices.Compact(slices.Sorted(slices.Values(want)))
	got := slices.Compact(slices.Sorted(slices.Values(in.Removals(st, kind, present))))
	if !slices.Equal(got, want) {
		return fmt.Errorf("the %s to remove changed since the plan was shown (now %v); run the command again", kind, got)
	}

	var ran bool
	var disableErr error
	for _, s := range steps {
		if len(s.Names) == 0 {
			continue
		}
		ran = true
		if disableErr = r.Disable(user, s.Names, s.Now); disableErr != nil {
			break
		}
	}
	var reEnableErr error
	if ran && len(reEnable) > 0 {
		reEnableErr = a.reEnableUnits(kind, reEnable, r)
	}
	if disableErr != nil || reEnableErr != nil {
		return errors.Join(disableErr, reEnableErr)
	}
	in.Reconcile(st, kind, present)
	return save()
}

// reEnableUnits runs systemctl enable (never --now) on names and verifies each
// unit is enabled afterwards, naming any still-disabled units with the exact
// recovery command.
func (a *app) reEnableUnits(kind string, names []string, r *system.Runner) error {
	user := kind == state.UserUnits
	enableErr := r.Enable(user, names, false)
	after, presentErr := a.present(kind)
	if presentErr != nil {
		return errors.Join(enableErr, presentErr)
	}
	var missing []string
	for _, u := range names {
		if !after[u] {
			missing = append(missing, u)
		}
	}
	if len(missing) > 0 {
		cmd := "systemctl enable " + strings.Join(missing, " ")
		if user {
			cmd = "systemctl --user enable " + strings.Join(missing, " ")
		}
		return errors.Join(enableErr, fmt.Errorf("units still disabled after re-enable: %s; run '%s'", strings.Join(missing, " "), cmd))
	}
	return enableErr
}

// mkdir makes dir in $HOME and what is missing above it, and records for mod,
// which needs them, those that weren't there.
func (a *app) mkdir(st *state.State, mod, dir string) error {
	host := filepath.Join(a.paths.Home, dir)
	if a.userHalf().layer.OwnData(host) {
		return fmt.Errorf("~/%s: refusing to place a directory inside arcus's own data", dir)
	}
	var made []string
	for d := dir; d != "." && !exists(filepath.Join(a.paths.Home, d)); d = filepath.Dir(d) {
		made = append(made, d)
	}
	err := layer.MkdirAll(host)
	st.Own(state.HomeDirs, mod, slices.DeleteFunc(made, func(d string) bool { return !exists(filepath.Join(a.paths.Home, d)) }))
	return err
}

// link creates a home link of mod and its parent directories, or accepts an
// existing symlink that already points at the exact target. It refuses to
// replace anything else at the path, and refuses if any ledger records deployed
// files at, below, or above the path.
func (a *app) link(st *state.State, mod, name string) error {
	p, target, ok := module.SplitLink(name)
	if !ok {
		return fmt.Errorf("bad link %q", name)
	}
	host := filepath.Join(a.paths.Home, p)
	uh := a.userHalf()
	if uh.layer.OwnDataOrAncestor(host) {
		return fmt.Errorf("~/%s: refusing to place a link inside arcus's own data", p)
	}
	mods, err := uh.layer.LedgerCollisions(host, nil, nil)
	if err != nil {
		return err
	}
	if len(mods) > 0 {
		pronoun := mods[0]
		if len(mods) > 1 {
			pronoun = "them"
		}
		return fmt.Errorf("~/%s has files deployed by %s; turn %s off or drop the link instead of moving it away", p, strings.Join(mods, ", "), pronoun)
	}
	want := filepath.Join(a.paths.Home, target)
	if _, err := os.Lstat(host); err == nil {
		if dest, rerr := os.Readlink(host); rerr == nil && dest == want {
			return nil
		}
		return fmt.Errorf("~/%s already exists and isn't a link to ~/%s: move it away, then run the command again", p, target)
	} else if !errors.Is(err, iofs.ErrNotExist) {
		return err
	}
	if err := a.mkdir(st, mod, filepath.Dir(p)); err != nil {
		return err
	}
	return os.Symlink(want, host)
}
