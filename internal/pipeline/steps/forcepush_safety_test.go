package steps

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// fileAtRef reports whether path exists in the tree at ref in the given repo.
func fileAtRef(t *testing.T, dir, ref, path string) bool {
	t.Helper()
	cmd := exec.Command("git", "cat-file", "-e", ref+":"+path)
	cmd.Dir = dir
	return cmd.Run() == nil
}

// Issue #281: after no-mistakes opens a PR, a reviewed commit is pushed to
// origin only (not through the gate). When main moves and the CI monitor
// auto-fixes the merge conflict, it rebases from the gate's stale local state
// and force-pushes - discarding the origin-only commit. The lease was anchored
// to a freshly-read ls-remote SHA, which never refuses.
//
// The out-of-band commit must survive under BOTH ci.revalidate_repairs
// policies, for two different reasons, so the guarantee is pinned on each:
// with revalidation the repair never leaves the worktree at all, and without
// it the shared guarded publication path refuses the force-push rather than
// discarding a commit this run never incorporated.
func TestCIStep_CommitAndPush_DoesNotClobberUnseenUpstreamCommit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name              string
		revalidateRepairs bool
		wantChanged       bool
		wantRefusal       bool
	}{
		{name: "revalidation_keeps_the_repair_local", revalidateRepairs: true, wantChanged: true},
		{name: "publication_refuses_to_discard_the_unseen_commit", revalidateRepairs: false, wantRefusal: true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			upstream := t.TempDir()
			gitCmd(t, upstream, "init", "--bare")

			dir := t.TempDir()
			gitCmd(t, dir, "init")
			gitCmd(t, dir, "config", "user.name", "test")
			gitCmd(t, dir, "config", "user.email", "test@test.com")
			gitCmd(t, dir, "checkout", "-b", "main")
			os.WriteFile(filepath.Join(dir, "init.txt"), []byte("init"), 0o644)
			gitCmd(t, dir, "add", "-A")
			gitCmd(t, dir, "commit", "-m", "initial")
			baseSHA := gitCmd(t, dir, "rev-parse", "HEAD")
			gitCmd(t, dir, "remote", "add", "origin", upstream)
			gitCmd(t, dir, "push", "origin", "main")

			gitCmd(t, dir, "checkout", "-b", "feature")
			os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature"), 0o644)
			gitCmd(t, dir, "add", "-A")
			gitCmd(t, dir, "commit", "-m", "feature")
			headSHA := gitCmd(t, dir, "rev-parse", "HEAD")
			gitCmd(t, dir, "push", "origin", "feature") // origin feature == H1, what no-mistakes last saw

			// Out-of-band: a reviewed commit is pushed to origin only, via a separate
			// clone, so the gate worktree never sees it.
			other := t.TempDir()
			gitCmd(t, other, "clone", upstream, ".")
			gitCmd(t, other, "config", "user.name", "other")
			gitCmd(t, other, "config", "user.email", "other@test.com")
			gitCmd(t, other, "checkout", "feature")
			os.WriteFile(filepath.Join(other, "approved.txt"), []byte("approved review fix"), 0o644)
			gitCmd(t, other, "add", "-A")
			gitCmd(t, other, "commit", "-m", "approved review fix")
			approvedSHA := gitCmd(t, other, "rev-parse", "HEAD")
			gitCmd(t, other, "push", "origin", "feature") // origin feature == H2 (has approved.txt)

			// The CI auto-fix agent produces a new head in the worktree that does NOT
			// contain the approved commit (simulating a rebase from stale local state).
			os.WriteFile(filepath.Join(dir, "ci-fix.txt"), []byte("ci fix"), 0o644)

			ag := &mockAgent{name: "test"}
			sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
			sctx.Repo.UpstreamURL = upstream
			sctx.Run.Branch = "refs/heads/feature"
			sctx.Run.HeadSHA = headSHA // gate's last-recorded head == H1
			sctx.Config.CI.RevalidateRepairs = tc.revalidateRepairs
			// Review approved H1, so the publication path's review-continuity
			// guard passes and the force-push lease is the check under test.
			if err := sctx.DB.UpdateRunReviewApprovedHeadSHA(sctx.Run.ID, headSHA); err != nil {
				t.Fatal(err)
			}

			step := &CIStep{}
			repair, err := step.commitAndPush(sctx)
			switch {
			case tc.wantRefusal:
				if err == nil {
					t.Fatal("expected the publication path to refuse the force-push")
				}
				if !strings.Contains(err.Error(), "refusing to force-push") {
					t.Fatalf("error = %v, want a force-push refusal", err)
				}
				if repair.HeadAdvanced {
					t.Fatal("a refused publication must not report the repair as delivered")
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				if repair.HeadAdvanced != tc.wantChanged {
					t.Fatalf("HeadAdvanced = %v, want %v", repair.HeadAdvanced, tc.wantChanged)
				}
			}

			// The approved commit must still be on origin.
			originSHA := gitCmd(t, upstream, "rev-parse", "refs/heads/feature")
			if originSHA != approvedSHA {
				t.Fatalf("origin feature SHA = %s, want %s (approved commit must be preserved)", originSHA, approvedSHA)
			}
			if !fileAtRef(t, upstream, "refs/heads/feature", "approved.txt") {
				t.Fatalf("approved.txt was discarded from origin - data loss")
			}
		})
	}
}

