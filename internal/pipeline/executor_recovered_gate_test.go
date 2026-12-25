package pipeline

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

const (
	noGateRefusal       = "no step awaiting approval"
	stepMismatchRefusal = `step mismatch: responding to "test" but "ci" is awaiting approval`
)

// heldRecheck is a recovered gate inside the first re-check Resume makes of it
// after a restart, which the test holds open. The gate takes answers the
// whole time, as a gate parked in the same process does during its re-check.
type heldRecheck struct {
	t        *testing.T
	exec     *Executor
	database *db.DB
	runID    string
	// step is the CI gate's step, nil for a gate holdRecheck did not start.
	step *reconcilingApprovalStep
	// release lets the re-check return; it is safe to call more than once.
	release  func()
	done     chan error
	finished bool
}

// holdRecheck starts Resume on a run parked at its CI gate with findings and
// returns once the gate's re-check is running. configure sets how that
// re-check ends once it is released; with none it ends without a verdict.
func holdRecheck(t *testing.T, timeout time.Duration, findings string, configure func(*reconcilingApprovalStep)) *heldRecheck {
	t.Helper()
	database, p, run, repo := setupTest(t)
	run = parkRecoveredGateWithFindings(t, database, run, types.StepCI, findings)

	step := &reconcilingApprovalStep{
		name:    types.StepCI,
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	if configure != nil {
		configure(step)
	}
	var releaseOnce sync.Once
	h := &heldRecheck{
		t:        t,
		database: database,
		runID:    run.ID,
		step:     step,
		release:  func() { releaseOnce.Do(func() { close(step.release) }) },
		done:     make(chan error, 1),
	}
	h.exec = NewExecutor(database, p, nil, nil, []Step{step}, nil)
	h.exec.SetGateReconcileTimings(time.Hour, timeout)
	h.resume(run, repo, step.started)
	return h
}

// resume starts Resume on run and returns once started is closed, which the
// gate's held re-check does.
func (h *heldRecheck) resume(run *db.Run, repo *db.Repo, started <-chan struct{}) {
	t := h.t
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { h.done <- h.exec.Resume(ctx, run, repo, t.TempDir()) }()
	t.Cleanup(func() {
		h.release()
		cancel()
		if h.finished {
			return
		}
		select {
		case <-h.done:
		case <-time.After(5 * time.Second):
			t.Error("recovered executor did not finish")
		}
	})

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the recovered gate's re-check did not start")
	}
}

// wait returns what Resume returned.
func (h *heldRecheck) wait() error {
	h.t.Helper()
	select {
	case err := <-h.done:
		h.finished = true
		return err
	case <-time.After(5 * time.Second):
		h.t.Fatal("the recovered run did not end")
		return nil
	}
}

// requireRun requires the run's stored status and its one step's.
func (h *heldRecheck) requireRun(run types.RunStatus, step types.StepStatus) {
	h.t.Helper()
	got, err := h.database.GetRun(h.runID)
	if err != nil {
		h.t.Fatal(err)
	}
	if got.Status != run || got.AwaitingAgentSince != nil {
		h.t.Fatalf("run = status %s awaiting %v, want %s and no longer parked", got.Status, got.AwaitingAgentSince, run)
	}
	steps, err := h.database.GetStepsByRun(h.runID)
	if err != nil {
		h.t.Fatal(err)
	}
	if len(steps) != 1 || steps[0].Status != step {
		h.t.Fatalf("steps = %+v, want one %s step", steps, step)
	}
}

// requireNoGate requires an answer sent now to be refused as one to a step
// that is not parked.
func (h *heldRecheck) requireNoGate(when string) {
	h.t.Helper()
	if err := h.exec.Respond(types.StepCI, types.ActionApprove, nil); err == nil || err.Error() != noGateRefusal {
		h.t.Fatalf("answer %s = %v, want %q", when, err, noGateRefusal)
	}
}

