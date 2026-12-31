package steps

import (
	"io"
	"os"
	"path/filepath"
)

// copyTarget is where a copy writes: the filesystem, or an *os.Root, which
// refuses a path that leaves it.
type copyTarget interface {
	MkdirAll(string, os.FileMode) error
	OpenFile(string, int, os.FileMode) (*os.File, error)
	Symlink(string, string) error
	Chmod(string, os.FileMode) error
}

type filesystem struct{}

func (filesystem) MkdirAll(path string, perm os.FileMode) error { return os.MkdirAll(path, perm) }
func (filesystem) Symlink(target, path string) error            { return os.Symlink(target, path) }
func (filesystem) Chmod(path string, mode os.FileMode) error    { return os.Chmod(path, mode) }
func (filesystem) OpenFile(path string, flag int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(path, flag, perm)
}

func copyDirContents(target copyTarget, srcDir, dstDir string) error {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		srcPath := filepath.Join(srcDir, entry.Name())
		dstPath := filepath.Join(dstDir, entry.Name())
		if err := copyPath(target, srcPath, dstPath); err != nil {
			return err
		}
	}
	return nil
}

func copyPath(target copyTarget, srcPath, dstPath string) error {
	info, err := os.Lstat(srcPath)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		link, err := os.Readlink(srcPath)
		if err != nil {
			return err
		}
		return target.Symlink(link, dstPath)
	}
	if info.IsDir() {
		if err := target.MkdirAll(dstPath, 0o700); err != nil {
			return err
		}
		if err := copyDirContents(target, srcPath, dstPath); err != nil {
			return err
		}
		return target.Chmod(dstPath, info.Mode().Perm())
	}
	return copyFile(target, srcPath, dstPath, info.Mode().Perm())
}

func copyFile(target copyTarget, srcPath, dstPath string, perm os.FileMode) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()

	dst, err := target.OpenFile(dstPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	defer dst.Close()

	if _, err := io.Copy(dst, src); err != nil {
		return err
	}
	return dst.Chmod(perm)
}
