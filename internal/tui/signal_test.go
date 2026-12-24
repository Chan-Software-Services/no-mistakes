//go:build unix

package tui

import (
	"errors"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/teaprogram/teaprogramtest"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// runSignalScreen runs the TUI over a finished run, with keys typed at it, and
// returns what runScreen did and what it wrote to the terminal.
func runSignalScreen(t *testing.T, keys string, at tea.ProgramOption) (error, []byte) {
	t.Helper()
	model := NewModel(filepath.Join(t.TempDir(), "socket"), nil, &ipc.RunInfo{ID: "run", Status: types.RunCompleted})
	var output teaprogramtest.Output
	var runErr error
	teaprogramtest.RequireEnds(t, func() {
		runErr = runScreen(model, tea.WithInput(strings.NewReader(keys)), tea.WithOutput(&output), at)
	})
	return runErr, output.Bytes()
}

func TestRunScreen_StopSignalWhileClosingStillEnds(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			err, output := runSignalScreen(t, "q", teaprogramtest.Once(teaprogramtest.Quit, func() {
				teaprogramtest.Signal(t, sig)
			}))
			if err != nil {
				t.Errorf("error = %v, want none: the screen was already quitting", err)
			}
			teaprogramtest.RequireRestored(t, output)
		})
	}
}

func TestRunScreen_StopSignalWhileUp(t *testing.T) {
	for _, tc := range []struct {
		sig  syscall.Signal
		want error
	}{
		{syscall.SIGINT, tea.ErrInterrupted},
		{syscall.SIGTERM, nil},
	} {
		t.Run(tc.sig.String(), func(t *testing.T) {
			err, output := runSignalScreen(t, "", teaprogramtest.Once(teaprogramtest.AnyMsg, func() {
				teaprogramtest.Signal(t, tc.sig)
			}))
			if !errors.Is(err, tc.want) {
				t.Errorf("error = %v, want %v", err, tc.want)
			}
			teaprogramtest.RequireRestored(t, output)
		})
	}
}
