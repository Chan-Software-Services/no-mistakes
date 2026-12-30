package steps

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
)

// gateRunFixture is a run as the daemon lays it out: a bare gate that names
// the upstream as origin, and the run's worktree linked to it.
type gateRunFixture struct {
	upstream string
	gate     string
	workDir  string
	baseSHA  string
	headSHA  string
}

func newGateRunFixture(t *testing.T) gateRunFixture {
	t.Helper()
	ctx := context.Background()
	source, baseSHA, headSHA := setupGitRepo(t)
	f := gateRunFixture{
		upstream: t.TempDir(),
		gate:     filepath.Join(t.TempDir(), "gate.git"),
		workDir:  filepath.Join(t.TempDir(), "run"),
		baseSHA:  baseSHA,
		headSHA:  headSHA,
	}
	gitCmd(t, f.upstream, "init", "--bare")
	gitCmd(t, source, "push", f.upstream, "main", "feature")
	if err := git.InitBare(ctx, f.gate); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, source, "push", f.gate, "main", "feature")
	gitCmd(t, f.gate, "remote", "add", "origin", f.upstream)
	if err := git.IsolateHooksPath(ctx, f.gate); err != nil {
		t.Fatal(err)
	}
	if err := git.WorktreeAdd(ctx, f.gate, f.workDir, headSHA); err != nil {
		t.Fatal(err)
	}
	return f
}

// recordGit puts a git that notes each call ahead of the real one, on the
// PATH of the test process and of the returned step environment. The returned
// function reads the calls back.
func recordGit(t *testing.T) (env []string, calls func() []recordedGit) {
	t.Helper()
	binDir := t.TempDir()
	log := t.TempDir()
	script := "#!/bin/sh\n" +
		"f=$(mktemp '" + log + "/XXXXXX')\n" +
		"printf '%s\\0' \"$(pwd -P)\" \"$@\" > \"$f\"\n" +
		"exec '" + testGitExecutable + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	path := binDir + string(os.PathListSeparator) + os.Getenv("PATH")
	t.Setenv("PATH", path)
	return []string{"PATH=" + path}, func() []recordedGit {
		t.Helper()
		entries, err := os.ReadDir(log)
		if err != nil {
			t.Fatal(err)
		}
		var out []recordedGit
		for _, entry := range entries {
			data, err := os.ReadFile(filepath.Join(log, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			fields := strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
			out = append(out, parseRecordedGit(fields[0], fields[1:]))
		}
		return out
	}
}

// recordedGit is one git call: the repository or worktree it names, the
// subcommand and what follows it.
type recordedGit struct {
	dir  string
	sub  string
	args []string
}

func parseRecordedGit(cwd string, args []string) recordedGit {
	call := recordedGit{dir: cwd}
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == "-c":
			i++
		case strings.HasPrefix(arg, "--git-dir="):
			call.dir = strings.TrimPrefix(arg, "--git-dir=")
		case !strings.HasPrefix(arg, "-"):
			call.sub, call.args = arg, args[i+1:]
			return call
		}
	}
	return call
}

