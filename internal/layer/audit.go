package layer

import (
	"errors"
	"fmt"
	iofs "io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// Audit compares an active module's ledger with the live filesystem and
// returns human-readable drift findings and non-failing notes (such as
// root-only system paths that cannot be inspected without root). activeStack
// is the full stack.
func (s *Stacker) Audit(module string, activeStack []string) (findings, notes []string, err error) {
	stack, err := s.loadStack(activeStack)
	if err != nil {
		return nil, nil, err
	}
	pos := -1
	for i, name := range activeStack {
		if name == module {
			pos = i
		}
	}
	if pos < 0 || stack[pos] == nil {
		return nil, nil, nil
	}
	l, above := stack[pos], stack[pos+1:]

	var symlinkHits []symlinkHit
	var entryFindings []string
	deployed := make(map[string]bool, len(l.Entries))
	tree := s.tree(module)
	for i, e := range l.Entries {
		deployed[e.Src] = true
		// Below a symlinked parent or obstructed backup dir the deployment
		// can't be judged, and teardown refuses; the module's source can still
		// be checked.
		if dir, affected, perr := s.checkEntryPaths(e, above, false); dir != "" {
			symlinkHits = append(symlinkHits, symlinkHit{dir, affected})
		} else if perr != nil {
			msg, isNote := s.classifyInspect(affected, perr)
			if isNote {
				notes = append(notes, msg)
			} else {
				entryFindings = append(entryFindings, msg)
			}
		} else {
			df, dn := s.auditDeployment(l, i, above)
			entryFindings = append(entryFindings, df...)
			notes = append(notes, dn...)
		}
		if e.Kind == KindCopy && tree != "" {
			if rel, rerr := filepath.Rel(tree, e.Src); rerr == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				data, srcMode, serr := s.readSource(tree, rel)
				switch {
				case isAbsent(serr):
					entryFindings = append(entryFindings, fmt.Sprintf("%s: source %s was deleted from the module", e.Host, e.Src))
				case errors.Is(serr, syscall.ELOOP) || (serr != nil && srcMode != 0 && !srcMode.IsRegular()):
					entryFindings = append(entryFindings, fmt.Sprintf("%s: source %s is no longer a regular file", e.Host, e.Src))
				case serr != nil:
					entryFindings = append(entryFindings, fmt.Sprintf("%s: cannot inspect source %s: %v", e.Host, e.Src, serr))
				case hashBytes(data) != e.SHA256:
					entryFindings = append(entryFindings, fmt.Sprintf("%s: source %s changed since deployment", e.Host, e.Src))
				}
				continue
			}
		}
		srcInfo, serr := os.Lstat(e.Src)
		if isAbsent(serr) {
			entryFindings = append(entryFindings, fmt.Sprintf("%s: source %s was deleted from the module", e.Host, e.Src))
		} else if serr != nil {
			entryFindings = append(entryFindings, fmt.Sprintf("%s: cannot inspect source %s: %v", e.Host, e.Src, serr))
		} else if e.Kind == KindCopy {
			if !srcInfo.Mode().IsRegular() {
				entryFindings = append(entryFindings, fmt.Sprintf("%s: source %s is no longer a regular file", e.Host, e.Src))
			} else if sum, herr := hashFile(e.Src); herr != nil {
				entryFindings = append(entryFindings, fmt.Sprintf("%s: cannot inspect source %s: %v", e.Host, e.Src, herr))
			} else if sum != e.SHA256 {
				entryFindings = append(entryFindings, fmt.Sprintf("%s: source %s changed since deployment", e.Host, e.Src))
			}
		}
	}
	findings = append(formatSymlinkGroups(symlinkHits, teardownSymlinkAdvice), entryFindings...)

	var added int
	if tree, ok, terr := s.statTree(module); terr != nil {
		findings = append(findings, fmt.Sprintf("cannot inspect source %s: %v", s.tree(module), terr))
	} else if ok {
		_ = walkTree(tree, func(src string, d iofs.DirEntry, err error) error {
			if err != nil {
				if src == tree && isAbsent(err) {
					return nil
				}
				findings = append(findings, fmt.Sprintf("cannot inspect source %s: %v", src, err))
				return nil
			}
			if src == tree || d.IsDir() {
				return nil
			}
			if !deployed[src] {
				added++
			}
			return nil
		})
	}
	if added > 0 {
		findings = append(findings, fmt.Sprintf("%d file(s) added to %s/ since the module was turned on", added, s.Subdir))
	}
	return findings, notes, nil
}

