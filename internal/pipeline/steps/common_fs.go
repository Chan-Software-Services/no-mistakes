package steps

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/kunchenguid/no-mistakes/internal/nofollow"
)

// copyTarget is where a copy writes: the filesystem, or an *os.Root, which
// refuses a path that leaves it.
type copyTarget interface {
	MkdirAll(string, os.FileMode) error
	OpenFile(string, int, os.FileMode) (*os.File, error)
	Symlink(string, string) error
	Chmod(string, os.FileMode) error
}

// copySource is where a copy reads: the filesystem, or an *os.Root, which
// refuses a path that leaves it.
type copySource interface {
	Lstat(string) (os.FileInfo, error)
	Readlink(string) (string, error)
	Open(string) (*os.File, error)
}

type filesystem struct{}

func (filesystem) Lstat(path string) (os.FileInfo, error) { return os.Lstat(path) }
func (filesystem) Readlink(path string) (string, error)   { return os.Readlink(path) }
func (filesystem) Open(path string) (*os.File, error)     { return os.Open(path) }

func (filesystem) MkdirAll(path string, perm os.FileMode) error { return os.MkdirAll(path, perm) }
func (filesystem) Symlink(target, path string) error            { return os.Symlink(target, path) }
func (filesystem) Chmod(path string, mode os.FileMode) error    { return os.Chmod(path, mode) }
func (filesystem) OpenFile(path string, flag int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(path, flag, perm)
}

func copyDirContents(target copyTarget, source copySource, srcDir, dstDir string) error {
	dir, err := source.Open(srcDir)
	if err != nil {
		return err
	}
	entries, err := dir.ReadDir(-1)
	dir.Close()
	if err != nil {
		return err
	}
	for _, entry := range entries {
		srcPath := filepath.Join(srcDir, entry.Name())
		dstPath := filepath.Join(dstDir, entry.Name())
		if err := copyPath(target, source, srcPath, dstPath); err != nil {
			return err
		}
	}
	return nil
}

func copyPath(target copyTarget, source copySource, srcPath, dstPath string) error {
	info, err := source.Lstat(srcPath)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		link, err := source.Readlink(srcPath)
		if err != nil {
			return err
		}
		return target.Symlink(link, dstPath)
	}
	if info.IsDir() {
		if err := target.MkdirAll(dstPath, 0o700); err != nil {
			return err
		}
		if err := copyDirContents(target, source, srcPath, dstPath); err != nil {
			return err
		}
		return target.Chmod(dstPath, info.Mode().Perm())
	}
	// An open of a named pipe waits for its other end.
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file, a link or a folder", srcPath)
	}
	return copyFile(target, source, srcPath, dstPath, info.Mode().Perm())
}

func copyFile(target copyTarget, source copySource, srcPath, dstPath string, perm os.FileMode) error {
	src, err := source.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()
	return copyOpenFile(target, src, dstPath, perm)
}

func copyOpenFile(target copyTarget, src io.Reader, dstPath string, perm os.FileMode) error {
	dst, err := target.OpenFile(dstPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY|nofollow.NonBlock, perm)
	if err != nil {
		return err
	}
	defer dst.Close()

	if _, err := io.Copy(dst, src); err != nil {
		return err
	}
	return dst.Chmod(perm)
}
