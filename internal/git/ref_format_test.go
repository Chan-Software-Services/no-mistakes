package git

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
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

// A reftable repository's own config decides its format: an init that named
// none would drop extensions.refstorage and hide every ref.
func TestInitBareKeepsReftableWhateverGitVersionSays(t *testing.T) {
	skipWithoutReftable(t)

	for _, tc := range []struct{ name, versionAnswer string }{
		{name: "git version fails", versionAnswer: "exit 1"},
		{name: "git version unreadable", versionAnswer: "echo 'git version unknown'; exit 0"},
		{name: "git version old", versionAnswer: "echo 'git version 2.43.7'; exit 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			bare := filepath.Join(t.TempDir(), "gate.git")
			initGateOfFormat(t, bare, refFormatReftable)
			sha := pushMain(t, bare)

			record := filepath.Join(t.TempDir(), "init-args")
			standInGit(t, fmt.Sprintf(`[ "$1" = version ] && { %s; }
[ "$1" = init ] && echo "$@" > '%s'`, tc.versionAnswer, record))
			if err := InitBare(ctx, bare); err != nil {
				t.Fatal(err)
			}

			args, err := os.ReadFile(record)
			if err != nil {
				t.Fatalf("InitBare ran no `git init`: %v", err)
			}
			if !strings.Contains(string(args), "--ref-format=reftable") {
				t.Fatalf("`git init` = %q, want --ref-format=reftable", args)
			}
			if got := refFormat(t, bare); got != refFormatReftable {
				t.Fatalf("ref format = %q, want %s", got, refFormatReftable)
			}
			if got := run(t, bare, "git", "--git-dir=.", "rev-parse", "refs/heads/main"); got != sha {
				t.Fatalf("refs/heads/main = %s, want %s", got, sha)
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

// skipWithoutConversion skips a test of the conversion of a files gate.
func skipWithoutConversion(t *testing.T) {
	t.Helper()
	skipWithoutReftable(t)
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	for _, path := range []string{a, b} {
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := exchangeDirs(a, b); err != nil {
		t.Skipf("the file system of the temporary directory cannot exchange two directories: %v", err)
	}
}

// newFilesGate makes a directory of gates with a files gate in it that has one
// branch, main.
func newFilesGate(t *testing.T) (gate, sha string) {
	t.Helper()
	gate = filepath.Join(t.TempDir(), "abc.git")
	initGateOfFormat(t, gate, refFormatFiles)
	// Git's maintenance of the gate would put a conversion off.
	testgit.TurnOffRepoAutoMaintenance(t, gate)
	return gate, pushMain(t, gate)
}

// inGate runs git on a gate.
func inGate(t *testing.T, gate string, args ...string) string {
	t.Helper()
	return run(t, gate, "git", append([]string{"--git-dir=."}, args...)...)
}

// gateRefList is every ref of the gate and what its HEAD names.
func gateRefList(t *testing.T, gate string) string {
	t.Helper()
	return inGate(t, gate, "for-each-ref", "--format=%(refname) %(objectname) %(symref)") +
		"\nHEAD " + inGate(t, gate, "symbolic-ref", "HEAD")
}

// otherGateFiles is the content, mode and modification time of every file of
// the gate that a change of the ref format leaves as it is.
func otherGateFiles(t *testing.T, gate string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(gate, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(gate, path)
		if err != nil {
			return err
		}
		switch filepath.ToSlash(rel) {
		case "refs", "logs", "reftable":
			return filepath.SkipDir
		case "HEAD", "config", "packed-refs", gateRefLockName:
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		switch {
		case entry.Type()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			files[rel] = "link to " + target
		case entry.IsDir():
			files[rel] = info.Mode().String()
		default:
			content, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			files[rel] = fmt.Sprintf("%s %d %x", info.Mode(), info.ModTime().UnixNano(), content)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// conversionDirs names what conversions left beside the gate.
func conversionDirs(t *testing.T, gate string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(gate))
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, entry := range entries {
		if IsRefConversionDir(entry.Name()) {
			dirs = append(dirs, entry.Name())
		}
	}
	return dirs
}

func convertGate(t *testing.T, gate string, want RefConversion) (reason string) {
	t.Helper()
	got, reason, err := ConvertRefsToReftable(context.Background(), gate)
	if err != nil {
		t.Fatalf("convert the gate: %v", err)
	}
	if got != want {
		t.Fatalf("result = %v (%s), want %v", got, reason, want)
	}
	return reason
}

func TestConvertRefsKeepsTheWholeGate(t *testing.T) {
	skipWithoutConversion(t)
	ctx := context.Background()
	reposDir := t.TempDir()
	gate := filepath.Join(reposDir, "abc.git")
	initGateOfFormat(t, gate, refFormatFiles)
	inGate(t, gate, "config", "core.logAllRefUpdates", "always")
	inGate(t, gate, "remote", "add", "origin", "https://example.com/project.git")
	if err := IsolateHooksPath(ctx, gate); err != nil {
		t.Fatal(err)
	}

	repo := initTestRepo(t)
	run(t, repo, "git", "tag", "-a", "v1", "-m", "v1")
	run(t, repo, "git", "push", "--quiet", gate, "HEAD:refs/heads/main", "refs/tags/v1")
	inGate(t, gate, "repack", "-adq") // a packed object
	writeFile(t, filepath.Join(repo, "two.txt"), "two\n")
	run(t, repo, "git", "add", ".")
	run(t, repo, "git", "commit", "-m", "two")
	run(t, repo, "git", "push", "--quiet", gate, "HEAD:refs/heads/main") // a loose one
	sha := run(t, repo, "git", "rev-parse", "HEAD")

	inGate(t, gate, "update-ref", "refs/no-mistakes/archive/one", sha)
	inGate(t, gate, "symbolic-ref", "refs/heads/alias", "refs/heads/main")
	inGate(t, gate, "symbolic-ref", "HEAD", "refs/heads/main")
	hook := filepath.Join(gate, "hooks", "custom")
	writeFile(t, hook, "#!/bin/sh\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("custom", filepath.Join(gate, "hooks", "linked")); err != nil {
		t.Fatal(err)
	}
	leftover := filepath.Join(gate, "worktrees", "leftover")
	if err := os.MkdirAll(leftover, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(leftover, "HEAD"), sha+"\n")
	if err := os.Chmod(gate, 0o750); err != nil {
		t.Fatal(err)
	}

	reflog := func() string {
		return inGate(t, gate, "log", "-g", "--format=%H %gd %gn %gs", "refs/heads/main")
	}
	config := func() string {
		return inGate(t, gate, "config", "--get", "remote.origin.url") + " " +
			inGate(t, gate, "config", "--get", "extensions.worktreeConfig") + " " +
			inGate(t, gate, "config", "--get", "core.hookspath")
	}
	wantRefs, wantLog, wantConfig, wantFiles := gateRefList(t, gate), reflog(), config(), otherGateFiles(t, gate)

	convertGate(t, gate, RefsConverted)

	if got := refFormat(t, gate); got != refFormatReftable {
		t.Errorf("ref format = %q, want %q", got, refFormatReftable)
	}
	if got := gateRefList(t, gate); got != wantRefs {
		t.Errorf("refs =\n%s\nwant\n%s", got, wantRefs)
	}
	if got := reflog(); got != wantLog {
		t.Errorf("reflog =\n%s\nwant\n%s", got, wantLog)
	}
	if got := config(); got != wantConfig {
		t.Errorf("config = %q, want %q", got, wantConfig)
	}
	if got := otherGateFiles(t, gate); !maps.Equal(got, wantFiles) {
		t.Errorf("files =\n%v\nwant\n%v", got, wantFiles)
	}
	info, err := os.Stat(gate)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o750 {
		t.Errorf("mode of the gate = %o, want 750", got)
	}
	inGate(t, gate, "fsck")

	writeFile(t, filepath.Join(repo, "three.txt"), "three\n")
	run(t, repo, "git", "add", ".")
	run(t, repo, "git", "commit", "-m", "three")
	run(t, repo, "git", "push", "--quiet", gate, "HEAD:refs/heads/main")
	if err := WorktreeAdd(ctx, gate, filepath.Join(t.TempDir(), "wt"), sha); err != nil {
		t.Fatalf("add a worktree: %v", err)
	}

	// A sweep deletes the old gate, and it alone.
	if dirs := conversionDirs(t, gate); len(dirs) != 1 {
		t.Errorf("beside the gate: %v, want the old gate", dirs)
	}
	if err := SweepRefConversions(reposDir); err != nil {
		t.Fatal(err)
	}
	if dirs := conversionDirs(t, gate); len(dirs) != 0 {
		t.Errorf("beside the gate after a sweep: %v", dirs)
	}
	inGate(t, gate, "fsck")

	// A gate that borrows an object by a relative path keeps it.
	donor := filepath.Join(reposDir, "donor.git")
	initGateOfFormat(t, donor, refFormatFiles)
	borrowed := pushMain(t, donor)
	borrower := filepath.Join(reposDir, "def.git")
	initGateOfFormat(t, borrower, refFormatFiles)
	writeFile(t, filepath.Join(borrower, "objects", "info", "alternates"), "../../donor.git/objects\n")
	inGate(t, borrower, "update-ref", "refs/heads/main", borrowed)
	convertGate(t, borrower, RefsConverted)
	inGate(t, borrower, "cat-file", "-e", borrowed+"^{commit}")
}

// copyTestGate copies a gate for a test that changes it.
func copyTestGate(t *testing.T, from string) string {
	t.Helper()
	to := filepath.Join(t.TempDir(), "abc.git")
	if err := os.CopyFS(to, os.DirFS(from)); err != nil {
		t.Fatal(err)
	}
	return to
}

// atStage has the next conversions call at at each of their stages.
func atStage(t *testing.T, at func(conversionStage) error) {
	t.Helper()
	old := atConversionStage
	atConversionStage = at
	t.Cleanup(func() { atConversionStage = old })
}

// assertGateIsWhole checks that the gate has the given refs and passes git's
// check of them.
func assertGateIsWhole(t *testing.T, gate, wantRefs string) {
	t.Helper()
	if got := gateRefList(t, gate); got != wantRefs {
		t.Errorf("refs =\n%s\nwant\n%s", got, wantRefs)
	}
	if gitVersionAtLeast(gitVersion(context.Background()), 2, 47) {
		inGate(t, gate, "refs", "verify")
	}
}

func TestConvertRefsDefersAGateWithAWorktree(t *testing.T) {
	skipWithoutConversion(t)
	gate, sha := newFilesGate(t)
	worktree := filepath.Join(t.TempDir(), "wt")
	if err := WorktreeAdd(context.Background(), gate, worktree, sha); err != nil {
		t.Fatal(err)
	}

	if reason := convertGate(t, gate, RefsDeferred); reason != "a run's worktree is there" {
		t.Errorf("reason = %q", reason)
	}
	if got := refFormat(t, gate); got != refFormatFiles {
		t.Errorf("ref format = %q, want %s", got, refFormatFiles)
	}
	if got := run(t, worktree, "git", "rev-parse", "HEAD"); got != sha {
		t.Errorf("HEAD of the worktree = %s, want %s", got, sha)
	}

	// An entry that git does not list is a leftover, not a worktree.
	links, err := filepath.Glob(filepath.Join(gate, "worktrees", "*", "gitdir"))
	if err != nil || len(links) != 1 {
		t.Fatalf("gitdir files = %v, %v", links, err)
	}
	if err := os.Remove(links[0]); err != nil {
		t.Fatal(err)
	}
	convertGate(t, gate, RefsConverted)
}

func TestConvertRefsLeavesAConvertedGateAlone(t *testing.T) {
	skipWithoutReftable(t)
	gate := filepath.Join(t.TempDir(), "abc.git")
	initGateOfFormat(t, gate, refFormatReftable)
	standInGit(t, "exit 1")

	convertGate(t, gate, RefsCurrent)

	if dirs := conversionDirs(t, gate); len(dirs) != 0 {
		t.Errorf("beside the gate: %v", dirs)
	}
}

func TestConvertRefsStoppedAtEachStep(t *testing.T) {
	skipWithoutConversion(t)
	files, _ := newFilesGate(t)
	stopped := errors.New("stopped here")

	for name, at := range map[string]conversionStage{
		"before the directory of the copy": beforeCopyDir,
		"before the copy":                  beforeCopy,
		"before the migration":             beforeMigrate,
		"before the gate is checked again": beforeRecheck,
		"before the exchange":              beforeExchange,
		"after the exchange":               afterExchange,
	} {
		t.Run(name, func(t *testing.T) {
			gate := copyTestGate(t, files)
			want := gateRefList(t, gate)
			atStage(t, func(stage conversionStage) error {
				if stage == at {
					return stopped
				}
				return nil
			})

			if _, _, err := ConvertRefsToReftable(context.Background(), gate); !errors.Is(err, stopped) {
				t.Fatalf("error = %v, want the stop", err)
			}

			assertGateIsWhole(t, gate, want)
			if dirs := conversionDirs(t, gate); len(dirs) > 1 {
				t.Errorf("beside the gate: %v, want at most one directory", dirs)
			}

			atStage(t, func(conversionStage) error { return nil })
			again := RefsConverted
			if at == afterExchange {
				again = RefsCurrent
			}
			convertGate(t, gate, again)
			if err := SweepRefConversions(filepath.Dir(gate)); err != nil {
				t.Fatal(err)
			}
			assertGateIsWhole(t, gate, want)
			if got := refFormat(t, gate); got != refFormatReftable {
				t.Errorf("ref format = %q, want %q", got, refFormatReftable)
			}
			if dirs := conversionDirs(t, gate); len(dirs) != 0 {
				t.Errorf("beside the gate after a sweep: %v", dirs)
			}
		})
	}
}

// assertLeftOnFiles checks that a conversion left the gate as it was.
func assertLeftOnFiles(t *testing.T, gate, wantRefs string) {
	t.Helper()
	assertGateIsWhole(t, gate, wantRefs)
	if got := refFormat(t, gate); got != refFormatFiles {
		t.Errorf("ref format = %q, want %s", got, refFormatFiles)
	}
}

func TestConvertRefsLeavesTheGateAfterAFailure(t *testing.T) {
	skipWithoutConversion(t)
	files, _ := newFilesGate(t)
	inGate(t, files, "update-ref", "refs/heads/other", "refs/heads/main")

	for name, breakIt := range map[string]func(t *testing.T, gate string){
		"the migration fails": func(t *testing.T, _ string) {
			standInGit(t, `case "$*" in *"refs migrate"*) exit 1 ;; esac`)
		},
		"the migration drops a ref": func(t *testing.T, _ string) {
			realGit, err := testgit.RealGit()
			if err != nil {
				t.Fatal(err)
			}
			standInGit(t, fmt.Sprintf(`case "$*" in *"refs migrate"*)
'%[1]s' "$@" || exit 1
'%[1]s' "$1" update-ref -d refs/heads/other
exit 0 ;; esac`, realGit))
		},
		"the gate holds a socket": func(t *testing.T, gate string) {
			if runtime.GOOS == "windows" {
				t.Skip("no socket files")
			}
			// A socket's path has to be short, so it is bound by a relative one.
			t.Chdir(gate)
			socket, err := net.Listen("unix", "socket")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { socket.Close() })
		},
	} {
		t.Run(name, func(t *testing.T) {
			gate := copyTestGate(t, files)
			want := gateRefList(t, gate)
			breakIt(t, gate)

			result, reason, err := ConvertRefsToReftable(context.Background(), gate)
			if err == nil {
				t.Fatalf("result = %v (%s), want an error", result, reason)
			}

			assertLeftOnFiles(t, gate, want)
		})
	}
}

func TestConvertRefsDefersAGateInUse(t *testing.T) {
	skipWithoutConversion(t)
	files, _ := newFilesGate(t)

	for _, mark := range []string{"gc.pid", filepath.Join("objects", "maintenance.lock")} {
		for _, tc := range []struct {
			name string
			age  time.Duration
			want RefConversion
		}{
			{name: "fresh", want: RefsDeferred},
			{name: "13 hours old", age: 13 * time.Hour, want: RefsConverted},
		} {
			t.Run(filepath.ToSlash(mark)+" "+tc.name, func(t *testing.T) {
				gate := copyTestGate(t, files)
				path := filepath.Join(gate, mark)
				writeFile(t, path, "1 host\n")
				then := time.Now().Add(-tc.age)
				if err := os.Chtimes(path, then, then); err != nil {
					t.Fatal(err)
				}

				reason := convertGate(t, gate, tc.want)
				if tc.want == RefsDeferred && reason != "git is maintaining it" {
					t.Errorf("reason = %q", reason)
				}
			})
		}
	}

	t.Run("its ref lock is shared", func(t *testing.T) {
		gate := copyTestGate(t, files)
		unlock := shareGateRefs(t, gate)
		defer unlock()

		started := time.Now()
		if reason := convertGate(t, gate, RefsDeferred); reason != "another no-mistakes process is using its refs" {
			t.Errorf("reason = %q", reason)
		}
		if waited := time.Since(started); waited > 5*time.Second {
			t.Errorf("waited %v for the lock", waited)
		}
	})

	realGit, err := testgit.RealGit()
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]string{
		"a ref is added":            `'%[1]s' --git-dir='%[2]s' update-ref refs/heads/added refs/heads/main`,
		"an object file is added":   `echo added | '%[1]s' --git-dir='%[2]s' hash-object -w --stdin >/dev/null`,
		"the config changes":        `'%[1]s' --git-dir='%[2]s' config nm.added yes`,
		"a hook changes in content": `echo '# more' >> '%[2]s/hooks/pre-receive'`,
	} {
		t.Run(name+" during the conversion", func(t *testing.T) {
			gate := copyTestGate(t, files)
			writeFile(t, filepath.Join(gate, "hooks", "pre-receive"), "#!/bin/sh\n")
			standInGit(t, fmt.Sprintf(`case "$*" in *"refs migrate"*) `+change+` ;; esac`, realGit, gate))

			if reason := convertGate(t, gate, RefsDeferred); reason != "another process changed it during the conversion" {
				t.Errorf("reason = %q", reason)
			}
			if got := refFormat(t, gate); got != refFormatFiles {
				t.Errorf("ref format = %q, want %s", got, refFormatFiles)
			}
			if name == "a ref is added" {
				inGate(t, gate, "rev-parse", "--verify", "refs/heads/added")
			}
		})
	}
}

func TestConvertRefsDefersWithoutAnExchange(t *testing.T) {
	skipWithoutConversion(t)
	gate, _ := newFilesGate(t)
	want := gateRefList(t, gate)
	old := exchangeDirs
	exchangeDirs = func(string, string) error { return syscall.EINVAL }
	t.Cleanup(func() { exchangeDirs = old })

	if reason := convertGate(t, gate, RefsDeferred); reason != "its file system cannot exchange two directories" {
		t.Errorf("reason = %q", reason)
	}

	assertLeftOnFiles(t, gate, want)
	dirs := conversionDirs(t, gate)
	if len(dirs) != 1 {
		t.Fatalf("beside the gate: %v", dirs)
	}
	entries, err := os.ReadDir(filepath.Join(filepath.Dir(gate), dirs[0]))
	if err != nil || len(entries) != 0 {
		t.Errorf("copied before the exchange was tried: %v, %v", entries, err)
	}
}

func TestRemoveGateAtEachStepOfAConversion(t *testing.T) {
	skipWithoutConversion(t)
	files, _ := newFilesGate(t)

	assertGone := func(t *testing.T, gate string) {
		t.Helper()
		if _, err := os.Lstat(gate); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the gate is still at its path: %v", err)
		}
		if err := SweepRefConversions(filepath.Dir(gate)); err != nil {
			t.Fatal(err)
		}
		left, err := os.ReadDir(filepath.Dir(gate))
		if err != nil || len(left) != 0 {
			t.Errorf("left beside the gate after a sweep: %v, %v", left, err)
		}
	}

	for name, at := range map[string]conversionStage{
		"before the listing":               beforeListing,
		"before the directory of the copy": beforeCopyDir,
		"before the copy":                  beforeCopy,
		"before the migration":             beforeMigrate,
		"before the gate is checked again": beforeRecheck,
		"before the exchange":              beforeExchange,
		"after the exchange":               afterExchange,
	} {
		t.Run(name, func(t *testing.T) {
			gate := copyTestGate(t, files)
			removed := false
			atStage(t, func(stage conversionStage) error {
				if stage == at {
					removed = true
					if err := RemoveGate(gate); err != nil {
						t.Errorf("remove the gate: %v", err)
					}
				}
				return nil
			})

			result, _, err := ConvertRefsToReftable(context.Background(), gate)
			if !removed {
				t.Fatal("the conversion did not get that far")
			}
			if at != afterExchange && err == nil {
				t.Errorf("the conversion of a removed gate ended with result %v", result)
			}

			assertGone(t, gate)
		})
	}

	t.Run("a gate that cannot be renamed", func(t *testing.T) {
		gate := copyTestGate(t, files)
		old := renameGate
		renameGate = func(string, string) error { return syscall.EACCES }
		t.Cleanup(func() { renameGate = old })

		if err := RemoveGate(gate); err != nil {
			t.Fatal(err)
		}
		assertGone(t, gate)
	})

	t.Run("no gate", func(t *testing.T) {
		if err := RemoveGate(filepath.Join(t.TempDir(), "repos", "abc.git")); err != nil {
			t.Fatal(err)
		}
	})
}

// A sweep deletes any directory that has the name a removal moves a gate to,
// the empty one that only holds the name included.
func TestRemoveGateWhileASweepRuns(t *testing.T) {
	reposDir := t.TempDir()
	sync := syncDir
	syncDir = func(string) error { return nil }
	t.Cleanup(func() { syncDir = sync })

	stop, swept := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(swept)
		for {
			select {
			case <-stop:
				return
			default:
				// A sweep that meets a removal half done may fail.
				_ = SweepRefConversions(reposDir)
			}
		}
	}()
	defer func() {
		close(stop)
		<-swept
	}()

	for i := range 1000 {
		gate := filepath.Join(reposDir, fmt.Sprintf("%d.git", i))
		if err := os.Mkdir(gate, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := RemoveGate(gate); err != nil {
			t.Fatalf("remove gate %d: %v", i, err)
		}
		if _, err := os.Lstat(gate); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("gate %d is still at its path after its removal: %v", i, err)
		}
	}
}

func TestTheRefLockHoldsAcrossTheExchange(t *testing.T) {
	skipWithoutConversion(t)
	gate, _ := newFilesGate(t)
	unlock := lockGateRefs(t, gate)
	copyDir := filepath.Join(filepath.Dir(gate), "abc.git"+conversionDirMark+"1")
	if err := os.Mkdir(copyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := copyGate(context.Background(), gate, copyDir); err != nil {
		t.Fatal(err)
	}
	if err := exchangeDirs(gate, copyDir); err != nil {
		t.Fatal(err)
	}

	assertGateRefsHeld(t, gate)
	unlock()
	lockGateRefs(t, gate)()
}

func TestSweepRefConversionsDeletesNothingItCannotSync(t *testing.T) {
	reposDir := t.TempDir()
	leftover := filepath.Join(reposDir, "abc.git"+conversionDirMark+"1")
	if err := os.Mkdir(leftover, 0o755); err != nil {
		t.Fatal(err)
	}
	sync := syncDir
	syncDir = func(string) error { return errors.New("not on disk") }
	t.Cleanup(func() { syncDir = sync })

	if err := SweepRefConversions(reposDir); err == nil {
		t.Error("a sweep that could not sync reported no error")
	}
	if _, err := os.Stat(leftover); err != nil {
		t.Errorf("the sweep deleted what it could not sync: %v", err)
	}
}

func TestGateRefFormatPhaseIsBounded(t *testing.T) {
	skipWithoutConversion(t)

	type outcome struct {
		gate   string
		result RefConversion
		reason string
	}
	convert := func(t *testing.T, ctx context.Context, gates ...string) []outcome {
		t.Helper()
		var outcomes []outcome
		ConvertGatesToReftable(ctx, gates, func(gate string, result RefConversion, reason string, err error) {
			if err != nil {
				t.Errorf("convert %s: %v", gate, err)
			}
			outcomes = append(outcomes, outcome{filepath.Base(gate), result, reason})
		})
		return outcomes
	}
	deferred := []outcome{{"abc.git", RefsDeferred, "no time left at this start"}}

	t.Run("no time left to begin with", func(t *testing.T) {
		gate, sha := newFilesGate(t)
		other := filepath.Join(filepath.Dir(gate), "def.git")
		initGateOfFormat(t, other, refFormatFiles)
		refs := gateRefList(t, gate)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		if count, err := GateFileCount(ctx, gate); !errors.Is(err, context.Canceled) || count != 0 {
			t.Errorf("count of a gate with no time left = %d, %v, want none counted", count, err)
		}
		want := []outcome{
			{"abc.git", RefsDeferred, "no time left at this start"},
			{"def.git", RefsDeferred, "no time left at this start"},
		}
		if got := convert(t, ctx, gate, other); !slices.Equal(got, want) {
			t.Errorf("outcomes = %v, want %v (refs at %s)", got, want, sha)
		}
		assertLeftOnFiles(t, gate, refs)
		if got := refFormat(t, other); got != refFormatFiles {
			t.Errorf("ref format of the second gate = %q, want %s", got, refFormatFiles)
		}
	})

	t.Run("the gate with the fewest files goes first", func(t *testing.T) {
		repos := t.TempDir()
		large, small := filepath.Join(repos, "a.git"), filepath.Join(repos, "b.git")
		for _, gate := range []string{large, small} {
			initGateOfFormat(t, gate, refFormatFiles)
			testgit.TurnOffRepoAutoMaintenance(t, gate)
			pushMain(t, gate)
		}
		for i := range 100 {
			path := filepath.Join(large, "info", fmt.Sprintf("extra-%d", i))
			if err := os.WriteFile(path, nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}

		want := []outcome{{"b.git", RefsConverted, ""}, {"a.git", RefsConverted, ""}}
		if got := convert(t, context.Background(), large, small); !slices.Equal(got, want) {
			t.Errorf("outcomes = %v, want %v", got, want)
		}
	})

	t.Run("a git that hangs is killed", func(t *testing.T) {
		gate, _ := newFilesGate(t)
		refs := gateRefList(t, gate)
		started := filepath.Join(t.TempDir(), "started")
		standInGit(t, fmt.Sprintf(`case "$*" in *"refs migrate"*) : > '%s'; exec sleep 600 ;; esac`, started))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// The limit ends once git hangs, however long it took to get there.
		go func() {
			for ctx.Err() == nil {
				if _, err := os.Stat(started); err == nil {
					cancel()
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()

		if got := convert(t, ctx, gate); !slices.Equal(got, deferred) {
			t.Errorf("outcomes = %v, want %v", got, deferred)
		}
		if _, err := os.Stat(started); err != nil {
			t.Errorf("git never converted the copy: %v", err)
		}
		assertLeftOnFiles(t, gate, refs)
	})

	t.Run("a limit that passes before the exchange leaves the gate", func(t *testing.T) {
		gate, _ := newFilesGate(t)
		refs := gateRefList(t, gate)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		atStage(t, func(stage conversionStage) error {
			if stage == beforeExchange {
				cancel()
			}
			return nil
		})

		if got := convert(t, ctx, gate); !slices.Equal(got, deferred) {
			t.Errorf("outcomes = %v, want %v", got, deferred)
		}
		assertLeftOnFiles(t, gate, refs)
	})

	t.Run("a sync that hangs is left behind", func(t *testing.T) {
		gate, _ := newFilesGate(t)
		refs := gateRefList(t, gate)
		started, release, ended := make(chan struct{}), make(chan struct{}), make(chan struct{})
		sync := syncTree
		syncTree = func(context.Context, string) error {
			defer close(ended)
			close(started)
			<-release
			return nil
		}
		t.Cleanup(func() { syncTree = sync })
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			select {
			case <-started:
				cancel()
			case <-ctx.Done():
			}
		}()

		if got := convert(t, ctx, gate); !slices.Equal(got, deferred) {
			t.Errorf("outcomes = %v, want %v", got, deferred)
		}
		assertLeftOnFiles(t, gate, refs)
		lockGateRefs(t, gate)()

		close(release)
		<-ended
		if len(conversionDirs(t, gate)) == 0 {
			t.Fatal("the copy is gone before the sweep")
		}
		if err := SweepRefConversions(filepath.Dir(gate)); err != nil {
			t.Fatal(err)
		}
		if left := conversionDirs(t, gate); len(left) != 0 {
			t.Errorf("the sweep left %v", left)
		}
	})
}
