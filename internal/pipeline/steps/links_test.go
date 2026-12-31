package steps

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/pipeline"
)

const outsideText = "text from outside the run\n"

// linkOutside makes a directory outside the run that holds the file "log.txt",
// and puts a link to target, taken inside that directory, at link.
func linkOutside(t *testing.T, link, target string) {
	t.Helper()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "log.txt"), []byte(outsideText), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, target), link); err != nil {
		t.Skipf("needs symlinks: %v", err)
	}
}

func TestSavePreparationUntracked_TakesNothingFromOutsideTheWorktree(t *testing.T) {
	for name, tc := range map[string]struct{ link, repository, path string }{
		"a directory on the way":  {link: "d", repository: ".", path: "d/log.txt"},
		"a submodule's directory": {link: "sub", repository: "sub", path: "log.txt"},
	} {
		t.Run(name, func(t *testing.T) {
			worktree, saved := t.TempDir(), t.TempDir()
			linkOutside(t, filepath.Join(worktree, tc.link), ".")
			err := savePreparationUntracked(worktree, filepath.Join(worktree, tc.repository), saved, []string{tc.path}, map[string]os.FileMode{})
			if err == nil {
				t.Error("no error for a path that leads outside the worktree")
			}
			if data, err := os.ReadFile(filepath.Join(saved, filepath.FromSlash(tc.path))); err == nil {
				t.Errorf("the snapshot holds %q", data)
			}
		})
	}
}

