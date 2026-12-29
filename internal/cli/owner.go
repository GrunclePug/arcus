package cli

import (
	"errors"
	"fmt"
	iofs "io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/grunclepug/arcus/internal/config"
	"github.com/grunclepug/arcus/internal/state"
	"github.com/grunclepug/arcus/internal/system"
)

// runOwner is the account and the directories that this run plans from.
func (a *app) runOwner() state.Owner {
	uid := a.uid
	if a.euid == 0 {
		uid = a.sudoUID
	}
	return state.Owner{UID: uid, Home: filepath.Clean(a.paths.Home), Config: filepath.Clean(a.paths.Config), State: filepath.Clean(a.paths.UserState)}
}

// systemOwner returns whose the system half is. When none is recorded, it is
// whoever runs arcus, except that an account with a config or a host file in
// the usual place of its home, by its passwd entry, manages the system from
// there.
func (a *app) systemOwner(st *state.State) (state.Owner, error) {
	if st.Owner != nil {
		return *st.Owner, nil
	}
	owner := a.runOwner()
	home, err := system.Home(owner.UID)
	if err != nil || !filepath.IsAbs(home) {
		return owner, err
	}
	usual, err := config.UserPaths(home, a.root, func(string) string { return "" })
	if err != nil {
		return owner, err
	}
	if exists(usual.Config) {
		owner.Home, owner.Config = home, usual.Config
	}
	if exists(usual.HostFile()) {
		owner.Home, owner.State = home, usual.UserState
	}
	return owner, nil
}

// checkOwner refuses to change the system from another account or home than
// the one its state belongs to: the host file there doesn't list what is on
// here, so all of it would be removed.
func (a *app) checkOwner() error {
	st, err := a.systemHalf().loadState()
	if err != nil {
		return err
	}
	return a.checkOwnerOf(st)
}

// checkOwnerOf is checkOwner for a loaded state.
func (a *app) checkOwnerOf(st *state.State) error {
	owner, err := a.systemOwner(st)
	if err != nil {
		return fmt.Errorf("can't tell whose the system state in %s is: %w; if this account and home are to manage it, run 'arcus claim' first", a.paths.SystemState, err)
	}
	wrong := ownerDiff(a.runOwner(), owner, sameDir)
	if len(wrong) == 0 {
		return nil
	}
	return fmt.Errorf("the system state in %s belongs to another account or home: %s; run arcus as that account with its own HOME and XDG directories, or, to manage this system from here from now on, run 'arcus claim' first",
		a.paths.SystemState, strings.Join(wrong, ", "))
}

// ownerDiff says what differs between the owner a run has and the one it
// should have, going by same for the directories.
func ownerDiff(run, want state.Owner, same func(a, b string) bool) []string {
	var diff []string
	if run.UID != want.UID {
		diff = append(diff, fmt.Sprintf("the user is uid %d, not %d", run.UID, want.UID))
	}
	for _, d := range []struct{ what, run, want string }{
		{"the home", run.Home, want.Home},
		{"the config", run.Config, want.Config},
		{"the host file's directory", run.State, want.State},
	} {
		if !same(d.run, d.want) {
			diff = append(diff, fmt.Sprintf("%s is %q, not %q", d.what, d.run, d.want))
		}
	}
	return diff
}

// sameDir reports whether two names, maybe through a link, are of one directory.
// It takes a relative path, which only a damaged record has, for none: it would
// lead somewhere below wherever arcus runs.
func sameDir(a, b string) bool {
	if !filepath.IsAbs(a) || !filepath.IsAbs(b) {
		return false
	}
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	x, xerr := os.Stat(a)
	y, yerr := os.Stat(b)
	return xerr == nil && yerr == nil && os.SameFile(x, y)
}

// exists takes a path that can't be looked at for one that is there. A home
// such as /dev/null has nothing below it.
func exists(path string) bool {
	_, err := os.Stat(path)
	return !errors.Is(err, iofs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR)
}

// checkRootOwner is the root side of checkOwner, under the system lock: sudo
// sets the uid, and the directories are the ones the plan is recomputed from.
// A new owner is left to saveOwner.
func (a *app) checkRootOwner(h *half) error {
	st, err := h.loadState()
	if err != nil {
		return err
	}
	if err := a.checkOwnerOf(st); err != nil {
		return err
	}
	if st.Owner == nil {
		owner := a.runOwner()
		h.owner = &owner
	}
	return nil
}

// cmdClaim moves the system half to the account and home of this run. It has
// no -y: a script that sets HOME must not get past checkOwner by habit.
func (a *app) cmdClaim(args []string) (err error) {
	var o opts
	fs := a.flags("claim", &o, false, false)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: arcus claim")
	}
	if err := a.load(&o); err != nil {
		return err
	}
	lock, err := a.lockUser(true)
	if err != nil {
		return err
	}
	defer lock.Close()
	defer func() { a.record(err != nil) }()

	st, err := a.systemHalf().loadState()
	if err != nil {
		return err
	}
	var diff []string
	if owner, err := a.systemOwner(st); err != nil {
		diff = []string{"no owner is recorded, and it can't be told: " + err.Error()}
	} else if diff = ownerDiff(a.runOwner(), owner, func(a, b string) bool { return a == b }); len(diff) == 0 {
		if st.Owner != nil {
			fmt.Fprintf(a.stdout, "The system state in %s already belongs to this account and home.\n", a.paths.SystemState)
			return nil
		}
		diff = []string{"no owner is recorded yet"}
	}
	fmt.Fprintf(a.stdout, "root  manage the system state in %s from here:\n", a.paths.SystemState)
	for _, d := range diff {
		fmt.Fprintf(a.stdout, "        %s\n", sanitizeTerminal(d))
	}
	fmt.Fprintf(a.stdout, "The next 'arcus apply' turns off what %s doesn't have on.\n", sanitizeTerminal(a.paths.HostFile()))
	if !a.confirm("Proceed?", false) {
		return errors.New("cancelled, nothing was changed")
	}
	if err := a.begin(); err != nil {
		return err
	}
	if err := a.sudo(rootArgs("claim", a.paths.Home, a.paths.Config, a.paths.UserState)); err != nil {
		return fmt.Errorf("claiming the system state: %w", err)
	}
	fmt.Fprintln(a.stdout, "Done. Look at 'arcus plan' before you apply.")
	return nil
}
