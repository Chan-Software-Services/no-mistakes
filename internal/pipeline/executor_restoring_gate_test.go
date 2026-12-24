package pipeline

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

const (
	noGateRefusal        = "no step awaiting approval"
	restoringGateRefusal = "the ci gate is still being restored after a daemon restart; send the response again in a moment"
)

// TestExecutor_ResumeRefusesAnAnswerToTheGateItIsStillRestoring holds a
// recovered CI gate inside the re-check Resume makes before it takes answers.
// The run is already listed as parked then, so an answer to that gate is
// refused by naming the restore, never taken early (the re-check may still
// complete or fail the gate) and never told that nothing awaits approval. The
// same answer is taken once the gate is back.
func TestExecutor_ResumeRefusesAnAnswerToTheGateItIsStillRestoring(t *testing.T) {
	database, p, run, repo := setupTest(t)
	run = parkRecoveredGate(t, database, run, types.StepCI)

	step := &reconcilingApprovalStep{
		name:    types.StepCI,
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(step.release) }) }
	// Resume announces the restored gate only after it takes answers.
	restored := make(chan struct{}, 1)
	exec := NewExecutor(database, p, nil, nil, []Step{step}, func(event ipc.Event) {
		if event.Type == ipc.EventStepCompleted && event.Status != nil && *event.Status == string(types.StepStatusAwaitingApproval) {
			select {
			case restored <- struct{}{}:
			default:
			}
		}
	})
	exec.SetGateReconcileTimings(time.Hour, time.Minute)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- exec.Resume(ctx, run, repo, t.TempDir()) }()
	finished := false
	t.Cleanup(func() {
		release()
		cancel()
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
	case <-step.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the recovered gate's re-check did not start")
	}

	err := exec.Respond(types.StepCI, types.ActionApprove, nil)
	if err == nil {
		t.Fatal("an answer was taken while the gate's re-check was still running")
	}
	if !errors.Is(err, ErrGateRestoring) || err.Error() != restoringGateRefusal {
		t.Fatalf("answer to the gate being restored was refused with %q, want %q", err, restoringGateRefusal)
	}
	// Only the gate's own step is being restored: another step's answer is
	// refused as it is with no restore under way.
	if err := exec.Respond(types.StepTest, types.ActionApprove, nil); err == nil || err.Error() != noGateRefusal {
		t.Fatalf("answer to another step during the restore = %v, want %q", err, noGateRefusal)
	}

	release()
	select {
	case <-restored:
	case <-time.After(5 * time.Second):
		t.Fatal("the recovered gate was never restored")
	}
	if err := exec.Respond(types.StepCI, types.ActionApprove, nil); err != nil {
		t.Fatalf("the same answer after the restore was refused: %v", err)
	}
	select {
	case err := <-done:
		finished = true
		if err != nil {
			t.Fatalf("Resume() error = %v, want the approval to complete the run", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the approval did not complete the recovered run")
	}

	got, err := database.GetRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != types.RunCompleted || got.AwaitingAgentSince != nil {
		t.Fatalf("run after the approval = status %s awaiting %v, want completed", got.Status, got.AwaitingAgentSince)
	}
	if err := exec.Respond(types.StepCI, types.ActionApprove, nil); err == nil || err.Error() != noGateRefusal {
		t.Fatalf("answer after the run completed = %v, want %q", err, noGateRefusal)
	}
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
