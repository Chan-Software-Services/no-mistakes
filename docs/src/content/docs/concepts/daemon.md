---
title: Daemon & Worktrees
description: Background process management, worktrees, state, and recovery.
---

The daemon is a long-running background process that manages pipeline runs. The
installer prefers setting it up as a managed background service, and
`no-mistakes`, `init`, `attach`, `rerun`, and `update` keep that service
installed and running for you when that path is available.

## Why a daemon exists

The daemon exists so `git push no-mistakes` stays fast and the gate can keep
working after your shell command returns.

- Git hands the push to the local gate repo.
- The hook notifies the daemon and exits immediately.
- The daemon owns the long-running work: worktrees, pipeline execution, TUI
  events, state, cleanup, and crash recovery.

```mermaid
flowchart LR
  push["git push no-mistakes"] --> gate["Gate repo hook"] --> daemon["Daemon"]
  daemon --> run["Run in detached worktree"]
  daemon --> state["Persist state + logs"]
  run --> tui["TUI can attach or detach"]
  run --> cleanup["Cleanup when run finishes"]
```

On macOS this is a per-user `launchd` agent, on Linux a per-user `systemd` service, and on Windows a Task Scheduler task. The installed artifact names are scoped by `NM_HOME` with a short stable suffix, so the paths and service identifiers look like `~/Library/LaunchAgents/com.kunchenguid.no-mistakes.daemon.<suffix>.plist`, `~/.config/systemd/user/no-mistakes-daemon-<suffix>.service`, and the Windows task `no-mistakes-daemon-<suffix>`. That keeps multiple `no-mistakes` installs from colliding when they use different `NM_HOME` roots. Those service managers keep the daemon available across CLI invocations and restart it after `no-mistakes update` replaces the binary. A managed service starts with a minimal environment, so at daemon startup it resolves `PATH` and proxy variables from your login shell and the baked-in service definition; [Environment the daemon sees](/no-mistakes/reference/environment/#environment-the-daemon-sees) owns that resolution story. Restart the daemon after changing those values. If managed service install or startup is unavailable or fails, `no-mistakes` falls back to starting a detached daemon process instead.

## Starting and stopping

Most people do not need to manage the daemon directly. The usual commands
already make sure it exists when needed.

```sh
# Explicit management
no-mistakes daemon start
no-mistakes daemon stop
no-mistakes daemon restart
no-mistakes daemon status

# Ensures the daemon is running, using the managed service when possible
no-mistakes
no-mistakes init
no-mistakes attach
no-mistakes rerun
no-mistakes axi run
no-mistakes axi respond

# Resets the daemon after replacing the binary
no-mistakes update
```

`no-mistakes update` stops and starts the daemon when it is running, or when stale daemon artifacts exist, so the new executable is used.
It prefers the managed service path and falls back to a detached daemon if service startup is unavailable or fails.
If pending or running pipeline runs exist, `update` refuses to restart the daemon by default and prints each active run's ID, status, branch, and short head SHA. Pass `--force` to restart the daemon anyway and accept that those runs may fail; `-y`/`--yes` does not bypass this guard.
If the daemon is already running from a different executable path, or it does not answer and its executable path differs, update still prompts before replacing it; `-y`/`--yes` answers that prompt non-interactively.
If the daemon executable path cannot be determined, the update aborts before replacing anything.

`no-mistakes daemon stop` and `no-mistakes daemon restart` apply the same guard: if pending or running pipeline runs exist, each refuses by default and lists the active runs, and each takes its own `--force` to proceed anyway.
The runs are read from the database, so the guard holds for a daemon that does not answer.
When the database cannot be read, both refuse without `--force`, saying they cannot tell whether runs are active, and with `--force` they warn and go on.
While no daemon answers and the database cannot be read, `daemon start`, `daemon stop`, `daemon restart` and `update` count every gate under `NM_HOME` as registered for the containment rule below.
That `--force` override is available only to an ordinary top-level caller. A
process descended from an active validation-step agent cannot start, stop,
restart, or update the daemon; recursive containment refuses the command before
any lifecycle mutation, with no `--force` or `--yes` bypass.
While a daemon does not answer, or cannot be reached although the recorded one is alive, these commands walk the caller's process ancestry themselves, and refuse a process descended from the recorded daemon or from the agent of an active step.
The recorded daemon counts only when its start time matches the record, and the agents of active steps only when the database can be read.
While the daemon is not running, only the caller's working directory is checked, so the rule then holds only for a caller inside a registered gate's worktree.
This containment stops a validation step that reaches for its own pipeline's controls by mistake or as a shortcut; it is no security boundary against a process of the same user that sets out to get round it.
Every invocation of `daemon stop`, `daemon restart`, or `update` - forced or not - logs the caller's PID, parent PID, and parent command line to `~/.no-mistakes/logs/cli.log` so a later incident can identify which agent or process triggered it.

The daemon writes an identity record to `~/.no-mistakes/daemon.pid` and listens on a Unix socket at `~/.no-mistakes/socket`. On Windows, it uses a localhost TCP listener and a protected endpoint file at the same path. CLI clients bound how long they wait for that socket to accept a connection with `daemon_connect_timeout` (default `3s`, override with `NM_DAEMON_CONNECT_TIMEOUT`), so a daemon process that is alive but stuck fails the connection instead of hanging the caller; see [Troubleshooting](/no-mistakes/guides/troubleshooting/#check-for-stale-artifacts).
Commands that ensure the daemon is running (`no-mistakes`, `init`, `attach`, `rerun`, `axi run`, `axi respond`) also fail fast rather than silently starting a replacement daemon when the socket file exists but nothing is listening on it, such as a dead socket left behind by an unclean exit; `no-mistakes daemon start` self-heals past that case.

Once the socket has accepted a connection, the daemon has 10 seconds to answer the health check.
A missing socket, or one nothing is listening on, is answered at once, without that wait.
A daemon that does not answer in time may still be running, so it is never treated as one that is not running.
`daemon start`, and the commands that ensure the daemon is running, fail saying the daemon did not answer, and start and kill nothing.
`no-mistakes`'s status views (`axi`, `status`, `doctor`) show it as `not answering`, and `axi abort --run` fails without reporting the run's stored state as final.
Commands that need the daemon to classify where they are called from refuse; `daemon start`, `daemon stop`, `daemon restart` and `update` classify the caller locally instead, so the daemon can still be recovered.
To recover, run `no-mistakes daemon stop`.
With a managed service, it asks the service manager to stop the unit instead of sending a shutdown request, and waits for the process to exit.
A daemon with no managed service, or whose unit the service manager could not stop, is sent a shutdown request, and when that gets no reply the command waits for the process to exit.
A process still running after either wait is ended by its recorded process ID, after checking that the ID still belongs to that daemon.
When the connection for the shutdown request itself times out, the process is ended that way at once, with no wait.
A process that fails that check is never killed, and the error says what was found.
After accepting a shutdown request, `daemon stop` waits for the daemon process itself to exit before returning success. Losing IPC health is not enough because the listener closes near the start of shutdown, while the singleton lock and other process-owned resources are released only at process exit. `daemon restart` uses the same complete-stop handoff before starting the replacement, so the old and new processes do not contend for the root.

Process launch and daemon readiness are separate states. After taking the singleton lock, the daemon publishes its PID before exclusive crash recovery begins, but startup is not successful until the IPC server returns a real health response. `daemon start` allows up to 45 seconds for cold environment setup and recovery, reports a child that exits before readiness promptly, and never treats the PID file or a bound socket as proof that the daemon is ready. If detached startup times out, the command kills and reaps that child before returning; if managed startup fails, it cleans up the managed attempt before trying the detached fallback and preserves both errors when both paths fail.

Only one live daemon can own an `NM_HOME` at a time.
At startup - before crash recovery runs and before the socket is bound - the daemon takes an exclusive OS file lock on `~/.no-mistakes/daemon.lock` and holds it for the life of the process.
A second daemon started against the same root fails with "a no-mistakes daemon is already running for this NM_HOME" (with the holder's PID and start time when available) instead of stealing the first daemon's socket and running crash recovery against its live runs.
The OS releases the lock automatically when the owning process exits or crashes, even on SIGKILL, so unlike the PID file the lock can never go stale.
As an independent safety layer, the daemon also refuses to bind the Unix socket while something is still answering on it; only a provably stale socket file (nothing listening) is removed and rebound.

## What it does

When a push arrives via the post-receive hook:

1. Creates a detached worktree at `~/.no-mistakes/worktrees/<repoID>/<runID>/`, or at `<root>/<runID>` when [`worktree_roots`](/no-mistakes/reference/global-config/#worktree_roots) names a directory for that repository. The placement is resolved once, at run creation, and recorded on the run, so editing the setting never retargets a run that already exists. The worktree is registered with the gate repository only once it is fully created (on a gate whose refs are in the `files` format, git's long-standing default), so a push that arrives while a run is starting is not disturbed by it
2. Starts the pipeline executor in that worktree
3. Streams events to any connected TUI clients and serves request/response state to AXI clients
4. Cleans up the worktree when the run finishes (success or failure), subject to the retention rules below. The cleanup first unregisters the worktree from the gate repository and only then deletes it, so a push that arrives while a finished run is being cleaned up is not disturbed by it. A removed worktree leaves a two-file entry (`commondir` and `locked`) under the gate repository's `worktrees/` directory, which a later cleanup in the same repository deletes once it is over a minute old

An unresolved [`protected_paths`](/no-mistakes/reference/repo-config/#protected_paths) refusal preserves the index and working files across daemon shutdown, cancellation by a newer push, and crash recovery, including when trusted-config loading fails and the run cannot resume. This retention does not weaken recovery validation or keep a terminal run active: orphan-process cleanup and test-evidence expiry still apply. Successful completion of the refused step releases this protection; deliberate operator skip and abort retain their existing cleanup behavior.

Event delivery is bounded, so a slow or wedged client can never stall a run. Under pressure the daemon may drop ordinary log output, but it never silently loses a state change: it coalesces those into a single gap signal, and the TUI and `axi` respond by re-reading authoritative run state. A live view can therefore skip log lines while it is behind, but it converges on the run's real state. After a dropped connection, the TUI retries with a bounded delay and reconciles when it reattaches; if the daemon remains unavailable, it surfaces the connection error instead of retrying forever.

Pipeline agents are prompted to keep intentional writes inside that detached worktree and avoid changing system state outside it, such as Homebrew packages, apps under `/Applications`, or global tool configuration.
That reduces surprising machine-level side effects and macOS App Management prompts, but it is prompt steering rather than a true sandbox.
While executing steps, the daemon also owns child-process cleanup.
Configured commands and one-shot agent subprocesses are terminated as a process tree on completion, failure, or cancellation so leaked test workers, build watchers, or dev servers cannot accumulate across runs.
Each process is asked to exit first and only forcibly killed if it is still running a few seconds later.
A process can still escape that tree by detaching itself into its own session, so when a run finishes the daemon also terminates anything still standing in that run's worktree, or in its Test step's scratch directory (`scratch/` inside the run's [evidence directory](/no-mistakes/reference/global-config/#testevidence)), before either directory is removed.
That sweep is scoped by working directory: it never touches a directory of a run that is still active, and it matches only a process working under `~/.no-mistakes/worktrees/`, in a run worktree a run record names in a configured worktree root, or in a run's scratch directory, then ends that process with its descendants and the members of a process group it leads.
A scratch directory that is a symbolic link, or whose run evidence directory is one, is not followed.
A process that left those directories, or that works elsewhere in the evidence directory, is not reached unless it is a descendant of a matched process or in a process group one leads.
A Docker container outlives every process of the run, so the Test step's prompts ask its agent to label each container, network, and volume it starts with `no-mistakes.run=<run id>`, and when the run ends, failed runs included, the daemon removes every container (with its anonymous volumes), network, and volume carrying that run's label.
A run the previous daemon was executing when it died is reaped the same way at the next startup, with its orphan worktree.
Nothing without the label is ever touched, and a machine without Docker, or whose Docker engine is not running, skips this step.

Git starts its own auto-maintenance as a fetch, commit, merge, pull, or `am` finishes, and detaches it into a session of its own a moment later.
So that the git call's own cleanup does not end that maintenance while it holds its lock, on Unix a git call no-mistakes runs through its git runner gets up to half a second after git exits for its processes to leave on their own before the rest are ended.
A background child of a hook that never leaves is still ended, at most half a second later.
A maintenance that an earlier version ended while it held its lock leaves a `maintenance.lock` that makes git skip auto-maintenance in that repository, so before a fetch, commit, merge, pull, `am`, or rebase it runs, no-mistakes removes a `maintenance.lock` more than 12 hours old, and git's auto-maintenance runs there again.
It does so only when the directory it runs git in, or the `--git-dir` it passes, names the repository itself, so a call made from a subdirectory of a checkout leaves the lock alone.

On Linux, a step that exhausts memory fails only its own run.
Configured commands, agent subprocesses, and managed agent servers raise their `oom_score_adj` so the kernel OOM killer picks them before the daemon.
The generated systemd unit sets `OOMPolicy=continue`, so one killed step no longer stops the whole service and fails every other in-flight run with "daemon shutting down".
When a step process is killed and the daemon's cgroup records a new `oom_kill`, the step fails with "ran out of memory" appended to its original error text, and the step log keeps the command output printed before the kill.
An existing unit picks up the policy when `no-mistakes daemon start` or `restart` refreshes the service definition.

## Concurrent push handling

If you push to the same branch while a run is already active, the daemon:

1. Cancels the in-progress run (reason: "cancelled: superseded by new push")
2. Waits for it to finish
3. Starts a new run with the latest push

Pushes to different branches run concurrently.

This is another reason the daemon exists: branch-level coordination is easier to
reason about in one long-lived process than inside independent hook invocations.

## Crash recovery

On startup, the daemon checks for runs that were left in `pending` or `running` status (which means the daemon crashed while they were active):

- Completes legacy active rows whose persisted PR state is already `merged` or `closed`, including their CI step, before active-run recovery and parked-run planning
- Resumes only fully recorded parked approval gates whose worktree and step history can be validated; incomplete or ambiguous active runs fail closed
- Rebuilds a parked run with the repository gate list pinned in `runs.gates_json` when that run started, never the current default-branch list. An absent pin on an older run means the core pipeline, while an invalid pin refuses recovery
- Re-resolves and validates any configured repository forge profile before rebuilding the recovered run, so resumed provider checks and agents use the same repository-scoped identity model rather than persisted credentials or ambient active accounts
- As soon as a parked CI gate is resumed, re-checks its persisted PR URL through the configured provider; a currently merged or closed PR completes the stale gate, while an open, unknown, or unreachable PR remains parked. The [`protected_paths` refusal exception](/no-mistakes/reference/repo-config/#protected_paths) prevents automatic reconciliation. The gate takes responses while that re-check runs, for up to [`gate_reconcile_timeout`](/no-mistakes/reference/global-config/#gate_reconcile_timeout), as a gate parked without a restart does: a response sent then is accepted, and decides the gate once the re-check returns unless the re-check failed the run. A response sent after the re-check completed the gate is refused, because no step is awaiting approval by then
- Preserves a run that was actively monitoring CI for an already-created PR as `ci_monitor_interrupted` rather than failing it: the PR is still open, so a restart mid-monitor is not a pipeline failure. That run is terminal and never resumed
- Before failing any other stale active run, verifies its managed worktree head and pins an unpublished descendant under the run-specific recovery ref so later rerun or guarded custody recovery does not fall back to a stale gate branch
- Marks every other stale active run as `failed` with the message "daemon crashed during execution"
- Reaps orphaned managed agent servers left behind by a crashed daemon or setup wizard
- Terminates processes a crashed daemon left running in worktrees, and in Test step scratch directories, that no run owns any more, using the same working-directory scoping as run cleanup plus a ten-minute age floor so a run starting concurrently with startup is never mistaken for a leak. The floor does not apply to a run whose worktree startup is about to remove: that worktree and the run's scratch directory are swept as at run cleanup. For a `ci_monitor_interrupted` run this step terminates nothing unless the run's worktree is still on disk with the run's recorded head commit checked out
- Removes orphaned worktree directories - but never one whose run is still `pending` or `running`, or whose unresolved refusal requires [retention](#what-it-does); under `~/.no-mistakes/worktrees/` that means eligible leftovers from terminal runs plus directories with no matching run record, while in a [configured worktree root](/no-mistakes/reference/global-config/#worktree_roots) only the directories run records name are ever swept or removed. A `ci_monitor_interrupted` worktree is also kept when its checked-out commit differs from the run's last pushed commit, since it may still hold an unpushed CI auto-fix commit
- Migrates gates named by authoritative repository records, plus legacy directories with the strict `<repoID>.git` shape. It first restores the ref format of a gate that an older no-mistakes left without it, so that the gate's parked runs resume in the same start. Before changing an unstamped candidate, it validates that the directory is a bare repository without relying on the current directory or ancestor Git discovery; unrelated and malformed directories are rejected without hook or Git mutation
- For a validated legacy gate, installs or refreshes the no-mistakes-managed pre-receive admission and post-receive notification hooks, preserving an existing custom pre-receive hook behind the admission wrapper, then enables push-option support and reapplies per-worktree hook-path isolation
- Records a content-versioned gate configuration stamp only after the whole migration succeeds. Normal restarts check current stamped gates from the filesystem without rerunning the mutating Git commands
- Clears any parked-awaiting-agent marker so a recovered failed run is not shown as still waiting for `axi respond`
- [Converts the gates](#converting-gates-to-reftable) that still keep their refs as files to Git's reftable format

### Converting gates to reftable

After the worktree cleanup, a daemon start converts each existing gate that has no worktree to the reftable format, and keeps every ref.
It does not convert a gate in place: it converts a copy beside the gate, syncs it to disk, and exchanges the two directories in one step.
The gate is whole at every moment, so a stop at any point leaves the old gate or the new one, and at most a directory that a later start deletes.

A gate is put off to a later start when:

- a run's worktree is registered in it, as for a parked run
- another no-mistakes process is using its refs, or Git is maintaining it
- it changes during the conversion
- the time for this start is up

A gate keeps the files format on Git before 2.48, on Windows, and on a file system that cannot exchange two directories in one step.
`daemon.log` has a `gate keeps the files ref format for now` line with the reason for each gate that is put off, and one line for all gates on an older Git or on Windows.
A conversion that fails is logged as a warning, leaves the gate as it was, and does not stop the start.

The conversion can hold up a start for up to about 10 seconds, which all gates share, with the smallest gates first.
A gate that is not done by then stays on files, works as before, and costs those seconds again at the next start; there is no way to force it.
A gate with 2000 loose refs and as many reflogs was measured at 5.5 seconds, and at 15.0 seconds in a busier run, so on a busy machine a gate of that size can miss the limit.

A push that an earlier daemon admitted, and whose ref Git writes only while a new daemon's start converts the gate, can exit 0 and still be missing from the converted gate.
The client is told that the pipeline was not notified; make the push again.

## Logging

Daemon lifecycle logs go to `~/.no-mistakes/logs/daemon.log`. Startup logs report concise phase durations, gate migration counts, and a final `daemon ready` message only after IPC health succeeds. Successful read-only IPC requests such as health and run-state reads appear only at `debug`; mutations, stream starts, lifecycle transitions, and failed requests remain visible at `info` or `warn`.

Managed Rovo Dev and OpenCode server stdout and stderr go to `~/.no-mistakes/logs/managed-server.log`, separate from concise server startup, exit, and failure summaries in the lifecycle log. Output written before the lifecycle logger is ready, plus direct crash output, goes to `~/.no-mistakes/logs/daemon-bootstrap.log`. The lifecycle log retains a 32 MiB current file and three backups, managed-server output retains a 16 MiB current file and two backups, and bootstrap/crash output retains a 1 MiB current file and two backups. Backups use `.1` for the newest retained file.

The setup wizard separately captures managed agent-server output in `~/.no-mistakes/logs/wizard-agent.log`. Each pipeline step writes to `~/.no-mistakes/logs/<runID>/<step>.log`, and fatal step errors are appended there so the step log includes the failure reason even when the detail comes from command stderr. `daemon stop`, `daemon restart`, and `update` invocations are logged separately to `~/.no-mistakes/logs/cli.log` with the caller's PID, parent PID, and parent command line.

Set the log level in global config:

```yaml
log_level: debug # debug | info | warn | error
```

## Shutdown

`no-mistakes daemon stop` stops the current daemon process without removing the managed service. The next `no-mistakes daemon start`, `no-mistakes`, `init`, `attach`, `rerun`, or `update` will start it again through the same service manager when available, or as a detached daemon otherwise.
The [starting and stopping](#starting-and-stopping) section owns the active-run
guard, the top-level `--force` override, and the separate validation-step
containment rule.

1. Cancels all active runs
2. Waits up to 30 seconds for goroutines to finish
3. Removes the PID file and socket
