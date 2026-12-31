// Package plan computes the ordered steps that bring the system in line with
// a desired set of modules. It only reads; executing is the caller's job.
package plan

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	iofs "io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/grunclepug/arcus/internal/appimage"
	"github.com/grunclepug/arcus/internal/layer"
	"github.com/grunclepug/arcus/internal/module"
	"github.com/grunclepug/arcus/internal/state"
	"github.com/grunclepug/arcus/internal/system"
)

// Stage groups steps that run together, in this order: teardown first (so a
// conflicting package or file is gone before its replacement arrives), then
// packages, then setup. Repository packages come before own builds are
// built, so a build finds the dependencies its module lists installed.
// Own builds that need other pending own builds alternate between Build
// and LocalPackages, one pair per batch (see Local). Each run of a root
// stage is one sudo call.
type Stage int

const (
	UserTeardown   Stage = iota + 1 // user units disabled, home layers off
	SystemTeardown                  // groups left, system units disabled, system layers off, packages marked explicit
	AURRemove                       // AUR packages removed
	Packages                        // pacman packages and own builds removed, pacman packages installed
	Build                           // own builds of one batch made from their recipes (makepkg, as the user)
	LocalPackages                   // own builds of one batch installed
	AURInstall                      // AUR packages installed
	SystemSetup                     // system layers on, system units enabled, groups joined
	UserSetup                       // home layers on, user units enabled
)

var stageNames = map[Stage]string{
	UserTeardown: "user teardown", SystemTeardown: "system teardown", AURRemove: "AUR removal",
	Packages: "package", Build: "build", LocalPackages: "own build install", AURInstall: "AUR install",
	SystemSetup: "system setup", UserSetup: "user setup",
}

// Name returns a short description for messages.
func (s Stage) Name() string {
	if name, ok := stageNames[s]; ok {
		return name
	}
	return fmt.Sprintf("stage %d", int(s))
}

// Root reports whether the stage runs as root.
func (s Stage) Root() bool {
	return s == SystemTeardown || s == Packages || s == LocalPackages || s == SystemSetup
}

// Step operations.
const (
	LayerOff = "layer-off"
	LayerOn  = "layer-on"
	Restack  = "restack" // the layer of Module and every layer above it are redeployed, in the order of Names
	Remove   = "remove"  // packages
	Install  = "install"
	Disable  = "disable" // units
	Enable   = "enable"
	ReEnable = "re-enable" // units in a staying module's Also= closure restored after disable took them along
	Unwant   = "unwant"    // links of units that stay enabled, which their new files don't ask for
	Leave    = "leave"     // groups
	Join     = "join"

	BuildLocal   = "build" // own builds: makepkg into the cache
	InstallLocal = "install-local"
	RemoveLocal  = "remove-local"

	RemoveConflicting = "remove-conflicting" // installed packages that the next install conflicts with

	HandOver = "hand-over" // ownership moves to the modules that list the resources now, or is dropped
	Adopt    = "adopt"     // resources already there become recorded for the module that lists them
	Mkdir    = "mkdir"     // home directories
	Rmdir    = "rmdir"
	Link     = "link" // home links
	Unlink   = "unlink"

	// AppImages: a download (an install or an update), one per file, and
	// the removal of those arcus installed.
	InstallAppImage = "install-appimage"
	RemoveAppImage  = "remove-appimage"

	// Packages taken over that were installed as dependencies become
	// explicitly installed, like the ones arcus installs.
	MarkAdopted = "mark-adopted"

	// arcus clean: install reasons follow the modules, the rest is removed.
	// Before a removal, MarkExplicit keeps listed packages from going along.
	MarkExplicit   = "mark-explicit"
	MarkDeps       = "mark-deps"
	RemoveUnlisted = "remove-unlisted"
)

// Step is one action. Install, Enable and Join steps name the module the
// resources are recorded for; Disable steps name the module that owned them.
type Step struct {
	Stage   Stage    `json:"stage"`
	Op      string   `json:"op"`
	Module  string   `json:"module,omitempty"`
	Names   []string `json:"names,omitempty"`
	Now     bool     `json:"now,omitempty"`     // units: also start or stop them
	Changes []string `json:"changes,omitempty"` // "+ path", "- path", "~ path" (changed module), "! path" (replaced)
	Recipe  string   `json:"recipe,omitempty"`  // own builds: hash of the recipe to build or install
	Of      string   `json:"of,omitempty"`      // explicit resource kind when the operation does not imply it
	// Package removals: released packages that stay installed, marked as
	// dependencies, because packages outside the removal need them.
	Kept []string `json:"kept,omitempty"`
	// Digests binds each activated or restacked system module to the SHA-256
	// digest of its planned (host, mode, sha256) entries so root verifies the
	// exact files shown at confirmation time.
	Digests map[string]string `json:"digests,omitempty"`
	// Along are the packages that come or go with Names: dependencies of an
	// install or a build, or what a removal takes along. It is what the user is
	// shown and not part of the hash. Installs and builds have it only in a plan
	// that is made to be asked about.
	Along []string `json:"-"`
	// Look says what needs a look before a yes and doesn't show from the
	// operation (see Surprises). It isn't part of the hash either.
	Look []string `json:"-"`
	// Odd are the files that made the layer steps of this half need one, and why.
	Odd []string `json:"-"`
	// Sensitive are the paths that decide who can log in or use sudo among those
	// that the layer steps of this half change or a new module has. It isn't part
	// of the hash either.
	Sensitive []string `json:"-"`
}

// Kind returns the ownership kind a resource step works on, or "" for layers.
func (s Step) Kind() string {
	switch {
	case s.Of != "":
		return s.Of
	case s.Op == BuildLocal || s.Op == InstallLocal || s.Op == RemoveLocal:
		return state.Local
	case s.Op == Remove || s.Op == Install:
		if s.Stage == Packages {
			return state.Pacman
		}
		return state.AUR
	case s.Op == Disable || s.Op == Enable || s.Op == ReEnable:
		if s.Stage.Root() {
			return state.SystemUnits
		}
		return state.UserUnits
	case s.Op == Leave || s.Op == Join:
		return state.Groups
	case s.Op == Mkdir || s.Op == Rmdir:
		return state.HomeDirs
	case s.Op == Link || s.Op == Unlink:
		return state.HomeLinks
	case s.Op == InstallAppImage || s.Op == RemoveAppImage:
		return state.HomeAppImages
	}
	return ""
}

// Input is what both halves are planned from.
type Input struct {
	// Desired is the resolved desired modules in stack order.
	Desired    []string
	Modules    module.Set
	Protected  []string
	Repository string // state.Apt on apt hosts; the default is state.Pacman
	// Rebuild forces these own builds to be built and installed again.
	Rebuild []string
	// Enable, in the root process, lists the system units that the confirmed
	// plan enables. By now one may count as enabled already: a stage before
	// installed the unit file that a leftover enablement link points at, or
	// the user couldn't read it. Root still enables them, as it was shown. It
	// is nil only while planning anything but the setup in the root process.
	Enable []string
	// Unwant, in the root process, lists the unit links that the confirmed plan
	// removes at this stage. Root removes these and no others: by now the files
	// that asked for them can be gone. It is nil only in the user's process.
	Unwant []string
}

// RepositoryKind returns the package ownership kind for this host.
func (in Input) RepositoryKind() string {
	if in.Repository == state.Apt {
		return state.Apt
	}
	return state.Pacman
}

// Supports reports whether kind applies to this host.
func (in Input) Supports(kind string) bool {
	switch kind {
	case state.Pacman, state.AUR, state.Local:
		return in.RepositoryKind() == state.Pacman
	case state.Apt:
		return in.RepositoryKind() == state.Apt
	default:
		return true
	}
}

// Declares returns what each desired module lists for kind.
func (in Input) Declares(kind string) map[string][]string {
	if !in.Supports(kind) {
		return nil
	}
	out := make(map[string][]string, len(in.Desired))
	for _, name := range in.Desired {
		m := in.Modules[name]
		if m == nil {
			continue
		}
		switch kind {
		case state.Pacman:
			out[name] = m.Packages.Pacman
		case state.Apt:
			out[name] = m.Packages.Apt
		case state.AUR:
			out[name] = m.Packages.AUR
		case state.Local:
			out[name] = m.Packages.Local
		case state.SystemUnits:
			out[name] = m.Units.System
		case state.UserUnits:
			out[name] = m.Units.User
		case state.Groups:
			out[name] = m.Groups
		case state.HomeDirs:
			out[name] = m.Dirs
		case state.HomeLinks:
			out[name] = m.LinkNames()
		case state.HomeAppImages:
			out[name] = m.AppImagePaths()
		}
	}
	return out
}

// packagesCome reports whether the run installs a package or an own build, going
// by the packages in installed and the state of the system half.
func (in Input) packagesCome(installed map[string]bool, st *state.State) (bool, error) {
	for _, kind := range []string{in.RepositoryKind(), state.AUR} {
		for _, pkgs := range in.Declares(kind) {
			if slices.ContainsFunc(pkgs, func(p string) bool { return !installed[p] }) {
				return true, nil
			}
		}
	}
	local, err := localInstalls(in, Half{State: st, Installed: installed})
	return len(local) > 0, err
}

// protected applies only to packages.
func (in Input) protected(kind string) []string {
	if kind == state.Pacman || kind == state.Apt || kind == state.AUR || kind == state.Local {
		return in.Protected
	}
	return nil
}

// otherPackageKinds returns the Arch package kinds that a package released
// from kind can hand over to without uninstalling or demoting it, in fixed
// order.
func otherPackageKinds(kind string) []string {
	switch kind {
	case state.Pacman:
		return []string{state.AUR, state.Local}
	case state.AUR:
		return []string{state.Pacman, state.Local}
	case state.Local:
		return []string{state.Pacman, state.AUR}
	}
	return nil
}

// keptForKinds returns the other Arch package kinds in fixed order whose
// desired modules declare pkg.
func (in Input) keptForKinds(kind, pkg string) []string {
	var dst []string
	for _, other := range otherPackageKinds(kind) {
		declares := in.Declares(other)
		for _, name := range in.Desired {
			if slices.Contains(declares[name], pkg) {
				dst = append(dst, other)
				break
			}
		}
	}
	return dst
}

// keepOnRelease returns the names of kind that reconciling must not remove:
// protected packages, plus for Arch package kinds any package a desired module
// declares in another Arch package kind.
func (in Input) keepOnRelease(kind string) []string {
	keep := slices.Clone(in.protected(kind))
	for _, other := range otherPackageKinds(kind) {
		declares := in.Declares(other)
		for _, name := range in.Desired {
			keep = append(keep, declares[name]...)
		}
	}
	return keep
}

// Removals returns what reconciling kind would remove, without changing st.
func (in Input) Removals(st *state.State, kind string, present map[string]bool) []string {
	return in.Reconcile(st.Clone(), kind, present)
}

// Reconcile updates st's ownership record for kind as if the removals it
// returns were carried out.
func (in Input) Reconcile(st *state.State, kind string, present map[string]bool) []string {
	declares := in.Declares(kind)
	if declares == nil {
		return nil
	}
	if kind == state.HomeDirs {
		// A recorded directory can't go while a module needs it, so that module
		// keeps the record. One that makes way for a link of the module goes.
		declares = in.neededDirs()
		for name, dirs := range declares {
			m := in.Modules[name]
			declares[name] = slices.DeleteFunc(dirs, func(d string) bool {
				return m.Links[d] != "" && !slices.Contains(m.Dirs, d)
			})
		}
	}
	return st.Reconcile(kind, in.Desired, declares, in.keepOnRelease(kind), present)
}

// neededDirs returns the directories in $HOME that each desired module needs:
// those it lists, and all above them, its links and its AppImages. Those of its
// home/ files are recorded with its layer.
func (in Input) neededDirs() map[string][]string {
	needed := make(map[string][]string, len(in.Desired))
	for _, name := range in.Desired {
		m := in.Modules[name]
		if m == nil {
			continue
		}
		all := slices.Clone(m.Dirs)
		for _, p := range slices.Concat(m.Dirs, slices.Sorted(maps.Keys(m.Links)), m.AppImagePaths()) {
			for p = filepath.Dir(p); p != "."; p = filepath.Dir(p) {
				all = append(all, p)
			}
		}
		needed[name] = all
	}
	return needed
}

// NeededAt returns the first desired module that needs the directory at place in
// $HOME (see layer.Stacker.Place), and what the module calls it.
func (in Input) NeededAt(l *layer.Stacker, place string) (mod, dir string) {
	needed := in.neededDirs()
	for _, mod := range in.Desired {
		for _, dir := range needed[mod] {
			if l.Place(filepath.Join(l.Target, dir)) == place {
				return mod, dir
			}
		}
	}
	return "", ""
}