func (s *Stacker) classifyInspect(path string, err error) (string, bool) {
	if s.Copy && os.Geteuid() != 0 && errors.Is(err, iofs.ErrPermission) {
		return fmt.Sprintf("%s: cannot inspect without root: %v", path, err), true
	}
	return fmt.Sprintf("%s: cannot inspect: %v", path, err), false
}

// auditDeployment reports the drift of entry idx's deployment and backup.
func (s *Stacker) auditDeployment(l *Ledger, idx int, above []*Ledger) (findings, notes []string) {
	e := l.Entries[idx]
	st, err := s.planStep(l, idx, above)
	if err != nil {
		msg, isNote := s.classifyInspect(e.Host, err)
		if isNote {
			notes = append(notes, msg)
			// When the parent directory is searchable and only the file's
			// content is unreadable (e.g. a 0000 copy in /etc), Lstat can
			// still prove visible mode/owner/type drift or a missing backup.
			if e.Kind == KindCopy && st.loc != "" {
				if info, lerr := os.Lstat(st.loc); lerr == nil {
					if !info.Mode().IsRegular() {
						findings = append(findings, fmt.Sprintf("%s was modified after activation (teardown will require -f)", st.loc))
					} else if drift, dNote := s.attrDrift(e, st.loc); drift != "" && !dNote {
						findings = append(findings, drift)
					}
					if e.Backup != "" {
						backupExists, berr := statExists(e.Backup)
						if berr != nil {
							if bmsg, bNote := s.classifyInspect(e.Backup, berr); bNote {
								notes = append(notes, bmsg)
							} else {
								findings = append(findings, bmsg)
							}
						} else if !backupExists {
							findings = append(findings, fmt.Sprintf("%s: recorded backup %s is missing", e.Host, e.Backup))
						}
					}
				}
			}
			return findings, notes
		}
		return []string{msg}, nil
	}
	switch {
	case st.foreign:
		findings = append(findings, fmt.Sprintf("%s was modified after activation (teardown will require -f)", st.loc))
	case st.cache:
		// A cache Python rewrote; the next restack removes it.
	case !st.remove && !st.finished:
		findings = append(findings, fmt.Sprintf("%s: deployment is missing", e.Host))
	case st.remove && e.Kind == KindCopy:
		if msg, isNote := s.attrDrift(e, st.loc); msg != "" {
			if isNote {
				notes = append(notes, msg)
			} else {
				findings = append(findings, msg)
			}
		}
	}
	if e.Backup != "" && !st.finished {
		backupExists, berr := statExists(e.Backup)
		if berr != nil {
			msg, isNote := s.classifyInspect(e.Backup, berr)
			if isNote {
				notes = append(notes, msg)
			} else {
				findings = append(findings, msg)
			}
		} else if !backupExists {
			findings = append(findings, fmt.Sprintf("%s: recorded backup %s is missing", e.Host, e.Backup))
		}
	}
	return findings, notes
}

// attrDrift reports a copy whose mode or owner no longer match the ledger.
func (s *Stacker) attrDrift(e Entry, loc string) (string, bool) {
	info, err := os.Lstat(loc)
	if err != nil {
		if isAbsent(err) {
			return "", false
		}
		return s.classifyInspect(loc, err)
	}
	mode := fmt.Sprintf("%04o", info.Mode().Perm())
	uid, gid := -1, -1
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		uid, gid = int(st.Uid), int(st.Gid)
	}
	if mode != e.Mode || uid != e.UID || gid != e.GID {
		return fmt.Sprintf("%s: mode/owner is %s %d:%d, deployed as %s %d:%d", loc, mode, uid, gid, e.Mode, e.UID, e.GID), false
	}
	return "", false
}

