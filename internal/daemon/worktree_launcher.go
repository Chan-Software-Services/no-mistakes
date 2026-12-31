package daemon

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/launcher"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/worktrees"
)

// runWorktreeResolver answers for git that is called with a context that has no
// run: whether dir is in a run's worktree and, if so, the launcher of the
// machine's global config. A directory it cannot decide about is an error, so
// git does not start there unwrapped, and so is one that leaves a run worktree
// path (launcher.Leaves) while a launcher is set.
func runWorktreeResolver(p *paths.Paths, d *db.DB) func(dir string) (launcher.Run, bool, error) {
	return func(dir string) (launcher.Run, bool, error) {
		// Gates are no run's, and asking about them must not read the database.
		// A gate's directory is one written below the gates that resolves there.
		gate := worktrees.Contains(p.ReposDir(), dir)
		if gate && writtenAsGate(p, dir) {
			return launcher.Run{}, false, nil
		}
		inRun, left, err := inRunWorktree(p, d, dir)
		inRun = inRun && !gate
		if err != nil || (!inRun && left == "") {
			return launcher.Run{}, false, err
		}
		cfg, err := config.LoadGlobal(p.ConfigFile())
		if err != nil {
			return launcher.Run{}, false, fmt.Errorf("load global config: %w", err)
		}
		if left != "" && cfg.CommandLauncher != "" {
			return launcher.Run{}, false, launcher.LeavesError(dir, left)
		}
		if !inRun {
			return launcher.Run{}, false, nil
		}
		return launcher.Run{Dir: dir, Path: cfg.CommandLauncher}, true, nil
	}
}

// writtenAsGate reports whether dir is written at or below the directory of
// gates, in either spelling of that directory.
func writtenAsGate(p *paths.Paths, dir string) bool {
	_, below := launcher.WrittenBelow(dir, p.ReposDir())
	_, belowResolved := launcher.WrittenBelow(dir, worktrees.Canonical(p.ReposDir()))
	return below || belowResolved
}

// inRunWorktree reports whether dir is at or below the default directory of run
// worktrees, or a placement outside it that a run records. left is the run
// worktree path that dir leaves (launcher.Leaves), else empty: the default
// directory, one run's worktree in it, or a placement.
func inRunWorktree(p *paths.Paths, d *db.DB, dir string) (inRun bool, left string, err error) {
	root := p.WorktreesDir()
	inRun = worktrees.Contains(root, dir)
	if rel, written := launcher.WrittenBelow(dir, root); written {
		if launcher.Leaves(dir, root) {
			left = root
		} else if parts := strings.Split(rel, string(filepath.Separator)); len(parts) > 1 {
			// <root>/<repo>/<run> is one run's worktree.
			if run := filepath.Join(root, parts[0], parts[1]); launcher.Leaves(dir, run) {
				left = run
			}
		}
		if inRun {
			return true, left, nil
		}
	}
	placed, err := d.RunWorktreesOutside(root)
	if err != nil {
		return false, "", fmt.Errorf("list run worktrees: %w", err)
	}
	for _, wt := range placed {
		inRun = inRun || worktrees.Contains(wt.Dir, dir)
		if left == "" && launcher.Leaves(dir, wt.Dir) {
			left = wt.Dir
		}
	}
	return inRun, left, nil
}
