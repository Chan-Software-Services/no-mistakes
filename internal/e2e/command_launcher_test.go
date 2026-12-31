//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/agent"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/testgit"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// launchedVariable is set by the stand-in launcher, so the recording git can
// tell whether it was started through it.
const launchedVariable = "NM_E2E_LAUNCHED"

// The planted logins of a journey's daemon. None may reach a launcher.
const (
	plantedGHToken    = "nm-e2e-planted-gh-token"
	plantedGiteaToken = "nm-e2e-planted-gitea-token"
	plantedAgentSock  = "/nm-e2e-planted-agent.sock"
)

const launcherGateStep = types.StepName("gate.test.marker")

// TestCommandLauncherJourney runs from a push to a PR with a command_launcher,
// and looks at every program the launcher and every git on PATH were started
// with.
func TestCommandLauncherJourney(t *testing.T) {
	launcher := newStandInLauncher(t)
	h := NewHarness(t, SetupOpts{Agent: "claude", GlobalConfigExtra: launcher.globalConfig()})
	gits := newRecordingGit(t, h)
	plantLogins(t)
	teaLog := setupGiteaRemote(t, h)

	// The repository's own key names a second script, which must do nothing.
	secondStarted := filepath.Join(t.TempDir(), "second-started")
	second := writeScript(t, filepath.Join(t.TempDir(), "second-launcher.sh"),
		"touch "+shellQuote(secondStarted)+"\nexec \"$@\"\n")
	commands := newMarkerCommands(t)
	pushMainRepoConfig(t, h, commands.repoConfig("")+fmt.Sprintf("command_launcher: %q\n", second))

	if out, err := h.Run("init"); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	const branch = "feature/command-launcher"
	h.CommitChange(branch, "launched.txt", "launched\n", "add launched.txt")
	h.PushToGate(branch)

	run := h.WaitForRun(branch, 120*time.Second)
	if run.Status != types.RunCompleted {
		t.Fatalf("run status = %q, want completed; error = %s", run.Status, deref(run.Error))
	}
	if run.PRURL == nil || !strings.HasPrefix(*run.PRURL, "http://"+giteaHost+"/"+giteaRepoSlug+"/pulls/") {
		t.Fatalf("PR URL = %v, want a Gitea pull URL under %s/%s", run.PRURL, giteaHost, giteaRepoSlug)
	}
	if len(readTeaStubInvocations(t, teaLog)) == 0 {
		t.Fatal("no tea invocations recorded; the pipeline never called the Gitea host")
	}

	launched := launcher.starts.read(t)
	for _, name := range markerCommandNames {
		commands.assertLaunched(t, launched, name)
		if _, err := os.Stat(commands.marker(name)); err != nil {
			t.Errorf("the %s command left no marker: %v", name, err)
		}
	}

	recorded := gits.read(t)
	assertWorktreeGitLaunched(t, h, run.ID, recorded)

	// Nothing a launched program is given names a login or the remote.
	forbidden := []string{
		plantedGHToken, plantedGiteaToken, plantedAgentSock,
		giteaHost + "/" + giteaRepoSlug, h.UpstreamDir,
	}
	for _, start := range launched {
		for _, value := range forbidden {
			if strings.Contains(start.raw, value) {
				t.Errorf("launcher record of %q holds %q", start.args, value)
			}
		}
	}

	// The login was there to remove: the gate's own fetch has it.
	gateDir := canonicalForCompare(t, filepath.Join(h.NMHome, "repos", h.repoID()+".git"))
	if !slices.ContainsFunc(recorded, func(start programStart) bool {
		call := parseGitStart(start)
		return call.subcommand == "fetch" &&
			(within(call.dir, gateDir) || within(call.gitDir, gateDir)) &&
			start.env("GH_TOKEN") == plantedGHToken
	}) {
		t.Error("no fetch in the gate had the planted GH_TOKEN")
	}

	if _, err := os.Stat(secondStarted); !os.IsNotExist(err) {
		t.Errorf("the repository's command_launcher was started (stat err = %v)", err)
	}
	assertGateKeepsReftable(t, h, "after the launched run")
}

