// Package nofollow writes without changing what a link at the name leads to.
//
// The daemon uses it for its own files and directories in a gate, a run's admin
// folder and its evidence directory.
package nofollow

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// ReplaceFile writes content to a new file beside path and renames it over
// that name. A link at the name is replaced, not written through.
func ReplaceFile(path string, content []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	// Gone already once the rename has happened.
	defer os.Remove(tmpPath)
	_, err = tmp.Write(content)
	if err == nil {
		err = tmp.Chmod(mode)
	}
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

// OpenDir is Open for a directory that is made, with its parents, when it is
// missing.
func OpenDir(path string) (*os.Root, error) {
	if err := os.MkdirAll(path, 0o755); err != nil {
		return nil, err
	}
	return Open(path)
}

// Open opens the directory at path. It refuses a path whose last element is not
// a directory of its own. The parents are the caller's to trust.
func Open(path string) (*os.Root, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	return openSame(info, path, func() (*os.Root, error) { return os.OpenRoot(path) })
}

// Subdir is OpenDir for the directory name directly inside dir.
func Subdir(dir *os.Root, name string) (*os.Root, error) {
	if err := dir.Mkdir(name, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	info, err := dir.Lstat(name)
	if err != nil {
		return nil, err
	}
	return openSame(info, filepath.Join(dir.Name(), name), func() (*os.Root, error) { return dir.OpenRoot(name) })
}

// openSame opens a directory and checks that it is the one info describes, so
// that nothing put at its name in between is used instead.
func openSame(info fs.FileInfo, path string, open func() (*os.Root, error)) (*os.Root, error) {
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory of its own", path)
	}
	root, err := open()
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err == nil && !os.SameFile(info, opened) {
		err = fmt.Errorf("%s changed while it was opened", path)
	}
	if err != nil {
		root.Close()
		return nil, err
	}
	return root, nil
}

// Append adds data to the end of the file name in dir, making the file when it
// is missing. It refuses anything at the name but a regular file.
func Append(dir *os.Root, name string, data []byte, mode os.FileMode) error {
	f, err := openToAppend(dir, name, mode)
	if errors.Is(err, fs.ErrExist) {
		// Another writer made the file in between.
		f, err = openToAppend(dir, name, mode)
	}
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}

func openToAppend(dir *os.Root, name string, mode os.FileMode) (*os.File, error) {
	info, err := dir.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		// O_EXCL makes a new file or nothing.
		return dir.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filepath.Join(dir.Name(), name))
	}
	f, err := dir.OpenFile(name, os.O_APPEND|os.O_WRONLY, mode)
	if err != nil {
		return nil, err
	}
	opened, err := f.Stat()
	if err == nil && !os.SameFile(info, opened) {
		err = fmt.Errorf("%s changed while it was opened", filepath.Join(dir.Name(), name))
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
