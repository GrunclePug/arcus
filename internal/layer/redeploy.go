package layer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/grunclepug/rig/atomicfile"
)

// RedeployLedger is the ledger in which a redeploy records what it is about to do.
// Module names start with a letter or digit, so no module can have it. While it is
// activating, new files get written beside their places and nothing else changes,
// so it can be undone. Once it is active it can only be finished, by the redeploy
// or by arcus doctor --fix: all of it can be repeated, and no file goes before the
// next one is there. Its CreatedDirs are those that no layer needs any more.
const RedeployLedger = "_restack"

// newTag names a new file in a backup directory until it goes to its place.
const newTag = "_new"

type redeployment struct {
	Remove []Entry   `json:"remove,omitempty"` // old deployments, with their place as Host
	Moves  []move    `json:"moves,omitempty"`  // done after that, in this order
	Layers []*Ledger `json:"layers"`           // the ledgers afterwards
	Stack  []string  `json:"stack"`            // the active modules afterwards
}

// move is a file that goes to its place, or to a new name in a backup directory.
type move struct {
	From string `json:"from"`
	To   string `json:"to"`
	Over *Entry `json:"over,omitempty"` // the deployment at To that it replaces
	Keep string `json:"keep,omitempty"` // where anything else at To goes

	module string // of a new file, with its entry
	entry  Entry
}

// Redeploy brings the layers of stack from pos up in line with their modules, in
// the order of names, which can have new modules among them. A file that is there
// before and after is there at every moment. record saves the new stack.
func (s *Stacker) Redeploy(ctx context.Context, stack []string, pos int, names []string, digests map[string]string, force bool, record func(stack []string) error) error {
	if err := s.CheckRedeploy(); err != nil {
		return err
	}
	off := slices.Clone(stack[pos:])
	slices.Reverse(off)
	if err := s.CheckTeardown(off, stack, force); err != nil {
		return err
	}
	l, err := s.Snapshot().planRedeploy(stack, pos, names, digests)
	if err != nil {
		return err
	}
	if err := s.saveLedger(l); err != nil {
		return err
	}
	err = s.prepare(l.Redeploy)
	if err == nil { // nothing was changed so far, so stop if somebody edits a file now
		err = s.CheckTeardown(off, stack, force)
	}
	if cerr := ctx.Err(); err == nil && cerr != nil {
		err = fmt.Errorf("redeploy interrupted, nothing was changed: %w", cerr)
	}
	if err == nil {
		l.Status = StatusActive
		err = s.saveLedger(l)
	}
	if err != nil {
		return errors.Join(err, s.FinishRedeploy(record))
	}
	s.crashPoint()
	if err := s.FinishRedeploy(record); err != nil {
		return fmt.Errorf("%w; 'arcus doctor --fix' finishes the redeploy once that is solved", err)
	}
	return nil
}

// planRedeploy returns the record for a redeploy, and changes nothing.
func (s *Stacker) planRedeploy(stack []string, pos int, names []string, digests map[string]string) (*Ledger, error) {
	upper := stack[pos:]
	freed := map[string]bool{}
	for _, name := range upper {
		stale, err := s.Stale(name)
		if err != nil {
			return nil, err
		}
		for _, c := range stale {
			if c.Op == '-' {
				if err := s.Frees(name, []string{c.Host}, freed); err != nil {
					return nil, err
				}
			}
		}
	}
	r := &redeployment{Stack: slices.Concat(stack[:pos], names)}
	want, err := s.PreviewFrom(pos, r.Stack, stack, freed, map[string]bool{})
	if err != nil {
		return nil, err
	}
	below, err := s.loadStack(stack[:pos])
	if err != nil {
		return nil, err
	}
	old, err := s.loadStack(upper)
	if err != nil {
		return nil, err
	}

	reserved := map[string]bool{}
	var hosts []string
	for i, name := range names {
		if d := digests[name]; d != "" && EntriesDigest(want[i]) != d {
			return nil, fmt.Errorf("system files of %q changed since the plan was shown; run the command again", name)
		}
		if l, err := s.LoadLedger(name); err != nil {
			return nil, err
		} else if l != nil && !slices.Contains(upper, name) {
			return nil, fmt.Errorf("module %q already has a ledger (status %q); run 'arcus doctor --fix'", name, l.Status)
		}
		r.Layers = append(r.Layers, &Ledger{Module: name, Status: StatusActive, Entries: want[i]})
		for _, e := range want[i] {
			hosts = append(hosts, e.Host)
		}
	}
	for _, l := range old {
		for _, e := range l.Entries {
			hosts = append(hosts, e.Host)
		}
	}
	slices.Sort(hosts)
	for _, host := range slices.Compact(hosts) {
		if err := s.redeployHost(r, host, below, old, reserved); err != nil {
			return nil, err
		}
	}
	return &Ledger{Module: RedeployLedger, Status: StatusActivating, CreatedDirs: s.shareDirs(r, old), Redeploy: r}, nil
}

