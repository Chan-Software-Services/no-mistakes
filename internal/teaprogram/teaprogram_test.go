//go:build unix

package teaprogram_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/kunchenguid/no-mistakes/internal/teaprogram"
	"github.com/kunchenguid/no-mistakes/internal/teaprogram/teaprogramtest"
)

// model quits as soon as it starts when quit is set, and calls atStart before
// its event loop reads anything and atEnd from the last view it draws, the one
// after that loop has returned.
type model struct {
	quit    bool
	atStart func()
	atEnd   func()
	closing *bool
}

func (m model) Init() tea.Cmd {
	if m.atStart != nil {
		m.atStart()
	}
	if m.quit {
		return tea.Quit
	}
	return nil
}

func (m model) Update(tea.Msg) (tea.Model, tea.Cmd) { return m, nil }

func (m model) View() string {
	if *m.closing && m.atEnd != nil {
		m.atEnd()
	}
	return "screen"
}

// run runs m with no input and returns what Run did and what it wrote.
func run(t *testing.T, m model) (bool, error, []byte) {
	t.Helper()
	var closing bool
	var once sync.Once
	m.closing = &closing
	if atEnd := m.atEnd; atEnd != nil {
		m.atEnd = func() { once.Do(atEnd) }
	}
	var output teaprogramtest.Output
	var stopped bool
	var err error
	teaprogramtest.RequireEnds(t, func() {
		_, stopped, err = teaprogram.Run(m,
			tea.WithAltScreen(), tea.WithInput(nil), tea.WithOutput(&output),
			teaprogramtest.Once(teaprogramtest.Quit, func() { closing = true }))
	})
	return stopped, err, output.Bytes()
}

func TestRun_SignalFromTheLastViewStillEnds(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			stopped, err, output := run(t, model{quit: true, atEnd: func() { teaprogramtest.Signal(t, sig) }})
			if !stopped || err != nil {
				t.Errorf("stopped = %v, error = %v, want stopped with no error", stopped, err)
			}
			teaprogramtest.RequireRestored(t, output)
		})
	}
}

func TestRun_SignalBeforeTheEventLoopReadsEndsTheProgram(t *testing.T) {
	for _, tc := range []struct {
		sig  syscall.Signal
		want error
	}{
		{syscall.SIGINT, tea.ErrInterrupted},
		{syscall.SIGTERM, nil},
	} {
		t.Run(tc.sig.String(), func(t *testing.T) {
			stopped, err, output := run(t, model{atStart: func() { teaprogramtest.Signal(t, tc.sig) }})
			if !stopped || !errors.Is(err, tc.want) {
				t.Errorf("stopped = %v, error = %v, want stopped with %v", stopped, err, tc.want)
			}
			teaprogramtest.RequireRestored(t, output)
		})
	}
}

func TestRun_WithoutASignalIsNotStopped(t *testing.T) {
	stopped, err, output := run(t, model{quit: true})
	if stopped || err != nil {
		t.Errorf("stopped = %v, error = %v, want neither", stopped, err)
	}
	teaprogramtest.RequireRestored(t, output)
}

const secondSignalChild = "NO_MISTAKES_TEAPROGRAM_SECOND_SIGNAL_CHILD"

// A second signal that arrives while the screen is still up finds a handler.
// Only a process with no other listener for it can show that, so the program
// runs in a child, which an unheard signal kills.
func TestRun_ASecondSignalDoesNotKillTheProcess(t *testing.T) {
	if os.Getenv(secondSignalChild) != "" {
		signalSelf := func() {
			if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
				os.Exit(2)
			}
			time.Sleep(200 * time.Millisecond)
		}
		closing := false
		_, _, err := teaprogram.Run(model{atStart: signalSelf, atEnd: signalSelf, closing: &closing},
			tea.WithAltScreen(), tea.WithInput(nil),
			teaprogramtest.Once(teaprogramtest.Quit, func() { closing = true }))
		if err != nil {
			os.Exit(3)
		}
		os.Exit(0)
	}
	// A test binary run directly has no time limit of its own. This one, shorter
	// than the deadline of RequireEnds, ends a hung child before the test fails.
	child := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.timeout=10s")
	child.Env = append(os.Environ(), secondSignalChild+"=1")
	var stderr bytes.Buffer
	child.Stderr = &stderr
	var output []byte
	var err error
	teaprogramtest.RequireEnds(t, func() { output, err = child.Output() })
	if err != nil {
		t.Fatalf("child: %v\n%s", err, stderr.Bytes())
	}
	teaprogramtest.RequireRestored(t, output)
}
