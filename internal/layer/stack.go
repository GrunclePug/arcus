// Package layer deploys the files of modules onto a target tree as
// reversible layers, journaled in a write-ahead ledger, with a separate home
// and system half.
package layer

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/grunclepug/rig/atomicfile"
)

// Stacker manages the layers of one half: the home/ trees of the modules
// deployed into $HOME as symlinks, or their system/ trees deployed under the
// root prefix as copies.
//
// Model: for a given host path P, the active modules that deploy P form a
// chain in stack order. The topmost deployment lives at P itself; every
// lower one lives at the Backup path recorded by the entry directly above
// it; the bottom entry's Backup holds the host's original (if any).
// Removing any link of the chain splices it out, so layers can be torn down
// in any order without stranding or deleting the original.
type Stacker struct {
	// Subdir is the module subdirectory this half deploys ("home" or "system").
	Subdir string
	// Target is the directory Subdir maps onto: $HOME, or the root prefix
	// ("/" outside tests).
	Target string
	// Copy deploys copies verified by SHA-256 instead of symlinks.
	Copy bool
	// CopyDirs lists host directories whose direct entries are copied
	// instead of symlinked when Copy is false (such as user systemd unit
	// directories).
	CopyDirs []string
	// Allowed limits deployments to these directories below Target. Empty
	// means anywhere below Target.
	Allowed []string
	// StateDir is the half's state directory. Ledgers live in its ledger/
	// subdirectory, and no module may deploy anything into it.
	StateDir string
	// Dirs maps every known module name to its directory.
	Dirs map[string]string
	// ProtectedDirs are additional directories (beyond StateDir and Dirs)
	// that no module may deploy into.
	ProtectedDirs []string
	// ProtectedFiles are files (such as the running binary) that no module
	// may deploy over or replace via an ancestor.
	ProtectedFiles []string
	// SourceReadable, when set, checks an opened source file in a module
	// tree before reading it.
	SourceReadable func(path string, info os.FileInfo) error

	// Keep are the directories, with symlinks resolved, that stay although a
	// layer created them, because a module that is on needs them. Kept records
	// one that no layer does any more.
	Keep []string
	Kept func(dir string) error
	// Warn receives non-fatal diagnostics. Defaults to slog.
	Warn func(format string, args ...any)

	// holding is set between Hold and Release. A hold an interrupted
	// restack left on disk is released by doctor, never by a turn-off.
	holding bool

	// CrashHook, when set, runs between the individual changes of an
	// operation. Tests panic from it to simulate a crash at that point.
	CrashHook func()
	// saveHook, when set, runs before a ledger is saved. Tests fail a save
	// through it.
	saveHook func(module string) error

	// What a Snapshot has read: ledgers by module, and the results of resolved
	// and followSymlinks by path. Any other Stacker has nil maps here and reads
	// everything afresh.
	seenLedgers              map[string]*Ledger
	seenResolved, seenFollow map[string]string
}

// Snapshot returns a copy of s that reads each ledger and resolves each path
// only once, for planning several layers or links in a row. It is for looking
// while nothing changes on disk, never for changing anything itself.
func (s *Stacker) Snapshot() *Stacker {
	c := *s
	c.seenLedgers = map[string]*Ledger{}
	c.seenResolved, c.seenFollow = map[string]string{}, map[string]string{}
	return &c
}

// once returns fn(path), remembering it in seen unless that is nil.
func once(seen map[string]string, path string, fn func(string) string) string {
	out, ok := seen[path]
	if !ok {
		out = fn(path)
		if seen != nil {
			seen[path] = out
		}
	}
	return out
}

func (s *Stacker) resolved(path string) string {
	return once(s.seenResolved, path, resolved)
}

func (s *Stacker) followSymlinks(path string) string {
	return once(s.seenFollow, path, func(p string) string { return followSymlinks(p, os.Readlink) })
}

// NewHome returns the stacker for the user half: home/ trees are symlinked
// into home.
func NewHome(home, stateDir string, dirs map[string]string) *Stacker {
	return &Stacker{Subdir: "home", Target: home, StateDir: stateDir, Dirs: dirs, Warn: warn}
}

// NewSystem returns the stacker for the system half: system/ trees are
// copied below root, only into /etc and /usr/local. Copies are owned by the
// running process, which is root outside tests.
func NewSystem(root, stateDir string, dirs map[string]string) *Stacker {
	return &Stacker{
		Subdir: "system", Target: root, Copy: true, Allowed: []string{"etc", "usr/local"},
		StateDir: stateDir, Dirs: dirs, Warn: warn,
	}
}

func warn(format string, args ...any) {
	slog.Warn(fmt.Sprintf(format, args...))
}

func (s *Stacker) crashPoint() {
	if s.CrashHook != nil {
		s.CrashHook()
	}
}

// tree returns the directory of module that this half deploys, or "" if the
// module is unknown.
func (s *Stacker) tree(module string) string {
	dir, ok := s.Dirs[module]
	if !ok {
		return ""
	}
	return filepath.Join(dir, s.Subdir)
}

// statTree inspects module's tree root (home or system) without following a
// symlink at the tree root itself (a symlinked module directory still works).
// Missing or non-directory roots report ok=false, err=nil; symlinked roots and
// lookup errors return an error.
func (s *Stacker) statTree(module string) (tree string, ok bool, err error) {
	tree = s.tree(module)
	if tree == "" {
		return "", false, nil
	}
	info, err := os.Lstat(tree)
	if err != nil {
		if isAbsent(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("inspecting %s: %w", tree, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", false, fmt.Errorf("%s is a symlink; a module tree must be a real directory", tree)
	}
	if !info.IsDir() {
		return "", false, nil
	}
	return tree, true, nil
}

// HasTree reports whether module has anything for this half to deploy.
func (s *Stacker) HasTree(module string) (bool, error) {
	_, ok, err := s.statTree(module)
	return ok, err
}

// hostPathFor maps a file inside a module tree onto the target.
func (s *Stacker) hostPathFor(tree, src string) (string, error) {
	rel, err := filepath.Rel(tree, src)
	if err != nil {
		return "", fmt.Errorf("relating %q to %q: %w", src, tree, err)
	}
	return filepath.Join(s.Target, rel), nil
}

// copyHost reports whether host is deployed as a copy rather than a symlink.
func (s *Stacker) copyHost(host string) bool {
	return s.Copy || slices.Contains(s.CopyDirs, filepath.Dir(host))
}

// OwnData reports whether host lies inside arcus's own data: the state
// directory or a module directory. Both spellings count, the configured one
// and the one with symlinks resolved, since ~/.config/arcus is usually a
// link into a checkout that $HOME also reaches directly.
func (s *Stacker) OwnData(host string) bool {
	return s.ownDataWithCleared(host, "", false)
}

// OwnDataOrAncestor reports whether host lies inside arcus's own data or is
// an ancestor of one of its protected directories.
func (s *Stacker) OwnDataOrAncestor(host string) bool {
	return s.ownDataWithCleared(host, "", true)
}

func resolveHost(host, clearedDir string, fn func(string) string) string {
	if clearedDir != "" {
		if rel, err := filepath.Rel(filepath.Dir(clearedDir), host); err == nil {
			return filepath.Join(fn(filepath.Dir(clearedDir)), rel)
		}
	}
	return filepath.Join(fn(filepath.Dir(host)), filepath.Base(host))
}

func (s *Stacker) ownDataWithCleared(host, clearedDir string, ancestors bool) bool {
	// The parent only: a deployed file is itself a link into a module.
	real := resolveHost(host, clearedDir, s.resolved)
	dirs := slices.Concat([]string{s.StateDir}, s.ProtectedDirs, slices.Collect(maps.Values(s.Dirs)))
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		rd := s.resolved(dir)
		if isWithin(host, dir) || isWithin(real, rd) {
			return true
		}
		if ancestors && (isWithin(dir, host) || isWithin(rd, real)) {
			return true
		}
	}
	for _, file := range s.ProtectedFiles {
		if file == "" {
			continue
		}
		rf := s.resolved(file)
		if isWithin(host, file) || isWithin(file, host) || isWithin(real, rf) || isWithin(rf, real) {
			return true
		}
	}
	return false
}

// resolved returns path with the symlinks in its longest existing prefix
// resolved, and the rest appended as it is.
func resolved(path string) string {
	for dir, rest := path, ""; ; dir, rest = filepath.Dir(dir), filepath.Join(filepath.Base(dir), rest) {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(real, rest)
		}
		if dir == filepath.Dir(dir) {
			return path
		}
	}
}

func (s *Stacker) allowed(host string) bool {
	if len(s.Allowed) == 0 {
		return true
	}
	for _, a := range s.Allowed {
		root := filepath.Join(s.Target, a)
		if host != root && isWithin(host, root) {
			return true
		}
	}
	return false
}

// ErrForeign is returned when a host path no longer holds what arcus deployed.
var ErrForeign = errors.New("foreign modification")