// redeployHost adds to r what happens to the files at host and in its backups.
func (s *Stacker) redeployHost(r *redeployment, host string, below, old []*Ledger, reserved map[string]bool) error {
	unique := func(host, tag string) (string, error) {
		p, err := s.uniqueBackupPath(backupPath(host, tag), reserved, nil, false)
		s.reservePath(reserved, p)
		return p, err
	}
	without := func(l *Ledger) bool { return l.find(host) < 0 }
	was := slices.DeleteFunc(slices.Clone(old), without) // the lowest first
	will := slices.DeleteFunc(slices.Clone(r.Layers), without)
	entry := func(l *Ledger) *Entry { return &l.Entries[l.find(host)] }

	steps := make([]step, len(was))
	for i, l := range was {
		var err error
		if steps[i], err = s.planStep(l, l.find(host), was[i+1:]); err != nil {
			return err
		}
	}
	same := len(was) == len(will)
	for i := 0; same && i < len(was); i++ {
		is, wants := *entry(was[i]), *entry(will[i])
		wants.Backup = is.Backup
		same = is == wants && was[i].Module == will[i].Module && s.Deployed(is, steps[i].loc)
	}
	if same {
		for i, l := range will {
			entry(l).Backup = entry(was[i]).Backup
		}
		return nil
	}

	// last is the move to host itself. What the layers cover stays in its backup.
	last := move{To: host}
	backup := ""
	if len(was) > 0 {
		if there, err := statExists(entry(was[0]).Backup); err != nil {
			return fmt.Errorf("inspecting the backup of %s: %w", host, err)
		} else if there {
			backup = entry(was[0]).Backup
		} else if e, st := entry(was[0]), steps[0]; len(was) > 1 && e.Backup != "" && (st.foreign || st.remove && e.Kind == KindCopy) {
			backup, steps[0] = st.loc, step{} // as below
		}
		// Without its backup the file at host can be the original.
		if st := steps[len(steps)-1]; st.remove || st.cache || st.foreign {
			last.Over = entry(was[len(was)-1])
		}
	}
	for i, st := range steps {
		if i == len(steps)-1 && (len(will) > 0 || backup != "") {
			break // the last move replaces it
		}
		if st.foreign {
			aside, err := unique(host, ForeignTag)
			if err != nil {
				return err
			}
			r.Moves = append(r.Moves, move{From: st.loc, To: aside})
		} else if st.remove || st.cache {
			e := *entry(was[i])
			e.Host = st.loc
			r.Remove = append(r.Remove, e)
		}
	}
	if len(will) == 0 && backup == "" {
		return nil
	}
	link, err := s.parentLink(host)
	if err != nil {
		return err
	}
	there, err := statExists(host)
	if err != nil {
		return err
	}
	tag := ForeignTag
	// A link above the original or a directory goes.
	if there && link == "" && !isDir(host) && backup == "" && last.Over == nil {
		tag = ownerTag(host, below)
	}
	if last.Keep, err = unique(host, tag); err != nil {
		return err
	}
	if tag != ForeignTag {
		backup = last.Keep
	}
	if len(will) == 0 {
		last.From = backup
		r.Moves = append(r.Moves, last)
		return nil
	}

	// A new file waits in the backup directory of its place, or in one like it
	// further up while there is no directory for it.
	dir := filepath.Dir(cmp.Or(link, host))
	for dir != s.Target && !isDir(dir) {
		dir = filepath.Dir(dir)
	}
	if err := VerifyWritePrivilege(filepath.Join(dir, filepath.Base(host))); err != nil {
		return err
	}
	for i, l := range will {
		from, err := unique(filepath.Join(dir, filepath.Base(host)), newTag)
		if err != nil {
			return err
		}
		m := last
		if i < len(will)-1 {
			m = move{}
			if m.To, err = unique(host, l.Module); err != nil {
				return err
			}
		}
		entry(l).Backup, backup = backup, m.To
		m.From, m.module, m.entry = from, l.Module, *entry(l)
		r.Moves = append(r.Moves, m)
	}
	return nil
}

