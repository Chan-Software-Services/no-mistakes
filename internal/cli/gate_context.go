package cli

import (
	"context"
	"errors"
	"fmt"
	"os"

	toon "github.com/toon-format/toon-go"

	"github.com/kunchenguid/no-mistakes/internal/daemon"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/gatecontext"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/spf13/cobra"
)

// guardGateControl is the one CLI policy for commands that can mutate pipeline
// ownership. It runs before command-specific resource opening, flag-driven
// auto-approval, daemon admission, or any Git/DB mutation.
func guardGateControl(cmd *cobra.Command) error {
	if !mutatesPipelineControl(cmd) {
		return nil
	}
	result, err := classifyGateControlCaller(cmd.Context(), repairsDaemon(cmd))
	if err != nil {
		return err
	}
	if !result.Nested {
		return nil
	}
	return emitGateContextRefusal(cmd, result)
}

func mutatesPipelineControl(cmd *cobra.Command) bool {
	path := cmd.CommandPath()
	switch path {
	case "no-mistakes", "no-mistakes init", "no-mistakes eject", "no-mistakes rerun",
		"no-mistakes axi run", "no-mistakes axi respond", "no-mistakes axi abort",
		"no-mistakes daemon start", "no-mistakes daemon stop", "no-mistakes daemon restart",
		"no-mistakes update":
		return true
	case "no-mistakes sync", "no-mistakes axi sync":
		check, err := cmd.Flags().GetBool("check")
		return err != nil || !check
	default:
		return false
	}
}

// repairsDaemon reports whether cmd manages the daemon itself, and so must not
// be refused here because the daemon does not answer.
func repairsDaemon(cmd *cobra.Command) bool {
	switch cmd.CommandPath() {
	case "no-mistakes daemon start", "no-mistakes daemon stop", "no-mistakes daemon restart",
		"no-mistakes update":
		return true
	default:
		return false
	}
}

func classifyGateControlCaller(ctx context.Context, repairs bool) (gatecontext.Result, error) {
	p, err := paths.New()
	if err != nil {
		return gatecontext.Result{}, fmt.Errorf("resolve paths: %w", err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return gatecontext.Result{}, fmt.Errorf("resolve current directory: %w", err)
	}
	marker := gatecontext.MarkerPresent()
	alive, runningErr := daemon.IsRunning(p)
	if ipc.IsUnanswered(runningErr) && !repairs {
		return gatecontext.Result{}, fmt.Errorf("inspect daemon for gate execution context: %w", runningErr)
	}
	if alive {
		if runningErr != nil {
			return gatecontext.Result{}, fmt.Errorf("inspect daemon for gate execution context: %w", runningErr)
		}
		client, err := ipc.Dial(p.Socket())
		if err != nil {
			return gatecontext.Result{}, fmt.Errorf("connect to daemon for gate execution context: %w", err)
		}
		defer client.Close()
		var wire ipc.GateContextResult
		if err := client.Call(ipc.MethodGateContext, &ipc.GateContextParams{CWD: cwd, MarkerPresent: marker}, &wire); err != nil {
			return gatecontext.Result{}, fmt.Errorf("classify gate execution context: %w", err)
		}
		return gatecontext.Result{
			Nested:           wire.Nested,
			ManagedGit:       wire.ManagedGit,
			AgentDescendant:  wire.AgentDescendant,
			DaemonDescendant: wire.DaemonDescendant,
			MarkerPresent:    wire.MarkerPresent,
			RunID:            wire.RunID,
			Phase:            wire.Phase,
		}, nil
	}
	// A stale/non-socket endpoint, or a daemon that does not answer a repair
	// command, makes IsRunning return an error together with alive=false. There
	// is no authenticated peer to query in that state; continue with canonical
	// read-only topology so lifecycle repair commands keep working.
	req := gatecontext.Request{CWD: cwd, MarkerPresent: marker}
	// A daemon that did not answer may still be alive, and `daemon stop`,
	// `daemon restart` and `update` can end it, so the ancestry walk it cannot
	// be asked for is made here from our own PID. A recorded daemon that is
	// alive counts however the question to it failed.
	if pid := daemon.RecordedDaemonPID(p); pid != 0 || ipc.IsUnanswered(runningErr) {
		req.PeerPID = os.Getpid()
		req.DaemonPID = pid
	}
	result, err := inspectRegisteredGates(ctx, p, req)
	if err != nil && repairs && !errors.Is(err, gatecontext.ErrAncestry) {
		// A database that cannot be read must not block the way out of a broken
		// daemon. Every gate under this root then counts as registered, so a
		// step's own worktree is still refused.
		return (gatecontext.Inspector{Paths: p, RegistryUnreadable: true}).Inspect(ctx, req)
	}
	return result, err
}

// inspectRegisteredGates consults the existing DB read-only, so canonical
// topology still requires a registered gate and authorization itself performs
// no schema or state write.
func inspectRegisteredGates(ctx context.Context, p *paths.Paths, req gatecontext.Request) (gatecontext.Result, error) {
	var database *db.DB
	if opened, openErr := db.OpenReadOnly(p.DB()); openErr == nil {
		database = opened
		defer database.Close()
	} else if !os.IsNotExist(openErr) {
		return gatecontext.Result{}, fmt.Errorf("open gate registry read-only: %w", openErr)
	}
	return (gatecontext.Inspector{DB: database, Paths: p}).Inspect(ctx, req)
}

func emitGateContextRefusal(cmd *cobra.Command, result gatecontext.Result) error {
	errorFields := []toon.Field{
		{Key: "code", Value: gatecontext.ErrorCode},
		{Key: "message", Value: "refusing pipeline control from an active no-mistakes validation step"},
	}
	if result.RunID != "" {
		errorFields = append(errorFields, toon.Field{Key: "run", Value: result.RunID})
	}
	if result.Phase != "" {
		errorFields = append(errorFields, toon.Field{Key: "phase", Value: string(result.Phase)})
	}
	allowed := []string{"no-mistakes axi status", "no-mistakes axi logs --step <phase>", "no-mistakes axi findings --step <phase>", "no-mistakes doctor"}
	if result.RunID != "" {
		allowed[0] = "no-mistakes axi status --run " + result.RunID
		allowed[1] = "no-mistakes axi logs --run " + result.RunID + " --step <phase>"
		allowed[2] = "no-mistakes axi findings --run " + result.RunID + " --step <phase>"
	}
	emitDoc(cmd,
		toon.Field{Key: "error", Value: toon.NewObject(errorFields...)},
		toon.Field{Key: "note", Value: "The enclosing executor owns validation, push, PR, and CI. This step must return only its assigned phase."},
		toon.Field{Key: "allowed", Value: allowed},
		toon.Field{Key: "help", Value: []string{"Return control to the outer executor; do not initialize, start, reattach, rerun, respond to, synchronize, abort, or eject a pipeline from this step."}},
	)
	return &exitError{code: 1}
}
