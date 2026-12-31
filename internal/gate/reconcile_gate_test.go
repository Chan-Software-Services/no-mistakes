package gate

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/git"
)

// privateHeadGate returns a work repository and a gate whose feature branch
// holds its head.
func privateHeadGate(t *testing.T) (work, gateDir, privateHead string) {
	t.Helper()
	work = initReconcileRepo(t)
	writeReconcileFile(t, work, "private.txt", "private change\n")
	reconcileGit(t, work, "add", "private.txt")
	reconcileGit(t, work, "commit", "-m", "private change")
	privateHead = reconcileGit(t, work, "rev-parse", "HEAD")
	gateDir = filepath.Join(t.TempDir(), "gate.git")
	reconcileGit(t, "", "init", "--bare", gateDir)
	reconcileGit(t, gateDir, "fetch", work, privateHead+":refs/heads/feature/reconcile")
	return work, gateDir, privateHead
}

func TestPlanStaleBranchReconciliationFetchesOnlyAHeadTheGateLacks(t *testing.T) {
	for _, tc := range []struct {
		name      string
		inGate    bool
		wantFetch bool
	}{
		{name: "head in the gate", inGate: true, wantFetch: false},
		{name: "head only in the work repository", inGate: false, wantFetch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work, gateDir, _ := privateHeadGate(t)
			writeReconcileFile(t, work, "feature.txt", "change\n")
			reconcileGit(t, work, "add", "feature.txt")
			reconcileGit(t, work, "commit", "-m", "live change")
			liveHead := reconcileGit(t, work, "rev-parse", "HEAD")
			if tc.inGate {
				reconcileGit(t, gateDir, "fetch", work, liveHead)
			}

			trace := filepath.Join(t.TempDir(), "git.trace")
			t.Setenv("GIT_TRACE", trace)
			if _, err := PlanStaleBranchReconciliation(context.Background(), gateDir, work, "feature/reconcile", liveHead); err != nil {
				t.Fatal(err)
			}

			ran, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(string(ran), "built-in: git fetch"); got != tc.wantFetch {
				t.Errorf("fetched = %v, want %v\n%s", got, tc.wantFetch, ran)
			}
			reconcileGit(t, gateDir, "cat-file", "-e", liveHead+"^{commit}")
		})
	}
}

func TestReconcileAndRestoreWaitForTheGateRefLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	work, gateDir, privateHead := privateHeadGate(t)
	reconcileGit(t, work, "commit", "--amend", "-m", "private change, reworded")
	liveHead := reconcileGit(t, work, "rev-parse", "HEAD")

	var result StaleBranchReconciliation
	waitsForGateRefLock(t, gateDir, "ReconcileStaleBranch", func() error {
		var err error
		result, err = ReconcileStaleBranch(ctx, gateDir, work, "feature/reconcile", liveHead)
		return err
	})
	if !result.Reconciled || result.PreviousHead != privateHead {
		t.Fatalf("reconciliation result = %+v", result)
	}

	waitsForGateRefLock(t, gateDir, "RestoreReconciledBranch", func() error {
		return RestoreReconciledBranch(ctx, gateDir, "feature/reconcile", result)
	})
	if got := reconcileGit(t, gateDir, "rev-parse", "refs/heads/feature/reconcile"); got != privateHead {
		t.Fatalf("restored branch points at %s, want %s", got, privateHead)
	}
}

// waitsForGateRefLock runs call while the gate's ref lock is held alone, and
// requires it to wait for the release and then succeed.
func waitsForGateRefLock(t *testing.T, gateDir, name string, call func() error) {
	t.Helper()
	unlock, ok, err := git.LockGateRefs(gateDir)
	if err != nil || !ok {
		t.Fatalf("lock the gate's refs: ok=%v err=%v", ok, err)
	}
	done := make(chan error, 1)
	go func() { done <- call() }()
	select {
	case err := <-done:
		unlock()
		t.Fatalf("%s returned while the gate's refs were locked: %v", name, err)
	case <-time.After(3 * time.Second):
	}
	unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s after the release: %v", name, err)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("%s did not end after the release", name)
	}
}