// EntriesDigest returns a deterministic SHA-256 digest of the copied entries'
// host paths, modes and content hashes. It depends only on the module's source
// files, never on whether a host path already exists.
func EntriesDigest(entries []Entry) string {
	var lines []string
	for _, e := range entries {
		if e.Kind == KindCopy {
			lines = append(lines, fmt.Sprintf("%s\x00%s\x00%s\n", e.Host, e.Mode, e.SHA256))
		}
	}
	slices.Sort(lines)
	h := sha256.New()
	for _, line := range lines {
		_, _ = io.WriteString(h, line)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Activate layers module on top of activeStack (which must not contain it).
// On any error, including ctx cancellation, every mutation made by this call
// is rolled back and the ledger is removed.
func (s *Stacker) Activate(ctx context.Context, module string, activeStack []string) error {
	return s.ActivateVerified(ctx, module, activeStack, "")
}

// ActivateVerified is Activate, additionally refusing before any disk mutation
// when wantDigest is non-empty and the planned entries do not match it.
func (s *Stacker) ActivateVerified(ctx context.Context, module string, activeStack []string, wantDigest string) (err error) {
	if l, err := s.LoadLedger(module); err != nil {
		return err
	} else if l != nil {
		return fmt.Errorf("module %q already has a ledger (status %q); run 'arcus doctor --fix'", module, l.Status)
	}

	below, err := s.loadStack(activeStack)
	if err != nil {
		return err
	}
	if err := s.yieldHeldDirs(module); err != nil {
		return err
	}

	// Phase 1: plan and pre-flight every path before touching anything.
	plan, err := s.planActivation(module, below, activeStack, true, nil, nil, nil)
	if err != nil {
		return err
	}
	if wantDigest != "" && EntriesDigest(plan) != wantDigest {
		return fmt.Errorf("system files of %q changed since the plan was shown; run the command again", module)
	}

	// Phase 2: apply, journaling each step before performing it.
	l := &Ledger{Module: module, Status: StatusActivating}
	if err := s.saveLedger(l); err != nil {
		return err
	}
	defer func() {
		if err == nil {
			return
		}
		if rbErr := s.Rollback(module); rbErr != nil {
			err = fmt.Errorf("%w; rollback incomplete: %v (run 'arcus doctor --fix')", err, rbErr)
		}
	}()

	tree, ok, err := s.statTree(module)
	if err != nil {
		return err
	}
	if !ok && len(plan) > 0 {
		return fmt.Errorf("module %q tree disappeared during activation", module)
	}
	for _, e := range plan {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("activation of %q interrupted: %w", module, err)
		}

		// Re-check right before mutating: the host may have changed since planning.
		if err := s.symlinkProblem(e.Host); err != nil {
			return err
		}
		if s.Copy {
			if msg, uerr := s.unsafeSystemAncestor(e.Host); msg != "" {
				return errors.New(msg)
			} else if uerr != nil {
				return uerr
			}
		}
		hostExists, err := statExists(e.Host)
		if err != nil {
			return fmt.Errorf("checking %q: %w", e.Host, err)
		}
		if hostExists != (e.Backup != "") {
			return fmt.Errorf("host path %q changed during activation", e.Host)
		}
		if e.Backup != "" {
			if dir, berr := s.checkBackupDirs(e.Host, s.Copy); dir != "" {
				return errors.New(formatSymlinkGroups([]symlinkHit{{dir, e.Backup}}, activateSymlinkAdvice)[0])
			} else if berr != nil {
				return berr
			}
			backupExists, err := statExists(e.Backup)
			if err != nil {
				return fmt.Errorf("checking backup %q: %w", e.Backup, err)
			}
			if backupExists {
				return fmt.Errorf("backup path %q appeared during activation", e.Backup)
			}
		}

		created, err := missingDirs(filepath.Dir(e.Host))
		if err != nil {
			return err
		}
		l.CreatedDirs = append(l.CreatedDirs, created...)
		l.Entries = append(l.Entries, e)
		if err := s.saveLedger(l); err != nil {
			return err
		}
		s.crashPoint()

		if len(created) > 0 {
			if err := MkdirAll(filepath.Dir(e.Host)); err != nil {
				return fmt.Errorf("creating parent directories for %q: %w", e.Host, err)
			}
		}
		if e.Backup != "" {
			if err := s.ensureBackupDir(e.Host); err != nil {
				return fmt.Errorf("preparing backup directory for %q: %w", e.Host, err)
			}
			if err := renameDurable(e.Host, e.Backup); err != nil {
				return fmt.Errorf("backing up %q to %q: %w", e.Host, e.Backup, err)
			}
			s.crashPoint()
		}
		if err := s.deployEntry(tree, e); err != nil {
			return fmt.Errorf("deploying %q: %w", e.Host, err)
		}
		s.crashPoint()
	}

	l.Status = StatusActive
	return s.saveLedger(l)
}

func (s *Stacker) readSource(tree, rel string) ([]byte, os.FileMode, error) {
	f, info, err := openNoFollowInTree(tree, rel)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	if !info.Mode().IsRegular() {
		return nil, info.Mode(), fmt.Errorf("%s: not a regular file (files at this path are copied, never linked)", filepath.Join(tree, rel))
	}
	if s.SourceReadable != nil {
		if err := s.SourceReadable(filepath.Join(tree, rel), info); err != nil {
			return nil, info.Mode(), err
		}
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, info.Mode(), err
	}
	return data, info.Mode(), nil
}

func (s *Stacker) deployEntry(tree string, e Entry) error {
	if e.Kind == KindLink {
		// Nothing is at e.Host, so a file that appears there is the user's,
		// and Symlink refuses to replace it.
		if err := os.Symlink(e.Src, e.Host); err != nil {
			return err
		}
		return atomicfile.SyncDir(filepath.Dir(e.Host))
	}
	rel, ok := inTree(tree, e.Src)
	if !ok {
		return fmt.Errorf("%s is outside module tree %q", e.Src, tree)
	}
	data, srcMode, err := s.readSource(tree, rel)
	if err != nil {
		return err
	}
	if hashBytes(data) != e.SHA256 || copyMode(srcMode) != e.Mode {
		return fmt.Errorf("%s changed during activation", e.Src)
	}
	mode, err := parseMode(e.Mode)
	if err != nil {
		return err
	}
	return s.createCopy(e.Host, data, mode, e.UID, e.GID)
}

// Preview returns what activating module on top of activeStack would do,
// running the same pre-flight checks except the write-permission one, so the
// user can preview the root half. Entries with a Backup replace an existing
// file. Paths in freed count as empty: steps that run first remove them.
// currentStack is the live stack before this run's teardowns, off names the
// modules in currentStack that tear down before module activates, and
// restacked names the kept modules torn down and re-activated by a restack;
// together they project which recorded backups, hosts and created directories
// stay protected and which depart.
func (s *Stacker) Preview(module string, activeStack, currentStack []string, freed, off, restacked map[string]bool) ([]Entry, error) {
	below, err := s.loadStack(activeStack)
	if err != nil {
		return nil, err
	}
	return s.planActivation(module, below, currentStack, false, freed, off, restacked)
}

// Frees adds to freed the paths that taking module's entries for hosts off
// leaves empty (all of its entries when hosts is nil): those that didn't
// replace a file, since a replaced file comes back.
func (s *Stacker) Frees(module string, hosts []string, freed map[string]bool) error {
	l, err := s.LoadLedger(module)
	if err != nil || l == nil {
		return err
	}
	for _, e := range l.Entries {
		if e.Backup == "" && (hosts == nil || slices.Contains(hosts, e.Host)) {
			freed[e.Host] = true
		}
	}
	return nil
}

// Uncovers returns, for every host path that the layers of stack in off have on
// top, where the file is that it has once they are off, or "" if it has none.
func (s *Stacker) Uncovers(stack []string, off map[string]bool) (map[string]string, error) {
	under, settled := map[string]string{}, map[string]bool{}
	for _, name := range slices.Backward(stack) {
		l, err := s.LoadLedger(name)
		if err != nil {
			return nil, err
		}
		if l == nil {
			continue
		}
		for _, e := range l.Entries {
			if !off[name] {
				settled[e.Host] = true
			} else if !settled[e.Host] {
				under[e.Host] = e.Backup
			}
		}
	}
	return under, nil
}

const (
	activateSymlinkAdvice = "remove it first"
	teardownSymlinkAdvice = "make it a real directory again, with everything that was in it back in place if you moved it"
)

type symlinkHit struct {
	dir  string
	host string
}

// parentLink returns the first existing directory between Target and host
// that is a symlink, or "" if none is. Only ErrNotExist and ENOTDIR count as
// absent; any other Lstat error is returned so unreadable paths aren't treated
// as missing.
func (s *Stacker) parentLink(host string) (string, error) {
	var dirs []string
	for dir := filepath.Dir(host); dir != s.Target && isWithin(dir, s.Target); dir = filepath.Dir(dir) {
		dirs = append([]string{dir}, dirs...)
	}
	for _, dir := range dirs {
		info, err := os.Lstat(dir)
		if err != nil {
			if isAbsent(err) {
				return "", nil
			}
			return "", fmt.Errorf("inspecting %s: %w", dir, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return dir, nil
		}
	}
	return "", nil
}

func hasPath(paths map[string]bool, dir string, strict bool) bool {
	for p := range paths {
		if (!strict || p != dir) && isWithin(p, dir) {
			return true
		}
	}
	return false
}

// nonDirAncestor returns the shallowest ancestor between Target and host that
// will block host as a non-directory (either restored/returning, or present on
// disk as a non-directory and not vacant). Caller checks parentLink first.
func (s *Stacker) nonDirAncestor(host string, isVacant func(string) bool, restored, returning map[string]bool) (string, error) {
	var dirs []string
	for dir := filepath.Dir(host); dir != s.Target && isWithin(dir, s.Target); dir = filepath.Dir(dir) {
		dirs = append([]string{dir}, dirs...)
	}
	for _, dir := range dirs {
		if restored[dir] || returning[dir] {
			return dir, nil
		}
		info, err := os.Lstat(dir)
		if err != nil {
			if isAbsent(err) {
				return "", nil
			}
			return "", fmt.Errorf("inspecting %s: %w", dir, err)
		}
		if !info.IsDir() {
			if isVacant(dir) {
				return "", nil
			}
			return dir, nil
		}
	}
	return "", nil
}

// unsafeSystemAncestor checks that every existing directory between Target and
// host is owned by Target's owner and not world-writable. Group-writable
// directories owned by Target's owner (such as Debian's root:staff /usr/local)
// are permitted. Caller checks parentLink first.
func (s *Stacker) unsafeSystemAncestor(host string) (string, error) {
	targetInfo, err := os.Stat(s.Target)
	if err != nil {
		return "", fmt.Errorf("inspecting %s: %w", s.Target, err)
	}
	tst, ok := targetInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return "", nil
	}
	var dirs []string
	for dir := filepath.Dir(host); dir != s.Target && isWithin(dir, s.Target); dir = filepath.Dir(dir) {
		dirs = append([]string{dir}, dirs...)
	}
	for _, dir := range dirs {
		info, err := os.Lstat(dir)
		if err != nil {
			if isAbsent(err) {
				return "", nil
			}
			return "", fmt.Errorf("inspecting %s: %w", dir, err)
		}
		if !info.IsDir() {
			return "", nil
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid != tst.Uid {
			return fmt.Sprintf("%s: ancestor %s is owned by uid %d, expected %d; fix its ownership before deploying", host, dir, st.Uid, tst.Uid), nil
		}
		if info.Mode().Perm()&0o002 != 0 {
			return fmt.Sprintf("%s: ancestor %s is world-writable (mode %04o); remove world-write permission before deploying", host, dir, info.Mode().Perm()), nil
		}
	}
	return "", nil
}

// srcSurvives reports whether a recorded entry's source file still survives as
// a deployable entry (matching Stale: not in a skipped cache, not absent, and
// not turned into a directory).
func (s *Stacker) srcSurvives(e Entry) bool {
	if s.inCache(e) {
		return false
	}
	info, err := os.Lstat(e.Src)
	if err != nil {
		return !isAbsent(err)
	}
	return !info.IsDir()
}

// symlinkedParent returns the first existing directory between Target and
// host that is a symlink, or "". Deploying through one would write wherever
// it points: into a dotfiles repository, or, for the system half, anywhere.
func (s *Stacker) symlinkedParent(host string) string {
	dir, _ := s.parentLink(host)
	return dir
}

// formatSymlinkGroups groups affected paths by their symlinked parent so a
// moved directory with many files prints one header and advice per directory.
func formatSymlinkGroups(hits []symlinkHit, advice string) []string {
	if len(hits) == 0 {
		return nil
	}
	byDir := map[string][]string{}
	for _, h := range hits {
		byDir[h.dir] = append(byDir[h.dir], h.host)
	}
	dirs := slices.Sorted(maps.Keys(byDir))
	out := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		hosts := byDir[dir]
		slices.Sort(hosts)
		hosts = slices.Compact(hosts)
		target, err := os.Readlink(dir)
		if err != nil {
			target = "(unreadable)"
		}
		out = append(out, fmt.Sprintf("parent %s is a symlink (to %s); %s:\n    %s", dir, target, advice, strings.Join(hosts, "\n    ")))
	}
	return out
}

func dedupeStrings(in []string) []string {
	if len(in) < 2 {
		return in
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// symlinkProblem refuses teardown of an entry whose host path lies below a
// directory that has become a symlink since activation (or cannot be looked
// up). Everything teardown would look at or change there comes through the
// link, so nothing about the entry can be trusted.
func (s *Stacker) symlinkProblem(host string) error {
	dir, err := s.parentLink(host)
	if err != nil {
		return err
	}
	if dir == "" {
		return nil
	}
	return errors.New(formatSymlinkGroups([]symlinkHit{{dir, host}}, teardownSymlinkAdvice)[0])
}

// SymlinkedParent is symlinkedParent for files arcus puts below Target
// outside a layer, such as AppImages.
func (s *Stacker) SymlinkedParent(host string) string { return s.symlinkedParent(host) }

// followSymlinks resolves symlinks along path component-by-component, even
// when a symlink's target does not exist yet (unlike filepath.EvalSymlinks).
// Raw target components are queued before resolving "..", matching kernel
// symlink resolution. Symlink loops stop after 40 expansions.
func followSymlinks(path string, readlink func(string) (string, error)) string {
	if !filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	out := "/"
	hops := 0
	for len(parts) > 0 {
		comp := parts[0]
		parts = parts[1:]
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			out = filepath.Dir(out)
			continue
		}
		next := filepath.Join(out, comp)
		if target, err := readlink(next); err == nil && hops < 40 {
			hops++
			if filepath.IsAbs(target) {
				out = "/"
				target = strings.TrimPrefix(target, "/")
			}
			parts = append(strings.Split(target, "/"), parts...)
			continue
		}
		out = next
	}
	return out
}

// hostAliases returns host plus its parent-resolved spelling (both raw and
// mapped back under s.Target when Target itself resolves through a symlink),
// so symlinked parents like ~/alias -> ~/real (even when dangling) still match
// deployments under ~/real. The final component stays unresolved.
func (s *Stacker) hostAliases(host string) []string {
	return s.hostAliasesWithCleared(host, "")
}

func (s *Stacker) hostAliasesWithCleared(host, clearedDir string) []string {
	out := []string{host}
	real := resolveHost(host, clearedDir, s.followSymlinks)
	if real != host {
		out = append(out, real)
		if norm := s.belowTarget(real); norm != host && norm != real {
			out = append(out, norm)
		}
	}
	return out
}

// belowTarget maps real, a path with its symlinks resolved, back under Target
// when Target itself resolves through a symlink.
func (s *Stacker) belowTarget(real string) string {
	if rel, err := filepath.Rel(s.followSymlinks(s.Target), real); err == nil && filepath.IsLocal(rel) {
		return filepath.Join(s.Target, rel)
	}
	return real
}

// Place returns where host is, with the symlinks above it resolved, so that it
// is still found when they are gone.
func (s *Stacker) Place(host string) string {
	return s.belowTarget(resolveHost(host, "", s.followSymlinks))
}

func (s *Stacker) keeps(dir string) bool {
	return slices.Contains(s.Keep, s.followSymlinks(dir))
}

func collidesAny(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if isWithin(x, y) || isWithin(y, x) {
				return true
			}
		}
	}
	return false
}

