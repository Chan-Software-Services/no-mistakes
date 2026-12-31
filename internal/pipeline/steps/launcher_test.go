//go:build unix

package steps

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/agent"
	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/launcher"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/scm"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// projectCommandKind is one kind of command a repository names, run by the
// step that runs it.
type projectCommandKind struct {
	name string
	// setup returns the context of a run whose config names command for this
	// kind, and the step call that runs it.
	setup func(t *testing.T, ag *mockAgent, command string) (*pipeline.StepContext, func() (*pipeline.StepOutcome, error))
}

func projectCommandKinds() []projectCommandKind {
	step := func(cmds func(string) config.Commands, s pipeline.Step) func(*testing.T, *mockAgent, string) (*pipeline.StepContext, func() (*pipeline.StepOutcome, error)) {
		return func(t *testing.T, ag *mockAgent, command string) (*pipeline.StepContext, func() (*pipeline.StepOutcome, error)) {
			dir, baseSHA, headSHA := setupGitRepo(t)
			sctx := newTestContext(t, ag, dir, baseSHA, headSHA, cmds(command))
			return sctx, func() (*pipeline.StepOutcome, error) { return s.Execute(sctx) }
		}
	}
	return []projectCommandKind{
		{name: "prepare", setup: func(t *testing.T, ag *mockAgent, command string) (*pipeline.StepContext, func() (*pipeline.StepOutcome, error)) {
			dir, baseSHA, headSHA := setupGitRepo(t)
			sctx := newPreparationTestContext(t, ag, dir, baseSHA, headSHA, config.Commands{Prepare: command})
			return sctx, func() (*pipeline.StepOutcome, error) { return nil, ensurePrepared(sctx, types.StepTest) }
		}},
		{name: "test", setup: step(func(c string) config.Commands { return config.Commands{Test: c} }, &TestStep{})},
		{name: "lint", setup: step(func(c string) config.Commands { return config.Commands{Lint: c} }, &LintStep{})},
		{name: "format", setup: func(t *testing.T, ag *mockAgent, command string) (*pipeline.StepContext, func() (*pipeline.StepOutcome, error)) {
			upstream := t.TempDir()
			gitCmd(t, upstream, "init", "--bare")
			dir, baseSHA, headSHA := setupGitRepo(t)
			gitCmd(t, dir, "remote", "add", "origin", upstream)
			gitCmd(t, dir, "push", "origin", "main", "feature")
			sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{Format: command})
			sctx.Repo.UpstreamURL = upstream
			sctx.Run.Branch = "refs/heads/feature"
			setupGateMirror(t, sctx)
			recordReviewApproval(t, sctx, headSHA)
			return sctx, func() (*pipeline.StepOutcome, error) { return (&PushStep{}).Execute(sctx) }
		}},
		{name: "repository gate", setup: func(t *testing.T, ag *mockAgent, command string) (*pipeline.StepContext, func() (*pipeline.StepOutcome, error)) {
			dir, baseSHA, headSHA := setupGitRepo(t)
			sctx := newTestContext(t, ag, dir, baseSHA, headSHA, config.Commands{})
			gate := &CustomGateStep{Gate: config.Gate{Name: "check", Command: command}}
			return sctx, func() (*pipeline.StepOutcome, error) { return gate.Execute(sctx) }
		}},
	}
}

// passingEvidenceAgent answers the Test step's evidence turn.
func passingEvidenceAgent() *mockAgent {
	return &mockAgent{name: "test", runFn: func(context.Context, agent.RunOpts) (*agent.Result, error) {
		return &agent.Result{Output: json.RawMessage(`{"findings":[],"summary":"","tested":["command"],"testing_summary":"Ran the configured command as its user does and it passed.","artifacts":[],"scenarios":[{"name":"user runs the configured command","result":"pass","live":true,"evidence":"it passed","reason":""}],"verdict":"go"}`)}, nil
	}}
}

// launched is one start a recording launcher was asked for.
type launched struct {
	dir   string
	token string
	words []string
}

