package git

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/testgit"
)

// TestRunClearsStaleMaintenanceLock checks, with real git, that a product git
// call which can start auto-maintenance first removes an
// objects/maintenance.lock more than 12 hours old, and leaves a younger one
// alone. The repositories are configured so that a commit's auto-maintenance
// runs to completion inside the call and packs the loose objects; a pack in
// objects/pack is therefore the evidence that maintenance ran, and the
// no-lock control case proves that evidence is not vacuous.
// The common directory is not taken from a commondir file that is a link. A
// repository reached through a link resolves as before.
func TestResolveCommonDirReadsNoCommondirThroughALink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs Unix symlinks")
	}
	repo := t.TempDir()
	gitDir := filepath.Join(repo, ".git")
	if err := os.Mkdir(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	through := filepath.Join(t.TempDir(), "linked-repo")
	if err := os.Symlink(repo, through); err != nil {
		t.Fatal(err)
	}
	if got, ok := resolveCommonDir(through, ""); !ok || got != filepath.Join(through, ".git") {
		t.Fatalf("through a linked repository: %q %v", got, ok)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte(t.TempDir()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(gitDir, "commondir")); err != nil {
		t.Fatal(err)
	}
	if got, ok := resolveCommonDir(repo, ""); ok {
		t.Fatalf("took the common directory %q through a link", got)
	}
}

func TestRunClearsStaleMaintenanceLock(t *testing.T) {
	testgit.IgnoreUserGitConfig(t)
	for _, kv := range [][2]string{
		{"GIT_AUTHOR_NAME", "t"}, {"GIT_AUTHOR_EMAIL", "t@example.com"},
		{"GIT_COMMITTER_NAME", "t"}, {"GIT_COMMITTER_EMAIL", "t@example.com"},
	} {
		t.Setenv(kv[0], kv[1])
	}

	plain := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append(testgit.NoAutoMaintenance(), args...)...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}

	// newRepo builds a repository whose auto-maintenance runs in the
	// foreground, so it finishes inside the call, and packs the loose objects
	// the commits leave: the loose-objects task, which a negative
	// maintenance.loose-objects.auto makes run every time. A nonzero gc.auto
	// is needed too, or git starts no auto-maintenance at all.
	newRepo := func(dir string, bare bool) {
		t.Helper()
		if bare {
			plain(filepath.Dir(dir), "init", "-q", "--bare", "-b", "main", dir)
		} else {
			plain(filepath.Dir(dir), "init", "-q", "-b", "main", dir)
		}
		for _, kv := range [][2]string{
			{"maintenance.autoDetach", "false"},
			{"gc.auto", "1"},
			{"maintenance.loose-objects.enabled", "true"},
			{"maintenance.loose-objects.auto", "-1"},
		} {
			plain(dir, "config", kv[0], kv[1])
		}
	}
	packs := func(commonDir string) int {
		t.Helper()
		matches, err := filepath.Glob(filepath.Join(commonDir, "objects", "pack", "*.pack"))
		if err != nil {
			t.Fatal(err)
		}
		return len(matches)
	}
	age := func(lock string, d time.Duration) {
		t.Helper()
		if err := os.WriteFile(lock, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-d)
		if err := os.Chtimes(lock, when, when); err != nil {
			t.Fatal(err)
		}
	}
	write := func(dir, name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Each build returns the common git directory (where the lock lives) and
	// the git call run against the repository.
	checkout := func(t *testing.T) (string, func(context.Context) error) {
		dir := filepath.Join(t.TempDir(), "repo")
		newRepo(dir, false)
		write(dir, "a")
		plain(dir, "add", "a")
		plain(dir, "commit", "-qm", "base")
		write(dir, "b")
		plain(dir, "add", "b")
		return filepath.Join(dir, ".git"), func(ctx context.Context) error {
			_, err := Run(ctx, dir, "commit", "-qm", "second")
			return err
		}
	}
	linkedWorktree := func(t *testing.T) (string, func(context.Context) error) {
		main := filepath.Join(t.TempDir(), "main")
		newRepo(main, false)
		write(main, "a")
		plain(main, "add", "a")
		plain(main, "commit", "-qm", "base")
		wt := filepath.Join(t.TempDir(), "wt")
		plain(main, "worktree", "add", "-q", "-b", "feature", wt)
		write(wt, "b")
		plain(wt, "add", "b")
		return filepath.Join(main, ".git"), func(ctx context.Context) error {
			_, err := Run(ctx, wt, "commit", "-qm", "second")
			return err
		}
	}
	bareFetch := func(t *testing.T) (string, func(context.Context) error) {
		root := t.TempDir()
		upstream := filepath.Join(root, "upstream")
		plain(root, "init", "-q", "-b", "main", upstream)
		write(upstream, "a")
		plain(upstream, "add", "a")
		plain(upstream, "commit", "-qm", "base")
		bare := filepath.Join(root, "bare.git")
		newRepo(bare, true)
		plain(bare, "remote", "add", "origin", upstream)
		plain(bare, "fetch", "-q", "origin", "main:main")
		write(upstream, "b")
		plain(upstream, "add", "b")
		plain(upstream, "commit", "-qm", "second")
		return bare, func(ctx context.Context) error {
			// Run prepends --git-dir for a bare repository.
			_, err := Run(ctx, bare, "fetch", "origin", "main:main")
			return err
		}
	}
	hooksPathCommit := func(t *testing.T) (string, func(context.Context) error) {
		dir := filepath.Join(t.TempDir(), "repo")
		newRepo(dir, false)
		write(dir, "a")
		plain(dir, "add", "a")
		plain(dir, "commit", "-qm", "base")
		write(dir, "b")
		plain(dir, "add", "b")
		hooks := t.TempDir()
		return filepath.Join(dir, ".git"), func(ctx context.Context) error {
			_, err := Run(ctx, dir, "-c", "core.hooksPath="+hooks, "commit", "-qm", "second")
			return err
		}
	}
	// Any leading option but -c and --git-dir= means the subcommand cannot be
	// told, so nothing is swept.
	otherOption := func(t *testing.T) (string, func(context.Context) error) {
		commonDir, _ := checkout(t)
		dir := filepath.Dir(commonDir)
		return commonDir, func(ctx context.Context) error {
			_, err := Run(ctx, dir, "--no-pager", "commit", "-qm", "second")
			return err
		}
	}

	tests := []struct {
		name     string
		build    func(t *testing.T) (string, func(context.Context) error)
		lockAge  time.Duration // zero means no lock
		wantLock bool
		wantPack bool
	}{
		{name: "control without a lock packs", build: checkout, wantPack: true},
		{name: "old lock in a checkout", build: checkout, lockAge: 13 * time.Hour, wantPack: true},
		{name: "old lock in a linked worktree", build: linkedWorktree, lockAge: 13 * time.Hour, wantPack: true},
		{name: "old lock in a bare repository fetch", build: bareFetch, lockAge: 13 * time.Hour, wantPack: true},
		{name: "old lock with a leading -c option", build: hooksPathCommit, lockAge: 13 * time.Hour, wantPack: true},
		{name: "old lock stays behind another leading option", build: otherOption, lockAge: 13 * time.Hour, wantLock: true},
		{name: "young lock stays", build: checkout, lockAge: time.Minute, wantLock: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			commonDir, call := tt.build(t)
			lock := filepath.Join(commonDir, "objects", "maintenance.lock")
			if tt.lockAge > 0 {
				age(lock, tt.lockAge)
			}
			before := packs(commonDir)
			if err := call(context.Background()); err != nil {
				t.Fatal(err)
			}
			_, lockErr := os.Lstat(lock)
			if gotLock := lockErr == nil; gotLock != tt.wantLock {
				t.Errorf("lock present = %v after the call, want %v (%v)", gotLock, tt.wantLock, lockErr)
			}
			if gotPack := packs(commonDir) > before; gotPack != tt.wantPack {
				t.Errorf("pack written = %v, want %v", gotPack, tt.wantPack)
			}
		})
	}

	t.Run("old lock stays for a call that starts no maintenance", func(t *testing.T) {
		commonDir, _ := checkout(t)
		dir := filepath.Dir(commonDir)
		lock := filepath.Join(commonDir, "objects", "maintenance.lock")
		age(lock, 13*time.Hour)
		if _, err := Run(context.Background(), dir, "status"); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(lock); err != nil {
			t.Errorf("lock gone after git status: %v", err)
		}
	})

	t.Run("unresolvable repository returns git's own error", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("not a gitdir line\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := Run(context.Background(), dir, "commit", "-qm", "x")
		if err == nil || !strings.Contains(err.Error(), "git commit -qm x") {
			t.Fatalf("err = %v, want git's own commit error", err)
		}
	})
}