func TestRemoteGitOfStepsRunsInTheGate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the recording git is a shell script")
	}
	for _, tc := range []struct {
		name string
		// arrange changes the run before the steps and returns the remote
		// that the run publishes to.
		arrange func(t *testing.T, f gateRunFixture, sctx *pipeline.StepContext) string
	}{
		{
			name: "same repository",
			arrange: func(t *testing.T, f gateRunFixture, sctx *pipeline.StepContext) string {
				return f.upstream
			},
		},
		{
			name: "fork",
			arrange: func(t *testing.T, f gateRunFixture, sctx *pipeline.StepContext) string {
				fork := t.TempDir()
				gitCmd(t, fork, "init", "--bare")
				gitCmd(t, f.gate, "push", fork, f.headSHA+":refs/heads/feature")
				sctx.Repo.ForkURL = fork
				return fork
			},
		},
		{
			name: "rewritten history",
			arrange: func(t *testing.T, f gateRunFixture, sctx *pipeline.StepContext) string {
				// The run's base is a commit the new head does not contain,
				// which is what makes the rebase step ask the remote.
				sctx.Run.BaseSHA = gitCmd(t, f.gate, "commit-tree", "-m", "replaced", "-p", f.baseSHA, f.headSHA+"^{tree}")
				gitCmd(t, f.gate, "push", "--force", f.upstream, sctx.Run.BaseSHA+":refs/heads/feature")
				return f.upstream
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGateRunFixture(t)
			sctx := newTestContextWithDBRecords(t, &mockAgent{name: "test"}, f.workDir, f.baseSHA, f.headSHA, config.Commands{})
			sctx.GateDir = f.gate
			sctx.Repo.UpstreamURL = f.upstream
			sctx.Run.Branch = "refs/heads/feature"
			recordReviewApproval(t, sctx, f.headSHA)
			remote := tc.arrange(t, f, sctx)

			// A project's tool names its own hooks in the shared config, which
			// the gate's pin must keep out of the push.
			hooks := t.TempDir()
			marker := filepath.Join(t.TempDir(), "pre-push-ran")
			if err := os.WriteFile(filepath.Join(hooks, "pre-push"), []byte("#!/bin/sh\necho ran > '"+marker+"'\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			gitCmd(t, f.gate, "config", "core.hooksPath", hooks)
			// A new commit gives the push something to publish.
			if err := os.WriteFile(filepath.Join(f.workDir, "new.txt"), []byte("new\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			gitCmd(t, f.workDir, "add", "new.txt")
			gitCmd(t, f.workDir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-m", "new")
			head := gitCmd(t, f.workDir, "rev-parse", "HEAD")
			sctx.Run.HeadSHA = head
			recordReviewApproval(t, sctx, head)

			env, calls := recordGit(t)
			sctx.Env = env
			if _, err := (&RebaseStep{}).Execute(sctx); err != nil {
				t.Fatalf("rebase step: %v", err)
			}
			if _, err := (&PushStep{}).Execute(sctx); err != nil {
				t.Fatalf("push step: %v", err)
			}
			published, err := publishedBranchHead(sctx)
			if err != nil || published != head {
				t.Fatalf("published head = %q, %v; want %s", published, err, head)
			}

			if got := gitCmd(t, remote, "rev-parse", "refs/heads/feature"); got != head {
				t.Fatalf("remote feature = %s, want %s", got, head)
			}
			workDir, err := filepath.EvalSymlinks(f.workDir)
			if err != nil {
				t.Fatal(err)
			}
			var remoteCalls []string
			for _, call := range calls() {
				if !slices.Contains([]string{"fetch", "push", "ls-remote"}, call.sub) {
					continue
				}
				remoteCalls = append(remoteCalls, call.sub)
				if call.dir == workDir || call.dir == f.workDir {
					t.Errorf("git %s ran in the run worktree: %v", call.sub, call.args)
				}
				if call.sub == "push" {
					refspec := call.args[len(call.args)-1]
					if source, _, _ := strings.Cut(refspec, ":"); source != head {
						t.Errorf("push refspec = %q, want the full commit id %s as its source", refspec, head)
					}
				}
			}
			for _, sub := range []string{"fetch", "push", "ls-remote"} {
				if !slices.Contains(remoteCalls, sub) {
					t.Errorf("no git %s was recorded", sub)
				}
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Errorf("the push ran the pre-push hook of the shared config: %v", err)
			}
			// Runs share the gate, so no fetch may leave one there for another to read.
			if _, err := os.Stat(filepath.Join(f.gate, "FETCH_HEAD")); !os.IsNotExist(err) {
				t.Errorf("a step's fetch wrote FETCH_HEAD into the gate: %v", err)
			}
		})
	}
}
