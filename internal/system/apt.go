package system

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// Apt manages repository packages on Debian and Ubuntu.
type Apt struct{}

func (Apt) Name() string { return "apt" }

// aptOutput treats any failed query as an error. APT's simulation and dpkg's
// status formats must be read with a fixed locale.
func aptOutput(name string, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err,
			strings.TrimSpace(stdout.String()+"\n"+stderr.String()))
	}
	return stdout.String(), nil
}

func aptArchitecture() (string, error) {
	out, err := aptOutput("dpkg", "--print-architecture")
	return strings.TrimSpace(out), err
}

// aptName gives native and architecture-independent packages the unqualified
// names manifests use. A foreign instance must never stand in for either.
func aptName(name, arch, native string) string {
	if arch == "" || arch == "all" || arch == native {
		return name
	}
	return name + ":" + arch
}

func parseAptInstalled(out, native string) map[string]bool {
	packages := map[string]bool{}
	for line := range strings.Lines(out) {
		fields := strings.Split(line, "\t")
		if len(fields) != 3 {
			continue
		}
		// The second status letter is the package's installed state. Count
		// everything except not-installed ('n') and config-files ('c') so
		// trigger-pending and unfinished states keep ownership intact.
		st := strings.TrimRight(fields[2], "\r\n")
		if len(st) >= 2 && st[1] != 'n' && st[1] != 'c' {
			packages[aptName(fields[0], fields[1], native)] = true
		}
	}
	return packages
}

// parseAptUnfinished returns packages in an unfinished (unpacked,
// half-configured, half-installed) or reinst-required dpkg state, skipping
// harmless trigger states (W, t).
func parseAptUnfinished(out, native string, wanted map[string]bool) []string {
	var bad []string
	for line := range strings.Lines(out) {
		fields := strings.Split(line, "\t")
		if len(fields) != 3 {
			continue
		}
		st := strings.TrimRight(fields[2], "\r\n")
		if len(st) < 2 {
			continue
		}
		reinst := len(st) >= 3 && st[2] == 'R'
		switch st[1] {
		case 'U', 'F', 'H':
		default:
			if !reinst {
				continue
			}
		}
		name := aptName(fields[0], fields[1], native)
		if wanted == nil || wanted[name] {
			bad = append(bad, fmt.Sprintf("%s (%s)", name, strings.TrimSpace(st)))
		}
	}
	slices.Sort(bad)
	return bad
}

func aptQueryName(name, native string) string {
	pkg, arch, _ := strings.Cut(name, ":")
	return aptName(pkg, arch, native)
}

func parseAptManual(out, native string) map[string]bool {
	packages := map[string]bool{}
	for _, name := range strings.Fields(out) {
		packages[aptQueryName(name, native)] = true
	}
	return packages
}

func (Apt) Installed() (map[string]bool, error) {
	native, err := aptArchitecture()
	if err != nil {
		return nil, err
	}
	out, err := aptOutput("dpkg-query", "-W", "-f", `${Package}\t${Architecture}\t${db:Status-Abbrev}\n`)
	if err != nil {
		return nil, err
	}
	return parseAptInstalled(out, native), nil
}

// Unfinished returns wanted packages left in an unfinished or reinst-required
// dpkg state. A nil set asks for every package, as doctor does.
func (Apt) Unfinished(wanted map[string]bool) ([]string, error) {
	native, err := aptArchitecture()
	if err != nil {
		return nil, err
	}
	out, err := aptOutput("dpkg-query", "-W", "-f", `${Package}\t${Architecture}\t${db:Status-Abbrev}\n`)
	if err != nil {
		return nil, err
	}
	return parseAptUnfinished(out, native, wanted), nil
}

func (Apt) Explicit() (map[string]bool, error) {
	native, err := aptArchitecture()
	if err != nil {
		return nil, err
	}
	out, err := aptOutput("apt-mark", "showmanual")
	if err != nil {
		return nil, err
	}
	return parseAptManual(out, native), nil
}

func (Apt) Unrequired(promote []string) (map[string]bool, error) {
	if len(promote) == 0 {
		return aptAutoremovable()
	}
	path, err := aptExtendedStatesPath()
	if err != nil {
		return nil, err
	}
	dir, file, err := copyExtendedStates(path)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	args := append([]string{"-f", file, "-o", aptExact, "manual", "--"}, aptNames(promote)...)
	if _, err := aptOutput("apt-mark", args...); err != nil {
		return nil, err
	}
	return aptAutoremovable("-o", "Dir::State::extended_states="+file)
}

