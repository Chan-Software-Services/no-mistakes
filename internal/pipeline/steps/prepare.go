package steps

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/nofollow"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/types"
	"github.com/kunchenguid/no-mistakes/internal/worktrees"
)

var (
	prepareCleanupTimeout = 30 * time.Second
	prepareRestoreTimeout = 30 * time.Second
	runPreparationCleanup = cleanupPreparationChanges
)

// ensurePrepared runs the trusted preparation command before the first
// configured Test, Lint, or Format command, or an opted-in agent-only Test.
// Successful preparation is shared
// for the executor lifetime. Only ignored materialization (for example
// node_modules) survives preparation; its tracked and ordinary untracked
// mutations are removed so setup cannot ride into a later pipeline fix commit.
func ensurePrepared(sctx *pipeline.StepContext, logStep types.StepName) error {
	prepareCmd := strings.TrimSpace(sctx.Config.Commands.Prepare)
	if prepareCmd == "" {
		return nil
	}
	return sctx.Shared.EnsurePrepared(func() error {
		marker, err := preparationMarkerPath(sctx.Ctx, sctx.WorkDir)
		if err != nil {
			return err
		}
		if _, err := os.Stat(marker); err == nil {
			sctx.Log("dependencies already prepared for this worktree")
			return nil
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("read preparation marker: %w", err)
		}

		snapshot, err := snapshotPreparationState(sctx.Ctx, sctx.WorkDir, sctx.GateDir)
		if err != nil {
			return err
		}
		removeSnapshot := true
		defer func() {
			if removeSnapshot {
				snapshot.remove()
			}
		}()
		head, err := git.HeadSHA(sctx.Ctx, sctx.WorkDir)
		if err != nil {
			return fmt.Errorf("resolve head before preparation: %w", err)
		}

		sctx.Log(fmt.Sprintf("preparing dependencies once for this worktree: %s", prepareCmd))
		started := time.Now()
		output, exitCode, commandErr := runStepShellCommand(sctx, prepareCmd)
		if output != "" {
			logCommandOutput(sctx, output, "Prepare", logStep)
		}

		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(sctx.Ctx), prepareCleanupTimeout)
		cleanupErr := runPreparationCleanup(cleanupCtx, sctx.WorkDir, head, snapshot.submodules)
		cancel()
		restoreCtx, cancelRestore := context.WithTimeout(context.WithoutCancel(sctx.Ctx), prepareRestoreTimeout)
		restoreErr := snapshot.restore(restoreCtx)
		cancelRestore()
		if commandErr != nil {
			commandErr = fmt.Errorf("run prepare command: %w", commandErr)
		} else if exitCode != 0 {
			commandErr = fmt.Errorf("prepare command exited with code %d", exitCode)
		}
		if cleanupErr != nil {
			cleanupErr = fmt.Errorf("clean preparation changes: %w", cleanupErr)
		}
		if restoreErr != nil {
			removeSnapshot = false
			restoreErr = preparationRestoreError(snapshot, restoreErr)
		}
		sctx.Log(fmt.Sprintf("dependency preparation attempt completed in %s", time.Since(started).Round(time.Millisecond)))
		if err := errors.Join(commandErr, cleanupErr, restoreErr); err != nil {
			return err
		}
		if err := nofollow.ReplaceFile(marker, []byte(prepareCmd+"\n"), 0o600); err != nil {
			return fmt.Errorf("write preparation marker: %w", err)
		}
		return nil
	})
}

func preparationMarkerPath(ctx context.Context, workDir string) (string, error) {
	path, err := git.Run(ctx, workDir, "rev-parse", "--git-path", "no-mistakes-prepared")
	if err != nil {
		return "", fmt.Errorf("resolve preparation marker: %w", err)
	}
	path = strings.TrimSpace(path)
	if !filepath.IsAbs(path) {
		path = filepath.Join(workDir, path)
	}
	return filepath.Clean(path), nil
}