// TreeCollisions reports whether module's tree has any deployable file at,
// below, or above host (skipping empty directories, __pycache__, and a non-dir
// tree root itself).
func (s *Stacker) TreeCollisions(module, host string) (bool, error) {
	tree := s.tree(module)
	if tree == "" {
		return false, nil
	}
	hosts := s.hostAliases(host)
	found := false
	err := walkTree(tree, func(src string, d iofs.DirEntry, err error) error {
		if err != nil || src == tree || d.IsDir() {
			return err
		}
		p, err := s.hostPathFor(tree, src)
		if err != nil {
			return err
		}
		if collidesAny(s.hostAliases(p), hosts) {
			found = true
			return iofs.SkipAll
		}
		return nil
	})
	if err != nil && !errors.Is(err, iofs.ErrNotExist) {
		return false, fmt.Errorf("scanning %s of %q: %w", s.Subdir, module, err)
	}
	return found, nil
}

// splices follows the backups of departing layers, going up the stack, the way
// teardownEntry hands them over: the next layer that stays and deploys the
// same host takes over what the lowest departing one below it replaced.
type splices map[string]string

func (c splices) depart(e Entry) {
	if _, ok := c[e.Host]; !ok {
		c[e.Host] = e.Backup
	}
}

// stay returns the backup that e's layer holds once the ones below are gone.
func (c splices) stay(e Entry) string {
	if b, ok := c[e.Host]; ok {
		delete(c, e.Host)
		return b
	}
	return e.Backup
}

// LedgerCollisions returns the sorted names of modules whose ledgers (excluding
// HoldLedger) record any Host or Backup path at, below, or above host, once
// the layers of stack that are in off are gone.
func (s *Stacker) LedgerCollisions(host string, stack []string, off map[string]bool) ([]string, error) {
	names, err := s.ListLedgers()
	if err != nil {
		return nil, err
	}
	// Bottom to top, as backups go up. The ledgers outside the stack take none
	// over, so they go first.
	names = append(slices.DeleteFunc(names, func(n string) bool { return n == HoldLedger || slices.Contains(stack, n) }), stack...)
	hosts := s.hostAliases(host)
	carried := splices{}
	var hits []string
	for _, name := range names {
		l, err := s.LoadLedger(name)
		if err != nil {
			return nil, err
		}
		if l == nil {
			continue
		}
		if off[name] {
			for _, e := range l.Entries {
				carried.depart(e)
			}
			continue
		}
		hit := false
		for _, e := range l.Entries {
			backup := carried.stay(e)
			hit = hit || collidesAny(s.hostAliases(e.Host), hosts) || (backup != "" && collidesAny(s.hostAliases(backup), hosts))
		}
		if hit {
			hits = append(hits, name)
		}
	}
	slices.Sort(hits)
	return hits, nil
}

// InTheWay returns what is sure to keep a link to target from being made at
// host in later, once the layers of stack that go are off:
//   - the entry whose replaced file comes back there, and its module;
//   - or, as an entry with only a Host, what is at host now and stays. A module
//     with it has files in that directory, so it has to go off before the
//     directory is moved.
//
// LedgerCollisions must have ruled out the layers that stay, and Link what is
// at host once a symlink above it goes. What isn't sure shows when the link is
// made.
func (s *Stacker) InTheWay(host, target string, stack []string, later *Later) (e Entry, by string, err error) {
	ledgers, err := s.loadStack(stack)
	if err != nil {
		return Entry{}, "", err
	}
	place := later.place(host)
	if place != today(host) {
		return Entry{}, "", nil
	}

	info, err := os.Lstat(host)
	if err != nil && !isAbsent(err) {
		return Entry{}, "", err
	}
	moved := err == nil && info.Mode()&os.ModeSymlink != 0

	hosts := s.hostAliases(host)
	inside := ""
	seen := map[string]bool{}
	for i, l := range ledgers {
		if l == nil {
			continue
		}
		for _, e := range l.Entries {
			if !isWithin(e.Host, s.Target) {
				return Entry{}, "", nil // recorded under another name of $HOME
			}
			at := slices.Contains(hosts, e.Host)
			below := !at && slices.ContainsFunc(hosts, func(h string) bool { return isWithin(e.Host, h) })
			if seen[e.Host] || !at && !below {
				continue
			}
			if below && moved {
				return Entry{}, "", nil // CheckTeardown says to put the directory back
			}
			seen[e.Host] = true // the lowest layer has the file that comes back
			back := false
			if e.Backup != "" {
				if back, err = statExists(e.Backup); err != nil {
					return Entry{}, "", fmt.Errorf("inspecting backup %s: %w", e.Backup, err)
				}
			}
			switch {
			case below && back:
				return Entry{Host: host}, stack[i], nil
			case below:
				inside = stack[i]
			case back:
				if dest, err := os.Readlink(e.Backup); err == nil && dest == target {
					return Entry{}, "", nil
				}
				return e, stack[i], nil
			}
		}
	}

	if later.free(place) {
		return Entry{}, "", nil
	}
	return Entry{Host: host}, inside, nil
}

type backupRef struct {
	module  string
	path    string
	aliases []string
}

type backupInventory struct {
	kept              []backupRef
	departing         map[string]bool
	survivingHosts    map[string]bool
	reserved          map[string]bool
	departingDirs     map[string]bool
	restoredHosts     map[string]bool
	returningHosts    map[string]bool
	offHosts          map[string]bool
	offTopHosts       map[string]bool
	offGroupedBackups map[string]bool
}

