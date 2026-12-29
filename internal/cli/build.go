package cli

import (
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/grunclepug/arcus/internal/host"
	"github.com/grunclepug/arcus/internal/module"
	"github.com/grunclepug/arcus/internal/plan"
	"github.com/grunclepug/arcus/internal/state"
	"github.com/grunclepug/arcus/internal/system"
)

// cmdRebuild builds and reinstalls own builds even if their recipes didn't
// change, for example after a library they link against changed.
func (a *app) cmdRebuild(args []string) error {
	var o opts
	fs := a.flags("rebuild", &o, true, false)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return errors.New("usage: arcus rebuild [-y] [-n] <package...>")
	}
	a.rebuild = fs.Args()
	return a.change(&o, false, func(f *host.File) error {
		in, err := a.selection(f)
		if err != nil {
			return err
		}
		local := in.Declares(state.Local)
		for _, pkg := range a.rebuild {
			found := false
			for _, pkgs := range local {
				found = found || slices.Contains(pkgs, pkg)
			}
			if !found {
				return fmt.Errorf("%q is not an own build of a module that is on", pkg)
			}
		}
		return nil
	})
}

// pkgDir is where the package built from one exact recipe goes.
func (a *app) pkgDir(pkg, recipe string) string {
	return filepath.Join(a.paths.Cache, "pkg", pkg, recipe[:16])
}

// pkgName returns the package name of a package file name
// (<name>-<version>-<release>-<arch>.pkg.tar.<ext>).
func pkgName(file string) string {
	base, _, _ := strings.Cut(filepath.Base(file), ".pkg.tar.")
	parts := strings.Split(base, "-")
	if len(parts) < 4 {
		return ""
	}
	return strings.Join(parts[:len(parts)-3], "-")
}

// packageFile finds the package for pkg built from recipe. Other packages
// the same PKGBUILD produced (such as <pkg>-debug) are ignored.
func (a *app) packageFile(pkg, recipe string) (string, error) {
	dir := a.pkgDir(pkg, recipe)
	matches, _ := filepath.Glob(filepath.Join(dir, "*.pkg.tar.*"))
	matches = slices.DeleteFunc(matches, func(m string) bool {
		return strings.HasSuffix(m, ".sig") || pkgName(m) != pkg
	})
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return "", fmt.Errorf("no package %s in %s (does the PKGBUILD build pkgname=%s?)", pkg, dir, pkg)
	}
	return "", fmt.Errorf("several packages %s in %s: %s", pkg, dir, strings.Join(matches, ", "))
}

// build makes the package of an own build in the cache, as the user. A
// package already built from this exact recipe (by an earlier run that
// failed later) is reused, unless the build is a forced rebuild.
func (a *app) build(s plan.Step, r *system.Runner) error {
	pkg := s.Names[0]
	m := a.modules[s.Module]
	if m == nil {
		return fmt.Errorf("module %q does not exist", s.Module)
	}
	dir := m.RecipeDir(pkg)
	recipe, err := module.RecipeHash(dir)
	if err != nil {
		return err
	}
	if recipe != s.Recipe {
		return fmt.Errorf("the recipe of %s changed since the plan was shown; run the command again", pkg)
	}
	if slices.Contains(a.rebuild, pkg) {
		if err := os.RemoveAll(a.pkgDir(pkg, recipe)); err != nil {
			return err
		}
	}
	if _, err := a.packageFile(pkg, recipe); err == nil {
		fmt.Fprintf(a.stdout, "%s: using the package already built from this recipe\n", pkg)
		return nil
	}

	if err := os.MkdirAll(a.paths.Cache, 0o700); err != nil {
		return err
	}
	// makepkg writes into its directory, so it works on a copy: the recipe
	// in the dotfiles repository stays clean.
	work := filepath.Join(a.paths.Cache, "build", pkg)
	if err := os.RemoveAll(work); err != nil {
		return err
	}
	if err := copyTree(dir, work); err != nil {
		return fmt.Errorf("copying the recipe of %s: %w", pkg, err)
	}
	pkgdest, srcdest := a.pkgDir(pkg, recipe), filepath.Join(a.paths.Cache, "src")
	for _, d := range []string{pkgdest, srcdest} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	added, err := a.installBuildDeps(s, work, r)
	if err != nil {
		a.removeBuildDeps(added, r)
		return fmt.Errorf("building %s: %w", pkg, err)
	}
	profile := ""
	if len(added) > 0 {
		profile = filepath.Join(a.root, "etc", "profile")
	}
	err = r.Makepkg(work, pkgdest, srcdest, profile)
	a.removeBuildDeps(added, r)
	if err != nil {
		return fmt.Errorf("building %s: %w", pkg, err)
	}
	_, err = a.packageFile(pkg, recipe)
	return err
}

