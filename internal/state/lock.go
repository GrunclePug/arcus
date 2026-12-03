package state

import (
	"errors"
	"fmt"
	iofs "io/fs"
	"os"
	"syscall"
)

// ErrBusy is returned when another arcus process already holds the lock.
var ErrBusy = errors.New("another arcus process is running")

// Lock is an advisory flock(2) held on a half's lock file for the lifetime of
// a command. It serializes every read-modify-write of that half's state and
// ledgers across concurrent arcus processes. The kernel drops the lock if the
// process dies, so a crash can never leave a stale lock behind.
type Lock struct {
	f *os.File
}

// AcquireLock takes the lock without blocking. Read-only commands pass
// exclusive=false so that several of them may run at once. Lock files are
// owner-only (0600); if a shared lock's file doesn't exist yet, there is no
// state to protect and the returned lock is a no-op.
func AcquireLock(path string, exclusive bool) (*Lock, error) {
	var f *os.File
	var err error
	if exclusive {
		f, err = os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	} else {
		f, err = os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if errors.Is(err, iofs.ErrNotExist) {
			return &Lock{}, nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("opening lock file: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("inspecting lock file %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("lock file %s is not a regular file", path)
	}

	how := syscall.LOCK_SH
	if exclusive {
		how = syscall.LOCK_EX
	}
	if err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w (lock %s is held)", ErrBusy, path)
		}
		return nil, fmt.Errorf("locking %s: %w", path, err)
	}
	if exclusive && info.Mode().Perm() != 0o600 {
		if err := f.Chmod(0o600); err != nil {
			f.Close()
			return nil, fmt.Errorf("tightening lock file %s mode: %w", path, err)
		}
	}
	return &Lock{f: f}, nil
}

// File returns the open lock file, or nil for a no-op lock. A child that
// inherits it keeps the lock held while it runs.
func (l *Lock) File() *os.File { return l.f }

// Release drops the lock.
func (l *Lock) Release() error {
	if l.f == nil {
		return nil
	}
	defer l.f.Close()
	return syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
}