// KeptDirs returns where each directory in $HOME that the desired modules need
// is once the links at unlinked and the layers of stack that aren't desired are
// gone (see layer.Later.Dirs).
func (in Input) KeptDirs(l *layer.Stacker, stack, unlinked []string) (map[string]string, error) {
	later, err := l.Later(nil, stack, in.off(stack), unlinked, nil)
	if err != nil {
		return nil, err
	}
	var dirs, links []string
	for name, needed := range in.neededDirs() {
		for _, d := range needed {
			dirs = append(dirs, filepath.Join(l.Target, d))
		}
		for p := range in.Modules[name].Links {
			links = append(links, filepath.Join(l.Target, p))
		}
	}
	return later.Dirs(dirs, links), nil
}

// off returns which modules of stack go.
func (in Input) off(stack []string) map[string]bool {
	off := map[string]bool{}
	for _, name := range stack {
		off[name] = !slices.Contains(in.Desired, name)
	}
	return off
}

// Half is the current situation of one half.
type Half struct {
	State     *state.State
	Layer     *layer.Stacker
	Installed map[string]bool // installed packages
	Units     map[string]bool // enabled units of this half
	// UnitAlso lists, for each desired unit, the concrete units its [Install]
	// Also= reaches when enabled (excluding itself).
	UnitAlso map[string][]string
	// UnitDisable lists, for each leaving unit, what systemctl disable takes
	// along through [Install] Also=.
	UnitDisable map[string]system.DisableImpact
	// UnitInstallable reports whether a unit has [Install] directives that
	// systemctl enable can use to enable it.
	UnitInstallable map[string]bool
	// UnitLinked reports whether a unit has a top-level external symlink in
	// dirs[0] that systemctl disable would remove.
	UnitLinked map[string]bool
	// UnitIndirect reports Also=-only units that currently have at least one
	// directly enabled installable Also= target (a superset of the indirect
	// units counted as fully enabled in Units). Used so teardown, hand-over
	// and collateral checks treat a partially disabled wrapper as still having
	// enablement to undo while additions still repair it.
	UnitIndirect map[string]bool
	// UnitFiles has, for each desired unit that is enabled, the units that
	// decide it and their files: itself, or with only Also= also those that it
	// reaches. UnitWanted has those that a link in a *.wants, *.requires or
	// *.upholds directory enables, whatever their file says. UnitDirs are the
	// directories such files are in, inside UnitRoot.
	UnitFiles  map[string]map[string]string
	UnitWanted map[string]bool
	UnitDirs   []string
	UnitRoot   string
	Groups     map[string]bool // system half: the main user's groups
	System     *Half           // user half: the system half's State and Layer, as that can bring user unit files
	Dirs       map[string]bool // user half: home directories that exist
	Links      map[string]bool // user half: home links that point at their target
	// Note, if set, receives what planning leaves alone that a user would
	// want to know about: an AppImage that changed since arcus installed it.
	Note func(string)

	// Packages is every installed package, when packages are removed (what
	// needs them, and what goes along) or installed (what conflicts).
	// Incoming is the packages to install, for the conflicts, and before own
	// builds also what pacman installs along with repository packages. An own
	// build not built yet may be missing from it in the root process; it is
	// only installed in a later root stage, after the build.
	Packages, Incoming map[string]system.Package

	// The system half also needs the user half's state on Arch, for the AUR
	// packages it takes over or removes, and to mark the packages taken over
	// the ones installed explicitly, which is nil when it can't matter.
	User     *state.State
	Explicit map[string]bool
}

// System plans the root half: repository packages, system files, system units
// and groups.
func System(in Input, h Half) ([]Step, error) {
	kind := in.RepositoryKind()
	if err := checkLocalOverlap(in); err != nil {
		return nil, err
	}
	var steps []Step
	steps = append(steps, removals(in, h.State, Leave, SystemTeardown, state.Groups, h.Groups)...)
	layers, err := layerSteps(in, h, SystemTeardown, SystemSetup, nil)
	if err != nil {
		return nil, err
	}
	if layers.others, err = in.packagesCome(h.Installed, h.State); err != nil {
		return nil, err
	}
	unitOff, err := unitRemovals(in, h, layers, SystemTeardown, state.SystemUnits)
	if err != nil {
		return nil, err
	}
	unwant, missing, err := h.linkChanges(in, layers, unitOff, SystemSetup, state.SystemUnits)
	if err != nil {
		return nil, err
	}
	steps = append(steps, unitOff...)
	steps = append(steps, layers.off...)
	adopted := Adopted(in, h)
	if names := slices.DeleteFunc(slices.Clone(adopted), func(n string) bool { return h.Explicit[n] }); len(names) > 0 {
		steps = append(steps, Step{Stage: SystemTeardown, Op: MarkAdopted, Names: names})
	}
	if names := slices.DeleteFunc(atRisk(in, h), func(n string) bool { return slices.Contains(adopted, n) }); len(names) > 0 {
		steps = append(steps, Step{Stage: SystemTeardown, Op: MarkExplicit, Names: names})
	}
	packagesGo := h.User != nil && len(in.Removals(h.User, state.AUR, h.Installed)) > 0
	h = afterAURRemove(in, h)
	for _, s := range packageRemovals(in, h, Packages, kind, state.Local) {
		packagesGo = packagesGo || len(s.Names) > 0
		steps = append(steps, s)
	}
	steps = append(steps, additions(in, h.State, Install, Packages, kind, h.Installed)...)
	local, err := localInstalls(in, h)
	if err != nil {
		return nil, err
	}
	steps = append(steps, local...)
	steps = append(steps, layers.on...)
	steps = append(steps, unwant...)
	enabled, err := unitsLeft(in, h, layers, missing, packagesGo)
	if err != nil {
		return nil, err
	}
	steps = append(steps, additions(in, h.State, Enable, SystemSetup, state.SystemUnits, enabled)...)
	steps = append(steps, additions(in, h.State, Join, SystemSetup, state.Groups, h.Groups)...)
	return steps, nil
}

// checkLocalOverlap refuses a desired Arch selection that declares the same
// package under packages.local and also under packages.pacman or packages.aur.
func checkLocalOverlap(in Input) error {
	local := in.Declares(state.Local)
	if local == nil {
		return nil
	}
	localOwner := map[string]string{}
	for _, mod := range in.Desired {
		for _, pkg := range local[mod] {
			if localOwner[pkg] == "" {
				localOwner[pkg] = mod
			}
		}
	}
	if len(localOwner) == 0 {
		return nil
	}
	for _, other := range []string{state.Pacman, state.AUR} {
		declares := in.Declares(other)
		for _, mod := range in.Desired {
			for _, pkg := range declares[mod] {
				if lmod := localOwner[pkg]; lmod != "" {
					if lmod == mod {
						return fmt.Errorf("package %s is listed in both packages.local and packages.%s of module %s; drop one of them", pkg, other, mod)
					}
					return fmt.Errorf("package %s is listed in packages.local of module %s and packages.%s of module %s; drop one of them", pkg, lmod, other, mod)
				}
			}
		}
	}
	return nil
}

