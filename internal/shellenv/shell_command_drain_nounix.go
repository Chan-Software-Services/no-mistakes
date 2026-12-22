//go:build !unix

package shellenv

import (
	"os/exec"
	"time"
)

// detachGrace is zero off Unix: git there runs auto-maintenance in the
// foreground, and without process groups there is no group to drain, so
// OutputShellCommandAllowingDetach behaves as OutputShellCommand.
const detachGrace time.Duration = 0

// awaitGroupDetach is a no-op off Unix.
func awaitGroupDetach(cmd *exec.Cmd, grace time.Duration) {}
