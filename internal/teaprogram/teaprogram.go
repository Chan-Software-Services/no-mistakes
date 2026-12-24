// Package teaprogram runs the bubbletea programs behind no-mistakes's screens.
package teaprogram

import (
	"os"
	"os/signal"
	"syscall"

	tea "github.com/charmbracelet/bubbletea"
)

// Run is tea.NewProgram(model, options...).Run with its own handling of SIGINT
// and SIGTERM in place of bubbletea's. stopped reports whether either arrived
// before Run returned, whether or not the program got to act on it.
//
// bubbletea v1's handler sends a signal's message to the event loop with no way
// out once that loop has returned, and the shutdown waits for the handler, so a
// signal that arrives while a program is closing hangs the process with the
// terminal still raw. Program.Send gives up then. Listening until Run returns
// also keeps a second signal from killing the process before the terminal is
// restored.
//
// Unlike bubbletea's handler, this one does not stand aside while the terminal
// is released (Program.ReleaseTerminal, tea.ExecProcess, tea.Suspend), which no
// screen does.
func Run(model tea.Model, options ...tea.ProgramOption) (final tea.Model, stopped bool, err error) {
	p := tea.NewProgram(model, append(options, tea.WithoutSignalHandler())...)

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	forwarded := make(chan bool)
	go func() {
		received := false
		for sig := range signals {
			received = true
			if sig == syscall.SIGINT {
				p.Send(tea.InterruptMsg{})
			} else {
				p.Send(tea.QuitMsg{})
			}
		}
		forwarded <- received
	}()

	final, err = p.Run()

	// Stop delivers what already arrived and no more, so the channel can close.
	signal.Stop(signals)
	close(signals)
	return final, <-forwarded, err
}