func aptExtendedStatesPath() (string, error) {
	out, err := aptOutput("apt-config", "shell", "EXT", "Dir::State::extended_states/f")
	if err != nil {
		return "", err
	}
	return parseAptConfigShell(out, "EXT")
}

func parseAptConfigShell(out, key string) (string, error) {
	prefix := key + "='"
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, prefix); ok && strings.HasSuffix(rest, "'") {
			val := strings.ReplaceAll(strings.TrimSuffix(rest, "'"), `'\''`, `'`)
			if val == "" {
				break
			}
			return val, nil
		}
	}
	return "", fmt.Errorf("apt-config did not report %s", key)
}

// copyExtendedStates copies src into a private temporary directory, treating a
// missing file as empty while returning any other read error.
func copyExtendedStates(src string) (dir, file string, err error) {
	data, err := os.ReadFile(src)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}
	dir, err = os.MkdirTemp("", "arcus-apt-marks-*")
	if err != nil {
		return "", "", err
	}
	file = filepath.Join(dir, "extended_states")
	if err := os.WriteFile(file, data, 0o600); err != nil {
		os.RemoveAll(dir)
		return "", "", err
	}
	return dir, file, nil
}

// aptSimulatedConfig writes a temporary APT config file clearing install
// post-invoke hooks. Upstream APT runs APT::Install::Post-Invoke-Success on
// empty transactions before checking -s, so simulations must clear it.
func aptSimulatedConfig() (string, func(), error) {
	f, err := os.CreateTemp("", "arcus-apt-sim-*.conf")
	if err != nil {
		return "", nil, err
	}
	name := f.Name()
	cleanup := func() { os.Remove(name) }
	if _, err := f.WriteString("#clear APT::Install::Post-Invoke-Success;\n"); err != nil {
		f.Close()
		cleanup()
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", nil, err
	}
	return name, cleanup, nil
}

func aptAutoremovable(options ...string) (map[string]bool, error) {
	native, err := aptArchitecture()
	if err != nil {
		return nil, err
	}
	cfg, cleanup, err := aptSimulatedConfig()
	if err != nil {
		return nil, err
	}
	defer cleanup()
	args := append(slices.Clone(options), "-s", "-c", cfg, "--no-purge", "autoremove")
	out, err := aptOutput("apt-get", args...)
	if err != nil {
		return nil, err
	}
	return aptSimulatedRemovals(out, native), nil
}

func aptSimulatedRemovals(out, native string) map[string]bool {
	packages := map[string]bool{}
	for line := range strings.Lines(out) {
		if fields := strings.Fields(line); len(fields) >= 2 && (fields[0] == "Remv" || fields[0] == "Purg") {
			packages[aptQueryName(fields[1], native)] = true
		}
	}
	return packages
}

// aptSimulatedInstalls returns the version of each package that comes, from
// lines such as "Inst name [old version] (version origin [arch])".
func aptSimulatedInstalls(out, native string) map[string]string {
	versions := map[string]string{}
	for line := range strings.Lines(out) {
		if fields := strings.Fields(line); len(fields) >= 3 && fields[0] == "Inst" {
			_, rest, _ := strings.Cut(line, " (")
			version, _, _ := strings.Cut(strings.TrimRight(rest, ")\n"), " ")
			versions[aptQueryName(fields[1], native)] = version
		}
	}
	return versions
}

const (
	aptExact        = "APT::Cmd::Pattern-Only=true"
	aptNoAutoKernel = "APT::Get::AutomaticRemove::Kernels=false"
)

func aptNames(names []string) []string {
	out := make([]string, len(names))
	for i, name := range names {
		// The suffix pins unqualified names to the native architecture and
		// keeps apt-get from reading a trailing '+' or '-' as an action.
		out[i] = name
		if !strings.Contains(name, ":") {
			out[i] += ":native"
		}
	}
	return out
}

