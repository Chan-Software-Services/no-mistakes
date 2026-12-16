//go:build linux

package git

import (
	"os"
	"runtime"
	"testing"

	"golang.org/x/sys/unix"
)

// pinToOneCPU confines the calling thread, and so every process it starts, to
// the first CPU of its current mask, so git's processes share a core with the
// test. The thread is locked and never unlocked: Go then ends it with the
// test's goroutine instead of reusing it with the narrowed mask. It does
// nothing when NM_GIT_LOCK_PROBE_UNPINNED=1.
func pinToOneCPU(t *testing.T) {
	t.Helper()
	if os.Getenv("NM_GIT_LOCK_PROBE_UNPINNED") == "1" {
		return
	}
	runtime.LockOSThread()
	var current unix.CPUSet
	if err := unix.SchedGetaffinity(0, &current); err != nil {
		t.Fatalf("read CPU affinity: %v", err)
	}
	for cpu := 0; cpu < len(current)*64; cpu++ {
		if current.IsSet(cpu) {
			var one unix.CPUSet
			one.Set(cpu)
			if err := unix.SchedSetaffinity(0, &one); err != nil {
				t.Fatalf("pin to CPU %d: %v", cpu, err)
			}
			return
		}
	}
	t.Fatal("CPU affinity mask is empty")
}
