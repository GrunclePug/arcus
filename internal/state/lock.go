package state

import (
	"errors"
	"fmt"
	"os"

	"github.com/grunclepug/rig/flock"
)

// ErrBusy is returned when another arcus process already holds the lock.
var ErrBusy = errors.New("another arcus process is running")

// AcquireLock takes the half's advisory lock without blocking. A shared
// lock on a missing file is a no-op so read-only commands don't create state.
func AcquireLock(path string, exclusive bool) (*flock.Lock, error) {
	var lock *flock.Lock
	var err error
	if exclusive {
		lock, err = flock.Acquire(path)
	} else {
		lock, err = flock.AcquireShared(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
	}
	if errors.Is(err, flock.ErrBusy) {
		return nil, fmt.Errorf("%w (lock %s is held)", ErrBusy, path)
	}
	return lock, err
}
