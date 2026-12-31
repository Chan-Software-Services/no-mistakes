package git

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/nofollow"
)

// forgeDirName names, in a gate, the repository that provider CLIs start in. It
// is the branch of that repository's HEAD too, a branch that no project has, so
// that no CLI reads a pull request out of the directory it starts in.
const forgeDirName = "no-mistakes-forge"

// ForgeDir is where a run's provider CLIs start when they must not start in its
// worktree: a repository inside gateDir, in the files format, that has nothing
// but the gate's origin. It makes the repository when it is not there, and
// gives it the gate's origin when the two differ. It refuses a link at either of
// the repository's directories. Calls at once are safe.
func ForgeDir(ctx context.Context, gateDir string) (string, error) {
	url, err := GetConfiguredRemoteURL(ctx, gateDir, "origin")
	if err != nil {
		return "", fmt.Errorf("read the gate's origin: %w", err)
	}
	dir := filepath.Join(gateDir, forgeDirName)
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		if err := makeForgeDir(ctx, dir, url); err != nil {
			return "", fmt.Errorf("make %s: %w", dir, err)
		}
	} else if err != nil {
		return "", err
	}
	if err := checkForgeDir(dir); err != nil {
		return "", err
	}
	config := filepath.Join(dir, ".git", "config")
	current, err := configFileValue(ctx, config, "remote.origin.url")
	if err != nil {
		return "", fmt.Errorf("read the origin of %s: %w", dir, err)
	}
	if current != url {
		if err := writeForgeConfig(ctx, config, url); err != nil {
			return "", fmt.Errorf("set the origin of %s: %w", dir, err)
		}
	}
	return dir, nil
}

// SweepForgeDir removes what a process that was killed in ForgeDir has left in
// gateDir: a repository that was still being made, and a config that was still
// being written. It refuses a link where ForgeDir does. No call of ForgeDir for
// gateDir may run at the same time.
func SweepForgeDir(gateDir string) error {
	var errs []error
	type leftover struct{ dir, prefix string }
	lefts := []leftover{{gateDir, forgeDirName + "-"}}
	forge := filepath.Join(gateDir, forgeDirName)
	if err := checkForgeDir(forge); err == nil {
		lefts = append(lefts, leftover{filepath.Join(forge, ".git"), "config-"})
	} else if !errors.Is(err, fs.ErrNotExist) {
		errs = append(errs, err)
	}
	for _, left := range lefts {
		entries, err := os.ReadDir(left.dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), left.prefix) {
				errs = append(errs, os.RemoveAll(filepath.Join(left.dir, entry.Name())))
			}
		}
	}
	return errors.Join(errs...)
}

// checkForgeDir refuses a forge repository at dir whose directory or .git
// directory is not a directory of its own.
func checkForgeDir(dir string) error {
	for _, path := range []string{dir, filepath.Join(dir, ".git")} {
		root, err := nofollow.Open(path)
		if err != nil {
			return err
		}
		_ = root.Close()
	}
	return nil
}

// makeForgeDir builds the repository under another name and renames it to dir,
// so that dir is never half made. The one that is there first is kept.
func makeForgeDir(ctx context.Context, dir, url string) error {
	building, err := os.MkdirTemp(filepath.Dir(dir), forgeDirName+"-*")
	if err != nil {
		return err
	}
	// After the rename nothing has this name any more.
	defer os.RemoveAll(building)

	gitDir := filepath.Join(building, ".git")
	for _, sub := range []string{"objects", "refs"} {
		if err := os.MkdirAll(filepath.Join(gitDir, sub), 0o755); err != nil {
			return err
		}
	}
	head := "ref: refs/heads/" + forgeDirName + "\n"
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte(head), 0o644); err != nil {
		return err
	}
	if err := writeForgeConfig(ctx, filepath.Join(gitDir, "config"), url); err != nil {
		return err
	}
	if err := os.Rename(building, dir); err != nil {
		if _, statErr := os.Stat(dir); statErr != nil {
			return err
		}
	}
	return nil
}

// writeForgeConfig puts the forge repository's whole config at path. It writes
// a file of its own and renames it, so that calls at once never wait on git's
// lock and no reader sees half a config.
func writeForgeConfig(ctx context.Context, path, url string) error {
	next, err := os.CreateTemp(filepath.Dir(path), "config-*")
	if err != nil {
		return err
	}
	defer os.Remove(next.Name())
	if err := next.Close(); err != nil {
		return err
	}
	for _, setting := range [][2]string{
		{"core.repositoryformatversion", "0"},
		{"core.bare", "false"},
		{"remote.origin.url", url},
	} {
		if _, err := Run(ctx, "", "config", "--file", next.Name(), setting[0], setting[1]); err != nil {
			return err
		}
	}
	return os.Rename(next.Name(), path)
}