// recordingLauncher is a command_launcher stand-in that notes what it was
// asked to start and then starts it. The returned function reads the notes.
func recordingLauncher(t *testing.T) (path string, records func() []launched) {
	t.Helper()
	log := t.TempDir()
	path = writeLauncher(t, "f=$(mktemp '"+log+"/XXXXXX')\n"+
		`printf '%s\0' "$(pwd -P)" "${GH_TOKEN-unset}" "$@" > "$f"`+"\n"+
		`exec "$@"`)
	return path, func() []launched {
		t.Helper()
		entries, err := os.ReadDir(log)
		if err != nil {
			t.Fatal(err)
		}
		var out []launched
		for _, entry := range entries {
			data, err := os.ReadFile(filepath.Join(log, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			fields := strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
			out = append(out, launched{dir: fields[0], token: fields[1], words: fields[2:]})
		}
		return out
	}
}

func writeLauncher(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "launch")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// markerCommand is a project command that leaves a file outside the worktree
// when it runs.
func markerCommand(t *testing.T) (command, marker string) {
	t.Helper()
	marker = filepath.Join(t.TempDir(), "ran")
	return "touch '" + marker + "'", marker
}

func TestEveryProjectCommandStartsThroughTheLauncher(t *testing.T) {
	t.Setenv("GH_TOKEN", "planted-token")
	for _, kind := range projectCommandKinds() {
		t.Run(kind.name, func(t *testing.T) {
			launch, records := recordingLauncher(t)
			command, marker := markerCommand(t)
			sctx, run := kind.setup(t, passingEvidenceAgent(), command)
			sctx.Config.CommandLauncher = launch

			if _, err := run(); err != nil {
				t.Fatalf("step: %v", err)
			}
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("the command did not run: %v", err)
			}

			starts := slices.DeleteFunc(records(), func(l launched) bool {
				return !strings.Contains(l.words[len(l.words)-1], command)
			})
			if len(starts) != 1 {
				t.Fatalf("starts of the command through the launcher = %d, want 1", len(starts))
			}
			got := starts[0]
			if got.words[0] != "sh" {
				t.Errorf("launched words = %q, want the shell that runs the command", got.words)
			}
			want, err := filepath.EvalSymlinks(sctx.WorkDir)
			if err != nil {
				t.Fatal(err)
			}
			if got.dir != want {
				t.Errorf("launched in %s, want the worktree %s", got.dir, want)
			}
			if got.token != "unset" {
				t.Errorf("GH_TOKEN behind the launcher = %q, want it removed", got.token)
			}
		})
	}
}

func TestMissingLauncherRefusesEveryProjectCommand(t *testing.T) {
	for _, kind := range projectCommandKinds() {
		t.Run(kind.name, func(t *testing.T) {
			missing := filepath.Join(t.TempDir(), "missing-launcher")
			command, marker := markerCommand(t)
			ag := passingEvidenceAgent()
			sctx, run := kind.setup(t, ag, command)
			sctx.Config.CommandLauncher = missing

			outcome, err := run()
			var refused *launcher.RefusedError
			if !errors.As(err, &refused) {
				t.Fatalf("step error = %v, want the launcher's refusal", err)
			}
			for _, want := range []string{"command_launcher", missing} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %q", err, want)
				}
			}
			if outcome != nil {
				t.Errorf("outcome = %+v, want no finding", outcome)
			}
			if len(ag.calls) != 0 {
				t.Errorf("agent calls = %d, want none", len(ag.calls))
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Errorf("the command ran without the launcher: %v", err)
			}
		})
	}
}

func TestRefusedLauncherIsNotACommandFailure(t *testing.T) {
	const line = "launch: no run owns this directory"
	launch := writeLauncher(t, "echo '"+line+"' >&2\nexit 125")
	for _, kind := range projectCommandKinds() {
		if kind.name != "test" && kind.name != "lint" {
			continue
		}
		t.Run(kind.name, func(t *testing.T) {
			command, marker := markerCommand(t)
			ag := passingEvidenceAgent()
			sctx, run := kind.setup(t, ag, command)
			sctx.Config.CommandLauncher = launch

			outcome, err := run()
			if err == nil || !strings.Contains(err.Error(), "exit status 125: "+line) {
				t.Fatalf("step error = %v, want the launcher's line", err)
			}
			if outcome != nil {
				t.Errorf("outcome = %+v, want no finding", outcome)
			}
			if len(ag.calls) != 0 {
				t.Errorf("agent calls = %d, want none", len(ag.calls))
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Errorf("the command ran: %v", err)
			}
		})
	}
}

