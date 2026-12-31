//go:build unix

package daemon

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/agent"
	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/evidence"
	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/pipeline/steps"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

func TestProtectedPathRefusalRetainsWorktreeButReapsProcessesAndEvidence(t *testing.T) {
	orig := orphanProcessMinAge
	orphanProcessMinAge = 0
	t.Cleanup(func() { orphanProcessMinAge = orig })
	t.Setenv("TMPDIR", t.TempDir())

	for _, placement := range []string{"default", "recorded"} {
		t.Run(placement, func(t *testing.T) {
			p := paths.WithRoot(t.TempDir())
			if err := p.EnsureDirs(); err != nil {
				t.Fatal(err)
			}
			database, err := db.Open(p.DB())
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			repo, head := setupTestGitRepo(t, p, database, "protected-reaping")
			run, err := database.InsertRun(repo.ID, "main", head, head)
			if err != nil {
				t.Fatal(err)
			}
			workDir := p.WorktreeDir(repo.ID, run.ID)
			if placement == "recorded" {
				workDir = filepath.Join(t.TempDir(), run.ID)
			}
			if err := database.SetRunWorktreeDir(run.ID, workDir); err != nil {
				t.Fatal(err)
			}
			if err := git.WorktreeAdd(context.Background(), p.RepoDir(repo.ID), workDir, head); err != nil {
				t.Fatal(err)
			}
			if err := database.UpdateRunStatus(run.ID, types.RunRunning); err != nil {
				t.Fatal(err)
			}
			sr, err := database.InsertStepResult(run.ID, types.StepPush)
			if err != nil {
				t.Fatal(err)
			}
			if err := database.StartStep(sr.ID); err != nil {
				t.Fatal(err)
			}
			sctx := &pipeline.StepContext{Ctx: context.Background(), WorkDir: workDir, Run: run, DB: database, Config: config.Merge(config.DefaultGlobalConfig(), &config.RepoConfig{}), Log: func(string) {}}
			_, refusal := (protectedPathCommitStep{step: &steps.PushStep{}}).Execute(sctx)
			outcome := pipeline.ProtectedPathOutcome(refusal)
			if outcome == nil {
				t.Fatalf("expected protected-path refusal: %v", refusal)
			}
			if _, err := database.InsertStepRound(sr.ID, 1, "initial", &outcome.Findings, nil, 1); err != nil {
				t.Fatal(err)
			}
			if err := database.ParkStepForApproval(run.ID, sr.ID, types.StepStatusAwaitingApproval, outcome.ExitCode, 1, &outcome.Findings); err != nil {
				t.Fatal(err)
			}
			evidenceDir := filepath.Join(p.EvidenceRoot(""), run.ID)
			if err := os.MkdirAll(evidenceDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(evidenceDir, "output.txt"), []byte("test output"), 0o644); err != nil {
				t.Fatal(err)
			}
			expired := time.Now().Add(-config.DefaultEvidenceRetention - time.Hour)
			if err := os.Chtimes(evidenceDir, expired, expired); err != nil {
				t.Fatal(err)
			}
			leakedPID := startOrphanInWorktree(t, workDir)
			gitCmd(t, workDir, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "unavailable.git"))
			mgr := NewRunManager(database, p, func() []pipeline.Step { return []pipeline.Step{&steps.PushStep{}} })
			run, err = database.GetRun(run.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := mgr.prepareRecoveredRun(context.Background(), run); err == nil || !strings.Contains(err.Error(), "disable_project_settings") {
				t.Fatalf("recovery must fail closed at trusted config: %v", err)
			}
			layout, err := validatedWorktreeLayout(database, p, config.DefaultGlobalConfig())
			if err != nil {
				t.Fatal(err)
			}
			recoverOnStartup(database, p, mgr, layout)
			run, err = database.GetRun(run.ID)
			if err != nil || run.Status != types.RunFailed || len(mgr.executors) != 0 {
				t.Fatalf("trusted-config recovery did not fail closed: run=%+v err=%v", run, err)
			}
			assertProtectedWorktreePreserved(t, workDir, head)
			if _, err := os.Stat(evidenceDir); !os.IsNotExist(err) {
				t.Errorf("expired evidence of the terminal refused run survived: %v", err)
			}
			if !pidGone(leakedPID) {
				t.Errorf("orphan %d in the terminal refused run survived the startup sweep", leakedPID)
			}
			_, evidenceErr := os.Stat(evidenceDir)
			t.Logf("after failed trusted-config recovery: run=%s executors=%d orphan_alive=%t evidence_exists=%t", run.Status, len(mgr.executors), processIsAlive(leakedPID), !os.IsNotExist(evidenceErr))
		})
	}
}

