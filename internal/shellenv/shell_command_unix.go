//go:build unix

package shellenv

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// defaultWaitDelay is the pipe backstop installed on cmd.WaitDelay, mirroring
// the Windows helper. After a cancelled command's leader is signalled, a
// grandchild that inherited and still holds open the leader's stdout/stderr
// pipe would otherwise wedge cmd.Wait (and any in-flight pipe Read) forever.
// A nonzero WaitDelay lets the exec package close those inherited pipes and
// return instead of blocking. It is a worst-case ceiling only: on a clean exit
// the pipes close immediately and Wait returns without waiting.
const defaultWaitDelay = 5 * time.Second

// terminateGrace is how long a process group may take to exit after SIGTERM
// before it is SIGKILLed. SIGTERM first is not politeness: a test runner, a
// build watcher, or a worker script given the chance to exit flushes its
// output and removes its own temporary state, which SIGKILL denies it. The
// grace is short because the escalation must still land well inside
// defaultWaitDelay, so a group that ignores SIGTERM cannot hold an inherited
// pipe past the exec package's own backstop.
const terminateGrace = 3 * time.Second

// detachGrace is how long OutputShellCommandAllowingDetach lets a process
// group empty on its own after the leader exits, before the survivors are
// ended. It rests on a measurement: git's detached auto-maintenance child
// leaves the group with setsid a median 0.47 ms, at most 0.72 ms, after the
// fetch that started it exits (T443), so half a second is hundreds of times
// that and a child that is merely starved of CPU still gets through. The cost
// is that a call whose group keeps a member that never leaves (a hook's
// background child, git-credential-cache--daemon) returns up to detachGrace
// later than it otherwise would, and that member is still ended. It is not
// configurable: no user can judge it better than the measurement.
const detachGrace = 500 * time.Millisecond

// groupPollInterval is how often the terminate paths re-check that a group
// has emptied.
const groupPollInterval = 25 * time.Millisecond

// detachPollInterval is how often awaitGroupDetach re-checks, short enough
// that a maintenance child leaving within a millisecond costs about one.
const detachPollInterval = time.Millisecond

// ConfigureShellCommand isolates cmd in its own process group (Setpgid) and
// installs a cmd.Cancel that terminates the whole group when cmd's context is
// cancelled. exec.CommandContext otherwise only kills the direct child PID,
// leaving grandchildren (a test runner's worker processes, an agent-spawned
// git/build/editor) running and holding the worktree locked.
//
// A process group contains only descendants that stayed in it: anything that
// calls setsid(2) or setpgid(2) leaves, and no signal aimed at this group can
// reach it afterwards. internal/procreap is the identity-based backstop that
// covers those escapees; this function covers the ordinary tree.
//
// Cancellation is only half the lifecycle: cmd.Cancel never fires when the
// command exits on its own (success or failure). Use RunShellCommand,
// OutputShellCommand, or CombinedOutputShellCommand for one-shot commands, or
// use StartShellCommand and defer TerminateShellCommandGroup immediately after
// a successful start when the caller needs manual pipe handling. If a parser
// reads stdout/stderr until EOF, the goroutine that owns Wait should terminate
// the group when the leader exits so inherited pipe holders cannot wedge the
// parser.
//
// Apply this to every long-lived subprocess no-mistakes spawns on behalf of a
// cancellable step/agent invocation.
func ConfigureShellCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Install the WaitDelay backstop unless the caller picked one explicitly
	// (the short login-shell probe uses a tighter bound of its own).
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = defaultWaitDelay
	}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		pgid := cmd.Process.Pid
		err := syscall.Kill(-pgid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		if err != nil {
			return err
		}
		// Escalate out of band. cmd.Cancel runs on the goroutine that owns
		// cmd.Wait, so blocking here for the grace period would delay every
		// cancellation by that long even when the group exits immediately.
		go func() {
			if groupGoneWithin(pgid, terminateGrace, groupPollInterval) {
				return
			}
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		}()
		return nil
	}
}

