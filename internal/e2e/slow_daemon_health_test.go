//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/types"
)

// slowHealthReply is longer than a command may give a daemon to answer when it
// has no listener to wait on, and far shorter than the wait for one it has.
const slowHealthReply = time.Second

// holdHealthReplies stands in front of the running daemon's socket and holds
// back each health request for delay, as a busy machine does to a live daemon.
// Every other request passes straight through to the real daemon.
func holdHealthReplies(t *testing.T, h *Harness, delay time.Duration) {
	t.Helper()
	socket := h.NMHome + "/socket"
	behind := socket + ".behind"
	if err := os.Rename(socket, behind); err != nil {
		t.Fatalf("move daemon socket aside: %v", err)
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatalf("listen in front of the daemon: %v", err)
	}
	// A command may replace the daemon, and so this path, while the test
	// runs, so closing the listener must not remove whatever is there then.
	listener.SetUnlinkOnClose(false)
	ours, err := os.Stat(socket)
	if err != nil {
		t.Fatalf("stat stand-in socket: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				forwardHoldingHealth(client, behind, delay)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		if now, err := os.Stat(socket); err == nil && os.SameFile(ours, now) {
			_ = os.Rename(behind, socket)
		}
		wg.Wait()
	})
}

func forwardHoldingHealth(client net.Conn, behind string, delay time.Duration) {
	defer client.Close()
	daemonConn, err := net.Dial("unix", behind)
	if err != nil {
		return
	}
	defer daemonConn.Close()
	replies := make(chan struct{})
	go func() {
		defer close(replies)
		_, _ = io.Copy(client, daemonConn)
		_ = client.Close()
	}()
	requests := bufio.NewReader(client)
	for {
		line, err := requests.ReadBytes('\n')
		if bytes.Contains(line, []byte(`"method":"health"`)) {
			time.Sleep(delay)
		}
		if _, werr := daemonConn.Write(line); werr != nil || err != nil {
			break
		}
	}
	_ = daemonConn.Close()
	<-replies
}

// parkRun starts a run in h and returns it parked at the review gate, with the
// worktree it was started from.
func parkRun(t *testing.T, h *Harness) (operator, runID string) {
	t.Helper()
	h.CommitChange("init-slow", "seed.txt", "seed\n", "seed slow daemon init")
	initWorktree := h.AddWorktree("init-slow")
	if out, err := h.RunInDir(initWorktree, "init"); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	h.CommitChange("feature/slow-daemon", "feature.txt", "value\n", "add feature")
	operator = h.AddWorktree("feature/slow-daemon")
	out, err := h.RunInDir(operator, "axi", "run", "--intent", "add the feature value")
	if err != nil || !strings.Contains(out, "axi-1") {
		t.Fatalf("review gate: %v\n%s", err, out)
	}
	run := h.ActiveRun("feature/slow-daemon")
	if run == nil {
		t.Fatal("no active run parked at the review gate")
	}
	return operator, run.ID
}

// A daemon that is alive but slow to answer its health check is a running
// daemon: no command may pass over its run, or take its place.
func TestSlowDaemonHealthReplyIsStillARunningDaemon(t *testing.T) {
	abort := func(args ...string) func(*testing.T) {
		return func(t *testing.T) {
			h := NewHarness(t, SetupOpts{Agent: "claude", Scenario: axiScenario(t)})
			operator, runID := parkRun(t, h)
			holdHealthReplies(t, h, slowHealthReply)

			if len(args) > 0 {
				args = append(args, runID)
			}
			out, err := h.RunInDir(operator, append([]string{"axi", "abort"}, args...)...)
			t.Logf("axi abort %v: err=%v\n%s", args, err, out)
			if err != nil {
				t.Fatalf("axi abort failed against a slow daemon: %v\n%s", err, out)
			}
			h.waitForRunStatus("feature/slow-daemon", 30*time.Second, func(status types.RunStatus) bool {
				return status == types.RunCancelled
			}, "be cancelled")
		}
	}
	t.Run("axi abort", abort())
	t.Run("axi abort --run", abort("--run"))

	t.Run("daemon start", func(t *testing.T) {
		h := NewHarness(t, SetupOpts{Agent: "claude", Scenario: axiScenario(t)})
		operator, runID := parkRun(t, h)
		before := daemonPIDForRoot(t, h)
		holdHealthReplies(t, h, slowHealthReply)

		out, err := h.RunInDir(operator, "daemon", "start")
		t.Logf("daemon start: err=%v\n%s", err, out)
		owners := daemonProcessesForRoot(t, h, "after daemon start")
		if len(owners) != 1 || owners[0] != before {
			t.Fatalf("daemon start against a slow daemon %d left daemons %v, want it untouched", before, owners)
		}
		// The answer any running daemon gets, however fast it replies.
		if err == nil || !strings.Contains(out, "daemon already running") {
			t.Fatalf("daemon start: err=%v, want it to report the daemon already running\n%s", err, out)
		}
		if run := h.RunInfo(runID); run.Status != types.RunRunning {
			t.Fatalf("run status after daemon start = %s, want it still running", run.Status)
		}
	})
}
