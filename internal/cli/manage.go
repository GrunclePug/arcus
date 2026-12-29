package cli

import (
	"cmp"
	"errors"
	"fmt"
	iofs "io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/grunclepug/arcus/internal/host"
	"github.com/grunclepug/arcus/internal/layer"
	"github.com/grunclepug/arcus/internal/machine"
	"github.com/grunclepug/arcus/internal/module"
	"github.com/grunclepug/arcus/internal/state"
	"github.com/grunclepug/rig/atomicfile"
)

const moduleTemplate = `# Files in home/ are linked into $HOME, except direct files in user systemd
# unit dirs (copied like system/). Files in system/etc and system/usr/local
# are copied to /etc and /usr/local, owned by root.
# Each own build in packages.local has its PKGBUILD in pkg/<name>/.
description = ""
category  = ""

requires  = []
conflicts = []
groups    = []
dirs      = []

[packages]
pacman = []
aur    = []
local  = []
apt    = []

[units]
system = []
user   = []
now    = false

# [appimages.name]
# url    = "https://..."
# sha256 = ""
# path   = "Applications/name.AppImage"
`

// cmdNew creates a module skeleton in ~/.config/arcus/modules, or with
// --unlisted a module listing what no module that's on lists.
func (a *app) cmdNew(args []string) error {
	var o opts
	fs := a.flags("new", &o, false, false)
	capture := fs.Bool("unlisted", false, "list what this machine has that no module that's on lists")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: arcus new [--unlisted] <name>")
	}
	name := fs.Arg(0)
	if err := module.ValidateName(name); err != nil {
		return err
	}
	if name == machine.Name {
		return fmt.Errorf("%q is the machine module's name; 'arcus machine' writes it", name)
	}
	if err := a.load(&o); err != nil {
		return err
	}
	// The name may be one that an interrupted rename still needs.
	if err := a.checkInterrupted(); err != nil {
		return err
	}
	if a.profiles[name] != nil {
		return fmt.Errorf("%q is already a profile (%s)", name, a.profiles[name].Path)
	}
	if m := a.modules[name]; m != nil {
		return fmt.Errorf("module %q already exists at %s", name, m.Dir)
	}

	dir := filepath.Join(a.paths.Config, "modules", name)
	content := moduleTemplate
	var u *unlisted
	if *capture {
		if a.packages.Name() != state.Pacman {
			return errors.New("'arcus new --unlisted' is only available on Arch; Debian and Ubuntu mark base system packages manual, so create a module with 'arcus new <name>'")
		}
		var err error
		if u, err = a.unlisted(); err != nil {
			return err
		}
		if u.empty() {
			u.printLeftOut(a.stdout)
			fmt.Fprintln(a.stdout, "Nothing arcus can manage is unlisted; no module written.")
			return nil
		}
		content = u.manifest()
		if _, err := module.Parse(name, dir, content); err != nil {
			return fmt.Errorf("the module would not load: %w", err)
		}
	}

	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	// A directory without a module.toml isn't a module yet, but the files
	// in it would be deployed with the listing; --unlisted starts empty.
	mkdir := os.Mkdir
	if u == nil {
		mkdir = os.MkdirAll
	}
	if err := mkdir(dir, 0o755); err != nil {
		if errors.Is(err, iofs.ErrExist) {
			return fmt.Errorf("%s already exists; move it away or pick another name", dir)
		}
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, module.ManifestFile), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("creating module %q: %w", name, err)
	}
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if u == nil {
		fmt.Fprintf(a.stdout, "Created %s.\n", dir)
		return nil
	}
	fmt.Fprintf(a.stdout, "Created %s: %d pacman, %d aur, %d units, %d groups.\n", dir, len(u.pacman), len(u.aur), len(u.system)+len(u.user), len(u.groups))
	u.printLeftOut(a.stdout)
	fmt.Fprintf(a.stdout, "Review it, then 'arcus on %s'.\n", name)
	if !u.machineOn {
		fmt.Fprintf(a.stdout, "The machine module isn't on, so the kernel, bootloader and drivers ended up in this module. "+
			"To keep them apart, remove it with 'arcus rm %s', run 'arcus machine' and 'arcus on machine', then run this again.\n", name)
	}
	return nil
}

