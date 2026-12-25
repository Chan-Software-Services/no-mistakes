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

// TestRecoverOnStartup_AnAnswerDuringTheRecoveredGatesRecheckIsTaken is the
// operator's first answer after a daemon restart. The run was parked at its CI
// gate when the daemon stopped, and the restarted daemon asks the forge for the
// pull request's state as soon as the gate is back. The run is listed as parked
// while the forge has not replied, and an answer sent then is taken as it is
// for a gate parked in the same process: it decides the gate once the re-check
// returns without having completed it.
func TestRecoverOnStartup_AnAnswerDuringTheRecoveredGatesRecheckIsTaken(t *testing.T) {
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
	// machine the gate cannot give up on the forge before the answer is sent.
	if err := os.WriteFile(p.ConfigFile(), []byte("agent: claude\ngate_reconcile_timeout: \"10m\"\nagent_path_override:\n  claude: "+mockClaude+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(p.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	run := seedParkedCIRun(t, p, d, "answer-recovered-ci-gate")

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
		t.Fatalf("run during the re-check = %+v, want it shown parked at its ci gate", shown.Run)
	}

	if err := respond(); err != nil {
		t.Fatalf("an answer to the parked gate was refused while its re-check was running: %v", err)
	}
	// The gate takes one answer. The second is refused as a second answer to
	// any gate is, while the first still waits for the re-check to return.
	if err := respond(); err == nil || !strings.Contains(err.Error(), "no step awaiting approval") {
		t.Fatalf("a second answer during the re-check = %v, want it refused as no step awaiting approval", err)
	}
	held, err := d.GetRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if held.Status != types.RunRunning {
		t.Fatalf("run status while the re-check is held = %s, want running: the answer acts once the re-check returns", held.Status)
	}

	// The forge answers that the pull request is still open, which leaves the
	// gate standing, so the answer already taken is what decides it.
	if err := os.WriteFile(ghRelease, nil, 0o644); err != nil {
		t.Fatal(err)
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

// heldReviewGateStep is a review step whose recovered gate is held inside its
// first look for answered questions until release is closed. It then reports
// what the real review step reports once nothing is open: resume the reviewer
// with the answers.
type heldReviewGateStep struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once

	mu         sync.Mutex
	executions int
}

func (s *heldReviewGateStep) Name() types.StepName { return types.StepReview }

func (s *heldReviewGateStep) Execute(sctx *pipeline.StepContext) (*pipeline.StepOutcome, error) {
	s.mu.Lock()
	s.executions++
	s.mu.Unlock()
	if sctx.Fixing {
		return nil, errors.New("an answer is not a fix round; Fixing must stay false")
	}
	if !sctx.FinalizingAnswers {
		return nil, errors.New("the answered gate did not reach the step as a finalize turn")
	}
	return &pipeline.StepOutcome{}, nil
}

func (s *heldReviewGateStep) ResumeApprovalGate(sctx *pipeline.StepContext, _ string) (types.ApprovalAction, bool, error) {
	s.once.Do(func() { close(s.started) })
	select {
	case <-s.release:
		return types.ActionAnswer, true, nil
	case <-sctx.Ctx.Done():
		return "", false, sctx.Ctx.Err()
	}
}

func (s *heldReviewGateStep) executionCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.executions
}

// TestAnswerReviewQuestionDuringARecoveredGatesRecheckResumesTheReviewerOnce
// answers the last open review question while the run's recovered review gate
// is making its first look for answered questions after a daemon restart. The
// gate takes answers by then, so the answer is accepted as at a gate parked in
// the same process, and the run completes with one answer round. The look that
// was under way asks for the same, so this test cannot tell which of the two
// released the gate. That an accepted response beats the look is held by
// TestExecutor_AnAcceptedAnswerBeatsARecoveredGatesLookThatResumesTheReviewer
// in internal/pipeline.
func TestAnswerReviewQuestionDuringARecoveredGatesRecheckResumesTheReviewerOnce(t *testing.T) {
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
	findings := `{"findings":[{"id":"question-q1","severity":"warning","description":"keep the legacy route?","action":"ask-user","category":"review-question"}],"summary":"one question"}`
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
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- exec.Resume(ctx, run, repo, t.TempDir()) }()
	finished := false
	t.Cleanup(func() {
		if finished {
			return
		}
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
		t.Fatal("the recovered gate's first look for answers did not start")
	}

	result, err := m.HandleAnswerReviewQuestion(run.ID, "q1", "keep", "captain")
	if err != nil {
		t.Fatalf("answer during the recovered gate's first look: %v", err)
	}
	if result == nil || !result.OK || result.Open != 0 || !result.Resumed {
		t.Fatalf("result = %+v, want a recorded answer with nothing open and the reviewer resumed", result)
	}
	const want = "recorded; every question is answered and the reviewer was resumed"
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
	if n := step.executionCount(); n != 0 {
		t.Fatalf("the review step ran %d times while the gate's look for answers was held, want 0", n)
	}

	close(step.release)
	select {
	case err := <-done:
		finished = true
		if err != nil {
			t.Fatalf("resume after the answer: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the answered gate never let the run go on")
	}
	if n := step.executionCount(); n != 1 {
		t.Fatalf("the review step ran %d times after one answer, want 1", n)
	}
	rounds, err := database.GetRoundsByStep(stepResult.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rounds) != 2 || rounds[1].Trigger != "answer" {
		t.Fatalf("review rounds = %+v, want the parked round and one answer round", rounds)
	}
	got, err := database.GetRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != types.RunCompleted {
		t.Fatalf("run status = %s, want %s", got.Status, types.RunCompleted)
	}
}