// TestSweepOrphanRunProcessesReapsFinishedRunAndSparesActiveOne is the daemon
// wiring for the leaked-process class: a predecessor daemon that died mid-run
// never got to tear anything down, so its children are still standing in
// worktrees that no run owns. Startup must reap those, and must leave alone
// anything standing in a worktree whose run is still pending or running -
// killing there would take down a live pipeline.
func TestSweepOrphanRunProcessesReapsFinishedRunAndSparesActiveOne(t *testing.T) {
	// The startup sweep normally refuses to touch anything young, so a run
	// starting concurrently with daemon startup is never mistaken for a leak.
	// These fixtures are seconds old, so the floor is lowered for the test.
	orig := orphanProcessMinAge
	orphanProcessMinAge = 0
	t.Cleanup(func() { orphanProcessMinAge = orig })

	p := paths.WithRoot(t.TempDir())
	if err := p.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(p.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	repo, err := d.InsertRepoWithID("repo1", "/nonexistent/work", "https://example.com/owner/repo1", "main")
	if err != nil {
		t.Fatal(err)
	}

	activeRun, err := d.InsertRun(repo.ID, "feature", "headsha", "basesha")
	if err != nil {
		t.Fatal(err)
	}
	if activeRun.Status != types.RunPending {
		t.Fatalf("expected new run to default to pending, got %s", activeRun.Status)
	}
	finishedRun, err := d.InsertRun(repo.ID, "old-branch", "headsha2", "basesha2")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.UpdateRunStatus(finishedRun.ID, types.RunFailed); err != nil {
		t.Fatal(err)
	}

	activePID := startOrphanInWorktree(t, p.WorktreeDir(repo.ID, activeRun.ID))
	leakedPID := startOrphanInWorktree(t, p.WorktreeDir(repo.ID, finishedRun.ID))

	sweepOrphanRunProcesses(d, p, sweepableWorktrees(leftoverRecordedRunWorktrees(d, p), activeRecordedRunWorktrees(d, p)), nil)

	if !pidGone(leakedPID) {
		t.Fatalf("orphan %d in the finished run's worktree survived the startup sweep", leakedPID)
	}
	if !processIsAlive(activePID) {
		t.Fatalf("orphan %d in an active run's worktree must not be swept", activePID)
	}
}

// TestSweepOrphanRunProcessesReachesRecordedWorktreeAndSparesUnclaimedOnes is
// the startup sweep in an operator's own directory (worktree_roots). Two
// properties hold there, and both come from the run records rather than the
// configuration: a leaked process in a recorded worktree is reaped even after
// the operator edited that root out of the config - nothing else would ever
// name that directory again - while a process standing in a directory no run
// recorded is out of reach, exactly as cleanup refuses to remove one.
func TestSweepOrphanRunProcessesReachesRecordedWorktreeAndSparesUnclaimedOnes(t *testing.T) {
	orig := orphanProcessMinAge
	orphanProcessMinAge = 0
	t.Cleanup(func() { orphanProcessMinAge = orig })

	p := paths.WithRoot(t.TempDir())
	if err := p.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(p.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	repo, err := d.InsertRepoWithID("repo1", filepath.Join(t.TempDir(), "checkout"), "https://example.com/owner/repo1", "main")
	if err != nil {
		t.Fatal(err)
	}
	finishedRun, err := d.InsertRun(repo.ID, "old-branch", "headsha", "basesha")
	if err != nil {
		t.Fatal(err)
	}
	activeRun, err := d.InsertRun(repo.ID, "feature", "headsha2", "basesha2")
	if err != nil {
		t.Fatal(err)
	}

	// The root lives only on the run records: the config names nothing.
	abandonedRoot := filepath.Join(t.TempDir(), "former-runs")
	finishedWT := filepath.Join(abandonedRoot, finishedRun.ID)
	activeWT := filepath.Join(abandonedRoot, activeRun.ID)
	for _, spec := range []struct {
		id  string
		dir string
	}{{finishedRun.ID, finishedWT}, {activeRun.ID, activeWT}} {
		if err := d.SetRunWorktreeDir(spec.id, spec.dir); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.UpdateRunStatus(finishedRun.ID, types.RunFailed); err != nil {
		t.Fatal(err)
	}
	if err := d.UpdateRunStatus(activeRun.ID, types.RunRunning); err != nil {
		t.Fatal(err)
	}

	leakedPID := startOrphanInWorktree(t, finishedWT)
	activePID := startOrphanInWorktree(t, activeWT)
	operatorPID := startOrphanInWorktree(t, filepath.Join(abandonedRoot, "scratch-checkout"))
	unclaimedPID := startOrphanInWorktree(t, filepath.Join(abandonedRoot, "01JZ8XQ7V6K9M3B0T5N2R4C8YD"))

	sweepOrphanRunProcesses(d, p, sweepableWorktrees(leftoverRecordedRunWorktrees(d, p), activeRecordedRunWorktrees(d, p)), nil)

	if !pidGone(leakedPID) {
		t.Fatalf("orphan %d in a recorded worktree the config no longer names survived the startup sweep", leakedPID)
	}
	if !processIsAlive(activePID) {
		t.Errorf("orphan %d in an active run's worktree must not be swept", activePID)
	}
	if !processIsAlive(operatorPID) {
		t.Errorf("the sweep signalled %d in the operator's own directory", operatorPID)
	}
	if !processIsAlive(unclaimedPID) {
		t.Errorf("the sweep signalled %d in a run-shaped directory no run recorded", unclaimedPID)
	}
}

// TestSweepRunProcessesReapsLeakedChildAtRunCleanup covers the other
// call site: when a run's goroutine finishes, anything still standing in that
// run's worktree is terminated before the directory is removed, and another
// run's worktree is never touched.
func TestSweepRunProcessesReapsLeakedChildAtRunCleanup(t *testing.T) {
	p := paths.WithRoot(t.TempDir())
	if err := p.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	m := NewRunManager(nil, p, nil)

	finished := p.WorktreeDir("repo1", "run1")
	other := p.WorktreeDir("repo1", "run2")
	leakedPID := startOrphanInWorktree(t, finished)
	otherPID := startOrphanInWorktree(t, other)

	m.sweepRunProcesses("repo1", "run1", finished)

	if !pidGone(leakedPID) {
		t.Fatalf("orphan %d in the finished run's worktree survived run cleanup", leakedPID)
	}
	if !processIsAlive(otherPID) {
		t.Fatalf("run cleanup reached another run's worktree and killed %d", otherPID)
	}
}

// TestRunEndReapsAServerLeftInTheRunsScratchDirectory is the whole path of the
// leak: a step starts a server in a folder below its run's scratch directory,
// which the Test step's prompt names as the place for scratch files, and does
// not stop it. The run's end must, under the default evidence root and under a
// configured one.
func TestRunEndReapsAServerLeftInTheRunsScratchDirectory(t *testing.T) {
	for _, evidenceRoot := range []string{"default", "configured"} {
		t.Run(evidenceRoot, func(t *testing.T) {
			step := &scratchServerStep{started: make(chan int, 1)}
			p, d := startTestDaemonWithSteps(t, func() []pipeline.Step {
				return []pipeline.Step{step}
			})
			_, headSHA := setupTestGitRepo(t, p, d, "scratch-server-repo")
			configured := ""
			if evidenceRoot == "configured" {
				configured = filepath.Join(t.TempDir(), "run-evidence")
				configureEvidenceRoot(t, p, configured)
			}

			client, err := ipc.Dial(p.Socket())
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			var result ipc.PushReceivedResult
			if err := client.Call(ipc.MethodPushReceived, &ipc.PushReceivedParams{
				Gate: p.RepoDir("scratch-server-repo"),
				Ref:  "refs/heads/main",
				Old:  "0000000000000000000000000000000000000000",
				New:  headSHA,
			}, &result); err != nil {
				t.Fatal(err)
			}
			run := waitForRunTerminalState(t, d, result.RunID)
			if run.Status != types.RunCompleted {
				t.Fatalf("run status = %q, want %q", run.Status, types.RunCompleted)
			}
			if got, want := run.EvidencePath(), p.RunEvidenceDir(configured, run.ID); got != want {
				t.Errorf("recorded evidence directory = %q, want %q", got, want)
			}

			var pid int
			select {
			case pid = <-step.started:
			default:
				t.Fatal("the step started no server")
			}
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
			if !pidGone(pid) {
				t.Fatalf("server %d left in the run's scratch directory outlived the run", pid)
			}
		})
	}
}

// scratchServerStep leaves a process standing in a folder below the run's
// scratch directory.
type scratchServerStep struct{ started chan int }

func (s *scratchServerStep) Name() types.StepName { return types.StepTest }

func (s *scratchServerStep) Execute(sctx *pipeline.StepContext) (*pipeline.StepOutcome, error) {
	pid, err := spawnOrphan(filepath.Join(sctx.EvidenceDir, evidence.ScratchDirName, "served"))
	if err != nil {
		return nil, err
	}
	s.started <- pid
	return &pipeline.StepOutcome{}, nil
}

// configureEvidenceRoot moves run evidence under root, the way an operator does
// with test.evidence.local_root in the global config.
func configureEvidenceRoot(t *testing.T, p *paths.Paths, root string) {
	t.Helper()
	config, err := os.OpenFile(p.ConfigFile(), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer config.Close()
	if _, err := config.WriteString("test:\n  evidence:\n    local_root: " + yamlPath(root) + "\n"); err != nil {
		t.Fatal(err)
	}
}

// TestSweepRunProcessesReapsLeakedChildInTheRunsRecordedRoot covers a
// run the operator placed in a directory of their own (worktree_roots): the
// reaper's reach is the directory that run was actually created in, not
// anything the configuration says - it may have been edited, or removed, while
// the run was executing. Everything else in that directory is out of reach,
// including a directory that looks just like another run's worktree.
func TestSweepRunProcessesReapsLeakedChildInTheRunsRecordedRoot(t *testing.T) {
	p := paths.WithRoot(t.TempDir())
	if err := p.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	m := NewRunManager(nil, p, nil)

	root := filepath.Join(t.TempDir(), "repo-runs")
	const runID = "01JZ8XQ7V6K9M3B0T5N2R4C8YD"
	finished := filepath.Join(root, runID)
	operatorDir := filepath.Join(root, "scratch-checkout")
	unclaimed := filepath.Join(root, "01JZ8XQ7V6K9M3B0T5N2R4C8YF")
	leakedPID := startOrphanInWorktree(t, finished)
	operatorPID := startOrphanInWorktree(t, operatorDir)
	unclaimedPID := startOrphanInWorktree(t, unclaimed)

	m.sweepRunProcesses("repo1", runID, finished)

	if !pidGone(leakedPID) {
		t.Fatalf("orphan %d in the finished run's configured worktree survived run cleanup", leakedPID)
	}
	if !processIsAlive(operatorPID) {
		t.Fatalf("run cleanup signalled %d in the operator's own directory", operatorPID)
	}
	if !processIsAlive(unclaimedPID) {
		t.Fatalf("run cleanup signalled %d in a run-shaped directory this run does not own", unclaimedPID)
	}
}

// TestResumeRecoveredRunSweepsWorktreeProcessesBeforeRemoval covers the run that
// this daemon did not start: a crash-recovered one. Its cleanup removes the
// worktree just as a normal run's does, so it must sweep first for the same
// reason - a descendant that called setsid(2) survives with the removed
// directory as its cwd, and outside the default worktrees tree nothing can name
// that directory again once it is gone and the run is terminal.
func TestResumeRecoveredRunSweepsWorktreeProcessesBeforeRemoval(t *testing.T) {
	p := paths.WithRoot(t.TempDir())
	if err := p.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(p.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	repo, err := d.InsertRepoWithID("repo1", filepath.Join(t.TempDir(), "checkout"), "https://example.com/owner/repo1", "main")
	if err != nil {
		t.Fatal(err)
	}
	run, err := d.InsertRun(repo.ID, "feature", "headsha", "basesha")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.UpdateRunStatus(run.ID, types.RunRunning); err != nil {
		t.Fatal(err)
	}

	// Placed in a directory of the operator's own, the way worktree_roots does.
	root := filepath.Join(t.TempDir(), "repo-runs")
	wtDir := filepath.Join(root, run.ID)
	if err := d.SetRunWorktreeDir(run.ID, wtDir); err != nil {
		t.Fatal(err)
	}
	leakedPID := startOrphanInWorktree(t, wtDir)
	operatorPID := startOrphanInWorktree(t, filepath.Join(root, "scratch-checkout"))

	// The evidence root moved while the daemon was down: the row names the
	// directory the run started with, the configuration the one it resumed with.
	cfg := config.Merge(config.DefaultGlobalConfig(), &config.RepoConfig{})
	cfg.Test.Evidence.LocalRoot = filepath.Join(t.TempDir(), "resumed-root")
	recorded := filepath.Join(t.TempDir(), "started-root", run.ID)
	if err := d.SetRunEvidenceDir(run.ID, recorded); err != nil {
		t.Fatal(err)
	}
	recordedPID := startOrphanInWorktree(t, filepath.Join(recorded, evidence.ScratchDirName))
	resumedPID := startOrphanInWorktree(t, filepath.Join(p.RunEvidenceDir(cfg.Test.Evidence.LocalRoot, run.ID), evidence.ScratchDirName))

	stored, err := d.GetRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	m := NewRunManager(d, p, nil)
	m.resumeRecoveredRun(recoveredRunPlan{
		run:     stored,
		repo:    repo,
		workDir: wtDir,
		gateDir: p.RepoDir(repo.ID),
		cfg:     cfg,
		agent:   agent.NewNoop(),
		steps:   []pipeline.Step{&mockPassStep{name: types.StepReview}},
	})
	m.Shutdown()

	if !pidGone(leakedPID) {
		t.Fatalf("orphan %d in a resumed run's worktree survived its cleanup", leakedPID)
	}
	if !pidGone(recordedPID) {
		t.Errorf("orphan %d in the scratch directory the run recorded survived its cleanup", recordedPID)
	}
	if !pidGone(resumedPID) {
		t.Errorf("orphan %d in the scratch directory under the root the run resumed with survived its cleanup", resumedPID)
	}
	if !processIsAlive(operatorPID) {
		t.Errorf("cleanup signalled %d in the operator's own directory", operatorPID)
	}
}

// TestRemoveRunWorktreeSweepsBeforeRemoving pins the ordering every removal path
// depends on. It is one helper precisely because the ordering is invisible when
// forgotten: the process outlives the directory, and outside the default tree
// nothing can name that directory again once the run is terminal and the
// directory is gone.
func TestRemoveRunWorktreeSweepsBeforeRemoving(t *testing.T) {
	p := paths.WithRoot(t.TempDir())
	if err := p.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(p.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	_, headSHA := setupTestGitRepo(t, p, d, "repo1")

	root := filepath.Join(t.TempDir(), "repo-runs")
	const runID = "01JZ8XQ7V6K9M3B0T5N2R4C8YD"
	wtDir := filepath.Join(root, runID)
	gitCmd(t, p.RepoDir("repo1"), "worktree", "add", "--detach", wtDir, headSHA)
	leakedPID := startOrphanInWorktree(t, wtDir)
	operatorPID := startOrphanInWorktree(t, filepath.Join(root, "scratch-checkout"))

	NewRunManager(d, p, nil).removeRunWorktree("repo1", runID, p.RepoDir("repo1"), wtDir, "", "test")

	if !pidGone(leakedPID) {
		t.Fatalf("orphan %d in the removed worktree survived removal", leakedPID)
	}
	if !processIsAlive(operatorPID) {
		t.Errorf("removal signalled %d in the operator's own directory", operatorPID)
	}
	if _, err := os.Stat(wtDir); !os.IsNotExist(err) {
		t.Errorf("worktree directory survived removal, stat err: %v", err)
	}
}

// TestRunSetupFailureSweepsTheWorktreeItRemoves is the reachable path that
// motivated the shared helper: setup fails after the worktree exists, and a
// process the setup itself left standing in it (a git hook that backgrounds a
// child, an SSH control master, a credential helper) must not be stranded by the
// removal that follows.
func TestRunSetupFailureSweepsTheWorktreeItRemoves(t *testing.T) {
	p, d := startTestDaemonWithSteps(t, func() []pipeline.Step {
		return []pipeline.Step{&mockPassStep{name: types.StepReview}}
	})

	repo, _ := setupTestGitRepo(t, p, d, "setup-failure-repo")
	root := filepath.Join(t.TempDir(), "repo-runs")
	configureWorktreeRoot(t, p, repo.WorkingPath, root)

	// A post-index-change hook fires inside the new worktree when the daemon
	// fills it, and leaves a process standing there whose parent exits
	// immediately. It plants one, however often the index is written. setsid(1)
	// takes that process out of git's process group, which is killed when git
	// exits, so that only the worktree sweep can reach it.
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("no setsid(1) on this host")
	}
	pidFile := filepath.Join(t.TempDir(), "orphan.pid")
	gateHooks := filepath.Join(p.RepoDir("setup-failure-repo"), "hooks")
	if err := os.MkdirAll(gateHooks, 0o755); err != nil {
		t.Fatal(err)
	}
	hook := "#!/bin/sh\n[ -f " + pidFile + " ] && exit 0\nsetsid sleep 300 >/dev/null 2>&1 &\necho $! > " + pidFile + "\n"
	if err := os.WriteFile(filepath.Join(gateHooks, "post-index-change"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}

	// Setup then fails after the worktree exists: the pushed tree's repo config
	// does not parse.
	headSHA := commitInvalidRepoConfig(t, repo.WorkingPath)

	client, err := ipc.Dial(p.Socket())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var result ipc.PushReceivedResult
	pushErr := client.Call(ipc.MethodPushReceived, &ipc.PushReceivedParams{
		Gate: p.RepoDir("setup-failure-repo"),
		Ref:  "refs/heads/main",
		Old:  "0000000000000000000000000000000000000000",
		New:  headSHA,
	}, &result)
	if pushErr == nil {
		t.Fatal("push with an unparseable repo config created a run")
	}

	// The hook ran, if at all, before the push was answered: nothing to wait for.
	leakedPID := readOrphanPID(t, pidFile)
	if !pidGone(leakedPID) {
		t.Fatalf("orphan %d planted in the worktree survived the setup-failure removal", leakedPID)
	}
}

// TestSweepRunProcessesSparesEverythingOutsideTheRunsOwnDirectories pins the
// bound of the run-end sweep: a run's scratch directory is swept and nothing
// beside or above it, and a blank, relative or missing evidence directory, or
// one that is now a symlink, never widens the sweep.
func TestSweepRunProcessesSparesEverythingOutsideTheRunsOwnDirectories(t *testing.T) {
	p := paths.WithRoot(t.TempDir())
	if err := p.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	m := NewRunManager(nil, p, nil)
	root := filepath.Join(t.TempDir(), "evidence-root")
	scratch := func(runID string) string {
		return filepath.Join(root, runID, evidence.ScratchDirName)
	}
	spared := map[string]int{
		"another run's scratch directory":       startOrphanInWorktree(t, scratch("run2")),
		"the run's own evidence directory":      startOrphanInWorktree(t, filepath.Join(root, "run1")),
		"an evidence folder beside scratch":     startOrphanInWorktree(t, filepath.Join(root, "run1", "screenshots")),
		"the evidence root":                     startOrphanInWorktree(t, root),
		"the target of a scratch symlink":       startOrphanInWorktree(t, filepath.Join(root, "linked-scratch-target")),
		"the target of a run directory symlink": startOrphanInWorktree(t, scratch("linked-run-target")),
	}
	if err := os.MkdirAll(filepath.Join(root, "run3"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "linked-scratch-target"), scratch("run3")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "linked-run-target"), filepath.Join(root, "run4")); err != nil {
		t.Fatal(err)
	}
	inScratch := startOrphanInWorktree(t, scratch("run1"))
	belowScratch := startOrphanInWorktree(t, filepath.Join(scratch("run1"), "app", "dist"))
	// Where a blank and a relative evidence directory would point, were either
	// resolved against the working directory.
	cwd := t.TempDir()
	t.Chdir(cwd)
	spared["where a blank evidence directory would point"] = startOrphanInWorktree(t, filepath.Join(cwd, evidence.ScratchDirName))
	spared["where a relative evidence directory would point"] = startOrphanInWorktree(t, filepath.Join(cwd, "relative", evidence.ScratchDirName))

	for _, runID := range []string{"run3", "run4", "run5"} {
		m.sweepRunProcesses("repo1", runID, p.WorktreeDir("repo1", runID), "", "relative", filepath.Join(root, runID))
	}
	m.sweepRunProcesses("repo1", "run1", p.WorktreeDir("repo1", "run1"), filepath.Join(root, "run1"))

	if !pidGone(inScratch) {
		t.Errorf("orphan %d in the finished run's scratch directory survived run cleanup", inScratch)
	}
	if !pidGone(belowScratch) {
		t.Errorf("orphan %d below the finished run's scratch directory survived run cleanup", belowScratch)
	}
	for where, pid := range spared {
		if !processIsAlive(pid) {
			t.Errorf("run cleanup killed %d in %s", pid, where)
		}
	}
}

// TestRemoveRunWorktreeSweepsTheRecordedAndTheConfiguredScratchDirectory covers
// a run whose evidence root was edited while it existed: the directory recorded
// on its row and the one the configuration in hand names are both swept.
func TestRemoveRunWorktreeSweepsTheRecordedAndTheConfiguredScratchDirectory(t *testing.T) {
	p := paths.WithRoot(t.TempDir())
	if err := p.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(p.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	repo, err := d.InsertRepoWithID("repo1", "/nonexistent/work", "https://example.com/owner/repo1", "main")
	if err != nil {
		t.Fatal(err)
	}
	run, err := d.InsertRun(repo.ID, "feature", "headsha", "basesha")
	if err != nil {
		t.Fatal(err)
	}
	recorded := filepath.Join(t.TempDir(), "recorded-root", run.ID)
	configured := filepath.Join(t.TempDir(), "configured-root", run.ID)
	if err := d.SetRunEvidenceDir(run.ID, recorded); err != nil {
		t.Fatal(err)
	}
	recordedPID := startOrphanInWorktree(t, filepath.Join(recorded, evidence.ScratchDirName))
	configuredPID := startOrphanInWorktree(t, filepath.Join(configured, evidence.ScratchDirName))

	NewRunManager(d, p, nil).removeRunWorktree(repo.ID, run.ID, p.RepoDir(repo.ID), p.WorktreeDir(repo.ID, run.ID), configured, "test")

	if !pidGone(recordedPID) {
		t.Errorf("orphan %d in the recorded scratch directory survived run cleanup", recordedPID)
	}
	if !pidGone(configuredPID) {
		t.Errorf("orphan %d in the configured scratch directory survived run cleanup", configuredPID)
	}
}

// TestDaemonStartupReapsServersLeftInEndedRunsScratchDirectories is the same
// sweep after a daemon that died before its runs' cleanup.
func TestDaemonStartupReapsServersLeftInEndedRunsScratchDirectories(t *testing.T) {
	orig := orphanProcessMinAge
	orphanProcessMinAge = 0
	t.Cleanup(func() { orphanProcessMinAge = orig })

	p, d := newTestDaemonHome(t)
	currentRoot := filepath.Join(t.TempDir(), "current-root")
	configureEvidenceRoot(t, p, currentRoot)
	repo, err := d.InsertRepoWithID("repo1", "/nonexistent/work", "https://example.com/owner/repo1", "main")
	if err != nil {
		t.Fatal(err)
	}
	endedRun := func(branch string) *db.Run {
		t.Helper()
		run, err := d.InsertRun(repo.ID, branch, "headsha", "basesha")
		if err != nil {
			t.Fatal(err)
		}
		if err := d.UpdateRunStatus(run.ID, types.RunFailed); err != nil {
			t.Fatal(err)
		}
		return run
	}

	recordedRun := endedRun("recorded")
	recorded := filepath.Join(t.TempDir(), "earlier-root", recordedRun.ID)
	if err := d.SetRunEvidenceDir(recordedRun.ID, recorded); err != nil {
		t.Fatal(err)
	}
	unrecordedRun := endedRun("unrecorded")

	recordedPID := startOrphanInWorktree(t, filepath.Join(recorded, evidence.ScratchDirName, "served"))
	unrecordedPID := startOrphanInWorktree(t, filepath.Join(currentRoot, unrecordedRun.ID, evidence.ScratchDirName))
	besidePID := startOrphanInWorktree(t, recorded)
	unclaimedPID := startOrphanInWorktree(t, filepath.Join(currentRoot, "no-such-run", evidence.ScratchDirName))

	runTestDaemon(t, p, d, nil)

	if !pidGone(recordedPID) {
		t.Errorf("orphan %d in a recorded scratch directory survived daemon startup", recordedPID)
	}
	if !pidGone(unrecordedPID) {
		t.Errorf("orphan %d in a scratch directory under the configured root survived daemon startup", unrecordedPID)
	}
	if !processIsAlive(besidePID) {
		t.Errorf("daemon startup killed %d in an evidence directory outside scratch", besidePID)
	}
	if !processIsAlive(unclaimedPID) {
		t.Errorf("daemon startup killed %d in a directory no run row names", unclaimedPID)
	}
}

// TestDaemonStartupReapsAYoungServerInTheScratchDirectoryOfARunItRemoves pins
// that the age floor of the startup orphan sweep does not hold back the scratch
// directory of a run whose worktree startup removes: a daemon restarted right
// after it died finds that server only seconds old.
func TestDaemonStartupReapsAYoungServerInTheScratchDirectoryOfARunItRemoves(t *testing.T) {
	p, d := newTestDaemonHome(t)
	repo, err := d.InsertRepoWithID("repo1", "/nonexistent/work", "https://example.com/owner/repo1", "main")
	if err != nil {
		t.Fatal(err)
	}
	run, err := d.InsertRun(repo.ID, "feature", "headsha", "basesha")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.UpdateRunStatus(run.ID, types.RunFailed); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(p.WorktreeDir(repo.ID, run.ID), 0o755); err != nil {
		t.Fatal(err)
	}
	evidenceDir := p.RunEvidenceDir("", run.ID)
	scratchPID := startOrphanInWorktree(t, filepath.Join(evidenceDir, evidence.ScratchDirName, "served"))
	besidePID := startOrphanInWorktree(t, evidenceDir)

	runTestDaemon(t, p, d, nil)

	if !pidGone(scratchPID) {
		t.Errorf("young orphan %d in the removed run's scratch directory survived daemon startup", scratchPID)
	}
	if !processIsAlive(besidePID) {
		t.Errorf("daemon startup killed %d in an evidence directory outside scratch", besidePID)
	}
}

// TestSweepOrphanRunProcessesSparesAnActiveRunsScratchDirectory pins that the
// startup sweep keeps its run-status guard for scratch directories.
func TestSweepOrphanRunProcessesSparesAnActiveRunsScratchDirectory(t *testing.T) {
	orig := orphanProcessMinAge
	orphanProcessMinAge = 0
	t.Cleanup(func() { orphanProcessMinAge = orig })

	p := paths.WithRoot(t.TempDir())
	if err := p.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(p.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	repo, err := d.InsertRepoWithID("repo1", "/nonexistent/work", "https://example.com/owner/repo1", "main")
	if err != nil {
		t.Fatal(err)
	}
	run, err := d.InsertRun(repo.ID, "feature", "headsha", "basesha")
	if err != nil {
		t.Fatal(err)
	}
	root := p.EvidenceRoot(filepath.Join(t.TempDir(), "evidence-root"))
	pid := startOrphanInWorktree(t, filepath.Join(root, run.ID, evidence.ScratchDirName))

	scratch := sweepableScratch(d, root)
	if len(scratch) != 1 {
		t.Fatalf("sweepableScratch = %v, want the one scratch directory on disk", scratch)
	}
	sweepOrphanRunProcesses(d, p, nil, scratch)

	if !processIsAlive(pid) {
		t.Fatalf("orphan %d in an active run's scratch directory must not be swept", pid)
	}
}

// readOrphanPID reads the background child a hook recorded.
func readOrphanPID(t *testing.T, pidFile string) int {
	t.Helper()
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("the hook planted no orphan in the worktree: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		t.Fatalf("the hook recorded %q, want a process ID", data)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

// startOrphanInWorktree leaves a real long-lived process standing in dir whose
// parent has already exited, which is exactly the shape a leaked pipeline
// child has by the time anyone notices it.
func startOrphanInWorktree(t *testing.T, dir string) int {
	t.Helper()
	pid, err := spawnOrphan(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	if !processIsAlive(pid) {
		t.Fatalf("orphan %d was not running", pid)
	}
	return pid
}

// spawnOrphan is the part of startOrphanInWorktree that is safe off the test's
// goroutine. It registers no cleanup, so the test has to end the process.
func spawnOrphan(dir string) (int, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}
	cmd := exec.Command("/bin/sh", "-c", "sleep 300 >/dev/null 2>&1 & echo $!")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("spawn orphan: %w", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("orphan pid from %q: %v", out, err)
	}
	return pid, nil
}

func processIsAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

// pidGone reports whether the process exits within waitLimit.
func pidGone(pid int) bool {
	deadline := time.Now().Add(waitLimit)
	for time.Now().Before(deadline) {
		if !processIsAlive(pid) {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return !processIsAlive(pid)
}