// module returns the user module called name; machine-local ones belong to
// arcus machine.
func (a *app) module(name string) (*module.Module, error) {
	m := a.modules[name]
	switch {
	case m == nil:
		return nil, fmt.Errorf("module %q does not exist", name)
	case filepath.Dir(m.Dir) == a.paths.Machine:
		return nil, fmt.Errorf("%q is machine-local (%s); 'arcus machine' writes it", name, m.Dir)
	}
	return m, nil
}

// references lists the modules (requires, conflicts) and profiles that name
// a module.
func (a *app) references(name string) []string {
	var refs []string
	for other, m := range a.modules {
		if slices.Contains(m.Requires, name) || slices.Contains(m.Conflicts, name) {
			refs = append(refs, "module "+other)
		}
	}
	for other, p := range a.profiles {
		if slices.Contains(p.Modules, name) {
			refs = append(refs, "profile "+other)
		}
	}
	slices.Sort(refs)
	return refs
}

// inUse fails if the host file wants name on, a profile or another module
// names it, or either half still records anything for it, which an
// interrupted rename may do under another name.
func (a *app) inUse(o *opts, name string) error {
	if err := a.checkInterrupted(); err != nil {
		return err
	}
	if refs := a.references(name); len(refs) > 0 {
		return fmt.Errorf("%s refer to %q; remove those references first", strings.Join(refs, ", "), name)
	}
	path, err := a.hostPath()
	if err != nil {
		return err
	}
	if f, err := host.Load(path); err == nil {
		if in, err := a.selection(f); err == nil && slices.Contains(in.Desired, name) {
			return fmt.Errorf("%q is on; turn it off first ('arcus off %s')", name, name)
		}
	} else if !errors.Is(err, iofs.ErrNotExist) {
		return err
	}

	for _, h := range []*half{a.userHalf(), a.systemHalf()} {
		st, err := h.loadState()
		if err != nil {
			return err
		}
		if used, err := hasRecords(h, st, name); err != nil || used {
			return errors.Join(err, fmt.Errorf("the %s half still records files or resources of %q; run 'arcus apply' first", h.name, name))
		}
	}
	return nil
}

// cmdRm deletes a user module that is off and leaves nothing behind.
func (a *app) cmdRm(args []string) error {
	var o opts
	fs := a.flags("rm", &o, true, false)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: arcus rm [-y] <name>")
	}
	name := fs.Arg(0)
	if err := a.load(&o); err != nil {
		return err
	}
	lock, err := a.userHalf().lock(true)
	if err != nil {
		return err
	}
	defer lock.Close()

	m, err := a.module(name)
	if err != nil {
		return err
	}
	if err := a.inUse(&o, name); err != nil {
		return err
	}
	if o.dry {
		fmt.Fprintf(a.stdout, "Would delete %s.\n", m.Dir)
		return nil
	}
	if !o.yes && !a.confirm(fmt.Sprintf("Delete %s?", m.Dir), false) {
		return errors.New("cancelled, nothing was deleted")
	}

	// A module directory that is a symlink (into a dotfiles repository, say)
	// loses only the link.
	if info, err := os.Lstat(m.Dir); err == nil && info.Mode()&os.ModeSymlink != 0 {
		if err := os.Remove(m.Dir); err != nil {
			return err
		}
		fmt.Fprintf(a.stdout, "Removed the link %s; its target was left alone.\n", m.Dir)
	} else {
		if err := os.RemoveAll(m.Dir); err != nil {
			return err
		}
		fmt.Fprintf(a.stdout, "Deleted %s.\n", m.Dir)
	}
	return nil
}