func (a Apt) Check(install, release []string) ([]string, error) {
	if len(install) == 0 {
		kept, err := aptKept(release, nil, a.checkRemove)
		if err != nil {
			return nil, fmt.Errorf("checking removal of %s: %w", strings.Join(release, " "), err)
		}
		return kept, nil
	}
	if err := a.checkCandidates(install); err != nil {
		return nil, err
	}
	var kept []string
	if len(release) > 0 {
		coming, removed, err := aptComing(install, release)
		if err == nil {
			// The whole closure, because recommended packages come along too.
			closure := slices.Sorted(maps.Keys(coming))
			kept, err = aptKept(release, aptWithout(closure, release), func(remove []string) error {
				return checkInstall(install, closure, remove)
			})
		}
		if remove := aptWithout(release, kept); err == nil && len(remove) > 0 {
			// Again as Exchange does it, without what only these needed.
			if coming, removed, err = aptClosure(install, remove); err == nil {
				err = checkInstall(install, slices.Sorted(maps.Keys(coming)), remove)
			}
		}
		if err != nil {
			for _, name := range release {
				delete(removed, name)
			}
			if aptBrokenDependencies(err) && len(removed) > 0 {
				err = fmt.Errorf("APT would also remove %s", strings.Join(slices.Sorted(maps.Keys(removed)), " "))
			}
			return nil, fmt.Errorf("checking installation of %s with removal of %s: %w",
				strings.Join(install, " "), strings.Join(release, " "), err)
		}
	}
	if len(kept) == len(release) {
		if err := checkInstall(install, nil, nil); err != nil {
			return nil, fmt.Errorf("checking installation of %s: %w", strings.Join(install, " "), err)
		}
	}
	return kept, nil
}

// aptClosure returns the packages that APT installs or upgrades for install
// when remove goes, themselves included, with their versions, and all that it
// would remove.
func aptClosure(install, remove []string, options ...string) (map[string]string, map[string]bool, error) {
	op := slices.Concat([]string{"--no-auto-remove", "--no-purge"}, options, aptInstall)
	out, err := aptSimulate(op, aptExchangeNames(install, remove))
	if err != nil {
		return nil, nil, err
	}
	native, err := aptArchitecture()
	if err != nil {
		return nil, nil, err
	}
	return aptSimulatedInstalls(out, native), aptSimulatedRemovals(out, native), nil
}

func (Apt) Coming(install, remove []string) ([]string, error) {
	coming, _, err := aptClosure(install, remove)
	return slices.Sorted(maps.Keys(coming)), err
}

// aptComing is aptClosure with release still installed, but without what only
// release needs, such as what its own upgrade would bring.
func aptComing(install, release []string) (map[string]string, map[string]bool, error) {
	marks, cleanup, err := aptReleasedMarks(release)
	if err != nil {
		return nil, nil, err
	}
	defer cleanup()
	return aptClosure(install, nil, "--auto-remove", "-o", marks,
		"-o", "APT::AutoRemove::RecommendsImportant=true", "-o", "APT::AutoRemove::SuggestsImportant=false")
}

// checkInstall simulates Install, or Exchange if there is something to remove.
func checkInstall(install, closure, remove []string) error {
	op, names := aptInstallOnly, aptNames(install)
	if len(remove) > 0 {
		op, names = aptExchange, aptExchangeNames(closure, remove)
	}
	out, err := aptSimulate(op, names)
	if err != nil {
		return err
	}
	native, err := aptArchitecture()
	if err != nil {
		return err
	}
	removed := aptSimulatedRemovals(out, native)
	var skipped []string
	for _, name := range remove {
		if !removed[aptQueryName(name, native)] {
			skipped = append(skipped, name)
		}
		delete(removed, aptQueryName(name, native))
	}
	if len(skipped) > 0 {
		return fmt.Errorf("APT would not remove %s", strings.Join(skipped, " "))
	}
	if len(removed) > 0 {
		return fmt.Errorf("APT would also remove %s", strings.Join(slices.Sorted(maps.Keys(removed)), " "))
	}
	installed := aptSimulatedInstalls(out, native)
	for _, name := range install {
		if installed[aptQueryName(name, native)] == "" {
			skipped = append(skipped, name)
		}
	}
	if len(skipped) > 0 {
		return fmt.Errorf("APT would not install %s", strings.Join(skipped, " "))
	}
	return nil
}

