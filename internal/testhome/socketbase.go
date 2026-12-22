package testhome

import (
	"os"
	"path/filepath"
	"runtime"
)

// maxSocketBase is the longest base a Unix socket's path still fits under:
// macOS takes 103 bytes, and 50 are kept for what a test makes under the base,
// the longest socket path there being e2edaemon's 46
// (/nmh-<10 digits>/nm-e2e-interrupt/nmhome/socket).
// macOS's default TMPDIR takes 56 once resolved, so it does not fit.
const maxSocketBase = 103 - 50

// SocketBase is the directory a test makes a daemon's NM_HOME in: the system
// temporary directory, so a run confined to writing in its own TMPDIR can, or
// /tmp when that one is too long for a daemon's Unix socket.
func SocketBase() string {
	return socketBase(runtime.GOOS, os.TempDir())
}

func socketBase(goos, tmp string) string {
	if goos == "windows" {
		return tmp
	}
	// A daemon may bind the resolved path, which is longer on macOS
	// (/var is /private/var).
	resolved, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		resolved = tmp
	}
	if max(len(tmp), len(resolved)) > maxSocketBase {
		return "/tmp"
	}
	return tmp
}