func (s *Stacker) reservePath(reserved map[string]bool, path string) {
	for _, a := range s.hostAliases(path) {
		reserved[a] = true
	}
}

func (s *Stacker) reserveHost(reserved map[string]bool, host string) {
	s.reservePath(reserved, host)
	for dir := filepath.Dir(host); dir != s.Target && isWithin(dir, s.Target); dir = filepath.Dir(dir) {
		s.reservePath(reserved, dir)
	}
}

func (s *Stacker) isReserved(reserved map[string]bool, path string) bool {
	for _, a := range s.hostAliases(path) {
		if reserved[a] {
			return true
		}
	}
	return false
}

func (s *Stacker) uniqueBackupPath(base string, reserved, vacant map[string]bool, tolerateEACCES bool) (string, error) {
	for i := 0; ; i++ {
		candidate := base
		if i > 0 {
			candidate = fmt.Sprintf("%s.%d", base, i)
		}
		if s.isReserved(reserved, candidate) {
			continue
		}
		if vacant[candidate] {
			return candidate, nil
		}
		ok, err := statExists(candidate)
		if err != nil {
			if tolerateEACCES && errors.Is(err, iofs.ErrPermission) {
				return candidate, nil
			}
			return "", fmt.Errorf("checking %q: %w", candidate, err)
		}
		if !ok {
			return candidate, nil
		}
	}
}

func backupCollision(hostAliases []string, kept []backupRef) (backupRef, bool) {
	for _, b := range kept {
		if collidesAny(hostAliases, b.aliases) {
			return b, true
		}
	}
	return backupRef{}, false
}

// backupInventory loads all other ledgers on disk once (including module's own
// ledger when previewing a restacked kept module in off) and computes:
//   - kept: recorded backups that stay protected when module activates;
//   - survivingHosts: host paths still deployed by surviving layers;
//   - reserved: paths (and symlink aliases) Pass 2 must avoid when picking new
//     backup names;
//   - preview-only projections of teardown and restack state:
//   - departing: backups currently on disk that teardown restores or removes;
//   - departingDirs: directories created by deactivating layers;
//   - restoredHosts: hosts whose bottom-most departing backup will be restored;
//   - returningHosts: hosts deployed by another restacked layer still in off;
//   - offHosts / offTopHosts: hosts deployed by deactivating layers (and those
//     still topmost, with no surviving layer above them);
//   - offGroupedBackups: grouped backups (.arcus/<file>/...) owned by
//     deactivating layers.
//
// During Preview, stack layers in currentStack are projected bottom to top
// with teardownEntry's splice rule: a departing (or dropped) entry's backup
// transfers to the next surviving layer above it for the same host, and is
// only freed if no surviving layer deploys that host. Non-stack
// (orphan/interrupted) ledgers are never removed by off and always stay in
// kept.
func (s *Stacker) backupInventory(module string, currentStack []string, preview bool, off, restacked map[string]bool) (*backupInventory, error) {
	inv := &backupInventory{
		survivingHosts: map[string]bool{},
		reserved:       map[string]bool{},
	}
	names, err := s.ListLedgers()
	if err != nil {
		return nil, err
	}
	inStack := make(map[string]bool, len(currentStack))
	for _, name := range currentStack {
		inStack[name] = true
	}
	ledgers := make(map[string]*Ledger, len(names))
	for _, name := range names {
		if name == HoldLedger || (name == module && (!off[name] || !inStack[name])) {
			continue
		}
		l, err := s.LoadLedger(name)
		if err != nil {
			return nil, err
		}
		if l != nil {
			ledgers[name] = l
		}
	}

	addKept := func(owner, backup string) {
		if backup == "" {
			return
		}
		aliases := s.hostAliases(backup)
		inv.kept = append(inv.kept, backupRef{module: owner, path: backup, aliases: aliases})
		for _, a := range aliases {
			inv.reserved[a] = true
		}
	}

	if !preview {
		for _, name := range names {
			l := ledgers[name]
			if l == nil {
				continue
			}
			for _, e := range l.Entries {
				if ok, err := statExists(e.Src); ok || err != nil {
					inv.survivingHosts[e.Host] = true
				}
				s.reserveHost(inv.reserved, e.Host)
				addKept(name, e.Backup)
			}
		}
		return inv, nil
	}

	inv.departing = map[string]bool{}
	inv.departingDirs = map[string]bool{}
	inv.restoredHosts = map[string]bool{}
	inv.returningHosts = map[string]bool{}
	inv.offHosts = map[string]bool{}
	inv.offTopHosts = map[string]bool{}
	inv.offGroupedBackups = map[string]bool{}

	for _, name := range names {
		if inStack[name] {
			continue
		}
		l := ledgers[name]
		if l == nil {
			continue
		}
		for _, e := range l.Entries {
			inv.survivingHosts[e.Host] = true
			s.reserveHost(inv.reserved, e.Host)
			addKept(name, e.Backup)
		}
	}

	carried := splices{}
	for _, name := range currentStack {
		l := ledgers[name]
		if l == nil {
			continue
		}
		deactivating := off[name] || restacked[name]
		returning := off[name] && restacked[name] && name != module
		if deactivating {
			for _, d := range l.CreatedDirs {
				inv.departingDirs[d] = !s.keeps(d)
			}
			for _, e := range l.Entries {
				inv.offHosts[e.Host] = true
				inv.offTopHosts[e.Host] = true
				if e.Backup != "" {
					if _, grouped, ok := parseBackupPath(e.Host, e.Backup); ok && grouped {
						inv.offGroupedBackups[e.Backup] = true
					}
				}
			}
		} else {
			for _, e := range l.Entries {
				delete(inv.offTopHosts, e.Host)
			}
		}
		if off[name] {
			for _, e := range l.Entries {
				if returning && s.srcSurvives(e) {
					inv.returningHosts[e.Host] = true
				}
				carried.depart(e)
			}
			continue
		}
		for _, e := range l.Entries {
			if restacked[name] && !s.srcSurvives(e) {
				carried.depart(e)
				continue
			}
			inv.survivingHosts[e.Host] = true
			s.reserveHost(inv.reserved, e.Host)
			addKept(name, carried.stay(e))
		}
	}
	for h, b := range carried {
		if b != "" {
			inv.restoredHosts[h] = true
		}
	}

	slices.SortFunc(inv.kept, func(a, b backupRef) int {
		if c := cmp.Compare(a.module, b.module); c != 0 {
			return c
		}
		return cmp.Compare(a.path, b.path)
	})

	keptPaths := make(map[string]bool, len(inv.kept))
	for _, b := range inv.kept {
		keptPaths[b.path] = true
	}
	for _, name := range currentStack {
		l := ledgers[name]
		if l == nil {
			continue
		}
		for _, e := range l.Entries {
			if e.Backup != "" && !keptPaths[e.Backup] {
				inv.departing[e.Backup] = true
			}
		}
	}
	return inv, nil
}

