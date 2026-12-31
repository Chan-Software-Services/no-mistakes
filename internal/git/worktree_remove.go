package git

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/nofollow"
)

// removedWorktreeGrace is how long the leftover admin entry of a removed
// worktree (see WorktreeRemove) stays before a later removal sweeps it. The
// only process the leftover exists for is one that read the entry's gitdir
// file before it was unlinked and has not yet read its commondir, two steps
// git takes back to back, so a minute is far beyond any real gap.
const removedWorktreeGrace = time.Minute

// creatingWorktreeGrace is how long a creation that died (see WorktreeAdd)
// stays before a later removal sweeps it: an unlisted admin entry holding the
// creation lock, its age the lock file's, and a staging directory under
// newWorktreeStaging, its age its own. A creation in flight must never be
// swept and no checkout takes a day; the leftover is invisible to git, so the
// long wait costs only disk.
const creatingWorktreeGrace = 24 * time.Hour

// The files of a linked worktree's admin directory (<common dir>/worktrees/<id>)
// that this file handles by name.
const (
	worktreeAdminGitdir    = "gitdir"
	worktreeAdminCommondir = "commondir"
	worktreeAdminLocked    = "locked"
)

// removedWorktreeLockReason is the content of the lock file WorktreeRemove
// leaves in a removed worktree's admin entry. It is also how the sweep tells
// such a leftover from a worktree somebody locked.
const removedWorktreeLockReason = "removed by no-mistakes; this leftover entry is deleted by a later removal\n"

// removedWorktreeTrash is the directory, beside the repository's worktrees
// directory, that the sweep moves a leftover entry into to delete it.
const removedWorktreeTrash = "no-mistakes-removed-worktrees"

// ErrNotLinkedWorktree is what WorktreeRemove returns, wrapped, for a path that
// is not a linked worktree of the repository it was asked to remove it from.
var ErrNotLinkedWorktree = errors.New("not a linked worktree of the repository")

// WorktreeRemove removes the linked worktree at wtPath from the repository at
// repoDir: the working directory, and the worktree's registration with git.
//
// It does not run `git worktree remove`, which deletes the admin directory
// worktrees/<id> file by file while other git processes may be walking it.
// Every git command that enumerates worktrees - the connectivity check of a
// push among them - reads worktrees/<id>/gitdir, then checks that
// worktrees/<id>/commondir exists and reads it, and dies with "failed to read
// worktrees/<id>/commondir" when the file is deleted between that check and
// the read. A push arriving while a finished run's worktree was being removed
// failed that way.
//
// The removal here is ordered so no reader can hit that:
//
//  1. Write the admin lock file, then unlink the admin gitdir file. Git skips
//     an admin entry without a gitdir file, so from here on no new reader looks
//     at the entry at all.
//  2. Delete the working directory, its .git file last.
//  3. Delete the rest of the admin directory except commondir, which a reader
//     that got past step 1 in time still reads, and the lock file.
//
// The lock file is what keeps git's own hands off the leftover: an entry
// without a gitdir file is prunable, the maintenance git runs after every push
// prunes as soon as one entry is, and that prune deletes file by file again. A
// locked entry is never pruned. WorktreeAdd, the mirror of this removal,
// creates a worktree by the same rules; its comment states them.
//
// The leftover (two small files) is deleted by a later WorktreeRemove on the
// same repository once it is older than removedWorktreeGrace. The same sweep
// deletes what a WorktreeAdd that died left, once it is older than
// creatingWorktreeGrace.
//
// Unlike `git worktree remove --force`, this also removes a locked worktree
// and one that holds submodules, and the working directory of a WorktreeAdd
// that died before listing it, together with its unlisted admin entry. A
// wtPath that is not a linked worktree of repoDir is refused untouched with
// ErrNotLinkedWorktree, and so is one whose admin entry does not point back at
// it.
//
// Two limits follow from finding the admin entry through wtPath's .git file:
//
//   - A registered worktree whose working directory, or its .git file, is
//     already gone is refused with ErrNotLinkedWorktree and stays registered,
//     where `git worktree remove --force` unregistered it. Git's own prune
//     takes such an entry in time.
//   - A removal that failed part way can be retried only until a later
//     removal on the same repository sweeps the admin entry, a
//     removedWorktreeGrace later. After that the retry is refused the same
//     way and the working directory is left to the caller.
func WorktreeRemove(ctx context.Context, repoDir, wtPath string) error {
	adminDir, err := worktreeAdminDir(ctx, repoDir, wtPath)
	if err != nil {
		return err
	}
	sweepRemovedWorktreeAdmins(filepath.Dir(adminDir), adminDir, time.Now())

	if err := nofollow.ReplaceFile(filepath.Join(adminDir, worktreeAdminLocked), []byte(removedWorktreeLockReason), 0o644); err != nil {
		return fmt.Errorf("lock worktree admin directory %s: %w", adminDir, err)
	}
	if err := os.Remove(filepath.Join(adminDir, worktreeAdminGitdir)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("unlist worktree %s: %w", wtPath, err)
	}
	if err := removeWorktreeDirectory(wtPath); err != nil {
		return fmt.Errorf("remove worktree directory %s: %w", wtPath, err)
	}
	if err := removeAllExcept(adminDir, worktreeAdminCommondir, worktreeAdminLocked); err != nil {
		return fmt.Errorf("clear worktree admin directory %s: %w", adminDir, err)
	}
	return nil
}

