//go:build unix

package procreap

import (
	"context"
	"crypto/sha1"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/testgit"
)

// TestSweepRunWorktreeLeavesNoMaintenanceLock ends a gate's detached
// auto-maintenance with the run-worktree sweep and checks that the gate's
// objects/maintenance.lock goes with it: git would otherwise skip
// auto-maintenance in that gate. A commit in the run worktree starts the
// maintenance, which keeps the worktree as its cwd, and a pre-auto-gc hook
// holds it open.
//
// Git 2.55 and later hands the lock to the detached child, whose signal handler
// removes it on SIGTERM, so a sweep that sent SIGKILL first fails here. Git
// 2.47 to 2.54 releases the lock when the maintenance parent exits, which
// leaves the child nothing to leave behind.
func TestSweepRunWorktreeLeavesNoMaintenanceLock(t *testing.T) {
	requireCWDLookup(t)
	testgit.IgnoreUserGitConfig(t)
	for _, kv := range [][2]string{
		{"GIT_AUTHOR_NAME", "t"}, {"GIT_AUTHOR_EMAIL", "t@example.com"},
		{"GIT_COMMITTER_NAME", "t"}, {"GIT_COMMITTER_EMAIL", "t@example.com"},
	} {
		t.Setenv(kv[0], kv[1])
	}

	root := t.TempDir()
	gate := filepath.Join(root, "gate.git")
	seed := filepath.Join(root, "seed")
	worktreesRoot := filepath.Join(root, "worktrees")
	wt := filepath.Join(worktreesRoot, "repo", "run")
	plain := func(dir, stdin string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append(testgit.NoAutoMaintenance(), args...)...)
		cmd.Dir = dir
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(path, content string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	plain(root, "", "init", "-q", "--bare", "-b", "main", gate)
	plain(root, "", "init", "-q", "-b", "main", seed)
	write(filepath.Join(seed, "f"), "0", 0o644)
	plain(seed, "", "add", "f")
	plain(seed, "", "commit", "-qm", "0")
	plain(seed, "", "push", "-q", gate, "main")
	plain(gate, "", "worktree", "add", "-q", wt, "main")

	// gc --auto has work to do once objects/17 holds enough loose objects.
	plain(gate, "", "config", "maintenance.strategy", "gc")
	plain(gate, "", "config", "gc.auto", "1")
	for i, found := 0, 0; found < 3; i++ {
		content := strconv.Itoa(i)
		if sha1.Sum(fmt.Appendf(nil, "blob %d\x00%s", len(content), content))[0] == 0x17 {
			plain(gate, content, "hash-object", "-w", "--stdin")
			found++
		}
	}
	// The hook holds only the `git gc` child: git also asks it from the
	// maintenance parent, before that detaches, and must get an answer there.
	marker := filepath.Join(root, "gc.pid")
	write(filepath.Join(gate, "hooks", "pre-auto-gc"), `#!/bin/sh
case "$(ps -o args= -p "$PPID")" in
*" gc "*) ;;
*) exit 0 ;;
esac
echo "$PPID" >'`+marker+`.tmp' && mv '`+marker+`.tmp' '`+marker+`'
exec sleep 60
`, 0o755)

	write(filepath.Join(wt, "f"), "1", 0o644)
	if _, err := git.Run(context.Background(), wt, "commit", "-qam", "1"); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if !waitForFile(marker, 30*time.Second) {
		t.Fatal("the commit started no auto-maintenance that reached the pre-auto-gc hook")
	}
	gcPID := readPID(t, marker)
	out, err := exec.Command("ps", "-o", "ppid=", "-p", strconv.Itoa(gcPID)).Output()
	if err != nil {
		t.Fatalf("find the maintenance that runs gc %d: %v", gcPID, err)
	}
	maintenancePID, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || maintenancePID <= 1 {
		t.Fatalf("gc %d has no maintenance parent: %q", gcPID, out)
	}
	t.Cleanup(func() {
		if processAlive(maintenancePID) {
			_ = syscall.Kill(-maintenancePID, syscall.SIGKILL)
		}
	})

	lock := filepath.Join(gate, "objects", "maintenance.lock")
	var major, minor int
	version := plain(root, "", "version")
	if _, err := fmt.Sscanf(version, "git version %d.%d", &major, &minor); err != nil {
		t.Fatalf("parse %q: %v", version, err)
	}
	if major > 2 || (major == 2 && minor >= 55) {
		if _, err := os.Lstat(lock); err != nil {
			t.Fatalf("%s: the running maintenance holds no lock, so nothing is checked: %v", version, err)
		}
	}

	SweepRunWorktree(worktreesRoot, "repo", "run", wt, "test")

	for _, pid := range []int{maintenancePID, gcPID} {
		if !pidGoneWithin(pid, 5*time.Second) {
			t.Fatalf("maintenance process %d is still alive after the sweep", pid)
		}
	}
	if _, err := os.Lstat(lock); !os.IsNotExist(err) {
		t.Fatalf("the sweep left %s behind (stat error %v): git now skips auto-maintenance in this gate", lock, err)
	}
}

// readPID returns the process id written to path.
func readPID(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 {
		t.Fatalf("%s holds no process id: %q", path, data)
	}
	return pid
}
