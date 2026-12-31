package cli

import (
	"github.com/kunchenguid/no-mistakes/internal/daemon"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/paths"
)

const (
	daemonRunning      = "running"
	daemonStopped      = "stopped"
	daemonNotAnswering = "not answering"
)

// daemonState is what the read-only views say about the daemon. One that did
// not answer in time may well be there, so it is never shown as stopped.
func daemonState(p *paths.Paths) string {
	alive, err := daemon.IsRunning(p)
	switch {
	case alive:
		return daemonRunning
	case ipc.IsUnanswered(err):
		return daemonNotAnswering
	default:
		return daemonStopped
	}
}