// Issue #305: no-mistakes rebased onto a stale view of upstream and then the
// push step force-pushed the result over an origin head that had advanced
// out-of-band, dropping the commits that landed upstream in the meantime. The
// push step must refuse to force-push over commits it never incorporated.
func TestPushStep_RefusesToClobberAdvancedUpstreamBranch(t *testing.T) {
	t.Parallel()
	upstream := t.TempDir()
	gitCmd(t, upstream, "init", "--bare")

	dir := t.TempDir()
	gitCmd(t, dir, "init")
	gitCmd(t, dir, "config", "user.name", "test")
	gitCmd(t, dir, "config", "user.email", "test@test.com")
	gitCmd(t, dir, "checkout", "-b", "main")
	os.WriteFile(filepath.Join(dir, "init.txt"), []byte("init"), 0o644)
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "initial")
	baseSHA := gitCmd(t, dir, "rev-parse", "HEAD")
	gitCmd(t, dir, "remote", "add", "origin", upstream)
	gitCmd(t, dir, "push", "origin", "main")

	gitCmd(t, dir, "checkout", "-b", "feature")
	os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature"), 0o644)
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "feature")
	gitCmd(t, dir, "push", "origin", "feature") // origin == H1, and so is the tracking ref

	// Out-of-band push advances origin/feature with work the worktree never saw.
	other := t.TempDir()
	gitCmd(t, other, "clone", upstream, ".")
	gitCmd(t, other, "config", "user.name", "other")
	gitCmd(t, other, "config", "user.email", "other@test.com")
	gitCmd(t, other, "checkout", "feature")
	os.WriteFile(filepath.Join(other, "upstream.txt"), []byte("landed upstream"), 0o644)
	gitCmd(t, other, "add", "-A")
	gitCmd(t, other, "commit", "-m", "landed upstream")
	advancedSHA := gitCmd(t, other, "rev-parse", "HEAD")
	gitCmd(t, other, "push", "origin", "feature") // origin == H2 (has upstream.txt)

	// The worktree's validated/rebased head does not contain the upstream commit.
	os.WriteFile(filepath.Join(dir, "validated.txt"), []byte("validated"), 0o644)
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "validated change")
	h3 := gitCmd(t, dir, "rev-parse", "HEAD")

	ag := &mockAgent{name: "test"}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, h3, config.Commands{})
	sctx.Repo.UpstreamURL = upstream
	sctx.Run.Branch = "refs/heads/feature"
	sctx.Run.HeadSHA = h3
	recordReviewApproval(t, sctx, h3)

	step := &PushStep{}
	_, err := step.Execute(sctx)
	if err == nil {
		t.Fatalf("expected push to refuse clobbering advanced upstream branch")
	}

	originSHA := gitCmd(t, upstream, "rev-parse", "refs/heads/feature")
	if originSHA != advancedSHA {
		t.Fatalf("origin feature SHA = %s, want %s (upstream commit must be preserved)", originSHA, advancedSHA)
	}
	if !fileAtRef(t, upstream, "refs/heads/feature", "upstream.txt") {
		t.Fatalf("upstream.txt was discarded from origin - data loss")
	}
}