// TestCommandLauncherMissingJourney names a launcher that does not exist: the
// run fails and no project command starts some other way.
func TestCommandLauncherMissingJourney(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-launcher")
	h := NewHarness(t, SetupOpts{Agent: "claude", GlobalConfigExtra: fmt.Sprintf("command_launcher: %q\n", missing)})
	commands := newMarkerCommands(t)
	pushMainRepoConfig(t, h, commands.repoConfig(""))

	if out, err := h.Run("init"); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	const branch = "feature/missing-launcher"
	h.CommitChange(branch, "launched.txt", "launched\n", "add launched.txt")
	h.PushToGate(branch)

	run := h.WaitForRun(branch, 120*time.Second)
	if run.Status != types.RunFailed {
		t.Fatalf("run status = %q, want failed; error = %s", run.Status, deref(run.Error))
	}
	for _, want := range []string{"command_launcher", missing} {
		if !strings.Contains(deref(run.Error), want) {
			t.Errorf("run error %q does not hold %q", deref(run.Error), want)
		}
	}
	for _, name := range markerCommandNames {
		if _, err := os.Stat(commands.marker(name)); !os.IsNotExist(err) {
			t.Errorf("the %s command ran without the launcher (stat err = %v)", name, err)
		}
	}
}

// TestCommandLauncherSurvivesARestart parks a run at a command gate, replaces
// the daemon, and approves: what runs afterwards is still launched.
func TestCommandLauncherSurvivesARestart(t *testing.T) {
	launcher := newStandInLauncher(t)
	h := NewHarness(t, SetupOpts{Agent: "claude", GlobalConfigExtra: launcher.globalConfig()})
	gits := newRecordingGit(t, h)
	commands := newMarkerCommands(t)
	// The gate fails, so the run parks there.
	pushMainRepoConfig(t, h, commands.repoConfig("false && "))

	if out, err := h.Run("init"); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	const branch = "feature/launcher-restart"
	h.CommitChange(branch, "launched.txt", "launched\n", "add launched.txt")
	h.PushToGate(branch)

	parked := waitForStepStatus(t, h, branch, launcherGateStep, types.StepStatusAwaitingApproval, 90*time.Second)
	before := launcher.starts.read(t)
	for _, name := range []string{"lint", "format"} {
		if commands.launched(before, name) {
			t.Fatalf("the %s command ran before the run parked", name)
		}
	}
	launcher.starts.clear(t)
	gits.clear(t)

	// A graceful stop cancels an active run, so the daemon is killed.
	pid := daemonPIDForRoot(t, h)
	process, err := os.FindProcess(pid)
	if err != nil {
		t.Fatalf("find daemon %d: %v", pid, err)
	}
	if err := process.Kill(); err != nil {
		t.Fatalf("kill daemon %d: %v", pid, err)
	}
	if out, err := h.Run("daemon", "start"); err != nil {
		t.Fatalf("daemon start after the kill: %v\n%s", err, out)
	}
	if got := daemonPIDForRoot(t, h); got == pid {
		t.Fatalf("daemon pid is still %d after the restart", pid)
	}

	var respondErr error
	for attempt := 0; attempt < 100; attempt++ {
		if respondErr = h.RespondError(parked.ID, launcherGateStep, types.ActionApprove); respondErr == nil {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if respondErr != nil {
		h.dumpDebugState()
		t.Fatalf("approve after restart: %v (%s)", respondErr, h.runProgressByID(parked.ID))
	}
	run := h.WaitForRun(branch, 120*time.Second)
	if run.Status != types.RunCompleted {
		t.Fatalf("run status = %q, want completed; error = %s", run.Status, deref(run.Error))
	}

	after := launcher.starts.read(t)
	for _, name := range []string{"lint", "format"} {
		commands.assertLaunched(t, after, name)
	}
	assertWorktreeGitLaunched(t, h, run.ID, gits.read(t))
}

// plantLogins gives the daemon a journey starts, and so every git it runs,
// logins that a launched program must not get.
func plantLogins(t *testing.T) {
	t.Helper()
	t.Setenv("GH_TOKEN", plantedGHToken)
	t.Setenv("GITEA_TOKEN", plantedGiteaToken)
	t.Setenv("SSH_AUTH_SOCK", plantedAgentSock)
}

// programStart is one start of the stand-in launcher or of the recording git.
type programStart struct {
	dir     string
	args    []string
	environ []string
	raw     string
}

func (s programStart) env(name string) string {
	for _, entry := range s.environ {
		if value, ok := strings.CutPrefix(entry, name+"="); ok {
			return value
		}
	}
	return ""
}

// startLog is a directory with one file for each start: the directory, the
// number of words, the words and the environment, each ended by a NUL.
type startLog struct{ dir string }

func newStartLog(t *testing.T) startLog {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the recording scripts are POSIX shell scripts")
	}
	return startLog{dir: t.TempDir()}
}

// script is the body of a shell script that records its start and then runs
// then. A record gets its .start name only once it is whole.
func (l startLog) script(then string) string {
	return "record=$(mktemp " + shellQuote(filepath.Join(l.dir, "record.XXXXXX")) + ") || exit 125\n" +
		"{ printf '%s\\0' \"$(pwd -P)\" \"$#\" \"$@\"; env -0; } >\"$record\"\n" +
		"mv \"$record\" \"$record.start\"\n" +
		then + "\n"
}

func (l startLog) files(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(l.dir, "*.start"))
	if err != nil {
		t.Fatalf("list start records: %v", err)
	}
	return files
}