func (s *Stacker) planActivation(module string, below []*Ledger, currentStack []string, checkAccess bool, freed, off, restacked map[string]bool) ([]Entry, error) {
	if s.tree(module) == "" {
		return nil, fmt.Errorf("module %q does not exist", module)
	}
	tree, ok, err := s.statTree(module)
	if err != nil || !ok {
		return nil, err
	}

	inv, err := s.backupInventory(module, currentStack, !checkAccess, off, restacked)
	if err != nil {
		return nil, err
	}

	// Non-root previews of the system half cannot inspect root-only
	// directories such as /etc/sudoers.d; root checks strictly in exec-system.
	unprivSystemPreview := !checkAccess && s.Copy && os.Geteuid() != 0
	isVacant := func(p string) bool {
		return (freed[p] && !inv.survivingHosts[p] && !inv.restoredHosts[p]) || inv.departing[p]
	}

	var dirWillClear func(string) (bool, error)
	dirWillClear = func(dir string) (bool, error) {
		if hasPath(inv.survivingHosts, dir, false) || hasPath(inv.returningHosts, dir, false) || hasPath(inv.restoredHosts, dir, false) {
			return false, nil
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			if isAbsent(err) || (unprivSystemPreview && errors.Is(err, iofs.ErrPermission)) {
				return true, nil
			}
			return false, fmt.Errorf("inspecting %s: %w", dir, err)
		}
		for _, de := range entries {
			child := filepath.Join(dir, de.Name())
			if de.IsDir() {
				if de.Name() != BackupDir && filepath.Base(dir) != BackupDir && !inv.departingDirs[child] {
					return false, nil
				}
				ok, err := dirWillClear(child)
				if err != nil || !ok {
					return false, err
				}
				continue
			}
			if !isVacant(child) {
				return false, nil
			}
		}
		return true, nil
	}

	type candidate struct {
		entry      Entry
		needBackup bool
	}
	var candidates []candidate
	var symlinkHits []symlinkHit
	var lookupErrs []string
	var problems []string
	reserved := inv.reserved

	err = walkTree(tree, func(src string, d iofs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if src == tree || d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(tree, src)
		if err != nil {
			return err
		}
		if hasBackupDirComponent(rel) {
			problems = append(problems, fmt.Sprintf("%s: path uses reserved directory %q; rename it", src, BackupDir))
			return nil
		}
		host, err := s.hostPathFor(tree, src)
		if err != nil {
			return err
		}

		parentDir, perr := s.parentLink(host)
		clearedDir := ""
		if !checkAccess && parentDir != "" {
			if isVacant(parentDir) && !inv.returningHosts[parentDir] {
				clearedDir = parentDir
			} else if hasPath(inv.offHosts, parentDir, true) {
				return nil
			} else if !inv.survivingHosts[parentDir] && (inv.restoredHosts[parentDir] || inv.returningHosts[parentDir]) {
				problems = append(problems, fmt.Sprintf("cannot place %q: ancestor %q is not a directory", host, parentDir))
				return nil
			}
		}
		if s.ownDataWithCleared(host, clearedDir, true) {
			problems = append(problems, fmt.Sprintf("%s: refusing to layer over arcus's own data", host))
			return nil
		}
		if !s.allowed(host) {
			problems = append(problems, fmt.Sprintf("%s: outside the allowed directories (%s)", host, strings.Join(s.Allowed, ", ")))
			return nil
		}
		if hit, ok := backupCollision(s.hostAliasesWithCleared(host, clearedDir), inv.kept); ok {
			problems = append(problems, fmt.Sprintf("%s: collides with backup %s kept by %s", host, hit.path, hit.module))
			return nil
		}
		if parentDir != "" {
			if clearedDir == "" {
				symlinkHits = append(symlinkHits, symlinkHit{parentDir, host})
				return nil
			}
		} else if perr != nil && !(unprivSystemPreview && errors.Is(perr, iofs.ErrPermission)) {
			lookupErrs = append(lookupErrs, perr.Error())
			return nil
		}
		if checkAccess {
			if err := VerifyWritePrivilege(host); err != nil {
				problems = append(problems, err.Error())
				return nil
			}
		} else if parentDir == "" {
			if anc, aerr := s.nonDirAncestor(host, isVacant, inv.restoredHosts, inv.returningHosts); anc != "" {
				problems = append(problems, fmt.Sprintf("cannot place %q: ancestor %q is not a directory", host, anc))
				return nil
			} else if aerr != nil && !(unprivSystemPreview && errors.Is(aerr, iofs.ErrPermission)) {
				lookupErrs = append(lookupErrs, aerr.Error())
				return nil
			}
		}

		if s.Copy && parentDir == "" {
			if msg, uerr := s.unsafeSystemAncestor(host); msg != "" {
				problems = append(problems, msg)
				return nil
			} else if uerr != nil && !(unprivSystemPreview && errors.Is(uerr, iofs.ErrPermission)) {
				lookupErrs = append(lookupErrs, uerr.Error())
				return nil
			}
		}

		e := Entry{Host: host, Src: src, Kind: KindLink}
		if s.copyHost(host) {
			if !d.Type().IsRegular() {
				problems = append(problems, fmt.Sprintf("%s: not a regular file (files at this path are copied, never linked)", src))
				return nil
			}
			data, srcMode, err := s.readSource(tree, rel)
			if err != nil {
				return err
			}
			e.Kind, e.SHA256, e.Mode = KindCopy, hashBytes(data), copyMode(srcMode)
			e.UID, e.GID = os.Geteuid(), os.Getegid()
		}

		needBackup := false
		if clearedDir == "" {
			if info, lerr := os.Lstat(host); lerr == nil && !isVacant(host) {
				if info.IsDir() {
					cleared := !checkAccess && inv.offTopHosts[host] // Deactivate owns foreign-directory replacement (and -f).
					if !cleared && !checkAccess && inv.departingDirs[host] {
						var derr error
						if cleared, derr = dirWillClear(host); derr != nil {
							lookupErrs = append(lookupErrs, derr.Error())
							return nil
						}
					}
					if !cleared {
						problems = append(problems, fmt.Sprintf("%s: module provides a file but the host has a directory", host))
						return nil
					}
				} else {
					needBackup = true
				}
			} else if lerr != nil && !isAbsent(lerr) && !(unprivSystemPreview && errors.Is(lerr, iofs.ErrPermission)) {
				lookupErrs = append(lookupErrs, fmt.Sprintf("inspecting %s: %v", host, lerr))
				return nil
			}
		}
		if needBackup {
			if s.OwnData(backupRoot(host)) {
				problems = append(problems, fmt.Sprintf("%s: refusing to place backups inside arcus's own data", backupRoot(host)))
				return nil
			}
			if dir, berr := s.checkBackupDirs(host, checkAccess && s.Copy); dir != "" {
				if !checkAccess && hasPath(inv.offGroupedBackups, dir, true) {
					return nil
				}
				symlinkHits = append(symlinkHits, symlinkHit{dir, backupBucket(host)})
				return nil
			} else if berr != nil && !(unprivSystemPreview && errors.Is(berr, iofs.ErrPermission)) {
				problems = append(problems, berr.Error())
				return nil
			}
			if checkAccess {
				if err := VerifyWritePrivilege(backupPath(host, "orig")); err != nil {
					problems = append(problems, err.Error())
					return nil
				}
			}
		}

		// Reserve this host path and every ancestor below Target so no backup
		// picked in pass 2 can occupy a path this activation deploys at or under.
		s.reserveHost(reserved, host)
		candidates = append(candidates, candidate{entry: e, needBackup: needBackup})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("scanning %s of %q: %w", s.Subdir, module, err)
	}
	if len(symlinkHits) > 0 || len(lookupErrs) > 0 || len(problems) > 0 {
		all := slices.Concat(formatSymlinkGroups(symlinkHits, activateSymlinkAdvice), dedupeStrings(lookupErrs), problems)
		return nil, fmt.Errorf("pre-flight failed for %q, none of its %s files were deployed:\n  %s", module, s.Subdir, strings.Join(all, "\n  "))
	}

	// Pass 2: assign backup names avoiding planned hosts/ancestors, surviving
	// ledgers' hosts and backups (including symlink aliases), and backups
	// chosen earlier in this pass.
	var vacant map[string]bool
	if !checkAccess {
		vacant = inv.departing
	}
	plan := make([]Entry, len(candidates))
	for i, c := range candidates {
		e := c.entry
		if c.needBackup {
			backup, err := s.uniqueBackupPath(backupPath(e.Host, ownerTag(e.Host, below)), reserved, vacant, unprivSystemPreview)
			if err != nil {
				return nil, err
			}
			e.Backup = backup
			s.reservePath(reserved, backup)
		}
		plan[i] = e
	}
	return plan, nil
}

// ownerTag names a backup after the layer whose file it holds: the topmost
// active module already deploying host, or "orig" for the host's own file.
func ownerTag(host string, below []*Ledger) string {
	for i := len(below) - 1; i >= 0; i-- {
		if below[i] != nil && below[i].find(host) >= 0 {
			return below[i].Module
		}
	}
	return "orig"
}

// step is one planned teardown action for an entry.
type step struct {
	idx      int     // index into the ledger's entries
	next     *Ledger // lowest module above that deploys the same host path, or nil
	nextIdx  int
	loc      string // where this entry's deployment currently lives ("" = nowhere)
	remove   bool   // loc holds our deployment and must be removed
	foreign  bool   // loc holds something we did not put there
	cache    bool   // loc holds a home-half bytecode cache Python rewrote; teardown removes it
	finished bool   // a previous interrupted run already completed this step
}

// nextAbove returns the lowest layer of above that deploys host, with the index
// of its entry, or nil if none does.
func nextAbove(above []*Ledger, host string) (*Ledger, int) {
	for _, l := range above {
		if l == nil {
			continue
		}
		if i := l.find(host); i >= 0 {
			return l, i
		}
	}
	return nil, 0
}

// planStep classifies one entry. It is written so that re-running teardown
// after a crash at any point converges instead of misreporting state. Only
// ErrNotExist and ENOTDIR count as absent; any other lookup or read error is
// returned so teardown stops and keeps the entry.
func (s *Stacker) planStep(l *Ledger, idx int, above []*Ledger) (step, error) {
	return s.planStepIn(nil, l, idx, above)
}

// planStepIn is planStep once the layers that left describes are gone.
func (s *Stacker) planStepIn(left leftovers, l *Ledger, idx int, above []*Ledger) (step, error) {
	e := l.Entries[idx]
	st := step{idx: idx}
	st.next, st.nextIdx = nextAbove(above, e.Host)
	if st.next == nil {
		st.loc = e.Host
		if loc, ok := left[e.Host]; ok {
			st.loc = loc
		}
	} else {
		st.loc = st.next.Entries[st.nextIdx].Backup
	}
	if e.Backup != "" && st.loc == e.Backup {
		st.finished = true // already spliced out
		return st, nil
	}

	if st.loc == "" {
		return st, nil
	}
	locExists, err := statExists(st.loc)
	if err != nil {
		return st, fmt.Errorf("inspecting %s: %w", st.loc, err)
	}
	if !locExists {
		// Nothing deployed here any more.
		return st, nil
	}

	owned, err := owns(e, st.loc)
	if err != nil {
		return st, fmt.Errorf("inspecting %s: %w", st.loc, err)
	}
	if owned {
		// A copy whose recorded backup never got created is
		// indistinguishable from an untouched original with identical
		// content; leave it rather than risk deleting the original.
		if st.next == nil && e.Kind == KindCopy && e.Backup != "" {
			backupExists, err := statExists(e.Backup)
			if err != nil {
				return st, fmt.Errorf("inspecting backup %s: %w", e.Backup, err)
			}
			if !backupExists {
				return st, nil
			}
		}
		st.remove = true
		return st, nil
	}

	if st.next == nil && e.Backup != "" {
		backupExists, err := statExists(e.Backup)
		if err != nil {
			return st, fmt.Errorf("inspecting backup %s: %w", e.Backup, err)
		}
		if !backupExists {
			st.finished = true // original already restored by an interrupted run
			return st, nil
		}
	}

	if st.next == nil && cacheEntry(e) && isWithin(st.loc, s.Target) {
		dir, err := s.parentLink(st.loc)
		if err != nil {
			return st, err
		}
		if dir == "" {
			pyc, err := isPyc(st.loc)
			if err != nil {
				return st, fmt.Errorf("inspecting %s: %w", st.loc, err)
			}
			if pyc {
				// Ledgers written before 0.8.2 hold cache links, and Python replaces a
				// cache by renaming a new file over it. This comes after finished, so
				// an original a re-run already put back is kept.
				st.cache = true
				return st, nil
			}
		}
	}

	st.foreign = true
	return st, nil
}

// leftovers says what the layers taken off so far leave at their host paths:
// where that is now, or "" for nothing. A path that isn't in it keeps what it
// has.
type leftovers map[string]string

// link returns the path above host that turns into a symlink, if one does, and
// whether any path above host changes at all. The topmost one that changes
// decides.
func (left leftovers) link(host string) (link string, changes bool) {
	for dir := filepath.Dir(host); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if loc, ok := left[dir]; ok {
			link, changes = "", true
			if info, err := os.Lstat(loc); err == nil && info.Mode()&os.ModeSymlink != 0 {
				link = dir
			}
		}
	}
	return link, changes
}

