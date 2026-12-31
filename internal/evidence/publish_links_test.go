package evidence

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"testing"
)

// A link put at a listed file before it is published never carries what the
// link leads to onto the evidence branch.
func TestPublishOnce_TakesNothingThroughALinkPutAtAListedFile(t *testing.T) {
	ctx := context.Background()
	remote, work := newRepoWithRemote(t)
	gate := filepath.Join(t.TempDir(), "gate.git")
	runGit(t, work, "clone", "--bare", remote, gate)
	runGit(t, gate, "config", "user.name", "Evidence Test")
	runGit(t, gate, "config", "user.email", "evidence@example.com")
	source := writeEvidence(t, t.TempDir(), map[string]string{"log.txt": "the run's log\n"})
	files, err := collectFiles(ctx, gate, source, nil)
	if err != nil {
		t.Fatal(err)
	}
	outside := writeEvidence(t, t.TempDir(), map[string]string{"file": "text from outside the run\n"})
	if err := os.Remove(filepath.Join(source, "log.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "file"), filepath.Join(source, "log.txt")); err != nil {
		t.Skipf("needs symlinks: %v", err)
	}

	result, err := publishOnce(ctx, baseRequest(remote, gate, source), "no-mistakes-evidence", "evidence", files)
	if err != nil {
		t.Fatal(err)
	}
	got := runGit(t, remote, "show", result.CommitSHA+":"+path.Join(result.Dir, "log.txt"))
	if got != "the run's log\n" && got != "the run's log" {
		t.Errorf("published %q", got)
	}
}

// The read of one evidence file, which the listing and the published bytes
// both come from, takes nothing through a link that leads out of the folder.
func TestCollectFile_TakesNothingFromOutsideTheEvidenceFolder(t *testing.T) {
	for name, tc := range map[string]struct{ link, target, file string }{
		"the file":               {link: "log.txt", target: "log.txt", file: "log.txt"},
		"a directory on the way": {link: "d", target: ".", file: "d/log.txt"},
	} {
		t.Run(name, func(t *testing.T) {
			outside := writeEvidence(t, t.TempDir(), map[string]string{"log.txt": "text from outside the run\n"})
			source := t.TempDir()
			if err := os.Symlink(filepath.Join(outside, tc.target), filepath.Join(source, tc.link)); err != nil {
				t.Skipf("needs symlinks: %v", err)
			}
			gate := filepath.Join(t.TempDir(), "gate.git")
			runGit(t, source, "init", "--bare", gate)
			root, err := os.OpenRoot(source)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()

			file, ok, err := collectFile(context.Background(), gate, root, filepath.FromSlash(tc.file))
			if err == nil || ok {
				t.Errorf("collectFile = %+v, %v, %v, want a refusal", file, ok, err)
			}
		})
	}
}