func cleanupPreparationChanges(ctx context.Context, workDir, originalHead string, submodules []preparationSubmodule) error {
	if _, err := git.Run(ctx, workDir, "reset", "--hard", originalHead); err != nil {
		return err
	}
	if err := initializePreparationSubmodules(ctx, submodules); err != nil {
		return err
	}
	if _, err := git.Run(ctx, workDir, "submodule", "foreach", "--recursive", "--quiet", "git reset --hard"); err != nil {
		return err
	}
	if _, err := git.Run(ctx, workDir, "submodule", "foreach", "--recursive", "--quiet", "git clean -ffd"); err != nil {
		return err
	}
	if err := deinitializePreparationSubmodules(ctx, submodules); err != nil {
		return err
	}
	if _, err := git.Run(ctx, workDir, "clean", "-ffd"); err != nil {
		return err
	}
	return nil
}

func submoduleWorktreeInitialized(workDir, path string) bool {
	_, err := os.Lstat(filepath.Join(workDir, path, ".git"))
	return err == nil
}

func preparationRestoreError(snapshot preparationSnapshot, err error) error {
	return fmt.Errorf("restore pre-preparation changes; recovery snapshot retained at %s: %w", snapshot.dir, err)
}

type preparationSnapshot struct {
	dir          string
	repositories []preparationRepositorySnapshot
	submodules   []preparationSubmodule
}

type preparationSubmodule struct {
	parentWorkDir string
	path          string
	initialized   bool
}

type preparationRepositorySnapshot struct {
	workDir       string
	head          string
	indexPath     string
	indexDir      os.FileInfo
	indexSnapshot string
	stagedPatch   string
	unstagedPatch string
	untrackedDir  string
	directories   []preparationDirectorySnapshot
}

type preparationDirectorySnapshot struct {
	path string
	mode os.FileMode
}

func snapshotPreparationState(ctx context.Context, workDir, gateDir string) (preparationSnapshot, error) {
	parent, err := preparationSnapshotParent(ctx, workDir, gateDir)
	if err != nil {
		return preparationSnapshot{}, err
	}
	dir, err := os.MkdirTemp(parent, "prepare-")
	if err != nil {
		return preparationSnapshot{}, fmt.Errorf("create preparation snapshot: %w", err)
	}
	snapshot := preparationSnapshot{dir: dir}
	// The run's own folders, outside which no index is read: its worktree, and
	// the gate's folder for that worktree. The gate says which that is, not the
	// worktree's .git file.
	runFolders, err := git.WorktreeAdminEntries(gateDir, workDir)
	if err != nil {
		snapshot.remove()
		return preparationSnapshot{}, fmt.Errorf("find the gate's folder for the worktree: %w", err)
	}
	runFolders = append(runFolders, workDir)
	if err := snapshot.captureRepository(ctx, runFolders, workDir, workDir, "root"); err != nil {
		snapshot.remove()
		return preparationSnapshot{}, err
	}
	submodules, err := preparationSubmodules(ctx, workDir)
	if err != nil {
		snapshot.remove()
		return preparationSnapshot{}, err
	}
	snapshot.submodules = submodules
	for i, submodule := range submodules {
		if !submodule.initialized {
			continue
		}
		if err := snapshot.captureRepository(ctx, runFolders, workDir, filepath.Join(submodule.parentWorkDir, submodule.path), fmt.Sprintf("submodule-%d", i)); err != nil {
			snapshot.remove()
			return preparationSnapshot{}, err
		}
	}
	return snapshot, nil
}