// cmdMv renames a user module, including its deployed layers, ownership
// records and its entry in the host file. Each half records the rename before
// its first change (layer.Renaming), the user half for the whole command, so
// running an interrupted mv again finishes it.
func (a *app) cmdMv(args []string) (err error) {
	var o opts
	fs := a.flags("mv", &o, false, false)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		return errors.New("usage: arcus mv <old> <new>")
	}
	oldName, newName := fs.Arg(0), fs.Arg(1)
	if err := module.ValidateName(newName); err != nil {
		return err
	}
	if newName == machine.Name {
		return fmt.Errorf("%q is the machine module's name; 'arcus machine' writes it", newName)
	}
	if err := a.load(&o); err != nil {
		return err
	}
	uh, sh := a.userHalf(), a.systemHalf()
	lock, err := a.lockUser(true)
	if err != nil {
		return err
	}
	defer lock.Close()
	defer func() { a.record(err != nil) }()

	// begun is the record of an interrupted run of this same rename, in
	// either half; resume says there is one.
	begun := map[*half]*layer.Renaming{}
	for _, h := range []*half{uh, sh} {
		r, err := h.layer.LoadRenaming()
		if err != nil {
			return err
		}
		if r != nil && (r.Old != oldName || r.New != newName) {
			return h.layer.CheckRenaming()
		}
		if r != nil {
			begun[h] = r
		}
	}
	resume := len(begun) > 0
	if resume {
		// A killed run may have stopped between a change and its fsync. The
		// steps below skip what is done, so get that onto the disk first.
		syscall.Sync()
	}

	var m *module.Module
	var oldDir, newDir string
	moved := false // an interrupted run already renamed the module directory
	if resume {
		r := begun[uh]
		if r == nil {
			r = begun[sh]
		}
		oldDir, newDir = r.OldDir, r.NewDir
		if m = a.modules[oldName]; m == nil || m.Dir != oldDir {
			m, moved = a.modules[newName], true
		}
		if m == nil || moved && m.Dir != newDir {
			return fmt.Errorf("%w; neither %s nor %s holds the module, so put it back first", cmp.Or(uh.layer.CheckRenaming(), sh.layer.CheckRenaming()), oldDir, newDir)
		}
	} else {
		if m, err = a.module(oldName); err != nil {
			return err
		}
		oldDir, newDir = m.Dir, filepath.Join(filepath.Dir(m.Dir), newName)
	}
	if refs := a.references(oldName); len(refs) > 0 {
		return fmt.Errorf("%s refer to %q; change them to %q first", strings.Join(refs, ", "), oldName, newName)
	}
	if !moved {
		if a.modules[newName] != nil || a.profiles[newName] != nil {
			return fmt.Errorf("a module or profile named %q already exists", newName)
		}
		if _, err := os.Lstat(newDir); err == nil {
			return fmt.Errorf("%s already exists", newDir)
		} else if !errors.Is(err, iofs.ErrNotExist) {
			return err
		}
		if err := layer.VerifyWritePrivilege(newDir); err != nil {
			return err
		}
	}

	path, err := a.hostPath()
	if err != nil {
		return err
	}
	f, err := host.Load(path)
	if err != nil && !errors.Is(err, iofs.ErrNotExist) {
		return err
	}
	selected := f != nil && slices.Contains(f.Modules, oldName)
	if f != nil && slices.Contains(f.Modules, newName) && (selected || !resume) {
		return fmt.Errorf("host file already lists %q", newName)
	}
	ust, err := uh.loadState()
	if err != nil {
		return err
	}
	inUser, err := hasRecords(uh, ust, oldName)
	if err != nil {
		return err
	}
	if err := uh.layer.CheckRename(oldName, newName, oldDir, newDir, ust.Modules); err != nil {
		return err
	}
	if begun[uh] == nil && ust.Has(newName) {
		return fmt.Errorf("the user half still records resources of %q; run 'arcus apply' or 'arcus doctor --fix' first", newName)
	}
	sst, err := sh.loadState()
	if err != nil {
		return err
	}
	inSystem, err := hasRecords(sh, sst, oldName)
	if err != nil {
		return err
	}
	inSystem = inSystem || begun[sh] != nil
	if inSystem {
		if err := a.checkOwner(); err != nil {
			return err
		}
	}
	if !resume {
		// An interrupted run may have renamed the system half already; before
		// the first one, nothing there may have the new name.
		if sst.Has(newName) {
			return fmt.Errorf("the system half still records resources of %q; run 'arcus apply' or 'arcus doctor --fix' first", newName)
		}
		if err := sh.layer.CheckRenameLedgers(oldName, newName, sst.Modules); err != nil {
			return err
		}
	}

	// Renaming a module nothing selects or records changes no state: like
	// new and rm, it isn't recorded.
	if resume || inUser || inSystem || selected {
		if err := a.begin(); err != nil {
			return err
		}
		if _, err := uh.layer.BeginRename(oldName, newName, oldDir, newDir, ust.Modules); err != nil {
			return err
		}
	}
	// From here on an error leaves the record, and with it everything but
	// this same command refused, unless nothing has changed yet.
	again := fmt.Sprintf("fix this and re-run 'arcus mv %s %s' to finish", oldName, newName)

	// Rename the system half first: copy layers never touch the module
	// directory on disk, so a root refusal or cancelled sudo leaves the
	// module directory and user half untouched.
	if inSystem {
		args := rootArgs("mv", a.paths.Home, a.paths.Config, a.paths.UserState, oldName, newName, oldDir, newDir)
		if err := a.sudo(args); err != nil {
			// Root records the rename before its first change, too. But a
			// sudo that was killed, now or in the run this one resumes, may
			// have left it running.
			exit, ok := errors.AsType[*exec.ExitError](err)
			killed := ok && !exit.Exited()
			if unchanged, cerr := unrenamed(sh, oldName); cerr != nil || !unchanged || killed || resume {
				return errors.Join(fmt.Errorf("renaming the system layer (%s): %w", again, err), cerr)
			}
			return errors.Join(fmt.Errorf("renaming the system layer (nothing was changed): %w", err), uh.layer.FinishRename())
		}
	}
	if inUser && inSystem {
		if err := uh.layer.CheckRename(oldName, newName, oldDir, newDir, ust.Modules); err != nil {
			return fmt.Errorf("renaming the user layer (the system half was already renamed; %s): %w", again, err)
		}
	}
	if !moved {
		if err := os.Rename(oldDir, newDir); err != nil {
			if inSystem || resume {
				return fmt.Errorf("renaming the module directory (%s): %w", again, err)
			}
			return errors.Join(fmt.Errorf("renaming the module directory: %w", err), uh.layer.FinishRename())
		}
		a.crashPoint()
	}
	// Also after an interrupted run, which may have stopped right before it.
	if err := atomicfile.SyncDir(filepath.Dir(newDir)); err != nil {
		return fmt.Errorf("renaming the module directory (%s): %w", again, err)
	}
	delete(a.modules, oldName)
	m.Name, m.Dir = newName, newDir
	a.modules[newName] = m

	if inUser {
		if err := a.renameHalf(a.userHalf(), oldName, newName, oldDir, newDir); err != nil {
			return fmt.Errorf("%w (%s)", err, again)
		}
	}
	if selected {
		f.Modules[slices.Index(f.Modules, oldName)] = newName
		if err := f.Save(); err != nil {
			return fmt.Errorf("%w (%s)", err, again)
		}
		a.crashPoint()
	}
	if err := uh.layer.FinishRename(); err != nil {
		return fmt.Errorf("%w (%s)", err, again)
	}
	fmt.Fprintf(a.stdout, "Renamed %q to %q.\n", oldName, newName)
	return nil
}
