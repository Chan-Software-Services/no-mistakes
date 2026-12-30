package git

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/testgit"
)

func TestReftableSupported(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		goos    string
		version string
		want    bool
	}{
		{"linux", "git version 2.47.3", false},
		{"linux", "git version 2.48.0", true},
		{"linux", "git version 2.48.0.rc1", true},
		{"darwin", "git version 2.50.1 (Apple Git-155)", true},
		{"linux", "git version 3.0.0", true},
		{"linux", "git version unknown", false},
		{"windows", "git version 2.56.1.windows.1", false},
	} {
		if got := reftableSupported(tc.goos, tc.version); got != tc.want {
			t.Errorf("reftableSupported(%q, %q) = %v, want %v", tc.goos, tc.version, got, tc.want)
		}
	}
}

// skipWithoutReftable skips a test of reftable gates or of the gate's ref lock
// where no-mistakes keeps every gate in the files format.
func skipWithoutReftable(t *testing.T) {
	t.Helper()
	if !ReftableSupported(context.Background()) {
		t.Skip("gates keep their refs as files on Windows and on git before 2.48")
	}
}

// refFormat is the ref storage format git reports for a repository.
func refFormat(t *testing.T, repoDir string) string {
	t.Helper()
	return run(t, repoDir, "git", "--git-dir=.", "rev-parse", "--show-ref-format")
}

// initGateOfFormat makes a gate that keeps its refs in the given format,
// whatever the defaults and the git version would pick.
func initGateOfFormat(t *testing.T, bare, format string) {
	t.Helper()
	args := []string{"init", "--quiet", "--bare"}
	// A git without the option makes files gates only.
	if format != refFormatFiles || gitVersionAtLeast(gitVersion(context.Background()), 2, 44) {
		args = append(args, "--ref-format="+format)
	}
	run(t, filepath.Dir(bare), "git", append(args, bare)...)
}

// inEachRefFormat runs test once for each format a gate keeps its refs in.
func inEachRefFormat(t *testing.T, test func(t *testing.T, format string)) {
	t.Helper()
	for _, format := range []string{refFormatFiles, refFormatReftable} {
		t.Run(format, func(t *testing.T) {
			if format == refFormatReftable {
				skipWithoutReftable(t)
			}
			test(t, format)
		})
	}
}

// pushMain pushes a new repository's only commit to the gate's main branch and
// returns it.
func pushMain(t *testing.T, bare string) string {
	t.Helper()
	repo := initTestRepo(t)
	run(t, repo, "git", "push", "--quiet", bare, "HEAD:refs/heads/main")
	return run(t, repo, "git", "rev-parse", "HEAD")
}

func TestInitBareKeepsTheRefFormat(t *testing.T) {
	skipWithoutReftable(t)

	for _, format := range []string{refFormatReftable, refFormatFiles} {
		other := refFormatFiles
		if format == refFormatFiles {
			other = refFormatReftable
		}
		for _, tc := range []struct {
			name string
			env  map[string]string
		}{
			{name: "no default"},
			{name: "GIT_DEFAULT_REF_FORMAT", env: map[string]string{"GIT_DEFAULT_REF_FORMAT": other}},
			{name: "init.defaultRefFormat", env: map[string]string{
				"GIT_CONFIG_COUNT":   "1",
				"GIT_CONFIG_KEY_0":   "init.defaultRefFormat",
				"GIT_CONFIG_VALUE_0": other,
			}},
		} {
			t.Run(format+"/"+tc.name, func(t *testing.T) {
				for key, value := range tc.env {
					t.Setenv(key, value)
				}
				ctx := context.Background()
				bare := filepath.Join(t.TempDir(), "gate.git")
				if format == refFormatReftable {
					if err := InitBare(ctx, bare); err != nil {
						t.Fatal(err)
					}
				} else {
					initGateOfFormat(t, bare, format)
				}
				sha := pushMain(t, bare)

				if err := InitBare(ctx, bare); err != nil {
					t.Fatalf("second InitBare: %v", err)
				}
				if got := refFormat(t, bare); got != format {
					t.Fatalf("ref format = %q, want %q", got, format)
				}
				if got := run(t, bare, "git", "--git-dir=.", "rev-parse", "refs/heads/main"); got != sha {
					t.Fatalf("refs/heads/main = %s, want %s", got, sha)
				}
			})
		}
	}
}

