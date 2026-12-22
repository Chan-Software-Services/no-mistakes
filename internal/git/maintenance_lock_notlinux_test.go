//go:build unix && !linux

package git

import "testing"

// pinToOneCPU does nothing where there is no CPU affinity call to use: the
// reproduction runs unpinned.
func pinToOneCPU(t *testing.T) { t.Helper() }