// CheckTeardown reports what stops Deactivate from taking the layers in off out
// of activeStack, one after the other, before the first of them goes. It names
// the changed files of all of them, but stops at a layer that -f can't take off
// either, since the next ones are judged by what it would leave.
func (s *Stacker) CheckTeardown(off, activeStack []string, force bool) error {
	return s.checkTeardowns(off, activeStack, force, false)
}

// PreviewTeardown is CheckTeardown for a plan. Of the system half, a user who
// isn't root sees only what they can read; root checks the rest.
func (s *Stacker) PreviewTeardown(off, activeStack []string, force bool) error {
	return s.checkTeardowns(off, activeStack, force, s.Copy && os.Geteuid() != 0)
}

func (s *Stacker) checkTeardowns(off, activeStack []string, force, unpriv bool) error {
	// Read afresh, as what goes is taken out of these below.
	stack := make([]*Ledger, len(activeStack))
	for i, name := range activeStack {
		var err error
		if stack[i], err = s.readLedger(name); err != nil {
			return err
		}
	}
	left := leftovers{}
	var errs []error
	for _, name := range off {
		pos := slices.Index(activeStack, name)
		if pos < 0 {
			return fmt.Errorf("module %q is not in the active stack", name)
		}
		l, above := stack[pos], stack[pos+1:]
		err := s.checkTeardown(name, l, above, left, force, unpriv)
		errs = append(errs, err)
		if err != nil && !errors.Is(err, ErrForeign) {
			break
		}
		for _, e := range l.Entries {
			if next, i := nextAbove(above, e.Host); next != nil {
				next.Entries[i].Backup = e.Backup // as teardownEntry splices it
			}
		}
		stack[pos] = nil
	}
	return errors.Join(errs...)
}

// checkTeardown refuses to take module's ledger l off if a path or backup dir
// lies below a symlinked parent, is obstructed, or cannot be looked up (none of
// which is overridden by -f), or if unforced and foreign. It changes nothing on
// disk. left describes the layers that go first; module's own leftovers are
// added. With unpriv, what only root can look up or write to is passed over.
func (s *Stacker) checkTeardown(module string, l *Ledger, above []*Ledger, left leftovers, force, unpriv bool) error {
	if l == nil {
		return fmt.Errorf("module %q is on but has no ledger; run 'arcus doctor'", module)
	}
	var symlinkHits []symlinkHit
	var lookupErrs, foreign []string
	problem := func(err error) {
		if !unpriv || !errors.Is(err, iofs.ErrPermission) {
			lookupErrs = append(lookupErrs, err.Error())
		}
	}
	checkOwner := s.Copy && !unpriv
	for i, e := range l.Entries {
		if dir, changes := left.link(e.Host); dir != "" {
			symlinkHits = append(symlinkHits, symlinkHit{dir, e.Host})
			continue
		} else if changes {
			continue // the directory e.Host was in is gone
		}
		if dir, affected, perr := s.checkEntryPaths(e, above, checkOwner); dir != "" {
			symlinkHits = append(symlinkHits, symlinkHit{dir, affected})
			continue
		} else if perr != nil {
			problem(perr)
			continue
		}
		st, perr := s.planStepIn(left, l, i, above)
		if perr != nil {
			problem(perr)
			continue
		}
		if st.finished {
			continue
		}
		if !unpriv && (st.remove || st.cache || (st.foreign && force)) {
			if werr := verifyRenameDir(st.loc); werr != nil {
				problem(werr)
				continue
			}
		}
		if st.next == nil && (st.remove || st.cache || st.foreign) {
			left[e.Host] = ""
		}
		if st.next == nil && e.Backup != "" {
			backupExists, berr := statExists(e.Backup)
			if berr != nil {
				problem(fmt.Errorf("inspecting backup %s: %w", e.Backup, berr))
				continue
			}
			if backupExists {
				left[e.Host] = e.Backup
			}
			if backupExists && !unpriv && !(st.foreign && !force) {
				if werr := verifyRenameDir(e.Backup); werr != nil {
					problem(werr)
					continue
				}
				if werr := verifyRenameDir(e.Host); werr != nil {
					problem(werr)
					continue
				}
			}
		}
		if st.foreign {
			if force {
				if s.Copy {
					if msg, uerr := s.unsafeSystemAncestor(e.Host); msg != "" {
						lookupErrs = append(lookupErrs, msg)
						continue
					} else if uerr != nil {
						problem(uerr)
						continue
					}
				}
				if s.OwnData(backupRoot(e.Host)) {
					lookupErrs = append(lookupErrs, fmt.Sprintf("%s: refusing to place backups inside arcus's own data", backupRoot(e.Host)))
					continue
				}
				if dir, berr := s.checkBackupDirs(e.Host, checkOwner); dir != "" {
					symlinkHits = append(symlinkHits, symlinkHit{dir, backupBucket(e.Host)})
					continue
				} else if berr != nil {
					problem(berr)
					continue
				}
				if !unpriv {
					if werr := verifyExistingDirForRename(backupPath(e.Host, ForeignTag)); werr != nil {
						problem(werr)
						continue
					}
				}
			}
			foreign = append(foreign, st.loc)
		}
	}
	if len(symlinkHits) > 0 || len(lookupErrs) > 0 {
		all := append(formatSymlinkGroups(symlinkHits, teardownSymlinkAdvice), dedupeStrings(lookupErrs)...)
		return fmt.Errorf("cannot turn off %q, nothing was changed in its %s files:\n  %s", module, s.Subdir, strings.Join(all, "\n  "))
	}
	if len(foreign) > 0 && !force {
		return fmt.Errorf("%w: these paths changed since %q was turned on (use -f with 'off', 'apply' or 'rollback' to move them aside):\n  %s",
			ErrForeign, module, strings.Join(foreign, "\n  "))
	}
	return nil
}

// Deactivate removes module's layer. activeStack is the full current stack
// (containing module). In force mode, files that were modified after
// activation are moved aside to <dir>/.arcus/<name>/foreign[.N] instead of
// blocking; arcus never deletes data it did not create, except a home-half
// bytecode cache Python rewrote over one arcus deployed.
func (s *Stacker) Deactivate(ctx context.Context, module string, activeStack []string, force bool) error {
	pos := slices.Index(activeStack, module)
	if pos < 0 {
		return fmt.Errorf("module %q is not in the active stack", module)
	}

	stack, err := s.loadStack(activeStack)
	if err != nil {
		return err
	}
	l, above := stack[pos], stack[pos+1:]
	if err := s.checkTeardown(module, l, above, leftovers{}, force, false); err != nil {
		return err
	}

	l.Status = StatusDeactivating
	if err := s.saveLedger(l); err != nil {
		return err
	}

	for i := len(l.Entries) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("deactivation of %q interrupted, re-run it or 'arcus doctor --fix' to finish: %w", module, err)
		}
		host := l.Entries[i].Host
		s.crashPoint()
		if err := s.teardownEntry(l, i, above, force); err != nil {
			return err
		}
		s.pruneBackupDirs(host)
		s.crashPoint()
		l.Entries = l.Entries[:i]
		if err := s.saveLedger(l); err != nil {
			return err
		}
	}

	if err := s.dropCreatedDirs(l, stack); err != nil {
		return err
	}
	s.crashPoint()
	return s.removeLedger(module)
}

func (s *Stacker) teardownEntry(l *Ledger, idx int, above []*Ledger, force bool) error {
	e := l.Entries[idx]
	if dir, affected, err := s.checkEntryPaths(e, above, s.Copy); dir != "" {
		return errors.New(formatSymlinkGroups([]symlinkHit{{dir, affected}}, teardownSymlinkAdvice)[0])
	} else if err != nil {
		return err
	}
	st, err := s.planStep(l, idx, above)
	if err != nil {
		return err
	}
	if st.finished {
		return nil
	}
	if st.foreign && !force {
		return fmt.Errorf("%w: %s changed during teardown", ErrForeign, st.loc)
	}

	switch {
	case st.remove || st.cache:
		if err := removeDurable(st.loc); err != nil {
			return fmt.Errorf("removing %q: %w", st.loc, err)
		}
		s.crashPoint()
	case st.foreign:
		if err := s.ensureBackupDir(e.Host); err != nil {
			return fmt.Errorf("preparing backup directory for %q: %w", e.Host, err)
		}
		aside, err := uniquePath(backupPath(e.Host, ForeignTag), nil)
		if err != nil {
			return fmt.Errorf("choosing aside path for %q: %w", st.loc, err)
		}
		if err := renameDurable(st.loc, aside); err != nil {
			return fmt.Errorf("moving modified %q aside: %w", st.loc, err)
		}
		s.Warn("%s was modified after activation; preserved as %s", st.loc, aside)
		s.crashPoint()
	}

	if st.next != nil {
		// Splice: the layer above now displaces whatever we displaced.
		st.next.Entries[st.nextIdx].Backup = e.Backup
		return s.saveLedger(st.next)
	}

	if e.Backup != "" {
		backupExists, err := statExists(e.Backup)
		if err != nil {
			return fmt.Errorf("checking backup %q: %w", e.Backup, err)
		}
		if backupExists {
			hostExists, err := statExists(e.Host)
			if err != nil {
				return fmt.Errorf("checking %q: %w", e.Host, err)
			}
			if hostExists {
				return fmt.Errorf("cannot restore %q: %q is occupied", e.Backup, e.Host)
			}
			if err := renameDurable(e.Backup, e.Host); err != nil {
				return fmt.Errorf("restoring %q to %q: %w", e.Backup, e.Host, err)
			}
		}
	}
	return nil
}

// HoldLedger is the ledger that keeps the directories of the layers a
// restack turns off until the layers are on again. Module names start with a
// letter or digit, so no module can have it. Doctor releases a hold that an
// interrupted restack left.
const HoldLedger = "_restack"

// Hold makes the deactivations that follow keep the directories their layers
// created, for Release to sort out once the layers are on again. A restack
// would otherwise replace every directory its layers created with a new one,
// and programs watching the old one (a shell's plugin folder, an app's
// preset folder) lose track of it or crash. A hold an interrupted restack
// left must be released by doctor first.
func (s *Stacker) Hold() error {
	if err := s.CheckHold(); err != nil {
		return err
	}
	if err := s.saveLedger(&Ledger{Module: HoldLedger, Status: StatusActive}); err != nil {
		return err
	}
	s.holding = true
	return nil
}