// standInGit puts a shell script named git first on PATH. body runs with the
// arguments of the call; whatever it does not end itself goes to the real git.
func standInGit(t *testing.T, body string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in git is a shell script")
	}
	realGit, err := testgit.RealGit()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\n%s\nexec '%s' \"$@\"\n", body, realGit)
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestInitBareLeavesOutTheReferenceBackend(t *testing.T) {
	skipWithoutReftable(t)
	record := filepath.Join(t.TempDir(), "init-env")
	standInGit(t, fmt.Sprintf(`[ "$1" = init ] && env > '%s'`, record))
	t.Setenv("GIT_REFERENCE_BACKEND", refFormatFiles)

	bare := filepath.Join(t.TempDir(), "gate.git")
	if err := InitBare(context.Background(), bare); err != nil {
		t.Fatal(err)
	}

	env, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("InitBare ran no `git init`: %v", err)
	}
	if strings.Contains(string(env), "GIT_REFERENCE_BACKEND=") {
		t.Fatal("`git init` still had GIT_REFERENCE_BACKEND in its environment")
	}
	if err := os.Unsetenv("GIT_REFERENCE_BACKEND"); err != nil {
		t.Fatal(err)
	}
	if got := refFormat(t, bare); got != refFormatReftable {
		t.Fatalf("ref format = %q, want %s", got, refFormatReftable)
	}
}

func TestInitBareOnAnOlderGit(t *testing.T) {
	for _, tc := range []struct {
		version    string
		wantOption string
	}{
		{version: "git version 2.47.3", wantOption: "--ref-format=files"},
		{version: "git version 2.43.7"},
		{version: "git version unknown"},
	} {
		t.Run(tc.version, func(t *testing.T) {
			record := filepath.Join(t.TempDir(), "init-args")
			standInGit(t, fmt.Sprintf(`[ "$1" = version ] && echo '%s' && exit 0
[ "$1" = init ] && echo "$@" > '%s'`, tc.version, record))

			bare := filepath.Join(t.TempDir(), "gate.git")
			if err := InitBare(context.Background(), bare); err != nil {
				t.Fatal(err)
			}

			args, err := os.ReadFile(record)
			if err != nil {
				t.Fatalf("InitBare ran no `git init`: %v", err)
			}
			if tc.wantOption == "" && strings.Contains(string(args), "--ref-format") {
				t.Fatalf("`git init` named a ref format: %s", args)
			}
			if !strings.Contains(string(args), tc.wantOption) {
				t.Fatalf("`git init` = %q, want %s", args, tc.wantOption)
			}
			config, err := os.ReadFile(filepath.Join(bare, "config"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(strings.ToLower(string(config)), "refstorage") {
				t.Fatalf("gate is not a files one:\n%s", config)
			}
		})
	}
}

// holdGateRefsEnv names the gate whose ref lock TestHoldGateRefs takes and
// keeps until it is killed.
const holdGateRefsEnv = "NM_TEST_HOLD_GATE_REFS"

func TestHoldGateRefs(t *testing.T) {
	gate := os.Getenv(holdGateRefsEnv)
	if gate == "" {
		t.Skip("run by TestGateRefLocks in a process of its own")
	}
	lockGateRefs(t, gate)
	fmt.Println("held")
	time.Sleep(time.Minute)
}

// lockGateRefs takes the gate's ref lock alone, failing the test when another
// holder has it.
func lockGateRefs(t *testing.T, gate string) (unlock func()) {
	t.Helper()
	unlock, ok, err := LockGateRefs(gate)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("the gate's ref lock is held")
	}
	return unlock
}

func shareGateRefs(t *testing.T, gate string) (unlock func()) {
	t.Helper()
	unlock, err := ShareGateRefs(context.Background(), gate)
	if err != nil {
		t.Fatal(err)
	}
	return unlock
}

func assertGateRefsHeld(t *testing.T, gate string) {
	t.Helper()
	unlock, ok, err := LockGateRefs(gate)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		unlock()
		t.Fatal("LockGateRefs took a lock that another holder has")
	}
}