// TestExecutor_AnAnswerDuringARecoveredGatesRecheckDecidesItOnce holds a
// recovered CI gate inside the re-check Resume makes of it after a restart. The
// gate already takes answers then, so an approval sent meanwhile is accepted,
// a second one is refused as a second answer to a gate always is, and the
// accepted one completes the run once the re-check returns without a verdict:
// it says the gate still stands, its forge call fails, or it outlasts
// gate_reconcile_timeout.
func TestExecutor_AnAnswerDuringARecoveredGatesRecheckDecidesItOnce(t *testing.T) {
	for _, tc := range []struct {
		name      string
		timeout   time.Duration
		configure func(*reconcilingApprovalStep)
	}{
		{name: "the re-check keeps the gate", timeout: time.Minute},
		{
			name:    "the re-check fails",
			timeout: time.Minute,
			configure: func(step *reconcilingApprovalStep) {
				forgeErr := errors.New("forge unreachable")
				step.err.Store(&forgeErr)
			},
		},
		{
			// The step waits for its context once released, and by then the
			// short timeout has long passed.
			name:      "the re-check times out",
			timeout:   time.Millisecond,
			configure: func(step *reconcilingApprovalStep) { step.block = true },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := holdRecheck(t, tc.timeout, recoveredGateFindings, tc.configure)

			// Another step's answer names the gate that is parked, as it does
			// for a gate parked in the same process.
			if err := h.exec.Respond(types.StepTest, types.ActionApprove, nil); err == nil || err.Error() != stepMismatchRefusal {
				t.Fatalf("answer to another step during the re-check = %v, want %q", err, stepMismatchRefusal)
			}
			if err := h.exec.Respond(types.StepCI, types.ActionApprove, nil); err != nil {
				t.Fatalf("an answer to the recovered gate was refused during its re-check: %v", err)
			}
			h.requireNoGate("after one was accepted")

			h.release()
			if err := h.wait(); err != nil {
				t.Fatalf("Resume() error = %v, want the approval to complete the run", err)
			}
			h.requireRun(types.RunCompleted, types.StepStatusCompleted)
			if calls := h.step.calls.Load(); calls != 1 {
				t.Fatalf("the gate was re-checked %d times, want once", calls)
			}
			h.requireNoGate("after the run completed")
		})
	}
}

