package layer

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"github.com/grunclepug/arcus/internal/module"
	"github.com/grunclepug/rig/atomicfile"
)

// access(2) mode bits; the syscall package does not export them on Linux.
const (
	accessW = 0x2
	accessX = 0x1
)

// walkTree walks a module tree like filepath.WalkDir but never enters a
// Python bytecode cache. Python writes __pycache__ next to a module's scripts
// whenever they run from the tree (a test, a hook importing a sibling);
// deployed, it would churn on every run and its stale links break removals
// once the source moves.
func walkTree(tree string, fn iofs.WalkDirFunc) error {
	return filepath.WalkDir(tree, func(path string, d iofs.DirEntry, err error) error {
		if err == nil && path != tree {
			if module.HasUnsafeChars(d.Name()) {
				return fmt.Errorf("%q: path contains non-printable or invalid UTF-8 characters; rename it", path)
			}
			if d.IsDir() && d.Name() == "__pycache__" {
				return filepath.SkipDir
			}
		}
		return fn(path, d, err)
	})
}

// inTree reports whether src lies strictly inside tree and returns its
// relative path.
func inTree(tree, src string) (string, bool) {
	if tree == "" {
		return "", false
	}
	rel, err := filepath.Rel(tree, src)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

// inCache reports whether e lies inside a Python bytecode cache: a directory
// walkTree skips. The host path relative to the target is the path within the
// module tree.
func (s *Stacker) inCache(e Entry) bool {
	rel, _ := filepath.Rel(s.Target, e.Host)
	return slices.Contains(strings.Split(filepath.ToSlash(filepath.Dir(rel)), "/"), "__pycache__")
}

// cacheEntry reports whether e is a home-half link to a Python bytecode cache
// file (<module>.<tag>[.opt-N].pyc), which ledgers written before 0.8.2 can
// hold. It agrees with inCache for every reachable layout, because Python never
// nests cache directories: e.Src's parent lies inside the module tree or is the
// tree itself (home or system).
func cacheEntry(e Entry) bool {
	stem, ok := strings.CutSuffix(filepath.Base(e.Src), ".pyc")
	tag := strings.LastIndexByte(stem, '.') // the module name may itself hold dots
	return e.Kind == KindLink && filepath.Base(filepath.Dir(e.Src)) == "__pycache__" &&
		ok && tag > 0 && tag < len(stem)-1
}

// isPyc reports whether path is a regular file laid out like a CPython
// bytecode cache: a magic number ending in \r\n, a flags word importlib
// accepts (at most 3), 8 bytes of source stamp, then a marshalled code object
// ('c', with or without the ref flag). Lookup or read errors are returned so
// unreadable files aren't misclassified.
func isPyc(path string) (bool, error) {
	f, info, err := openNoFollow(path)
	if err != nil {
		if isAbsent(err) || errors.Is(err, syscall.ELOOP) {
			return false, nil
		}
		return false, err
	}
	defer f.Close()
	if !info.Mode().IsRegular() {
		return false, nil
	}
	var h [17]byte
	if _, err := io.ReadFull(f, h[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return false, nil
		}
		return false, err
	}
	return h[2] == '\r' && h[3] == '\n' && binary.LittleEndian.Uint32(h[4:8]) <= 3 && h[16]&^0x80 == 'c', nil
}

// isAbsent reports whether err proves nothing exists at the path: either it
// is not found, or an ancestor is not a directory.
func isAbsent(err error) bool {
	return errors.Is(err, iofs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

func statExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if err == nil {
		return true, nil
	}
	if isAbsent(err) {
		return false, nil
	}
	return false, err
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// isWithin reports whether path is root or lies beneath it.
func isWithin(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// VerifyWritePrivilege checks that the nearest existing ancestor directory of
// path is a directory this process can create entries in. Unlike checking the
// immediate parent, this accepts targets whose parent directories do not exist
// yet and will be created during activation.
func VerifyWritePrivilege(path string) error {
	dir := filepath.Dir(path)
	for {
		info, err := os.Stat(dir)
		if err == nil {
			if !info.IsDir() {
				return fmt.Errorf("cannot place %q: ancestor %q is not a directory", path, dir)
			}
			if err := syscall.Access(dir, accessW|accessX); err != nil {
				return fmt.Errorf("insufficient privilege to write into %q: %w", dir, err)
			}
			return nil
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

// missingDirs returns the ancestors of dir (inclusive) that do not exist yet,
// shallowest first, i.e. the directories MkdirAll(dir) would create.
func missingDirs(dir string) ([]string, error) {
	var missing []string
	for {
		ok, err := statExists(dir)
		if err != nil {
			return nil, fmt.Errorf("inspecting %q: %w", dir, err)
		}
		if ok {
			break
		}
		missing = append([]string{dir}, missing...)
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return missing, nil
}

// MkdirAll creates dir and its missing parents with mode 0755, but .ssh and
// .gnupg with 0700, as ssh and gpg create them: neither tightens a directory
// that exists, and gpg warns about one that others can read.
func MkdirAll(dir string) error {
	if parent := filepath.Dir(dir); parent != dir && !exists(dir) {
		if err := MkdirAll(parent); err != nil {
			return err
		}
	}
	mode := os.FileMode(0o755)
	if base := filepath.Base(dir); base == ".ssh" || base == ".gnupg" {
		mode = 0o700
	}
	return os.MkdirAll(dir, mode)
}

// uniquePath returns base if it is free (not on disk and not in reserved),
// otherwise base.1, base.2, ...
func uniquePath(base string, reserved map[string]bool) (string, error) {
	for i := 0; ; i++ {
		candidate := base
		if i > 0 {
			candidate = fmt.Sprintf("%s.%d", base, i)
		}
		if reserved[candidate] {
			continue
		}
		ok, err := statExists(candidate)
		if err != nil {
			return "", fmt.Errorf("checking %q: %w", candidate, err)
		}
		if !ok {
			return candidate, nil
		}
	}
}

func hashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func openNoFollow(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

// openNoFollowInTree opens rel below tree without following symlinks at tree,
// any intermediate directory, or the leaf, and without blocking on FIFOs.
func openNoFollowInTree(tree, rel string) (*os.File, os.FileInfo, error) {
	clean := filepath.Clean(rel)
	if clean == "" || clean == "." || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return nil, nil, fmt.Errorf("invalid relative path %q in %s", rel, tree)
	}
	dirfd, err := syscall.Open(tree, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, &os.PathError{Op: "open", Path: tree, Err: err}
	}
	parts := strings.Split(filepath.ToSlash(clean), "/")
	cur := tree
	for _, part := range parts[:len(parts)-1] {
		cur = filepath.Join(cur, part)
		next, oerr := syscall.Openat(dirfd, part, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		syscall.Close(dirfd)
		if oerr != nil {
			return nil, nil, &os.PathError{Op: "open", Path: cur, Err: oerr}
		}
		dirfd = next
	}
	leaf := parts[len(parts)-1]
	full := filepath.Join(cur, leaf)
	fd, err := syscall.Openat(dirfd, leaf, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	syscall.Close(dirfd)
	if err != nil {
		return nil, nil, &os.PathError{Op: "open", Path: full, Err: err}
	}
	f := os.NewFile(uintptr(fd), full)
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

func hashFile(path string) (string, error) {
	f, info, err := openNoFollow(path)
	if err != nil {
		return "", fmt.Errorf("opening %q: %w", path, err)
	}
	defer f.Close()
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%q is not a regular file", path)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("hashing %q: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// copyMode is the mode a system file is deployed with: 0755 if the module
// file is executable by anyone, 0644 otherwise. It never depends on the
// user's umask and never carries write bits for group or others.
func copyMode(src os.FileMode) string {
	if src&0o111 != 0 {
		return "0755"
	}
	return "0644"
}

func parseMode(mode string) (os.FileMode, error) {
	m, err := strconv.ParseUint(mode, 8, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid mode %q: %w", mode, err)
	}
	return os.FileMode(m), nil
}

// Deployed reports whether at still holds what arcus put there for a ledger entry,
// a copy with the same mode and owner. at is its path, or the backup of the layer
// that covers it. It doesn't if arcus can't tell.
func (s *Stacker) Deployed(e Entry, at string) bool {
	if mine, err := owns(e, at); err != nil || !mine {
		return false
	}
	if e.Kind != KindCopy {
		return true
	}
	drift, _ := s.attrDrift(e, at)
	return drift == ""
}

// owns reports whether loc currently holds exactly the deployment described by e.
// Lookup or read errors are returned so unreadable files aren't treated as
// foreign or absent.
func owns(e Entry, loc string) (bool, error) {
	info, err := os.Lstat(loc)
	if err != nil {
		if isAbsent(err) {
			return false, nil
		}
		return false, err
	}
	switch e.Kind {
	case KindLink:
		if info.Mode()&os.ModeSymlink == 0 {
			return false, nil
		}
		target, err := os.Readlink(loc)
		if err != nil {
			if isAbsent(err) {
				return false, nil
			}
			return false, err
		}
		return target == e.Src, nil
	case KindCopy:
		if !info.Mode().IsRegular() {
			return false, nil
		}
		sum, err := hashFile(loc)
		if err != nil {
			if isAbsent(err) {
				return false, nil
			}
			return false, err
		}
		return sum == e.SHA256, nil
	}
	return false, nil
}

// renameDurable renames and fsyncs both parent directories.
func renameDurable(from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return err
	}
	if err := atomicfile.SyncDir(filepath.Dir(to)); err != nil {
		return err
	}
	if filepath.Dir(from) != filepath.Dir(to) {
		return atomicfile.SyncDir(filepath.Dir(from))
	}
	return nil
}

func removeDurable(path string) error {
	if err := os.Remove(path); err != nil {
		return err
	}
	return atomicfile.SyncDir(filepath.Dir(path))
}

const (
	oTmpfile        = 0o20000000 | syscall.O_DIRECTORY // Linux O_TMPFILE for open(2)
	atFdcwd         = -0x64                            // Linux AT_FDCWD for linkat(2)
	atSymlinkFollow = 0x400                            // Linux AT_SYMLINK_FOLLOW for linkat(2)
)

// createCopy writes a new file at path, whose directory must exist. The file
// has no name until it is complete, so a run that is cut short leaves
// nothing behind, and linking it in refuses to replace a file that appeared
// at path. Where the file system has no unnamed files (NFS, for one), it gets
// a temporary name, which a crash can leave behind.
func (s *Stacker) createCopy(path string, data []byte, mode os.FileMode, uid, gid int) error {
	dir := filepath.Dir(path)
	f, err := os.OpenFile(dir, os.O_WRONLY|oTmpfile, 0o600)
	if errors.Is(err, syscall.EOPNOTSUPP) {
		if f, err = os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp"); err == nil {
			defer os.Remove(f.Name())
		}
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Chown(uid, gid); err != nil {
		return err
	}
	if err := f.Chmod(mode); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	s.crashPoint()
	if err := linkFile(f, path); err != nil {
		return err
	}
	// Again, now that it has a name: btrfs doesn't log a file without one.
	if err := f.Sync(); err != nil {
		return err
	}
	return atomicfile.SyncDir(dir)
}

// linkFile gives the open file f, which may have no name yet, the name path.
// It never replaces anything.
func linkFile(f *os.File, path string) error {
	from := fmt.Sprintf("/proc/self/fd/%d", f.Fd())
	oldp, err := syscall.BytePtrFromString(from)
	if err != nil {
		return err
	}
	newp, err := syscall.BytePtrFromString(path)
	if err != nil {
		return err
	}
	cwd := atFdcwd
	_, _, errno := syscall.Syscall6(syscall.SYS_LINKAT, uintptr(cwd), uintptr(unsafe.Pointer(oldp)),
		uintptr(cwd), uintptr(unsafe.Pointer(newp)), atSymlinkFollow, 0)
	if errno != 0 {
		return &os.LinkError{Op: "link", Old: from, New: path, Err: errno}
	}
	return nil
}

// symlinkReplace points the symlink at link to target. The new link is made
// beside it and renamed over it, so link never goes missing. If a run is cut
// short in between, repeating it finds a link to target there and uses that
// one. Anything else in the way isn't arcus's: it stays, and the next free
// name is taken.
func (s *Stacker) symlinkReplace(target, link string) error {
	tmp := link + ".arcus-tmp"
	for i := 1; ; i++ {
		err := os.Symlink(target, tmp)
		if err == nil {
			break
		}
		if !errors.Is(err, iofs.ErrExist) {
			return err
		}
		if left, err := os.Readlink(tmp); err == nil && left == target {
			break
		}
		tmp = fmt.Sprintf("%s.arcus-tmp.%d", link, i)
	}
	s.crashPoint()
	if err := renameDurable(tmp, link); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
