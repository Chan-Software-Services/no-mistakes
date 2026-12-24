//go:build unix

package wizard

import (
	"context"
	"errors"
	"strings"
	"syscall"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/kunchenguid/no-mistakes/internal/teaprogram/teaprogramtest"
)

// runSignalWizard runs the wizard with only its push step left, and returns
// what run did and what it wrote to the terminal. It takes no input unless
// keys are typed at it.
func runSignalWizard(t *testing.T, autoAdvance bool, keys string, at tea.ProgramOption) (Result, error, []byte) {
	t.Helper()
	var output teaprogramtest.Output
	cfg := Config{
		CurrentBranch: "feature",
		DefaultBranch: "main",
		AutoAdvance:   autoAdvance,
		DisableInput:  keys == "",
		Output:        &output,
		Push:          func(context.Context, string) error { return nil },
	}
	options := []tea.ProgramOption{at}
	if keys != "" {
		options = append(options, tea.WithInput(strings.NewReader(keys)))
	}
	var res Result
	var err error
	teaprogramtest.RequireEnds(t, func() {
		res, err = run(cfg, options...)
	})
	return res, err, output.Bytes()
}

// A stop signal that lands while the wizard closes on a push ends the command:
// Run says it was interrupted, so the caller opens no run screen, and still
// says what the wizard did.
func TestRun_StopSignalWhileClosingAfterAPushIsInterrupted(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			res, err, output := runSignalWizard(t, true, "", teaprogramtest.Once(teaprogramtest.Quit, func() {
				teaprogramtest.Signal(t, sig)
			}))
			if !errors.Is(err, tea.ErrInterrupted) || !errors.Is(res.Err, tea.ErrInterrupted) {
				t.Errorf("error = %v, result error = %v, want %v", err, res.Err, tea.ErrInterrupted)
			}
			if !res.Pushed || res.TargetBranch != "feature" {
				t.Errorf("result = %+v, want the push to feature", res)
			}
			teaprogramtest.RequireRestored(t, output)
		})
	}
}

// A wizard that would hand nothing on returns as it does without the signal.
func TestRun_StopSignalWhileClosingAfterAnAbortChangesNothing(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			res, err, output := runSignalWizard(t, false, "n", teaprogramtest.Once(teaprogramtest.Quit, func() {
				teaprogramtest.Signal(t, sig)
			}))
			if err != nil || res.Err != nil {
				t.Errorf("error = %v, result error = %v, want none", err, res.Err)
			}
			if !res.Aborted || res.Pushed || res.Success {
				t.Errorf("result = %+v, want aborted with nothing pushed", res)
			}
			teaprogramtest.RequireRestored(t, output)
		})
	}
}

func TestRun_StopSignalWhileUp(t *testing.T) {
	for _, tc := range []struct {
		sig  syscall.Signal
		want error
	}{
		{syscall.SIGINT, tea.ErrInterrupted},
		{syscall.SIGTERM, nil},
	} {
		t.Run(tc.sig.String(), func(t *testing.T) {
			res, err, output := runSignalWizard(t, false, "", teaprogramtest.Once(teaprogramtest.AnyMsg, func() {
				teaprogramtest.Signal(t, tc.sig)
			}))
			if !errors.Is(err, tc.want) || !errors.Is(res.Err, tc.want) {
				t.Errorf("error = %v, result error = %v, want %v", err, res.Err, tc.want)
			}
			if res.Success || res.Aborted || res.Pushed {
				t.Errorf("result = %+v, want neither pushed, succeeded nor aborted", res)
			}
			teaprogramtest.RequireRestored(t, output)
		})
	}
}
