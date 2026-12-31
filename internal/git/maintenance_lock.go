package git

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/nofollow"
)

// staleMaintenanceLockAge is how old objects/maintenance.lock must be before
// the runner removes it. It is git's own staleness bound for gc.pid (twelve
// hours): maintenance.lock holds no pid to check, so age is the only evidence
// that its owner is gone, and no real maintenance run lasts that long.
const staleMaintenanceLockAge = 12 * time.Hour

// maintenanceStartingCommands are the git subcommands whose finish can start
// auto-maintenance (measured on git 2.56.1). push is left out on purpose: its
// maintenance runs in the target repository, which the product's next fetch or
// merge there sweeps.
var maintenanceStartingCommands = map[string]bool{
	"am": true, "commit": true, "fetch": true, "merge": true, "pull": true, "rebase": true,
}

// clearStaleMaintenanceLock removes the repository's objects/maintenance.lock
// when it is a regular file more than staleMaintenanceLockAge old, before a
// git call that can start auto-maintenance. A maintenance child killed while
// it held the lock (by an earlier version of the runner, or one starved of the
// CPU for the whole detach grace) leaves the lock behind, and git then skips
// auto-maintenance in that repository without a word.
//
// It is best-effort healing: it returns nothing, never changes the call's
// result, starts no process (so a fake git in a test never sees an extra
// call) and does nothing when it cannot tell which repository the call is for.
func clearStaleMaintenanceLock(dir string, args []string, extraEnv []string) {
	gitDirArg, ok := maintenanceStartingSubcommand(args)
	if !ok {
		return
	}
	if os.Getenv("GIT_OBJECT_DIRECTORY") != "" {
		return
	}
	for _, kv := range extraEnv {
		if strings.HasPrefix(kv, "GIT_OBJECT_DIRECTORY=") {
			return
		}
	}
	commonDir, ok := resolveCommonDir(dir, gitDirArg)
	if !ok {
		return
	}
	lock := filepath.Join(commonDir, "objects", "maintenance.lock")
	fi, err := os.Lstat(lock)
	if err != nil || !fi.Mode().IsRegular() {
		return
	}
	if time.Since(fi.ModTime()) <= staleMaintenanceLockAge {
		return
	}
	// A failed removal (permissions, a concurrent removal) is ignored: the call
	// runs as it would have.
	_ = os.Remove(lock)
}

// maintenanceStartingSubcommand reports whether args name a git subcommand
// that can start auto-maintenance, and the --git-dir value given before it.
// Only two leading options are recognized: -c <name=value> and
// --git-dir=<path>. Any other leading option means no answer, since
// guessing its arity could misread the subcommand.
func maintenanceStartingSubcommand(args []string) (gitDir string, ok bool) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-c":
			if i+1 >= len(args) {
				return "", false
			}
			i++
		case strings.HasPrefix(arg, "--git-dir="):
			gitDir = strings.TrimPrefix(arg, "--git-dir=")
			if gitDir == "" {
				return "", false
			}
		case strings.HasPrefix(arg, "-"):
			return "", false
		default:
			return gitDir, maintenanceStartingCommands[arg]
		}
	}
	return "", false
}

// resolveCommonDir finds the repository's common git directory (the one that
// holds objects/) without starting git. gitDirArg is a --git-dir value, if
// the call carried one. Any step that fails or reads something unexpected
// reports false.
func resolveCommonDir(dir, gitDirArg string) (string, bool) {
	if dir == "" {
		return "", false
	}
	var gitDir string
	switch {
	case gitDirArg != "":
		gitDir = resolveRelative(dir, gitDirArg)
	case isBareGitDir(dir):
		gitDir = dir
	default:
		dotGit := filepath.Join(dir, ".git")
		fi, err := os.Lstat(dotGit)
		if err != nil {
			return "", false
		}
		switch {
		case fi.IsDir():
			gitDir = dotGit
		case fi.Mode().IsRegular():
			data, err := readUnlinked(dir, ".git")
			if err != nil {
				return "", false
			}
			line, _, _ := strings.Cut(string(data), "\n")
			target, found := strings.CutPrefix(strings.TrimSpace(line), "gitdir:")
			target = strings.TrimSpace(target)
			if !found || target == "" {
				return "", false
			}
			gitDir = resolveRelative(dir, target)
		default:
			return "", false
		}
	}
	if fi, err := os.Stat(gitDir); err != nil || !fi.IsDir() {
		return "", false
	}
	data, err := readUnlinked(gitDir, "commondir")
	if os.IsNotExist(err) {
		return gitDir, true
	}
	if err != nil {
		return "", false
	}
	common := strings.TrimSpace(string(data))
	if common == "" {
		return "", false
	}
	return resolveRelative(gitDir, common), true
}

// readUnlinked reads the file name in dir, refusing a link at name. dir itself
// may be reached through one.
func readUnlinked(dir, name string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	file, _, err := nofollow.OpenFile(root, name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(file)
}

func resolveRelative(base, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(base, path)
}