// TestExecutor_ARecheckThatCompletesTheRecoveredGateFirstLeavesNoGateToAnswer
// covers the re-check that finds the recovered gate obsolete before any answer
// arrives: it completes the gate's step and runs the steps after it. An answer
// to the old gate sent then is refused as any answer to a step that is not
// parked, and the step after the gate runs once.
func TestExecutor_ARecheckThatCompletesTheRecoveredGateFirstLeavesNoGateToAnswer(t *testing.T) {
	database, p, run, repo := setupTest(t)
	run = parkRecoveredGate(t, database, run, types.StepPR, types.StepCI)

	gate := &reconcilingApprovalStep{name: types.StepPR}
	gate.resolved.Store(true)
	entered := make(chan struct{})
	leave := make(chan struct{})
	var leaveOnce sync.Once
	letGo := func() { leaveOnce.Do(func() { close(leave) }) }
	var nextRuns atomic.Int64
	next := &adaptiveCallStep{
		name: types.StepCI,
		fn: func(*StepContext) (*StepOutcome, error) {
			if nextRuns.Add(1) == 1 {
				close(entered)
			}
			<-leave
			return &StepOutcome{}, nil
		},
	}
	exec := NewExecutor(database, p, nil, nil, []Step{gate, next}, nil)

	done := make(chan error, 1)
	go func() { done <- exec.Resume(context.Background(), run, repo, t.TempDir()) }()
	finished := false
	t.Cleanup(func() {
		letGo()
		if finished {
			return
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("recovered executor did not finish")
		}
	})

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the step after the completed gate did not start")
	}
	if err := exec.Respond(types.StepPR, types.ActionApprove, nil); err == nil || err.Error() != noGateRefusal {
		t.Fatalf("answer to a gate its re-check completed = %v, want %q", err, noGateRefusal)
	}

	letGo()
	select {
	case err := <-done:
		finished = true
		if err != nil {
			t.Fatalf("Resume() error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("recovered run did not complete")
	}
	if runs := nextRuns.Load(); runs != 1 {
		t.Fatalf("the step after the gate ran %d times, want once", runs)
	}
}

// TestExecutor_AnAcceptedAnswerBeatsARecheckThatResolvesTheRecoveredGate sends
// an abort while the recovered gate's re-check is about to find the gate
// obsolete. The answer was accepted first, so it decides the gate: the run is
// aborted, and the re-check's verdict does not complete the step.
func TestExecutor_AnAcceptedAnswerBeatsARecheckThatResolvesTheRecoveredGate(t *testing.T) {
	h := holdRecheck(t, time.Minute, recoveredGateFindings, func(step *reconcilingApprovalStep) {
		step.resolved.Store(true)
	})

	if err := h.exec.Respond(types.StepCI, types.ActionAbort, nil); err != nil {
		t.Fatalf("an abort of the recovered gate was refused during its re-check: %v", err)
	}
	h.release()

	if err := h.wait(); err == nil || err.Error() != "step ci: aborted by user" {
		t.Fatalf("Resume() error = %v, want the accepted abort", err)
	}
	h.requireRun(types.RunFailed, types.StepStatusFailed)
	h.requireNoGate("after the abort")
}

// heldAnswerLookStep is a review gate's step whose first look for answered
// review questions is held until release is closed, and then asks for the
// reviewer to be resumed with the answers.
type heldAnswerLookStep struct {
	started chan struct{}
	release chan struct{}
	runs    atomic.Int64
}

func (s *heldAnswerLookStep) Name() types.StepName { return types.StepReview }

func (s *heldAnswerLookStep) Execute(*StepContext) (*StepOutcome, error) {
	s.runs.Add(1)
	return &StepOutcome{}, nil
}

func (s *heldAnswerLookStep) ResumeApprovalGate(*StepContext, string) (types.ApprovalAction, bool, error) {
	close(s.started)
	<-s.release
	return types.ActionAnswer, true, nil
}

// TestExecutor_AnAcceptedAnswerBeatsARecoveredGatesLookThatResumesTheReviewer
// sends an abort while the recovered review gate's look for answers is about to
// ask for the reviewer to be resumed. The abort was accepted first, so it
// decides the gate: the run is aborted and the reviewer is not resumed.
func TestExecutor_AnAcceptedAnswerBeatsARecoveredGatesLookThatResumesTheReviewer(t *testing.T) {
	database, p, run, repo := setupTest(t)
	findings := `{"findings":[{"id":"question-q1","severity":"warning","description":"keep the flag?","action":"ask-user","category":"review-question"}],"summary":"one question"}`
	run = parkRecoveredGateWithFindings(t, database, run, types.StepReview, findings)
	step := &heldAnswerLookStep{started: make(chan struct{}), release: make(chan struct{})}
	h := &heldRecheck{
		t:        t,
		database: database,
		runID:    run.ID,
		release:  sync.OnceFunc(func() { close(step.release) }),
		done:     make(chan error, 1),
	}
	h.exec = NewExecutor(database, p, nil, nil, []Step{step}, nil)
	h.exec.SetGateReconcileTimings(time.Hour, time.Minute)
	h.resume(run, repo, step.started)

	if err := h.exec.Respond(types.StepReview, types.ActionAbort, nil); err != nil {
		t.Fatalf("an abort of the recovered gate was refused during its look for answers: %v", err)
	}
	h.release()

	if err := h.wait(); err == nil || err.Error() != "step review: aborted by user" {
		t.Errorf("Resume() error = %v, want the accepted abort", err)
	}
	if runs := step.runs.Load(); runs != 0 {
		t.Errorf("the review step ran %d times after the abort, want 0", runs)
	}
	h.requireRun(types.RunFailed, types.StepStatusFailed)
}

// TestExecutor_AFatalRecheckOfARecoveredGateFailsTheRunOverAnAcceptedAnswer
// covers the one result of a re-check that outranks an answer: the gate's step
// can no longer stand (a CI gate whose head moved under it). The approval
// accepted during the re-check does not complete the step; the run fails with
// the re-check's error, as it does for a gate parked in the same process.
func TestExecutor_AFatalRecheckOfARecoveredGateFailsTheRunOverAnAcceptedAnswer(t *testing.T) {
	h := holdRecheck(t, time.Minute, recoveredGateFindings, func(step *reconcilingApprovalStep) {
		fatal := error(fmt.Errorf("%w: head continuity lost", ErrFatalGateReconciliation))
		step.err.Store(&fatal)
	})

	if err := h.exec.Respond(types.StepCI, types.ActionApprove, nil); err != nil {
		t.Fatalf("an answer to the recovered gate was refused during its re-check: %v", err)
	}
	h.release()

	err := h.wait()
	if !errors.Is(err, ErrFatalGateReconciliation) {
		t.Fatalf("Resume() error = %v, want the fatal re-check", err)
	}
	const want = "step ci: waiting for approval: fatal gate reconciliation: head continuity lost"
	if err.Error() != want {
		t.Fatalf("Resume() error = %q, want %q", err, want)
	}
	h.requireRun(types.RunFailed, types.StepStatusFailed)
	h.requireNoGate("after the fatal re-check")
}

// TestExecutor_AnswersRacingARecoveredGatesRecheckAreTakenOnce sends the same
// answer from several callers at once while the recovered gate's re-check ends
// under them. One answer is taken, and every other is refused as a second
// answer to a gate always is.
func TestExecutor_AnswersRacingARecoveredGatesRecheckAreTakenOnce(t *testing.T) {
	h := holdRecheck(t, time.Minute, recoveredGateFindings, nil)

	const callers = 8
	var taken, refused atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := h.exec.Respond(types.StepCI, types.ActionApprove, nil)
			switch {
			case err == nil:
				taken.Add(1)
			case err.Error() == noGateRefusal:
				refused.Add(1)
			default:
				t.Errorf("an answer racing the end of the re-check was refused with %q", err)
			}
		}()
	}
	close(start)
	h.release()
	wg.Wait()

	if taken.Load() != 1 || refused.Load() != callers-1 {
		t.Fatalf("%d answers were taken and %d refused, want 1 taken and %d refused", taken.Load(), refused.Load(), callers-1)
	}
	if err := h.wait(); err != nil {
		t.Fatalf("Resume() error = %v, want the approval to complete the run", err)
	}
	h.requireRun(types.RunCompleted, types.StepStatusCompleted)
}