// review-1 regression: a force-push run must not clobber an out-of-band commit
// on the PR branch. With no recorded publication the push step checks the
// remote branch's content, excluding only history reachable from the run base
// or from a head an earlier push into the gate submitted for the branch.
// This exercises rebase + push together, the way the daemon runs them, so it
// covers what the unit tests cannot.
func TestForcePushRun_RefusesToClobberOutOfBandBranchCommit(t *testing.T) {
	t.Parallel()
	upstream := t.TempDir()
	gitCmd(t, upstream, "init", "--bare")

	dir := t.TempDir()
	gitCmd(t, dir, "init")
	gitCmd(t, dir, "config", "user.name", "test")
	gitCmd(t, dir, "config", "user.email", "test@test.com")
	gitCmd(t, dir, "checkout", "-b", "main")
	os.WriteFile(filepath.Join(dir, "init.txt"), []byte("init"), 0o644)
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "initial")
	m0 := gitCmd(t, dir, "rev-parse", "HEAD")
	gitCmd(t, dir, "remote", "add", "origin", upstream)
	gitCmd(t, dir, "push", "origin", "main")

	// Feature branch v1 (M0 + A), pushed to origin, which sets the local
	// origin/feature tracking ref.
	gitCmd(t, dir, "checkout", "-b", "feature")
	os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("v1"), 0o644)
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "feature v1")
	h1 := gitCmd(t, dir, "rev-parse", "HEAD")
	gitCmd(t, dir, "push", "origin", "feature")

	// Out-of-band: a reviewed commit reaches origin/feature only.
	other := t.TempDir()
	gitCmd(t, other, "clone", upstream, ".")
	gitCmd(t, other, "config", "user.name", "other")
	gitCmd(t, other, "config", "user.email", "other@test.com")
	gitCmd(t, other, "checkout", "feature")
	os.WriteFile(filepath.Join(other, "approved.txt"), []byte("approved out-of-band fix"), 0o644)
	gitCmd(t, other, "add", "-A")
	gitCmd(t, other, "commit", "-m", "approved out-of-band fix")
	approvedSHA := gitCmd(t, other, "rev-parse", "HEAD")
	gitCmd(t, other, "push", "origin", "feature") // origin/feature == H1 + C

	// The user force-pushes a rewrite of feature (drops A, adds A') that does NOT
	// contain the out-of-band commit. This is a force push relative to BaseSHA=H1.
	gitCmd(t, dir, "reset", "--hard", m0)
	os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("v2 rewritten"), 0o644)
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "feature v2 (rewrite)")
	h1prime := gitCmd(t, dir, "rev-parse", "HEAD")

	ag := &mockAgent{name: "test"}
	sctx := newTestContextWithDBRecords(t, ag, dir, h1, h1prime, config.Commands{})
	sctx.Repo.UpstreamURL = upstream
	sctx.Run.Branch = "refs/heads/feature"

	// Rebase step runs first (force push detected).
	rebaseOutcome, err := (&RebaseStep{}).Execute(sctx)
	if err != nil {
		t.Fatalf("rebase step: %v", err)
	}
	if rebaseOutcome != nil && rebaseOutcome.NeedsApproval {
		t.Fatalf("unexpected approval from rebase on a clean force push: %s", rebaseOutcome.Findings)
	}
	recordReviewApproval(t, sctx, gitCmd(t, dir, "rev-parse", "HEAD"))

	// Push step must refuse: origin/feature carries a commit the rewrite dropped.
	_, err = (&PushStep{}).Execute(sctx)
	if err == nil {
		t.Fatalf("expected push to refuse clobbering the out-of-band commit on a force-push run")
	}

	originSHA := gitCmd(t, upstream, "rev-parse", "refs/heads/feature")
	if originSHA != approvedSHA {
		t.Fatalf("origin feature SHA = %s, want %s (out-of-band commit must be preserved)", originSHA, approvedSHA)
	}
	if !fileAtRef(t, upstream, "refs/heads/feature", "approved.txt") {
		t.Fatalf("approved.txt was discarded from origin on a force-push run - data loss")
	}
}

