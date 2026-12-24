//go:build unix

package git

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/testgit"
)

// TestRunLeavesNoMaintenanceLockAfterFetch runs product fetches through Run
// with git's auto-maintenance on and checks that none leaves
// objects/maintenance.lock behind. A fetch starts a detached
// `git maintenance run --auto` that takes the lock, forks, and has the forked
// child call setsid a fraction of a millisecond later; a runner that signals
// the fetch's process group the moment git exits can land in that window and
// kill the child with the lock held, after which git skips auto-maintenance in
// that repository for good.
//
// The race needs git's processes to compete with the test for a core, so on
// Linux the test pins itself to one CPU first. NM_GIT_LOCK_PROBE_FETCHES sets
// the fetch count (default 100) and NM_GIT_LOCK_PROBE_UNPINNED=1 skips the
// pinning.
func TestRunLeavesNoMaintenanceLockAfterFetch(t *testing.T) {
	testgit.IgnoreUserGitConfig(t)
	trace := testgit.TraceGit(t)
	for _, kv := range [][2]string{
		{"GIT_AUTHOR_NAME", "t"}, {"GIT_AUTHOR_EMAIL", "t@example.com"},
		{"GIT_COMMITTER_NAME", "t"}, {"GIT_COMMITTER_EMAIL", "t@example.com"},
	} {
		t.Setenv(kv[0], kv[1])
	}

	fetches := 100
	if v := os.Getenv("NM_GIT_LOCK_PROBE_FETCHES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			t.Fatalf("NM_GIT_LOCK_PROBE_FETCHES = %q, want a positive count", v)
		}
		fetches = n
	}

	root := t.TempDir()
	upstream := filepath.Join(root, "upstream")
	clone := filepath.Join(root, "clone")
	plain := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append(testgit.NoAutoMaintenance(), args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
	}
	commit := func(i int) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(upstream, "f"), []byte(strconv.Itoa(i)), 0o644); err != nil {
			t.Fatal(err)
		}
		plain(upstream, "commit", "-qam", strconv.Itoa(i))
	}
	plain(root, "init", "-q", "-b", "main", upstream)
	if err := os.WriteFile(filepath.Join(upstream, "f"), []byte("0"), 0o644); err != nil {
		t.Fatal(err)
	}
	plain(upstream, "add", "f")
	plain(upstream, "commit", "-qm", "0")
	plain(root, "clone", "-q", upstream, clone)

	pinToOneCPU(t)

	lock := filepath.Join(clone, ".git", "objects", "maintenance.lock")
	for i := 1; i <= fetches; i++ {
		commit(i)
		if _, err := Run(context.Background(), clone, "fetch", "origin"); err != nil {
			t.Fatalf("fetch %d: %v", i, err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for {
			if _, err := os.Lstat(lock); os.IsNotExist(err) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("fetch %d of %d left %s behind: the runner ended git's detached auto-maintenance while it held the lock", i, fetches, lock)
			}
			time.Sleep(time.Millisecond)
		}
	}

	starts, err := testgit.AutoMaintenanceStarts(trace)
	if err != nil {
		t.Fatal(err)
	}
	if len(starts) == 0 {
		t.Fatalf("%d fetches started no auto-maintenance, so nothing was checked", fetches)
	}
	detached := false
	for _, s := range starts {
		if strings.Contains(s, "--detach") {
			detached = true
			break
		}
	}
	if !detached {
		t.Skip("before 2.47 the maintenance that holds the lock never detaches, so there is no detached child to race")
	}
}