// HoldPath is the hold ledger's file, for a message that tells the user how
// to give a hold up by hand.
func (s *Stacker) HoldPath() string { return s.ledgerPath(HoldLedger) }

// CheckHold reports a hold an interrupted restack left. Turning layers on or
// off before doctor releases it would lose track of the held directories.
func (s *Stacker) CheckHold() error {
	l, err := s.LoadLedger(HoldLedger)
	if err != nil {
		return fmt.Errorf("%w; run 'arcus doctor --fix'", err)
	}
	if l != nil {
		return fmt.Errorf("a restack of the %s files was interrupted; run 'arcus doctor --fix' first", s.Subdir)
	}
	return nil
}

// Release ends a hold. Each held directory that still holds files passes to
// a ledger with files or directories in it, whether that layer is on or was
// interrupted, and the empty ones are removed, as the deactivations would
// have done. If a directory can be neither handed over nor removed, the hold
// stays for the next 'arcus doctor --fix'.
func (s *Stacker) Release() error {
	s.holding = false
	hold, err := s.LoadLedger(HoldLedger)
	if err != nil || hold == nil {
		return err
	}
	names, err := s.ListLedgers()
	if err != nil {
		return err
	}
	others, err := s.loadStack(slices.DeleteFunc(names, func(n string) bool { return n == HoldLedger }))
	if err != nil {
		return err
	}
	if err := s.removeCreatedDirs(hold, others); err != nil {
		return err
	}
	s.crashPoint()
	return s.removeLedger(HoldLedger)
}

// dropCreatedDirs gives up the directories a layer being turned off created:
// to the hold during a restack, otherwise by removing them.
func (s *Stacker) dropCreatedDirs(l *Ledger, stack []*Ledger) error {
	if !s.holding {
		if err := s.removeCreatedDirs(l, stack); err != nil {
			s.Warn("%v", err)
		}
		return nil
	}
	hold, err := s.LoadLedger(HoldLedger)
	if err != nil {
		return err
	}
	if hold == nil {
		return fmt.Errorf("the %s ledger is gone during a restack", HoldLedger)
	}
	for _, dir := range l.CreatedDirs {
		if !slices.Contains(hold.CreatedDirs, dir) {
			hold.CreatedDirs = append(hold.CreatedDirs, dir)
		}
	}
	return s.saveLedger(hold)
}

// yieldHeldDirs removes the empty held directories where the module now
// deploys a file, so a module that turned a directory into a file restacks
// as it would without the hold. It runs before Activate's pre-flight, which
// is safe only because it removes nothing but empty directories (rmdir) and
// never below a symlinked parent.
func (s *Stacker) yieldHeldDirs(module string) error {
	if !s.holding {
		return nil
	}
	hold, err := s.LoadLedger(HoldLedger)
	if err != nil || hold == nil || len(hold.CreatedDirs) == 0 {
		return err
	}
	tree := s.tree(module)
	if tree == "" {
		return nil
	}
	treeExists, err := statExists(tree)
	if err != nil || !treeExists {
		return err
	}
	var yielded []string
	err = walkTree(tree, func(src string, d iofs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		host, err := s.hostPathFor(tree, src)
		if err != nil {
			return err
		}
		dirs := slices.DeleteFunc(slices.Clone(hold.CreatedDirs), func(dir string) bool { return !isWithin(dir, host) })
		slices.SortFunc(dirs, func(a, b string) int { return len(b) - len(a) })
		for _, dir := range dirs {
			if link, perr := s.parentLink(dir); link == "" && perr == nil && syscall.Rmdir(dir) == nil {
				yielded = append(yielded, dir)
			}
		}
		return nil
	})
	if err != nil || len(yielded) == 0 {
		return err
	}
	hold.CreatedDirs = slices.DeleteFunc(hold.CreatedDirs, func(dir string) bool { return slices.Contains(yielded, dir) })
	return s.saveLedger(hold)
}

// removeCreatedDirs deletes directories this layer created, deepest first,
// if they are empty. It removes only directories (rmdir), so a file or a
// symlink that took a directory's place stays, and nothing below a symlinked
// parent. A directory still holding other layers' files or directories is
// handed to each of their ledgers, so it is cleaned up when the last of them
// goes; handing it to one alone would lose it if that one were rolled back.
// One in Keep counts as not empty, and passes to Kept if no ledger takes it.
// The error lists the hand-overs that failed to save and the empty
// directories no ledger took that could not be removed; any other non-empty
// directory no ledger took (other programs' files) is left, as before.
func (s *Stacker) removeCreatedDirs(l *Ledger, stack []*Ledger) error {
	dirs := slices.Clone(l.CreatedDirs)
	slices.SortFunc(dirs, func(a, b string) int { return len(b) - len(a) })

	var errs []error
	for _, dir := range dirs {
		if link, perr := s.parentLink(dir); link != "" {
			continue
		} else if perr != nil {
			errs = append(errs, perr)
			continue
		}
		err, keep := error(syscall.ENOTEMPTY), s.keeps(dir)
		if !keep {
			err = syscall.Rmdir(dir)
		}
		if err == nil || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		taken := false
		for _, other := range stack {
			if other == nil || other == l {
				continue
			}
			if slices.Contains(other.CreatedDirs, dir) {
				taken = true
				continue
			}
			if !slices.ContainsFunc(other.Entries, func(e Entry) bool { return isWithin(e.Host, dir) }) &&
				!slices.ContainsFunc(other.CreatedDirs, func(d string) bool { return isWithin(d, dir) }) {
				continue
			}
			other.CreatedDirs = append(other.CreatedDirs, dir)
			if serr := s.saveLedger(other); serr != nil {
				errs = append(errs, fmt.Errorf("could not transfer ownership of %s: %w", dir, serr))
				continue
			}
			taken = true
		}
		if keep && !taken {
			if kerr := s.Kept(dir); kerr != nil {
				errs = append(errs, fmt.Errorf("could not record %s: %w", dir, kerr))
			}
		}
		if taken || errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
			continue
		}
		if entries, rerr := os.ReadDir(dir); rerr == nil && len(entries) > 0 {
			s.Warn("leaving %s: %v", dir, err)
			continue
		}
		errs = append(errs, fmt.Errorf("removing %s: %w", dir, err))
	}
	return errors.Join(errs...)
}

// RemoveDirs removes dirs, given as Place returns them, the way a layer of
// activeStack that goes removes those it created. One that holds files of a
// layer goes with that layer.
func (s *Stacker) RemoveDirs(dirs, activeStack []string) error {
	stack, err := s.loadStack(activeStack)
	if err != nil {
		return err
	}
	return s.removeCreatedDirs(&Ledger{CreatedDirs: dirs}, stack)
}

// Rollback undoes a module's layer as if it were the top of the stack. It is
// used for failed or interrupted activations and orphaned ledgers. It never
// touches foreign files; those are reported and left in place.
func (s *Stacker) Rollback(module string) error {
	l, err := s.LoadLedger(module)
	if err != nil || l == nil {
		return err
	}

	var symlinkHits []symlinkHit
	var problems []string
	for i := len(l.Entries) - 1; i >= 0; i-- {
		e := l.Entries[i]
		// Before planStep, whose view through a symlink or obstructed .arcus can't be trusted.
		if dir, affected, perr := s.checkEntryPaths(e, nil, s.Copy); dir != "" {
			symlinkHits = append(symlinkHits, symlinkHit{dir, affected})
			continue
		} else if perr != nil {
			problems = append(problems, perr.Error())
			continue
		}
		st, err := s.planStep(l, i, nil)
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		if st.foreign {
			problems = append(problems, fmt.Sprintf("%s was modified; left in place", st.loc))
			continue
		}
		if !st.finished && e.Backup != "" {
			backupExists, berr := statExists(e.Backup)
			if berr != nil {
				problems = append(problems, fmt.Sprintf("inspecting backup %s: %v", e.Backup, berr))
				continue
			}
			if backupExists {
				if werr := verifyRenameDir(e.Backup); werr != nil {
					problems = append(problems, werr.Error())
					continue
				}
			}
		}
		if err := s.teardownEntry(l, i, nil, false); err != nil {
			problems = append(problems, err.Error())
			continue
		}
		s.pruneBackupDirs(e.Host)
		l.Entries = append(l.Entries[:i], l.Entries[i+1:]...)
		if err := s.saveLedger(l); err != nil {
			return err
		}
	}
	if len(symlinkHits) > 0 || len(problems) > 0 {
		all := append(formatSymlinkGroups(symlinkHits, teardownSymlinkAdvice), dedupeStrings(problems)...)
		return errors.New(strings.Join(all, "\n  "))
	}

	if err := s.removeCreatedDirs(l, nil); err != nil {
		s.Warn("%v", err)
	}
	return s.removeLedger(module)
}

// verifyRenameDir checks that path's parent directory allows modifying entries
// and can be opened for fsync (as renameDurable requires).
func verifyRenameDir(path string) error {
	if err := VerifyWritePrivilege(path); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("opening %q for fsync: %w", dir, err)
	}
	return d.Close()
}

// verifyExistingDirForRename checks write+exec and fsync readability on the
// nearest existing ancestor directory of path (used when intermediate backup
// directories may not exist yet).
func verifyExistingDirForRename(path string) error {
	if err := VerifyWritePrivilege(path); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	for {
		info, err := os.Stat(dir)
		if err == nil {
			if !info.IsDir() {
				return fmt.Errorf("cannot place %q: ancestor %q is not a directory", path, dir)
			}
			d, oerr := os.Open(dir)
			if oerr != nil {
				return fmt.Errorf("opening %q for fsync: %w", dir, oerr)
			}
			return d.Close()
		}
		if !errors.Is(err, iofs.ErrNotExist) {
			return fmt.Errorf("inspecting %q: %w", dir, err)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return err
		}
		dir = parent
	}
}