// Provider CLIs need the logins the launcher keeps from project commands, so
// no step starts them through it.
func TestProviderCLIsDoNotStartThroughTheLauncher(t *testing.T) {
	dir, baseSHA, headSHA := setupGitRepo(t)
	launch, records := recordingLauncher(t)
	binDir := t.TempDir()
	log := filepath.Join(t.TempDir(), "clis")
	for _, name := range []string{"gh", "az"} {
		script := "#!/bin/sh\n" + `echo "${0##*/} $GH_TOKEN $AZURE_CONFIG_DIR" >> '` + log + "'\n"
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	sctx := newTestContext(t, &mockAgent{name: "test"}, dir, baseSHA, headSHA, config.Commands{})
	sctx.Config.CommandLauncher = launch
	sctx.Env = []string{
		"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"GH_TOKEN=planted-token",
		"AZURE_CONFIG_DIR=/planted/azure",
	}
	for _, host := range []struct {
		provider scm.Provider
		upstream string
	}{
		{scm.ProviderGitHub, "https://github.com/owner/repo.git"},
		{scm.ProviderAzureDevOps, "https://dev.azure.com/org/project/_git/repo"},
	} {
		sctx.Repo.UpstreamURL = host.upstream
		built, reason := buildHost(sctx, host.provider)
		if built == nil {
			t.Fatalf("%s host: %s", host.provider, reason)
		}
		if err := built.Available(sctx.Ctx); err != nil {
			t.Fatalf("%s host: %v", host.provider, err)
		}
	}

	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	// Azure DevOps asks twice: for its extension, then for the login.
	want := "gh planted-token /planted/azure\n" + strings.Repeat("az planted-token /planted/azure\n", 2)
	if string(data) != want {
		t.Errorf("CLI starts = %q, want %q", data, want)
	}
	if got := records(); len(got) != 0 {
		t.Errorf("started through the launcher: %+v", got)
	}
}

// The steps' git in the worktree is a project command to the launcher, and
// their git in the gate keeps its login.
func TestStepGitStartsThroughTheLauncherOnlyInTheWorktree(t *testing.T) {
	t.Setenv("GH_TOKEN", "planted-token")
	dir, baseSHA, headSHA := setupGitRepo(t)
	launch, records := recordingLauncher(t)
	sctx := newTestContext(t, &mockAgent{name: "test"}, dir, baseSHA, headSHA, config.Commands{})
	gate := setupGateMirror(t, sctx)
	sctx.Config.CommandLauncher = launch
	// An alias that prints the login git itself was started with.
	const alias = `!printf %s "${GH_TOKEN-unset}"`
	gitCmd(t, dir, "config", "alias.login", alias)
	gitCmd(t, gate, "config", "alias.login", alias)
	below := filepath.Join(dir, "below")
	if err := os.Mkdir(below, 0o755); err != nil {
		t.Fatal(err)
	}

	for name, call := range map[string]struct {
		run      func() (string, error)
		token    string
		launched bool
	}{
		"stepGitRun":         {func() (string, error) { return stepGitRun(sctx, "login") }, "unset", true},
		"below the worktree": {func() (string, error) { return stepGitRunRawIn(sctx, below, "login") }, "unset", true},
		"stepGateGitRun":     {func() (string, error) { return stepGateGitRun(sctx, "login") }, "planted-token", false},
	} {
		before := len(records())
		got, err := call.run()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := strings.TrimSpace(got); got != call.token {
			t.Errorf("%s: GH_TOKEN seen by git = %q, want %q", name, got, call.token)
		}
		if launched := len(records()) > before; launched != call.launched {
			t.Errorf("%s: started through the launcher = %v, want %v", name, launched, call.launched)
		}
	}
}

func TestStepGitRefusesRemoteGitInTheWorktreeOfAGatedRun(t *testing.T) {
	dir, baseSHA, headSHA := setupGitRepo(t)
	sctx := newTestContext(t, &mockAgent{name: "test"}, dir, baseSHA, headSHA, config.Commands{})
	upstream := t.TempDir()
	gitCmd(t, upstream, "init", "--bare")
	gitCmd(t, dir, "remote", "set-url", "origin", upstream)
	setupGateMirror(t, sctx)

	const want = "git ls-remote reaches a remote and must run in the gate repository, not in a run's worktree"
	if _, err := stepGitRun(sctx, "ls-remote", "origin"); err == nil || err.Error() != want {
		t.Errorf("in the worktree: error = %v, want %q", err, want)
	}
	if _, err := stepGateGitRun(sctx, "ls-remote", "origin"); err != nil {
		t.Errorf("in the gate: %v", err)
	}
}

// A launcher that starts nothing is not git answering with a failure.
func TestStepGitLauncherRefusalIsNotAnExitStatusAnswer(t *testing.T) {
	dir, baseSHA, headSHA := setupGitRepo(t)
	sctx := newTestContext(t, &mockAgent{name: "test"}, dir, baseSHA, headSHA, config.Commands{})
	sctx.Config.CommandLauncher = writeLauncher(t, "echo 'launch: no' >&2\nexit 125")

	_, err := stepGitRun(sctx, "merge-base", "--is-ancestor", headSHA, baseSHA)
	var refused *launcher.RefusedError
	var exit *exec.ExitError
	if !errors.As(err, &refused) || errors.As(err, &exit) {
		t.Fatalf("error = %v, want the launcher's refusal and no exit status", err)
	}
	if !strings.Contains(err.Error(), "launch: no") {
		t.Errorf("error %q does not carry the launcher's line", err)
	}
}

// setupLinkedSubmodulePath returns a repository whose head registers the
// submodule path "link", a link to a throwaway repository outside it.
func setupLinkedSubmodulePath(t *testing.T) (dir, baseSHA, headSHA, outside string) {
	t.Helper()
	dir, baseSHA, _ = setupGitRepo(t)
	outside = t.TempDir()
	gitCmd(t, outside, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(outside, "tracked.txt"), []byte("outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, outside, "add", "tracked.txt")
	gitCmd(t, outside, "commit", "-m", "outside")
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	modules := "[submodule \"link\"]\n\tpath = link\n\turl = ./link\n"
	if err := os.WriteFile(filepath.Join(dir, ".gitmodules"), []byte(modules), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, dir, "add", ".gitmodules", "link")
	gitCmd(t, dir, "commit", "-m", "add link")
	return dir, baseSHA, gitCmd(t, dir, "rev-parse", "HEAD"), outside
}

func TestEnsurePrepared_RefusesASubmodulePathThatResolvesOutsideTheWorktree(t *testing.T) {
	for _, launched := range []bool{false, true} {
		t.Run(fmt.Sprintf("launcher=%t", launched), func(t *testing.T) {
			dir, baseSHA, headSHA, outside := setupLinkedSubmodulePath(t)
			tracked := filepath.Join(outside, "tracked.txt")
			sctx := newPreparationTestContext(t, nil, dir, baseSHA, headSHA, config.Commands{Prepare: "echo changed >> '" + tracked + "'"})
			sctx.Shared = &pipeline.RunShared{}
			if launched {
				launch, _ := recordingLauncher(t)
				sctx.Config.CommandLauncher = launch
				sctx.Ctx = launcher.WithRun(sctx.Ctx, launcher.Run{Dir: dir, Path: launch})
			}
			trace := filepath.Join(t.TempDir(), "trace")
			t.Setenv("GIT_TRACE2_EVENT", trace)

			err := ensurePrepared(sctx, types.StepTest)
			if err == nil || !strings.Contains(err.Error(), "outside the worktree") {
				t.Errorf("ensurePrepared = %v, want the submodule path refused", err)
			}
			if got := readFile(t, tracked); got != "outside\n" {
				t.Errorf("outside file = %q, want it as before", got)
			}
			realOutside, err := filepath.EvalSymlinks(outside)
			if err != nil {
				t.Fatal(err)
			}
			traced := readFile(t, trace)
			if !strings.Contains(traced, `"event":"def_repo"`) {
				t.Fatalf("the trace names no repository: %s", traced)
			}
			if strings.Contains(traced, `"worktree":"`+realOutside+`"`) {
				t.Error("git started in the repository outside the worktree")
			}
		})
	}
}

func TestStepGitRedactsTheLaunchersReason(t *testing.T) {
	dir, baseSHA, headSHA := setupGitRepo(t)
	sctx := newTestContext(t, &mockAgent{name: "test"}, dir, baseSHA, headSHA, config.Commands{})
	sctx.Config.CommandLauncher = writeLauncher(t, "echo 'refused https://user:secret@host/x' >&2\nexit 125")

	_, err := stepGitRunRawIn(sctx, dir, "status")
	if !errors.Is(err, launcher.ErrNotStarted) || !strings.Contains(err.Error(), "@host/x") {
		t.Fatalf("status error = %v, want the launcher's refusal with its reason", err)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Errorf("status error = %v, want the URL's login redacted", err)
	}
}