// unrecordedPublicationRepo is a bare upstream plus a worktree whose main holds
// one commit, pushed to the upstream. No run has recorded a publication.
func unrecordedPublicationRepo(t *testing.T) (upstream, dir, base string) {
	t.Helper()
	upstream = t.TempDir()
	gitCmd(t, upstream, "init", "--bare")

	dir = t.TempDir()
	gitCmd(t, dir, "init")
	gitCmd(t, dir, "config", "user.name", "test")
	gitCmd(t, dir, "config", "user.email", "test@test.com")
	gitCmd(t, dir, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "shared.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "initial")
	gitCmd(t, dir, "remote", "add", "origin", upstream)
	gitCmd(t, dir, "push", "origin", "main")
	return upstream, dir, gitCmd(t, dir, "rev-parse", "HEAD")
}

// commitFile writes and commits one file in dir and returns the new head.
func commitFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "change "+name)
	return gitCmd(t, dir, "rev-parse", "HEAD")
}

// commitUpstream commits one file on branch from a second clone and pushes it.
func commitUpstream(t *testing.T, upstream, branch, name, content string) string {
	t.Helper()
	other := t.TempDir()
	gitCmd(t, other, "clone", upstream, ".")
	gitCmd(t, other, "config", "user.name", "other")
	gitCmd(t, other, "config", "user.email", "other@test.com")
	gitCmd(t, other, "checkout", "-B", branch, "origin/main")
	head := commitFile(t, other, name, content)
	gitCmd(t, other, "push", "origin", branch)
	return head
}

// runFromGate moves the step into a run worktree carved from a gate, where the
// daemon runs it: the gate holds dir's objects, branches and tracking refs, and
// its origin is upstream.
func runFromGate(t *testing.T, sctx *pipeline.StepContext, dir, upstream string) {
	t.Helper()
	ctx := context.Background()
	gate := filepath.Join(t.TempDir(), "gate.git")
	if err := git.InitBare(ctx, gate); err != nil {
		t.Fatal(err)
	}
	// Every submitted head stays in a gate, on a branch or not.
	objects := filepath.Join(dir, ".git", "objects") + "\n"
	if err := os.WriteFile(filepath.Join(gate, "objects", "info", "alternates"), []byte(objects), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, gate, "fetch", "--no-tags", dir, "+refs/heads/*:refs/heads/*", "+refs/remotes/origin/*:refs/remotes/origin/*")
	gitCmd(t, gate, "remote", "add", "origin", upstream)
	gitCmd(t, gate, "config", "user.name", "test")
	gitCmd(t, gate, "config", "user.email", "test@test.com")
	workDir := filepath.Join(t.TempDir(), "run")
	if err := git.WorktreeAdd(ctx, gate, workDir, sctx.Run.HeadSHA); err != nil {
		t.Fatal(err)
	}
	sctx.WorkDir, sctx.GateDir = workDir, gate
}

