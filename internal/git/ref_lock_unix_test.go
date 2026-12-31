//go:build !windows

package git

import (
	"os"
	"path/filepath"
	"testing"
)

// The ref lock is never made through a link at its name.
func TestTryGateRefLockRefusesALink(t *testing.T) {
	gate := t.TempDir()
	target := filepath.Join(t.TempDir(), "target")
	if err := os.Symlink(target, filepath.Join(gate, gateRefLockName)); err != nil {
		t.Fatal(err)
	}
	unlock, ok, err := tryGateRefLock(gate, false)
	if ok {
		unlock()
	}
	if err == nil {
		t.Error("the lock was taken through a link")
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Errorf("the link's target was made (lstat error %v)", err)
	}
}