func preparationSnapshotParent(ctx context.Context, workDir, gateDir string) (string, error) {
	if strings.TrimSpace(gateDir) == "" {
		return "", fmt.Errorf("preparation snapshot requires a gate directory")
	}
	workDir, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		return "", fmt.Errorf("resolve preparation worktree: %w", err)
	}
	gateDir, err = filepath.EvalSymlinks(gateDir)
	if err != nil {
		return "", fmt.Errorf("resolve preparation gate directory: %w", err)
	}
	if err := git.ValidateBareRepository(ctx, gateDir); err != nil {
		return "", fmt.Errorf("validate preparation gate directory: %w", err)
	}
	if preparationGateInsideWorktree(workDir, gateDir) {
		return "", fmt.Errorf("preparation gate directory %q must be outside worktree %q", gateDir, workDir)
	}
	parent := filepath.Join(gateDir, "no-mistakes-preparation")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", fmt.Errorf("create preparation snapshot directory: %w", err)
	}
	// The snapshots are not kept behind a link.
	own, err := nofollow.Open(parent)
	if err != nil {
		return "", fmt.Errorf("create preparation snapshot directory: %w", err)
	}
	_ = own.Close()
	return parent, nil
}

func preparationGateInsideWorktree(workDir, gateDir string) bool {
	rel, err := filepath.Rel(workDir, gateDir)
	return err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))))
}

