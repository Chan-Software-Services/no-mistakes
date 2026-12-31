package update

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/paths"
)

func TestEnsureDaemonUsesCurrentExecutableAllowsWindowsCaseDifferences(t *testing.T) {
	origGOOS := currentGOOS
	origDaemonIsRunning := daemonIsRunning
	origDaemonExecutablePath := daemonExecutablePath
	t.Cleanup(func() {
		currentGOOS = origGOOS
		daemonIsRunning = origDaemonIsRunning
		daemonExecutablePath = origDaemonExecutablePath
	})

	currentGOOS = "windows"
	daemonIsRunning = func(*paths.Paths) (bool, error) {
		return true, nil
	}
	daemonExecutablePath = func(*paths.Paths) (string, error) {
		return `c:\program files\no-mistakes\NO-MISTAKES.exe`, nil
	}

	u := &updater{
		executablePath: `C:\Program Files\No-Mistakes\no-mistakes.exe`,
		paths:          paths.WithRoot(t.TempDir()),
	}

	if err := u.ensureDaemonUsesCurrentExecutable(); err != nil {
		t.Fatalf("ensureDaemonUsesCurrentExecutable error = %v", err)
	}
}

// A daemon that does not answer is still running, maybe from another binary, so
// an update asks before it replaces it.
func TestEnsureDaemonUsesCurrentExecutableAsksAboutAnUnansweringDaemon(t *testing.T) {
	origDaemonIsRunning := daemonIsRunning
	origDaemonExecutablePath := daemonExecutablePath
	t.Cleanup(func() {
		daemonIsRunning = origDaemonIsRunning
		daemonExecutablePath = origDaemonExecutablePath
	})

	daemonIsRunning = func(*paths.Paths) (bool, error) {
		return false, fmt.Errorf("check daemon: %w", &ipc.CallTimeoutError{Method: ipc.MethodHealth})
	}
	daemonExecutablePath = func(*paths.Paths) (string, error) {
		return filepath.Join(t.TempDir(), "other", "no-mistakes"), nil
	}

	var asked strings.Builder
	u := &updater{
		executablePath: filepath.Join(t.TempDir(), "no-mistakes"),
		paths:          paths.WithRoot(t.TempDir()),
		stdin:          strings.NewReader("n\n"),
		stderr:         &asked,
	}

	err := u.ensureDaemonUsesCurrentExecutable()
	if err == nil || !strings.Contains(err.Error(), "daemon is running from") {
		t.Fatalf("ensureDaemonUsesCurrentExecutable error = %v, want the declined takeover", err)
	}
	if !strings.Contains(asked.String(), "Replace the running daemon") {
		t.Fatalf("update should ask before replacing the daemon, wrote %q", asked.String())
	}
}

func TestDefaultResetDaemonReportsOfflineWhenRestartFails(t *testing.T) {
	origIsRunning := daemonIsRunning
	origStop := daemonStop
	origStart := daemonStart
	t.Cleanup(func() {
		daemonIsRunning = origIsRunning
		daemonStop = origStop
		daemonStart = origStart
	})

	checks := 0
	daemonIsRunning = func(*paths.Paths) (bool, error) {
		checks++
		if checks == 1 {
			return true, nil
		}
		return false, nil
	}
	daemonStop = func(*paths.Paths) error { return nil }
	daemonStart = func(*paths.Paths) error { return errors.New("boom") }

	err := defaultResetDaemon(&paths.Paths{})
	if err == nil {
		t.Fatal("defaultResetDaemon should fail when restart fails")
	}
	var resetErr *daemonResetError
	if !errors.As(err, &resetErr) {
		t.Fatalf("expected daemonResetError, got %T", err)
	}
	if !resetErr.daemonOffline {
		t.Fatal("expected daemon to be marked offline")
	}
	if checks < 2 {
		t.Fatalf("expected follow-up daemon check, got %d checks", checks)
	}
	if !strings.Contains(err.Error(), "start daemon") {
		t.Fatalf("error = %v", err)
	}
}

