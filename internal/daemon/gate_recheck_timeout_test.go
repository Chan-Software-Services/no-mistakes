package daemon

import (
	"bytes"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/pipeline/steps"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// lockedLog collects what the daemon logs while its goroutines are writing.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// TestRecoverOnStartup_ARecheckThatRunsOutOfTimeLeavesTheRunParked parks a run
// at its CI gate under a gate_reconcile_timeout that is over before the
// re-check's first git call. Nothing rewrote the branch, so the run stays
// parked, is re-checked again, and still takes the operator's answer.
func TestRecoverOnStartup_ARecheckThatRunsOutOfTimeLeavesTheRunParked(t *testing.T) {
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
	if err := os.WriteFile(p.ConfigFile(), []byte("agent: claude\ngate_reconcile_interval: \"20ms\"\ngate_reconcile_timeout: \"1ns\"\nagent_path_override:\n  claude: "+mockClaude+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(p.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	run := seedParkedCIRun(t, p, d, "slow-recheck-ci-gate")

	ghDir, _ := writeMockGHState(t, t.TempDir(), "OPEN")
	t.Setenv("PATH", ghDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	daemonLog := &lockedLog{}
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(daemonLog, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(oldLogger) })
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunWithOptions(p, d, func() []pipeline.Step { return []pipeline.Step{&steps.CIStep{}} })
	}()
	defer func() {
		client, dialErr := ipc.Dial(p.Socket())
		if dialErr == nil {
			_ = client.Call(ipc.MethodShutdown, &ipc.ShutdownParams{}, nil)
			_ = client.Close()
		}
		select {
		case <-errCh:
		case <-time.After(waitLimit):
			t.Error("daemon did not stop")
		}
	}()
	waitForDaemonReady(t, p)

	// Two warnings: the re-check ran out of time, and was asked again.
	deadline := time.Now().Add(waitLimit)
	for strings.Count(daemonLog.String(), "could not reconcile parked ci gate; preserving it") < 2 {
		parked, err := d.GetRun(run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if parked.Status != types.RunRunning {
			reason := ""
			if parked.Error != nil {
				reason = *parked.Error
			}
			t.Fatalf("parked run ended as %s: %q", parked.Status, reason)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the parked gate was not re-checked twice; daemon log:\n%s", daemonLog.String())
		}
		time.Sleep(20 * time.Millisecond)
	}

	client, err := ipc.Dial(p.Socket())
	if err != nil {
		t.Fatalf("dial daemon: %v", err)
	}
	defer client.Close()
	var response ipc.RespondResult
	if err := client.Call(ipc.MethodRespond, &ipc.RespondParams{
		RunID:  run.ID,
		Step:   types.StepCI,
		Action: types.ActionSkip,
	}, &response); err != nil {
		t.Fatalf("answer the parked gate: %v", err)
	}
	completed := waitForRunTerminalState(t, d, run.ID)
	if completed.Status != types.RunCompleted {
		t.Fatalf("run after the answer = %s, want completed", completed.Status)
	}
}