func (l startLog) read(t *testing.T) []programStart {
	t.Helper()
	var starts []programStart
	for _, file := range l.files(t) {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read start record: %v", err)
		}
		fields := strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
		var words int
		if len(fields) < 2 {
			t.Fatalf("start record %s is short: %q", file, data)
		}
		if _, err := fmt.Sscan(fields[1], &words); err != nil || len(fields) < 2+words {
			t.Fatalf("start record %s is malformed: %q", file, data)
		}
		starts = append(starts, programStart{
			dir:     fields[0],
			args:    fields[2 : 2+words],
			environ: fields[2+words:],
			raw:     string(data),
		})
	}
	return starts
}

func (l startLog) clear(t *testing.T) {
	t.Helper()
	for _, file := range l.files(t) {
		if err := os.Remove(file); err != nil {
			t.Fatalf("remove start record: %v", err)
		}
	}
}

// standInLauncher is the machine's launcher of a journey: it records its start
// and runs the program it was given.
type standInLauncher struct {
	path   string
	starts startLog
}

func newStandInLauncher(t *testing.T) standInLauncher {
	t.Helper()
	starts := newStartLog(t)
	path := writeScript(t, filepath.Join(t.TempDir(), "launcher.sh"),
		starts.script(launchedVariable+"=1 exec \"$@\""))
	return standInLauncher{path: path, starts: starts}
}

func (l standInLauncher) globalConfig() string {
	return fmt.Sprintf("command_launcher: %q\n", l.path)
}

// newRecordingGit puts a git in front of the real one on the PATH of everything
// h starts from here on.
func newRecordingGit(t *testing.T, h *Harness) startLog {
	t.Helper()
	starts := newStartLog(t)
	real, err := testgit.RealGit()
	if err != nil {
		t.Fatalf("find git: %v", err)
	}
	writeScript(t, filepath.Join(h.BinDir, "git"), starts.script("exec "+shellQuote(real)+" \"$@\""))
	return starts
}