// DanglingBackups inspects every host path known modules can deploy (plus any
// host path recorded in a ledger) for unreferenced backups and leftover -f
// asides in both the grouped layout (<dir>/.arcus/<file>/<tag>[.N] and
// foreign[.N]) and legacy sidecars (<host>.<tag>[.N], <host>.arcus-foreign[.N]
// and buried <host>.<tag>[.N].arcus-foreign[.N]). The scan is bounded to those
// paths; it never crawls the target, never follows symlinks, and skips
// unreadable directories silently.
func (s *Stacker) DanglingBackups() (dangling, foreignAsides []string, err error) {
	tags := map[string]bool{"orig": true}
	modules := make([]string, 0, len(s.Dirs))
	for p := range s.Dirs {
		tags[p] = true
		modules = append(modules, p)
	}
	slices.Sort(modules)

	referenced := map[string]bool{}
	var ledgerHosts []string
	ledgers, err := s.ListLedgers()
	if err != nil {
		return nil, nil, err
	}
	for _, name := range ledgers {
		if name == HoldLedger {
			continue
		}
		tags[name] = true
		l, err := s.LoadLedger(name)
		if err != nil {
			return nil, nil, err
		}
		if l == nil {
			continue
		}
		for _, e := range l.Entries {
			ledgerHosts = append(ledgerHosts, e.Host)
			if e.Backup != "" {
				referenced[e.Backup] = true
			}
			// Deployed files and their parent directories are not backups
			// even if their name looks like <other>.orig.
			referenced[e.Host] = true
			for dir := filepath.Dir(e.Host); dir != s.Target && isWithin(dir, s.Target); dir = filepath.Dir(dir) {
				referenced[dir] = true
			}
		}
	}

	seen := map[string]bool{}
	reported := map[string]bool{}
	dirCache := map[string][]iofs.DirEntry{}
	readDirCached := func(dir string) []iofs.DirEntry {
		if entries, ok := dirCache[dir]; ok {
			return entries
		}
		entries, rerr := os.ReadDir(dir)
		if rerr != nil {
			dirCache[dir] = nil
			return nil
		}
		dirCache[dir] = entries
		return entries
	}
	scanHost := func(host string) {
		if seen[host] {
			return
		}
		seen[host] = true
		if dir, perr := s.parentLink(host); dir != "" || perr != nil {
			return
		}

		// Legacy sidecars beside host: <host>.arcus-foreign[.N],
		// <host>.<tag>[.N].arcus-foreign[.N], and <host>.<tag>[.N].
		parent := filepath.Dir(host)
		for _, de := range readDirCached(parent) {
			full := filepath.Join(parent, de.Name())
			if referenced[full] || reported[full] {
				continue
			}
			if isLegacyForeignAside(host, full, tags) {
				reported[full] = true
				foreignAsides = append(foreignAsides, full)
				continue
			}
			if tag, grouped, ok := parseBackupPath(host, full); ok && !grouped && tags[tag] {
				reported[full] = true
				dangling = append(dangling, full)
			}
		}

		// Grouped bucket: <dir>/.arcus/<base>/<tag>[.N] and foreign[.N].
		// Explicitly Lstat .arcus and .arcus/<base> so symlinks are never followed.
		for _, dir := range []string{backupRoot(host), backupBucket(host)} {
			info, lerr := os.Lstat(dir)
			if lerr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return
			}
		}
		bucket := backupBucket(host)
		bucketEntries, rerr := os.ReadDir(bucket)
		if rerr != nil {
			return
		}
		for _, de := range bucketEntries {
			full := filepath.Join(bucket, de.Name())
			if referenced[full] || reported[full] {
				continue
			}
			tag, grouped, ok := parseBackupPath(host, full)
			if !ok || !grouped {
				continue
			}
			if tag == ForeignTag {
				reported[full] = true
				foreignAsides = append(foreignAsides, full)
			} else if tags[tag] {
				reported[full] = true
				dangling = append(dangling, full)
			}
		}
	}

	for _, p := range modules {
		tree := s.tree(p)
		err := walkTree(tree, func(src string, d iofs.DirEntry, err error) error {
			if err != nil || src == tree || d.IsDir() {
				return err
			}
			rel, rerr := filepath.Rel(tree, src)
			if rerr != nil || hasBackupDirComponent(rel) {
				return rerr
			}
			host, herr := s.hostPathFor(tree, src)
			if herr != nil {
				return herr
			}
			scanHost(host)
			return nil
		})
		if err != nil && !isAbsent(err) {
			return nil, nil, err
		}
	}
	for _, host := range ledgerHosts {
		scanHost(host)
	}
	slices.Sort(dangling)
	slices.Sort(foreignAsides)
	return dangling, foreignAsides, nil
}

// backupTag strips an optional numeric collision suffix: "orig.2" -> "orig".
func backupTag(suffix string) string {
	if i := strings.LastIndexByte(suffix, '.'); i >= 0 && strings.Trim(suffix[i+1:], "0123456789") == "" && i+1 < len(suffix) {
		return suffix[:i]
	}
	return suffix
}