// TestExecutor_ARecoveredGateRefusesAnApprovalItsFindingsForbidDuringTheRecheck
// parks a recovered gate on a finding approval may not wave through. The
// refusal an operator gets once the gate waits is the one they get during the
// re-check too, and the gate stays parked for an answer it does take.
func TestExecutor_ARecoveredGateRefusesAnApprovalItsFindingsForbidDuringTheRecheck(t *testing.T) {
	findings := fmt.Sprintf(`{"findings":[{"id":%q,"severity":"error","description":"the worktree holds an edit no Test turn validated","action":"ask-user"}],"summary":"unvalidated work"}`, types.FindingIDTestAgentUnvalidatedWork)
	h := holdRecheck(t, time.Minute, findings, nil)

	const want = "cannot approve ci: the run worktree holds work no Test turn validated and approval would publish it; inspect it as the findings describe, then use fix to validate it, or abort"
	if err := h.exec.Respond(types.StepCI, types.ActionApprove, nil); err == nil || err.Error() != want {
		t.Fatalf("approval the findings forbid, sent during the re-check = %v, want %q", err, want)
	}
	if err := h.exec.Respond(types.StepCI, types.ActionAbort, nil); err != nil {
		t.Fatalf("an abort after the refused approval was refused: %v", err)
	}
	h.release()

	if err := h.wait(); err == nil || err.Error() != "step ci: aborted by user" {
		t.Fatalf("Resume() error = %v, want the accepted abort", err)
	}
	h.requireRun(types.RunFailed, types.StepStatusFailed)
}

// TestExecutor_RespondRefusalsKeepTheirText pins the two refusals an operator
// meets at a gate parked in the same process: an answer with no gate parked,
// and an answer naming a step other than the parked one.
func TestExecutor_RespondRefusalsKeepTheirText(t *testing.T) {
	database, p, run, repo := setupTest(t)
	step := &reconcilingApprovalStep{name: types.StepCI}
	exec := NewExecutor(database, p, nil, nil, []Step{step}, nil)
	exec.SetGateReconcileTimings(time.Hour, time.Second)

	if err := exec.Respond(types.StepCI, types.ActionApprove, nil); err == nil || err.Error() != noGateRefusal {
		t.Fatalf("answer before any gate parked = %v, want %q", err, noGateRefusal)
	}

	done, _ := startExecutor(t, exec, run, repo, t.TempDir())
	waitForStepStatus(t, database, run.ID, types.StepCI, types.StepStatusAwaitingApproval)

	if err := exec.Respond(types.StepTest, types.ActionApprove, nil); err == nil || err.Error() != stepMismatchRefusal {
		t.Fatalf("answer to another step than the parked one = %v, want %q", err, stepMismatchRefusal)
	}
	if err := exec.Respond(types.StepCI, types.ActionApprove, nil); err != nil {
		t.Fatalf("answer to the parked step was refused: %v", err)
	}
	waitExecutorDone(t, done)
}