func writeScript(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

var markerCommandNames = []string{"prepare", "test", "gate", "lint", "format"}

// markerCommands are the five kinds of project command, each leaving a marker
// file of its own.
type markerCommands struct{ dir string }

func newMarkerCommands(t *testing.T) markerCommands {
	t.Helper()
	return markerCommands{dir: t.TempDir()}
}

func (c markerCommands) marker(name string) string { return filepath.Join(c.dir, name) }

func (c markerCommands) command(name string) string {
	return "touch " + shellQuote(c.marker(name))
}

// repoConfig is the trusted repository config. gatePrefix goes before the
// gate's command.
func (c markerCommands) repoConfig(gatePrefix string) string {
	return fmt.Sprintf(`commands:
  prepare: %q
  test: %q
  lint: %q
  format: %q
gates:
  - name: marker
    after: test
    command: %q
`, c.command("prepare"), c.command("test"), c.command("lint"), c.command("format"), gatePrefix+c.command("gate"))
}

// launched reports whether a start holds the command name.
func (c markerCommands) launched(starts []programStart, name string) bool {
	return slices.ContainsFunc(starts, func(start programStart) bool {
		return strings.Contains(strings.Join(start.args, "\n"), c.command(name))
	})
}

func (c markerCommands) assertLaunched(t *testing.T, starts []programStart, name string) {
	t.Helper()
	if !c.launched(starts, name) {
		t.Errorf("the launcher never started the %s command", name)
	}
}

// gitStart is where one recorded git ran and which subcommand it ran.
type gitStart struct {
	dir, workTree, gitDir, subcommand string
}

func parseGitStart(start programStart) gitStart {
	call := gitStart{dir: start.dir}
	at := func(path string) string {
		if filepath.IsAbs(path) {
			return path
		}
		return filepath.Join(call.dir, path)
	}
	args := start.args
	for i := 0; i < len(args); i++ {
		flag, value, joined := strings.Cut(args[i], "=")
		if !joined && (flag == "-C" || flag == "-c" || flag == "--work-tree" || flag == "--git-dir") && i+1 < len(args) {
			i++
			value = args[i]
		}
		switch {
		case flag == "-C":
			call.dir = at(value)
		case flag == "--work-tree":
			call.workTree = at(value)
		case flag == "--git-dir":
			call.gitDir = at(value)
		case !strings.HasPrefix(flag, "-"):
			call.subcommand = args[i]
			return call
		}
	}
	return call
}

func within(path, root string) bool {
	return path == root || strings.HasPrefix(path, root+string(filepath.Separator))
}

// assertWorktreeGitLaunched checks every recorded git of the daemon's that ran
// in the run's worktree: it was launched, and it did not talk to a remote.
func assertWorktreeGitLaunched(t *testing.T, h *Harness, runID string, recorded []programStart) {
	t.Helper()
	// A process's own directory is resolved, while a -C or --work-tree may
	// name the worktree through a link in the home it was given.
	var worktrees []string
	for _, home := range []string{h.NMHome, canonicalForCompare(t, h.NMHome)} {
		worktrees = append(worktrees, paths.WithRoot(home).WorktreeDir(h.repoID(), runID))
	}
	inWorktree := func(path string) bool {
		return slices.ContainsFunc(worktrees, func(worktree string) bool { return within(path, worktree) })
	}
	var seen int
	for _, start := range recorded {
		call := parseGitStart(start)
		if !inWorktree(call.dir) && !inWorktree(call.workTree) {
			continue
		}
		// The agent's own git is not the daemon's.
		if start.env(agent.GateRoleEnvVar) == "1" {
			continue
		}
		seen++
		if start.env(launchedVariable) != "1" {
			t.Errorf("git %q in the run's worktree was not launched", start.args)
		}
		if slices.Contains([]string{"fetch", "push", "ls-remote", "pull", "clone"}, call.subcommand) {
			t.Errorf("git %q ran in the run's worktree", start.args)
		}
	}
	if seen == 0 {
		t.Errorf("no git was recorded in the run's worktree %s", worktrees[0])
	}
}