// checkCandidates requires concrete package names so APT can't substitute a
// provider for a virtual name that arcus would never find in dpkg's state.
func (Apt) checkCandidates(names []string) error {
	args := append([]string{"-o", aptExact, "-o", "APT::Cache::ShowVirtuals=false", "--no-all-versions", "show", "--"}, aptNames(names)...)
	out, err := aptOutput("apt-cache", args...)
	if err != nil {
		var exitErr *exec.ExitError
		msg := err.Error()
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 100 ||
			(!strings.Contains(msg, "E: No packages found") && !strings.Contains(msg, "Error: No packages found")) {
			return err
		}
		out = ""
	}
	found := map[string]bool{}
	for line := range strings.Lines(out) {
		if name, ok := strings.CutPrefix(line, "Package: "); ok {
			found[strings.TrimSpace(name)] = true
		}
	}
	var missing []string
	for _, name := range names {
		if !found[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("no APT candidate for %s; list concrete packages (run 'apt update' if package lists are stale)", strings.Join(missing, " "))
	}
	return nil
}

var (
	aptInstall     = []string{"-o", "APT::Get::Mark-Auto=false", "-o", "APT::Get::Only-Upgrade=false", "install"}
	aptInstallOnly = append([]string{"--no-remove"}, aptInstall...)

	// Without its resolver, APT can't add reverse dependencies to a removal or
	// install substitutes. It still checks dependencies under its lock.
	aptNoResolver = []string{"--no-auto-remove", "--no-purge", "-o", "APT::Get::CallResolver=false"}
	aptRemoval    = slices.Concat(aptNoResolver, []string{"remove"})
	aptExchange   = slices.Concat(aptNoResolver, aptInstall)
)

func (Apt) Install(r *Runner, names []string) error {
	versions, _, err := aptClosure(names, nil)
	if err != nil {
		return err
	}
	pinned, err := aptPinned(names, versions)
	if err != nil {
		return err
	}
	return aptChange(r, aptInstallOnly, pinned)
}

// aptPinned names the packages with the versions that a simulation has just
// shown. If the package lists change before the run, APT then refuses, where it
// would install another package for a name that has become virtual.
func aptPinned(names []string, versions map[string]string) ([]string, error) {
	pinned := aptNames(names)
	var missing []string
	for i, name := range names {
		if versions[name] == "" {
			missing = append(missing, name)
		}
		pinned[i] += "=" + versions[name]
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("APT would not install %s", strings.Join(missing, " "))
	}
	return pinned, nil
}

// aptWithout returns the names that aren't in drop.
func aptWithout(names, drop []string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(n string) bool { return slices.Contains(drop, n) })
}

// aptExchangeNames names no package both ways: APT would keep it and succeed.
func aptExchangeNames(install, remove []string) []string {
	names := aptNames(aptWithout(install, remove))
	for _, name := range aptNames(remove) {
		names = append(names, name+"-")
	}
	return names
}

// Exchange installs and removes packages in one transaction, so that what
// needs a provider they replace never goes without one. It names every
// package that changes, and APT does exactly that or refuses.
func (a Apt) Exchange(r *Runner, install, remove []string) error {
	versions, _, err := aptClosure(install, remove)
	if err != nil {
		return err
	}
	deps := aptWithout(slices.Sorted(maps.Keys(versions)), install)
	pinned, err := aptPinned(slices.Concat(install, deps), versions)
	if err != nil {
		return err
	}
	manual, err := a.Explicit()
	if err != nil {
		return err
	}
	runErr := aptChange(r, aptExchange, append(pinned, aptExchangeNames(nil, remove)...))
	// Being named marked the dependencies manual, also if APT failed halfway.
	// Mark-Auto=true would drop the new packages that nothing needs instead.
	installed, err := a.Installed()
	if err != nil {
		return errors.Join(runErr, err)
	}
	auto := slices.DeleteFunc(deps, func(n string) bool { return !installed[n] || manual[n] })
	if len(auto) == 0 {
		return runErr
	}
	return errors.Join(runErr, a.Mark(r, false, auto))
}

func (Apt) checkRemove(names []string) error {
	out, err := aptSimulate(aptRemoval, aptNames(names))
	if err != nil {
		return err
	}
	native, err := aptArchitecture()
	if err != nil {
		return err
	}
	removed := aptSimulatedRemovals(out, native)
	for _, name := range names {
		delete(removed, aptQueryName(name, native))
	}
	if len(removed) > 0 {
		return fmt.Errorf("APT would also remove %s", strings.Join(slices.Sorted(maps.Keys(removed)), " "))
	}
	if installed := aptSimulatedInstalls(out, native); len(installed) > 0 {
		return fmt.Errorf("APT would also install %s", strings.Join(slices.Sorted(maps.Keys(installed)), " "))
	}
	return nil
}

func (a Apt) CheckRemove(names []string) error {
	if err := a.checkRemove(names); err != nil {
		return fmt.Errorf("checking removal of %s: %w", strings.Join(names, " "), err)
	}
	return nil
}