func TestGateRefLocks(t *testing.T) {
	skipWithoutReftable(t)

	t.Run("two shared holders", func(t *testing.T) {
		gate := t.TempDir()
		first := shareGateRefs(t, gate)
		defer first()
		second := shareGateRefs(t, gate)
		second()
	})

	t.Run("a shared one waits for an exclusive one", func(t *testing.T) {
		gate := t.TempDir()
		unlock := lockGateRefs(t, gate)
		shared := make(chan error, 1)
		go func() {
			release, err := ShareGateRefs(context.Background(), gate)
			if err == nil {
				release()
			}
			shared <- err
		}()
		select {
		case err := <-shared:
			t.Fatalf("ShareGateRefs did not wait: %v", err)
		case <-time.After(4 * gateRefLockRetry):
		}
		unlock()
		if err := <-shared; err != nil {
			t.Fatal(err)
		}
	})

	t.Run("an exclusive one is refused beside a shared one", func(t *testing.T) {
		gate := t.TempDir()
		release := shareGateRefs(t, gate)
		assertGateRefsHeld(t, gate)
		release()
		lockGateRefs(t, gate)()
	})

	t.Run("a shared one gives up when its context ends", func(t *testing.T) {
		gate := t.TempDir()
		defer lockGateRefs(t, gate)()
		ctx, cancel := context.WithTimeout(context.Background(), 2*gateRefLockRetry)
		defer cancel()
		_, err := ShareGateRefs(ctx, gate)
		const want = "the gate's refs are in use by another no-mistakes process; try again"
		if err == nil || err.Error() != want {
			t.Fatalf("ShareGateRefs error = %v, want %q", err, want)
		}
	})

	t.Run("a holder that is killed leaves no lock", func(t *testing.T) {
		gate := t.TempDir()
		holder := exec.Command(os.Args[0], "-test.run=^TestHoldGateRefs$", "-test.v")
		holder.Env = append(os.Environ(), holdGateRefsEnv+"="+gate, "TMPDIR="+t.TempDir())
		stdout, err := holder.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := holder.Start(); err != nil {
			t.Fatal(err)
		}
		kill := func() {
			_ = holder.Process.Kill()
			_ = holder.Wait()
		}
		t.Cleanup(kill)
		lines := bufio.NewScanner(stdout)
		held := false
		for !held && lines.Scan() {
			held = lines.Text() == "held"
		}
		if !held {
			t.Fatal("the holder ended without taking the lock")
		}

		assertGateRefsHeld(t, gate)
		kill()
		lockGateRefs(t, gate)()
	})

	t.Run("a gate that does not exist needs none", func(t *testing.T) {
		gate := filepath.Join(t.TempDir(), "gate.git")
		defer shareGateRefs(t, gate)()
		defer lockGateRefs(t, gate)()
		if _, err := os.Stat(gate); !os.IsNotExist(err) {
			t.Fatalf("locking created the gate: %v", err)
		}
	})
}