// shareDirs gives each directory that the old layers made, or that is missing, to
// the lowest layer with a file in it, and returns those that no layer needs.
func (s *Stacker) shareDirs(r *redeployment, old []*Ledger) (idle []string) {
	taken := map[string]bool{} // no entry for a directory that isn't arcus's
	for _, l := range old {
		for _, dir := range l.CreatedDirs {
			taken[dir] = false
		}
	}
	for _, l := range r.Layers {
		for _, e := range l.Entries {
			for dir := filepath.Dir(e.Host); dir != s.Target && isWithin(dir, s.Target); dir = filepath.Dir(dir) {
				if done, made := taken[dir]; !done && (made || !isDir(dir) || s.symlinkedParent(dir) != "") {
					taken[dir] = true
					l.CreatedDirs = append(l.CreatedDirs, dir)
				}
			}
		}
	}
	for dir, done := range taken {
		if !done {
			idle = append(idle, dir)
		}
	}
	return idle
}

// prepare writes the new files of r.
func (s *Stacker) prepare(r *redeployment) error {
	for _, m := range r.Moves {
		if m.module == "" {
			continue
		}
		host := m.entry.Host
		m.entry.Host = m.From
		if err := s.ensureBackupDir(bucketHost(m.From)); err != nil {
			return err
		} else if err := s.deployEntry(s.tree(m.module), m.entry); err != nil {
			return fmt.Errorf("preparing %q: %w", host, err)
		}
		s.crashPoint()
	}
	return nil
}

// FinishRedeploy finishes a redeploy that was cut short, or undoes it if it hadn't
// changed anything yet.
func (s *Stacker) FinishRedeploy(record func(stack []string) error) error {
	hold, err := s.LoadLedger(RedeployLedger)
	if err != nil || hold == nil {
		return err
	}
	r := hold.Redeploy
	if r == nil { // one that arcus 0.27 left, which kept only directories
		r = &redeployment{}
	}
	if hold.Status != StatusActive {
		for _, m := range r.Moves {
			host := bucketHost(m.From)
			if host == "" || backupTag(filepath.Base(m.From)) != newTag {
				continue
			}
			if err := os.Remove(m.From); err != nil && !isAbsent(err) {
				return err
			}
			s.pruneBackupDirs(host)
		}
		return s.removeLedger(RedeployLedger)
	}

	for _, e := range r.Remove {
		if link, err := s.parentLink(e.Host); err != nil {
			return err
		} else if link != "" {
			continue // its directory went, and became a link already
		}
		if mine, err := deployedAt(&e, e.Host); err != nil {
			return err
		} else if mine {
			if err := removeDurable(e.Host); err != nil {
				return err
			}
			s.crashPoint()
		}
		s.pruneBackupDirs(cmp.Or(bucketHost(e.Host), e.Host))
	}
	names, err := s.ListLedgers()
	if err != nil {
		return err
	}
	others, err := s.loadStack(slices.DeleteFunc(names, func(name string) bool {
		return name == RedeployLedger || slices.ContainsFunc(r.Layers, func(l *Ledger) bool { return l.Module == name })
	}))
	if err != nil {
		return err
	}
	if err := s.removeCreatedDirs(hold, others); err != nil {
		s.Warn("%v", err)
	}
	for _, m := range r.Moves {
		if err := s.finishMove(m); err != nil {
			return err
		}
		if host := bucketHost(m.From); host != "" {
			s.pruneBackupDirs(host)
		}
	}
	for _, l := range r.Layers {
		if err := s.saveLedger(l); err != nil {
			return err
		}
		s.crashPoint()
	}
	if hold.Redeploy != nil {
		if err := record(r.Stack); err != nil {
			return err
		}
	}
	return s.removeLedger(RedeployLedger)
}