// CheckRenameLedgers verifies that renaming oldName to newName in this half
// will not leave behind an orphan/interrupted ledger, collide with a ledger
// already at newName, or miss an orphan/interrupted ledger referencing backups
// of oldName. It is for a rename that hasn't begun.
func (s *Stacker) CheckRenameLedgers(oldName, newName string, activeStack []string) error {
	if err := s.CheckHold(); err != nil {
		return err
	}
	oldL, err := s.LoadLedger(oldName)
	if err != nil {
		return err
	}
	newL, err := s.LoadLedger(newName)
	if err != nil {
		return err
	}
	pos := slices.Index(activeStack, oldName)
	newPos := slices.Index(activeStack, newName)

	switch {
	case oldL != nil && pos < 0:
		return fmt.Errorf("%s has an orphaned %s ledger (status %q); run 'arcus doctor --fix' first", oldName, s.Subdir, oldL.Status)
	case oldL != nil && oldL.Status != StatusActive:
		return fmt.Errorf("the %s layer of %s was interrupted (%s); run 'arcus doctor --fix' first", s.Subdir, oldName, oldL.Status)
	case oldL == nil && pos >= 0:
		return fmt.Errorf("%s is in the %s stack without a ledger; run 'arcus doctor --fix' first", oldName, s.Subdir)
	}

	switch {
	case newL != nil && newPos < 0:
		return fmt.Errorf("%s already has an orphaned %s ledger (status %q); run 'arcus doctor --fix' first", newName, s.Subdir, newL.Status)
	case newL != nil && newL.Status != StatusActive:
		return fmt.Errorf("the %s layer of %s was interrupted (%s); run 'arcus doctor --fix' first", s.Subdir, newName, newL.Status)
	case newL == nil && newPos >= 0:
		return fmt.Errorf("%s is in the %s stack without a ledger; run 'arcus doctor --fix' first", newName, s.Subdir)
	case newL != nil:
		return fmt.Errorf("%s already has an active %s ledger; cannot rename %q onto it", newName, s.Subdir, oldName)
	}

	names, err := s.ListLedgers()
	if err != nil {
		return err
	}
	for _, name := range names {
		if name == HoldLedger || name == oldName {
			continue
		}
		other, err := s.LoadLedger(name)
		if err != nil {
			return err
		}
		if other == nil {
			continue
		}
		refsOld := false
		for _, e := range other.Entries {
			if tag, _, ok := parseBackupPath(e.Host, e.Backup); ok && tag == oldName {
				refsOld = true
				break
			}
		}
		if !refsOld {
			continue
		}
		if !slices.Contains(activeStack, name) || other.Status != StatusActive || oldL == nil {
			return fmt.Errorf("%s ledger (%s) still references backups of %q; run 'arcus doctor --fix' first", name, other.Status, oldName)
		}
	}
	return nil
}

// CheckRename verifies that renaming oldName to newName in this half has
// consistent ledgers and won't follow a symlinked parent or hit a lookup error
// when relinking home links or retagging other ledgers' backups. For a rename
// that was interrupted it checks what is left to do.
func (s *Stacker) CheckRename(oldName, newName, oldDir, newDir string, activeStack []string) error {
	_, _, err := s.planRename(oldName, newName, oldDir, newDir, activeStack)
	return err
}

// planRename runs CheckRename's checks and returns the rename's record: the
// one on disk (begun is true) if the rename was interrupted, else a new one.
func (s *Stacker) planRename(oldName, newName, oldDir, newDir string, activeStack []string) (r *Renaming, begun bool, err error) {
	if r, err = s.LoadRenaming(); err != nil {
		return nil, false, err
	}
	switch {
	case r == nil:
		if err := s.CheckRenameLedgers(oldName, newName, activeStack); err != nil {
			return nil, false, err
		}
		r = &Renaming{Old: oldName, New: newName, OldDir: oldDir, NewDir: newDir, Backups: map[string]string{}}
	case r.Old != oldName || r.New != newName || r.OldDir != oldDir || r.NewDir != newDir:
		return nil, false, s.CheckRenaming()
	default:
		begun = true
	}
	stack, err := s.loadStack(activeStack)
	if err != nil {
		return nil, false, err
	}
	pos := slices.Index(activeStack, oldName)
	if pos < 0 || stack[pos] == nil {
		return r, begun, nil // no layer here, or the interrupted run already moved it
	}
	l, above := stack[pos], stack[pos+1:]

	var symlinkHits []symlinkHit
	var lookupErrs []string
	for i, e := range l.Entries {
		if e.Kind != KindLink {
			continue
		}
		if dir, affected, perr := s.checkEntryPaths(e, above, s.Copy); dir != "" {
			symlinkHits = append(symlinkHits, symlinkHit{dir, affected})
			continue
		} else if perr != nil {
			lookupErrs = append(lookupErrs, perr.Error())
			continue
		}
		st, perr := s.planStep(l, i, above)
		if perr != nil {
			lookupErrs = append(lookupErrs, perr.Error())
			continue
		}
		if st.loc != "" && st.remove {
			if werr := verifyRenameDir(st.loc); werr != nil {
				lookupErrs = append(lookupErrs, werr.Error())
			}
			if _, uerr := uniquePath(st.loc+".arcus-tmp", nil); uerr != nil {
				lookupErrs = append(lookupErrs, uerr.Error())
			}
		}
	}
	reserved := map[string]bool{}
	for _, other := range stack {
		if other == nil || other == l {
			continue
		}
		for _, e := range other.Entries {
			tag, grouped, ok := parseBackupPath(e.Host, e.Backup)
			if !ok || tag != oldName {
				continue
			}
			if dir, perr := s.parentLink(e.Backup); dir != "" {
				symlinkHits = append(symlinkHits, symlinkHit{dir, e.Backup})
				continue
			} else if perr != nil {
				lookupErrs = append(lookupErrs, perr.Error())
				continue
			}
			if grouped {
				if dir, berr := s.checkBackupDirs(e.Host, s.Copy); dir != "" {
					symlinkHits = append(symlinkHits, symlinkHit{dir, e.Backup})
					continue
				} else if berr != nil {
					lookupErrs = append(lookupErrs, berr.Error())
					continue
				}
			}
			backupExists, berr := statExists(e.Backup)
			if berr != nil {
				lookupErrs = append(lookupErrs, fmt.Sprintf("inspecting backup %s: %v", e.Backup, berr))
				continue
			}
			if backupExists {
				if werr := verifyRenameDir(e.Backup); werr != nil {
					lookupErrs = append(lookupErrs, werr.Error())
				}
			}
			if !begun {
				to, uerr := uniquePath(retagBackupBase(e.Host, e.Backup, newName), reserved)
				if uerr != nil {
					lookupErrs = append(lookupErrs, uerr.Error())
					continue
				}
				r.Backups[e.Backup], reserved[to] = to, true
				continue
			}
			// Once begun, the planned path is taken only by the backup itself.
			to, planned := r.Backups[e.Backup]
			if !planned {
				lookupErrs = append(lookupErrs, fmt.Sprintf("backup %s is not in the rename record %s", e.Backup, s.RenamingPath()))
				continue
			}
			toExists, terr := statExists(to)
			if terr != nil {
				lookupErrs = append(lookupErrs, fmt.Sprintf("inspecting %s: %v", to, terr))
			} else if toExists && backupExists {
				lookupErrs = append(lookupErrs, fmt.Sprintf("%s is where the backup %s goes; move it away", to, e.Backup))
			}
		}
	}
	if len(symlinkHits) > 0 || len(lookupErrs) > 0 {
		all := append(formatSymlinkGroups(symlinkHits, teardownSymlinkAdvice), dedupeStrings(lookupErrs)...)
		what := "nothing was changed"
		if begun {
			what = "nothing more was changed"
		}
		return nil, false, fmt.Errorf("cannot rename %q, %s in its %s files:\n  %s", oldName, what, s.Subdir, strings.Join(all, "\n  "))
	}
	return r, begun, nil
}

// Rename moves a layer's ledger and live symlinks from oldName to newName
// with module directory moving from oldDir to newDir. activeStack uses the old
// name. It records the rename first, and FinishRename ends it once the caller
// has saved the new name too. Every step is one an interrupted run may have
// done already: running it again finishes the rest.
func (s *Stacker) Rename(oldName, newName, oldDir, newDir string, activeStack []string) error {
	r, err := s.BeginRename(oldName, newName, oldDir, newDir, activeStack)
	if err != nil {
		return err
	}
	stack, err := s.loadStack(activeStack)
	if err != nil {
		return err
	}
	pos := slices.Index(activeStack, oldName)
	if pos < 0 || stack[pos] == nil {
		return nil
	}
	l, above := stack[pos], stack[pos+1:]

	oldRoot, newRoot := filepath.Join(oldDir, s.Subdir), filepath.Join(newDir, s.Subdir)
	for i := range l.Entries {
		e := &l.Entries[i]
		newSrc := newRoot + strings.TrimPrefix(e.Src, oldRoot)
		if e.Kind == KindLink {
			st, err := s.planStep(l, i, above)
			if err != nil {
				return err
			}
			if st.loc != "" && st.remove {
				if err := s.symlinkReplace(newSrc, st.loc); err != nil {
					return fmt.Errorf("relinking %q: %w", st.loc, err)
				}
				s.crashPoint()
			}
		}
		e.Src = newSrc
	}

	// Backups named after the old module are renamed so on-disk tags stay truthful.
	for _, other := range stack {
		if other == nil || other == l {
			continue
		}
		dirty := false
		for i := range other.Entries {
			e := &other.Entries[i]
			// Retag in-place for both grouped (.arcus/<base>/<old>[.N]) and legacy (<host>.<old>[.N]).
			if tag, _, ok := parseBackupPath(e.Host, e.Backup); !ok || tag != oldName {
				continue
			}
			to := r.Backups[e.Backup]
			backupExists, err := statExists(e.Backup)
			if err != nil {
				return fmt.Errorf("checking backup %q: %w", e.Backup, err)
			}
			if backupExists {
				if err := renameDurable(e.Backup, to); err != nil {
					return fmt.Errorf("renaming backup %q: %w", e.Backup, err)
				}
				s.crashPoint()
			}
			e.Backup, dirty = to, true
		}
		if dirty {
			if err := s.saveLedger(other); err != nil {
				return err
			}
			s.crashPoint()
		}
	}

	l.Module = newName
	if err := s.saveLedger(l); err != nil {
		return err
	}
	s.crashPoint()
	if err := s.removeLedger(oldName); err != nil {
		return err
	}
	s.crashPoint()
	return nil
}