// ConfigureCooperativeShellCommand is identical to ConfigureShellCommand on
// Unix, where every configured process group already receives SIGTERM first.
func ConfigureCooperativeShellCommand(cmd *exec.Cmd) {
	ConfigureShellCommand(cmd)
}

// StartShellCommand starts cmd after ConfigureShellCommand has prepared its
// process-group lifecycle. Unix needs no extra setup beyond cmd.Start, but the
// wrapper keeps call sites aligned with Windows job-object setup.
func StartShellCommand(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	// The parent raises the child's score (inherited by grandchildren) so a later
	// cgroup OOM prefers this step over the daemon. Linux only; a no-op elsewhere.
	if cmd.Process != nil {
		RaiseStepOOMScore(cmd.Process.Pid)
	}
	return nil
}

// TerminateShellCommandGroup terminates the whole process group led by a
// command configured with ConfigureShellCommand. It is the success/failure-path
// counterpart to cmd.Cancel: callers defer it right after a successful Start so
// the group is reaped however Run returns - clean exit, parse error, or
// wait error - not only on context cancellation.
//
// Why this matters: Setpgid puts each agent/command in its own group, but a
// test runner's worker pool, a build watcher, or a dev server the agent spawned
// can outlive the leader. On a normal exit nothing signals the group, so those
// grandchildren reparent to init and keep running (and keep their memory). They
// accumulate across runs until the host is out of memory, at which point the OS
// OOM-killer reaps processes - including the daemon - with an uncatchable
// SIGKILL, surfacing as "daemon crashed during execution". Reaping the group on
// every exit path closes that leak so the test step can never take the daemon
// down.
//
// It is safe to call unconditionally after Wait: the group persists only while
// a member is alive, so when the leader exited cleanly with no survivors the
// first signal fails with ESRCH and the call returns immediately. A nil or
// never-started command is a no-op.
//
// Survivors get SIGTERM first and are only SIGKILLed if they are still alive
// after terminateGrace, so a worker pool that handles SIGTERM gets to shut
// down cleanly instead of leaving half-written state behind.
func TerminateShellCommandGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	// Negative PID targets the whole group (Setpgid made the leader's PID the
	// group ID). errors.Is(ESRCH) is the expected, benign "no survivors" case.
	pgid := cmd.Process.Pid
	if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil {
		return
	}
	if groupGoneWithin(pgid, terminateGrace, groupPollInterval) {
		return
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
}

// awaitGroupDetach waits up to grace for the process group led by cmd to empty
// on its own, polling every detachPollInterval, so a descendant that daemonizes
// itself (setsid) after the leader exits is never caught by the group signal.
// A group that is already empty costs one syscall. It signals nothing: what is
// still in the group when the grace runs out is left to
// TerminateShellCommandGroup. A zero grace, a nil or never-started command is
// a no-op.
func awaitGroupDetach(cmd *exec.Cmd, grace time.Duration) {
	if grace <= 0 || cmd == nil || cmd.Process == nil {
		return
	}
	groupGoneWithin(cmd.Process.Pid, grace, detachPollInterval)
}

// groupGoneWithin reports whether the process group emptied out before the
// window elapsed, checking every poll.
func groupGoneWithin(pgid int, window, poll time.Duration) bool {
	deadline := time.Now().Add(window)
	for {
		if errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(poll)
	}
}

// detachFromTerminal runs cmd in a new session instead of merely a new process
// group. It exists for the login-shell probe: an interactive shell (zsh -i)
// that inherits a controlling terminal insists on being that terminal's
// foreground process group before it runs anything, and a Setpgid child of a
// foreground process never is, so zsh stops itself with SIGTTIN and the probe
// sits there until the timeout kills it. That is exactly what happens when
// `daemon run` is started from a terminal. A session of its own has no
// controlling terminal, which is the condition the probe already works under
// as a launchd/systemd service. Setsid also makes the child its own process
// group leader (pgid == pid), so TerminateShellCommandGroup still reaps the
// whole tree; Setpgid must not be combined with it because setpgid(2) fails
// for a session leader.
func detachFromTerminal(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
