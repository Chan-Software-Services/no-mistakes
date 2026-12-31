package git

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// gateWithOrigin is a bare gate in the format new gates get, whose origin is url.
func gateWithOrigin(t *testing.T, url string) string {
	t.Helper()
	gate := filepath.Join(t.TempDir(), "gate.git")
	if err := InitBare(context.Background(), gate); err != nil {
		t.Fatal(err)
	}
	if err := EnsureRemote(context.Background(), gate, "origin", url); err != nil {
		t.Fatal(err)
	}
	return gate
}

func forgeDir(t *testing.T, gate string) string {
	t.Helper()
	dir, err := ForgeDir(context.Background(), gate)
	if err != nil {
		t.Fatalf("ForgeDir: %v", err)
	}
	return dir
}

func remotesOf(t *testing.T, dir string) string {
	t.Helper()
	return run(t, dir, "git", "remote", "-v")
}

func TestForgeDir(t *testing.T) {
	ctx := context.Background()
	const url = "https://github.com/owner/repo.git"

	t.Run("made once, inside the gate", func(t *testing.T) {
		gate := gateWithOrigin(t, url)
		dir := forgeDir(t, gate)
		if want := filepath.Join(gate, "no-mistakes-forge"); dir != want {
			t.Fatalf("ForgeDir = %q, want %q", dir, want)
		}
		if got, want := remotesOf(t, dir), "origin\t"+url+" (fetch)\norigin\t"+url+" (push)"; got != want {
			t.Errorf("remotes = %q, want %q", got, want)
		}
		head, err := os.ReadFile(filepath.Join(dir, ".git", "HEAD"))
		if err != nil {
			t.Fatal(err)
		}
		if got := string(head); got != "ref: refs/heads/no-mistakes-forge\n" {
			t.Errorf("HEAD = %q", got)
		}
		marker := filepath.Join(dir, "marker")
		if err := os.WriteFile(marker, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if again := forgeDir(t, gate); again != dir {
			t.Fatalf("second ForgeDir = %q, want %q", again, dir)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Errorf("the second call made the repository again: %v", err)
		}
		// The gate around it stays a sound bare repository.
		for _, args := range [][]string{{"fsck"}, {"gc", "--quiet"}, {"worktree", "prune"}} {
			if _, err := Run(ctx, gate, args...); err != nil {
				t.Errorf("git %s in the gate: %v", strings.Join(args, " "), err)
			}
		}
		if !LooksLikeBareRepository(gate) {
			t.Error("the gate no longer looks like a bare repository")
		}
	})

	t.Run("takes over a changed origin", func(t *testing.T) {
		gate := gateWithOrigin(t, url)
		dir := forgeDir(t, gate)
		const changed = "git@gitlab.example:group/other.git"
		if err := EnsureRemote(ctx, gate, "origin", changed); err != nil {
			t.Fatal(err)
		}
		forgeDir(t, gate)
		if got, err := GetConfiguredRemoteURL(ctx, dir, "origin"); err != nil || got != changed {
			t.Errorf("origin = %q, %v, want %q", got, err, changed)
		}
	})

	t.Run("calls at once", func(t *testing.T) {
		gate := gateWithOrigin(t, url)
		atOnce := func(want string) {
			t.Helper()
			var wg sync.WaitGroup
			for range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					dir, err := ForgeDir(ctx, gate)
					if err != nil {
						t.Errorf("ForgeDir: %v", err)
						return
					}
					if got, err := Run(ctx, dir, "remote", "-v"); err != nil || !strings.Contains(got, want) {
						t.Errorf("remote -v = %q, %v, want %q", got, err, want)
					}
				}()
			}
			wg.Wait()
		}
		atOnce(url)
		const changed = "https://github.com/owner/renamed.git"
		if err := EnsureRemote(ctx, gate, "origin", changed); err != nil {
			t.Fatal(err)
		}
		atOnce(changed)
		left, err := filepath.Glob(filepath.Join(gate, "no-mistakes-forge*"))
		if err != nil || len(left) != 1 {
			t.Errorf("entries in the gate = %v, %v, want the one repository", left, err)
		}
		configs, err := filepath.Glob(filepath.Join(gate, "no-mistakes-forge", ".git", "config*"))
		if err != nil || len(configs) != 1 {
			t.Errorf("config files = %v, %v, want only config", configs, err)
		}
	})

	t.Run("keeps its refs as files", func(t *testing.T) {
		skipWithoutReftable(t)
		gate := gateWithOrigin(t, url)
		t.Setenv("GIT_DEFAULT_REF_FORMAT", "reftable")
		dir := forgeDir(t, gate)
		if got := run(t, dir, "git", "rev-parse", "--show-ref-format"); got != "files" {
			t.Errorf("ref format = %q, want files", got)
		}
	})

	t.Run("gate without an origin", func(t *testing.T) {
		gate := filepath.Join(t.TempDir(), "gate.git")
		if err := InitBare(ctx, gate); err != nil {
			t.Fatal(err)
		}
		if _, err := ForgeDir(ctx, gate); err == nil {
			t.Fatal("ForgeDir of a gate without an origin succeeded")
		}
		if _, err := os.Stat(filepath.Join(gate, "no-mistakes-forge")); !os.IsNotExist(err) {
			t.Errorf("a repository was left in the gate: %v", err)
		}
	})
}

// A link where the forge repository is kept is refused, and nothing behind it
// is written or removed.
func TestForgeDirRefusesALink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs Unix symlinks")
	}
	for _, linked := range []string{"no-mistakes-forge", "no-mistakes-forge/.git"} {
		t.Run(linked, func(t *testing.T) {
			gate := gateWithOrigin(t, "https://github.com/owner/repo.git")
			forge := forgeDir(t, gate)
			at := filepath.Join(gate, filepath.FromSlash(linked))
			elsewhere := filepath.Join(t.TempDir(), "elsewhere")
			if err := os.Rename(at, elsewhere); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(elsewhere, at); err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(forge, ".git", "config")
			left := filepath.Join(forge, ".git", "config-left")
			if err := os.WriteFile(left, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(config)
			if err != nil {
				t.Fatal(err)
			}
			// A changed origin is what makes ForgeDir write the config.
			if err := EnsureRemote(context.Background(), gate, "origin", "https://github.com/owner/moved.git"); err != nil {
				t.Fatal(err)
			}

			if _, err := ForgeDir(context.Background(), gate); err == nil || !strings.Contains(err.Error(), "is not a directory of its own") {
				t.Errorf("ForgeDir error = %v, want a refusal of the link", err)
			}
			if err := SweepForgeDir(gate); err == nil {
				t.Error("SweepForgeDir said nothing of the link")
			}
			if after, err := os.ReadFile(config); err != nil || string(after) != string(before) {
				t.Errorf("the config behind the link changed: %q %v", after, err)
			}
			if _, err := os.Lstat(left); err != nil {
				t.Errorf("a file behind the link was removed: %v", err)
			}
		})
	}
}