func TestSavePreparationUntracked_CopiesAnUntrackedLinkAsALink(t *testing.T) {
	worktree, saved := t.TempDir(), t.TempDir()
	linkOutside(t, filepath.Join(worktree, "link"), "log.txt")
	if err := os.MkdirAll(filepath.Join(worktree, "sub", "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "sub", "d", "plain"), []byte("plain\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := savePreparationUntracked(worktree, worktree, saved, []string{"link"}, map[string]os.FileMode{}); err != nil {
		t.Fatal(err)
	}
	if err := savePreparationUntracked(worktree, filepath.Join(worktree, "sub"), saved, []string{"d/plain"}, map[string]os.FileMode{}); err != nil {
		t.Fatal(err)
	}

	want, err := os.Readlink(filepath.Join(worktree, "link"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.Readlink(filepath.Join(saved, "link")); err != nil || got != want {
		t.Errorf("saved link = %q, %v, want %q", got, err, want)
	}
	if got, err := os.ReadFile(filepath.Join(saved, "d", "plain")); err != nil || string(got) != "plain\n" {
		t.Errorf("saved file = %q, %v", got, err)
	}
}

func TestSavePreparationIndex_RefusesALinkAtTheIndex(t *testing.T) {
	gitDir := t.TempDir()
	linkOutside(t, filepath.Join(gitDir, "index"), "log.txt")
	snapshot := filepath.Join(t.TempDir(), "index")

	if _, err := savePreparationIndex(filepath.Join(gitDir, "index"), snapshot); err == nil {
		t.Error("no error for a link at the index")
	}
	if data, err := os.ReadFile(snapshot); err == nil {
		t.Errorf("the snapshot holds %q", data)
	}
}

func TestSavePreparationIndex_RefusesALinkedFolderBelowTheAdminFolder(t *testing.T) {
	adm, outside := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(outside, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "lib", "index"), []byte(outsideText), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(adm, "modules")); err != nil {
		t.Skipf("needs symlinks: %v", err)
	}
	snapshot := filepath.Join(t.TempDir(), "index")

	if _, err := savePreparationIndex(filepath.Join(adm, "modules", "lib", "index"), snapshot, adm); err == nil {
		t.Error("no error for a linked folder below the admin folder")
	}
	if data, err := os.ReadFile(snapshot); err == nil {
		t.Errorf("the snapshot holds %q", data)
	}
}

func TestReadEmbeddedArtifactText_TakesNothingFromOutsideTheEvidenceFolder(t *testing.T) {
	for name, tc := range map[string]struct{ link, target, artifact string }{
		"the file":                {link: "log.txt", target: "log.txt", artifact: "log.txt"},
		"a directory on the way":  {link: "d", target: ".", artifact: "d/log.txt"},
		"the evidence folder too": {link: "../run", target: ".", artifact: "log.txt"},
	} {
		t.Run(name, func(t *testing.T) {
			evidenceDir := filepath.Join(t.TempDir(), "run")
			link := filepath.Join(evidenceDir, filepath.FromSlash(tc.link))
			if link != evidenceDir {
				if err := os.Mkdir(evidenceDir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			linkOutside(t, link, tc.target)
			if text, _ := readEmbeddedArtifactText(evidenceDir, filepath.FromSlash(tc.artifact)); strings.Contains(text, "outside") {
				t.Errorf("read %q", text)
			}
		})
	}
}

func TestRebaseOrigHead_ReturnsOnlyAFullCommitID(t *testing.T) {
	sha := strings.Repeat("0123456789abcdef", 3)[:40]
	for name, tc := range map[string]struct{ content, want, link string }{
		"a commit id":        {content: sha + "\n", want: sha},
		"a SHA-256 id":       {content: strings.Repeat("a", 64) + "\n", want: strings.Repeat("a", 64)},
		"other text":         {content: outsideText},
		"a short id":         {content: sha[:12] + "\n"},
		"a link outside":     {content: sha + "\n", link: "file"},
		"a linked folder":    {content: sha + "\n", link: "folder"},
		"an id and then not": {content: sha + " and more\n"},
	} {
		t.Run(name, func(t *testing.T) {
			worktree := t.TempDir()
			folder := filepath.Join(worktree, "rebase-merge")
			origHead := filepath.Join(folder, "orig-head")
			// A link case writes outside the worktree and links to it, so
			// that only the link stands between the id and its reader.
			at := origHead
			if tc.link != "" {
				at = filepath.Join(t.TempDir(), "orig-head")
			}
			if tc.link != "folder" {
				if err := os.Mkdir(folder, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(at, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.link != "" {
				link, target := origHead, at
				if tc.link == "folder" {
					link, target = folder, filepath.Dir(at)
				}
				if err := os.Symlink(target, link); err != nil {
					t.Skipf("needs symlinks: %v", err)
				}
			}
			got := rebaseOrigHead(&pipeline.StepContext{WorkDir: worktree}, func(args ...string) (string, error) {
				return args[len(args)-1], nil
			})
			if got != tc.want {
				t.Errorf("rebaseOrigHead = %q, want %q", got, tc.want)
			}
		})
	}
}

// A .gitmodules that leads outside the worktree is an error that quotes none of
// it. A link to a file inside the worktree is read as before.
func TestRegisteredSubmodulePaths_TakesNothingFromOutsideTheWorktree(t *testing.T) {
	const modules = "[submodule \"lib\"]\n\tpath = deps/lib\n\turl = ../lib\n"
	list := func(t *testing.T, workDir string) ([]string, error) {
		t.Helper()
		return registeredSubmodulePaths(context.Background(), workDir, workDir)
	}
	write := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("absent", func(t *testing.T) {
		if got, err := list(t, t.TempDir()); err != nil || len(got) != 0 {
			t.Fatalf("paths = %q, %v", got, err)
		}
	})
	t.Run("file", func(t *testing.T) {
		workDir := t.TempDir()
		write(t, filepath.Join(workDir, ".gitmodules"), modules)
		if got, err := list(t, workDir); err != nil || !slices.Equal(got, []string{filepath.Join("deps", "lib")}) {
			t.Fatalf("paths = %q, %v", got, err)
		}
	})
	t.Run("link inside", func(t *testing.T) {
		workDir := t.TempDir()
		write(t, filepath.Join(workDir, "modules"), modules)
		if err := os.Symlink("modules", filepath.Join(workDir, ".gitmodules")); err != nil {
			t.Skipf("needs symlinks: %v", err)
		}
		if got, err := list(t, workDir); err != nil || !slices.Equal(got, []string{filepath.Join("deps", "lib")}) {
			t.Fatalf("paths = %q, %v", got, err)
		}
	})
	t.Run("link outside", func(t *testing.T) {
		workDir := t.TempDir()
		outside := filepath.Join(t.TempDir(), "outside")
		write(t, outside, "[submodule \"a\"]\n\tpath = ../OUTSIDE_CONTENT\n")
		if err := os.Symlink(outside, filepath.Join(workDir, ".gitmodules")); err != nil {
			t.Skipf("needs symlinks: %v", err)
		}
		got, err := list(t, workDir)
		if err == nil || !strings.Contains(err.Error(), ".gitmodules") || strings.Contains(err.Error(), "OUTSIDE_CONTENT") {
			t.Fatalf("paths = %q, error = %v, want the path and no content", got, err)
		}
	})
}