// installBuildDeps installs the packages that the plan said come only for the
// build in dir, and returns those that weren't there before. What else the build
// turns out to need is left to makepkg, where pacman asks. So is everything if
// it would no longer be what the plan showed, or if it conflicts with something.
func (a *app) installBuildDeps(s plan.Step, dir string, r *system.Runner) ([]string, error) {
	if len(s.Along) == 0 || r.NoConfirm || r.NonInteractive {
		return nil, nil
	}
	var missing, coming []string
	info, err := system.SrcInfo(dir, s.Names[0])
	if err == nil {
		missing, err = system.Missing(info.BuildDepends)
	}
	if err == nil {
		coming, err = system.Coming(missing)
	}
	if err != nil {
		return nil, err
	}
	more := slices.DeleteFunc(slices.Clone(coming), func(n string) bool { return slices.Contains(s.Along, n) })
	if len(more) > 0 {
		fmt.Fprintf(a.stdout, "%s now also needs what the plan didn't show, so pacman asks: %s\n", s.Names[0], sanitizeTerminal(strings.Join(more, " ")))
		return nil, nil
	}
	if len(coming) == 0 {
		return nil, nil
	}
	before, err := a.packages.Installed()
	if err != nil {
		return nil, err
	}
	runErr := r.InstallBuildDeps(missing)
	after, err := a.packages.Installed()
	if err != nil {
		return nil, errors.Join(runErr, err)
	}
	added := state.Added(coming, before, after)
	if runErr != nil && a.ctx.Err() == nil {
		fmt.Fprintf(a.stderr, "warning: %v; makepkg tries again, and pacman asks\n", runErr)
	}
	return added, a.ctx.Err()
}

// removeBuildDeps removes what installBuildDeps added, less what the user
// installed explicitly in the meantime. The build is done either way, so an
// error is only a warning.
func (a *app) removeBuildDeps(added []string, r *system.Runner) {
	if len(added) == 0 {
		return
	}
	installed, err := a.packages.Installed()
	if err == nil {
		var explicit map[string]bool
		if explicit, err = a.packages.Explicit(); err == nil {
			added = slices.DeleteFunc(added, func(n string) bool { return !installed[n] || explicit[n] })
			if len(added) == 0 {
				return
			}
			err = r.RemoveBuildDeps(added)
		}
	}
	if err != nil {
		fmt.Fprintf(a.stderr, "warning: the build dependencies stay installed: %v\n", err)
	}
}

type stagedPkg struct {
	pkg    string
	recipe string
}

// localPackageFile returns the package archive path to inspect or install.
// When root staged the batch into a private directory, only the staged copy
// matching both pkg and recipe is returned so pacman -Qip and pacman -U never
// touch the user-writable cache.
func (a *app) localPackageFile(pkg, recipe string) (string, error) {
	if a.stagedPkgs != nil {
		if staged, ok := a.stagedPkgs[stagedPkg{pkg, recipe}]; ok {
			return staged, nil
		}
		return "", fmt.Errorf("no staged package %s for %s", pkg, a.pkgDir(pkg, recipe))
	}
	return a.packageFile(pkg, recipe)
}

