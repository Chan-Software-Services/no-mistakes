//go:build !windows

package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// callerChildEnv gates TestSilentDaemonCallerChild, which only the child run
// started by TestASilentDaemonsOwnProcessIsRefused may run. Its value is the
// NM_HOME that child is to use.
const callerChildEnv = "NM_CLI_SILENT_DAEMON_CALLER_ROOT"

// A process the daemon started must not end it, and a daemon that does not
// answer cannot say which processes those are. The command then walks its own
// ancestry to the recorded daemon PID. A shell stands for the daemon here: its
// PID is recorded and it starts the command, while this process holds the
// socket and answers no health check.
func TestASilentDaemonsOwnProcessIsRefused(t *testing.T) {
	slowHealth := []string{"NM_TEST_DAEMON_HEALTH_TIMEOUT=100ms"}
	// No connection can be made within this.
	noConnect := []string{"NM_DAEMON_CONNECT_TIMEOUT=1ns"}
	for _, tc := range []struct {
		name       string
		env        []string
		config     string
		noDB       bool
		age        time.Duration // of the PID record, before the shell's start
		ownPS      bool          // PATH leads with a ps of the caller's own
		agentStep  bool          // the shell is a step's agent, not the daemon
		linkedRoot bool          // NM_HOME is a link the daemon cannot be dialed through
		command    string
		want       string
	}{
		{name: "health check unanswered", env: slowHealth, command: "stop", want: "nested_gate_context"},
		{name: "connection timed out", env: noConnect, command: "stop", want: "nested_gate_context"},
		{name: "configured connect timeout", config: "daemon_connect_timeout: 1ns\n", command: "stop", want: "nested_gate_context"},
		{name: "unreadable database", env: slowHealth, noDB: true, command: "stop", want: "nested_gate_context"},
		{name: "record of another process", env: slowHealth, age: time.Hour, command: "start", want: "did not answer"},
		{name: "caller's PATH", env: slowHealth, ownPS: true, command: "stop", want: "nested_gate_context"},
		{name: "caller's time zone", env: append([]string{"TZ=AAA-5"}, slowHealth...), command: "stop", want: "nested_gate_context"},
		{name: "agent of an active step", env: slowHealth, agentStep: true, command: "stop", want: "nested_gate_context"},
		{name: "socket that cannot be dialed", linkedRoot: true, command: "stop", want: "nested_gate_context"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, runID := setupRegisteredRepo(t)
			if tc.config != "" {
				if err := os.WriteFile(p.ConfigFile(), []byte(tc.config), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tc.noDB {
				if err := os.WriteFile(p.DB(), []byte("not a database"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			serveSilentDaemon(t, p, 0)
			binary, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}

			root := p.Root()
			if tc.linkedRoot {
				// Longer than a Unix socket address holds.
				root = filepath.Join(t.TempDir(), strings.Repeat("r", 120))
				if err := os.Symlink(p.Root(), root); err != nil {
					t.Fatal(err)
				}
			}
			env := tc.env
			if tc.ownPS {
				env = append([]string{"PATH=" + standInPS(t)}, env...)
			}

			// "exit $?" keeps the shell from replacing itself with the child.
			shell := exec.Command("sh", "-c", `read go; "$@"; exit $?`, "sh",
				binary, "-test.run=^TestSilentDaemonCallerChild$", "-test.count=1", "-test.v", "-test.timeout=1m")
			shell.Env = append(append(os.Environ(), callerChildEnv+"="+root,
				"NM_CLI_SILENT_DAEMON_CALLER_COMMAND="+tc.command,
				"NM_CLI_SILENT_DAEMON_CALLER_WANT="+tc.want), env...)
			stdin, err := shell.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			shell.Stdout, shell.Stderr = &out, &out
			shell.WaitDelay = time.Minute
			if err := shell.Start(); err != nil {
				t.Fatal(err)
			}
			daemonPID := shell.Process.Pid
			if tc.agentStep {
				recordAgentPID(t, p, runID, shell.Process.Pid)
				daemonPID = 1 << 30 // no process has it
			}
			record, err := json.Marshal(map[string]any{"pid": daemonPID, "started_at": time.Now().Add(-tc.age).UTC()})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p.PIDFile(), record, 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(stdin, "go\n"); err != nil {
				t.Fatal(err)
			}

			if err := shell.Wait(); err != nil {
				t.Fatalf("the process standing for the daemon: %v, want it alive until the command returns\n%s", err, out.String())
			}
			if !strings.Contains(out.String(), "--- PASS: TestSilentDaemonCallerChild") {
				t.Fatalf("the child did not run its check:\n%s", out.String())
			}
		})
	}
}

// standInPS is a PATH led by a ps of the caller's own, whose answers the guard
// must not rest on.
func standInPS(t *testing.T) string {
	t.Helper()
	ps, err := exec.LookPath("ps")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in *ppid=*) exit 1 ;; esac\nexec '%s' \"$@\"\n", ps)
	if err := os.WriteFile(filepath.Join(bin, "ps"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin + string(os.PathListSeparator) + os.Getenv("PATH")
}

// recordAgentPID records pid as the agent of a running step of the run.
func recordAgentPID(t *testing.T, p *paths.Paths, runID string, pid int) {
	t.Helper()
	database, err := db.Open(p.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	step, err := database.InsertStepResult(runID, types.StepReview)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.StartStep(step.ID); err != nil {
		t.Fatal(err)
	}
	if err := database.SetStepAgentActivity(step.ID, "agent started", &pid); err != nil {
		t.Fatal(err)
	}
}

func TestSilentDaemonCallerChild(t *testing.T) {
	root := os.Getenv(callerChildEnv)
	if root == "" {
		t.Skip("only a child run of TestASilentDaemonsOwnProcessIsRefused runs a command")
	}
	t.Setenv("NM_HOME", root)
	command, want := os.Getenv("NM_CLI_SILENT_DAEMON_CALLER_COMMAND"), os.Getenv("NM_CLI_SILENT_DAEMON_CALLER_WANT")
	args := []string{"daemon", command}
	if command == "stop" {
		args = append(args, "--force")
	}
	out, err := executeCmd(args...)
	if got := fmt.Sprint(out, err); err == nil || !strings.Contains(got, want) {
		t.Fatalf("%v from under the recorded daemon: %s, want %q", args, got, want)
	}
}
