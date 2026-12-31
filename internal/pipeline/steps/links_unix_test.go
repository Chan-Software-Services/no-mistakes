//go:build unix

package steps

import (
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/config"
)

// endsOnAPipe returns what run returns, and fails the test when run is still
// waiting on the named pipe after the time limit.
func endsOnAPipe(t *testing.T, pipe string, run func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- run() }()
	select {
	case err := <-done:
		return err
	case <-time.After(30 * time.Second):
	}
	// Opening both ends lets the waiting open and what follows it end.
	if f, err := os.OpenFile(pipe, os.O_RDWR|syscall.O_NONBLOCK, 0); err == nil {
		go func() { _, _ = io.Copy(io.Discard, f) }()
		time.Sleep(100 * time.Millisecond)
		f.Close()
		<-done
	}
	t.Fatal("still waiting on the named pipe")
	return nil
}

func TestSavePreparationUntracked_RefusesANamedPipe(t *testing.T) {
	worktree, saved := t.TempDir(), t.TempDir()
	pipe := filepath.Join(worktree, "pipe")
	if err := syscall.Mkfifo(pipe, 0o644); err != nil {
		t.Fatal(err)
	}

	err := endsOnAPipe(t, pipe, func() error {
		return savePreparationUntracked(worktree, worktree, saved, []string{"pipe"}, map[string]os.FileMode{})
	})

	if err == nil {
		t.Error("no error for a named pipe")
	}
}

func TestPreparationRestore_DoesNotWaitOnANamedPipe(t *testing.T) {
	dir, baseSHA, headSHA := setupGitRepo(t)
	pipe := filepath.Join(dir, "untracked")
	if err := os.WriteFile(pipe, []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sctx := newPreparationTestContext(t, nil, dir, baseSHA, headSHA, config.Commands{})
	snapshot, err := snapshotPreparationState(sctx.Ctx, sctx.WorkDir, sctx.GateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(pipe); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(pipe, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := endsOnAPipe(t, pipe, func() error { return snapshot.restore(sctx.Ctx) }); err == nil {
		t.Error("restore succeeded over a named pipe")
	}
}

func TestDocumentPostPass_DoesNotWaitOnANamedPipe(t *testing.T) {
	dir, baseSHA, headSHA := seedDocs(t, map[string]string{"docs/a.md": verifiedDoc("2020-01-01", "Alpha.")})
	sctx, _ := newDocumentGuardContext(t, &mockAgent{name: "test"}, dir, baseSHA, headSHA, documentModes[0].cmds, false)
	pipe := filepath.Join(dir, "docs", "a.md")
	if err := os.Remove(pipe); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(pipe, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := endsOnAPipe(t, pipe, func() error { return documentPostPass(sctx, headSHA, nil) }); err == nil {
		t.Error("no error for a changed doc that is a named pipe")
	}
}