// A run on the base branch integrates nothing, so the head its Rebase step
// fetched there is not one its own head contains.
func TestPushStep_ChecksBaseBranchContentWithNoRecordedPublication(t *testing.T) {
	t.Parallel()
	upstream, dir, base := unrecordedPublicationRepo(t)
	submitted := commitFile(t, dir, "local.txt", "local\n")
	remoteHead := commitUpstream(t, upstream, "main", "remote.txt", "remote\n")

	sctx := newTestContextWithDBRecords(t, &mockAgent{name: "test"}, dir, base, submitted, config.Commands{})
	sctx.Repo.UpstreamURL = upstream
	sctx.Run.Branch = "refs/heads/main"
	runFromGate(t, sctx, dir, upstream)

	outcome, err := (&RebaseStep{}).Execute(sctx)
	if err != nil {
		t.Fatalf("rebase step: %v", err)
	}
	if outcome != nil && outcome.NeedsApproval {
		t.Fatalf("unexpected approval from rebase: %s", outcome.Findings)
	}
	recordReviewApproval(t, sctx, gitCmd(t, sctx.WorkDir, "rev-parse", "HEAD"))

	_, err = (&PushStep{}).Execute(sctx)
	if got := gitCmd(t, upstream, "rev-parse", "refs/heads/main"); got != remoteHead {
		t.Fatalf("upstream main = %s, want %s kept", got, remoteHead)
	}
	if err == nil || !strings.Contains(err.Error(), "refusing to force-push") {
		t.Fatalf("push error = %v, want a refusal", err)
	}
}

// The conflict gate leaves the fetched remote head unintegrated, and Push runs
// after it is approved or skipped.
func TestPushStep_ChecksRemoteContentAfterConflictGateWithNoRecordedPublication(t *testing.T) {
	t.Parallel()
	upstream, dir, base := unrecordedPublicationRepo(t)
	remoteHead := commitUpstream(t, upstream, "feature", "shared.txt", "remote\n")
	gitCmd(t, dir, "checkout", "-b", "feature")
	submitted := commitFile(t, dir, "shared.txt", "local\n")

	sctx := newTestContextWithDBRecords(t, &mockAgent{name: "test"}, dir, base, submitted, config.Commands{})
	sctx.Repo.UpstreamURL = upstream
	runFromGate(t, sctx, dir, upstream)

	outcome, err := (&RebaseStep{}).Execute(sctx)
	if err != nil {
		t.Fatalf("rebase step: %v", err)
	}
	if outcome == nil || !outcome.NeedsApproval {
		t.Fatalf("rebase outcome = %+v, want the conflict gate", outcome)
	}
	recordReviewApproval(t, sctx, gitCmd(t, sctx.WorkDir, "rev-parse", "HEAD"))

	_, err = (&PushStep{}).Execute(sctx)
	if got := gitCmd(t, upstream, "rev-parse", "refs/heads/feature"); got != remoteHead {
		t.Fatalf("upstream feature = %s, want %s kept", got, remoteHead)
	}
	if err == nil || !strings.Contains(err.Error(), "refusing to force-push") {
		t.Fatalf("push error = %v, want a refusal", err)
	}
}

// An operator's own rewrite drops commits the run's base already holds, so the
// content check lets it out with no publication recorded.
func TestPushStep_PublishesARewriteWithNoRecordedPublication(t *testing.T) {
	t.Parallel()
	for _, gateAhead := range []bool{false, true} {
		name := "remote at the previous head"
		if gateAhead {
			name = "remote behind the previous head"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			upstream, dir, main := unrecordedPublicationRepo(t)
			gitCmd(t, dir, "checkout", "-b", "feature")
			previous := commitFile(t, dir, "feature.txt", "v1\n")
			gitCmd(t, dir, "push", "origin", "feature")
			if gateAhead {
				previous = commitFile(t, dir, "later.txt", "never published\n")
			}
			gitCmd(t, dir, "reset", "--hard", main)
			rewritten := commitFile(t, dir, "feature.txt", "v2\n")

			sctx := newTestContextWithDBRecords(t, &mockAgent{name: "test"}, dir, previous, rewritten, config.Commands{})
			sctx.Repo.UpstreamURL = upstream
			runFromGate(t, sctx, dir, upstream)

			outcome, err := (&RebaseStep{}).Execute(sctx)
			if err != nil {
				t.Fatalf("rebase step: %v", err)
			}
			if outcome != nil && outcome.NeedsApproval {
				t.Fatalf("unexpected approval from rebase: %s", outcome.Findings)
			}
			recordReviewApproval(t, sctx, rewritten)

			if _, err := (&PushStep{}).Execute(sctx); err != nil {
				t.Fatalf("push step refused the operator's own rewrite: %v", err)
			}
			if got := gitCmd(t, upstream, "rev-parse", "refs/heads/feature"); got != rewritten {
				t.Fatalf("upstream feature = %s, want %s", got, rewritten)
			}
		})
	}
}

