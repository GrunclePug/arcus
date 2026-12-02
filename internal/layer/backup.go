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
	"unsafe"

	"github.com/grunclepug/arcus/internal/atomicfile"
)

const atRemovedir = 0x200 // Linux AT_REMOVEDIR for unlinkat(2)

func rmdirAt(dirfd int, name string) error {
	p, err := syscall.BytePtrFromString(name)
	if err != nil {
		return err
	}
	_, _, errno := syscall.Syscall(syscall.SYS_UNLINKAT, uintptr(dirfd), uintptr(unsafe.Pointer(p)), atRemovedir)
	if errno != 0 {
		return errno
	}
	return nil
}

const (
	// BackupDir is the hidden folder placed beside managed files to group their
	// backups and forced -f asides: <dir>/.arcus/<file>/<tag>[.N].
	BackupDir = ".arcus"
	// ForeignTag names files moved aside by -f when modified after activation.
	ForeignTag = "foreign"
)

func backupRoot(host string) string {
	return filepath.Join(filepath.Dir(host), BackupDir)
}

func backupBucket(host string) string {
	return filepath.Join(filepath.Dir(host), BackupDir, filepath.Base(host))
}

func backupPath(host, tag string) string {
	return filepath.Join(backupBucket(host), tag)
}

func hasBackupDirComponent(rel string) bool {
	return slices.Contains(strings.Split(filepath.ToSlash(filepath.Clean(rel)), "/"), BackupDir)
}

// parseBackupPath extracts the base tag (without any trailing .<N> collision
// suffix) and layout from a recorded backup path for host. It handles both the
// grouped layout (<dir>/.arcus/<base>/<tag>[.N]) and legacy sidecars
// (<host>.<tag>[.N]).
func parseBackupPath(host, backup string) (tag string, grouped bool, ok bool) {
	if rest, match := strings.CutPrefix(backup, backupBucket(host)+string(filepath.Separator)); match {
		if rest != "" && !strings.ContainsRune(rest, filepath.Separator) {
			if t := backupTag(rest); t != "" {
				return t, true, true
			}
		}
		return "", false, false
	}
	if rest, match := strings.CutPrefix(backup, host+"."); match {
		if rest != "" && !strings.ContainsRune(rest, filepath.Separator) {
			if t := backupTag(rest); t != "" {
				return t, false, true
			}
		}
	}
	return "", false, false
}

// retagBackupBase returns the candidate base path for retagging backup to
// newName, preserving whichever layout (grouped or legacy sidecar) backup uses.
func retagBackupBase(host, backup, newName string) string {
	if _, grouped, ok := parseBackupPath(host, backup); ok && grouped {
		return backupPath(host, newName)
	}
	return host + "." + newName
}

// isLegacyForeignAside reports whether path is a legacy -f aside for host:
// either <host>.arcus-foreign[.N] or a buried <host>.<tag>[.N].arcus-foreign[.N].
func isLegacyForeignAside(host, path string, tags map[string]bool) bool {
	rest, ok := strings.CutPrefix(path, host+".")
	if !ok || rest == "" || strings.ContainsRune(rest, filepath.Separator) {
		return false
	}
	base := backupTag(rest)
	if base == "arcus-foreign" {
		return true
	}
	if prefix, ok := strings.CutSuffix(base, ".arcus-foreign"); ok && prefix != "" {
		t := backupTag(prefix)
		return t != "" && tags[t]
	}
	return false
}

