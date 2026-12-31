//go:build unix

package git

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/testgit"
)

const (
	// convertGateEnv names the gate that TestConvertGateInHelper converts.
	convertGateEnv = "NM_TEST_CONVERT_GATE"
	// sweepGatesEnv has it sweep the directory of the gates afterwards.
	sweepGatesEnv = "NM_TEST_SWEEP_GATES"
)

// TestConvertGateInHelper converts a gate in a process of its own, for the tests
// that stop one or run it from a hook.
func TestConvertGateInHelper(t *testing.T) {
	gate := os.Getenv(convertGateEnv)
	if gate == "" {
		t.Skip("run by other tests in a process of its own")
	}
	fmt.Println("converting")
	result, reason, err := ConvertRefsToReftable(context.Background(), gate)
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv(sweepGatesEnv) != "" {
		if err := SweepRefConversions(filepath.Dir(gate)); err != nil {
			t.Fatal(err)
		}
	}
	fmt.Println("done", result, reason)
}

// helperConversion is a conversion that runs in a process of its own. Each git it
// starts writes its process id, which is also its process group, to gitPidFile.
type helperConversion struct {
	cmd        *exec.Cmd
	output     *bufio.Scanner
	gitPidFile string
}

// startHelperConversion starts the conversion of gate and returns once it is
// about to run.
func startHelperConversion(t *testing.T, gate string) helperConversion {
	t.Helper()
	realGit, err := testgit.RealGit()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "git.pid")
	script := fmt.Sprintf("#!/bin/sh\necho $$ > '%s'\nexec '%s' \"$@\"\n", pidFile, realGit)
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestConvertGateInHelper$", "-test.v")
	cmd.Env = append(os.Environ(), convertGateEnv+"="+gate, "TMPDIR="+t.TempDir(),
		"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd.WaitDelay = 10 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	helper := helperConversion{cmd: cmd, output: bufio.NewScanner(stdout), gitPidFile: pidFile}
	helper.waitFor(t, "converting")
	return helper
}

func (h helperConversion) waitFor(t *testing.T, prefix string) string {
	t.Helper()
	for h.output.Scan() {
		if line := h.output.Text(); strings.HasPrefix(line, prefix) {
			return line
		}
	}
	t.Fatalf("the helper ended before it printed %q: %v", prefix, h.output.Err())
	return ""
}

// lastGit is the process id of the last git the conversion started, or 0.
func (h helperConversion) lastGit() int {
	content, _ := os.ReadFile(h.gitPidFile)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(content)))
	return pid
}

func TestConvertRefsSurvivesAKill(t *testing.T) {
	skipWithoutConversion(t)
	files, sha := newFilesGate(t)
	var updates strings.Builder
	for i := range 100 {
		fmt.Fprintf(&updates, "create refs/heads/branch-%d %s\n", i, sha)
	}
	create := exec.Command("git", "--git-dir="+files, "update-ref", "--stdin")
	create.Stdin = strings.NewReader(updates.String())
	if out, err := create.CombinedOutput(); err != nil {
		t.Fatalf("create the refs: %v: %s", err, out)
	}
	want := gateRefList(t, files)

	measured := startHelperConversion(t, copyTestGate(t, files))
	started := time.Now()
	line := measured.waitFor(t, "done ")
	runTime := time.Since(started)
	if !strings.HasPrefix(line, fmt.Sprintf("done %d", RefsConverted)) {
		t.Fatalf("the helper did not convert the gate: %s", line)
	}
	if err := measured.cmd.Wait(); err != nil {
		t.Fatal(err)
	}

	const kills = 8
	for i := range kills {
		delay := runTime * time.Duration(2*i+1) / (2 * kills)
		withGit := i%2 == 0
		t.Run(fmt.Sprintf("after %d of %d with its git %v", 2*i+1, 2*kills, withGit), func(t *testing.T) {
			t.Parallel()
			gate := copyTestGate(t, files)
			helper := startHelperConversion(t, gate)
			time.Sleep(delay)
			if withGit {
				// Stopped first, so that it starts no other git.
				_ = helper.cmd.Process.Signal(syscall.SIGSTOP)
				if pid := helper.lastGit(); pid > 0 {
					_ = syscall.Kill(-pid, syscall.SIGKILL)
				}
			}
			_ = helper.cmd.Process.Kill()
			_ = helper.cmd.Wait()
			// A git that runs on writes in the copy; wait for it before the
			// test's directory goes.
			defer func() {
				pid := helper.lastGit()
				for deadline := time.Now().Add(30 * time.Second); pid > 0 && syscall.Kill(-pid, 0) == nil; {
					if time.Now().After(deadline) {
						t.Errorf("git %d is still running", pid)
						return
					}
					time.Sleep(10 * time.Millisecond)
				}
			}()

			assertGateIsWhole(t, gate, want)

			result, reason, err := ConvertRefsToReftable(context.Background(), gate)
			if err != nil || (result != RefsConverted && result != RefsCurrent) {
				t.Fatalf("a new conversion: %v (%s), %v", result, reason, err)
			}
			if got := refFormat(t, gate); got != refFormatReftable {
				t.Errorf("ref format = %q, want %q", got, refFormatReftable)
			}
			assertGateIsWhole(t, gate, want)
		})
	}
}

