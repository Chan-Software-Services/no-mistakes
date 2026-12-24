package pipeline

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

const (
	noGateRefusal        = "no step awaiting approval"
	restoringGateRefusal = "the ci gate is still being restored after a daemon restart; send the response again in a moment"
)

// heldRestore is a recovered CI gate whose re-check Resume has entered and the
// test holds open: the run is listed as parked, and the gate takes no answers
// until release.
type heldRestore struct {
	t        *testing.T
	exec     *Executor
	database *db.DB
	runID    string
	// release lets the re-check return; it is safe to call more than once.
	release func()
	// restored receives once Resume announces the gate it has given back,
	// which it does only after the gate takes answers.
	restored chan struct{}
	done     chan error
	finished bool
}

// holdRestore starts Resume on a run parked at its CI gate and returns once the
// gate's re-check is running. configure sets how that re-check ends once it is
// released; with none it ends without a verdict.
func holdRestore(t *testing.T, timeout time.Duration, configure func(*reconcilingApprovalStep)) *heldRestore {
	t.Helper()
	database, p, run, repo := setupTest(t)
	run = parkRecoveredGate(t, database, run, types.StepCI)

	step := &reconcilingApprovalStep{
		name:    types.StepCI,
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	if configure != nil {
		configure(step)
	}
	var releaseOnce sync.Once
	h := &heldRestore{
		t:        t,
		database: database,
		runID:    run.ID,
		release:  func() { releaseOnce.Do(func() { close(step.release) }) },
		restored: make(chan struct{}, 1),
		done:     make(chan error, 1),
	}
	h.exec = NewExecutor(database, p, nil, nil, []Step{step}, func(event ipc.Event) {
		if event.Type == ipc.EventStepCompleted && event.Status != nil && *event.Status == string(types.StepStatusAwaitingApproval) {
			select {
			case h.restored <- struct{}{}:
			default:
			}
		}
	})
	h.exec.SetGateReconcileTimings(time.Hour, timeout)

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
	case <-step.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the recovered gate's re-check did not start")
	}
	return h
}

// requireRefusedAsRestoring answers the held gate and requires the refusal that
// names the restore.
func (h *heldRestore) requireRefusedAsRestoring() {
	h.t.Helper()
	err := h.exec.Respond(types.StepCI, types.ActionApprove, nil)
	if err == nil {
		h.t.Fatal("an answer was taken while the gate's re-check was still running")
	}
	if !errors.Is(err, ErrGateRestoring) || err.Error() != restoringGateRefusal {
		h.t.Fatalf("answer to the gate being restored was refused with %q, want %q", err, restoringGateRefusal)
	}
}

// waitRestored releases the re-check and waits for the gate to come back.
func (h *heldRestore) waitRestored() {
	h.t.Helper()
	h.release()
	select {
	case <-h.restored:
	case <-time.After(5 * time.Second):
		h.t.Fatal("the recovered gate was never restored")
	}
}

// requireRunCompleted waits for Resume to return and requires the approval to
// have completed the run.
func (h *heldRestore) requireRunCompleted() {
	h.t.Helper()
	select {
	case err := <-h.done:
		h.finished = true
		if err != nil {
			h.t.Fatalf("Resume() error = %v, want the approval to complete the run", err)
		}
	case <-time.After(5 * time.Second):
		h.t.Fatal("the approval did not complete the recovered run")
	}
	got, err := h.database.GetRun(h.runID)
	if err != nil {
		h.t.Fatal(err)
	}
	if got.Status != types.RunCompleted || got.AwaitingAgentSince != nil {
		h.t.Fatalf("run after the approval = status %s awaiting %v, want completed", got.Status, got.AwaitingAgentSince)
	}
}

// TestExecutor_ResumeRefusesAnAnswerToTheGateItIsStillRestoring holds a
// recovered CI gate inside the re-check Resume makes before it takes answers.
// The run is already listed as parked then, so an answer to that gate is
// refused by naming the restore, never taken early (the re-check may still
// complete or fail the gate) and never told that nothing awaits approval. The
// same answer is taken once the gate is back.
func TestExecutor_ResumeRefusesAnAnswerToTheGateItIsStillRestoring(t *testing.T) {
	h := holdRestore(t, time.Minute, nil)

	h.requireRefusedAsRestoring()
	// Only the gate's own step is being restored: another step's answer is
	// refused as it is with no restore under way.
	if err := h.exec.Respond(types.StepTest, types.ActionApprove, nil); err == nil || err.Error() != noGateRefusal {
		t.Fatalf("answer to another step during the restore = %v, want %q", err, noGateRefusal)
	}

	h.waitRestored()
	if err := h.exec.Respond(types.StepCI, types.ActionApprove, nil); err != nil {
		t.Fatalf("the same answer after the restore was refused: %v", err)
	}
	h.requireRunCompleted()
	if err := h.exec.Respond(types.StepCI, types.ActionApprove, nil); err == nil || err.Error() != noGateRefusal {
		t.Fatalf("answer after the run completed = %v, want %q", err, noGateRefusal)
	}
}

