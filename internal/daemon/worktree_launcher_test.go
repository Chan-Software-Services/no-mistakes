//go:build unix

package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/custody"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/gatecontext"
	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/launcher"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// standInLauncher writes a launcher that records the directory and the words of
// everything it starts, and returns a reader of those records.
func standInLauncher(t *testing.T) (string, func() []string) {
	t.Helper()
	records := t.TempDir()
	path := filepath.Join(t.TempDir(), "launcher")
	script := "#!/bin/sh\n" +
		"f=$(mktemp '" + records + "/start.XXXXXX') || exit 125\n" +
		"{ pwd -P; printf ' %s' \"$@\"; } > \"$f\"\n" +
		"exec \"$@\"\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path, func() []string {
		t.Helper()
		files, err := filepath.Glob(filepath.Join(records, "start.*"))
		if err != nil {
			t.Fatal(err)
		}
		var starts []string
		for _, file := range files {
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			starts = append(starts, string(data))
		}
		return starts
	}
}

// startedIn reports whether a record shows words started in dir. dir is compared
// as the launcher saw it, with its symlinks resolved, and may be gone by now.
func startedIn(starts []string, dir, words string) bool {
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	for _, start := range starts {
		at, command, _ := strings.Cut(start, "\n")
		if at == dir && strings.Contains(command+" ", " "+words+" ") {
			return true
		}
	}
	return false
}

