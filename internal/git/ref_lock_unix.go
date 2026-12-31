//go:build !windows

package git

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// tryGateRefLock takes the gate's ref lock if it is free, shared or exclusive.
// A directory that does not exist has nothing to lock. The system releases the
// lock of a holder that ends. A link at the lock's name is refused.
func tryGateRefLock(bareDir string, exclusive bool) (unlock func(), ok bool, err error) {
	file, err := os.OpenFile(filepath.Join(bareDir, gateRefLockName), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o644)
	if errors.Is(err, fs.ErrNotExist) {
		return func() {}, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("lock the gate's refs: %w", err)
	}
	kind := syscall.LOCK_SH
	if exclusive {
		kind = syscall.LOCK_EX
	}
	if err := syscall.Flock(int(file.Fd()), kind|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("lock the gate's refs: %w", err)
	}
	return func() {
		// Unlocked by name: a process being forked may still hold the file open.
		_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		_ = file.Close()
	}, true, nil
}
