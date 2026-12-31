// Package launcher is the one owner of how a program starts through the
// machine's command_launcher. The contract a launcher keeps is in the docs'
// global config reference.
package launcher

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
)

// RefusedExitCode is the status a launcher exits with when it started nothing.
const RefusedExitCode = 125

// ErrNotStarted is matched by an error that says a program did not start: the
// launcher started nothing, which launcher applies is not known, or the
// directory Leaves a run worktree path while a launcher is set.
var ErrNotStarted = errors.New("not started")

type unresolvedError struct{ error }

func (e unresolvedError) Unwrap() error        { return e.error }
func (e unresolvedError) Is(target error) bool { return target == ErrNotStarted }

// Run is a run's worktree and the launcher for programs started in it.
// An empty Path means programs start directly.
type Run struct{ Dir, Path string }

type runKey struct{}

// WithRun gives ForDir the run of the work ctx covers.
func WithRun(ctx context.Context, run Run) context.Context {
	return context.WithValue(ctx, runKey{}, run)
}

type resolver func(dir string) (Run, bool, error)

var fallback atomic.Pointer[resolver]

// SetResolver gives ForDir the answer for a directory the context has no run
// for. The daemon sets it once, before it touches a run's worktree.
func SetResolver(resolve func(dir string) (Run, bool, error)) {
	fallback.Store((*resolver)(&resolve))
}

// ForDir returns the run whose Dir is dir or above it: the context's, else the
// resolver's. An empty dir is no run's, whichever directory the process is in.
// An error is ErrNotStarted: dir's launcher is not known, or dir is written at
// or below the context's run, which has a launcher, and was not found to
// resolve inside it.
func ForDir(ctx context.Context, dir string) (Run, bool, error) {
	if dir == "" {
		return Run{}, false, nil
	}
	if run, ok := ctx.Value(runKey{}).(Run); ok {
		if within(dir, run.Dir) {
			return run, true, nil
		}
		// dir is resolved once: asking Leaves here would look again, and the
		// path may answer differently the second time.
		if _, written := WrittenBelow(dir, run.Dir); written && run.Path != "" {
			return Run{}, false, unresolvedError{LeavesError(dir, run.Dir)}
		}
	}
	if resolve := fallback.Load(); resolve != nil && *resolve != nil {
		run, inRun, err := (*resolve)(dir)
		if err != nil {
			return Run{}, false, unresolvedError{err}
		}
		return run, inRun, nil
	}
	return Run{}, false, nil
}

