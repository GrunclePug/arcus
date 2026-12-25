package layer

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
)

// Later is the file tree later in a run, for looking ahead: without what goes
// first, and with the directories and links made by then.
type Later struct {
	goes     map[string]bool   // the places of what goes
	links    []string          // those of them that are symlinks today
	units    []string          // the units whose links go
	unitDirs []string          // the places of the directories they go from
	now      map[string]string // by place, the target of a link made
	made     map[string]string // by place, what a directory or link was made for
}

// Later returns the tree once units are disabled, the links and files at the
// paths in gone and the layers of stack in off are gone, and with them the
// directories in dirs and those that the layers created. As in the run, a
// directory goes only if nothing is left in it, and not if it is in Keep. What a
// layer that stays needs is left to LedgerCollisions.
func (s *Stacker) Later(units, stack []string, off map[string]bool, gone, dirs []string) (*Later, error) {
	ledgers, err := s.loadStack(stack)
	if err != nil {
		return nil, err
	}
	l := &Later{goes: map[string]bool{}, units: units, now: map[string]string{}, made: map[string]string{}}
	if len(units) > 0 {
		for _, d := range s.CopyDirs {
			l.unitDirs = append(l.unitDirs, s.followSymlinks(d))
		}
	}
	place := func(p string) string { return resolveHost(p, "", s.followSymlinks) }
	remove := func(p string) {
		at := place(p)
		l.goes[at] = true
		if _, err := os.Readlink(at); err == nil {
			l.links = append(l.links, at)
		}
	}

	dirs = slices.Clone(dirs)
	for i, ledger := range ledgers {
		if ledger == nil {
			continue
		}
		for _, e := range ledger.Entries {
			// A backup goes with the layer it is of, or back to its host.
			if e.Backup != "" {
				remove(e.Backup)
			}
			// Teardown leaves a copy whose backup is missing (see planStep).
			if off[stack[i]] && (e.Kind == KindLink || e.Backup == "" || exists(e.Backup)) {
				remove(e.Host)
			}
		}
		if off[stack[i]] {
			dirs = append(dirs, ledger.CreatedDirs...)
		}
	}
	for _, p := range gone {
		remove(p)
	}
	// The deepest first, as in the run.
	for i, d := range dirs {
		dirs[i] = place(d)
	}
	slices.SortFunc(dirs, func(a, b string) int { return len(b) - len(a) })
	for _, at := range dirs {
		if info, err := os.Lstat(at); err == nil && info.IsDir() && !s.keeps(at) && l.empty(at) {
			l.goes[at] = true
		}
	}
	return l, nil
}

func (l *Later) place(path string) string {
	return resolveHost(path, "", func(dir string) string { return followSymlinks(dir, l.readlink) })
}

func (l *Later) readlink(place string) (string, error) {
	if target := l.now[place]; target != "" {
		return target, nil
	}
	if l.gone(place) {
		return "", os.ErrNotExist
	}
	return os.Readlink(place)
}

// gone reports whether what is on disk at place goes, or is only there through a
// symlink that does.
func (l *Later) gone(place string) bool {
	return l.goes[place] || slices.ContainsFunc(l.links, func(p string) bool { return isWithin(place, p) })
}

// free reports whether nothing is sure to be at place by then. It can't tell for
// a directory that it can't read.
func (l *Later) free(place string) bool {
	info, err := os.Lstat(place)
	if err != nil || l.gone(place) {
		return true
	}
	dir, name := filepath.Split(place)
	unit := slices.ContainsFunc(l.unitDirs, func(d string) bool { return isWithin(filepath.Clean(dir), d) })
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		// Disabling a unit removes the links with its name and those to it.
		dest, _ := os.Readlink(place)
		return unit && slices.ContainsFunc([]string{name, dest, followSymlinks(place, os.Readlink)}, func(p string) bool {
			return slices.Contains(l.units, filepath.Base(p))
		})
	case !info.IsDir():
		return false
	case name == BackupDir, filepath.Base(dir) == BackupDir:
		return l.empty(place) // goes with the last thing in it
	case unit && slices.Contains([]string{".wants", ".requires", ".upholds"}, filepath.Ext(name)):
		links, _ := os.ReadDir(place)
		return len(links) > 0 && l.empty(place) // goes with the last link, not without one
	}
	return false
}

// empty reports whether nothing is sure to be in the directory at place by then.
func (l *Later) empty(place string) bool {
	entries, _ := os.ReadDir(place)
	return !slices.ContainsFunc(entries, func(d os.DirEntry) bool { return !l.free(filepath.Join(place, d.Name())) })
}

// Inside reports whether host is at link or below it, also under another name
// that a symlink gives it, before anything is made.
func (l *Later) Inside(host, link string) bool {
	before := &Later{goes: maps.Clone(l.goes), links: l.links}
	at := before.place(link)
	before.goes[at] = true // what is below link is inside, wherever link leads
	return isWithin(before.place(host), at)
}

// Dirs returns where each directory in dirs is, with symlinks resolved, or "" for
// one that was only there through a symlink that is gone. It leaves out those at
// or below a link in links that has yet to be made: where that leads decides.
func (l *Later) Dirs(dirs, links []string) map[string]string {
	var coming []string
	for _, link := range links {
		at := l.place(link)
		if _, err := l.readlink(at); err != nil {
			coming = append(coming, at)
		}
	}
	out := map[string]string{}
	for _, dir := range dirs {
		real := followSymlinks(dir, l.readlink)
		within := func(link string) bool { return isWithin(real, link) }
		switch {
		case slices.ContainsFunc(coming, within):
		case slices.ContainsFunc(l.links, within):
			out[dir] = ""
		default:
			out[dir] = real
		}
	}
	return out
}

// Mkdir makes dir and what is missing above it. If it can't, it returns the path
// in the way, which is neither a directory nor a link to one, and what that was
// made for, if it was.
func (l *Later) Mkdir(dir, by string) (at, what string) {
	if parent := filepath.Dir(dir); parent != dir {
		if at, what := l.Mkdir(parent, by); at != "" {
			return at, what
		}
	}
	place, real := l.place(dir), followSymlinks(dir, l.readlink)
	if l.made[real] != "" {
		return "", ""
	}
	info, err := os.Lstat(real)
	there := err == nil && !l.gone(real)
	if !(there && info.IsDir()) && (real != place || there) {
		return dir, l.made[place]
	}
	l.made[real] = by
	return "", ""
}

// today is the place of path as the tree is now.
func today(path string) string {
	return resolveHost(path, "", func(dir string) string { return followSymlinks(dir, os.Readlink) })
}

// Link makes a link to target at path. If something else is there by then, it
// returns where that is, and what it was made for, if it was. What path leads to
// already is left to InTheWay.
func (l *Later) Link(path, target, by string) (at, what string) {
	place := l.place(path)
	if what := l.made[place]; what != "" && l.now[place] != target {
		return place, what
	}
	if dest, _ := os.Readlink(place); place != today(path) && dest != target && exists(place) && !l.gone(place) {
		return place, ""
	}
	l.now[place], l.made[place] = target, by
	return "", ""
}
