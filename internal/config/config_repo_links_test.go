package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A .no-mistakes.yaml in a run's worktree that leads outside it is refused, by
// an error that says nothing of what is there.
func TestLoadRepoInWorktreeRefusesAConfigOutsideTheWorktree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symbolic links")
	}
	for _, linked := range []string{"absolute link", "relative link", "link through a directory"} {
		t.Run(linked, func(t *testing.T) {
			base := t.TempDir()
			worktree := filepath.Join(base, "worktree")
			outside := filepath.Join(base, "outside")
			for _, dir := range []string{worktree, outside} {
				if err := os.Mkdir(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			kept := filepath.Join(outside, "kept")
			// A repeated key is a parse error that names the key.
			if err := os.WriteFile(kept, []byte("OUTSIDE_KEY: 1\nOUTSIDE_KEY: 2\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			at := filepath.Join(worktree, ".no-mistakes.yaml")
			to := kept
			switch linked {
			case "relative link":
				to = filepath.Join("..", "outside", "kept")
			case "link through a directory":
				if err := os.Symlink(outside, filepath.Join(worktree, "sub")); err != nil {
					t.Fatal(err)
				}
				to = filepath.Join("sub", "kept")
			}
			if err := os.Symlink(to, at); err != nil {
				t.Fatal(err)
			}

			cfg, err := LoadRepoInWorktree(worktree)
			if err == nil {
				t.Fatalf("loaded %+v, want a refusal", cfg)
			}
			if !strings.Contains(err.Error(), at) || strings.Contains(err.Error(), "OUTSIDE_KEY") {
				t.Fatalf("error = %v, want the path and no content", err)
			}
		})
	}
}

func TestLoadRepoInWorktreeReadsAConfigInsideTheWorktree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symbolic links")
	}
	for _, kind := range []string{"file", "relative link", "absolute link", "linked worktree path", "missing", "dangling link"} {
		t.Run(kind, func(t *testing.T) {
			worktree := t.TempDir()
			at := filepath.Join(worktree, ".no-mistakes.yaml")
			kept := filepath.Join(worktree, "conf", "repo.yaml")
			if err := os.Mkdir(filepath.Dir(kept), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(kept, []byte("agent: claude\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			var err error
			want := "claude"
			switch kind {
			case "file", "linked worktree path":
				err = os.Rename(kept, at)
			case "relative link":
				err = os.Symlink(filepath.Join("conf", "repo.yaml"), at)
			case "absolute link":
				err = os.Symlink(kept, at)
			case "missing":
				want = ""
			case "dangling link":
				want = ""
				err = os.Symlink("nothing", at)
			}
			if err != nil {
				t.Fatal(err)
			}
			if kind == "linked worktree path" {
				link := filepath.Join(t.TempDir(), "worktree")
				if err := os.Symlink(worktree, link); err != nil {
					t.Fatal(err)
				}
				worktree = link
			}

			cfg, err := LoadRepoInWorktree(worktree)
			if err != nil {
				t.Fatal(err)
			}
			if got := string(cfg.Agent); got != want {
				t.Fatalf("agent = %q, want %q", got, want)
			}
		})
	}
}