// within reports whether dir is root or below it, whichever symlinks either
// path goes through.
func within(dir, root string) bool {
	if dir == "" || root == "" {
		return false
	}
	rel, err := filepath.Rel(resolveExisting(root), resolveExisting(dir))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Leaves reports whether dir is written at or below root and resolves outside
// it. With a launcher, no program starts in such a directory, wrapped or not.
func Leaves(dir, root string) bool {
	_, written := WrittenBelow(dir, root)
	return written && !within(dir, root)
}

// LeavesError says why nothing starts in a dir that Leaves root.
func LeavesError(dir, root string) error {
	return fmt.Errorf("%s resolves outside %s, the run worktree path it is written below", dir, root)
}

// WrittenBelow returns the path from root to dir as the two are written, with
// no symlink resolved, and whether dir is root or below it that way.
func WrittenBelow(dir, root string) (string, bool) {
	if dir == "" || root == "" {
		return "", false
	}
	absDir, dirErr := filepath.Abs(dir)
	absRoot, rootErr := filepath.Abs(root)
	if dirErr != nil || rootErr != nil {
		return "", false
	}
	rel, err := filepath.Rel(absRoot, absDir)
	if err != nil || !filepath.IsLocal(rel) {
		return "", false
	}
	return rel, true
}

// resolveExisting resolves the symlinks of the longest part of path that exists, and
// keeps the rest as it is written.
func resolveExisting(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	parent := filepath.Dir(abs)
	if parent == abs {
		return abs
	}
	return filepath.Join(resolveExisting(parent), filepath.Base(abs))
}

// RefusedError says the launcher started nothing. It does not unwrap to the
// *exec.ExitError of a launcher that exited, so a caller never takes a refusal
// for the program's own failure.
type RefusedError struct {
	Launcher string
	Program  string
	Reason   string
}

func (e *RefusedError) Error() string {
	return fmt.Sprintf("command_launcher %q in the machine's global config did not start %q: %s", e.Launcher, e.Program, e.Reason)
}

// Is makes a refusal an ErrNotStarted.
func (e *RefusedError) Is(target error) bool { return target == ErrNotStarted }

// Wrap makes cmd start through the launcher, without the login variables.
// No-op without a Path. A launcher that is not an executable file is a
// *RefusedError.
func (r Run) Wrap(cmd *exec.Cmd) error {
	if r.Path == "" {
		return nil
	}
	info, err := os.Stat(r.Path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return r.refused(cmd.Args[0], "no such file")
	case err != nil:
		return r.refused(cmd.Args[0], err.Error())
	case !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0:
		return r.refused(cmd.Args[0], "not an executable file")
	}
	// Environ is what cmd would run with: for a nil Env that is the process
	// environment with PWD set to cmd.Dir, which os/exec adds to no other.
	cmd.Env = WithoutLogins(cmd.Environ())
	cmd.Args = append([]string{r.Path}, cmd.Args...)
	cmd.Path = r.Path
	return nil
}

// Refusal turns a failed start, or exit status 125, of a wrapped cmd into a
// *RefusedError; any other err is returned as it is. output is what cmd wrote,
// whose last line is the launcher's reason. No-op without a Path.
func (r Run) Refusal(cmd *exec.Cmd, err error, output string) error {
	if r.Path == "" || err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	// cmd.Args is the launcher and then the program, as Wrap left it.
	program := cmd.Args[1]
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		if cmd.Process != nil {
			return err
		}
		return r.refused(program, err.Error())
	}
	if exit.ExitCode() != RefusedExitCode {
		return err
	}
	reason := fmt.Sprintf("exit status %d", RefusedExitCode)
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if last := strings.TrimSpace(lines[len(lines)-1]); last != "" {
		reason += ": " + last
	}
	return r.refused(program, reason)
}

func (r Run) refused(program, reason string) error {
	return &RefusedError{Launcher: r.Path, Program: program, Reason: reason}
}

// loginVariables and loginPrefixes name the variables that carry a login. The
// list is best effort: the guard is the launcher's own list of the variables
// it passes on.
var loginVariables = []string{
	"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN",
	"COPILOT_GITHUB_TOKEN", "GITHUB_PERSONAL_ACCESS_TOKEN", "HOMEBREW_GITHUB_API_TOKEN",
	"GH_CONFIG_DIR", "GITLAB_TOKEN", "GITLAB_ACCESS_TOKEN", "OAUTH_TOKEN", "CI_JOB_TOKEN",
	"GLAB_CONFIG_DIR", "GITEA_TOKEN", "NO_MISTAKES_BITBUCKET_EMAIL",
	"NO_MISTAKES_BITBUCKET_API_TOKEN", "AZURE_CONFIG_DIR", "AZURE_DEVOPS_EXT_PAT",
	"SSH_AUTH_SOCK", "SSH_AGENT_PID", "SSH_ASKPASS", "GIT_ASKPASS", "GIT_SSH",
	"GIT_SSH_COMMAND", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT",
}

var loginPrefixes = []string{"GITEA_SERVER_", "FORGEJO_TOKEN", "GIT_CONFIG_KEY_", "GIT_CONFIG_VALUE_"}

// WithoutLogins is env without the variables that carry a login.
func WithoutLogins(env []string) []string {
	kept := make([]string, 0, len(env))
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if slices.Contains(loginVariables, name) || slices.ContainsFunc(loginPrefixes, func(prefix string) bool {
			return strings.HasPrefix(name, prefix)
		}) {
			continue
		}
		kept = append(kept, entry)
	}
	return kept
}