// stageLocalBatch copies each present own-build archive (and optional .sig)
// for batch from the user cache into a root-owned 0700 directory under
// SystemState before root inspects or installs them. Missing archives are left
// unstaged so plan.Hash / CheckBatch report recipe drift normally.
func (a *app) stageLocalBatch(in plan.Input, batch []string) (string, error) {
	stageDir := filepath.Join(a.paths.SystemState, ".stage")
	if err := os.RemoveAll(stageDir); err != nil {
		return "", fmt.Errorf("clearing own-build staging dir: %w", err)
	}
	if err := os.Mkdir(stageDir, 0o700); err != nil {
		return "", fmt.Errorf("creating own-build staging dir: %w", err)
	}
	a.stagedPkgs = map[stagedPkg]string{}
	declares := in.Declares(state.Local)
	pkgMod := map[string]string{}
	for _, mod := range in.Desired {
		for _, pkg := range declares[mod] {
			if _, seen := pkgMod[pkg]; !seen {
				pkgMod[pkg] = mod
			}
		}
	}
	for _, pkg := range batch {
		mod := pkgMod[pkg]
		if mod == "" || a.modules[mod] == nil {
			continue
		}
		recipe, err := module.RecipeHash(a.modules[mod].RecipeDir(pkg))
		if err != nil {
			continue
		}
		file, err := a.packageFile(pkg, recipe)
		if err != nil {
			continue
		}
		dst := filepath.Join(stageDir, filepath.Base(file))
		if err := a.stageRegularFile(file, dst); err != nil {
			_ = os.RemoveAll(stageDir)
			return "", fmt.Errorf("staging %s: %w", pkg, err)
		}
		if err := a.stageRegularFile(file+".sig", dst+".sig"); err != nil && !errors.Is(err, iofs.ErrNotExist) {
			_ = os.RemoveAll(stageDir)
			return "", fmt.Errorf("staging %s signature: %w", pkg, err)
		}
		a.stagedPkgs[stagedPkg{pkg, recipe}] = dst
	}
	return stageDir, nil
}

func (a *app) stageRegularFile(src, dst string) error {
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", src)
	}
	if a.sudoUID > 0 && info.Mode().Perm()&0o004 == 0 {
		if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != a.sudoUID {
			return fmt.Errorf("%s is not owned by invoking user (uid %d) or world-readable", src, a.sudoUID)
		}
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	return errors.Join(copyErr, closeErr)
}

// installLocal installs the packages of own builds in one transaction and
// records them: on success, ownership (for every installed package not yet
// owned under Local, including ones replacing an already-installed or
// protected package) and the recipe each one was built from; on failure, only
// packages newly present since before the transaction (an already-installed
// replacement stays unowned and is retried on the next apply).
func (a *app) installLocal(st *state.State, steps []plan.Step, r *system.Runner, save func() error) error {
	var files []string
	for _, s := range steps {
		file, err := a.localPackageFile(s.Names[0], s.Recipe)
		if err != nil {
			return err
		}
		files = append(files, file)
	}
	before, err := a.packages.Installed()
	if err != nil {
		return err
	}
	runErr := r.PacmanInstallFiles(files)
	after, err := a.packages.Installed()
	if err != nil {
		return errors.Join(runErr, err)
	}
	// Clear any orphaned recipe hashes before recording ownership so a failed
	// install cannot pair a stale hash with newly added ownership.
	st.PruneBuilt()
	ownedLocal := map[string]bool{}
	for _, names := range st.Owned[state.Local] {
		for _, n := range names {
			ownedLocal[n] = true
		}
	}
	for _, s := range steps {
		pkg := s.Names[0]
		if runErr == nil {
			if after[pkg] {
				if !ownedLocal[pkg] {
					st.Own(state.Local, s.Module, []string{pkg})
					ownedLocal[pkg] = true
				}
				if st.Built == nil {
					st.Built = map[string]string{}
				}
				st.Built[pkg] = s.Recipe
			}
			continue
		}
		if added := state.Added(s.Names, before, after); len(added) > 0 && !ownedLocal[pkg] {
			st.Own(state.Local, s.Module, added)
			ownedLocal[pkg] = true
		}
	}
	return errors.Join(runErr, save())
}

// copyTree copies a recipe directory: regular files with their mode, and
// symlinks as they are. Build output left by an in-place makepkg is skipped,
// as in module.RecipeHash.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d iofs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			if rel == "src" || rel == "pkg" {
				return filepath.SkipDir
			}
			return os.MkdirAll(target, 0o700)
		case strings.Contains(d.Name(), ".pkg.tar."):
			return nil
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case info.Mode().IsRegular():
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			return os.WriteFile(target, data, info.Mode().Perm())
		default:
			return nil
		}
	})
}