func (s *Stacker) finishMove(m move) error {
	host := bucketHost(m.To)
	if there, err := statExists(m.From); err != nil || !there {
		return err
	}
	if err := s.symlinkProblem(m.To); err != nil {
		return err
	}
	if err := MkdirAll(filepath.Dir(cmp.Or(host, m.To))); err != nil {
		return err
	}
	there, err := statExists(m.To)
	if err != nil {
		return err
	}
	if host != "" {
		if there { // it is done, as only a new name gets used there
			return nil
		}
		if err := s.ensureBackupDir(host); err != nil {
			return err
		}
	} else if there {
		if mine, err := deployedAt(m.Over, m.To); err != nil {
			return err
		} else if !mine {
			if err := s.keepFile(m.To, m.Keep); err != nil {
				return err
			}
		}
	}
	if err := renameDurable(m.From, m.To); err != nil {
		return err
	}
	s.warnAside(m.From, m.To)
	s.crashPoint()
	return nil
}

func (s *Stacker) warnAside(from, to string) {
	if bucketHost(to) != "" && backupTag(filepath.Base(to)) == ForeignTag {
		s.Warn("%s was modified after activation; preserved as %s", from, to)
	}
}

// keepFile makes the file at host, which is about to be replaced, a backup.
func (s *Stacker) keepFile(host, backup string) error {
	if there, err := statExists(backup); err != nil {
		return err
	} else if there {
		if sameFile(host, backup) {
			return nil // from a run that was cut short
		}
		if backup, err = s.uniqueBackupPath(backupPath(host, ForeignTag), nil, nil, false); err != nil {
			return err
		}
	}
	if err := s.ensureBackupDir(host); err != nil {
		return err
	}
	// As a link the file stays at host until the new one is there. Some files can't
	// have one, such as somebody else's.
	if os.Link(host, backup) == nil {
		if err := atomicfile.SyncDir(filepath.Dir(backup)); err != nil {
			return err
		}
	} else if err := renameDurable(host, backup); err != nil {
		return err
	}
	s.warnAside(host, backup)
	s.crashPoint()
	return nil
}

// deployedAt reports whether the file at loc is still the deployment e, or the
// cache that Python put in its place.
func deployedAt(e *Entry, loc string) (bool, error) {
	if e == nil {
		return false, nil
	}
	mine, err := owns(*e, loc)
	if err == nil && !mine && cacheEntry(*e) {
		mine, err = isPyc(loc)
	}
	return mine, err
}

func sameFile(a, b string) bool {
	fa, aerr := os.Lstat(a)
	fb, berr := os.Lstat(b)
	return aerr == nil && berr == nil && os.SameFile(fa, fb)
}

// CheckRedeploy reports a redeploy that was cut short.
func (s *Stacker) CheckRedeploy() error {
	l, err := s.LoadLedger(RedeployLedger)
	if err != nil {
		return fmt.Errorf("%w; run 'arcus doctor --fix'", err)
	}
	if l != nil {
		return fmt.Errorf("a redeploy of the %s files was interrupted; run 'arcus doctor --fix' first", s.Subdir)
	}
	return nil
}

// bucketHost returns the path that p is a backup of, or "" if p isn't in a backup
// directory.
func bucketHost(p string) string {
	bucket := filepath.Dir(p)
	root := filepath.Dir(bucket)
	if filepath.Base(root) != BackupDir {
		return ""
	}
	return filepath.Join(filepath.Dir(root), filepath.Base(bucket))
}

func isDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir()
}
