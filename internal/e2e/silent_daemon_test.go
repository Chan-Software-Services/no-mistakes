//go:build e2e && !windows

package e2e

import (
	"slices"
	"strings"
	"syscall"
	"testing"
)

// silentLimit is the health limit the commands run with here: the daemon never
// answers, so a short one changes only how long they take to say so.
var silentLimit = map[string]string{"NM_TEST_DAEMON_HEALTH_TIMEOUT": "1s"}

// silenceDaemon stops the running daemon's process where it stands, so its
// socket still takes connections and nothing ever answers them.
func silenceDaemon(t *testing.T, h *Harness) int {
	t.Helper()
	pid := daemonPIDForRoot(t, h)
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatalf("stop daemon process %d: %v", pid, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGCONT) })
	return pid
}

func startIdleDaemon(t *testing.T, h *Harness) {
	t.Helper()
	if out, err := h.RunInDir(h.WorkDir, "daemon", "start"); err != nil {
		t.Fatalf("daemon start: %v\n%s", err, out)
	}
}

func requireDaemonLeftAlone(t *testing.T, h *Harness, pid int, when string) {
	t.Helper()
	if owners := daemonProcessesForRoot(t, h, when); !slices.Equal(owners, []int{pid}) {
		t.Fatalf("%s: daemons = %v, want only the silent one, %d", when, owners, pid)
	}
}

func stopSilentDaemon(t *testing.T, h *Harness, args ...string) {
	t.Helper()
	out, err := h.RunInDirWithEnv(h.WorkDir, silentLimit, append([]string{"daemon", "stop"}, args...)...)
	t.Logf("daemon stop %v: err=%v\n%s", args, err, out)
	if err != nil {
		t.Fatalf("daemon stop %v did not end a silent daemon: %v\n%s", args, err, out)
	}
	if owners := daemonProcessesForRoot(t, h, "after daemon stop"); len(owners) != 0 {
		t.Fatalf("daemons still running after daemon stop: %v", owners)
	}
}

// A daemon that takes connections and never answers is not one that is not
// running: `daemon start` starts nothing over it, `daemon stop` ends it and
// `daemon restart` replaces it.
func TestSilentDaemon(t *testing.T) {
	t.Run("daemon stop", func(t *testing.T) {
		h := NewHarness(t, SetupOpts{Agent: "claude", Scenario: axiScenario(t)})
		startIdleDaemon(t, h)
		silenceDaemon(t, h)

		stopSilentDaemon(t, h)
		startIdleDaemon(t, h)
	})

	t.Run("daemon stop over a run", func(t *testing.T) {
		h := NewHarness(t, SetupOpts{Agent: "claude", Scenario: axiScenario(t)})
		_, runID := parkRun(t, h)
		pid := silenceDaemon(t, h)

		out, err := h.RunInDirWithEnv(h.WorkDir, silentLimit, "daemon", "stop")
		t.Logf("daemon stop: err=%v\n%s", err, out)
		if err == nil || !strings.Contains(out, runID) {
			t.Fatalf("daemon stop over an active run: err=%v, want a refusal naming %s\n%s", err, runID, out)
		}
		requireDaemonLeftAlone(t, h, pid, "after a refused daemon stop")

		stopSilentDaemon(t, h, "--force")
	})

	t.Run("daemon start", func(t *testing.T) {
		h := NewHarness(t, SetupOpts{Agent: "claude", Scenario: axiScenario(t)})
		startIdleDaemon(t, h)
		pid := silenceDaemon(t, h)

		out, err := h.RunInDirWithEnv(h.WorkDir, silentLimit, "daemon", "start")
		t.Logf("daemon start: err=%v\n%s", err, out)
		requireDaemonLeftAlone(t, h, pid, "after daemon start")
		if err == nil || !strings.Contains(out, "did not answer") || !strings.Contains(out, "daemon stop") {
			t.Fatalf("daemon start: err=%v, want it to say the daemon did not answer and name daemon stop\n%s", err, out)
		}
	})

	t.Run("daemon restart", func(t *testing.T) {
		h := NewHarness(t, SetupOpts{Agent: "claude", Scenario: axiScenario(t)})
		startIdleDaemon(t, h)
		pid := silenceDaemon(t, h)

		out, err := h.RunInDirWithEnv(h.WorkDir, silentLimit, "daemon", "restart")
		t.Logf("daemon restart: err=%v\n%s", err, out)
		if err != nil {
			t.Fatalf("daemon restart did not replace a silent daemon: %v\n%s", err, out)
		}
		if owners := daemonProcessesForRoot(t, h, "after daemon restart"); len(owners) != 1 || owners[0] == pid {
			t.Fatalf("daemons after daemon restart = %v, want one new daemon in place of %d", owners, pid)
		}
	})

	// A binary built from this repository stops before it resets the daemon,
	// so this covers only that the gate guard lets the command through.
	t.Run("update", func(t *testing.T) {
		h := NewHarness(t, SetupOpts{Agent: "claude", Scenario: axiScenario(t)})
		startIdleDaemon(t, h)
		pid := silenceDaemon(t, h)

		out, err := h.RunInDirWithEnv(h.WorkDir, silentLimit, "update")
		t.Logf("update: err=%v\n%s", err, out)
		if err != nil || !strings.Contains(out, "self-update is disabled for fork builds") {
			t.Fatalf("update over a silent daemon: err=%v, want it to reach the fork build's notice\n%s", err, out)
		}
		requireDaemonLeftAlone(t, h, pid, "after update")
	})
}