func preparationSubmodules(ctx context.Context, workDir string) ([]preparationSubmodule, error) {
	var submodules []preparationSubmodule
	var collect func(string) error
	collect = func(parentWorkDir string) error {
		registered, err := registeredSubmodulePaths(ctx, workDir, parentWorkDir)
		if err != nil {
			return err
		}
		for _, path := range registered {
			// Preparation runs git in every initialized submodule, so each path
			// must resolve inside the worktree.
			if full := filepath.Join(parentWorkDir, path); !worktrees.Contains(workDir, full) {
				return fmt.Errorf("submodule path %q resolves outside the worktree", full)
			}
			initialized := submoduleWorktreeInitialized(parentWorkDir, path)
			submodules = append(submodules, preparationSubmodule{parentWorkDir: parentWorkDir, path: path, initialized: initialized})
			if initialized {
				if err := collect(filepath.Join(parentWorkDir, path)); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := collect(workDir); err != nil {
		return nil, fmt.Errorf("list registered submodules: %w", err)
	}
	return submodules, nil
}

func initializePreparationSubmodules(ctx context.Context, submodules []preparationSubmodule) error {
	for _, submodule := range submodules {
		if !submodule.initialized {
			continue
		}
		if _, err := git.Run(ctx, submodule.parentWorkDir, "submodule", "update", "--init", "--no-fetch", "--force", "--", submodule.path); err != nil {
			return err
		}
	}
	return nil
}

func deinitializePreparationSubmodules(ctx context.Context, submodules []preparationSubmodule) error {
	for i := len(submodules) - 1; i >= 0; i-- {
		submodule := submodules[i]
		if submodule.initialized || !submoduleWorktreeInitialized(submodule.parentWorkDir, submodule.path) {
			continue
		}
		if _, err := git.Run(ctx, submodule.parentWorkDir, "submodule", "deinit", "--force", "--", submodule.path); err != nil {
			return err
		}
	}
	return nil
}

func registeredSubmodulePaths(ctx context.Context, worktree, workDir string) ([]string, error) {
	// .gitmodules is read here and handed to git, so that what git lists is
	// what was read from inside the worktree.
	rel, err := filepath.Rel(worktree, filepath.Join(workDir, ".gitmodules"))
	if err != nil {
		return nil, fmt.Errorf("list registered submodules: %w", err)
	}
	modules, err := nofollow.ReadInside(worktree, rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", filepath.Join(workDir, ".gitmodules"), err)
	}
	out, err := git.RunWithInput(ctx, workDir, string(modules), "config", "--null", "--file", "-", "--get-regexp", `^submodule\..*\.path$`)
	if err != nil {
		if strings.Contains(err.Error(), "exit status 1") {
			return nil, nil
		}
		return nil, fmt.Errorf("list registered submodules in %s: %w", filepath.Join(workDir, ".gitmodules"), err)
	}
	var paths []string
	for _, entry := range strings.Split(strings.TrimSuffix(out, "\x00"), "\x00") {
		_, path, ok := strings.Cut(entry, "\n")
		if !ok {
			return nil, fmt.Errorf("invalid registered submodule entry %q", entry)
		}
		path, err = preparationRelativePath(path)
		if err != nil {
			return nil, fmt.Errorf("invalid submodule path: %w", err)
		}
		paths = append(paths, path)
	}
	return paths, nil
}

func preparationRelativePath(path string) (string, error) {
	path = filepath.Clean(path)
	if filepath.IsAbs(path) || path == "." || path == ".." || strings.HasPrefix(path, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%q", path)
	}
	return path, nil
}

func (s *preparationSnapshot) captureRepository(ctx context.Context, runFolders []string, runDir, workDir, name string) error {
	head, err := git.HeadSHA(ctx, workDir)
	if err != nil {
		return fmt.Errorf("resolve %s head before preparation: %w", name, err)
	}
	dir := filepath.Join(s.dir, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s snapshot directory: %w", name, err)
	}
	stagedPatch := filepath.Join(dir, "staged.patch")
	unstagedPatch := filepath.Join(dir, "unstaged.patch")
	indexPath, err := preparationGitPath(ctx, workDir, "index")
	if err != nil {
		return fmt.Errorf("resolve %s index: %w", name, err)
	}
	indexSnapshot := filepath.Join(dir, "index")
	indexDir, err := savePreparationIndex(indexPath, indexSnapshot, runFolders...)
	if err != nil {
		return fmt.Errorf("snapshot %s index of %s: %w", name, workDir, err)
	}
	for _, patch := range []struct {
		path string
		args []string
	}{
		{stagedPatch, []string{"diff", "--no-ext-diff", "--binary", "--cached"}},
		{unstagedPatch, []string{"diff", "--no-ext-diff", "--binary"}},
	} {
		contents, err := git.RunRaw(ctx, workDir, patch.args...)
		if err != nil {
			return fmt.Errorf("snapshot %s changes: %w", name, err)
		}
		if err := os.WriteFile(patch.path, contents, 0o600); err != nil {
			return fmt.Errorf("write %s snapshot: %w", name, err)
		}
	}
	untrackedDir := filepath.Join(dir, "untracked")
	untracked, err := git.UntrackedFiles(ctx, workDir)
	if err != nil {
		return fmt.Errorf("list %s untracked files: %w", name, err)
	}
	directories := make(map[string]os.FileMode)
	if err := savePreparationUntracked(runDir, workDir, untrackedDir, untracked, directories); err != nil {
		return err
	}
	if err := captureEmptyUntrackedDirectories(ctx, workDir, directories); err != nil {
		return fmt.Errorf("snapshot empty untracked directories: %w", err)
	}
	directorySnapshots := make([]preparationDirectorySnapshot, 0, len(directories))
	for path, mode := range directories {
		directorySnapshots = append(directorySnapshots, preparationDirectorySnapshot{path: path, mode: mode})
	}
	s.repositories = append(s.repositories, preparationRepositorySnapshot{
		workDir: workDir, head: head, indexPath: indexPath, indexDir: indexDir, indexSnapshot: indexSnapshot, stagedPatch: stagedPatch, unstagedPatch: unstagedPatch, untrackedDir: untrackedDir, directories: directorySnapshots,
	})
	return nil
}

// savePreparationIndex copies the index at indexPath to snapshot, and returns
// the directory the index was read from. runFolders are the run's own folders:
// the index is read below one of them. It refuses an index outside all of them,
// a folder below them that leads out, and a link at the index.
func savePreparationIndex(indexPath, snapshot string, runFolders ...string) (os.FileInfo, error) {
	dir, err := openPreparationIndexDir(filepath.Dir(indexPath), runFolders)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	indexDir, err := dir.Stat(".")
	if err != nil {
		return nil, err
	}
	index, info, err := nofollow.OpenFile(dir, filepath.Base(indexPath))
	if err != nil {
		return nil, err
	}
	defer index.Close()
	if err := copyOpenFile(filesystem{}, index, snapshot, info.Mode().Perm()); err != nil {
		return nil, err
	}
	return indexDir, nil
}

// openPreparationIndexDir opens the directory dir, which holds an index, by its
// name below the one of runFolders it is in, and refuses a dir in none of them.
func openPreparationIndexDir(dir string, runFolders []string) (*os.Root, error) {
	for _, folder := range runFolders {
		name, ok := preparationNameBelow(folder, dir)
		if !ok {
			continue
		}
		root, err := nofollow.Open(folder)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		return nofollow.OpenSubdir(root, name)
	}
	return nil, errors.New("git reports the index outside the run's worktree and the gate's folder for it, so it is not read")
}

// preparationNameBelow returns the name of dir below folder, where dir is folder
// or in it. folder is known by which folder it is, not by how its path is
// spelled: git may reach it by another path, as through a link or a Windows
// junction above it.
func preparationNameBelow(folder, dir string) (string, bool) {
	want, err := os.Stat(folder)
	if err != nil {
		return "", false
	}
	for base := dir; ; base = filepath.Dir(base) {
		if info, err := os.Stat(base); err == nil && os.SameFile(want, info) {
			name, err := filepath.Rel(base, dir)
			return name, err == nil
		}
		if filepath.Dir(base) == base {
			return "", false
		}
	}
}

// savePreparationUntracked copies the untracked paths of the repository at
// workDir, the run's worktree at runDir or a submodule of it, to untrackedDir.
// It reads them inside that worktree, and refuses a path that leads out of it.
func savePreparationUntracked(runDir, workDir, untrackedDir string, paths []string, directories map[string]os.FileMode) error {
	worktree, err := nofollow.Open(runDir)
	if err != nil {
		return fmt.Errorf("open worktree for snapshot: %w", err)
	}
	defer worktree.Close()
	base, err := filepath.Rel(runDir, workDir)
	if err != nil {
		return fmt.Errorf("locate %s in the worktree: %w", workDir, err)
	}
	for _, path := range paths {
		path, err := preparationRelativePath(path)
		if err != nil {
			return fmt.Errorf("invalid untracked path: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(untrackedDir, path)), 0o700); err != nil {
			return fmt.Errorf("create snapshot parent for %s: %w", path, err)
		}
		if err := copyPath(filesystem{}, worktree, filepath.Join(base, path), filepath.Join(untrackedDir, path)); err != nil {
			return fmt.Errorf("snapshot untracked %s: %w", path, err)
		}
		if err := captureUntrackedDirectoryAncestors(workDir, filepath.Dir(path), directories); err != nil {
			return err
		}
	}
	return nil
}

func captureEmptyUntrackedDirectories(ctx context.Context, workDir string, directories map[string]os.FileMode) error {
	return filepath.WalkDir(workDir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() || path == workDir {
			return nil
		}
		rel, err := filepath.Rel(workDir, path)
		if err != nil {
			return err
		}
		if rel == ".git" {
			return filepath.SkipDir
		}
		ignored, err := preparationPathIgnored(ctx, workDir, rel)
		if err != nil {
			return err
		}
		if ignored {
			return filepath.SkipDir
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			return captureUntrackedDirectoryAncestors(workDir, rel, directories)
		}
		return nil
	})
}

func captureUntrackedDirectoryAncestors(workDir, path string, directories map[string]os.FileMode) error {
	for directory := path; directory != "."; directory = filepath.Dir(directory) {
		if _, ok := directories[directory]; ok {
			continue
		}
		info, err := os.Stat(filepath.Join(workDir, directory))
		if err != nil {
			return fmt.Errorf("read untracked directory %s: %w", directory, err)
		}
		directories[directory] = info.Mode().Perm()
	}
	return nil
}

func preparationPathIgnored(ctx context.Context, workDir, path string) (bool, error) {
	_, err := git.RunRaw(ctx, workDir, "check-ignore", "--quiet", "--", path)
	if err == nil {
		return true, nil
	}
	if strings.Contains(err.Error(), "exit status 1") {
		return false, nil
	}
	return false, err
}

func (s preparationSnapshot) restore(ctx context.Context) error {
	if len(s.repositories) == 0 {
		return errors.New("preparation snapshot has no root repository")
	}
	root := s.repositories[0]
	// The daemon writes the untracked files back through the worktree's root,
	// which refuses a path that leaves the worktree.
	worktree, err := os.OpenRoot(root.workDir)
	if err != nil {
		return fmt.Errorf("open preparation worktree: %w", err)
	}
	defer worktree.Close()
	if _, err := git.Run(ctx, root.workDir, "reset", "--hard", root.head); err != nil {
		return err
	}
	if err := initializePreparationSubmodules(ctx, s.submodules); err != nil {
		return err
	}
	for _, repository := range s.repositories {
		if _, err := git.Run(ctx, repository.workDir, "reset", "--hard", repository.head); err != nil {
			return err
		}
		for _, patch := range []struct {
			path string
			args []string
		}{
			{repository.stagedPatch, []string{"apply", "--index"}},
		} {
			contents, err := os.ReadFile(patch.path)
			if err != nil {
				return fmt.Errorf("read preparation snapshot: %w", err)
			}
			if len(contents) == 0 {
				continue
			}
			if _, err := git.Run(ctx, repository.workDir, append(patch.args, patch.path)...); err != nil {
				return err
			}
		}
		if err := restorePreparationIndex(repository); err != nil {
			return fmt.Errorf("restore preparation index: %w", err)
		}
		contents, err := os.ReadFile(repository.unstagedPatch)
		if err != nil {
			return fmt.Errorf("read preparation snapshot: %w", err)
		}
		if len(contents) > 0 {
			if _, err := git.Run(ctx, repository.workDir, "apply", repository.unstagedPatch); err != nil {
				return err
			}
		}
		base, err := filepath.Rel(root.workDir, repository.workDir)
		if err != nil {
			return fmt.Errorf("locate preparation repository: %w", err)
		}
		entries, err := os.ReadDir(repository.untrackedDir)
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("read untracked preparation snapshot: %w", err)
		}
		if err == nil {
			for _, entry := range entries {
				if err := copyPath(worktree, filesystem{}, filepath.Join(repository.untrackedDir, entry.Name()), filepath.Join(base, entry.Name())); err != nil {
					return fmt.Errorf("restore untracked %s: %w", entry.Name(), err)
				}
			}
		}
		for _, directory := range repository.directories {
			path := filepath.Join(base, directory.path)
			if err := worktree.MkdirAll(path, directory.mode); err != nil {
				return fmt.Errorf("restore untracked directory %s: %w", directory.path, err)
			}
			if err := worktree.Chmod(path, directory.mode); err != nil {
				return fmt.Errorf("restore untracked directory %s: %w", directory.path, err)
			}
		}
	}
	if err := deinitializePreparationSubmodules(ctx, s.submodules); err != nil {
		return err
	}
	return nil
}

// restorePreparationIndex puts the saved index back only into the directory it
// was read from, and replaces what is at its name rather than writing into it.
func restorePreparationIndex(repository preparationRepositorySnapshot) error {
	info, err := os.Stat(repository.indexSnapshot)
	if err != nil {
		return err
	}
	dirPath := filepath.Dir(repository.indexPath)
	dir, err := os.OpenRoot(dirPath)
	if err != nil {
		return err
	}
	defer dir.Close()
	opened, err := dir.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(opened, repository.indexDir) {
		return fmt.Errorf("%s is not the directory the index was read from", dirPath)
	}
	temporary := "index-restore-" + rand.Text()
	// Gone already once the rename has happened.
	defer func() { _ = dir.Remove(temporary) }()
	if err := copyFile(dir, filesystem{}, repository.indexSnapshot, temporary, info.Mode().Perm()); err != nil {
		return err
	}
	return dir.Rename(temporary, filepath.Base(repository.indexPath))
}

func preparationGitPath(ctx context.Context, workDir, name string) (string, error) {
	path, err := git.Run(ctx, workDir, "rev-parse", "--git-path", name)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(workDir, path)
	}
	return filepath.Clean(path), nil
}

func (s preparationSnapshot) remove() {
	if s.dir != "" {
		_ = os.RemoveAll(s.dir)
	}
}
