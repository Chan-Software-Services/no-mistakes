package steps

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/git"
)

func TestPublishRunEvidence_PublishesFromTheGateAsTheRunsUser(t *testing.T) {
	f := newGateRunFixture(t)
	if _, err := os.Stat(filepath.Join(f.gate, "reftable")); err != nil {
		t.Skip("this git cannot make a reftable gate")
	}
	// The run's identity, copied the way the daemon copies it: into the run
	// worktree's own config, which the gate does not read.
	userRepo := t.TempDir()
	gitCmd(t, userRepo, "init")
	gitCmd(t, userRepo, "config", "user.name", "Run Author")
	gitCmd(t, userRepo, "config", "user.email", "run.author@example.com")
	if err := git.CopyLocalUserIdentity(context.Background(), userRepo, f.workDir); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, f.gate, "config", "url."+f.upstream+".insteadOf", evidenceTestUpstream)

	sctx := newTestContextWithDBRecords(t, &mockAgent{name: "test"}, f.workDir, f.baseSHA, f.headSHA, config.Commands{})
	sctx.GateDir = f.gate
	sctx.Repo.UpstreamURL = evidenceTestUpstream
	sctx.Repo.DefaultBranch = "main"
	sctx.Run.Branch = "feature"
	sctx.Config.Test.Evidence = config.Evidence{StoreInRepo: true, Dir: ".no-mistakes/evidence", Branch: "no-mistakes/evidence"}
	env, gitCalls := recordGit(t)
	sctx.Env = env

	// The second publication finds the branch and fetches it.
	writeRunEvidence(t, sctx, map[string]string{"first.txt": "one\n"})
	if publishRunEvidence(sctx) == nil {
		t.Fatal("expected evidence to be published")
	}
	writeRunEvidence(t, sctx, map[string]string{"second.txt": "two\n"})
	if publishRunEvidence(sctx) == nil {
		t.Fatal("expected evidence to be published again")
	}

	tip := "refs/heads/no-mistakes/evidence"
	want := "Run Author <run.author@example.com> Run Author <run.author@example.com>"
	if got := gitCmd(t, f.upstream, "log", "-1", "--format=%an <%ae> %cn <%ce>", tip); got != want {
		t.Errorf("evidence commit by %q, want %q", got, want)
	}
	wantFiles := ".no-mistakes-evidence\n.no-mistakes/evidence/feature/first.txt\n.no-mistakes/evidence/feature/second.txt"
	if got := gitCmd(t, f.upstream, "ls-tree", "-r", "--name-only", tip); got != wantFiles {
		t.Errorf("evidence branch files:\n%s\nwant:\n%s", got, wantFiles)
	}
	gate, err := filepath.EvalSymlinks(f.gate)
	if err != nil {
		t.Fatal(err)
	}
	fetched := false
	for _, call := range gitCalls() {
		if !slices.Contains([]string{"fetch", "push", "ls-remote"}, call.sub) {
			continue
		}
		fetched = fetched || call.sub == "fetch"
		if call.dir != gate && call.dir != f.gate {
			t.Errorf("git %s ran in %s, want the gate", call.sub, call.dir)
		}
	}
	if !fetched {
		t.Error("no git fetch was recorded")
	}
	if _, err := os.Stat(filepath.Join(f.gate, "FETCH_HEAD")); !os.IsNotExist(err) {
		t.Errorf("publishing wrote FETCH_HEAD into the gate: %v", err)
	}
}