// WorktreeHead returns the commit at HEAD of the worktree at wtPath, read in the
// repository at gateDir. No git starts in the worktree, so the answer does not
// depend on the launcher. Where wtPath is no worktree of that repository it
// returns ErrNotLinkedWorktree.
func WorktreeHead(ctx context.Context, gateDir, wtPath string) (string, error) {
	adminDir, err := worktreeAdminDir(ctx, gateDir, wtPath)
	if err != nil {
		return "", err
	}
	return Run(ctx, gateDir, "rev-parse", "--verify", "worktrees/"+filepath.Base(adminDir)+"/HEAD^{commit}")
}

// RunHead reads the head of a run's worktree without a git command in it where it
// can, and returns it with the repository to ask about it: the gate, or wtPath
// itself where wtPath is no linked worktree of the gate, which the removal
// refuses and so leaves on disk.
func RunHead(ctx context.Context, gateDir, wtPath string) (head, repoDir string, err error) {
	head, err = WorktreeHead(ctx, gateDir, wtPath)
	if !errors.Is(err, ErrNotLinkedWorktree) {
		return head, gateDir, err
	}
	head, err = HeadSHA(ctx, wtPath)
	return head, wtPath, err
}

// worktreeAdminDir returns the admin directory (<common dir>/worktrees/<id>) of
// the linked worktree at wtPath, read from the worktree's own .git file, and
// fails unless it is an entry of repoDir's worktrees directory.
func worktreeAdminDir(ctx context.Context, repoDir, wtPath string) (string, error) {
	// An error here names the gitdir the file holds only once that is known to
	// be one of the repository's admin directories.
	gitFile := filepath.Join(wtPath, ".git")
	data, err := nofollow.ReadFile(gitFile)
	if err != nil {
		return "", fmt.Errorf("%s: %w: %v", wtPath, ErrNotLinkedWorktree, err)
	}
	pointer, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:")
	if !ok {
		return "", fmt.Errorf("%s: %w: %s names no gitdir", wtPath, ErrNotLinkedWorktree, gitFile)
	}
	adminDir := strings.TrimSpace(pointer)
	if !filepath.IsAbs(adminDir) {
		adminDir = filepath.Join(wtPath, adminDir)
	}
	adminDir, err = filepath.EvalSymlinks(adminDir)
	if err != nil {
		return "", fmt.Errorf("%s: %w: resolve the gitdir %s names: %w", wtPath, ErrNotLinkedWorktree, gitFile, withoutPath(err))
	}

	commonDir, err := Run(ctx, repoDir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("resolve git directory of %s: %w", repoDir, err)
	}
	worktreesDir, err := filepath.EvalSymlinks(filepath.Join(commonDir, "worktrees"))
	if err != nil {
		return "", fmt.Errorf("%s: %w %s: %v", wtPath, ErrNotLinkedWorktree, repoDir, err)
	}
	if filepath.Dir(adminDir) != worktreesDir {
		return "", fmt.Errorf("%s: %w %s: %s names a gitdir that is not one of its admin directories", wtPath, ErrNotLinkedWorktree, repoDir, gitFile)
	}
	if err := adminEntryIsFor(adminDir, wtPath); err != nil {
		return "", fmt.Errorf("%s: %w %s: admin directory %s: %v", wtPath, ErrNotLinkedWorktree, repoDir, adminDir, err)
	}
	return adminDir, nil
}

