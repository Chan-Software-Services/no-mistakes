package daemon

import (
	"fmt"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/launcher"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/worktrees"
)

// runWorktreeResolver answers for git that is called with a context that has no
// run: whether dir is in a run's worktree and, if so, the launcher of the
// machine's global config. A directory it cannot decide about is an error, so
// git does not start there unwrapped.
func runWorktreeResolver(p *paths.Paths, d *db.DB) func(dir string) (launcher.Run, bool, error) {
	return func(dir string) (launcher.Run, bool, error) {
		// Gates are no run's, and asking about them must not read the database.
		if worktrees.Contains(p.ReposDir(), dir) {
			return launcher.Run{}, false, nil
		}
		inRun, err := inRunWorktree(p, d, dir)
		if err != nil || !inRun {
			return launcher.Run{}, false, err
		}
		cfg, err := config.LoadGlobal(p.ConfigFile())
		if err != nil {
			return launcher.Run{}, false, fmt.Errorf("load global config: %w", err)
		}
		return launcher.Run{Dir: dir, Path: cfg.CommandLauncher}, true, nil
	}
}

// inRunWorktree reports whether dir is at or below the default directory of run
// worktrees, or a placement outside it that a run records.
func inRunWorktree(p *paths.Paths, d *db.DB, dir string) (bool, error) {
	if worktrees.Contains(p.WorktreesDir(), dir) {
		return true, nil
	}
	placed, err := d.RunWorktreesOutside(p.WorktreesDir())
	if err != nil {
		return false, fmt.Errorf("list run worktrees: %w", err)
	}
	for _, wt := range placed {
		if worktrees.Contains(wt.Dir, dir) {
			return true, nil
		}
	}
	return false, nil
}
