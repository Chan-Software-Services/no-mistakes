package daemon

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/testgit"
	"github.com/kunchenguid/no-mistakes/internal/types"
	"github.com/kunchenguid/no-mistakes/internal/worktrees"
)

func TestMigrateGateConfigsRejectsInvalidDirectoriesAndSkipsCurrentGates(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "parent-worktree")
	if out, err := exec.Command("git", "init", parent).CombinedOutput(); err != nil {
		t.Fatalf("init parent worktree: %v: %s", err, out)
	}
	parentConfig := filepath.Join(parent, ".git", "config")
	parentConfigBefore, err := os.ReadFile(parentConfig)
	if err != nil {
		t.Fatal(err)
	}

	p := paths.WithRoot(filepath.Join(parent, "scratch", "nm-home"))
	if err := p.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(p.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	ctx := context.Background()
	registeredID := "registered"
	legacyID := "strict-legacy"
	for _, id := range []string{registeredID, legacyID} {
		if err := git.InitBare(ctx, p.RepoDir(id)); err != nil {
			t.Fatalf("init %s gate: %v", id, err)
		}
	}
	if _, err := database.InsertRepoWithID(registeredID, filepath.Join(parent, "source"), "https://example.com/registered.git", "main"); err != nil {
		t.Fatal(err)
	}

	invalidDirs := []string{
		filepath.Join(p.ReposDir(), ".turbo"),
		filepath.Join(p.ReposDir(), "arbitrary"),
		filepath.Join(p.ReposDir(), "malformed.git"),
	}
	for _, dir := range invalidDirs {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "marker"), []byte("do not mutate\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	malformedDir := filepath.Join(p.ReposDir(), "malformed.git")
	if err := os.Mkdir(filepath.Join(malformedDir, "objects"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(malformedDir, "HEAD"), []byte("not-a-valid-head\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := database.InsertRepoWithID("malformed", filepath.Join(parent, "malformed-source"), "https://example.com/malformed.git", "main"); err != nil {
		t.Fatal(err)
	}

	stats := migrateGateConfigs(ctx, database, p)
	if stats.Gates != 2 || stats.Migrated != 2 || stats.Current != 0 || stats.Rejected != 3 || stats.Failed != 0 {
		t.Fatalf("first migration stats = %+v, want 2 migrated gates and 3 rejected directories", stats)
	}

	for _, dir := range invalidDirs {
		if _, err := os.Stat(filepath.Join(dir, "hooks")); !os.IsNotExist(err) {
			t.Fatalf("invalid directory %s was mutated with hooks: %v", dir, err)
		}
		marker, err := os.ReadFile(filepath.Join(dir, "marker"))
		if err != nil || string(marker) != "do not mutate\n" {
			t.Fatalf("invalid directory marker changed at %s: %q, %v", dir, marker, err)
		}
	}
	parentConfigAfter, err := os.ReadFile(parentConfig)
	if err != nil {
		t.Fatal(err)
	}
	if string(parentConfigAfter) != string(parentConfigBefore) {
		t.Fatalf("migration discovered and mutated the ancestor repository\nbefore:\n%s\nafter:\n%s", parentConfigBefore, parentConfigAfter)
	}
	if _, err := os.Stat(filepath.Join(parent, ".git", "config.worktree")); !os.IsNotExist(err) {
		t.Fatalf("ancestor config.worktree was created: %v", err)
	}

	type snapshot struct {
		content []byte
		mode    os.FileMode
		mtime   int64
	}
	snapshots := make(map[string]snapshot)
	for _, id := range []string{registeredID, legacyID} {
		bareDir := p.RepoDir(id)
		for _, name := range []string{"config", "config.worktree", "hooks/post-receive", "no-mistakes-gate-config"} {
			path := filepath.Join(bareDir, filepath.FromSlash(name))
			content, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read migrated %s: %v", path, err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			snapshots[path] = snapshot{content: content, mode: info.Mode(), mtime: info.ModTime().UnixNano()}
		}
	}

	second := migrateGateConfigs(ctx, database, p)
	if second.Gates != 2 || second.Current != 2 || second.Migrated != 0 || second.Rejected != 3 || second.Failed != 0 {
		t.Fatalf("second migration stats = %+v, want two cheap current gates", second)
	}
	for path, before := range snapshots {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(content) != string(before.content) || info.Mode() != before.mode || info.ModTime().UnixNano() != before.mtime {
			t.Fatalf("current gate file was rewritten on restart: %s", path)
		}
	}
}

func TestMigrateGateConfigsDoesNotStampUnsupportedIsolation(t *testing.T) {
	p := paths.WithRoot(filepath.Join(t.TempDir(), "nm-home"))
	if err := p.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(p.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	ctx := context.Background()
	id := "unsupported"
	if err := git.InitBare(ctx, p.RepoDir(id)); err != nil {
		t.Fatal(err)
	}
	if _, err := database.InsertRepoWithID(id, t.TempDir(), "https://example.com/unsupported.git", "main"); err != nil {
		t.Fatal(err)
	}

	oldEnsure := ensureGateHooksPathIsolation
	ensureGateHooksPathIsolation = func(context.Context, string) (bool, error) {
		return false, nil
	}
	t.Cleanup(func() { ensureGateHooksPathIsolation = oldEnsure })

	first := migrateGateConfigs(ctx, database, p)
	if first.Gates != 1 || first.Failed != 1 || first.Migrated != 0 || first.Current != 0 {
		t.Fatalf("first migration stats = %+v, want unstamped failure", first)
	}
	if git.GateConfigCurrent(p.RepoDir(id)) {
		t.Fatal("unsupported isolation must not be stamped current")
	}

	second := migrateGateConfigs(ctx, database, p)
	if second.Gates != 1 || second.Failed != 1 || second.Migrated != 0 || second.Current != 0 {
		t.Fatalf("second migration stats = %+v, want migration retry", second)
	}
}

// skipWithoutGateConversion skips a test of the conversion where a gate keeps
// its refs as files: on an old git, on Windows, and on a file system that cannot
// exchange two directories.
func skipWithoutGateConversion(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if !git.ReftableSupported(ctx) {
		t.Skip("gates keep their refs as files on Windows and on git before 2.48")
	}
	probe := filepath.Join(t.TempDir(), "probe.git")
	gitCmd(t, "", "init", "--quiet", "--bare", "--ref-format=files", probe)
	testgit.TurnOffRepoAutoMaintenance(t, probe)
	result, reason, err := git.ConvertRefsToReftable(ctx, probe)
	if err != nil {
		t.Fatal(err)
	}
	if result == git.RefsDeferred && strings.Contains(reason, "exchange") {
		t.Skip(reason)
	}
}

func gateRefFormat(t *testing.T, gate string) string {
	t.Helper()
	return gitOutput(t, gate, "--git-dir=.", "rev-parse", "--show-ref-format")
}

// parkReviewRun records a run of repo that waits at its review step for an
// approval, with its worktree, as a daemon that stopped there left it.
func parkReviewRun(t *testing.T, p *paths.Paths, d *db.DB, repo *db.Repo, head string) *db.Run {
	t.Helper()
	run, err := d.InsertRun(repo.ID, "main", head, head)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.UpdateRunStatus(run.ID, types.RunRunning); err != nil {
		t.Fatal(err)
	}
	if err := git.WorktreeAdd(context.Background(), p.RepoDir(repo.ID), p.WorktreeDir(repo.ID, run.ID), head); err != nil {
		t.Fatal(err)
	}
	step, err := d.InsertStepResult(run.ID, types.StepReview)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.StartStep(step.ID); err != nil {
		t.Fatal(err)
	}
	findings := `{"findings":[{"id":"review-1","severity":"warning","description":"needs approval","action":"ask-user"}],"summary":"needs approval"}`
	if err := d.SetStepFindings(step.ID, findings); err != nil {
		t.Fatal(err)
	}
	if _, err := d.InsertReviewStepRound(step.ID, 1, "initial", &findings, nil, head, 1); err != nil {
		t.Fatal(err)
	}
	if err := d.UpdateStepStatusWithDuration(step.ID, types.StepStatusAwaitingApproval, 1); err != nil {
		t.Fatal(err)
	}
	if err := d.SetRunAwaitingAgent(run.ID); err != nil {
		t.Fatal(err)
	}
	return run
}

// startReviewDaemon starts a daemon whose runs have only a review step.
func startReviewDaemon(t *testing.T, p *paths.Paths, d *db.DB) {
	t.Helper()
	runTestDaemon(t, p, d, func() []pipeline.Step {
		return []pipeline.Step{&mockApprovalStep{name: types.StepReview}}
	})
}

// approveResumedRun approves the parked run that a started daemon resumed, and
// waits for it to complete.
func approveResumedRun(t *testing.T, p *paths.Paths, d *db.DB, run *db.Run) {
	t.Helper()
	deadline := time.Now().Add(waitLimit)
	for {
		client, err := ipc.Dial(p.Socket())
		if err == nil {
			var response ipc.RespondResult
			err = client.Call(ipc.MethodRespond, &ipc.RespondParams{
				RunID:  run.ID,
				Step:   types.StepReview,
				Action: types.ActionApprove,
			}, &response)
			_ = client.Close()
		}
		if err == nil {
			break
		}
		recovered, getErr := d.GetRun(run.ID)
		if getErr != nil {
			t.Fatal(getErr)
		}
		if recovered.Status != types.RunRunning || time.Now().After(deadline) {
			t.Fatalf("the parked run never took an approval: %v, status %s, error %v", err, recovered.Status, deref(recovered.Error))
		}
		time.Sleep(20 * time.Millisecond)
	}
	if done := waitForRunTerminalState(t, d, run.ID); done.Status != types.RunCompleted {
		t.Fatalf("resumed run status = %s, want completed", done.Status)
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func TestStartupConvertsAFreeGateAndLeavesOneWithAParkedRun(t *testing.T) {
	skipWithoutGateConversion(t)
	p, d := newTestDaemonHome(t)
	_, freeHead := setupTestGitRepo(t, p, d, "free-gate")
	parkedRepo, parkedHead := setupTestGitRepo(t, p, d, "parked-gate")
	run := parkReviewRun(t, p, d, parkedRepo, parkedHead)
	free, parked := p.RepoDir("free-gate"), p.RepoDir("parked-gate")

	startReviewDaemon(t, p, d)

	if got := gateRefFormat(t, free); got != "reftable" {
		t.Errorf("ref format of the free gate = %q, want reftable", got)
	}
	if got := gitOutput(t, free, "--git-dir=.", "rev-parse", "refs/heads/main"); got != freeHead {
		t.Errorf("main of the free gate = %s, want %s", got, freeHead)
	}
	if got := gateRefFormat(t, parked); got != "files" {
		t.Errorf("ref format of the gate with a run's worktree = %q, want files", got)
	}
	approveResumedRun(t, p, d, run)
}

func TestStartupRepairsADamagedGateSoItsParkedRunResumes(t *testing.T) {
	if !git.ReftableSupported(context.Background()) {
		t.Skip("gates keep their refs as files on Windows and on git before 2.48")
	}
	p, d := newTestDaemonHome(t)
	repo, head := setupTestGitRepo(t, p, d, "damaged-gate")
	gate := p.RepoDir(repo.ID)
	gitCmd(t, gate, "--git-dir=.", "refs", "migrate", "--ref-format=reftable")
	run := parkReviewRun(t, p, d, repo, head)
	if stats := migrateGateConfigs(context.Background(), d, p); stats.Migrated != 1 {
		t.Fatalf("stamping the gate: %+v", stats)
	}
	// What the `init` of an older no-mistakes does to a gate.
	gitCmd(t, "", "init", "--quiet", "--bare", gate)
	if got := gateRefFormat(t, gate); got != "files" || !git.GateConfigCurrent(gate) {
		t.Fatalf("the plain init left the format %q and the stamp current=%v, want a damaged gate with a current stamp", got, git.GateConfigCurrent(gate))
	}

	startReviewDaemon(t, p, d)

	if got := gateRefFormat(t, gate); got != "reftable" {
		t.Errorf("ref format of the gate = %q, want reftable", got)
	}
	approveResumedRun(t, p, d, run)
}

// startupRecovery runs a daemon's startup recovery, waits for what it left in
// the background, and returns its log.
func startupRecovery(t *testing.T, p *paths.Paths, d *db.DB) string {
	t.Helper()
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelInfo})))
	defer slog.SetDefault(old)
	mgr := NewRunManager(d, p, nil)
	recoverOnStartup(d, p, mgr, worktrees.New(p, nil))
	mgr.wg.Wait()
	return log.String()
}

// conversionLeftover puts beside the gates what a conversion that stopped left
// there: a repository under a name that is no gate's.
func conversionLeftover(t *testing.T, p *paths.Paths) string {
	t.Helper()
	leftover := p.RepoDir("gone") + ".reftable-123"
	gitCmd(t, "", "init", "--quiet", "--bare", leftover)
	return leftover
}

func assertOnlyGates(t *testing.T, p *paths.Paths, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(p.ReposDir())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, entry := range entries {
		got = append(got, entry.Name())
	}
	if !slices.Equal(got, want) {
		t.Errorf("the directory of the gates holds %v, want %v", got, want)
	}
}

func TestStartupLeavesNothingBesideTheGates(t *testing.T) {
	skipWithoutGateConversion(t)
	p, d := newTestDaemonHome(t)
	setupTestGitRepo(t, p, d, "free-gate")
	leftover := conversionLeftover(t, p)

	stats := migrateGateConfigs(context.Background(), d, p)
	if stats.Gates != 1 || stats.Rejected != 0 || stats.Failed != 0 {
		t.Errorf("migration stats = %+v, want the one gate and nothing else", stats)
	}
	if !slices.Equal(stats.Dirs, []string{p.RepoDir("free-gate")}) {
		t.Errorf("accepted gates = %v, want the one gate", stats.Dirs)
	}
	if git.GateConfigCurrent(leftover) {
		t.Error("the migration touched what a conversion left")
	}

	log := startupRecovery(t, p, d)

	if want := "converted=1 current=0 deferred=0 failed=0"; !strings.Contains(log, want) {
		t.Errorf("startup log lacks %q:\n%s", want, log)
	}
	assertOnlyGates(t, p, "free-gate.git")
}

// A process that is killed while it makes the forge repository, or writes its
// config, leaves files that no later call reads.
func TestStartupRemovesWhatAKilledForgeDirCallLeft(t *testing.T) {
	p, d := newTestDaemonHome(t)
	setupTestGitRepo(t, p, d, "gate")
	gate := p.RepoDir("gate")
	dir, err := git.ForgeDir(context.Background(), gate)
	if err != nil {
		t.Fatal(err)
	}
	leftovers := []string{
		filepath.Join(gate, "no-mistakes-forge-123", ".git", "config"),
		filepath.Join(dir, ".git", "config-123"),
		filepath.Join(dir, ".git", "config-123.lock"),
	}
	for _, path := range leftovers {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	startupRecovery(t, p, d)

	for _, path := range append(leftovers, filepath.Join(gate, "no-mistakes-forge-123")) {
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s is still there: %v", path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "config")); err != nil {
		t.Errorf("the forge repository lost its config: %v", err)
	}
}

func TestConvertRefsOnAnOlderGit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in git is a shell script")
	}
	p, d := newTestDaemonHome(t)
	setupTestGitRepo(t, p, d, "first")
	setupTestGitRepo(t, p, d, "second")
	conversionLeftover(t, p)
	realGit, err := testgit.RealGit()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	script := "#!/bin/sh\n[ \"$1\" = version ] && echo 'git version 2.47.3' && exit 0\nexec '" + realGit + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	log := startupRecovery(t, p, d)

	if got := strings.Count(log, "keep the files ref format") + strings.Count(log, "keeps the files ref format"); got != 1 {
		t.Errorf("%d lines about the files ref format, want one for all gates:\n%s", got, log)
	}
	for _, id := range []string{"first", "second"} {
		if got := gateRefFormat(t, p.RepoDir(id)); got != "files" {
			t.Errorf("ref format of gate %s = %q, want files", id, got)
		}
	}
	assertOnlyGates(t, p, "first.git", "second.git")
}
