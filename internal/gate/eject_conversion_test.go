package gate

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/testgit"
)

// TestEjectDuringAConversion ejects a repository while its gate's conversion is
// in `git refs migrate`.
func TestEjectDuringAConversion(t *testing.T) {
	ctx := context.Background()
	if runtime.GOOS == "windows" || !git.ReftableSupported(ctx) {
		t.Skip("gates are not converted to reftable here")
	}
	workDir := setupTestRepo(t)
	p := paths.WithRoot(t.TempDir())
	if err := p.EnsureDirs(); err != nil {
		t.Fatalf("ensure dirs: %v", err)
	}
	d := openTestDB(t, p)
	repo, _, err := Init(ctx, d, p, workDir)
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	// An existing gate, whose refs are still files.
	bareDir := p.RepoDir(repo.ID)
	if err := os.RemoveAll(bareDir); err != nil {
		t.Fatal(err)
	}
	gitRun := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	gitRun("init", "--bare", "--ref-format=files", bareDir)
	// Git's maintenance of the gate would put the conversion off.
	testgit.TurnOffRepoAutoMaintenance(t, bareDir)
	gitRun("-C", workDir, "push", "--quiet", bareDir, "HEAD:refs/heads/main")

	// A git that holds `refs migrate` until the test releases it, or for 30s.
	realGit, err := testgit.RealGit()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	started := filepath.Join(bin, "started")
	release := filepath.Join(bin, "release")
	script := fmt.Sprintf(`#!/bin/sh
case " $* " in
*" refs migrate "*)
	: > '%s'
	n=0
	while [ ! -e '%s' ] && [ $n -lt 600 ]; do sleep 0.05; n=$((n+1)); done
	;;
esac
exec '%s' "$@"
`, started, release, realGit)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	type conversion struct {
		result git.RefConversion
		reason string
		err    error
	}
	done := make(chan conversion, 1)
	go func() {
		result, reason, err := git.ConvertRefsToReftable(ctx, bareDir)
		done <- conversion{result, reason, err}
	}()
	for !fileExists(started) {
		select {
		case c := <-done:
			if c.result == git.RefsDeferred && strings.Contains(c.reason, "exchange two directories") {
				t.Skipf("the gate is not converted here: %s", c.reason)
			}
			t.Fatalf("the conversion ended before its migration: %v (%s), %v", c.result, c.reason, c.err)
		case <-time.After(10 * time.Millisecond):
		}
	}

	_, ejectErr := Eject(ctx, d, p, workDir)
	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	ended := <-done
	if ejectErr != nil {
		t.Fatalf("eject: %v", ejectErr)
	}

	if ended.err == nil {
		t.Errorf("the conversion of an ejected gate ended with %v (%s) and no error", ended.result, ended.reason)
	}
	record, err := d.GetRepoByPath(workDir)
	if err != nil {
		t.Fatal(err)
	}
	if record != nil {
		t.Errorf("the repository's record is still there: %+v", record)
	}
	if fileExists(bareDir) {
		t.Error("the gate is still there")
	}
	if err := git.SweepRefConversions(p.ReposDir()); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	left, err := os.ReadDir(p.ReposDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range left {
		t.Errorf("left in the directory of the gates: %s", entry.Name())
	}
}