func TestRepairRefFormat(t *testing.T) {
	skipWithoutReftable(t)
	ctx := context.Background()

	// What a `git init` that names no format leaves of a reftable gate, and what
	// a repair that stopped after its first step leaves of that.
	for _, tc := range []struct {
		name    string
		stopped bool
	}{
		{name: "after a plain git init over it"},
		{name: "after a repair that stopped", stopped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bare := filepath.Join(t.TempDir(), "gate.git")
			if err := InitBare(ctx, bare); err != nil {
				t.Fatal(err)
			}
			sha := pushMain(t, bare)
			run(t, bare, "git", "--git-dir=.", "update-ref", "refs/remotes/origin/main", sha)
			run(t, bare, "git", "--git-dir=.", "tag", "v1", sha)
			if err := IsolateHooksPath(ctx, bare); err != nil {
				t.Fatal(err)
			}
			refs := run(t, bare, "git", "--git-dir=.", "for-each-ref")
			head := run(t, bare, "git", "--git-dir=.", "symbolic-ref", "HEAD")

			run(t, filepath.Dir(bare), "git", "init", "--quiet", "--bare", bare)
			if tc.stopped {
				run(t, bare, "git", "config", "--file", "config", "core.repositoryformatversion", "1")
			}
			if got := refFormat(t, bare); got != refFormatFiles {
				t.Fatalf("the plain init left the format %q, so there is nothing to repair", got)
			}

			repaired, err := RepairRefFormat(ctx, bare)
			if err != nil || !repaired {
				t.Fatalf("RepairRefFormat = %v, %v, want a repair", repaired, err)
			}

			if got := refFormat(t, bare); got != refFormatReftable {
				t.Fatalf("ref format = %q, want %s", got, refFormatReftable)
			}
			if got := run(t, bare, "git", "--git-dir=.", "for-each-ref"); got != refs {
				t.Fatalf("refs = %q, want %q", got, refs)
			}
			if got := run(t, bare, "git", "--git-dir=.", "symbolic-ref", "HEAD"); got != head {
				t.Fatalf("HEAD = %q, want %q", got, head)
			}
			if got := run(t, bare, "git", "config", "--file", "config", "extensions.worktreeConfig"); got != "true" {
				t.Fatalf("extensions.worktreeConfig = %q, want true", got)
			}
			wt := filepath.Join(t.TempDir(), "wt")
			if err := WorktreeAdd(ctx, bare, wt, sha); err != nil {
				t.Fatal(err)
			}
			if got := run(t, wt, "git", "rev-parse", "HEAD"); got != sha {
				t.Fatalf("worktree HEAD = %s, want %s", got, sha)
			}
		})
	}

	for _, format := range []string{refFormatReftable, refFormatFiles} {
		t.Run("a sound "+format+" gate is left alone", func(t *testing.T) {
			bare := filepath.Join(t.TempDir(), "gate.git")
			initGateOfFormat(t, bare, format)
			config, err := os.ReadFile(filepath.Join(bare, "config"))
			if err != nil {
				t.Fatal(err)
			}
			standInGit(t, "exit 1")

			repaired, err := RepairRefFormat(ctx, bare)
			if err != nil || repaired {
				t.Fatalf("RepairRefFormat = %v, %v, want nothing done", repaired, err)
			}
			after, err := os.ReadFile(filepath.Join(bare, "config"))
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != string(config) {
				t.Fatalf("config changed:\n%s", after)
			}
		})
	}
}

func TestInitBareWaitsForTheRefLock(t *testing.T) {
	skipWithoutReftable(t)
	ctx := context.Background()
	bare := filepath.Join(t.TempDir(), "gate.git")
	initGateOfFormat(t, bare, refFormatFiles)

	unlock := lockGateRefs(t, bare)
	done := make(chan error, 1)
	go func() { done <- InitBare(ctx, bare) }()
	select {
	case err := <-done:
		unlock()
		t.Fatalf("InitBare ended while the refs were locked: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatalf("InitBare after the refs were released: %v", err)
	}

	// What InitBareWith runs is under the same hold.
	configured := false
	if err := InitBareWith(ctx, bare, func() error {
		configured = true
		assertGateRefsHeld(t, bare)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !configured {
		t.Fatal("InitBareWith did not run configure")
	}
	lockGateRefs(t, bare)()
}