func aptSimulate(op, names []string) (string, error) {
	cfg, cleanup, err := aptSimulatedConfig()
	if err != nil {
		return "", err
	}
	defer cleanup()
	args := append([]string{"-s", "-y", "-c", cfg, "-o", aptExact, "-o", aptNoAutoKernel}, op...)
	return aptOutput("apt-get", append(append(args, "--"), names...)...)
}

func aptBrokenDependencies(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "The following packages have unmet dependencies:\n") ||
		strings.Contains(msg, "Unsatisfied dependencies:\n")
}

// aptKept returns the packages of names that must stay because something
// installed, or about to be, needs them. check simulates removing packages.
// On a dependency refusal, a temporary set of install marks lets autoremove
// find groups that can leave together, including cycles.
func aptKept(names, install []string, check func([]string) error) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	if err := check(names); err == nil {
		return nil, nil
	} else if !aptBrokenDependencies(err) {
		return nil, err
	}
	unrequired, err := aptReleasedRemovals(names, install)
	if err != nil {
		return nil, err
	}
	return aptSplitRelease(names, unrequired, check)
}

func aptSplitRelease(names []string, unrequired map[string]bool, check func([]string) error) ([]string, error) {
	// Autoremove can retain both providers of a dependency or protect a
	// package based on its priority. Test each retained package with the
	// safe group, repeating while another package joins it.
	var remove, pending []string
	for _, name := range names {
		if unrequired[name] {
			remove = append(remove, name)
		} else {
			pending = append(pending, name)
		}
	}
	if len(remove) > 0 {
		if err := check(remove); err != nil {
			return nil, err
		}
	}
	for {
		var kept []string
		changed := false
		for _, name := range pending {
			candidate := slices.Concat(remove, []string{name})
			if err := check(candidate); err == nil {
				remove = candidate
				changed = true
			} else if aptBrokenDependencies(err) {
				kept = append(kept, name)
			} else {
				return nil, err
			}
		}
		if !changed || len(kept) == 0 {
			return kept, nil
		}
		pending = kept
	}
}

// aptReleasedMarks returns the option for install marks by which names are the
// only automatic packages.
func aptReleasedMarks(names []string) (string, func(), error) {
	dir, err := os.MkdirTemp("", "arcus-apt-marks-*")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { os.RemoveAll(dir) }
	file := filepath.Join(dir, "extended_states")
	if err = os.WriteFile(file, nil, 0o600); err == nil {
		args := append([]string{"-f", file, "-o", aptExact, "auto", "--"}, aptNames(names)...)
		_, err = aptOutput("apt-mark", args...)
	}
	if err != nil {
		cleanup()
		return "", nil, err
	}
	return "Dir::State::extended_states=" + file, cleanup, nil
}

func aptReleasedRemovals(names, install []string) (map[string]bool, error) {
	marks, cleanup, err := aptReleasedMarks(names)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	options := []string{"-o", marks,
		"-o", "APT::AutoRemove::RecommendsImportant=false", "-o", "APT::AutoRemove::SuggestsImportant=false"}
	if len(install) == 0 {
		return aptAutoremovable(options...)
	}
	native, err := aptArchitecture()
	if err != nil {
		return nil, err
	}
	out, err := aptSimulate(append(append(options, "--auto-remove", "--no-purge"), aptInstall...), aptNames(install))
	if err != nil {
		return nil, err
	}
	return aptSimulatedRemovals(out, native), nil
}

func (Apt) Remove(r *Runner, names []string) error {
	return aptChange(r, aptRemoval, aptNames(names))
}

func aptChange(r *Runner, op, names []string) error {
	args := []string{"-o", aptExact, "-o", aptNoAutoKernel}
	var env []string
	if r.NoConfirm || r.NonInteractive {
		args = append(args, "-y")
		env = append(env, "DEBIAN_FRONTEND=noninteractive")
	}
	if r.NonInteractive {
		args = append(args, "-o", "Dpkg::Options::=--force-confold")
		env = append(env, "UCF_FORCE_CONFFOLD=1")
	}
	args = append(args, op...)
	args = append(append(args, "--"), names...)
	return r.runIn("", env, "apt-get", args...)
}

func (Apt) Mark(r *Runner, explicit bool, names []string) error {
	reason := "auto"
	if explicit {
		reason = "manual"
	}
	return r.run("apt-mark", append([]string{"-o", aptExact, reason, "--"}, aptNames(names)...)...)
}
