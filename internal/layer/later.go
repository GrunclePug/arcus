package layer

import (
	"os"
	"path/filepath"
	"slices"
)

// Later is the file tree later in a run, for looking ahead: without what goes
// first, and with the directories and links made by then.
type Later struct {
	now   map[string]string // by place, the target of a link made, or "" for what is gone
	links []string          // the places of the symlinks that are gone
	made  map[string]string // by place, what a directory or link was made for
}

// Later returns the tree once what is at the paths in gone is gone.
func (s *Stacker) Later(gone []string) *Later {
	l := &Later{now: map[string]string{}, made: map[string]string{}}
	for _, p := range gone {
		place := resolveHost(p, "", s.followSymlinks)
		l.now[place] = ""
		if _, err := os.Readlink(place); err == nil {
			l.links = append(l.links, place)
		}
	}
	return l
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
// symlink that does. A directory that goes stays if there is something in it.
func (l *Later) gone(place string) bool {
	_, ok := l.now[place]
	return ok || slices.ContainsFunc(l.links, func(p string) bool { return isWithin(place, p) })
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
	if info, err := os.Lstat(real); (err != nil || !info.IsDir()) && (real != place || err == nil && !l.gone(real)) {
		return dir, l.made[place]
	}
	l.made[real] = by
	return "", ""
}

// Link makes a link to target at path. If something else is there by then, it
// returns where that is, and what it was made for, if it was. What path leads to
// already is left to InTheWay.
func (l *Later) Link(path, target, by string) (at, what string) {
	place := l.place(path)
	if what := l.made[place]; what != "" && l.now[place] != target {
		return place, what
	}
	today := resolveHost(path, "", func(dir string) string { return followSymlinks(dir, os.Readlink) })
	if dest, _ := os.Readlink(place); place != today && dest != target && exists(place) && !l.gone(place) {
		return place, ""
	}
	l.now[place], l.made[place] = target, by
	return "", ""
}
