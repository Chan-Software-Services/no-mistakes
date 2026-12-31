//go:build unix

package git

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/launcher"
	"github.com/kunchenguid/no-mistakes/internal/runenv"
)

// launched is one start the recording launcher saw.
type launched struct {
	dir   string
	token string // GH_TOKEN, "unset" when the start had none
	words []string
}

func (l launched) String() string {
	return strings.Join(l.words, " ") + " in " + l.dir
}

// recordingLauncher writes a stand-in launcher that records every start to a
// file of its own and then runs the command it was given.
func recordingLauncher(t *testing.T) (string, func() []launched) {
	t.Helper()
	records := t.TempDir()
	path := writeStandIn(t, "launcher", `f=$(mktemp '`+records+`/start.XXXXXX') || exit 125
printf '%s\0' "$(pwd -P)" "${GH_TOKEN-unset}" "$@" > "$f"
exec "$@"
`)
	return path, func() []launched {
		t.Helper()
		files, err := filepath.Glob(filepath.Join(records, "start.*"))
		if err != nil {
			t.Fatal(err)
		}
		var starts []launched
		for _, file := range files {
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			fields := strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
			starts = append(starts, launched{dir: fields[0], token: fields[1], words: fields[2:]})
		}
		return starts
	}
}

func writeStandIn(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func startedWith(starts []launched, dir string, words ...string) bool {
	return slices.ContainsFunc(starts, func(s launched) bool {
		if s.dir != dir {
			return false
		}
		for _, word := range words {
			if !slices.Contains(s.words, word) {
				return false
			}
		}
		return true
	})
}

// runWorktree is a gate, a worktree of it and the user's checkout the gate was
// pushed from, all in real paths.
type runWorktree struct {
	gate, wt, checkout string
}

// context returns the context of the worktree's run.
func (w runWorktree) context(launcherPath string) context.Context {
	return launcher.WithRun(context.Background(), launcher.Run{Dir: w.wt, Path: launcherPath})
}

func newRunWorktree(t *testing.T, setup func(work string)) runWorktree {
	t.Helper()
	f := newBareWorktreeAddFixture(t, refFormatFiles, setup)
	return runWorktree{
		gate:     evalDir(t, f.repo),
		wt:       filepath.Join(evalDir(t, t.TempDir()), "run-1"),
		checkout: evalDir(t, initTestRepo(t)),
	}
}

func evalDir(t *testing.T, dir string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return real
}

func TestWorktreeGitStartsThroughTheLauncher(t *testing.T) {
	module := initTestRepo(t)
	w := newRunWorktree(t, func(work string) {
		run(t, work, "git", "-c", "protocol.file.allow=always", "submodule", "add", module, "module")
	})
	path, records := recordingLauncher(t)
	ctx := WithEnvironment(w.context(path), runenv.Overlay{Set: map[string]string{"GH_TOKEN": "planted"}})

	if err := WorktreeAdd(ctx, w.gate, w.wt, "main"); err != nil {
		t.Fatalf("WorktreeAdd: %v", err)
	}
	if !startedWith(records(), w.wt, "git", "reset", "--hard") {
		t.Errorf("WorktreeAdd's checkout is not in the record: %v", records())
	}

	run(t, w.wt, "git", "-c", "protocol.file.allow=always", "submodule", "update", "--init")
	submodule := filepath.Join(w.wt, "module")
	if _, err := Run(ctx, w.wt, "status", "--porcelain"); err != nil {
		t.Fatalf("status: %v", err)
	}
	if _, err := Run(ctx, submodule, "log", "-1", "--format=%s"); err != nil {
		t.Fatalf("log in the submodule: %v", err)
	}
	if detached, err := IsDetachedHEAD(ctx, w.wt); err != nil || !detached {
		t.Errorf("IsDetachedHEAD = %v, %v, want true", detached, err)
	}
	if exists, err := RefExists(ctx, w.wt, "refs/heads/absent"); err != nil || exists {
		t.Errorf("RefExists of an absent ref = %v, %v, want false", exists, err)
	}
	for _, want := range []struct {
		dir   string
		words []string
	}{
		{w.wt, []string{"git", "status", "--porcelain"}},
		{submodule, []string{"git", "log", "-1"}},
		{w.wt, []string{"git", "symbolic-ref", "HEAD"}},
		{w.wt, []string{"git", "rev-parse", "refs/heads/absent^{commit}"}},
	} {
		if !startedWith(records(), want.dir, want.words...) {
			t.Errorf("%v in %s is not in the record: %v", want.words, want.dir, records())
		}
	}
	for _, start := range records() {
		if start.token != "unset" {
			t.Errorf("%s had GH_TOKEN %q", start, start.token)
		}
	}

	before := len(records())
	for _, dir := range []string{w.gate, w.checkout} {
		if _, err := Run(ctx, dir, "rev-parse", "HEAD"); err != nil {
			t.Fatalf("rev-parse in %s: %v", dir, err)
		}
	}
	if got := records(); len(got) != before {
		t.Errorf("git outside the worktree is in the record: %v", got)
	}
}

func TestRemoteGitIsRefusedInARunWorktree(t *testing.T) {
	w := newRunWorktree(t, nil)
	if err := WorktreeAdd(context.Background(), w.gate, w.wt, "main"); err != nil {
		t.Fatalf("WorktreeAdd: %v", err)
	}
	below := filepath.Join(w.wt, "below")
	if err := os.Mkdir(below, 0o755); err != nil {
		t.Fatal(err)
	}
	path, records := recordingLauncher(t)

	commands := []struct {
		subcommand string
		args       []string
	}{
		{"fetch", []string{"fetch", "origin"}},
		{"pull", []string{"pull"}},
		{"push", []string{"push", "origin", "HEAD"}},
		{"ls-remote", []string{"ls-remote", "origin"}},
		{"clone", []string{"clone", w.checkout, "copy"}},
		{"fetch", []string{"-c", "x.y=z", "fetch", "origin"}},
		{"push", []string{"-C", ".", "--no-pager", "push"}},
	}
	for _, launcherPath := range []string{"", path} {
		ctx := w.context(launcherPath)
		for _, command := range commands {
			want := "git " + command.subcommand + " reaches a remote and must run in the gate repository, not in a run's worktree"
			for _, dir := range []string{w.wt, below} {
				if _, err := Run(ctx, dir, command.args...); err == nil || err.Error() != want {
					t.Errorf("git %v in %s with launcher %q: err = %v, want %q", command.args, dir, launcherPath, err, want)
				}
			}
		}
		if _, err := Run(ctx, w.gate, "ls-remote", w.checkout); err != nil {
			t.Errorf("ls-remote in the gate: %v", err)
		}
	}
	if got := records(); len(got) != 0 {
		t.Errorf("a refused command started: %v", got)
	}
}

func TestRefuseRemoteInWorktreeReadsTheSubcommand(t *testing.T) {
	for _, args := range [][]string{
		{"log", "--grep", "push"},
		{"-c", "push", "status"},
		{"-C", "fetch", "status"},
		{"--git-dir", "push", "status"},
		{"config", "--get", "remote.origin.url"},
		{},
	} {
		if err := RefuseRemoteInWorktree(args); err != nil {
			t.Errorf("RefuseRemoteInWorktree(%q) = %v, want nil", args, err)
		}
	}
	// An option whose value is a word of its own comes before the subcommand.
	for _, option := range []string{"--git-dir", "--work-tree", "--namespace", "--config-env", "--attr-source", "--shallow-file", "--super-prefix"} {
		args := []string{option, "x", "fetch"}
		if err := RefuseRemoteInWorktree(args); err == nil {
			t.Errorf("RefuseRemoteInWorktree(%q) = nil, want a refusal", args)
		}
	}
}

func TestWorktreeGitRefusalIsNotAnExitStatusAnswer(t *testing.T) {
	w := newRunWorktree(t, nil)
	if err := WorktreeAdd(context.Background(), w.gate, w.wt, "main"); err != nil {
		t.Fatalf("WorktreeAdd: %v", err)
	}
	ctx := w.context(writeStandIn(t, "launcher", "echo 'no sandbox here' >&2\nexit 125\n"))

	_, ancestorErr := Run(ctx, w.wt, "merge-base", "--is-ancestor", "HEAD", "HEAD")
	_, refErr := RefExists(ctx, w.wt, "HEAD")
	_, detachedErr := IsDetachedHEAD(ctx, w.wt)
	for name, err := range map[string]error{"merge-base": ancestorErr, "RefExists": refErr, "IsDetachedHEAD": detachedErr} {
		var refused *launcher.RefusedError
		if !errors.As(err, &refused) {
			t.Errorf("%s: err = %v, want a *launcher.RefusedError", name, err)
			continue
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			t.Errorf("%s: the refusal is also an exit status: %v", name, err)
		}
		if !strings.Contains(refused.Reason, "no sandbox here") {
			t.Errorf("%s: reason = %q, want the launcher's last line", name, refused.Reason)
		}
	}
}

// sevenVariables are the variables a launcher must pass on to the program.
const sevenVariables = "PATH HOME PWD GIT_EDITOR GIT_SEQUENCE_EDITOR GIT_TERMINAL_PROMPT GIT_OPTIONAL_LOCKS"

func TestWorktreeGitWorksWithTheSevenVariables(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	environments := t.TempDir()
	recordingGit := writeStandIn(t, "git", `env > "$(mktemp '`+environments+`/git.XXXXXX')"
exec '`+realGit+`' "$@"
`)
	// Passes on the seven variables of the contract and nothing else, with the
	// recording git first on PATH.
	path := writeStandIn(t, "launcher", `n=$#
PATH='`+filepath.Dir(recordingGit)+`':$PATH
for v in `+sevenVariables+`; do
	eval "[ -n \"\${$v+set}\" ]" && eval "set -- \"\$@\" \"$v=\$$v\""
done
while [ "$n" -gt 0 ]; do
	set -- "$@" "$1"
	shift
	n=$((n - 1))
done
exec env -i "$@"
`)

	w := newRunWorktree(t, func(work string) {
		writeFile(t, filepath.Join(work, ".gitattributes"), "*.txt filter=mark\n")
		writeFile(t, filepath.Join(work, "filtered.txt"), "CLEAN\n")
	})
	home := t.TempDir()
	writeFile(t, filepath.Join(home, ".gitconfig"), `[user]
	name = Global Name
	email = global@example.com
[filter "mark"]
	clean = sed s/SMUDGED/CLEAN/
	smudge = sed s/CLEAN/SMUDGED/
`)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("GIT_EXAMPLE_TOKEN", "planted")
	ctx := w.context(path)
	mustRun := func(args ...string) string {
		t.Helper()
		out, err := Run(ctx, w.wt, args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return out
	}

	if err := WorktreeAdd(ctx, w.gate, w.wt, "main"); err != nil {
		t.Fatalf("WorktreeAdd: %v", err)
	}
	checkedOut, err := os.ReadFile(filepath.Join(w.wt, "filtered.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(checkedOut) != "SMUDGED\n" {
		t.Errorf("checked out %q, want it through the global smudge filter", checkedOut)
	}
	if status := mustRun("status", "--porcelain"); status != "" {
		t.Errorf("status = %q, want clean", status)
	}

	base := mustRun("rev-parse", "HEAD")
	writeFile(t, filepath.Join(w.wt, "filtered.txt"), "SMUDGED again\n")
	mustRun("commit", "-am", "ours")
	ours := mustRun("rev-parse", "HEAD")
	mustRun("checkout", "--quiet", "--detach", base)
	writeFile(t, filepath.Join(w.wt, "other"), "theirs\n")
	mustRun("add", "other")
	mustRun("commit", "-m", "theirs")
	mustRun("merge", "--no-ff", "--no-edit", ours)
	identities := mustRun("log", "-3", "--format=%an <%ae> %cn <%ce>")
	want := "Global Name <global@example.com> Global Name <global@example.com>"
	if identities != strings.Join([]string{want, want, want}, "\n") {
		t.Errorf("identities = %q, want the global name and email", identities)
	}

	recorded, err := filepath.Glob(filepath.Join(environments, "git.*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(recorded) == 0 {
		t.Fatal("the git behind the launcher recorded nothing")
	}
	for _, file := range recorded {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		environment := "\n" + string(data)
		for _, name := range strings.Fields(sevenVariables) {
			if !strings.Contains(environment, "\n"+name+"=") {
				t.Errorf("the git behind the launcher has no %s:%s", name, environment)
			}
		}
		if strings.Contains(environment, "GIT_EXAMPLE_TOKEN") {
			t.Errorf("the planted variable reached the git behind the launcher:%s", environment)
		}
	}
}

func TestWorktreeHead(t *testing.T) {
	for _, format := range []string{refFormatFiles, refFormatReftable} {
		t.Run(format, func(t *testing.T) {
			if format == refFormatReftable {
				skipWithoutReftable(t)
			}
			f := newWorktreeRemoveFixture(t, format)
			gitIn(t, f.wt, "commit", "--allow-empty", "-m", "only in the worktree")
			want := run(t, f.wt, "git", "rev-parse", "HEAD")

			// The gate answers: a launcher that starts nothing is not asked.
			ctx := launcher.WithRun(f.ctx, launcher.Run{Dir: f.wt, Path: filepath.Join(f.work, "no-launcher")})
			if got, err := WorktreeHead(ctx, f.bare, f.wt); err != nil || got != want {
				t.Fatalf("WorktreeHead = %q, %v, want %q", got, err, want)
			}

			other := filepath.Join(t.TempDir(), "run-2")
			if err := WorktreeAdd(f.ctx, f.bare, other, f.sha); err != nil {
				t.Fatalf("worktree add: %v", err)
			}
			gitFile, err := os.ReadFile(filepath.Join(other, ".git"))
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(f.wt, ".git"), string(gitFile))
			if got, err := WorktreeHead(f.ctx, f.bare, f.wt); !errors.Is(err, ErrNotLinkedWorktree) {
				t.Fatalf("WorktreeHead with another run's entry = %q, %v, want ErrNotLinkedWorktree", got, err)
			}
		})
	}
}

func TestWorktreeGitIsNotStartedWhereTheDirectoryResolvesOutsideTheWorktree(t *testing.T) {
	w := newRunWorktree(t, nil)
	path, records := recordingLauncher(t)
	ctx := w.context(path)
	if err := WorktreeAdd(ctx, w.gate, w.wt, "main"); err != nil {
		t.Fatalf("WorktreeAdd: %v", err)
	}
	outside := evalDir(t, initTestRepo(t))
	link := filepath.Join(w.wt, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	before := len(records())

	for _, dir := range []string{link, filepath.Join(link, "below")} {
		if _, err := Run(ctx, dir, "tag", "made"); !errors.Is(err, launcher.ErrNotStarted) {
			t.Errorf("git in %s: error = %v, want it not started", dir, err)
		}
	}
	if got := run(t, outside, "git", "tag", "--list"); got != "" {
		t.Errorf("git ran outside the worktree: tags = %q", got)
	}
	if got := records()[before:]; len(got) != 0 {
		t.Errorf("starts = %v, want none", got)
	}

	// With no launcher every git starts as it does outside a run.
	got, err := Run(w.context(""), link, "rev-parse", "--show-toplevel")
	if err != nil || got != outside {
		t.Errorf("git with no launcher = %q, %v, want %q", got, err, outside)
	}
}

func TestWorktreeGitRedactsTheLaunchersReason(t *testing.T) {
	w := newRunWorktree(t, nil)
	if err := WorktreeAdd(w.context(""), w.gate, w.wt, "main"); err != nil {
		t.Fatalf("WorktreeAdd: %v", err)
	}
	refusing := writeStandIn(t, "refusing", "echo 'refused https://user:secret@host/x' >&2\nexit 125\n")

	_, err := Run(w.context(refusing), w.wt, "status")
	if !errors.Is(err, launcher.ErrNotStarted) || !strings.Contains(err.Error(), "@host/x") {
		t.Fatalf("status error = %v, want the launcher's refusal with its reason", err)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Errorf("status error = %v, want the URL's login redacted", err)
	}
}
