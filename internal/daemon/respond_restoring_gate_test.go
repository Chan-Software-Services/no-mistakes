package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/pipeline/steps"
	"github.com/kunchenguid/no-mistakes/internal/reviewqa"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// TestRecoverOnStartup_AnAnswerToAGateStillBeingRestoredSaysSo is the operator's
// first answer after a daemon restart. The run was parked at its CI gate when
// the daemon stopped, and the restarted daemon asks the forge for the pull
// request's state before it takes answers again. Until the forge replies the
// run is listed as parked, so an answer sent then has to be told why it is
// refused: "no step awaiting approval" contradicts the status the operator has
// just read. The same answer, sent again once the gate is back, is taken.
func TestRecoverOnStartup_AnAnswerToAGateStillBeingRestoredSaysSo(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the forge CLI stand-in that holds its reply is a POSIX shell script")
	}
	tmpDir, err := os.MkdirTemp("", "dtest")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	p := paths.WithRoot(tmpDir)
	if err := p.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	mockClaude := writeMockClaude(t, t.TempDir())
	// The re-check's own timeout is set well past the test, so that on a slow
	// machine the gate cannot give up on the forge and come back before the
	// first answer is sent.
	if err := os.WriteFile(p.ConfigFile(), []byte("agent: claude\ngate_reconcile_timeout: \"10m\"\nagent_path_override:\n  claude: "+mockClaude+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(p.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	run := seedParkedCIRun(t, p, d, "answer-restoring-ci-gate")

	ghDir, ghLog, ghRelease := writeMockGHHoldingPRState(t, t.TempDir())
	t.Setenv("PATH", ghDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunWithOptions(p, d, func() []pipeline.Step { return []pipeline.Step{&steps.CIStep{}} })
	}()
	defer func() {
		// A failure before the release below must not leave the forge lookup
		// holding the recovered run open through shutdown.
		_ = os.WriteFile(ghRelease, nil, 0o644)
		client, dialErr := ipc.Dial(p.Socket())
		if dialErr == nil {
			_ = client.Call(ipc.MethodShutdown, &ipc.ShutdownParams{}, nil)
			_ = client.Close()
		}
		select {
		case <-errCh:
		// Match RunManager.Shutdown's 30-second in-flight drain budget.
		case <-time.After(35 * time.Second):
			t.Error("daemon did not stop")
		}
	}()
	waitForDaemonReady(t, p)

	lookupDeadline := time.Now().Add(30 * time.Second)
	for {
		logData, _ := os.ReadFile(ghLog)
		if strings.Contains(string(logData), "pr view 42") {
			break
		}
		if time.Now().After(lookupDeadline) {
			t.Fatalf("startup recovery never asked the forge for the pull request's state; gh calls: %q", logData)
		}
		time.Sleep(20 * time.Millisecond)
	}

	respond := func() error {
		t.Helper()
		client, err := ipc.Dial(p.Socket())
		if err != nil {
			t.Fatalf("dial daemon: %v", err)
		}
		defer client.Close()
		var response ipc.RespondResult
		return client.Call(ipc.MethodRespond, &ipc.RespondParams{
			RunID:  run.ID,
			Step:   types.StepCI,
			Action: types.ActionSkip,
		}, &response)
	}
	const restoring = "the ci gate is still being restored after a daemon restart; send the response again in a moment"

	// What the operator reads before answering: the run parked at its CI gate.
	client, err := ipc.Dial(p.Socket())
	if err != nil {
		t.Fatalf("dial daemon: %v", err)
	}
	var shown ipc.GetRunResult
	err = client.Call(ipc.MethodGetRun, &ipc.GetRunParams{RunID: run.ID}, &shown)
	_ = client.Close()
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if shown.Run == nil || !shown.Run.AwaitingAgent || len(shown.Run.Steps) != 1 ||
		shown.Run.Steps[0].StepName != types.StepCI || shown.Run.Steps[0].Status != types.StepStatusAwaitingApproval {
		t.Fatalf("run during the restore = %+v, want it shown parked at its ci gate", shown.Run)
	}

	err = respond()
	if err == nil {
		t.Fatal("an answer was taken while the gate's own re-check was still running")
	}
	if !strings.Contains(err.Error(), restoring) {
		t.Fatalf("answer to a gate still being restored was refused with %q, want %q", err, restoring)
	}

	if err := os.WriteFile(ghRelease, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// The operator does as the refusal says. Nothing but that refusal may
	// stand between the release and the answer being taken.
	answerDeadline := time.Now().Add(30 * time.Second)
	for {
		err := respond()
		if err == nil {
			break
		}
		if !strings.Contains(err.Error(), restoring) {
			t.Fatalf("answer sent again was refused with %q", err)
		}
		if time.Now().After(answerDeadline) {
			t.Fatalf("the restored gate never took the answer: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	completed := waitForRunTerminalState(t, d, run.ID)
	if completed.Status != types.RunCompleted || completed.AwaitingAgentSince != nil {
		t.Fatalf("run after the answer = status %s awaiting %v, want completed", completed.Status, completed.AwaitingAgentSince)
	}
	stepResults, err := d.GetStepsByRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(stepResults) != 1 || stepResults[0].Status != types.StepStatusSkipped {
		t.Fatalf("steps after the answer = %+v, want the ci step skipped as answered", stepResults)
	}
}

// heldReviewGateStep is a review step whose recovered gate is held inside the
// re-check Resume makes before it takes answers, until release is closed.
type heldReviewGateStep struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *heldReviewGateStep) Name() types.StepName { return types.StepReview }

func (s *heldReviewGateStep) Execute(*pipeline.StepContext) (*pipeline.StepOutcome, error) {
	return nil, errors.New("a recovered gate that is only restored must not run its step")
}

func (s *heldReviewGateStep) ReconcileApprovalGate(sctx *pipeline.StepContext) (bool, error) {
	s.once.Do(func() { close(s.started) })
	select {
	case <-s.release:
		return false, nil
	case <-sctx.Ctx.Done():
		return false, sctx.Ctx.Err()
	}
}

// TestAnswerReviewQuestionToAGateStillBeingRestoredIsRecordedAndSaysSo answers
// the last open review question while the run's recovered review gate is still
// being restored. The answer is on disk whatever the gate does, so the note
// must not ask for it again, which the refusal an operator's own response gets
// there does; it says why the reviewer was not resumed now.
func TestAnswerReviewQuestionToAGateStillBeingRestoredIsRecordedAndSaysSo(t *testing.T) {
	p := paths.WithRoot(t.TempDir())
	if err := p.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	repo, err := database.InsertRepo(t.TempDir(), "https://github.com/test/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	run, err := database.InsertRun(repo.ID, "feature", "head-1", "base-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := database.UpdateRunStatus(run.ID, types.RunRunning); err != nil {
		t.Fatal(err)
	}
	stepResult, err := database.InsertStepResult(run.ID, types.StepReview)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.StartStep(stepResult.ID); err != nil {
		t.Fatal(err)
	}
	findings := `{"findings":[{"id":"question-q1","severity":"warning","description":"keep the legacy route?","action":"ask-user"}],"summary":"one question"}`
	if err := database.SetStepFindings(stepResult.ID, findings); err != nil {
		t.Fatal(err)
	}
	if _, err := database.InsertReviewStepRound(stepResult.ID, 1, "initial", &findings, nil, "head-1", 1); err != nil {
		t.Fatal(err)
	}
	if err := database.UpdateStepStatusWithDuration(stepResult.ID, types.StepStatusAwaitingApproval, 1); err != nil {
		t.Fatal(err)
	}
	if err := database.SetRunAwaitingAgent(run.ID); err != nil {
		t.Fatal(err)
	}
	run, err = database.GetRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}

	step := &heldReviewGateStep{started: make(chan struct{}), release: make(chan struct{})}
	cfg := &config.Config{Review: config.Review{Conversation: true}}
	exec := pipeline.NewExecutor(database, p, cfg, nil, []pipeline.Step{step}, nil)
	m := NewRunManager(database, p, nil)
	m.mu.Lock()
	m.executors[run.ID] = exec
	m.mu.Unlock()

	dir := conversationDir(p, run.ID)
	appendAgentQuestionLine(t, dir, `{"id":"q1","kind":"question","question":"keep the legacy route?","options":["keep","remove"],"weight":"major"}`)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- exec.Resume(ctx, run, repo, t.TempDir()) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("recovered executor never finished")
		}
	})
	select {
	case <-step.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the recovered gate's re-check did not start")
	}

	result, err := m.HandleAnswerReviewQuestion(run.ID, "q1", "keep", "captain")
	if err != nil {
		t.Fatalf("answer during the restore: %v", err)
	}
	if result == nil || !result.OK || result.Open != 0 || result.Resumed {
		t.Fatalf("result = %+v, want a recorded answer with nothing open and no reviewer resumed", result)
	}
	const want = "recorded; the review gate was not released: it is still being restored after a daemon restart, and checks for answered questions every gate_reconcile_interval once it is back"
	if result.Note != want {
		t.Fatalf("note = %q, want %q", result.Note, want)
	}
	conv, err := reviewqa.Load(dir)
	if err != nil {
		t.Fatalf("load conversation: %v", err)
	}
	if len(conv.Open()) != 0 || len(conv.Answered()) != 1 {
		t.Fatalf("conversation after the answer = %d open, %d answered, want the one question answered", len(conv.Open()), len(conv.Answered()))
	}
}