// User plans the user half: AUR packages, home files and user units.
func User(in Input, h Half) ([]Step, error) {
	// The links removed leave their paths free for the layers, which come
	// on after them.
	unlinks := removals(in, h.State, Unlink, UserTeardown, state.HomeLinks, h.Links)
	var unlinked []string
	for _, s := range unlinks {
		if s.Op == Unlink {
			for _, n := range s.Names {
				if p, _, ok := module.SplitLink(n); ok {
					unlinked = append(unlinked, filepath.Join(h.Layer.Target, p))
				}
			}
		}
	}
	images := appImageRemovals(in, h)
	rmdirs := removals(in, h.State, Rmdir, UserTeardown, state.HomeDirs, h.Dirs)
	kept, err := in.KeptDirs(h.Layer, h.State.Modules, unlinked)
	if err != nil {
		return nil, err
	}
	h.Layer = h.Layer.Snapshot()
	h.Layer.Keep = slices.Collect(maps.Values(kept))
	// A listed directory that is only there through a link that goes is made anew.
	left := maps.Clone(h.Dirs)
	maps.DeleteFunc(left, func(d string, _ bool) bool {
		at, ok := kept[filepath.Join(h.Layer.Target, d)]
		return ok && at == ""
	})
	mkdirs := additions(in, h.State, Mkdir, UserSetup, state.HomeDirs, left)
	links := additions(in, h.State, Link, UserSetup, state.HomeLinks, h.Links)
	var steps, unwant []Step
	var files layerPlan // of both halves
	var missing map[string]bool
	layers, err := layerSteps(in, h, UserTeardown, UserSetup, unlinked)
	if err == nil {
		files, err = withSystem(in, h, layers)
	}
	if err == nil {
		steps, err = unitRemovals(in, h, files, UserTeardown, state.UserUnits)
	}
	if err == nil {
		// A [links] entry can bring a unit's file too, or be a link of a unit.
		for _, names := range in.Declares(state.HomeLinks) {
			for _, n := range names {
				p, _, _ := module.SplitLink(n)
				path := filepath.Join(h.Layer.Target, p)
				files.below[path] = ""
				files.others = files.others || !h.Links[n] && slices.Contains(h.UnitDirs, filepath.Dir(path))
			}
		}
		for _, path := range unlinked {
			if _, ok := files.after[path]; !ok {
				files.after[path] = ""
			}
		}
		unwant, missing, err = h.linkChanges(in, files, steps, UserSetup, state.UserUnits)
	}
	units := unitsGone(h, steps)
	if err != nil {
		// It isn't known which ones go, so none of their links is in the way.
		for u, along := range h.UnitDisable {
			units = append(append(units, u), along.Units...)
		}
	}
	// What these say about what clashes helps more than the errors above.
	if err := checkFiles(in); err != nil {
		return nil, err
	}
	if err := checkHomeSteps(in, h, mkdirs, links, units, slices.Concat(unlinked, homePaths(h, images)), homePaths(h, rmdirs)); err != nil {
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	steps = append(steps, unlinks...)
	steps = append(steps, images...)
	steps = append(steps, rmdirs...)
	// Last, as they remove the directories that they created once those are empty,
	// and those above that still hold their files.
	steps = append(steps, layers.off...)
	steps = append(steps, packageRemovals(in, h, AURRemove, state.AUR)...)
	steps = append(steps, additions(in, h.State, Install, AURInstall, state.AUR, h.Installed)...)
	steps = append(steps, mkdirs...)
	steps = append(steps, links...)
	downloads, err := appImageAdditions(in, h, unlinked)
	if err != nil {
		return nil, err
	}
	steps = append(steps, downloads...)
	steps = append(steps, layers.on...)
	steps = append(steps, unwant...)
	enabled, err := unitsLeft(in, h, files, missing, false)
	if err != nil {
		return nil, err
	}
	steps = append(steps, additions(in, h.State, Enable, UserSetup, state.UserUnits, enabled)...)
	return steps, nil
}

// unitsLeft returns the enabled units without those to enable again, because
// after the teardown they may not count as enabled any more, which is what root
// then finds when it plans the setup:
//
//   - Their file goes and comes back with a layer. The new file may ask for
//     other links too. The file goes with a layer, or if packagesGo maybe with
//     a package. Whether one of those has it isn't known here, so it counts as
//     gone.
//   - Their file goes with a layer, and another one was below it or may come
//     with a package. That only matters for a unit that is enabled by what its
//     file says, an Alias= or Also=.
//   - They lack links of their new file (see linkChanges).
//
// Nothing can enable a unit without a file. One that loses its only file still
// counts as enabled here, so that the module that brought it can go. Root goes
// by the same: it leaves such a unit alone unless the plan showed it.
func unitsLeft(in Input, h Half, layers layerPlan, missing map[string]bool, packagesGo bool) (map[string]bool, error) {
	left := maps.Clone(h.Units)
	for unit, files := range h.UnitFiles {
		for u, file := range files {
			again := (packagesGo || layers.goes[file]) && slices.ContainsFunc(h.UnitDirs, func(dir string) bool {
				return layers.comes[filepath.Join(dir, u)] || layers.comes[filepath.Join(dir, system.Template(u))]
			})
			if !again && layers.goes[file] && !h.UnitWanted[unit] {
				ok, err := h.canEnable(unit, layers.after)
				if err != nil {
					return nil, err
				}
				again = ok || layers.others
			}
			if again {
				delete(left, unit)
			}
		}
	}
	if in.Enable == nil {
		maps.DeleteFunc(left, func(u string, _ bool) bool { return missing[u] })
		return left, nil
	}
	for _, listed := range in.Declares(state.SystemUnits) {
		for _, unit := range listed {
			if slices.Contains(in.Enable, unit) {
				delete(left, unit)
			} else if !left[unit] {
				ok, err := h.canEnable(unit, layers.after)
				if err != nil {
					return nil, err
				}
				if !ok {
					left[unit] = true
				}
			}
		}
	}
	return left, nil
}

// canEnable reports whether systemctl enable can enable unit once the files are
// where after says (see system.WithAlso): by its [Install] section, or by that of
// a unit that its Also= leads to.
func (h Half) canEnable(unit string, after map[string]string) (bool, error) {
	units, err := system.WithAlso(h.UnitRoot, h.UnitDirs, after, []string{unit})
	if err != nil {
		return false, err
	}
	for _, u := range units {
		ok, err := system.Installable(h.UnitRoot, h.UnitDirs, after, u)
		if ok || errors.Is(err, iofs.ErrPermission) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
	return false, nil
}

// withSystem returns layers, those of the user half, with the files of the system
// half's, which can bring user units too.
func withSystem(in Input, h Half, layers layerPlan) (layerPlan, error) {
	if h.System == nil {
		return layers, nil
	}
	sys, err := layerSteps(in, *h.System, SystemTeardown, SystemSetup, nil)
	if err != nil {
		return layers, err
	}
	files := layers.with(sys)
	files.others, err = in.packagesCome(h.Installed, h.System.State)
	return files, err
}

// linkChanges compares the links that the units which modules list, and what their
// Also= leads to, have after unitOff, the steps that disable units, with what their
// files ask for once the layers are in place.
//
// The step it returns removes, once the new files are there, those that only the
// old file asked for, if a module brought that. Where one of the files can't be read
// or a package may bring another one, all stay. missing holds the listed units to
// enable again: they lack a link that only the new files ask for, or they or what
// they lead to would have none left. A unit whose new files ask for no link at all
// is left alone, as nothing could enable it.
func (h Half) linkChanges(in Input, layers layerPlan, unitOff []Step, stage Stage, kind string) (unwant []Step, missing map[string]bool, err error) {
	step := func(links []string) []Step {
		if len(links) == 0 {
			return nil
		}
		return []Step{{Stage: stage, Op: Unwant, Of: kind, Names: links}}
	}
	if in.Unwant != nil || len(layers.after) == 0 {
		return step(in.Unwant), nil, nil
	}
	lost, back := map[string]bool{}, map[string]bool{}
	for _, s := range unitOff {
		switch s.Op {
		case Disable:
			for _, u := range s.Names {
				lost[u] = true
				for _, along := range h.UnitDisable[u].Units {
					lost[along] = true
				}
			}
		case ReEnable: // by the old files
			units, err := system.WithAlso(h.UnitRoot, h.UnitDirs, nil, s.Names)
			if err != nil {
				return nil, nil, err
			}
			for _, u := range units {
				back[u] = true
			}
		}
	}
	// has reports whether unit has link after unitOff, if no module takes it away.
	has := func(link, unit string) (bool, error) {
		if at, ok := layers.after[filepath.Join(h.UnitDirs[0], link)]; ok {
			return at != "", nil
		}
		if back[unit] {
			old, _, _, err := system.InstallLinks(h.UnitRoot, h.UnitDirs, nil, unit)
			if err != nil || slices.Contains(old, link) {
				return true, err
			}
		}
		if lost[unit] {
			return false, nil
		}
		return system.HasUnitLink(h.UnitRoot, h.UnitDirs, link, unit)
	}
	// asked returns the links of unit and what its Also= leads to, each with the
	// unit that it is for.
	asked := func(moved map[string]string, unit string) (units []string, links map[string]string, err error) {
		if units, err = system.WithAlso(h.UnitRoot, h.UnitDirs, moved, []string{unit}); err != nil {
			return nil, nil, err
		}
		links = map[string]string{}
		for _, u := range units {
			own, _, _, err := system.InstallLinks(h.UnitRoot, h.UnitDirs, moved, u)
			if err != nil {
				return nil, nil, err
			}
			for _, link := range own {
				links[link] = u
			}
		}
		return units, links, nil
	}

	missing = map[string]bool{}
	look, stays := map[string]bool{}, map[string]bool{}
	for _, listed := range in.Declares(kind) {
		for _, unit := range listed {
			later, after, err := asked(layers.after, unit)
			if err != nil {
				return nil, nil, err
			}
			if len(after) == 0 {
				stays[unit] = true
				continue
			}
			units, before, err := asked(nil, unit)
			if err != nil {
				return nil, nil, err
			}
			for _, u := range slices.Concat(units, later) {
				look[u] = true
			}
			if maps.Equal(before, after) {
				continue
			}
			had := map[string]bool{}
			for link, u := range before {
				there, err := has(link, u)
				if err != nil {
					return nil, nil, err
				}
				had[u] = had[u] || there
			}
			own, on := false, map[string]bool{}
			for link, u := range after {
				there, err := has(link, u)
				if err != nil {
					return nil, nil, err
				}
				own = own || u == unit
				on[u] = on[u] || there
				if !there && before[link] != u {
					missing[unit] = true
				}
			}
			// Without links of its own, it is enabled if all that it leads to are.
			for u, ok := range on {
				if !ok && (u == unit || !own || had[u]) {
					missing[unit] = true
				}
			}
		}
	}

	var stale []string
	for _, u := range slices.Sorted(maps.Keys(look)) {
		if stays[u] {
			continue
		}
		old, _, _, err := system.InstallLinks(h.UnitRoot, h.UnitDirs, nil, u)
		if err != nil {
			return nil, nil, err
		}
		keep, file, known, err := system.InstallLinks(h.UnitRoot, h.UnitDirs, layers.after, u)
		if err != nil {
			return nil, nil, err
		}
		if !known || layers.others && !layers.brought[file] {
			continue
		}
		// These aren't arcus's to remove: the package that brought a file which no
		// layer did may have made them.
		below, _, known, err := system.InstallLinks(h.UnitRoot, h.UnitDirs, layers.below, u)
		if err != nil {
			return nil, nil, err
		}
		if !known {
			continue
		}
		keep = append(keep, below...)
		for _, link := range old {
			path := filepath.Join(h.UnitDirs[0], link)
			if _, ok := layers.below[path]; ok || layers.after[path] != "" || slices.Contains(keep, link) {
				continue
			}
			there, err := has(link, u)
			if err != nil {
				return nil, nil, err
			}
			if there {
				stale = append(stale, link)
			}
		}
	}
	slices.Sort(stale)
	return step(slices.Compact(stale)), missing, nil // a file can ask twice
}

// alsoAfter returns UnitAlso as it is once the layers are in place. What a unit
// led to before still counts unless one of them brings its file: otherwise a
// package or the other half may bring one that isn't in sight.
func (h Half) alsoAfter(layers layerPlan) (map[string][]string, error) {
	if len(layers.after) == 0 || len(h.UnitDirs) == 0 {
		return h.UnitAlso, nil
	}
	also := make(map[string][]string, len(h.UnitAlso))
	for unit, before := range h.UnitAlso {
		units, err := system.WithAlso(h.UnitRoot, h.UnitDirs, layers.after, []string{unit})
		if err != nil {
			return nil, err
		}
		file, err := system.UnitFile(h.UnitRoot, h.UnitDirs, layers.after, unit)
		if err != nil && !errors.Is(err, iofs.ErrPermission) {
			return nil, err
		}
		if !layers.brought[file] {
			units = slices.Concat(units, before)
		}
		also[unit] = slices.DeleteFunc(units, func(u string) bool { return u == unit })
	}
	return also, nil
}

// unitsGone returns the units whose links are gone after steps: what disabling
// takes along, without what is enabled again.
func unitsGone(h Half, steps []Step) []string {
	var gone []string
	for _, s := range steps {
		switch s.Op {
		case Disable:
			for _, u := range s.Names {
				gone = append(append(gone, u), h.UnitDisable[u].Units...)
			}
		case ReEnable:
			gone = slices.DeleteFunc(gone, func(u string) bool { return slices.Contains(s.Names, u) })
		}
	}
	return gone
}

// homePaths returns the paths in $HOME that steps name.
func homePaths(h Half, steps []Step) []string {
	var paths []string
	for _, s := range steps {
		for _, n := range s.Names {
			paths = append(paths, filepath.Join(h.Layer.Target, n))
		}
	}
	return paths
}

// checkFiles refuses a directory or a link that a desired module lists where one
// deploys a file, or below that. It may be in place already: the file would take
// the place of a link, and arcus would lose track of it.
func checkFiles(in Input) error {
	fileAt := func(p string, stat func(string) (os.FileInfo, error)) (mod, at string) {
		for _, m := range in.Desired {
			for at := p; at != "." && in.Modules[m] != nil; at = filepath.Dir(at) {
				if info, err := stat(filepath.Join(in.Modules[m].Dir, "home", at)); err == nil && !info.IsDir() {
					return m, at
				}
			}
		}
		return "", ""
	}
	for _, name := range in.Desired {
		if in.Modules[name] == nil {
			continue
		}
		for _, d := range in.Modules[name].Dirs {
			if m, at := fileAt(d, os.Stat); m != "" {
				return fmt.Errorf("%s, but module %s deploys the file ~/%s from its home/; drop one of the two", dirOf(name, d), m, at)
			}
		}
		for _, p := range slices.Sorted(maps.Keys(in.Modules[name].Links)) {
			if m, _ := fileAt(p, os.Lstat); m != "" {
				return filesAtLink(name, p, m)
			}
		}
	}
	return nil
}

func filesAtLink(mod, p, by string) error {
	return fmt.Errorf("module %s links ~/%s, but module %s deploys files there from its home/; drop the link or the files", mod, p, by)
}

// checkHomeSteps checks the directories and links being created or adopted, in
// the order they are made. The rest lists what the run removes besides layers:
// the links of units, links and files, and directories if they are empty.
func checkHomeSteps(in Input, h Half, mkdirs, links []Step, units, gone, rmdirs []string) error {
	if len(mkdirs)+len(links) == 0 {
		return nil
	}
	off := in.off(h.State.Modules)
	later, err := h.Layer.Later(units, h.State.Modules, off, gone, rmdirs)
	if err != nil {
		return err
	}
	declares := in.Declares(state.HomeLinks)
	for _, m := range in.Desired {
		for _, n := range declares[m] {
			if p, target, ok := module.SplitLink(n); ok && h.Links[n] {
				later.Link(filepath.Join(h.Layer.Target, p), filepath.Join(h.Layer.Target, target), linkOf(m, p, target))
			}
		}
	}
	if err := checkHomeDirs(in, h, mkdirs, off, later); err != nil {
		return err
	}
	return checkHomeLinks(in, h, links, off, later)
}

func dirOf(mod, dir string) string { return fmt.Sprintf("module %s lists ~/%s in dirs", mod, dir) }

func linkOf(mod, p, target string) string {
	return fmt.Sprintf("module %s links ~/%s to ~/%s", mod, p, target)
}

// makeDir makes a directory in later for what by describes, or says why the run
// couldn't and what to change.
func makeDir(h Half, dir, by string, off map[string]bool, later *layer.Later) error {
	at, what := later.Mkdir(dir, by)
	switch {
	case at == "":
		return nil
	case what != "":
		return fmt.Errorf("%s, but %s, which isn't a directory: make it one, or drop one of the two", by, what)
	}
	// Only a directory gets here with a file of a module that stays, which has
	// dropped it: checkHomeLinks refuses a link there first.
	mods, err := h.Layer.LedgerCollisions(at, h.State.Modules, off)
	if err != nil {
		return err
	}
	if len(mods) > 0 {
		return fmt.Errorf("%s, but %s is still deployed by %s: apply once without the directory, then add it back", by, tilde(h, at), strings.Join(mods, ", "))
	}
	return fmt.Errorf("%s, but %s is neither a directory nor a link to one: move it away, then run the command again", by, tilde(h, at))
}

// tilde writes a path in $HOME with ~.
func tilde(h Half, path string) string {
	if rest, ok := strings.CutPrefix(path, h.Layer.Target+"/"); ok {
		return "~/" + rest
	}
	return path
}

// checkHomeDirs refuses directories being created or adopted inside arcus's own
// data, and those being created that can't be. It makes them in later.
func checkHomeDirs(in Input, h Half, dirs []Step, off map[string]bool, later *layer.Later) error {
	for _, s := range dirs {
		if s.Op != Mkdir && s.Op != Adopt {
			continue
		}
		for _, d := range s.Names {
			host := filepath.Join(h.Layer.Target, d)
			if h.Layer.OwnData(host) {
				return fmt.Errorf("module %s dir ~/%s: refusing to place a directory inside arcus's own data", s.Module, d)
			}
			if s.Op == Adopt {
				continue
			}
			if err := makeDir(h, host, dirOf(s.Module, d), off, later); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkHomeLinks refuses links being created or adopted when they land inside
// arcus's own data or collide with another desired module's link or home/ tree
// or with what any ledger records once the layers in off are gone, and links
// being created where something else is by then, or below something that isn't a
// directory. It makes them in later. Only link paths can collide, never their
// targets.
func checkHomeLinks(in Input, h Half, links []Step, off map[string]bool, later *layer.Later) error {
	declares, dirs := in.Declares(state.HomeLinks), in.Declares(state.HomeDirs)
	for _, s := range links {
		if s.Op != Link && s.Op != Adopt {
			continue
		}
		for _, n := range s.Names {
			p, target, ok := module.SplitLink(n)
			if !ok {
				continue
			}
			host := filepath.Join(h.Layer.Target, p)
			if h.Layer.OwnDataOrAncestor(host) {
				return fmt.Errorf("module %s links ~/%s: refusing to place a link inside arcus's own data", s.Module, p)
			}
			for _, m := range in.Desired {
				if m == s.Module {
					continue
				}
				for _, other := range declares[m] {
					q, otherTarget, _ := module.SplitLink(other)
					otherHost := filepath.Join(h.Layer.Target, q)
					inside, around := later.Inside(host, otherHost), later.Inside(otherHost, host)
					same := inside && around && target == otherTarget
					if (inside || around) && !same {
						return fmt.Errorf("modules %s and %s link the same path, or one inside the other: ~/%s to ~/%s, and ~/%s to ~/%s; drop one of the links", s.Module, m, p, target, q, otherTarget)
					}
				}
			}
			for _, m := range in.Desired {
				hit, err := h.Layer.TreeCollisions(m, host)
				if err != nil {
					return err
				}
				if hit {
					return filesAtLink(s.Module, p, m)
				}
			}
			mods, err := h.Layer.LedgerCollisions(host, h.State.Modules, off)
			if err != nil {
				return err
			}
			if len(mods) > 0 {
				if s.Op == Adopt {
					return fmt.Errorf("module %s links ~/%s, which already sits over files deployed by %s; turn ~/%s back into a real directory first", s.Module, p, strings.Join(mods, ", "), p)
				}
				verb, pronoun := "has", mods[0]
				if len(mods) > 1 {
					verb, pronoun = "have", "them"
				}
				return fmt.Errorf("module %s links ~/%s, but %s still %s files deployed there; apply once without the link (or turn %s off), then add it back", s.Module, p, strings.Join(mods, ", "), verb, pronoun)
			}
			if s.Op == Adopt {
				continue
			}
			by, to := linkOf(s.Module, p, target), filepath.Join(h.Layer.Target, target)
			if err := makeDir(h, filepath.Dir(host), by, off, later); err != nil {
				return err
			}
			if at, what := later.Link(host, to, by); what != "" {
				return fmt.Errorf("%s, but %s; drop one of the two", by, what)
			} else if at != "" {
				return fmt.Errorf("%s, but there is something at %s already: move it away, then run the command again", by, tilde(h, at))
			}
			e, of, err := h.Layer.InTheWay(host, to, h.State.Modules, later)
			if err != nil {
				return fmt.Errorf("module %s links ~/%s: %w", s.Module, p, err)
			}
			if e.Host != "" {
				// Moving away a directory that a module lists would only bring it back.
				for _, m := range in.Desired {
					for _, d := range dirs[m] {
						if later.Inside(filepath.Join(h.Layer.Target, d), host) {
							return fmt.Errorf("%s, but %s; drop one of the two", by, dirOf(m, d))
						}
					}
				}
			}
			switch {
			case e.Backup != "":
				return fmt.Errorf("module %s links ~/%s, but turning %s off puts %s back: move %s away, then run the command again", s.Module, p, of, tilde(h, e.Host), tilde(h, e.Backup))
			case of != "":
				return fmt.Errorf("module %s links ~/%s, a directory that has files of %s in it: apply once without the link (or turn %s off), move ~/%s away, then add it back", s.Module, p, of, of, p)
			case e.Host != "":
				return fmt.Errorf("module %s links ~/%s, which already exists and isn't a link to ~/%s: move it away, then run the command again", s.Module, p, target)
			}
		}
	}
	return nil
}

// appImageRemovals plans the AppImages reconciling releases. Every recorded
// path counts as present, so one that changed is still handed over to a
// module that declares it. Of the rest, only a file still as arcus
// recorded it is removed; any other is kept and forgotten.
func appImageRemovals(in Input, h Half) []Step {
	steps := removals(in, h.State, RemoveAppImage, UserTeardown, state.HomeAppImages, nil)
	if len(steps) != 1 || steps[0].Op != RemoveAppImage {
		return steps // nothing to remove, or only a hand-over
	}
	s := &steps[0]
	var remove []string
	for _, p := range s.Names {
		path := filepath.Join(h.Layer.Target, p)
		_, err := os.Lstat(path)
		why := "changed since arcus installed it, so it stays"
		switch dir := h.Layer.SymlinkedParent(path); {
		case dir != "":
			why = fmt.Sprintf("parent %s is a symlink, so it stays", dir)
		case errors.Is(err, os.ErrNotExist):
			why = "already gone"
		case err == nil && appimage.Removable(path, h.State.AppImages[p]):
			remove = append(remove, p)
			continue
		}
		s.Kept = append(s.Kept, p)
		s.Changes = append(s.Changes, fmt.Sprintf("= ~/%s: %s", p, why))
	}
	s.Names = remove
	return steps
}

// appImageAdditions plans what brings each declared AppImage in line with
// its pin, against the records as the teardown leaves them: a download per
// file, one take-over per module. Paths in unlinked lose their home link in
// the same run, so they count as free.
func appImageAdditions(in Input, h Half, unlinked []string) ([]Step, error) {
	kind := state.HomeAppImages
	declares := in.Declares(kind)
	after := h.State.Clone()
	in.Reconcile(after, kind, nil)

	// The only clashes checked: the same or nested paths in two modules, a
	// home link at or above the path, and a path a module's home/ deploys.
	owner := map[string]string{}
	for _, name := range in.Desired {
		for _, p := range declares[name] {
			for q, other := range owner {
				if other != name && module.Nested(p, q) {
					return nil, fmt.Errorf("modules %s and %s both put an AppImage at ~/%s or inside it", other, name, min(p, q))
				}
			}
			owner[p] = name
			for _, m := range in.Desired {
				if in.Modules[m].Deploys(p) {
					return nil, fmt.Errorf("module %s puts an AppImage at ~/%s, but module %s deploys a file at or above that path from its home/", name, p, m)
				}
				for l := range in.Modules[m].Links {
					if module.Nested(l, p) {
						return nil, fmt.Errorf("module %s puts an AppImage at ~/%s, but module %s links ~/%s", name, p, m, l)
					}
				}
			}
		}
	}

	var adopt, steps []Step
	for _, name := range in.Desired {
		taken := Step{Stage: UserSetup, Op: Adopt, Of: kind, Module: name}
		for _, p := range declares[name] {
			d, _ := in.Modules[name].AppImageAt(p)
			path := filepath.Join(h.Layer.Target, p)
			if h.Layer.OwnDataOrAncestor(path) {
				return nil, fmt.Errorf("module %s puts an AppImage at ~/%s, inside arcus's own data", name, p)
			}
			if dir := h.Layer.SymlinkedParent(path); dir != "" {
				target, _ := os.Readlink(dir)
				return nil, fmt.Errorf("module %s puts an AppImage at %s: parent %s is a symlink (to %s); remove it first", name, path, dir, target)
			}
			act, err := appimage.Install, appimage.CheckTemp(path)
			if !slices.Contains(unlinked, path) {
				act, err = appimage.Decide(path, d.SHA256, after.AppImages[p])
			}
			if err != nil {
				return nil, err
			}
			switch act {
			case appimage.Install, appimage.Update:
				steps = append(steps, Step{Stage: UserSetup, Op: InstallAppImage, Module: name, Names: []string{p}, Changes: []string{"from " + d.URL}})
			case appimage.Adopt:
				taken.Names = append(taken.Names, p)
			case appimage.Theirs:
				if h.Note != nil {
					h.Note(fmt.Sprintf("~/%s: changed since arcus installed it, so it stays; remove it to get the pinned version", p))
				}
			}
		}
		if len(taken.Names) > 0 {
			adopt = append(adopt, taken)
		}
	}
	return append(adopt, steps...), nil
}

// Merge orders the steps of both halves by stage, keeping the order within
// a stage. Local then adds the builds of the own builds it installs.
func Merge(system, user []Step) []Step {
	steps := append(slices.Clone(system), user...)
	slices.SortStableFunc(steps, func(a, b Step) int { return int(a.Stage) - int(b.Stage) })
	return steps
}

// ByStage splits ordered steps into runs of the same stage.
func ByStage(steps []Step) [][]Step {
	var groups [][]Step
	for i := 0; i < len(steps); {
		j := i + 1
		for j < len(steps) && steps[j].Stage == steps[i].Stage {
			j++
		}
		groups = append(groups, steps[i:j])
		i = j
	}
	return groups
}

// Filter returns the steps of the given stages.
func Filter(steps []Step, stages ...Stage) []Step {
	var out []Step
	for _, s := range steps {
		if slices.Contains(stages, s.Stage) {
			out = append(out, s)
		}
	}
	return out
}

// Hash identifies a list of steps. The root process recomputes its steps and
// refuses to run them if the hash differs from the one the user confirmed.
// New-layer replacement lines ("! path (kept as ...)") are left out: they
// describe files that an earlier stage of the same run may create, such as a
// package's default config that a module's file replaces, and the original is
// kept either way. On a Restack step, an added file over an existing path
// ("! path" + keptAsBackup) canonicalizes back to "+ path" so unprivileged
// planning (which may not be able to stat a root-only directory or a file an
// earlier stage will install) hashes identically to root while still binding
// the added path. What needs a conflicting package ("; needed by") is also
// stripped: an own build installed by an earlier batch may need it too, and
// the names removed are hashed either way.
func Hash(steps []Step) string {
	hashed := make([]Step, len(steps))
	for i, s := range steps {
		var changes []string
		for _, c := range s.Changes {
			if rest, ok := strings.CutPrefix(c, "! "); ok {
				if s.Op == Restack || s.Op == LayerOn {
					if host, ok := strings.CutSuffix(rest, keptAsBackup); ok {
						changes = append(changes, "+ "+host)
					} else if host, _, ok := strings.Cut(rest, " (kept as "); ok {
						changes = append(changes, "+ "+host)
					}
				}
				continue
			}
			if s.Stage == LocalPackages && strings.HasPrefix(c, "x ") {
				c, _, _ = strings.Cut(c, neededBy)
			}
			changes = append(changes, c)
		}
		s.Changes = changes
		hashed[i] = s
	}
	data, _ := json.Marshal(hashed) // plain strings, ints and bools can't fail to encode
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// LinkPrefix tells the links of units (see Input.Unwant) from the names of units
// and packages in what was shown, as an Alias= link looks like a unit. None of
// them can have a slash in its name.
const LinkPrefix = "link/"

// Shown returns what stands for name, one of the step's, in what was shown.
func (s Step) Shown(name string) string {
	switch {
	case s.Op == Unwant:
		return LinkPrefix + name
	case s.Op == Disable && s.Now:
		return "now/" + name
	}
	return name
}

// StageHash is the Hash of the root steps that the user and root compare.
// shown are the units that the user's steps enable or disable and the
// conflicting packages that they remove. Root may find fewer of them to disable
// or remove: it reads unit files that the user can't, and an earlier removal can
// take a package along. So only those that weren't shown count. What is enabled
// again after a disable doesn't, and neither does what only changes the records.
func StageHash(steps []Step, shown []string) string {
	var hashed []Step
	for _, s := range steps {
		switch s.Op {
		case ReEnable, HandOver:
			continue
		case Disable, RemoveConflicting:
			s.Names = slices.DeleteFunc(slices.Clone(s.Names), func(n string) bool { return slices.Contains(shown, s.Shown(n)) })
			s.Kept, s.Changes = nil, nil
			if len(s.Names) == 0 {
				continue
			}
		}
		hashed = append(hashed, s)
	}
	return Hash(hashed)
}

// removals plans what reconciling kind removes, one step per owner so units
// are stopped according to their own module's `now`. When nothing is
// removed but the record still changes (resources move to another module,
// or are released while already gone or protected), a hand-over step
// records that; a removal step records it along with the removal.
func removals(in Input, st *state.State, op string, stage Stage, kind string, present map[string]bool) []Step {
	remove := in.Removals(st, kind, present)
	if len(remove) == 0 {
		if moves := handOvers(in, st, kind, present); len(moves) > 0 {
			return []Step{{Stage: stage, Op: HandOver, Of: kind, Changes: moves}}
		}
		return nil
	}
	if op != Disable {
		return []Step{{Stage: stage, Op: op, Names: remove}}
	}

	byOwner := map[string][]string{}
	for owner, names := range st.Owned[kind] {
		for _, n := range names {
			if slices.Contains(remove, n) && !slices.Contains(byOwner[owner], n) {
				byOwner[owner] = append(byOwner[owner], n)
			}
		}
	}
	var steps []Step
	for _, owner := range slices.Sorted(maps.Keys(byOwner)) {
		now := false
		if m := in.Modules[owner]; m != nil {
			now = m.Units.Now
		}
		steps = append(steps, Step{Stage: stage, Op: op, Module: owner, Names: byOwner[owner], Now: now})
	}
	return steps
}

type unitCover struct {
	mod  string // desired module
	unit string // declared unit in mod (equals the covered unit when direct)
}

func (c unitCover) reason(u string) string {
	if c.unit == u {
		return fmt.Sprintf("wanted by %s", c.mod)
	}
	return fmt.Sprintf("enabled with %s (%s) through Also=", c.unit, c.mod)
}

func systemctlCmd(kind, op string, units []string) string {
	if kind == state.UserUnits {
		return fmt.Sprintf("systemctl --user %s %s", op, strings.Join(units, " "))
	}
	return fmt.Sprintf("systemctl %s %s", op, strings.Join(units, " "))
}

func (h Half) unitRemovalPresent() map[string]bool {
	if len(h.UnitIndirect) == 0 {
		return h.Units
	}
	p := maps.Clone(h.Units)
	if p == nil {
		p = map[string]bool{}
	}
	maps.Copy(p, h.UnitIndirect)
	return p
}

// unitRemovals plans the disabling of units reconciling releases while
// protecting units that staying modules declare or pull in through [Install]
// Also=. Leaving units already covered by staying modules stay enabled (with
// ownership dropped); staying units taken along by disabling another unit are
// re-enabled in the same teardown stage, or refused at plan time if they
// cannot be restored cleanly or if disabling a bare template would wipe an
// unmanaged sibling instance. What a staying module pulls in goes by the unit
// files that the run leaves, not by those that go with layers.
func unitRemovals(in Input, h Half, layers layerPlan, stage Stage, kind string) ([]Step, error) {
	present := h.unitRemovalPresent()
	steps := removals(in, h.State, Disable, stage, kind, present)
	if len(steps) == 0 || steps[0].Op != Disable {
		return steps, nil // nothing to disable, or only a hand-over
	}

	also, err := h.alsoAfter(layers)
	if err != nil {
		return nil, err
	}
	declares := in.Declares(kind)
	stay := map[string]unitCover{}
	for _, mod := range in.Desired {
		for _, u := range declares[mod] {
			if _, ok := stay[u]; !ok {
				stay[u] = unitCover{mod: mod, unit: u}
			}
		}
	}
	for _, mod := range in.Desired {
		for _, u := range declares[mod] {
			for _, a := range also[u] {
				if _, ok := stay[a]; !ok {
					stay[a] = unitCover{mod: mod, unit: u}
				}
			}
		}
	}

	// Restoring what a disable takes along goes by the files until then, and
	// their Also= would enable a unit of these again. Such a unit stays.
	restored := map[string]unitCover{}
	for _, s := range steps {
		for _, a := range s.Names {
			if _, ok := stay[a]; ok {
				continue
			}
			for _, u := range h.UnitDisable[a].Units {
				c, ok := stay[u]
				if !ok || !present[u] {
					continue
				}
				units, err := system.WithAlso(h.UnitRoot, h.UnitDirs, nil, []string{u})
				if err != nil {
					return nil, err
				}
				for _, n := range units {
					restored[n] = unitCover{mod: c.mod, unit: u}
				}
			}
		}
	}
	for n, c := range restored {
		if _, ok := stay[n]; !ok {
			stay[n] = c
		}
	}

	disabled := map[string]bool{}
	ownerOf := map[string]string{}
	for i := range steps {
		s := &steps[i]
		var disable, kept []string
		for _, u := range s.Names {
			if c, ok := stay[u]; ok {
				kept = append(kept, u)
				s.Changes = append(s.Changes, fmt.Sprintf("= %s: %s", u, c.reason(u)))
			} else {
				disable = append(disable, u)
				disabled[u] = true
				ownerOf[u] = s.Module
			}
		}
		s.Names = disable
		s.Kept = kept
	}
	if len(disabled) == 0 {
		return steps, nil
	}

	disabledSorted := slices.Sorted(maps.Keys(disabled))
	byEnable := map[string]bool{}
	for _, a := range disabledSorted {
		for _, u := range h.UnitDisable[a].ByEnable {
			byEnable[u] = true
		}
	}

	// Decision 2: refuse unmanaged non-default instances of a bare template
	// reached through Also=.
	for _, a := range disabledSorted {
		imp := h.UnitDisable[a]
		for _, tpl := range slices.Sorted(maps.Keys(imp.Templates)) {
			var unmanaged []string
			for _, inst := range imp.Templates[tpl] {
				if _, inStay := stay[inst]; !inStay && !disabled[inst] && !byEnable[inst] {
					unmanaged = append(unmanaged, inst)
				}
			}
			if len(unmanaged) > 0 {
				slices.Sort(unmanaged)
				return nil, fmt.Errorf("disabling %s (from %s) follows Also=%s and would also disable unmanaged %s; list them in a module that stays on, or run '%s' first",
					a, ownerOf[a], tpl, strings.Join(unmanaged, ", "), systemctlCmd(kind, "disable", unmanaged))
			}
		}
	}

	// Check externally linked template/instance files for every staying
	// instance (direct, indirect, or currently disabled) whose template is
	// reached through Also=.
	staySorted := slices.Sorted(maps.Keys(stay))
	for _, a := range disabledSorted {
		for _, tpl := range slices.Sorted(maps.Keys(h.UnitDisable[a].Templates)) {
			for _, u := range staySorted {
				if disabled[u] || u == tpl || system.Template(u) != tpl {
					continue
				}
				c := stay[u]
				if h.UnitLinked[u] {
					return nil, fmt.Errorf("disabling %s (from %s) would remove the linked unit file for %s (%s), which %s cannot restore",
						a, ownerOf[a], u, c.reason(u), systemctlCmd(kind, "enable", []string{u}))
				}
				if h.UnitLinked[tpl] {
					return nil, fmt.Errorf("disabling %s (from %s) would remove the linked unit file for %s (%s), which %s cannot restore",
						a, ownerOf[a], tpl, c.reason(u), systemctlCmd(kind, "enable", []string{u}))
				}
			}
		}
	}

	causedBy := map[string][]string{}
	for _, a := range disabledSorted {
		for _, u := range h.UnitDisable[a].Units {
			if disabled[u] || !present[u] {
				continue
			}
			if _, inStay := stay[u]; !inStay {
				continue
			}
			if !slices.Contains(causedBy[u], a) {
				causedBy[u] = append(causedBy[u], a)
			}
		}
	}

	collateral := slices.Sorted(maps.Keys(causedBy))
	if len(collateral) == 0 {
		return steps, nil
	}

	var reEnable, changes []string
	for _, u := range collateral {
		c := stay[u]
		first := causedBy[u][0]
		if h.UnitLinked[u] {
			return nil, fmt.Errorf("disabling %s (from %s) would remove the linked unit file for %s (%s), which %s cannot restore",
				first, ownerOf[first], u, c.reason(u), systemctlCmd(kind, "enable", []string{u}))
		}
		if h.UnitIndirect[u] {
			// An Also=-only unit has no direct enablement links of its own;
			// its Also= targets are checked and re-enabled individually.
			continue
		}
		if !h.UnitInstallable[u] {
			return nil, fmt.Errorf("disabling %s (from %s) would also disable %s (%s), which has no [Install] directives to re-enable it; keep %s on, add an [Install] section to %s, or run '%s' first",
				first, ownerOf[first], u, c.reason(u), ownerOf[first], u, systemctlCmd(kind, "disable", []string{u}))
		}
		reEnable = append(reEnable, u)
		changes = append(changes, fmt.Sprintf("+ %s: disabled with %s; %s", u, strings.Join(causedBy[u], " "), c.reason(u)))
	}

	if len(reEnable) > 0 {
		steps = append(steps, Step{Stage: stage, Op: ReEnable, Names: reEnable, Changes: changes})
	}
	return steps, nil
}

// packageRemovals plans the removal of the packages of kinds that
// reconciling releases, one step per kind; one transaction carries them all
// out. Those that a package which stays still needs stay too, marked as
// dependencies, so pacman removes them with the last package that needs
// them; removing them would fail the whole transaction.
func packageRemovals(in Input, h Half, stage Stage, kinds ...string) []Step {
	var steps []Step
	var released []string
	for _, kind := range kinds {
		op := Remove
		if kind == state.Local {
			op = RemoveLocal
		}
		for _, s := range removals(in, h.State, op, stage, kind, h.Installed) {
			if kind == state.Apt {
				s.Of = kind
			}
			steps = append(steps, s)
			released = append(released, s.Names...)
		}
	}
	gone := cascade(released, h.Packages, in.Listed())
	along := slices.DeleteFunc(slices.Sorted(maps.Keys(gone)), func(n string) bool { return slices.Contains(released, n) })
	for i := range steps {
		s := &steps[i]
		for _, n := range s.Names {
			if !gone[n] {
				by := slices.DeleteFunc(slices.Clone(h.Packages[n].RequiredBy), func(b string) bool { return gone[b] })
				s.Kept = append(s.Kept, n)
				s.Changes = append(s.Changes, fmt.Sprintf("= %s: needed by %s", n, strings.Join(by, " ")))
			}
		}
		s.Names = slices.DeleteFunc(s.Names, func(n string) bool { return !gone[n] })
		if len(s.Names) > 0 && len(along) > 0 {
			s.Changes = append(s.Changes, goingAlong+strings.Join(along, " "))
			s.Along, along = along, nil // once for the transaction
		}
		if s.Op != RemoveLocal {
			continue
		}
		for _, owner := range slices.Sorted(maps.Keys(h.State.Owned[state.Local])) {
			for _, n := range h.State.Owned[state.Local][owner] {
				if dst := in.keptForKinds(state.Local, n); h.Installed[n] && len(dst) > 0 {
					s.Changes = append(s.Changes, "= "+crossKindMessage(state.Local, n, owner, slices.Contains(in.protected(state.Local), n), dst))
				}
			}
		}
	}
	return steps
}

// cascade returns what goes when arcus removes packages: those of them that
// no package which stays needs, and like pacman -Rns the dependencies, not
// installed explicitly, that nothing else needs. None of keep goes along.
func cascade(remove []string, installed map[string]system.Package, keep map[string]bool) map[string]bool {
	needs := map[string][]string{}
	for n, p := range installed {
		for _, by := range p.RequiredBy {
			needs[by] = append(needs[by], n)
		}
	}
	gone := map[string]bool{}
	for _, n := range remove {
		gone[n] = true
	}
	for queue := slices.Clone(remove); len(queue) > 0; queue = queue[1:] {
		for _, n := range needs[queue[0]] {
			if !gone[n] && !keep[n] && !installed[n].Explicit {
				gone[n] = true
				queue = append(queue, n)
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for n := range gone {
			if slices.ContainsFunc(installed[n].RequiredBy, func(by string) bool { return !gone[by] }) {
				delete(gone, n)
				changed = true
			}
		}
	}
	return gone
}

// atRisk returns the listed and protected packages that are marked as
// dependencies and would go along with the packages that both halves remove.
func atRisk(in Input, h Half) []string {
	var released []string
	if h.User != nil {
		released = in.Removals(h.User, state.AUR, h.Installed)
	}
	for _, kind := range []string{in.RepositoryKind(), state.Local} {
		released = append(released, in.Removals(h.State, kind, h.Installed)...)
	}
	gone, listed := cascade(released, h.Packages, nil), in.Listed()
	return slices.DeleteFunc(slices.Sorted(maps.Keys(gone)), func(n string) bool { return !listed[n] })
}

// afterAURRemove returns the system half as the AURRemove stage leaves it. In
// the root process that stage has run by the time this matters.
func afterAURRemove(in Input, h Half) Half {
	if h.User == nil {
		return h
	}
	released := in.Removals(h.User, state.AUR, h.Installed)
	if len(released) == 0 {
		return h
	}
	gone := cascade(released, h.Packages, in.Listed())
	installed, packages := map[string]bool{}, map[string]system.Package{}
	for n := range h.Installed {
		if !gone[n] {
			installed[n] = true
		}
	}
	for n, p := range h.Packages {
		if gone[n] {
			continue
		}
		p.RequiredBy = slices.DeleteFunc(slices.Clone(p.RequiredBy), func(by string) bool { return gone[by] })
		p.Explicit = p.Explicit && !slices.Contains(released, n) // kept as a dependency
		packages[n] = p
	}
	h.Installed, h.Packages = installed, packages
	return h
}

// Conflicts adds, before the packages a root stage installs, the removal of
// the installed packages they conflict with: pacman with --noconfirm
// refuses to replace them itself. A conflict counts when either package
// names the other, or something it provides, without a version
// constraint; one with a constraint is left to pacman, which then refuses
// rather than having arcus remove a package that may not conflict. It is
// an error if a desired module lists the conflicting package, or it is
// protected.
func Conflicts(in Input, h Half, steps []Step) ([]Step, error) {
	listed := map[string]string{}
	for _, kind := range []string{state.Pacman, state.AUR, state.Local} {
		for _, name := range in.Desired {
			for _, n := range in.Declares(kind)[name] {
				if listed[n] == "" {
					listed[n] = name
				}
			}
		}
	}
	gone := map[string]bool{}
	for _, s := range steps {
		if s.Op == Remove || s.Op == RemoveLocal {
			for _, n := range s.Names {
				gone[n] = true
			}
		}
	}

	var out []Step
	for i, s := range steps {
		installs := (s.Op == Install && s.Stage == Packages) || s.Op == InstallLocal
		if !installs || (i > 0 && steps[i-1].Op == s.Op && steps[i-1].Stage == s.Stage) {
			out = append(out, s)
			continue
		}
		var targets []string
		for _, t := range steps[i:] {
			if t.Op != s.Op || t.Stage != s.Stage {
				break
			}
			targets = append(targets, t.Names...)
		}
		slices.Sort(targets)
		var names, changes []string
		for _, q := range slices.Sorted(maps.Keys(h.Packages)) {
			if gone[q] {
				continue
			}
			installed := h.Packages[q]
			if slices.Contains(targets, q) {
				if inc, ok := h.Incoming[q]; ok {
					installed = inc
				}
			}
			for _, t := range targets {
				p, ok := h.Incoming[t]
				if !ok || t == q || !(conflicts(p, q, installed) || conflicts(installed, t, p)) {
					continue
				}
				if module := listed[q]; module != "" {
					return nil, fmt.Errorf("%s conflicts with %s, which module %s lists", t, q, module)
				}
				if slices.Contains(in.Protected, q) {
					return nil, fmt.Errorf("%s conflicts with %s, which is protected", t, q)
				}
				names = append(names, q)
				line := fmt.Sprintf("x %s: conflicts with %s", q, t)
				by := slices.DeleteFunc(slices.Clone(h.Packages[q].RequiredBy), func(n string) bool {
					_, ok := h.Packages[n]
					return !ok // an earlier stage removes it
				})
				if len(by) > 0 {
					line += neededBy + strings.Join(by, " ")
				}
				changes = append(changes, line)
				gone[q] = true
				break
			}
		}
		if len(names) > 0 {
			out = append(out, Step{Stage: s.Stage, Op: RemoveConflicting, Names: names, Changes: changes})
		}
		out = append(out, s)
	}
	return out, nil
}

const (
	goingAlong   = "- with the dependencies nothing else needs: "
	neededBy     = "; needed by "
	keptAsBackup = " (the file there is kept as a backup)"
)

// Local replaces the own build steps of merged steps with batches: the
// builds of a batch, then their installs with the removal of what they
// conflict with. A build waits for an earlier batch to install what its
// BuildDepends need from the pending own builds, so makepkg finds it
// installed; an install shares the batch of what its Depends need, or
// comes later, so pacman finds it installed or in the same transaction.
// Unrelated builds share a batch.
//
// Batches are planned on h as the earlier stages and batches leave it.
// h.Incoming must hold every own build to install, with BuildDepends for
// the ones that will be built (from SrcInfo); one already built from its
// recipe is only installed. Its other packages are installed before the own
// builds, whether a step names them or pacman installs them along. It is an
// error if the builds need each other in a cycle.
func Local(in Input, h Half, steps []Step) ([]Step, error) {
	var local []Step
	build, after := len(steps), len(steps)
	for i, s := range steps {
		if s.Op == InstallLocal {
			local = append(local, s)
		}
		if s.Stage >= Build && build == len(steps) {
			build = i
		}
		if s.Stage > LocalPackages && after == len(steps) {
			after = i
		}
	}
	if len(local) == 0 {
		return steps, nil
	}

	before := h.Packages
	h.Packages = map[string]system.Package{}
	maps.Copy(h.Packages, before)
	apply := func(steps []Step) {
		for _, s := range steps {
			switch s.Op {
			case Remove, RemoveLocal, RemoveConflicting:
				for _, n := range s.Names {
					delete(h.Packages, n)
				}
			case Install, InstallLocal:
				for _, n := range s.Names {
					h.Packages[n] = h.Incoming[n]
				}
			}
		}
	}
	apply(steps[:build])
	// What the repository packages leave: with them their dependencies, and what
	// an earlier step removed if one of them needs it. If that was from the AUR,
	// or only provided the name, pacman may install another package, which isn't
	// known here; root then stops before an own build that conflicts with it.
	repo := maps.Clone(h.Incoming)
	for _, s := range local {
		delete(repo, s.Names[0])
	}
	for n, p := range repo {
		p.RequiredBy = h.Packages[n].RequiredBy // of an older version
		h.Packages[n] = p
	}
	for queue := slices.Sorted(maps.Keys(repo)); len(queue) > 0; queue = queue[1:] {
		n := queue[0]
		for _, dep := range h.Packages[n].Depends {
			name := depName(dep)
			meets := []string{name}
			if _, ok := h.Packages[name]; !ok {
				meets = providers(repo, name)
				if p, ok := before[name]; ok && len(providers(h.Packages, name)) == 0 {
					h.Packages[name], meets = p, []string{name}
					queue = append(queue, name)
				}
			}
			for _, q := range meets {
				if p := h.Packages[q]; q != n && !slices.Contains(p.RequiredBy, n) {
					p.RequiredBy = append(slices.Clone(p.RequiredBy), n)
					h.Packages[q] = p
				}
			}
		}
	}
	var ordered []Step
	for pending := local; len(pending) > 0; {
		batch, err := nextBatch(pending, h.Incoming, h.Packages)
		if err != nil {
			return nil, err
		}
		pending = slices.DeleteFunc(pending, func(s Step) bool {
			return slices.ContainsFunc(batch, func(b Step) bool { return b.Names[0] == s.Names[0] })
		})
		for _, s := range batch {
			ordered = append(ordered, Step{Stage: Build, Op: BuildLocal, Module: s.Module, Names: s.Names, Recipe: s.Recipe})
		}
		installs, err := Conflicts(in, h, batch)
		if err != nil {
			return nil, err
		}
		ordered = append(ordered, installs...)
		apply(installs)
	}
	kept := slices.DeleteFunc(slices.Clone(steps[:after]), func(s Step) bool { return s.Stage == LocalPackages })
	return slices.Concat(kept, ordered, steps[after:]), nil
}

// need is a dependency on pending own builds. Any one of of meets it. An
// install need that installed packages meet has rm, one list per installed
// satisfier of the pending builds that would remove it (never empty): it is
// also met while one satisfier has none of its removers in the batch.
type need struct {
	build bool // makepkg needs it installed before the build
	of    []string
	rm    [][]string
}

func (nd need) met(batch map[string]bool) bool {
	in := func(p string) bool { return batch[p] }
	return slices.ContainsFunc(nd.of, in) ||
		slices.ContainsFunc(nd.rm, func(removers []string) bool { return !slices.ContainsFunc(removers, in) })
}

// nextBatch returns the pending own build installs that can go in the next
// batch, in their order, with the packages installed by then.
//
// It works in pending order, so the result doesn't depend on map order.
// First, as before removals counted: the builds with no build need, less
// those whose needs on pending builds point outside the batch, until
// stable; a need an installed package meets counts as met. Then, one at a
// time, a build whose installed satisfier another member would remove, with
// the first step re-run after each. Last, a dropped build without build
// needs comes back when every member's needs stay met with it, and all of
// it repeats until nothing changes.
func nextBatch(pending []Step, incoming, installed map[string]system.Package) ([]Step, error) {
	needs := localNeeds(pending, incoming, installed)
	names := make([]string, len(pending))
	for i, s := range pending {
		names[i] = s.Names[0]
	}
	builds := func(n string) bool { return slices.ContainsFunc(needs[n], func(nd need) bool { return nd.build }) }
	batch := map[string]bool{}
	for _, n := range names {
		if !builds(n) {
			batch[n] = true
		}
	}
	unmet := func(n string, ignoreRemovals bool) bool {
		return slices.ContainsFunc(needs[n], func(nd need) bool {
			return !(ignoreRemovals && nd.rm != nil) && !nd.met(batch)
		})
	}
	settle := func() {
		for changed := true; changed; {
			changed = false
			for _, n := range names {
				if batch[n] && unmet(n, true) {
					delete(batch, n)
					changed = true
				}
			}
		}
	}
	for {
		settle()
		if i := slices.IndexFunc(names, func(n string) bool { return batch[n] && unmet(n, false) }); i >= 0 {
			delete(batch, names[i])
			continue
		}
		back := false
		for _, n := range names {
			if batch[n] || builds(n) {
				continue
			}
			batch[n] = true
			if slices.ContainsFunc(names, func(m string) bool { return batch[m] && unmet(m, false) }) {
				delete(batch, n)
				continue
			}
			back = true
		}
		if !back {
			break
		}
	}
	if len(batch) == 0 {
		return nil, fmt.Errorf("own builds need each other in a cycle: %s", strings.Join(cycle(pending, needs), " → "))
	}
	return slices.DeleteFunc(slices.Clone(pending), func(s Step) bool { return !batch[s.Names[0]] }), nil
}

// localNeeds lists what each pending own build needs from the other ones.
// A name the build provides itself is no install need, unless the
// dependency has a version, which arcus doesn't compare; to build, it needs
// the name installed like any other. A dependency on the name of a
// pending own build needs that one, even while an older version is
// installed: its recipe changed. Otherwise an installed satisfier (see
// satisfiers) meets a build need, and an install need too unless every
// installed satisfier has a pending remover: then it is met while one of
// them stays (see need). Without one, it needs one of the pending builds
// that provide the name, and with none of those either it is pacman's to
// resolve, as when everything was one transaction.
//
// It doesn't cover everything a batch boundary can break: a removal in a
// later batch can break an own build installed in an earlier one, a build
// can miss a package an earlier batch removed or a removal before it took
// along, a later batch can conflict with a dependency that pacman installed
// along with an earlier one, which the plan doesn't show, two consumers that
// block each other's satisfier, or two builds that need each other, can be
// refused although another order works, and a versioned dependency waits for a
// pending provider even when the installed one would do.
func localNeeds(steps []Step, incoming, installed map[string]system.Package) map[string][]need {
	pending := map[string]bool{}
	for _, s := range steps {
		pending[s.Names[0]] = true
	}
	needs := map[string][]need{}
	for _, s := range steps {
		n := s.Names[0]
		self := incoming[n]
		add := func(deps []string, build bool) {
			for _, dep := range deps {
				name := depName(dep)
				versioned := name != dep
				if name == n || !build && !versioned && provides(self, name) {
					continue
				}
				if pending[name] {
					needs[n] = append(needs[n], need{build: build, of: []string{name}})
					continue
				}
				of := slices.DeleteFunc(providers(incoming, name), func(p string) bool { return !pending[p] || p == n })
				// The build runs before the consumer's own install removes
				// anything, so only an install need loses those satisfiers.
				sat := satisfiers(installed, name, "", system.Package{})
				if !build {
					sat = satisfiers(installed, name, n, self)
				}
				switch {
				case versioned || len(sat) == 0:
					if len(of) > 0 {
						needs[n] = append(needs[n], need{build: build, of: of})
					}
				case !build:
					var rm [][]string
					for _, q := range sat {
						r := removers(steps, incoming, n, q, installed[q])
						if len(r) == 0 {
							rm = nil
							break
						}
						rm = append(rm, r)
					}
					if rm != nil {
						needs[n] = append(needs[n], need{of: of, rm: rm})
					}
				}
			}
		}
		add(self.BuildDepends, true)
		add(self.Depends, false)
	}
	return needs
}

// satisfiers returns the installed packages that are or provide name, less
// those that consumer, whose package is c, removes by its own install: a
// conflict either way, or the same name. Sorted.
func satisfiers(installed map[string]system.Package, name, consumer string, c system.Package) []string {
	var out []string
	for _, q := range slices.Sorted(maps.Keys(installed)) {
		p := installed[q]
		if q != name && !provides(p, name) {
			continue
		}
		if q == consumer || conflicts(c, q, p) || conflicts(p, consumer, c) {
			continue
		}
		out = append(out, q)
	}
	return out
}

// removers returns the pending builds other than consumer whose install
// removes the installed package q: a conflict either way, or the same name.
// Sorted.
func removers(steps []Step, incoming map[string]system.Package, consumer, q string, p system.Package) []string {
	var out []string
	for _, s := range steps {
		r := s.Names[0]
		if r != consumer && (r == q || conflicts(incoming[r], q, p) || conflicts(p, r, incoming[r])) {
			out = append(out, r)
		}
	}
	slices.Sort(out)
	return out
}

// depName returns the name in a dependency, without its version constraint.
func depName(dep string) string {
	if i := strings.IndexAny(dep, "<>="); i >= 0 {
		return dep[:i]
	}
	return dep
}

// provides reports whether p provides name, whatever the version.
func provides(p system.Package, name string) bool {
	return slices.ContainsFunc(p.Provides, func(prov string) bool {
		n, _, _ := strings.Cut(prov, "=")
		return n == name
	})
}

// Meets reports whether one of pkgs is or provides what dep names, whatever the
// version.
func Meets(pkgs map[string]system.Package, dep string) bool {
	name := depName(dep)
	_, ok := pkgs[name]
	return ok || len(providers(pkgs, name)) > 0
}

// providers returns the packages of pkgs that provide name, sorted.
func providers(pkgs map[string]system.Package, name string) []string {
	var out []string
	for _, n := range slices.Sorted(maps.Keys(pkgs)) {
		if provides(pkgs[n], name) {
			out = append(out, n)
		}
	}
	return out
}

// cycle returns one cycle among pending own builds none of which can go in
// a batch: each has a need that only other pending ones can meet or would
// break, so following the first one from any of them comes back to one
// already visited.
func cycle(pending []Step, needs map[string][]need) []string {
	var path []string
	for n := pending[0].Names[0]; ; {
		if i := slices.Index(path, n); i >= 0 {
			return append(path[i:], n)
		}
		path = append(path, n)
		if nd := needs[n][0]; len(nd.of) > 0 {
			n = nd.of[0]
		} else {
			n = nd.rm[0][0]
		}
	}
}

// CheckBatch refuses a root batch of own builds when one of them has no
// package to read, or when the batch would remove, before installing them,
// the only package that one of them depends on. The plan
// comes from .SRCINFO, which can miss a dependency the built package has
// (see system.SrcInfo); the hash then matches, and pacman -Rdd would succeed
// before pacman -U fails. It compares names only, so a soname dependency
// (libfoo.so=1-64) counts, and refuses only when nothing of any version
// provides the name after the batch. A dependency that no installed package
// meets before the batch, or only ones the build itself removes, is
// pacman's to resolve, as in localNeeds. It checks only the batch's own
// installs: an installed package that a same-name upgrade stops providing
// for is let through, as Conflicts lets "needed by" removals through.
//
// The refusal heals on the next run, which plans from the built package,
// unless the build is rebuilt (then the recipe has to list the dependency)
// or the dependency has a version and no own build provides it (then the
// next run plans the same batch, so a provider has to come first). Root sees
// only its batch, so the message names both ways.
// With nothing pending providing it, the next run delays the build behind
// the removal, where pacman decides.
func CheckBatch(h Half, steps []Step, rebuild []string) error {
	for _, s := range steps {
		if s.Op != InstallLocal {
			continue
		}
		for _, n := range s.Names {
			if _, ok := h.Incoming[n]; !ok {
				return fmt.Errorf("own build %s has no package to install; this batch was not installed, run the command again", n)
			}
		}
	}
	removed := map[string]bool{}
	var targets []string
	for _, s := range steps {
		switch s.Op {
		case RemoveConflicting:
			for _, n := range s.Names {
				removed[n] = true
			}
		case InstallLocal:
			targets = append(targets, s.Names...)
		}
	}
	after := map[string]system.Package{}
	for q, p := range h.Packages {
		if !removed[q] {
			after[q] = p
		}
	}
	for _, t := range targets {
		after[t] = h.Incoming[t] // a same-name upgrade replaces the old package
	}
	for _, t := range targets {
		p := h.Incoming[t]
		for _, dep := range p.Depends {
			name := depName(dep)
			if len(satisfiers(h.Packages, name, t, p)) == 0 {
				continue
			}
			if _, ok := after[name]; ok || len(providers(after, name)) > 0 {
				continue
			}
			switch {
			case slices.Contains(rebuild, t):
				return fmt.Errorf("%s needs %s, which this batch would remove, and its recipe doesn't list it: add it to depends in the PKGBUILD; this batch was not installed", t, dep)
			case name != dep:
				// A versioned need waits only for a pending provider, so with
				// none the next run plans the same batch.
				return fmt.Errorf("%s needs %s, which this batch would remove and nothing in it provides; this batch was not installed: run the command again if an own build provides %s, otherwise install a provider of it first", t, dep, name)
			}
			return fmt.Errorf("%s needs %s, which this batch would remove; this batch was not installed, run the command again", t, dep)
		}
	}
	return nil
}

// conflicts reports whether p, by its conflicts, rules out the package
// named other.
func conflicts(p system.Package, other string, o system.Package) bool {
	for _, c := range p.Conflicts {
		if strings.ContainsAny(c, "<>=") {
			continue
		}
		if c == other || slices.ContainsFunc(o.Provides, func(prov string) bool {
			name, _, _ := strings.Cut(prov, "=")
			return name == c
		}) {
			return true
		}
	}
	return false
}

func crossKindMessage(kind, pkg, owner string, protected bool, dst []string) string {
	kept := "kept"
	if protected {
		kept = "protected and kept"
	}
	if kind == state.Local {
		if len(dst) == 1 && dst[0] == state.Pacman {
			return fmt.Sprintf("%s: %s, %s for pacman (own build stays until replaced; 'sudo pacman -S %s' replaces it now), forgotten", pkg, owner, kept, pkg)
		}
		return fmt.Sprintf("%s: %s, %s for %s (own build stays until replaced), forgotten", pkg, owner, kept, strings.Join(dst, "/"))
	}
	return fmt.Sprintf("%s: %s, %s for %s, forgotten", pkg, owner, kept, strings.Join(dst, "/"))
}

// handOvers lists how reconciling kind changes its record without removing
// anything: a resource that moves to another module as "<name>: <old> →
// <new>", one that is dropped as "<name>: <old>, <why>, forgotten".
func handOvers(in Input, st *state.State, kind string, present map[string]bool) []string {
	after := st.Clone()
	in.Reconcile(after, kind, present)
	var moves []string
	for _, owner := range slices.Sorted(maps.Keys(st.Owned[kind])) {
		for _, n := range st.Owned[kind][owner] {
			if slices.Contains(after.Owned[kind][owner], n) {
				continue
			}
			to := ""
			for _, other := range slices.Sorted(maps.Keys(after.Owned[kind])) {
				if slices.Contains(after.Owned[kind][other], n) {
					to = other
					break
				}
			}
			dst := in.keptForKinds(kind, n)
			switch {
			case to != "":
				moves = append(moves, fmt.Sprintf("%s: %s → %s", n, owner, to))
			case present != nil && !present[n]:
				moves = append(moves, fmt.Sprintf("%s: %s, already gone, forgotten", n, owner))
			case slices.Contains(in.protected(kind), n):
				if kind == state.Local && len(dst) > 0 {
					moves = append(moves, crossKindMessage(kind, n, owner, true, dst))
				} else {
					moves = append(moves, fmt.Sprintf("%s: %s, protected and kept, forgotten", n, owner))
				}
			case len(dst) > 0:
				moves = append(moves, crossKindMessage(kind, n, owner, false, dst))
			default:
				moves = append(moves, fmt.Sprintf("%s: %s, kept, forgotten", n, owner))
			}
		}
	}
	return moves
}

// additions plans what is declared but not present, recorded for the first
// desired module that declares it. What is declared and already present but
// recorded for no module is taken over (Adopt), so a system set up by hand
// ends up recorded like one arcus installed. Protected packages are
// never removed, so there is nothing to take over.
func additions(in Input, st *state.State, op string, stage Stage, kind string, present map[string]bool) []Step {
	declares := in.Declares(kind)
	owned := map[string]bool{}
	for _, names := range st.Owned[kind] {
		for _, n := range names {
			owned[n] = true
		}
	}
	covered := map[string]bool{}
	var adopt, steps []Step
	for _, name := range in.Desired {
		var missing, taken []string
		for _, n := range declares[name] {
			if covered[n] {
				continue
			}
			covered[n] = true
			switch {
			case !present[n]:
				missing = append(missing, n)
			case !owned[n] && !slices.Contains(in.protected(kind), n):
				taken = append(taken, n)
			}
		}
		if len(taken) > 0 {
			adopt = append(adopt, Step{Stage: stage, Op: Adopt, Of: kind, Module: name, Names: taken})
		}
		if len(missing) > 0 {
			s := Step{Stage: stage, Op: op, Module: name, Names: missing}
			if kind == state.Apt {
				s.Of = kind
			}
			if op == Enable {
				s.Now = in.Modules[name].Units.Now
			}
			steps = append(steps, s)
		}
	}
	return append(adopt, steps...)
}

// Adopted returns the installed packages that must be marked explicitly
// installed in SystemTeardown before removals run, sorted: repository and AUR
// packages being taken over (and user half's AUR when h.User is set), plus
// installed packages moving into or out of own builds so a recursive -Rns on
// an outgoing depender cannot remove them.
func Adopted(in Input, h Half) []string {
	steps := additions(in, h.State, Install, Packages, in.RepositoryKind(), h.Installed)
	if h.User != nil {
		steps = append(steps, additions(in, h.User, Install, AURInstall, state.AUR, h.Installed)...)
	}
	var names []string
	for _, s := range steps {
		if s.Op == Adopt {
			names = append(names, s.Names...)
		}
	}
	ownedLocal := map[string]bool{}
	ownedOther := map[string]bool{}
	if h.State != nil {
		for _, pkgs := range h.State.Owned[state.Local] {
			for _, p := range pkgs {
				ownedLocal[p] = true
			}
		}
		for _, pkgs := range h.State.Owned[state.Pacman] {
			for _, p := range pkgs {
				ownedOther[p] = true
			}
		}
	}
	if h.User != nil {
		for _, pkgs := range h.User.Owned[state.AUR] {
			for _, p := range pkgs {
				ownedOther[p] = true
			}
		}
	}
	// Installed packages moving into own builds (including protected ones and
	// legacy dual-owned packages whose pacman/AUR record is being dropped).
	if local := in.Declares(state.Local); local != nil {
		for _, mod := range in.Desired {
			for _, pkg := range local[mod] {
				if h.Installed[pkg] && (!ownedLocal[pkg] || ownedOther[pkg]) {
					names = append(names, pkg)
				}
			}
		}
	}
	// Installed own builds being released and handed over to pacman or AUR
	// (even if protected or already owned by the destination).
	if h.State != nil && len(h.State.Owned[state.Local]) > 0 {
		after := h.State.Clone()
		in.Reconcile(after, state.Local, h.Installed)
		stillLocal := map[string]bool{}
		for _, pkgs := range after.Owned[state.Local] {
			for _, p := range pkgs {
				stillLocal[p] = true
			}
		}
		for pkg := range ownedLocal {
			if h.Installed[pkg] && !stillLocal[pkg] && len(in.keptForKinds(state.Local, pkg)) > 0 {
				names = append(names, pkg)
			}
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// localInstalls plans one install per own build that is missing, not owned
// under Local, built from a different recipe, or requested for rebuild.
func localInstalls(in Input, h Half) ([]Step, error) {
	ownedLocal := map[string]bool{}
	if h.State != nil {
		for _, pkgs := range h.State.Owned[state.Local] {
			for _, p := range pkgs {
				ownedLocal[p] = true
			}
		}
	}
	var steps []Step
	covered := map[string]bool{}
	declares := in.Declares(state.Local)
	for _, name := range in.Desired {
		for _, pkg := range declares[name] {
			if covered[pkg] {
				continue
			}
			covered[pkg] = true
			hash, err := module.RecipeHash(in.Modules[name].RecipeDir(pkg))
			if err != nil {
				return nil, err
			}
			if h.Installed[pkg] && ownedLocal[pkg] && h.State.Built[pkg] == hash && !slices.Contains(in.Rebuild, pkg) {
				continue
			}
			s := Step{Stage: LocalPackages, Op: InstallLocal, Module: name, Names: []string{pkg}, Recipe: hash}
			if h.Installed[pkg] && !ownedLocal[pkg] {
				s.Look = []string{"replaces the installed " + pkg}
			}
			steps = append(steps, s)
		}
	}
	return steps, nil
}

type layerPlan struct {
	off, on []Step
	// goes holds the paths whose file goes with a layer, comes those that new
	// layers deploy and changed modules add.
	goes, comes map[string]bool
	// after says where the files are now that paths have once all layers are in
	// place, or "" for a path without one. A path that isn't in it keeps its file.
	after map[string]string
	// brought holds those of after that come from modules.
	brought map[string]bool
	// below is after as it would be without any layer. Its keys are the paths that
	// modules have now.
	below map[string]string
	// others says that the run installs a package or links a unit's file, so that
	// one that the layers don't bring can be another one afterwards.
	others bool
}

// with returns p with the files of the other half's layers.
func (p layerPlan) with(other layerPlan) layerPlan {
	merge := func(a, b map[string]bool) map[string]bool {
		a = maps.Clone(a)
		maps.Copy(a, b)
		return a
	}
	p.goes, p.comes = merge(p.goes, other.goes), merge(p.comes, other.comes)
	p.brought = merge(p.brought, other.brought)
	p.after, p.below = maps.Clone(p.after), maps.Clone(p.below)
	maps.Copy(p.after, other.after)
	maps.Copy(p.below, other.below)
	return p
}

// layerSteps plans the layers of one half. Layers that are no longer
// desired go off, top first. Then the stack is brought to the desired order:
// from the lowest kept layer whose module changed or that sits out of order,
// every layer goes off and the desired ones come on again in order (a
// restack); new layers above all kept ones just go on top.
func layerSteps(in Input, h Half, teardown, setup Stage, unlinked []string) (layerPlan, error) {
	h.Layer = h.Layer.Snapshot()
	p := layerPlan{goes: map[string]bool{}, comes: map[string]bool{}, brought: map[string]bool{}}
	var kept []string
	for i := len(h.State.Modules) - 1; i >= 0; i-- {
		name := h.State.Modules[i]
		if slices.Contains(in.Desired, name) {
			kept = append([]string{name}, kept...)
		} else {
			p.off = append(p.off, Step{Stage: teardown, Op: LayerOff, Module: name})
		}
	}

	// A module only gets a layer in a half it has a tree for, so a module
	// with home files alone never needs sudo for an empty system layer.
	var target []string
	for _, name := range in.Desired {
		if slices.Contains(kept, name) {
			target = append(target, name)
			continue
		}
		has, err := h.Layer.HasTree(name)
		if err != nil {
			return p, err
		}
		if has {
			target = append(target, name)
		}
	}
	from := len(kept)
	for i, name := range kept {
		if target[i] != name {
			from = i
			break
		}
	}

	// freed holds the paths that the steps before a new layer leave empty:
	// the links removed, what the layers going off deploy and what changed
	// modules dropped.
	freed := map[string]bool{}
	for _, host := range unlinked {
		freed[host] = true
	}
	for _, s := range p.off {
		if err := h.Layer.Frees(s.Module, nil, freed); err != nil {
			return p, err
		}
	}
	var changes, changed []string
	for i, name := range kept {
		stale, err := h.Layer.Stale(name)
		if err != nil {
			return p, err
		}
		var dropped []string
		for _, c := range stale {
			line := fmt.Sprintf("%c %s", c.Op, c.Host)
			if info, err := os.Lstat(c.Host); c.Op == '+' && err == nil && !info.IsDir() && !freed[c.Host] {
				line = fmt.Sprintf("! %s%s", c.Host, keptAsBackup)
			}
			changes, changed = append(changes, line), append(changed, c.Host)
			switch c.Op {
			case '+':
				p.comes[c.Host] = true
			case '-':
				dropped = append(dropped, c.Host)
			}
		}
		if len(stale) > 0 {
			from = min(from, i)
		}
		if len(dropped) > 0 {
			if err := h.Layer.Frees(name, dropped, freed); err != nil {
				return p, err
			}
		}
	}

	// Layers being activated (kept restacked layers and new layers) are
	// previewed against the layers below them, which runs pre-flight checks
	// before any teardown and shows which existing files new layers replace.
	offBase := make(map[string]bool, len(p.off))
	for _, s := range p.off {
		offBase[s.Module] = true
	}
	restacked := make(map[string]bool, len(kept)-from)
	for _, name := range kept[from:] {
		restacked[name] = true
	}
	under, err := h.Layer.Uncovers(h.State.Modules, offBase)
	if err != nil {
		return p, err
	}
	for host := range under {
		p.goes[host] = true
	}
	all := map[string]bool{}
	for _, name := range h.State.Modules {
		all[name] = true
	}
	if p.below, err = h.Layer.Uncovers(h.State.Modules, all); err != nil {
		return p, err
	}
	down := maps.Clone(offBase)
	maps.Copy(down, restacked)
	if p.after, err = h.Layer.Uncovers(h.State.Modules, down); err != nil {
		return p, err
	}
	for host, at := range p.after {
		if at != p.below[host] {
			p.brought[at] = true // of a layer that stays
		}
	}
	var restackDigests map[string]string
	placed := map[string]string{}
	layers, err := h.Layer.PreviewFrom(from, target, h.State.Modules, freed, offBase)
	if err != nil {
		return p, err
	}
	for j, entries := range layers {
		name := target[from+j]
		var digest string
		if setup == SystemSetup {
			digest = layer.EntriesDigest(entries)
			if from < len(kept) {
				if restackDigests == nil {
					restackDigests = map[string]string{}
				}
				restackDigests[name] = digest
			}
		}
		for _, e := range entries {
			p.after[e.Host], p.brought[e.Src] = e.Src, true
			placed[e.Host] = name
		}
		if slices.Contains(kept, name) {
			continue
		}
		var layerChanges []string
		for _, e := range entries {
			p.comes[e.Host] = true
			changed = append(changed, e.Host) // also if a module above covers it
			if e.Backup != "" {
				keptName, err := filepath.Rel(filepath.Dir(e.Host), e.Backup)
				if err != nil {
					keptName = filepath.Base(e.Backup)
				}
				layerChanges = append(layerChanges, fmt.Sprintf("! %s (kept as %s)", e.Host, keptName))
			} else if setup == SystemSetup {
				layerChanges = append(layerChanges, "+ "+e.Host)
			}
		}
		if from < len(kept) {
			changes = append(changes, layerChanges...)
		} else {
			var digests map[string]string
			if digest != "" {
				digests = map[string]string{name: digest}
			}
			p.on = append(p.on, Step{Stage: setup, Op: LayerOn, Module: name, Changes: layerChanges, Digests: digests})
		}
	}
	if from < len(kept) {
		p.on = []Step{{Stage: setup, Op: Restack, Module: kept[from], Names: target[from:], Changes: changes, Digests: restackDigests}}
	}
	look, odd, sensitive, err := layersLook(h, target[:from], placed, changed, setup == SystemSetup)
	if err != nil {
		return p, err
	}
	// It is about all of these steps, so the first one says it.
	if len(p.off) > 0 {
		p.off[0].Look, p.off[0].Odd, p.off[0].Sensitive = look, odd, sensitive
	} else if len(p.on) > 0 {
		p.on[0].Look, p.on[0].Odd, p.on[0].Sensitive = look, odd, sensitive
	}
	return p, nil
}

// layersLook says whether the layer steps of one half need a look, for which files,
// and which of the paths that they change are sensitive. They need one unless each
// of these paths is new, with nothing there, or still holds exactly what arcus put
// there, and so does the backup of each file that another layer covers.
// stay are the layers that stay in place, placed names the layer that each path
// gets its file from otherwise, and changed are the paths that a module's change
// is about or that a new module has.
func layersLook(h Half, stay []string, placed map[string]string, changed []string, system bool) (look, odd, sensitive []string, err error) {
	type deployed struct {
		by string
		e  layer.Entry
	}
	before := map[string]deployed{}
	check := func(e layer.Entry, at string) {
		if h.Layer.Deployed(e, at) {
			return
		}
		why := "changed since arcus put it there"
		if at == "" { // it was gone already when another layer covered it
			at, why = e.Host, "deleted before another module's file came there"
		} else if info, err := os.Lstat(at); errors.Is(err, iofs.ErrNotExist) {
			why = "deleted since arcus put it there"
		} else if errors.Is(err, iofs.ErrPermission) || err == nil && info.Mode().IsRegular() && e.Kind == layer.KindCopy && syscall.Access(at, 4) != nil { // 4 is R_OK
			why = "you can't read it"
		} else if e.Kind == layer.KindLink {
			why = "no longer the link that arcus put there"
		}
		odd = append(odd, fmt.Sprintf("%s (%s)", at, why))
	}
	for _, name := range h.State.Modules {
		l, err := h.Layer.LoadLedger(name)
		if err != nil {
			return nil, nil, nil, err
		}
		if l == nil {
			continue
		}
		for _, e := range l.Entries {
			if was, ok := before[e.Host]; ok && !slices.Contains(stay, was.by) {
				check(was.e, e.Backup)
			}
			before[e.Host] = deployed{name, e}
		}
	}
	for host, was := range before {
		if by, ok := placed[host]; ok && by != was.by || !ok && !slices.Contains(stay, was.by) {
			changed = append(changed, host)
		}
	}
	for host := range placed {
		if was, ok := before[host]; !ok || !h.Layer.Deployed(was.e, host) {
			changed = append(changed, host) // new, or somebody changed or deleted it, or may have
		}
	}
	slices.Sort(changed)
	changed = slices.Compact(changed)
	for _, host := range changed {
		if was, ok := before[host]; ok {
			check(was.e, host)
		} else if _, err := os.Lstat(host); errors.Is(err, iofs.ErrPermission) {
			odd = append(odd, host+" (you can't read it)")
		} else if !errors.Is(err, iofs.ErrNotExist) {
			odd = append(odd, host+" (something is in the way)")
		}
	}
	if len(odd) > 0 {
		look = []string{"touches files that arcus didn't put there, that changed since or that you can't read"}
	}
	root, home := "", h.Layer.Target
	if system {
		root, home = home, ""
	}
	return look, odd, slices.DeleteFunc(changed, func(host string) bool { return !decidesLogin(host, root, home) }), nil
}

// Listed returns the packages that a desired module lists for this host,
// and the protected ones: what clean keeps.
func (in Input) Listed() map[string]bool {
	listed := map[string]bool{}
	for _, kind := range []string{in.RepositoryKind(), state.AUR, state.Local} {
		for _, names := range in.Declares(kind) {
			for _, n := range names {
				listed[n] = true
			}
		}
	}
	for _, n := range in.Protected {
		listed[n] = true
	}
	return listed
}

// Installed is what the package manager reports about the installed packages.
// Packages, only on Arch, makes the plan show what goes along with those to
// remove.
type Installed struct {
	All, Explicit, Unrequired map[string]bool
	Packages                  map[string]system.Package
}

// Clean makes listed and protected packages explicit and removes unlisted
// unrequired packages. On Arch it also demotes unlisted explicit packages
// that another package needs, unless p.Packages shows that they would go along
// with the others: then it removes them by name. APT keeps the manual marks of
// unlisted packages.
func Clean(in Input, p Installed) []Step {
	keep := in.Listed()
	arch := in.Supports(state.Pacman)
	var explicit, deps, remove []string
	for _, n := range slices.Sorted(maps.Keys(p.All)) {
		switch {
		case keep[n] && !p.Explicit[n]:
			explicit = append(explicit, n)
		case keep[n]:
		case p.Unrequired[n]:
			remove = append(remove, n)
		case p.Explicit[n] && arch:
			deps = append(deps, n)
		}
	}
	removal := Step{Op: RemoveUnlisted, Names: remove}
	if p.Packages != nil && len(remove) > 0 {
		// By then no unlisted package counts as explicitly installed.
		packages := maps.Clone(p.Packages)
		for _, n := range deps {
			pkg := packages[n]
			pkg.Explicit = false
			packages[n] = pkg
		}
		gone := cascade(remove, packages, keep)
		deps = slices.DeleteFunc(deps, func(n string) bool {
			if gone[n] {
				removal.Names = append(removal.Names, n)
			}
			return gone[n]
		})
		slices.Sort(removal.Names)
		for _, n := range slices.Sorted(maps.Keys(gone)) {
			if !slices.Contains(removal.Names, n) {
				removal.Along = append(removal.Along, n)
			}
		}
		if len(removal.Along) > 0 {
			removal.Changes = []string{"- these dependencies: " + strings.Join(removal.Along, " ")}
		}
	}
	var steps []Step
	for _, s := range []Step{
		{Op: MarkExplicit, Names: explicit},
		{Op: MarkDeps, Names: deps},
		removal,
	} {
		if len(s.Names) > 0 {
			if s.Op == RemoveUnlisted && !arch {
				s.Of = state.Apt
			}
			s.Stage = Packages
			steps = append(steps, s)
		}
	}
	return steps
}