func TestRunningDaemonExecutablePathUsesPIDFile(t *testing.T) {
	p := paths.WithRoot(t.TempDir())
	if err := os.WriteFile(p.PIDFile(), []byte(fmt.Sprintf("%d", os.Getpid())), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := runningDaemonExecutablePath(p)
	if err != nil {
		t.Fatalf("runningDaemonExecutablePath error = %v", err)
	}
	want, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if got != resolveExecutablePath(want) {
		t.Fatalf("runningDaemonExecutablePath = %q, want %q", got, resolveExecutablePath(want))
	}
}

func TestRunningDaemonExecutablePathHandlesExecutablePathsWithSpaces(t *testing.T) {
	if os.Getenv("NO_MISTAKES_TEST_CHILD") == "1" {
		// Announce that this process is running the copied binary, so the
		// parent reads /proc/<pid>/exe only after exec, never between fork
		// and exec while it still names the parent's binary.
		fmt.Println(childReadyLine)
		time.Sleep(10 * time.Second)
		return
	}

	originalPath, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	originalInfo, err := os.Stat(originalPath)
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(originalPath)
	if err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(t.TempDir(), "dir with spaces")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	copyPath := filepath.Join(dir, "no mistakes test binary"+filepath.Ext(originalPath))
	if err := os.WriteFile(copyPath, binary, originalInfo.Mode().Perm()); err != nil {
		t.Fatal(err)
	}

	cmd := startTestChild(t, copyPath)

	p := paths.WithRoot(t.TempDir())
	if err := os.WriteFile(p.PIDFile(), []byte(fmt.Sprintf("%d", cmd.Process.Pid)), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := runningDaemonExecutablePath(p)
	if err != nil {
		t.Fatalf("runningDaemonExecutablePath error = %v", err)
	}
	if got != resolveExecutablePath(copyPath) {
		t.Fatalf("runningDaemonExecutablePath = %q, want %q", got, resolveExecutablePath(copyPath))
	}
}

func TestExecutablePathForPIDUsesWindowsResolver(t *testing.T) {
	origGOOS := currentGOOS
	origWindowsResolver := windowsExecutablePathForPID
	t.Cleanup(func() {
		currentGOOS = origGOOS
		windowsExecutablePathForPID = origWindowsResolver
	})

	currentGOOS = "windows"
	called := false
	windowsExecutablePathForPID = func(pid int) (string, error) {
		called = true
		if pid != 4321 {
			t.Fatalf("pid = %d, want %d", pid, 4321)
		}
		return `C:\Program Files\no-mistakes\no-mistakes.exe`, nil
	}

	got, err := executablePathForPID(4321)
	if err != nil {
		t.Fatalf("executablePathForPID error = %v", err)
	}
	if !called {
		t.Fatal("expected windows resolver to be used")
	}
	if got != `C:\Program Files\no-mistakes\no-mistakes.exe` {
		t.Fatalf("executablePathForPID = %q", got)
	}
}

func TestDefaultResetDaemonRecoversWhenHealthCheckErrors(t *testing.T) {
	origIsRunning := daemonIsRunning
	origStop := daemonStop
	origStart := daemonStart
	t.Cleanup(func() {
		daemonIsRunning = origIsRunning
		daemonStop = origStop
		daemonStart = origStart
	})

	stopCalled := false
	startCalled := false
	daemonIsRunning = func(*paths.Paths) (bool, error) { return false, errors.New("health check failed") }
	daemonStop = func(*paths.Paths) error {
		stopCalled = true
		return nil
	}
	daemonStart = func(*paths.Paths) error {
		startCalled = true
		return nil
	}

	if err := defaultResetDaemon(&paths.Paths{}); err != nil {
		t.Fatalf("defaultResetDaemon error = %v", err)
	}
	if !stopCalled {
		t.Fatal("expected stop to be attempted after health-check error")
	}
	if !startCalled {
		t.Fatal("expected start to be attempted after health-check error")
	}
}

func TestDefaultResetDaemonNoopWhenDaemonOfflineAndNoArtifacts(t *testing.T) {
	origIsRunning := daemonIsRunning
	origStop := daemonStop
	origStart := daemonStart
	t.Cleanup(func() {
		daemonIsRunning = origIsRunning
		daemonStop = origStop
		daemonStart = origStart
	})

	p := paths.WithRoot(t.TempDir())
	stopCalled := false
	startCalled := false
	daemonIsRunning = func(*paths.Paths) (bool, error) { return false, nil }
	daemonStop = func(*paths.Paths) error {
		stopCalled = true
		return nil
	}
	daemonStart = func(*paths.Paths) error {
		startCalled = true
		return nil
	}

	if err := defaultResetDaemon(p); err != nil {
		t.Fatalf("defaultResetDaemon error = %v", err)
	}
	if stopCalled {
		t.Fatal("expected stop to be skipped when daemon is offline without artifacts")
	}
	if startCalled {
		t.Fatal("expected start to be skipped when daemon is offline without artifacts")
	}
}

func TestDefaultResetDaemonRecoversWhenDaemonArtifactsRemain(t *testing.T) {
	origIsRunning := daemonIsRunning
	origStop := daemonStop
	origStart := daemonStart
	t.Cleanup(func() {
		daemonIsRunning = origIsRunning
		daemonStop = origStop
		daemonStart = origStart
	})

	p := paths.WithRoot(t.TempDir())
	if err := os.WriteFile(p.Socket(), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}

	stopCalled := false
	startCalled := false
	daemonIsRunning = func(*paths.Paths) (bool, error) { return false, nil }
	daemonStop = func(*paths.Paths) error {
		stopCalled = true
		return nil
	}
	daemonStart = func(*paths.Paths) error {
		startCalled = true
		return nil
	}

	if err := defaultResetDaemon(p); err != nil {
		t.Fatalf("defaultResetDaemon error = %v", err)
	}
	if !stopCalled {
		t.Fatal("expected stop to be attempted when daemon artifacts remain")
	}
	if !startCalled {
		t.Fatal("expected start to be attempted when daemon artifacts remain")
	}
}

func TestDefaultResetDaemonDoesNotReportOfflineWhenRestartLeavesDaemonRunning(t *testing.T) {
	origIsRunning := daemonIsRunning
	origStop := daemonStop
	origStart := daemonStart
	t.Cleanup(func() {
		daemonIsRunning = origIsRunning
		daemonStop = origStop
		daemonStart = origStart
	})

	checks := 0
	daemonIsRunning = func(*paths.Paths) (bool, error) {
		checks++
		if checks == 1 {
			return true, nil
		}
		return true, nil
	}
	daemonStop = func(*paths.Paths) error { return nil }
	daemonStart = func(*paths.Paths) error { return errors.New("daemon already running") }

	err := defaultResetDaemon(&paths.Paths{})
	if err == nil {
		t.Fatal("defaultResetDaemon should fail when restart fails")
	}
	var resetErr *daemonResetError
	if !errors.As(err, &resetErr) {
		t.Fatalf("expected daemonResetError, got %T", err)
	}
	if resetErr.daemonOffline {
		t.Fatal("expected daemon to stay online")
	}
	if checks < 2 {
		t.Fatalf("expected follow-up daemon check, got %d checks", checks)
	}
}

// childReadyLine is what the copied test binary prints once it is running.
const childReadyLine = "no-mistakes-test-child-ready"

// startTestChild runs binary, a copy of this test binary, as the sleeping
// child of TestRunningDaemonExecutablePathHandlesExecutablePathsWithSpaces,
// with env added to this process's environment, and returns once the child
// reports ready. The test's cleanup kills the child.
func startTestChild(t *testing.T, binary string, env ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(binary, "-test.run=^TestRunningDaemonExecutablePathHandlesExecutablePathsWithSpaces$")
	cmd.Env = append(append(os.Environ(), "NO_MISTAKES_TEST_CHILD=1"), env...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	waitForChildReady(t, stdout)
	return cmd
}

// A test that re-executes this test binary starts a child whose TestMain
// never reaches the cleanup at its end: the parent kills the sleeping child of
// TestRunningDaemonExecutablePathHandlesExecutablePathsWithSpaces, and the
// child of TestSpawnBackgroundLeavesNoUnreapedChild exits in flag parsing on
// the background update flag. Whatever such a TestMain made in the temp dir
// therefore stayed there after every passing run.
func TestAReExecutedTestBinaryLeavesNothingInTheTempDir(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, env []string)
	}{
		{"killed test child", func(t *testing.T, env []string) {
			cmd := startTestChild(t, binary, env...)
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			_, _ = cmd.Process.Wait()
		}},
		{"background update check", func(t *testing.T, env []string) {
			cmd := exec.Command(binary, backgroundFlag, "v9.9.9")
			cmd.Env = append(os.Environ(), env...)
			out, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("background update check child: err = %v, want the test binary to reject the flag: %s", err, out)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			tc.run(t, []string{"TMPDIR=" + tmp, "TMP=" + tmp, "TEMP=" + tmp})

			entries, err := os.ReadDir(tmp)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				t.Errorf("re-executed test binary left %s in its temp dir", entry.Name())
			}
		})
	}
}

// waitForChildReady blocks until the child prints childReadyLine.
func waitForChildReady(t *testing.T, stdout io.Reader) {
	t.Helper()
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		if strings.TrimSpace(scanner.Text()) == childReadyLine {
			return
		}
	}
	t.Fatalf("test child exited before reporting ready: %v", scanner.Err())
}