// A rewrite of a rewrite, with no publication recorded: the run base is the
// previous submission only, and the remote still holds what was submitted before
// it. Only the submitted head of an earlier run that a push into the gate started
// counts as something the operator has already had.
func TestPushStep_SecondRewriteWithNoRecordedPublication(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// unseen adds a commit no run submitted to the remote branch.
		unseen bool
		// rerun says how the head of an unmarked later run holds that commit.
		rerun string
		// unmarked leaves the earlier runs without the gate push mark.
		unmarked bool
		// gone records an earlier submission the repository no longer holds.
		gone bool
		// recorded gives the first earlier run a publication the remote has
		// since left.
		recorded  bool
		publishes bool
	}{
		{name: "remote holds an earlier submission", publishes: true},
		{name: "a publication is recorded", recorded: true},
		{name: "remote holds a commit no run submitted", unseen: true},
		{name: "rerun head holds that commit by fast-forward", unseen: true, rerun: "fast-forward"},
		{name: "rerun head holds that commit by merge", unseen: true, rerun: "merge"},
		{name: "earlier runs carry no gate push mark", unmarked: true},
		{name: "earlier submission is not in the repository", gone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			upstream, dir, main := unrecordedPublicationRepo(t)
			gitCmd(t, dir, "checkout", "-b", "feature")
			commitFile(t, dir, "a.txt", "a\n")
			first := commitFile(t, dir, "b.txt", "b\n")
			gitCmd(t, dir, "push", "origin", "feature")
			remoteHead := first
			if tc.unseen {
				other := t.TempDir()
				gitCmd(t, other, "clone", upstream, ".")
				gitCmd(t, other, "config", "user.name", "other")
				gitCmd(t, other, "config", "user.email", "other@test.com")
				gitCmd(t, other, "checkout", "feature")
				remoteHead = commitFile(t, other, "other.txt", "other\n")
				gitCmd(t, other, "push", "origin", "feature")
			}

			gitCmd(t, dir, "reset", "--soft", main)
			gitCmd(t, dir, "commit", "-m", "squash")
			second := gitCmd(t, dir, "rev-parse", "HEAD")
			if err := os.WriteFile(filepath.Join(dir, "c.txt"), []byte("c\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			gitCmd(t, dir, "add", "-A")
			gitCmd(t, dir, "commit", "--amend", "-m", "squash and c")
			third := gitCmd(t, dir, "rev-parse", "HEAD")

			rerunHead := ""
			switch tc.rerun {
			case "fast-forward":
				gitCmd(t, dir, "fetch", "origin", "feature")
				rerunHead = remoteHead
			case "merge":
				gitCmd(t, dir, "fetch", "origin", "feature")
				gitCmd(t, dir, "checkout", "-b", "rerun", second)
				gitCmd(t, dir, "merge", "--no-ff", "--no-edit", remoteHead)
				rerunHead = gitCmd(t, dir, "rev-parse", "HEAD")
				gitCmd(t, dir, "checkout", "feature")
			}

			sctx := newTestContext(t, &mockAgent{name: "test"}, dir, second, third, config.Commands{})
			repo, err := sctx.DB.InsertRepo(dir, "https://github.com/test/repo", "main")
			if err != nil {
				t.Fatal(err)
			}
			insertRun := func(head, base string, gatePush bool) *db.Run {
				run, err := sctx.DB.InsertRun(repo.ID, "refs/heads/feature", head, base)
				if err != nil {
					t.Fatal(err)
				}
				if gatePush {
					if err := sctx.DB.MarkRunGatePush(run.ID); err != nil {
						t.Fatal(err)
					}
				}
				return run
			}
			submitted := first
			if tc.gone {
				submitted = strings.Repeat("1", 40)
			}
			earliest := insertRun(submitted, main, !tc.unmarked)
			if tc.recorded {
				binding := db.PushBinding{HeadSHA: main, TargetKind: "upstream", TargetFingerprint: "fingerprint", Ref: "refs/heads/feature"}
				if err := sctx.DB.UpdateRunPushBinding(earliest.ID, binding); err != nil {
					t.Fatal(err)
				}
			}
			insertRun(second, first, !tc.unmarked)
			if rerunHead != "" {
				insertRun(rerunHead, second, false)
			}
			sctx.Repo, sctx.Run = repo, insertRun(third, second, true)
			sctx.Repo.UpstreamURL = upstream
			runFromGate(t, sctx, dir, upstream)

			outcome, err := (&RebaseStep{}).Execute(sctx)
			if err != nil {
				t.Fatalf("rebase step: %v", err)
			}
			if outcome != nil && outcome.NeedsApproval {
				t.Fatalf("unexpected approval from rebase: %s", outcome.Findings)
			}
			recordReviewApproval(t, sctx, third)

			_, err = (&PushStep{}).Execute(sctx)
			got := gitCmd(t, upstream, "rev-parse", "refs/heads/feature")
			if tc.publishes {
				if err != nil {
					t.Fatalf("push step refused a rewrite of the operator's own submissions: %v", err)
				}
				if got != third {
					t.Fatalf("upstream feature = %s, want %s", got, third)
				}
				return
			}
			if got != remoteHead {
				t.Fatalf("upstream feature = %s, want %s kept", got, remoteHead)
			}
			if err == nil || !strings.Contains(err.Error(), "refusing to force-push") {
				t.Fatalf("push error = %v, want a refusal", err)
			}
		})
	}
}

