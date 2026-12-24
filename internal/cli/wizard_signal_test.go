//go:build unix

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/gate"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/teaprogram/teaprogramtest"
	"github.com/kunchenguid/no-mistakes/internal/types"
	"github.com/kunchenguid/no-mistakes/internal/wizard"
)

// A stop signal that lands while the wizard closes on a push ends the command:
// no run screen opens, it fails, and it says the push landed.
func TestRootWizardStopSignalWhileClosingAfterAPushOpensNoRunScreen(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			setupTestRepo(t)
			nmHome := makeSocketSafeTempDir(t)
			t.Setenv("NM_HOME", nmHome)
			p := paths.WithRoot(nmHome)
			d, err := db.Open(p.DB())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = d.Close() })
			if _, _, err := gate.Init(context.Background(), d, p, "."); err != nil {
				t.Fatal(err)
			}

			// A stand-in daemon, which has the run once the push has happened.
			// One from startTestDaemon would run in this process and take
			// the signal as its own.
			var pushed atomic.Bool
			srv := ipc.NewServer()
			srv.Handle(ipc.MethodHealth, func(context.Context, json.RawMessage) (interface{}, error) {
				return &ipc.HealthResult{Status: "ok"}, nil
			})
			srv.Handle(ipc.MethodGateContext, func(context.Context, json.RawMessage) (interface{}, error) {
				return &ipc.GateContextResult{}, nil
			})
			srv.Handle(ipc.MethodGetActiveRun, func(context.Context, json.RawMessage) (interface{}, error) {
				if !pushed.Load() {
					return &ipc.GetActiveRunResult{}, nil
				}
				return &ipc.GetActiveRunResult{Run: &ipc.RunInfo{ID: "run", Branch: "feat/signal", Status: types.RunRunning}}, nil
			})
			if err := srv.Listen(p.Socket()); err != nil {
				t.Fatal(err)
			}
			served := make(chan error, 1)
			go func() { served <- srv.ServeReady() }()
			t.Cleanup(func() {
				srv.Close()
				<-served
			})

			prevInteractive := terminalInteractive
			terminalInteractive = func() bool { return true }
			t.Cleanup(func() { terminalInteractive = prevInteractive })

			// The real wizard, with only its push step left.
			prevWizardRun := wizardRun
			wizardRun = func(cfg wizard.Config) (wizard.Result, error) {
				cfg.CurrentBranch, cfg.NeedsBranch, cfg.IsDirty = "feat/signal", false, false
				cfg.AutoAdvance, cfg.DisableInput = true, true
				cfg.Output = &teaprogramtest.Output{OnClose: func() { teaprogramtest.Signal(t, sig) }}
				cfg.Push = func(context.Context, string) error {
					pushed.Store(true)
					return nil
				}
				cfg.WaitForRun = nil
				return wizard.Run(cfg)
			}
			t.Cleanup(func() { wizardRun = prevWizardRun })

			prevRunTUI := runTUI
			runTUI = func(string, *ipc.Client, *ipc.RunInfo, string) error {
				t.Error("the run's screen opened after a stop signal")
				return nil
			}
			t.Cleanup(func() { runTUI = prevRunTUI })

			out, err := executeCmd()
			if !errors.Is(err, tea.ErrInterrupted) {
				t.Errorf("error = %v, want %v", err, tea.ErrInterrupted)
			}
			if !strings.Contains(out, "Pushed feat/signal and its run goes on") {
				t.Errorf("output does not say the push landed:\n%s", out)
			}
		})
	}
}
