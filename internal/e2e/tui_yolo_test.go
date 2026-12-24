//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// TestTUIYoloFixesAGateParkedBeforeAttach is the operator who attaches to a
// run already parked at Review and presses yolo as soon as the run is drawn.
// The TUI's first authoritative read is usually still in flight at that
// keypress, so yolo cannot act on it then; it must act once the read lands,
// since a gate parked on a human sends no later event. It used to stay on,
// "end yolo" in the action bar, with the gate never resolved. Whether the read
// has landed by the keypress is a race here, so this journey can pass without
// that fix on a run where the read lands first;
// TestModel_Yolo_ActsWhenTheReconcileInFlightAtTheKeypressLands pins the
// order. Yolo must then approve the fix review the rereview parks: an event
// that arrived before its fix started used to approve the first gate again,
// which the daemon refused, and that approval kept yolo from answering the fix
// review, so the run stayed parked there.
func TestTUIYoloFixesAGateParkedBeforeAttach(t *testing.T) {
	if reason := tuiDriverUnavailable(); reason != "" {
		t.Skip(reason)
	}

	h := NewHarness(t, SetupOpts{Agent: "claude", Scenario: axiScenario(t)})
	h.CommitChange("init-tui-yolo", "seed.txt", "seed\n", "seed for the tui yolo journey")
	initWorktree := h.AddWorktree("init-tui-yolo")
	if out, err := h.RunInDir(initWorktree, "init"); err != nil {
		t.Fatalf("nm init: %v\n%s", err, out)
	}

	branch := "feature/tui-yolo"
	h.CommitChange(branch, "feature.txt", "flag = true\n", "add the feature flag")
	fw := h.AddWorktree(branch)
	if out, err := h.RunInDir(fw, "axi", "run", "--intent", "wire the feature flag into the config loader"); err != nil {
		t.Fatalf("axi run: %v\n%s", err, out)
	}
	if gated := waitForStepStatus(t, h, branch, types.StepReview, types.StepStatusAwaitingApproval, 90*time.Second); gated == nil {
		t.Fatal("review step never parked")
	}

	// Yolo answers both gates while the TUI is open: it fixes the parked
	// finding, and the rereview parks the step again as a fix review, which it
	// approves. Only the TUI answers them, so it stays open until the daemon has
	// finished the run: a window a busy machine outlasted quit it before the fix
	// review parked, and the run stayed parked there.
	var run *ipc.RunInfo
	screen := pressYoloInTheTUI(t, h, fw, branch, yoloFinishDeadline, func() {
		run = h.WaitForRun(branch, yoloFinishDeadline)
	})
	if !strings.Contains(screen, "end yolo") {
		t.Fatalf("yolo mode never engaged in the TUI:\n%s", screen)
	}
	if run.Status != types.RunCompleted {
		t.Fatalf("run ended %s after yolo's fix, want completed; TUI screen:\n%s", run.Status, lastScreenFrame(screen))
	}
	fixer := -1
	rereviewed := false
	for i, inv := range h.AgentInvocations() {
		switch {
		case fixer < 0 && strings.Contains(inv.Prompt, "axi-1") && strings.Contains(inv.Prompt, "Investigate previous review findings"):
			fixer = i
		case fixer >= 0 && strings.Contains(inv.Prompt, "Review the code changes and return structured findings"):
			rereviewed = true
		}
	}
	if fixer < 0 {
		t.Fatal("no fix turn was handed the parked finding axi-1")
	}
	if !rereviewed {
		t.Fatal("no review ran after the fix turn")
	}
}

// TestTUIDriverUnavailableOnlySkipsARefusalOffCI pins when a failed open of
// /dev/ptmx skips the TUI tests.
func TestTUIDriverUnavailableOnlySkipsARefusalOffCI(t *testing.T) {
	refused := &fs.PathError{Op: "open", Path: "/dev/ptmx", Err: syscall.EACCES}
	for _, tc := range []struct {
		name string
		err  error
		ci   string
		skip bool
	}{
		{name: "no error"},
		{name: "refused off CI", err: refused, skip: true},
		{name: "refused on CI", err: refused, ci: "true"},
		{name: "another error off CI", err: errors.New("out of pty devices")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason := ptyRefusal(tc.err, tc.ci)
			if !tc.skip {
				if reason != "" {
					t.Fatalf("ptyRefusal(%v, %q) = %q, want no reason to skip", tc.err, tc.ci, reason)
				}
				return
			}
			for _, want := range []string{tc.err.Error(), "CI runs the TUI driver"} {
				if !strings.Contains(reason, want) {
					t.Errorf("ptyRefusal(%v, %q) = %q, want it to say %q", tc.err, tc.ci, reason, want)
				}
			}
		})
	}
}

