package cli

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/grunclepug/arcus/internal/plan"
	"github.com/grunclepug/arcus/internal/state"
	"github.com/grunclepug/arcus/internal/system"
)

// cmdClean makes the installed packages match the modules that are on:
// what they list (or what is protected) is marked explicitly installed,
// other packages that something needs are marked as dependencies, and the
// rest is removed. It runs only when the system matches the host file, so
// it never races apply over packages arcus installed.
func (a *app) cmdClean(args []string) (err error) {
	var o opts
	fs := a.flags("clean", &o, true, false)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: arcus clean [-y] [-n]")
	}
	if err := a.load(&o); err != nil {
		return err
	}
	lock, err := a.lockUser(!o.dry)
	if err != nil {
		return err
	}
	defer lock.Close()
	defer func() { a.record(err != nil) }()

	if err := a.checkInterrupted(); err != nil {
		return err
	}
	in, err := a.hostSelection(&o)
	if err != nil {
		return err
	}
	pending, err := a.plan(in, false, nil)
	if err != nil {
		return err
	}
	if len(pending) > 0 {
		return fmt.Errorf("the system doesn't match the host file ('arcus plan' shows %d step(s)); run 'arcus apply' first", len(pending))
	}
	// With -y nobody reads the plan, and root does what it always did.
	shown := o.dry || !o.yes
	steps, err := a.clean(in, shown)
	if err != nil {
		return err
	}
	a.printPlan(steps)
	if o.dry || len(steps) == 0 {
		return nil
	}
	if err := a.checkOwner(); err != nil {
		return err
	}
	if !o.yes && !a.proceed(plan.Surprises(steps, in, a.paths.Home, a.root)) {
		return errors.New("cancelled, nothing was changed")
	}
	if err := a.begin(); err != nil {
		return err
	}
	args = append(rootArgs("clean", a.paths.Home, a.paths.Config, a.paths.UserState, cleanHash(steps, shown)), in.Desired...)
	if err := a.sudo(args); err != nil {
		return fmt.Errorf("clean failed: %w", err)
	}
	return nil
}

// wasShown starts the hash of a plan that somebody was shown. It makes root hold
// pacman to what that plan says goes.
const wasShown = "shown-"

// cleanHash is what root compares.
func cleanHash(steps []plan.Step, shown bool) string {
	if shown {
		return wasShown + plan.Hash(steps)
	}
	return plan.Hash(steps)
}

// clean queries the package manager and plans arcus clean. shown makes the plan
// name everything that goes.
func (a *app) clean(in plan.Input, shown bool) ([]plan.Step, error) {
	var p plan.Installed
	var err error
	if p.All, err = a.packages.Installed(); err != nil {
		return nil, err
	}
	if p.Explicit, err = a.packages.Explicit(); err != nil {
		return nil, err
	}
	keep := in.Listed()
	var promote []string
	for _, n := range slices.Sorted(maps.Keys(p.All)) {
		if keep[n] && !p.Explicit[n] {
			promote = append(promote, n)
		}
	}
	if p.Unrequired, err = a.packages.Unrequired(promote); err != nil {
		return nil, err
	}
	if shown && len(p.Unrequired) > 0 && in.Supports(state.Pacman) {
		if p.Packages, err = system.Info("-Qi"); err != nil {
			return nil, err
		}
	}
	steps := plan.Clean(in, p)
	for _, s := range steps {
		if s.Op == plan.RemoveUnlisted {
			if err := a.packages.CheckRemove(s.Names); err != nil {
				return nil, err
			}
		}
	}
	return steps, nil
}

// runClean carries out the steps of arcus clean, as root. If somebody was shown
// them, it stops where pacman would remove more than that.
func (a *app) runClean(steps []plan.Step, shown bool, r *system.Runner) error {
	for _, s := range steps {
		var err error
		switch s.Op {
		case plan.MarkExplicit:
			err = a.packages.Mark(r, true, s.Names)
		case plan.MarkDeps:
			err = a.packages.Mark(r, false, s.Names)
		case plan.RemoveUnlisted:
			if shown && a.packages.Name() == state.Pacman {
				more, err := unshown(s.Names, s.Along)
				if err != nil {
					return err
				}
				if len(more) > 0 {
					return fmt.Errorf("pacman would also remove what the plan didn't show: %s; nothing was removed", strings.Join(more, " "))
				}
			}
			err = a.packages.Remove(r, s.Names)
		default:
			err = fmt.Errorf("unknown clean step %q", s.Op)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
