//go:build unix

// Package teaprogramtest sends a screen's test process stop signals at points
// the test picks, and checks what the screen left of the terminal.
package teaprogramtest

import (
	"bytes"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// deadline is how long a step that should take no time may take before the
// test calls it a hang; a busy machine does not miss it.
const deadline = 20 * time.Second

// settle is how long Signal leaves the program's signal handler to take a
// delivered signal. Only a test of a broken handler depends on it being long
// enough: a working one passes whenever the handler runs.
const settle = 100 * time.Millisecond

const leaveAltScreen = "\x1b[?1049l"

// Signal sends sig to this process and returns once it has been delivered to
// every handler and they have had time to act. Its own handler keeps a signal
// nothing else listens for from killing the test binary.
func Signal(t testing.TB, sig syscall.Signal) {
	delivered := make(chan os.Signal, 1)
	signal.Notify(delivered, sig)
	defer signal.Stop(delivered)
	if err := syscall.Kill(os.Getpid(), sig); err != nil {
		t.Errorf("send %v: %v", sig, err)
		return
	}
	select {
	case <-delivered:
		time.Sleep(settle)
	case <-time.After(deadline):
		t.Errorf("%v was never delivered", sig)
	}
}

// Once returns a program option that calls do the first time the program's
// event loop takes a message that match accepts, before it handles it.
func Once(match func(tea.Msg) bool, do func()) tea.ProgramOption {
	var once sync.Once
	return tea.WithFilter(func(_ tea.Model, msg tea.Msg) tea.Msg {
		if match(msg) {
			once.Do(do)
		}
		return msg
	})
}

// AnyMsg accepts every message: the first one shows the screen is up.
func AnyMsg(tea.Msg) bool { return true }

// Quit accepts tea.QuitMsg, the message a program quits on without an error.
func Quit(msg tea.Msg) bool {
	_, ok := msg.(tea.QuitMsg)
	return ok
}

// Output is a program's output, safe to write from the renderer.
type Output struct {
	// OnClose, when set, is called once, as the program leaves the alternate
	// screen on its way out: after its event loop has returned.
	OnClose func()

	mu     sync.Mutex
	buf    bytes.Buffer
	closed sync.Once
}

var _ io.Writer = (*Output)(nil)

func (o *Output) Write(p []byte) (int, error) {
	if o.OnClose != nil && bytes.Contains(p, []byte(leaveAltScreen)) {
		o.closed.Do(o.OnClose)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.Write(p)
}

// Bytes returns a copy of everything written.
func (o *Output) Bytes() []byte {
	o.mu.Lock()
	defer o.mu.Unlock()
	return bytes.Clone(o.buf.Bytes())
}

// RequireEnds runs run, a screen's blocking call, and fails the test when it
// does not return.
func RequireEnds(t testing.TB, run func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		run()
	}()
	select {
	case <-done:
	case <-time.After(deadline):
		t.Fatalf("the screen was still running %v later", deadline)
	}
}

// RequireRestored fails the test unless output ends with the alternate screen
// left and the cursor shown.
func RequireRestored(t testing.TB, output []byte) {
	t.Helper()
	for _, pair := range []struct{ name, on, off string }{
		{"the alternate screen was not left", "\x1b[?1049h", leaveAltScreen},
		{"the cursor was not shown", "\x1b[?25l", "\x1b[?25h"},
	} {
		on := bytes.LastIndex(output, []byte(pair.on))
		off := bytes.LastIndex(output, []byte(pair.off))
		if on < 0 || off < on {
			t.Errorf("%s: last on at %d, last off at %d", pair.name, on, off)
		}
	}
}