// Change is one difference between a deployed layer and its module tree.
type Change struct {
	Op   byte   // '+' added to the module, '-' removed from it, '~' copy source changed or link becoming a copy
	Host string // the deployed (or to be deployed) path
	Src  string // the module file
}

// Stale lists how module's layer differs from its tree: files added to or
// removed from the module since it was turned on, copies whose source content
// or executable bit changed, and recorded links whose host path now requires a
// copy. Other symlinked files follow their source by themselves and are never
// stale. Non-regular files in copy paths and source lookup or read errors
// return an error so restacking refuses before tearing down active layers. An
// empty result means the layer is current.
func (s *Stacker) Stale(module string) ([]Change, error) {
	l, err := s.LoadLedger(module)
	if err != nil {
		return nil, err
	}
	if l == nil {
		return nil, fmt.Errorf("module %q has no %s ledger; run 'arcus doctor'", module, s.Subdir)
	}

	treeRoot := s.tree(module)
	var changes []Change
	recorded := make(map[string]bool, len(l.Entries))
	for _, e := range l.Entries {
		recorded[e.Src] = true
		if s.inCache(e) {
			// A cache deployed before caches were skipped goes with the next redeploy.
			changes = append(changes, Change{'-', e.Host, e.Src})
			continue
		}
		relHost, rerr := filepath.Rel(s.Target, e.Host)
		reservedHost := rerr == nil && hasBackupDirComponent(relHost)
		if e.Kind == KindCopy && treeRoot != "" {
			if rel, rerr := filepath.Rel(treeRoot, e.Src); rerr == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				data, srcMode, serr := s.readSource(treeRoot, rel)
				switch {
				case isAbsent(serr):
					changes = append(changes, Change{'-', e.Host, e.Src})
				case srcMode.IsDir():
					changes = append(changes, Change{'-', e.Host, e.Src})
				case reservedHost:
					return nil, fmt.Errorf("%s: path uses reserved directory %q; rename it", e.Src, BackupDir)
				case errors.Is(serr, syscall.ELOOP):
					return nil, fmt.Errorf("%s: not a regular file (files at this path are copied, never linked)", e.Src)
				case serr != nil:
					return nil, fmt.Errorf("inspecting source %s: %w", e.Src, serr)
				case hashBytes(data) != e.SHA256 || copyMode(srcMode) != e.Mode:
					changes = append(changes, Change{'~', e.Host, e.Src})
				}
				continue
			}
		}
		info, err := os.Lstat(e.Src)
		switch {
		case isAbsent(err):
			changes = append(changes, Change{'-', e.Host, e.Src})
		case err != nil:
			return nil, fmt.Errorf("inspecting source %s: %w", e.Src, err)
		case info.IsDir():
			changes = append(changes, Change{'-', e.Host, e.Src})
		case reservedHost:
			return nil, fmt.Errorf("%s: path uses reserved directory %q; rename it", e.Src, BackupDir)
		case (s.copyHost(e.Host) || e.Kind == KindCopy) && !info.Mode().IsRegular():
			return nil, fmt.Errorf("%s: not a regular file (files at this path are copied, never linked)", e.Src)
		case e.Kind == KindCopy:
			sum, err := hashFile(e.Src)
			if err != nil {
				return nil, fmt.Errorf("hashing source %s: %w", e.Src, err)
			}
			if sum != e.SHA256 || copyMode(info.Mode()) != e.Mode {
				changes = append(changes, Change{'~', e.Host, e.Src})
			}
		case e.Kind == KindLink && s.copyHost(e.Host):
			changes = append(changes, Change{'~', e.Host, e.Src})
		}
	}

	tree, ok, err := s.statTree(module)
	if err != nil {
		return nil, err
	}
	if !ok {
		return changes, nil
	}
	err = walkTree(tree, func(src string, d iofs.DirEntry, err error) error {
		if err != nil {
			if src == tree && isAbsent(err) {
				return nil
			}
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
			return fmt.Errorf("%s: path uses reserved directory %q; rename it", src, BackupDir)
		}
		if recorded[src] {
			return nil
		}
		host, err := s.hostPathFor(tree, src)
		if err != nil {
			return err
		}
		if s.copyHost(host) && !d.Type().IsRegular() {
			return fmt.Errorf("%s: not a regular file (files at this path are copied, never linked)", src)
		}
		changes = append(changes, Change{'+', host, src})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("scanning %s of %q: %w", s.Subdir, module, err)
	}
	return changes, nil
}
