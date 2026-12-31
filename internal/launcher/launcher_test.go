//go:build unix

package launcher

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// writeScript writes an executable shell script of the given body.
func writeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "launch")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// envLauncher is env(1) as a launcher: it starts what it is given and, unlike
// a shell, leaves the environment as it got it.
func envLauncher(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("env")
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func realPath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func TestWrap_StartsTheProgramThroughTheLauncher(t *testing.T) {
	log := t.TempDir()
	path := writeScript(t, `pwd -P >'`+log+`/dir'
printf '%s\0' "$@" >'`+log+`/words'
exec "$@"`)
	dir := t.TempDir()
	cmd := exec.Command("sh", "-c", `printf 'a b' && printf '%s' "$0"`, "c d")
	cmd.Dir = dir

	if err := (Run{Dir: dir, Path: path}).Wrap(cmd); err != nil {
		t.Fatal(err)
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}

	if string(out) != "a bc d" {
		t.Errorf("the program printed %q", out)
	}
	words, err := os.ReadFile(filepath.Join(log, "words"))
	if err != nil {
		t.Fatal(err)
	}
	want := "sh\x00-c\x00printf 'a b' && printf '%s' \"$0\"\x00c d\x00"
	if string(words) != want {
		t.Errorf("the launcher got %q, want %q", words, want)
	}
	started, err := os.ReadFile(filepath.Join(log, "dir"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(started)); got != realPath(t, dir) {
		t.Errorf("the launcher started in %q, want %q", got, dir)
	}
}

func TestWrap_GivesANilEnvironmentThePWDOfTheDirectory(t *testing.T) {
	t.Setenv("PWD", "/somewhere/else")
	dir := t.TempDir()
	cmd := exec.Command("env")
	cmd.Dir = dir

	if err := (Run{Dir: dir, Path: envLauncher(t)}).Wrap(cmd); err != nil {
		t.Fatal(err)
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if !slices.Contains(lines, "PWD="+dir) || slices.Contains(lines, "PWD=/somewhere/else") {
		t.Errorf("the program's environment has no PWD=%s:\n%s", dir, out)
	}
}

// listedLogins is every variable the launcher contract says is removed, by
// name or by prefix.
var listedLogins = []string{
	"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN",
	"COPILOT_GITHUB_TOKEN", "GITHUB_PERSONAL_ACCESS_TOKEN", "HOMEBREW_GITHUB_API_TOKEN",
	"GH_CONFIG_DIR", "GITLAB_TOKEN", "GITLAB_ACCESS_TOKEN", "OAUTH_TOKEN", "CI_JOB_TOKEN",
	"GLAB_CONFIG_DIR", "GITEA_TOKEN", "NO_MISTAKES_BITBUCKET_EMAIL",
	"NO_MISTAKES_BITBUCKET_API_TOKEN", "AZURE_CONFIG_DIR", "AZURE_DEVOPS_EXT_PAT",
	"SSH_AUTH_SOCK", "SSH_AGENT_PID", "SSH_ASKPASS", "GIT_ASKPASS", "GIT_SSH",
	"GIT_SSH_COMMAND", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT",
	"GITEA_SERVER_TOKEN", "GITEA_SERVER_URL", "FORGEJO_TOKEN", "FORGEJO_TOKEN_WORK",
	"GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0",
}

func TestWrap_RemovesLoginsFromTheProgramsEnvironment(t *testing.T) {
	ordinary := []string{"PATH=" + os.Getenv("PATH"), "HOME=/home/someone", "GH_TOKEN_FILE=kept", "MY_GITEA_SERVER=kept", "GIT_EDITOR=true"}
	env := append([]string{}, ordinary...)
	for _, name := range listedLogins {
		env = append(env, name+"=secret")
	}
	cmd := exec.Command("env")
	cmd.Env = env

	if err := (Run{Path: envLauncher(t)}).Wrap(cmd); err != nil {
		t.Fatal(err)
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}

	got := strings.Split(strings.TrimSpace(string(out)), "\n")
	if !slices.Equal(got, ordinary) {
		t.Errorf("the program's environment is\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(ordinary, "\n"))
	}
}

func TestWrap_WithoutAPathChangesNothing(t *testing.T) {
	cmd := exec.Command("sh", "-c", "true")
	path, args := cmd.Path, slices.Clone(cmd.Args)

	if err := (Run{Dir: t.TempDir()}).Wrap(cmd); err != nil {
		t.Fatal(err)
	}

	if cmd.Path != path || !slices.Equal(cmd.Args, args) || cmd.Env != nil {
		t.Errorf("Wrap changed the command: path %q, args %q, env %v", cmd.Path, cmd.Args, cmd.Env)
	}
}

// runWrapped wraps and runs a command the way its callers do: it returns what
// Wrap refused, else what Refusal made of the run's error.
func runWrapped(t *testing.T, path string, argv ...string) error {
	t.Helper()
	r := Run{Dir: t.TempDir(), Path: path}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = r.Dir
	if err := r.Wrap(cmd); err != nil {
		return err
	}
	out, err := cmd.CombinedOutput()
	return r.Refusal(cmd, err, string(out))
}

func TestRefusal_ALauncherThatStartedNothing(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	noBit := filepath.Join(t.TempDir(), "plain")
	if err := os.WriteFile(noBit, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	noInterpreter := filepath.Join(t.TempDir(), "launch")
	if err := os.WriteFile(noInterpreter, []byte("#!/nonexistent/interpreter\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	refuses := writeScript(t, "echo starting\necho 'no such run' >&2\necho >&2\nexit 125")
	silent := writeScript(t, "exit 125")

	for _, tc := range []struct{ name, path, reason string }{
		{"missing", missing, "no such file"},
		{"no execute bit", noBit, "not an executable file"},
		{"a directory", directory, "not an executable file"},
		{"a start error", noInterpreter, "fork/exec " + noInterpreter + ": no such file or directory"},
		{"exit 125", refuses, "exit status 125: no such run"},
		{"exit 125 with no output", silent, "exit status 125"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "ran")

			err := runWrapped(t, tc.path, "touch", marker)

			var refused *RefusedError
			if !errors.As(err, &refused) {
				t.Fatalf("err = %v, want a *RefusedError", err)
			}
			want := `command_launcher "` + tc.path + `" in the machine's global config did not start "touch": ` + tc.reason
			if err.Error() != want {
				t.Errorf("err = %q\nwant %q", err, want)
			}
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				t.Errorf("the refusal unwraps to the exit status %d, which a caller would take for the program's", exit.ExitCode())
			}
			if _, statErr := os.Stat(marker); !errors.Is(statErr, fs.ErrNotExist) {
				t.Errorf("the program ran: %v", statErr)
			}
		})
	}
}

func TestRefusal_LeavesTheProgramsOwnFailure(t *testing.T) {
	err := runWrapped(t, envLauncher(t), "sh", "-c", "exit 1")

	var exit *exec.ExitError
	var refused *RefusedError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || errors.As(err, &refused) {
		t.Fatalf("err = %v, want the program's exit status 1", err)
	}
}

func TestRefusal_LeavesACancelledStart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := Run{Path: envLauncher(t)}
	cmd := exec.CommandContext(ctx, "true")
	if err := r.Wrap(cmd); err != nil {
		t.Fatal(err)
	}

	if err := r.Refusal(cmd, cmd.Run(), ""); err != context.Canceled {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestRefusal_WithoutAPathChangesNothing(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 125")
	runErr := cmd.Run()

	if err := (Run{}).Refusal(cmd, runErr, "no"); err != runErr {
		t.Fatalf("err = %v, want the run's %v", err, runErr)
	}
}

func TestForDir_TheContextsRun(t *testing.T) {
	root := t.TempDir()
	worktree := filepath.Join(root, "run")
	below := filepath.Join(worktree, "sub", "module")
	beside := filepath.Join(root, "run-2")
	for _, dir := range []string{below, beside} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(worktree, link); err != nil {
		t.Fatal(err)
	}
	run := Run{Dir: worktree, Path: "/launch"}
	linked := Run{Dir: link, Path: "/launch"}

	for _, tc := range []struct {
		name string
		run  Run
		dir  string
		want bool
	}{
		{"the directory", run, worktree, true},
		{"one below it", run, below, true},
		{"one below it that does not exist", run, filepath.Join(worktree, "gone"), true},
		{"one above it", run, root, false},
		{"one beside it with the same prefix", run, beside, false},
		{"one reached by a symlink", run, filepath.Join(link, "sub"), true},
		{"a run registered by a symlink", linked, below, true},
		{"no directory", run, "", false},
		{"a run of no directory", Run{Path: "/launch"}, worktree, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := ForDir(WithRun(context.Background(), tc.run), tc.dir)

			want := Run{}
			if tc.want {
				want = tc.run
			}
			if err != nil || ok != tc.want || got != want {
				t.Fatalf("ForDir(%q) = %v, %v, %v; want %v, %v", tc.dir, got, ok, err, want, tc.want)
			}
		})
	}
}

func TestForDir_TheResolverAnswersForADirectoryTheContextHasNoRunFor(t *testing.T) {
	mine, theirs := t.TempDir(), t.TempDir()
	contexts := Run{Dir: mine, Path: "/context"}
	resolvers := Run{Dir: theirs, Path: "/resolver"}
	SetResolver(func(string) (Run, bool, error) { return resolvers, true, nil })
	t.Cleanup(func() { SetResolver(nil) })
	ctx := WithRun(context.Background(), contexts)

	for _, tc := range []struct {
		name string
		ctx  context.Context
		dir  string
		want Run
	}{
		{"the context's run before the resolver's", ctx, mine, contexts},
		{"a directory beside the context's run", ctx, theirs, resolvers},
		{"a context without a run", context.Background(), mine, resolvers},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := ForDir(tc.ctx, tc.dir)
			if err != nil || !ok || got != tc.want {
				t.Fatalf("ForDir(%q) = %v, %v, %v; want %v", tc.dir, got, ok, err, tc.want)
			}
		})
	}
}

func TestForDir_ReturnsTheResolversError(t *testing.T) {
	unknown := errors.New("the run's launcher is not known")
	SetResolver(func(string) (Run, bool, error) { return Run{}, false, unknown })
	t.Cleanup(func() { SetResolver(nil) })

	if _, _, err := ForDir(context.Background(), t.TempDir()); !errors.Is(err, unknown) {
		t.Fatalf("err = %v, want the resolver's", err)
	}
}

func TestForDir_APathThatChangesStillAnswersWithTheRunOrNothingStarts(t *testing.T) {
	root := t.TempDir()
	worktree, outside := filepath.Join(root, "run"), filepath.Join(root, "outside")
	below := filepath.Join(worktree, "sub")
	for _, dir := range []string{below, outside} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	spare, held := filepath.Join(root, "spare"), filepath.Join(root, "held")
	if err := os.Symlink(outside, spare); err != nil {
		t.Fatal(err)
	}
	run := Run{Dir: worktree, Path: "/launch"}
	SetResolver(func(string) (Run, bool, error) { return Run{}, false, nil })
	t.Cleanup(func() { SetResolver(nil) })
	ctx := WithRun(context.Background(), run)

	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
			}
			for _, move := range [][2]string{{below, held}, {spare, below}, {below, spare}, {held, below}} {
				if err := os.Rename(move[0], move[1]); err != nil {
					t.Error(err)
					return
				}
			}
		}
	}()
	defer func() {
		close(stop)
		<-stopped
	}()

	for range 5000 {
		got, ok, err := ForDir(ctx, below)
		if !errors.Is(err, ErrNotStarted) && (err != nil || !ok || got != run) {
			t.Fatalf("ForDir(%q) = %v, %v, %v; want the run or ErrNotStarted", below, got, ok, err)
		}
	}
}