// checkBackupDirs verifies that <dir>/.arcus and <dir>/.arcus/<base> for host,
// if present, are real directories (never files or symlinks). When checkOwner
// is true (mutating system-half paths), existing directories must also be
// owned by the effective uid and not group- or world-writable. Absent
// directories are allowed. A symlink obstruction is returned as symlinkDir so
// callers can group it with parentLink hits.
func (s *Stacker) checkBackupDirs(host string, checkOwner bool) (symlinkDir string, err error) {
	for i, dir := range []string{backupRoot(host), backupBucket(host)} {
		info, lerr := os.Lstat(dir)
		if lerr != nil {
			if errors.Is(lerr, iofs.ErrNotExist) || (i == 0 && errors.Is(lerr, syscall.ENOTDIR)) {
				return "", nil
			}
			if errors.Is(lerr, syscall.ENOTDIR) {
				return "", fmt.Errorf("%s is not a directory; arcus keeps backups there", filepath.Dir(dir))
			}
			return "", fmt.Errorf("inspecting %s: %w", dir, lerr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return dir, nil
		}
		if !info.IsDir() {
			return "", fmt.Errorf("%s is not a directory; arcus keeps backups there", dir)
		}
		if checkOwner {
			if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid != uint32(os.Geteuid()) {
				return "", fmt.Errorf("%s is owned by uid %d, expected %d", dir, st.Uid, os.Geteuid())
			}
			if info.Mode().Perm()&0o022 != 0 {
				return "", fmt.Errorf("%s has mode %04o (group/world writable)", dir, info.Mode().Perm())
			}
		}
	}
	return "", nil
}

// ensureBackupDir lazily creates <dir>/.arcus and <dir>/.arcus/<base> right
// before moving a file into the bucket. Newly created directories use a
// no-follow directory descriptor so chmod and chown cannot follow a swapped
// symlink: permissions match the host parent with group/other write stripped
// ((parentPerm & 0o755) | 0o700), and when running as root in the system half
// the parent's gid (never uid) is inherited. Parent directories are fsynced.
func (s *Stacker) ensureBackupDir(host string) error {
	parent := filepath.Dir(host)
	var parentInfo os.FileInfo
	var err error
	if parent == filepath.Clean(s.Target) {
		parentInfo, err = os.Stat(parent)
	} else {
		parentInfo, err = os.Lstat(parent)
	}
	if err != nil {
		return fmt.Errorf("inspecting %q: %w", parent, err)
	}
	if !parentInfo.IsDir() {
		return fmt.Errorf("%s is not a directory", parent)
	}
	if s.Copy {
		if msg, uerr := s.unsafeSystemAncestor(host); msg != "" {
			return errors.New(msg)
		} else if uerr != nil {
			return uerr
		}
	}
	wantMode := (parentInfo.Mode().Perm() & 0o755) | 0o700
	parentGID := -1
	if s.Copy && os.Geteuid() == 0 {
		if st, ok := parentInfo.Sys().(*syscall.Stat_t); ok {
			parentGID = int(st.Gid)
		}
	}

	ensureOne := func(dir string) (bool, error) {
		created := false
		if err := os.Mkdir(dir, 0o700); err == nil {
			created = true
		} else if !errors.Is(err, iofs.ErrExist) {
			return false, fmt.Errorf("creating backup directory %q: %w", dir, err)
		}
		f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			if errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) {
				return created, fmt.Errorf("backup directory %q is not a real directory: %w", dir, err)
			}
			return created, fmt.Errorf("opening backup directory %q: %w", dir, err)
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			return created, fmt.Errorf("inspecting backup directory %q: %w", dir, err)
		}
		if !fi.IsDir() {
			return created, fmt.Errorf("%s is not a directory; arcus keeps backups there", dir)
		}
		if created {
			if parentGID >= 0 {
				if err := f.Chown(-1, parentGID); err != nil {
					return true, fmt.Errorf("setting group on %q: %w", dir, err)
				}
			}
			if err := f.Chmod(wantMode); err != nil {
				return true, fmt.Errorf("setting permissions on %q: %w", dir, err)
			}
			if err := atomicfile.SyncDir(filepath.Dir(dir)); err != nil {
				return true, err
			}
			s.crashPoint()
			return true, nil
		}
		if s.Copy {
			if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Uid != uint32(os.Geteuid()) {
				return false, fmt.Errorf("%s is owned by uid %d, expected %d", dir, st.Uid, os.Geteuid())
			}
			if fi.Mode().Perm()&0o022 != 0 {
				return false, fmt.Errorf("%s has mode %04o (group/world writable)", dir, fi.Mode().Perm())
			}
		}
		return false, nil
	}

	root := backupRoot(host)
	rootCreated, err := ensureOne(root)
	if err != nil {
		if rootCreated {
			_ = syscall.Rmdir(root)
		}
		return err
	}
	bucket := backupBucket(host)
	bucketCreated, err := ensureOne(bucket)
	if err != nil {
		if bucketCreated {
			_ = syscall.Rmdir(bucket)
		}
		if rootCreated {
			_ = syscall.Rmdir(root)
			_ = atomicfile.SyncDir(parent)
		}
		return err
	}
	return nil
}