// The operator replayed the remote branch's commits onto a newer base, submitted
// that, and amended it. The head carries those commits by patch-id, though the
// run's base already holds the replayed copies. A run that skipped its Rebase
// step may not have fetched the base branch, so it does not tell the base's later
// commits apart by the tip the repository holds.
func TestPushStep_PublishesAnAmendOfReplayedRemoteCommits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// unseen is the file added by a commit no run submitted to the remote
		// branch.
		unseen string
		// reverted has the base branch add that file and revert it first.
		reverted bool
		// skipped makes the base a second branch whose tracking ref is behind,
		// and records the Rebase step skipped instead of running it.
		skipped bool
	}{
		{name: "remote holds only the replayed commits"},
		{name: "remote also holds a commit no run submitted", unseen: "other.txt"},
		{name: "that commit re-applies a change the base branch reverted", unseen: "flag.txt", reverted: true},
		{name: "the same with the Rebase step skipped", unseen: "flag.txt", reverted: true, skipped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			upstream, dir, main := unrecordedPublicationRepo(t)
			gitCmd(t, dir, "checkout", "-b", "feature")
			a := commitFile(t, dir, "a.txt", "a\n")
			b := commitFile(t, dir, "b.txt", "b\n")
			gitCmd(t, dir, "push", "origin", "feature")
			remoteHead := b
			if tc.unseen != "" {
				other := t.TempDir()
				gitCmd(t, other, "clone", upstream, ".")
				gitCmd(t, other, "config", "user.name", "other")
				gitCmd(t, other, "config", "user.email", "other@test.com")
				gitCmd(t, other, "checkout", "feature")
				remoteHead = commitFile(t, other, tc.unseen, "unseen\n")
				gitCmd(t, other, "push", "origin", "feature")
			}

			gitCmd(t, dir, "checkout", "main")
			baseBranch := "main"
			if tc.skipped {
				baseBranch = "release"
				gitCmd(t, dir, "checkout", "-b", baseBranch)
				gitCmd(t, dir, "push", "origin", baseBranch)
			}
			if tc.reverted {
				commitFile(t, dir, tc.unseen, "unseen\n")
				gitCmd(t, dir, "revert", "--no-edit", "HEAD")
			}
			newBase := commitFile(t, dir, "moved.txt", "moved\n")
			gitCmd(t, dir, "push", "origin", baseBranch)
			if tc.skipped {
				gitCmd(t, dir, "update-ref", "refs/remotes/origin/"+baseBranch, main)
			}
			gitCmd(t, dir, "checkout", "feature")
			gitCmd(t, dir, "reset", "--hard", newBase)
			gitCmd(t, dir, "cherry-pick", a, b)
			submitted := commitFile(t, dir, "c.txt", "c\n")
			if err := os.WriteFile(filepath.Join(dir, "c.txt"), []byte("amended\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			gitCmd(t, dir, "add", "-A")
			gitCmd(t, dir, "commit", "--amend", "-m", "change c.txt")
			head := gitCmd(t, dir, "rev-parse", "HEAD")

			sctx := newTestContext(t, &mockAgent{name: "test"}, dir, submitted, head, config.Commands{})
			repo, err := sctx.DB.InsertRepo(dir, "https://github.com/test/repo", "main")
			if err != nil {
				t.Fatal(err)
			}
			insertRun := func(head, base string) *db.Run {
				run, err := sctx.DB.InsertRun(repo.ID, "refs/heads/feature", head, base)
				if err != nil {
					t.Fatal(err)
				}
				if err := sctx.DB.MarkRunGatePush(run.ID); err != nil {
					t.Fatal(err)
				}
				return run
			}
			insertRun(submitted, main)
			sctx.Repo, sctx.Run = repo, insertRun(head, submitted)
			sctx.Repo.UpstreamURL = upstream
			runFromGate(t, sctx, dir, upstream)

			if tc.skipped {
				sctx.Run.PRBaseBranch = &baseBranch
				step, err := sctx.DB.InsertStepResult(sctx.Run.ID, types.StepRebase)
				if err != nil {
					t.Fatal(err)
				}
				if err := sctx.DB.CompleteStepWithStatus(step.ID, types.StepStatusSkipped, 0, 0, ""); err != nil {
					t.Fatal(err)
				}
			} else {
				outcome, err := (&RebaseStep{}).Execute(sctx)
				if err != nil {
					t.Fatalf("rebase step: %v", err)
				}
				if outcome != nil && outcome.NeedsApproval {
					t.Fatalf("unexpected approval from rebase: %s", outcome.Findings)
				}
			}
			recordReviewApproval(t, sctx, head)

			_, err = (&PushStep{}).Execute(sctx)
			got := gitCmd(t, upstream, "rev-parse", "refs/heads/feature")
			if tc.unseen == "" {
				if err != nil {
					t.Fatalf("push step refused a head that carries every remote commit: %v", err)
				}
				if got != head {
					t.Fatalf("upstream feature = %s, want %s", got, head)
				}
				return
			}
			if got != remoteHead {
				t.Fatalf("upstream feature = %s, want %s kept", got, remoteHead)
			}
			if err == nil || !strings.Contains(err.Error(), "refusing to force-push") {
				t.Fatalf("push error = %v, want a refusal", err)
			}
			// With no base tip the replayed commits are counted too.
			if !tc.skipped && !strings.Contains(err.Error(), "carries 1 commit(s)") {
				t.Fatalf("push error = %v, want a refusal for the one unseen commit", err)
			}
		})
	}
}