// WorktreeAdminEntries returns the admin directories of the bare repository at
// gateDir whose gitdir file names the .git file of the worktree at wtPath. It
// takes them from the repository's side and reads nothing in the worktree.
func WorktreeAdminEntries(gateDir, wtPath string) ([]string, error) {
	worktreesDir := filepath.Join(gateDir, "worktrees")
	entries, err := os.ReadDir(worktreesDir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var adminDirs []string
	for _, entry := range entries {
		adminDir := filepath.Join(worktreesDir, entry.Name())
		data, err := nofollow.ReadFile(filepath.Join(adminDir, worktreeAdminGitdir))
		if err != nil {
			continue
		}
		if gitdirFileNames(adminDir, worktreeAdminGitdir, data, wtPath) == nil {
			adminDirs = append(adminDirs, adminDir)
		}
	}
	return adminDirs, nil
}

// withoutPath is err without the path it is about, for a path that was read from
// a file.
func withoutPath(err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	return err
}

// adminEntryIsFor checks that the admin entry adminDir is the one of the
// working directory wtPath, whose .git file named it. That file is inside the
// working directory, where a process of the run can rewrite it to name another
// worktree's entry. The entry's gitdir file must name wtPath's .git file. An
// entry without one is accepted only in two states this package leaves: with
// the removal's lock file, which an earlier WorktreeRemove of wtPath that
// failed part way left, and with the creation's lock file and a
// gitdir.pending file naming wtPath's .git file, which a WorktreeAdd of wtPath
// that died before listing the worktree left.
func adminEntryIsFor(adminDir, wtPath string) error {
	data, err := nofollow.ReadFile(filepath.Join(adminDir, worktreeAdminGitdir))
	if os.IsNotExist(err) {
		reason, err := nofollow.ReadFile(filepath.Join(adminDir, worktreeAdminLocked))
		switch {
		case err == nil && string(reason) == removedWorktreeLockReason:
			return nil
		case err == nil && string(reason) == creatingWorktreeLockReason:
			pending, err := nofollow.ReadFile(filepath.Join(adminDir, worktreeAdminGitdirPending))
			if err != nil {
				return fmt.Errorf("it is a creation that died, and its %s: %v", worktreeAdminGitdirPending, err)
			}
			return gitdirFileNames(adminDir, worktreeAdminGitdirPending, pending, wtPath)
		}
		return errors.New("it has no gitdir file and was not unlisted by an earlier removal nor left by a creation that died")
	}
	if err != nil {
		return err
	}
	return gitdirFileNames(adminDir, worktreeAdminGitdir, data, wtPath)
}

// gitdirFileNames checks that data, the content of the admin entry adminDir's
// file name (its gitdir file, or what will be it), names wtPath's .git file.
func gitdirFileNames(adminDir, name string, data []byte, wtPath string) error {
	back := strings.TrimSpace(string(data))
	if !filepath.IsAbs(back) {
		back = filepath.Join(adminDir, back)
	}
	backDir, err := filepath.EvalSymlinks(filepath.Dir(back))
	if err != nil {
		return fmt.Errorf("resolve the path in %s: %w", filepath.Join(adminDir, name), withoutPath(err))
	}
	wtDir, err := filepath.EvalSymlinks(wtPath)
	if err != nil {
		return err
	}
	if filepath.Base(back) != ".git" || backDir != wtDir {
		return fmt.Errorf("%s does not name this worktree", filepath.Join(adminDir, name))
	}
	return nil
}

// removeWorktreeDirectory deletes the working directory at wtPath, its .git
// file last: that file is what names the worktree's admin directory, so a
// removal that failed on some other entry can still be retried.
func removeWorktreeDirectory(wtPath string) error {
	if err := removeAllExcept(wtPath, ".git"); err != nil {
		return err
	}
	return os.RemoveAll(wtPath)
}

// removeAllExcept deletes every entry of dir but the named ones. A dir that
// does not exist has nothing to delete.
func removeAllExcept(dir string, keep ...string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var errs []error
entries:
	for _, entry := range entries {
		for _, name := range keep {
			if entry.Name() == name {
				continue entries
			}
		}
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// sweepRemovedWorktreeAdmins deletes, best effort, what earlier removals and
// creations that died left in the repository whose worktrees directory is
// worktreesDir: the admin entries without a gitdir file whose lock file is
// this package's and older than its grace - removedWorktreeGrace for a
// removal's leftover, creatingWorktreeGrace for a creation's - and the staging
// directories under newWorktreeStaging older than creatingWorktreeGrace. skip
// is the entry the caller is removing right now.
//
// An entry is renamed out of worktreesDir before it is deleted, so it leaves
// in one step: deleted in place it would, once its lock file is gone, be a
// prunable entry until its directory went, and one prunable entry is all it
// takes for the maintenance after a push to prune (see WorktreeRemove). The
// rename leaves one such moment: git also counts as prunable an entry it
// listed and then finds gone. A staging directory is out of git's sight and is
// deleted where it is.
func sweepRemovedWorktreeAdmins(worktreesDir, skip string, now time.Time) {
	sweepDeadWorktreeStaging(filepath.Join(filepath.Dir(worktreesDir), newWorktreeStaging), now)

	entries, err := os.ReadDir(worktreesDir)
	if err != nil {
		return
	}
	var trash *os.Root
	for _, entry := range entries {
		dir := filepath.Join(worktreesDir, entry.Name())
		if !entry.IsDir() || dir == skip {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, worktreeAdminGitdir)); !os.IsNotExist(err) {
			continue
		}
		if !sweepableAdminLock(filepath.Join(dir, worktreeAdminLocked), now) {
			continue
		}
		if trash == nil {
			if trash, err = nofollow.OpenDir(filepath.Join(filepath.Dir(worktreesDir), removedWorktreeTrash)); err != nil {
				return
			}
			defer trash.Close()
		}
		_ = trash.RemoveAll(entry.Name())
		_ = os.Rename(dir, filepath.Join(trash.Name(), entry.Name()))
	}
	if trash != nil {
		// Whatever is in the trash is already out of git's sight, an entry an
		// interrupted sweep left there included.
		left, _ := fs.ReadDir(trash.FS(), ".")
		for _, entry := range left {
			_ = trash.RemoveAll(entry.Name())
		}
	}
}

// sweepableAdminLock reports whether lock, the lock file of an admin entry
// without a gitdir file, is this package's and older than the grace its reason
// gets.
func sweepableAdminLock(lock string, now time.Time) bool {
	info, err := os.Lstat(lock)
	if err != nil {
		return false
	}
	reason, err := nofollow.ReadFile(lock)
	if err != nil {
		return false
	}
	switch string(reason) {
	case removedWorktreeLockReason:
		return now.Sub(info.ModTime()) >= removedWorktreeGrace
	case creatingWorktreeLockReason:
		return now.Sub(info.ModTime()) >= creatingWorktreeGrace
	}
	return false
}

// sweepDeadWorktreeStaging deletes, best effort, each directory under
// stagingRoot whose modification time is older than creatingWorktreeGrace: the
// admin entry a WorktreeAdd staged and died before renaming in.
func sweepDeadWorktreeStaging(stagingRoot string, now time.Time) {
	staging, err := nofollow.Open(stagingRoot)
	if err != nil {
		return
	}
	defer staging.Close()
	entries, err := fs.ReadDir(staging.FS(), ".")
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil || now.Sub(info.ModTime()) < creatingWorktreeGrace {
			continue
		}
		_ = staging.RemoveAll(entry.Name())
	}
}