// TestTUIDriverWithoutPython3SkipsOnlyOffCI pins that a CI runner with no
// python3 runs the TUI tests, which then fail at the driver's start: the e2e
// shards run go test without -v, so a skip would leave no trace in a job's log.
func TestTUIDriverWithoutPython3SkipsOnlyOffCI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the TUI driver is Unix-only, python3 or not")
	}
	t.Setenv("PATH", t.TempDir())

	t.Setenv("CI", "")
	if reason := tuiDriverUnavailable(); !strings.Contains(reason, "python3 is not installed") {
		t.Errorf("off CI, tuiDriverUnavailable() = %q, want it to skip for the missing python3", reason)
	}
	t.Setenv("CI", "true")
	if reason := tuiDriverUnavailable(); reason != "" {
		t.Errorf("on CI, tuiDriverUnavailable() = %q, want no reason to skip", reason)
	}
}

// tuiReadyDeadline bounds how long pressYoloInTheTUI waits for the TUI to
// draw the run before it gives up.
const tuiReadyDeadline = 60 * time.Second

// yoloStandAsideWindow is how long a test that requires yolo to stand aside
// keeps the TUI open after the keypress: the window in which a wrongly sent
// response would land.
const yoloStandAsideWindow = 8 * time.Second

// yoloFinishDeadline bounds the wait for a run yolo answers to finish. It is
// counted from the TUI driver's start, so it holds the TUI's own startup too.
const yoloFinishDeadline = tuiReadyDeadline + 90*time.Second

// tuiDriverUnavailable returns why a test skips the TUI driver here, or an
// empty string when the test should run it. The driver is a python3 script,
// because the TUI behaves as it does for an operator only on a
// pseudo-terminal, which it opens with pty.fork(). Off CI a missing python3 or
// a sandbox's refusal is no product regression, so the caller says which
// instead of failing in a way that reads like one. On CI, which the CI
// variable marks, neither skips: the shards' go test names no skipped test, so
// the test runs and the driver fails it.
func tuiDriverUnavailable() string {
	if runtime.GOOS == "windows" {
		return "the TUI driver uses pty.fork(), which is Unix-only"
	}
	if _, err := exec.LookPath("python3"); err != nil && os.Getenv("CI") == "" {
		return "python3 is not installed; it drives the TUI through a pty"
	}
	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err == nil {
		ptmx.Close()
	}
	return ptyRefusal(err, os.Getenv("CI"))
}

// ptyRefusal returns why a failed open of /dev/ptmx skips the TUI driver, or an
// empty string: a sandbox may refuse a session every pseudo-terminal. ci is the
// CI variable, which GitHub sets; a refusal never skips the driver there. Any
// other failure is a broken machine, which the driver's own error has to show.
func ptyRefusal(err error, ci string) string {
	if !errors.Is(err, fs.ErrPermission) || ci != "" {
		return ""
	}
	return fmt.Sprintf("this session may open no pseudo-terminal (%v); CI runs the TUI driver", err)
}

// pressYoloInTheTUI attaches the real TUI to worktree through a pty
// (testdata/tui_yolo_driver.py), presses y once the screen shows ready,
// keeps the TUI open for after, or less when until is not nil and returns
// sooner, quits it, and returns everything it drew. The caller asks
// tuiDriverUnavailable first. A driver failure fails the test with the driver's
// own report, which with an until comes only once until has returned or failed
// the test.
func pressYoloInTheTUI(t *testing.T, h *Harness, worktree, ready string, after time.Duration, until func()) string {
	t.Helper()
	driver, err := filepath.Abs(filepath.Join("testdata", "tui_yolo_driver.py"))
	if err != nil {
		t.Fatalf("resolve tui driver: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), tuiReadyDeadline+after+30*time.Second)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "python3", driver, h.NMBin, worktree, "y", ready,
		strconv.FormatFloat(tuiReadyDeadline.Seconds(), 'f', -1, 64),
		strconv.FormatFloat(after.Seconds(), 'f', -1, 64))
	cmd.Env = os.Environ()
	cmd.Stderr = &stderr
	var screen bytes.Buffer
	cmd.Stdout = &screen
	// The driver quits early when its stdin closes, so this pipe stays open until
	// until has returned.
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("open the TUI driver's stdin: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the TUI driver: %v", err)
	}
	if until != nil {
		// An until that fails the test still quits the TUI and says what it showed.
		defer func() {
			if cmd.ProcessState == nil {
				stdin.Close()
				err := cmd.Wait()
				t.Logf("TUI driver: %v\n%s\nlast screen:\n%s", err, strings.TrimSpace(stderr.String()), lastScreenFrame(screen.String()))
			}
		}()
		until()
		stdin.Close()
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("drive the TUI: %v\n%s\nscreen:\n%s", err, strings.TrimSpace(stderr.String()), screen.String())
	}
	return screen.String()
}