func TestAPushAcrossTheExchangeIsRefused(t *testing.T) {
	skipWithoutConversion(t)

	for name, sweep := range map[string]string{
		"the old directory is in place": "",
		"the old directory is swept":    "1",
	} {
		t.Run(name, func(t *testing.T) {
			// The hook compares the path git reports, which has no symlinks.
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			gate := filepath.Join(root, "abc.git")
			initGateOfFormat(t, gate, refFormatFiles)
			testgit.TurnOffRepoAutoMaintenance(t, gate)
			if err := IsolateHooksPath(context.Background(), gate); err != nil {
				t.Fatal(err)
			}
			// The managed hook, with an admission that knows only this gate.
			admit := filepath.Join(root, "admit")
			writeScript(t, admit, fmt.Sprintf(`[ "$4" = '%s' ] && exit 0
echo "not the gate: $4" >&2
exit 1`, gate))
			writeScript(t, filepath.Join(gate, "hooks", "pre-receive"), strings.TrimPrefix(preReceiveHookScript(admit), "#!/bin/sh\n"))

			repo := initTestRepo(t)
			run(t, repo, "git", "push", "--quiet", gate, "HEAD:refs/heads/main")
			want := gateRefList(t, gate)

			// pre-push runs once the gate's git-receive-pack is up, and before
			// anything is sent to it.
			log := filepath.Join(root, "conversion.log")
			writeScript(t, filepath.Join(repo, ".git", "hooks", "pre-push"), fmt.Sprintf(
				"%s='%s' %s='%s' TMPDIR='%s' '%s' -test.run='^TestConvertGateInHelper$' -test.v > '%s' 2>&1",
				convertGateEnv, gate, sweepGatesEnv, sweep, t.TempDir(), os.Args[0], log))
			writeFile(t, filepath.Join(repo, "new.txt"), "new\n")
			run(t, repo, "git", "add", ".")
			run(t, repo, "git", "commit", "-m", "new")
			push := exec.Command("git", "push", gate, "HEAD:refs/heads/new")
			push.Dir = repo
			out, pushErr := push.CombinedOutput()

			converted, err := os.ReadFile(log)
			if err != nil {
				t.Fatalf("the conversion did not run: %v: %s", err, out)
			}
			if !strings.Contains(string(converted), fmt.Sprintf("done %d", RefsConverted)) {
				t.Fatalf("the gate was not converted: %s", converted)
			}
			// Refused by the gate's side, not by a client hook that failed.
			if pushErr == nil || !strings.Contains(string(out), "[remote rejected]") {
				t.Errorf("the gate did not refuse the push across the exchange: %v: %s", pushErr, out)
			}
			assertGateIsWhole(t, gate, want)
		})
	}
}

// writeScript writes an executable shell script.
func writeScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}