// pruneBackupDirs opportunistically removes empty <dir>/.arcus/<base> and
// <dir>/.arcus directories for host using no-follow directory descriptors and
// unlinkat(AT_REMOVEDIR), never following symlinks and never failing teardown.
func (s *Stacker) pruneBackupDirs(host string) {
	if dir, err := s.parentLink(host); dir != "" || err != nil {
		return
	}
	parent := filepath.Dir(host)
	flags := os.O_RDONLY | syscall.O_DIRECTORY
	if parent != filepath.Clean(s.Target) {
		flags |= syscall.O_NOFOLLOW
	}
	parentF, err := os.OpenFile(parent, flags, 0)
	if err != nil {
		return
	}
	defer parentF.Close()

	rootFD, err := syscall.Openat(int(parentF.Fd()), BackupDir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	rootF := os.NewFile(uintptr(rootFD), backupRoot(host))

	bucketErr := rmdirAt(int(rootF.Fd()), filepath.Base(host))
	switch {
	case bucketErr == nil:
		if serr := rootF.Sync(); serr != nil {
			s.Warn("syncing %s: %v", backupRoot(host), serr)
		}
		_ = rootF.Close()
		s.crashPoint()
	case errors.Is(bucketErr, syscall.ENOENT):
		_ = rootF.Close()
	case errors.Is(bucketErr, syscall.ENOTEMPTY), errors.Is(bucketErr, syscall.EEXIST), errors.Is(bucketErr, syscall.ENOTDIR):
		_ = rootF.Close()
		return
	default:
		_ = rootF.Close()
		s.Warn("pruning backup directory %s: %v", backupBucket(host), bucketErr)
		return
	}

	rootErr := rmdirAt(int(parentF.Fd()), BackupDir)
	switch {
	case rootErr == nil:
		if serr := parentF.Sync(); serr != nil {
			s.Warn("syncing %s: %v", parent, serr)
		}
		s.crashPoint()
	case errors.Is(rootErr, syscall.ENOENT), errors.Is(rootErr, syscall.ENOTEMPTY), errors.Is(rootErr, syscall.EEXIST), errors.Is(rootErr, syscall.ENOTDIR):
		return
	default:
		s.Warn("pruning backup directory %s: %v", backupRoot(host), rootErr)
	}
}

// buriedLoc returns the upper layer's Backup path holding e's displaced
// deployment, or "" if e is topmost or already spliced out.
func buriedLoc(e Entry, above []*Ledger) string {
	for _, a := range above {
		if a == nil {
			continue
		}
		if j := a.find(e.Host); j >= 0 {
			loc := a.Entries[j].Backup
			if e.Backup != "" && loc == e.Backup {
				return ""
			}
			return loc
		}
	}
	return ""
}

// checkEntryPaths verifies e.Host, e.Backup, and any buried deployment path
// (from above) have no symlinked ancestor and no non-directory obstructing
// .arcus or .arcus/<base> before planStep probes or opens them. When
// checkOwner is true (mutating system-half paths), existing backup directories
// must also be owned by the effective uid and not group- or world-writable.
func (s *Stacker) checkEntryPaths(e Entry, above []*Ledger, checkOwner bool) (linkDir, affected string, err error) {
	paths := []string{e.Host}
	if loc := buriedLoc(e, above); loc != "" {
		paths = append(paths, loc)
	}
	if e.Backup != "" {
		paths = append(paths, e.Backup)
	}
	groupedPath := ""
	for _, p := range paths {
		if dir, perr := s.parentLink(p); dir != "" {
			return dir, p, nil
		} else if perr != nil {
			return "", p, perr
		}
		if p != e.Host && groupedPath == "" {
			if _, grouped, ok := parseBackupPath(e.Host, p); ok && grouped {
				groupedPath = p
			}
		}
	}
	if groupedPath != "" {
		if dir, berr := s.checkBackupDirs(e.Host, checkOwner); dir != "" {
			return dir, groupedPath, nil
		} else if berr != nil {
			return "", groupedPath, berr
		}
	}
	return "", "", nil
}
