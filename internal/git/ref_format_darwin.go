package git

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// exchangeDirs exchanges two directories in one step. Tests set it.
var exchangeDirs = func(a, b string) error {
	return unix.RenamexNp(a, b, unix.RENAME_SWAP)
}

// syncTree writes everything below dir to disk: each file and directory to the
// drive, then the drive's cache by the full sync of dir itself. Tests set it.
var syncTree = func(ctx context.Context, dir string) error {
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		if !entry.IsDir() && !entry.Type().IsRegular() {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		return errors.Join(unix.Fsync(int(f.Fd())), f.Close())
	})
	if err != nil {
		return err
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}