func setCommandLauncher(t *testing.T, p *paths.Paths, path string) {
	t.Helper()
	data, err := os.ReadFile(p.ConfigFile())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	data = append(data, []byte("command_launcher: "+path+"\n")...)
	if err := os.WriteFile(p.ConfigFile(), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func breakGlobalConfig(t *testing.T, p *paths.Paths) {
	t.Helper()
	if err := os.WriteFile(p.ConfigFile(), []byte("command_launcher: [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// useRunWorktreeResolver gives git the resolver a started daemon sets.
func useRunWorktreeResolver(t *testing.T, p *paths.Paths, d *db.DB) {
	t.Helper()
	launcher.SetResolver(runWorktreeResolver(p, d))
	t.Cleanup(func() { launcher.SetResolver(nil) })
}

// addRunWorktree records a run in status at head and creates its worktree, in the
// default directory or below root.
func addRunWorktree(t *testing.T, p *paths.Paths, d *db.DB, repoID, head, root string, status types.RunStatus) (*db.Run, string) {
	t.Helper()
	run, err := d.InsertRun(repoID, "feature", head, head)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.UpdateRunStatus(run.ID, status); err != nil {
		t.Fatal(err)
	}
	dir := p.WorktreeDir(repoID, run.ID)
	if root != "" {
		dir = filepath.Join(root, run.ID)
		if err := d.SetRunWorktreeDir(run.ID, dir); err != nil {
			t.Fatal(err)
		}
	}
	if err := git.WorktreeAdd(context.Background(), p.RepoDir(repoID), dir, head); err != nil {
		t.Fatal(err)
	}
	return run, dir
}

// commitInWorktree adds a commit that no push has published.
func commitInWorktree(t *testing.T, dir string) string {
	t.Helper()
	gitCmd(t, dir, "config", "user.email", "test@test.com")
	gitCmd(t, dir, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(dir, "fix.txt"), []byte("fix\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "fix")
	return gitOutput(t, dir, "rev-parse", "HEAD")
}

func pushToManager(t *testing.T, m *RunManager, p *paths.Paths, repoID, head string) string {
	t.Helper()
	runID, err := m.HandlePushReceived(context.Background(), &ipc.PushReceivedParams{
		Gate: p.RepoDir(repoID),
		Ref:  "refs/heads/main",
		Old:  "0000000000000000000000000000000000000000",
		New:  head,
	})
	if err != nil {
		t.Fatal(err)
	}
	return runID
}

func waitUntilGone(t *testing.T, dir string) {
	t.Helper()
	deadline := time.Now().Add(waitLimit)
	for {
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s was not removed", dir)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func assertRecoveryRef(t *testing.T, p *paths.Paths, repoID, runID, head string) {
	t.Helper()
	got := gitOutput(t, p.RepoDir(repoID), "rev-parse", "--verify", custody.RecoveryRef(runID))
	if got != head {
		t.Fatalf("recovery ref holds %s, want %s", got, head)
	}
}

func TestWorktreeGitWithABareContextUsesTheLauncher(t *testing.T) {
	p, d := newTestDaemonHome(t)
	repo, head := setupTestGitRepo(t, p, d, "repo1")
	_, inDefault := addRunWorktree(t, p, d, repo.ID, head, "", types.RunRunning)
	_, elsewhere := addRunWorktree(t, p, d, repo.ID, head, t.TempDir(), types.RunRunning)
	below := filepath.Join(inDefault, "below")
	if err := os.Mkdir(below, 0o755); err != nil {
		t.Fatal(err)
	}
	path, records := standInLauncher(t)
	setCommandLauncher(t, p, path)
	useRunWorktreeResolver(t, p, d)
	ctx := context.Background()

	for _, dir := range []string{inDefault, elsewhere, below} {
		if _, err := git.Run(ctx, dir, "rev-parse", "HEAD"); err != nil {
			t.Fatal(err)
		}
		if !startedIn(records(), dir, "rev-parse HEAD") {
			t.Errorf("git in %s did not start through the launcher: %q", dir, records())
		}
	}

	before := len(records())
	for _, dir := range []string{p.RepoDir(repo.ID), repo.WorkingPath} {
		if _, err := git.Run(ctx, dir, "rev-parse", "HEAD"); err != nil {
			t.Fatal(err)
		}
	}
	if got := records()[before:]; len(got) != 0 {
		t.Errorf("git outside a run's worktree started through the launcher: %q", got)
	}

	breakGlobalConfig(t, p)
	for _, dir := range []string{inDefault, elsewhere} {
		if _, err := git.Run(ctx, dir, "rev-parse", "HEAD"); err == nil || !strings.Contains(err.Error(), "config") {
			t.Errorf("git in %s with an unreadable global config: error = %v, want the config's", dir, err)
		}
	}
	if _, err := git.Run(ctx, p.RepoDir(repo.ID), "rev-parse", "HEAD"); err != nil {
		t.Errorf("git in the gate with an unreadable global config: %v", err)
	}
}

// worktreeGitStep runs one git command in the run's worktree with the context a
// step is given.
type worktreeGitStep struct{ dirs chan<- string }

func (s *worktreeGitStep) Name() types.StepName { return types.StepReview }
func (s *worktreeGitStep) Execute(sctx *pipeline.StepContext) (*pipeline.StepOutcome, error) {
	if _, err := git.Run(sctx.Ctx, sctx.WorkDir, "rev-parse", "--show-toplevel"); err != nil {
		return nil, err
	}
	s.dirs <- sctx.WorkDir
	return &pipeline.StepOutcome{}, nil
}

// No daemon is started here, so no resolver stands in for a context that lost
// its run.
func TestRunStartAndStepGitStartThroughTheLauncher(t *testing.T) {
	p, d := newTestDaemonHome(t)
	repo, head := setupTestGitRepo(t, p, d, "repo1")
	path, records := standInLauncher(t)
	setCommandLauncher(t, p, path)
	dirs := make(chan string, 1)
	m := NewRunManager(d, p, func() []pipeline.Step { return []pipeline.Step{&worktreeGitStep{dirs: dirs}} })
	t.Cleanup(m.Shutdown)

	run := waitForRunTerminalState(t, d, pushToManager(t, m, p, repo.ID, head))
	if run.Status != types.RunCompleted {
		t.Fatalf("run status = %q", run.Status)
	}
	wt := <-dirs
	for _, words := range []string{"reset --hard", "rev-parse --show-toplevel"} {
		if !startedIn(records(), wt, words) {
			t.Errorf("git %s did not start through the launcher: %q", words, records())
		}
	}
}

func TestRecoveredRunGitStartsThroughTheLauncher(t *testing.T) {
	m, run, _ := gatePinFixture(t, "auto_fix:\n  review: 0\n", nil)
	path, records := standInLauncher(t)
	setCommandLauncher(t, m.paths, path)

	if _, err := m.prepareRecoveredRun(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	wt := m.paths.WorktreeDir(run.RepoID, run.ID)
	if !startedIn(records(), wt, "rev-parse --git-common-dir") {
		t.Errorf("a recovered run's git did not start through the launcher: %q", records())
	}
}

func TestStepDiffGitStartsThroughTheLauncher(t *testing.T) {
	m, runID := stepDiffFixture(t, "agent fix\n")
	path, records := standInLauncher(t)
	setCommandLauncher(t, m.paths, path)
	useRunWorktreeResolver(t, m.paths, m.db)

	diff, _, err := m.StepDiff(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diff, "agent fix") {
		t.Fatalf("diff = %q", diff)
	}
	if !strings.Contains(strings.Join(records(), "\n"), " diff ") {
		t.Errorf("the step diff's git did not start through the launcher: %q", records())
	}

	breakGlobalConfig(t, m.paths)
	if _, _, err := m.StepDiff(context.Background(), runID); err == nil {
		t.Error("StepDiff with an unreadable global config returned no error")
	}
}

// A run interrupted while monitoring CI has its worktree's head read at startup.
func TestDaemonResolvesTheLauncherBeforeRecovery(t *testing.T) {
	p, d := newTestDaemonHome(t)
	repo, head := setupTestGitRepo(t, p, d, "repo1")
	_, wt := addRunWorktree(t, p, d, repo.ID, head, "", types.RunCIMonitorInterrupted)
	resolved, err := filepath.EvalSymlinks(wt)
	if err != nil {
		t.Fatal(err)
	}
	path, records := standInLauncher(t)
	setCommandLauncher(t, p, path)

	runTestDaemon(t, p, d, func() []pipeline.Step { return nil })

	if !startedIn(records(), resolved, "rev-parse HEAD") {
		t.Errorf("recovery's git did not start through the launcher: %q", records())
	}
}

func TestCleanupKeepsInterruptedCIWorktreeWhenTheGlobalConfigCannotBeRead(t *testing.T) {
	p, d := newTestDaemonHome(t)
	repo, head := setupTestGitRepo(t, p, d, "repo1")
	run, wt := addRunWorktree(t, p, d, repo.ID, head, "", types.RunCIMonitorInterrupted)
	useRunWorktreeResolver(t, p, d)
	breakGlobalConfig(t, p)

	if skip, _ := skipWorktreeCleanup(context.Background(), d, run.ID, wt); !skip {
		t.Fatal("the cleanup would remove a worktree whose head it could not read")
	}
}

// loseLauncherStep commits in the run's worktree, removes the launcher, and then
// ends the run by an error or a panic.
type loseLauncherStep struct {
	launcher string
	panics   bool
	commits  chan<- [2]string // the worktree and the commit
}

func (s *loseLauncherStep) Name() types.StepName { return types.StepReview }
func (s *loseLauncherStep) Execute(sctx *pipeline.StepContext) (*pipeline.StepOutcome, error) {
	if err := os.WriteFile(filepath.Join(sctx.WorkDir, "fix.txt"), []byte("fix\n"), 0o644); err != nil {
		return nil, err
	}
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-m", "fix"}} {
		if _, err := git.Run(sctx.Ctx, sctx.WorkDir, args...); err != nil {
			return nil, err
		}
	}
	head, err := git.HeadSHA(sctx.Ctx, sctx.WorkDir)
	if err != nil {
		return nil, err
	}
	if err := os.Remove(s.launcher); err != nil {
		return nil, err
	}
	s.commits <- [2]string{sctx.WorkDir, head}
	if s.panics {
		panic("step panicked")
	}
	return nil, errors.New("step failed")
}

func TestTheLastHeadIsKeptWithoutTheLauncher(t *testing.T) {
	for name, panics := range map[string]bool{"after a step fails": false, "after a step panics": true} {
		t.Run(name, func(t *testing.T) {
			p, d := newTestDaemonHome(t)
			repo, head := setupTestGitRepo(t, p, d, "repo1")
			path, _ := standInLauncher(t)
			setCommandLauncher(t, p, path)
			commits := make(chan [2]string, 1)
			m := NewRunManager(d, p, func() []pipeline.Step {
				return []pipeline.Step{&loseLauncherStep{launcher: path, panics: panics, commits: commits}}
			})
			t.Cleanup(m.Shutdown)
			useRunWorktreeResolver(t, p, d)

			runID := pushToManager(t, m, p, repo.ID, head)
			run := waitForRunTerminalState(t, d, runID)
			if run.Status != types.RunFailed {
				t.Fatalf("run status = %q", run.Status)
			}
			made := <-commits
			waitUntilGone(t, made[0])
			assertRecoveryRef(t, p, repo.ID, runID, made[1])
		})
	}

	t.Run("at a daemon start", func(t *testing.T) {
		p, d := newTestDaemonHome(t)
		repo, head := setupTestGitRepo(t, p, d, "repo1")
		run, wt := addRunWorktree(t, p, d, repo.ID, head, "", types.RunRunning)
		commit := commitInWorktree(t, wt)
		setCommandLauncher(t, p, filepath.Join(t.TempDir(), "removed"))

		runTestDaemon(t, p, d, func() []pipeline.Step { return nil })

		waitUntilGone(t, wt)
		assertRecoveryRef(t, p, repo.ID, run.ID, commit)
	})

	t.Run("with a global config that cannot be read", func(t *testing.T) {
		p, d := newTestDaemonHome(t)
		repo, head := setupTestGitRepo(t, p, d, "repo1")
		run, wt := addRunWorktree(t, p, d, repo.ID, head, "", types.RunRunning)
		commit := commitInWorktree(t, wt)
		useRunWorktreeResolver(t, p, d)
		breakGlobalConfig(t, p)

		preserveStaleRunHeads(d, p, nil)

		assertRecoveryRef(t, p, repo.ID, run.ID, commit)
	})
}

// Git that names its file and no directory is no run's, wherever the daemon's
// own directory is.
func TestGitWithNoDirectoryStartsWithoutTheLauncher(t *testing.T) {
	p, d := newTestDaemonHome(t)
	repo, head := setupTestGitRepo(t, p, d, "repo1")
	other, _ := setupTestGitRepo(t, p, d, "repo2")
	_, wt := addRunWorktree(t, p, d, repo.ID, head, "", types.RunRunning)
	path, records := standInLauncher(t)
	setCommandLauncher(t, p, path)
	ctx := context.Background()
	reftable := git.ReftableSupported(ctx)
	useRunWorktreeResolver(t, p, d)
	t.Chdir(wt)

	check := func(repoID string) {
		t.Helper()
		if _, err := git.ForgeDir(ctx, p.RepoDir(repoID)); err != nil {
			t.Fatal(err)
		}
		if got := git.ReftableSupported(ctx); got != reftable {
			t.Errorf("ReftableSupported = %v in a run's worktree, want %v", got, reftable)
		}
		if got := records(); len(got) != 0 {
			t.Errorf("git with no directory started through the launcher: %q", got)
		}
	}
	check(repo.ID)
	breakGlobalConfig(t, p)
	check(other.ID)
}

func TestClassificationReportsGitThatDidNotStart(t *testing.T) {
	for name, stop := range map[string]func(t *testing.T, p *paths.Paths){
		"the launcher is missing": func(t *testing.T, p *paths.Paths) {
			setCommandLauncher(t, p, filepath.Join(t.TempDir(), "gone"))
		},
		"the launcher starts nothing": func(t *testing.T, p *paths.Paths) {
			path := filepath.Join(t.TempDir(), "launcher")
			if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 125\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			setCommandLauncher(t, p, path)
		},
		"the global config cannot be read": breakGlobalConfig,
	} {
		t.Run(name, func(t *testing.T) {
			p, d := newTestDaemonHome(t)
			repo, head := setupTestGitRepo(t, p, d, "repo1")
			_, wt := addRunWorktree(t, p, d, repo.ID, head, "", types.RunRunning)
			stop(t, p)
			useRunWorktreeResolver(t, p, d)
			inspector := gatecontext.Inspector{DB: d, Paths: p}
			ctx := context.Background()

			result, err := inspector.Inspect(ctx, gatecontext.Request{CWD: wt})
			if err == nil && !result.Nested {
				t.Errorf("a run's worktree classified as %+v with no error", result)
			}
			for _, dir := range []string{repo.WorkingPath, t.TempDir()} {
				result, err := inspector.Inspect(ctx, gatecontext.Request{CWD: dir})
				if err != nil || result.Nested || result.ManagedGit {
					t.Errorf("%s classified as %+v, %v", dir, result, err)
				}
			}
		})
	}
}

func TestRunWorktreeResolverRefusesADirectoryThatResolvesOutsideItsWorktree(t *testing.T) {
	p, d := newTestDaemonHome(t)
	repo, head := setupTestGitRepo(t, p, d, "repo1")
	_, inDefault := addRunWorktree(t, p, d, repo.ID, head, "", types.RunRunning)
	_, sibling := addRunWorktree(t, p, d, repo.ID, head, "", types.RunRunning)
	_, elsewhere := addRunWorktree(t, p, d, repo.ID, head, t.TempDir(), types.RunRunning)
	outside := t.TempDir()
	gitCmd(t, outside, "init")
	link := func(target, name string) string {
		if err := os.Symlink(target, name); err != nil {
			t.Fatal(err)
		}
		return name
	}
	dirs := []string{
		link(outside, filepath.Join(p.WorktreesDir(), repo.ID, "linked")),
		link(outside, filepath.Join(inDefault, "out")),
		link(outside, filepath.Join(elsewhere, "out")),
		link(elsewhere, filepath.Join(inDefault, "other")),
		link(p.RepoDir(repo.ID), filepath.Join(inDefault, "gate")),
		link(sibling, filepath.Join(inDefault, "sibling")),
		link(inDefault, filepath.Join(elsewhere, "default")),
	}
	resolve := runWorktreeResolver(p, d)

	// With no launcher nothing is refused.
	for _, dir := range dirs {
		if _, _, err := resolve(dir); err != nil {
			t.Errorf("resolve %s with no launcher: %v", dir, err)
		}
	}

	path, records := standInLauncher(t)
	setCommandLauncher(t, p, path)
	useRunWorktreeResolver(t, p, d)
	before := len(records())
	for _, dir := range dirs {
		if _, err := git.Run(context.Background(), dir, "tag", "made"); !errors.Is(err, launcher.ErrNotStarted) {
			t.Errorf("git in %s: error = %v, want it not started", dir, err)
		}
	}
	if got := records()[before:]; len(got) != 0 {
		t.Errorf("starts = %q, want none", got)
	}
}