// TestExecutor_ARestoreThatEndsWithoutAVerdictGivesTheGateBack covers the
// re-check that cannot say whether the gate still stands: the forge call fails,
// or outlasts gate_reconcile_timeout. The gate is kept, so the restore ends and
// the answer that was refused during it is taken.
func TestExecutor_ARestoreThatEndsWithoutAVerdictGivesTheGateBack(t *testing.T) {
	for _, tc := range []struct {
		name      string
		timeout   time.Duration
		configure func(*reconcilingApprovalStep)
	}{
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
			h := holdRestore(t, tc.timeout, tc.configure)
			h.requireRefusedAsRestoring()
			h.waitRestored()
			if err := h.exec.Respond(types.StepCI, types.ActionApprove, nil); err != nil {
				t.Fatalf("the same answer after the restore was refused: %v", err)
			}
			h.requireRunCompleted()
		})
	}
}

// TestExecutor_AnswersRacingTheEndOfARestoreAreTakenOnce sends the same answer
// from several callers at once while the restore ends under them. A caller told
// that the gate is still being restored tries again. One answer is taken, and
// every other is refused as a second answer to a gate always is.
func TestExecutor_AnswersRacingTheEndOfARestoreAreTakenOnce(t *testing.T) {
	h := holdRestore(t, time.Minute, nil)
	h.requireRefusedAsRestoring()

	const callers = 8
	var taken, refused atomic.Int64
	var wg sync.WaitGroup
	deadline := time.Now().Add(10 * time.Second)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(deadline) {
				err := h.exec.Respond(types.StepCI, types.ActionApprove, nil)
				switch {
				case err == nil:
					taken.Add(1)
					return
				case errors.Is(err, ErrGateRestoring):
					runtime.Gosched()
				case err.Error() == noGateRefusal:
					refused.Add(1)
					return
				default:
					t.Errorf("an answer racing the end of the restore was refused with %q", err)
					return
				}
			}
			t.Error("an answer was still refused as restoring long after the restore ended")
		}()
	}
	h.release()
	wg.Wait()

	if taken.Load() != 1 || refused.Load() != callers-1 {
		t.Fatalf("%d answers were taken and %d refused, want 1 taken and %d refused", taken.Load(), refused.Load(), callers-1)
	}
	h.requireRunCompleted()
}

// TestExecutor_AGateTheRestoreCompletedIsNoLongerBeingRestored covers the
// restore that ends without the gate coming back: the re-check finds the gate
// obsolete, completes its step and runs the steps after it. An answer to the
// old gate sent then is refused as any answer to a step that is not parked.
func TestExecutor_AGateTheRestoreCompletedIsNoLongerBeingRestored(t *testing.T) {
	database, p, run, repo := setupTest(t)
	run = parkRecoveredGate(t, database, run, types.StepPR, types.StepCI)

	gate := &reconcilingApprovalStep{name: types.StepPR}
	gate.resolved.Store(true)
	entered := make(chan struct{})
	leave := make(chan struct{})
	var leaveOnce sync.Once
	letGo := func() { leaveOnce.Do(func() { close(leave) }) }
	next := &adaptiveCallStep{
		name: types.StepCI,
		fn: func(*StepContext) (*StepOutcome, error) {
			close(entered)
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
		t.Fatalf("answer to a gate the restore completed = %v, want %q", err, noGateRefusal)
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
}

// TestExecutor_RespondRefusalsWithNoRestoreKeepTheirText pins the two refusals
// an operator meets outside a restore: an answer with no gate parked, and an
// answer naming a step other than the parked one.
func TestExecutor_RespondRefusalsWithNoRestoreKeepTheirText(t *testing.T) {
	database, p, run, repo := setupTest(t)
	step := &reconcilingApprovalStep{name: types.StepCI}
	exec := NewExecutor(database, p, nil, nil, []Step{step}, nil)
	exec.SetGateReconcileTimings(time.Hour, time.Second)

	if err := exec.Respond(types.StepCI, types.ActionApprove, nil); err == nil || err.Error() != noGateRefusal {
		t.Fatalf("answer before any gate parked = %v, want %q", err, noGateRefusal)
	}

	done, _ := startExecutor(t, exec, run, repo, t.TempDir())
	waitForStepStatus(t, database, run.ID, types.StepCI, types.StepStatusAwaitingApproval)

	const mismatch = `step mismatch: responding to "test" but "ci" is awaiting approval`
	if err := exec.Respond(types.StepTest, types.ActionApprove, nil); err == nil || err.Error() != mismatch {
		t.Fatalf("answer to another step than the parked one = %v, want %q", err, mismatch)
	}
	if err := exec.Respond(types.StepCI, types.ActionApprove, nil); err != nil {
		t.Fatalf("answer to the parked step was refused: %v", err)
	}
	waitExecutorDone(t, done)
}
