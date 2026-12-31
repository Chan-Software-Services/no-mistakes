package git

import (
	"context"
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// exchangeDirs exchanges two directories in one step. Tests set it.
var exchangeDirs = func(a, b string) error {
	return unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE)
}

// syncTree writes everything below dir to disk, by syncing its file system.
// Tests set it.
var syncTree = func(_ context.Context, dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(unix.Syncfs(int(f.Fd())), f.Close())
}
