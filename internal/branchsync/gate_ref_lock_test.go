package branchsync

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	gitpkg "github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// Every method that writes the gate's refs holds the gate's ref lock shared, so
// none of them writes while a conversion holds it alone.
func TestGateRefWritersWaitForTheConversion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the gate's ref lock does nothing on Windows")
	}
	writers := []struct {
		name string
		call func(context.Context, *Service) State
	}{
		{"Recover", func(ctx context.Context, s *Service) State { return s.Recover(ctx, false) }},
		{"Apply", func(ctx context.Context, s *Service) State { return s.Apply(ctx) }},
		{"BindRecoveryArchive", func(ctx context.Context, s *Service) State {
			return s.BindRecoveryArchive(ctx, "refs/heads/archive/none")
		}},
		{"AdoptPublished", func(ctx context.Context, s *Service) State { return s.AdoptPublished(ctx) }},
		{"ReplacePublished", func(ctx context.Context, s *Service) State { return s.ReplacePublished(ctx) }},
	}

	fixtures := make([]*recoverFixture, len(writers))
	unlocks := make([]func(), len(writers))
	done := make([]chan State, len(writers))
	for i := range writers {
		fixtures[i] = newRecoverFixture(t, types.RunCancelled)
		unlock, ok, err := gitpkg.LockGateRefs(fixtures[i].gate)
		if err != nil || !ok {
			t.Fatalf("lock the gate's refs: ok=%v err=%v", ok, err)
		}
		unlocks[i] = unlock
	}

	// A caller that gives up while the lock is held is refused, with nothing
	// changed.
	short, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	gaveUp := fixtures[0].service.Recover(short, false)
	if gaveUp.Recovered || gaveUp.Changed || gaveUp.Safety != "blocked_gate_refs_in_use" ||
		!strings.Contains(gaveUp.Error, "in use by another no-mistakes process") {
		t.Fatalf("recover while the gate's refs stayed locked = %+v", gaveUp)
	}
	if head := mustRun(t, fixtures[0].local, "rev-parse", "HEAD"); head != fixtures[0].submitted {
		t.Fatalf("the refused recover moved the branch to %s", head)
	}

	for i, writer := range writers {
		done[i] = make(chan State, 1)
		go func() { done[i] <- writer.call(context.Background(), fixtures[i].service) }()
	}
	time.Sleep(3 * time.Second)
	for i, writer := range writers {
		select {
		case state := <-done[i]:
			t.Errorf("%s returned while the gate's refs were locked: %+v", writer.name, state)
			done[i] <- state
		default:
		}
	}
	for i, writer := range writers {
		unlocks[i]()
		select {
		case state := <-done[i]:
			if state.Safety == "blocked_gate_refs_in_use" {
				t.Errorf("%s after the release = %+v", writer.name, state)
			}
			if writer.name == "Recover" && !state.Recovered {
				t.Errorf("recover after the release did not return custody: %+v", state)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("%s did not end after the release", writer.name)
		}
	}

	// A lock that cannot be taken at all is not reported as another process
	// holding it.
	broken := newRecoverFixture(t, types.RunCancelled)
	lock := filepath.Join(broken.gate, "no-mistakes-refs.lock")
	if err := os.RemoveAll(lock); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(lock, 0o755); err != nil {
		t.Fatal(err)
	}
	refused := broken.service.Recover(context.Background(), false)
	if refused.Recovered || refused.Changed || refused.Safety != "blocked_gate_refs_lock_failed" ||
		!strings.Contains(refused.Error, "is a directory") {
		t.Errorf("recover over a lock that cannot be opened = %+v", refused)
	}
}
