package git

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	refFormatReftable = "reftable"
	refFormatFiles    = "files"
)

// initRefFormatOption is the `git init` option that names a bare repository's
// ref format. A repository that exists keeps its own format, since `git init`
// over it with no option drops extensions.refstorage and with the other format
// fails. A reftable one is named as such whatever `git version` answers, since a
// git that does not know the option cannot open it either. Every other one gets
// no option from a git that does not know it (before 2.44, or a version that
// cannot be read), and a new one is reftable where newFormat asks for it and
// ReftableSupported says so.
func initRefFormatOption(ctx context.Context, bareDir, newFormat string) (string, error) {
	config := filepath.Join(bareDir, "config")
	exists, stored := true, ""
	switch _, err := os.Stat(config); {
	case errors.Is(err, fs.ErrNotExist):
		exists = false
	case err != nil:
		return "", fmt.Errorf("read the gate's ref format: %w", err)
	default:
		if stored, err = configFileValue(ctx, config, refStorageKey); err != nil {
			return "", fmt.Errorf("read the gate's ref format: %w", err)
		}
	}
	if stored == refFormatReftable {
		return "--ref-format=" + refFormatReftable, nil
	}
	version := gitVersion(ctx)
	if !gitVersionAtLeast(version, 2, 44) {
		return "", nil
	}
	if !exists && newFormat == refFormatReftable && reftableSupported(runtime.GOOS, version) {
		return "--ref-format=" + refFormatReftable, nil
	}
	return "--ref-format=" + refFormatFiles, nil
}

const refStorageKey = "extensions.refstorage"

// configFileValue is the value of key in the git config file, "" when the file
// does not set it.
func configFileValue(ctx context.Context, file, key string) (string, error) {
	value, err := Run(ctx, "", "config", "--file", file, "--get", key)
	if isConfigKeyUnset(err) {
		return "", nil
	}
	return value, err
}

// ReftableSupported reports whether a new gate keeps its refs as reftable: not
// on Windows, and only with git 2.48 or newer. It reads `git version` at each
// call and says no when it cannot read the number.
func ReftableSupported(ctx context.Context) bool {
	return reftableSupported(runtime.GOOS, gitVersion(ctx))
}

func reftableSupported(goos, version string) bool {
	return goos != "windows" && gitVersionAtLeast(version, 2, 48)
}

// gitVersion is the text `git version` prints, empty when it cannot be run.
func gitVersion(ctx context.Context) string {
	version, err := Run(ctx, "", "version")
	if err != nil {
		return ""
	}
	return version
}

// gitVersionAtLeast is false for a version text without a readable number.
func gitVersionAtLeast(version string, major, minor int) bool {
	var gotMajor, gotMinor int
	if _, err := fmt.Sscanf(version, "git version %d.%d", &gotMajor, &gotMinor); err != nil {
		return false
	}
	return gotMajor > major || (gotMajor == major && gotMinor >= minor)
}

// The gate's ref lock, a file in the gate, keeps what writes the gate's refs
// apart from a conversion of their format. Holders that share it do not wait
// for each other.
const (
	gateRefLockName  = "no-mistakes-refs.lock"
	gateRefLockWait  = 30 * time.Second
	gateRefLockRetry = 50 * time.Millisecond
)

// ErrGateRefsInUse is ShareGateRefs giving up on a lock that another process
// holds, as against failing to take it at all.
var ErrGateRefsInUse = errors.New("the gate's refs are in use by another no-mistakes process; try again")

// LockGateRefs takes the gate's ref lock alone, for a conversion. It does not
// wait: ok is false when another process holds the lock.
func LockGateRefs(bareDir string) (unlock func(), ok bool, err error) {
	return tryGateRefLock(bareDir, true)
}

// ShareGateRefs shares the gate's ref lock, waiting until ctx ends, and 30
// seconds at most, for whoever holds it alone.
func ShareGateRefs(ctx context.Context, bareDir string) (unlock func(), err error) {
	ctx, cancel := context.WithTimeout(ctx, gateRefLockWait)
	defer cancel()
	for {
		unlock, ok, err := tryGateRefLock(bareDir, false)
		if err != nil || ok {
			return unlock, err
		}
		select {
		case <-ctx.Done():
			return nil, ErrGateRefsInUse
		case <-time.After(gateRefLockRetry):
		}
	}
}

// HasReftables reports whether the gate at bareDir keeps reftable tables: it has
// a reftable directory.
func HasReftables(bareDir string) (bool, error) {
	info, err := os.Stat(filepath.Join(bareDir, "reftable"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.IsDir(), nil
}

// RepairRefFormat names a gate's reftable format again where its config has
// lost it: a `git init` that names no format, as an older no-mistakes runs over
// a gate, drops extensions.refstorage and leaves the tables, after which git
// sees no ref. It starts no git process for a gate that needs no repair.
//
// git needs both keys to read the tables. extensions.refstorage is written
// last, so a repair that stops between the two is made again by the next call.
func RepairRefFormat(ctx context.Context, bareDir string) (repaired bool, err error) {
	if tables, err := HasReftables(bareDir); err != nil || !tables {
		return false, err
	}
	config := filepath.Join(bareDir, "config")
	data, err := os.ReadFile(config)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && namesRefStorage.Match(data)) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, entry := range [][2]string{
		{"core.repositoryformatversion", "1"},
		{refStorageKey, refFormatReftable},
	} {
		if _, err := Run(ctx, "", "config", "--file", config, entry[0], entry[1]); err != nil {
			return false, fmt.Errorf("set %s: %w", entry[0], err)
		}
	}
	return true, nil
}

// namesRefStorage matches the line of a git config file that sets refstorage.
var namesRefStorage = regexp.MustCompile(`(?im)^[ \t]*(\[extensions\][ \t]*)?refstorage[ \t]*=`)

// RefConversion is what ConvertRefsToReftable did with a gate.
type RefConversion int

const (
	// RefsCurrent is a gate that is on reftable already.
	RefsCurrent RefConversion = iota + 1
	// RefsConverted is a gate that was on files and is on reftable now.
	RefsConverted
	// RefsDeferred is a gate that stays on files until a later try.
	RefsDeferred
)

const (
	deferredWorktree    = "a run's worktree is there"
	deferredRefsInUse   = "another no-mistakes process is using its refs"
	deferredMaintenance = "git is maintaining it"
	deferredNoExchange  = "its file system cannot exchange two directories"
	deferredChanged     = "another process changed it during the conversion"
	deferredNoTimeLeft  = "no time left at this start"
)

// conversionStage is a point of a conversion that a stop can fall on.
type conversionStage int

const (
	beforeListing conversionStage = iota
	beforeCopyDir
	beforeCopy
	beforeMigrate
	beforeRecheck
	beforeExchange
	afterExchange
)

// atConversionStage is called at each conversionStage. Tests set it.
var atConversionStage = func(conversionStage) error { return nil }

// ConvertRefsToReftable moves a files gate to reftable. It converts a copy of
// the gate and exchanges the two directories in one step, so the gate is whole
// at every moment: `git refs migrate` in the gate itself, when stopped, can
// leave refs that git cannot read. It never deletes what it leaves beside the
// gate, be it the old gate or the copy; SweepRefConversions does.
//
// A gate that it puts off for a later try is RefsDeferred, with the reason. So
// is one whose conversion ctx ends.
func ConvertRefsToReftable(ctx context.Context, bareDir string) (result RefConversion, reason string, err error) {
	result, reason, err = convertRefs(ctx, bareDir)
	if err != nil && ctx.Err() != nil {
		return RefsDeferred, deferredNoTimeLeft, nil
	}
	return result, reason, err
}

func convertRefs(ctx context.Context, bareDir string) (RefConversion, string, error) {
	if result, reason, err := conversionNotDue(bareDir); result != 0 || err != nil {
		return result, reason, err
	}
	unlock, ok, err := LockGateRefs(bareDir)
	if err != nil {
		return 0, "", err
	}
	if !ok {
		return RefsDeferred, deferredRefsInUse, nil
	}
	defer unlock()
	// The holder before this one may have converted the gate.
	if result, reason, err := conversionNotDue(bareDir); result != 0 || err != nil {
		return result, reason, err
	}
	if maintaining, err := gitIsMaintaining(bareDir); err != nil {
		return 0, "", err
	} else if maintaining {
		return RefsDeferred, deferredMaintenance, nil
	}

	if err := atConversionStage(beforeListing); err != nil {
		return 0, "", err
	}
	before, err := readGateState(ctx, bareDir)
	if err != nil {
		return 0, "", fmt.Errorf("list the gate: %w", err)
	}

	if err := atConversionStage(beforeCopyDir); err != nil {
		return 0, "", err
	}
	// Beside the gate, at its depth, so that a relative path in
	// objects/info/alternates holds in the copy too.
	copyDir, err := makeConversionDir(bareDir)
	if err != nil {
		return 0, "", fmt.Errorf("make the directory of the copy: %w", err)
	}
	if err := tryExchange(copyDir); errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOSYS) ||
		errors.Is(err, syscall.ENOTSUP) || errors.Is(err, errors.ErrUnsupported) {
		return RefsDeferred, deferredNoExchange, nil
	} else if err != nil {
		return 0, "", fmt.Errorf("try to exchange two directories: %w", err)
	}

	if err := atConversionStage(beforeCopy); err != nil {
		return 0, "", err
	}
	if err := copyGate(ctx, bareDir, copyDir); errors.Is(err, fs.ErrNotExist) {
		return fileGone(bareDir, err)
	} else if err != nil {
		return 0, "", fmt.Errorf("copy the gate: %w", err)
	}

	if err := atConversionStage(beforeMigrate); err != nil {
		return 0, "", err
	}
	if _, err := RunBare(ctx, copyDir, "refs", "migrate", "--ref-format="+refFormatReftable); err != nil {
		return 0, "", fmt.Errorf("convert the copy: %w", err)
	}
	if err := syncCopy(ctx, copyDir); err != nil {
		return 0, "", fmt.Errorf("sync the copy to disk: %w", err)
	}

	if err := atConversionStage(beforeRecheck); err != nil {
		return 0, "", err
	}
	copyRefs, err := gateRefs(ctx, copyDir)
	if err != nil {
		return 0, "", fmt.Errorf("list the refs of the copy: %w", err)
	}
	after, err := readGateState(ctx, bareDir)
	if errors.Is(err, fs.ErrNotExist) {
		return fileGone(bareDir, err)
	} else if err != nil {
		return 0, "", fmt.Errorf("list the gate again: %w", err)
	}
	maintaining, err := gitIsMaintaining(bareDir)
	if err != nil {
		return 0, "", err
	}
	if maintaining || after.refs != before.refs || !slices.Equal(after.files, before.files) {
		return RefsDeferred, deferredChanged, nil
	}
	if copyRefs != after.refs {
		return 0, "", errors.New("the refs of the converted copy differ from the gate's")
	}

	if err := atConversionStage(beforeExchange); err != nil {
		return 0, "", err
	}
	// The limit can pass after the last thing that looks at it.
	if ctx.Err() != nil {
		return RefsDeferred, deferredNoTimeLeft, nil
	}
	if err := exchangeDirs(bareDir, copyDir); err != nil {
		return 0, "", fmt.Errorf("exchange the gate with the converted copy: %w", err)
	}
	if err := atConversionStage(afterExchange); err != nil {
		return 0, "", err
	}
	return RefsConverted, "", nil
}

// ConvertGatesToReftable converts the files gates among bareDirs, the ones with
// the fewest files first, so that a gate too large to convert in time does not
// keep the others from their turn. It tells report the outcome of every gate.
// The gates that are left when ctx ends are RefsDeferred.
func ConvertGatesToReftable(ctx context.Context, bareDirs []string, report func(bareDir string, result RefConversion, reason string, err error)) {
	type gate struct {
		dir   string
		files int
	}
	var due []gate
	for _, dir := range bareDirs {
		reftables, err := HasReftables(dir)
		switch {
		case err != nil:
			report(dir, 0, "", err)
		case reftables:
			report(dir, RefsCurrent, "", nil)
		default:
			files, err := GateFileCount(ctx, dir)
			if err != nil && ctx.Err() == nil {
				report(dir, 0, "", fmt.Errorf("count the gate's files: %w", err))
				continue
			}
			due = append(due, gate{dir, files})
		}
	}
	slices.SortFunc(due, func(a, b gate) int {
		return cmp.Or(cmp.Compare(a.files, b.files), strings.Compare(a.dir, b.dir))
	})
	for _, g := range due {
		if ctx.Err() != nil {
			report(g.dir, RefsDeferred, deferredNoTimeLeft, nil)
			continue
		}
		result, reason, err := ConvertRefsToReftable(ctx, g.dir)
		report(g.dir, result, reason, err)
	}
}

// conversionNotDue says why the gate is not to be converted now, with a zero
// result when it is.
func conversionNotDue(bareDir string) (RefConversion, string, error) {
	reftables, err := HasReftables(bareDir)
	if err != nil {
		return 0, "", err
	}
	if reftables {
		return RefsCurrent, "", nil
	}
	// git refuses to convert a repository with a worktree. An entry without a
	// gitdir file is a leftover, which git does not count as one.
	if listed, err := hasListedWorktree(bareDir); err != nil {
		return 0, "", err
	} else if listed {
		return RefsDeferred, deferredWorktree, nil
	}
	return 0, "", nil
}

func hasListedWorktree(bareDir string) (bool, error) {
	worktrees := filepath.Join(bareDir, "worktrees")
	entries, err := os.ReadDir(worktrees)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if _, err := os.Lstat(filepath.Join(worktrees, entry.Name(), "gitdir")); err == nil {
			return true, nil
		} else if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return false, err
		}
	}
	return false, nil
}

// gitIsMaintaining reports whether git maintains the gate. A git gc works by
// path, so one that ran across the exchange could delete from the new gate the
// packs whose replacement it had written into the old one.
func gitIsMaintaining(bareDir string) (bool, error) {
	for _, mark := range []string{filepath.Join("objects", "maintenance.lock"), "gc.pid"} {
		info, err := os.Lstat(filepath.Join(bareDir, mark))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		if time.Since(info.ModTime()) < staleMaintenanceLockAge {
			return true, nil
		}
	}
	return false, nil
}

// gateRefs is every ref of a repository and what its HEAD names.
func gateRefs(ctx context.Context, dir string) (string, error) {
	refs, err := RunBare(ctx, dir, "for-each-ref", "--format=%(refname) %(objectname) %(symref)")
	if err != nil {
		return "", err
	}
	head, err := RunBare(ctx, dir, "symbolic-ref", "HEAD")
	if err != nil {
		return "", err
	}
	return refs + "\nHEAD " + head, nil
}

// gateState is what a conversion compares to see whether the gate changed while
// it was copied: its refs, the names of its object files, and the name, size and
// modification time of every other file.
type gateState struct {
	refs  string
	files []string
}

func readGateState(ctx context.Context, bareDir string) (gateState, error) {
	refs, err := gateRefs(ctx, bareDir)
	if err != nil {
		return gateState{}, err
	}
	state := gateState{refs: refs}
	err = filepath.WalkDir(bareDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || ctx.Err() != nil || entry.IsDir() {
			return errors.Join(err, ctx.Err())
		}
		name, err := filepath.Rel(bareDir, path)
		if err != nil {
			return err
		}
		if !isObjectFile(name) {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			name = fmt.Sprintf("%s %d %d", name, info.Size(), info.ModTime().UnixNano())
		}
		state.files = append(state.files, name)
		return nil
	})
	return state, err
}

// isObjectFile reports whether name, a path within a repository, is below its
// objects directory.
func isObjectFile(name string) bool {
	return strings.HasPrefix(filepath.ToSlash(name), "objects/")
}

// tryExchange exchanges two empty directories that it makes in dir, to learn
// whether dir's file system can.
func tryExchange(dir string) error {
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	if err := errors.Join(os.Mkdir(a, 0o700), os.Mkdir(b, 0o700)); err != nil {
		return err
	}
	exchanged := exchangeDirs(a, b)
	return errors.Join(exchanged, os.Remove(a), os.Remove(b))
}

// copyGate fills the directory to with a copy of the repository in from. Object
// files are hard links, since git never writes into one that exists, and so is
// the ref lock, so that the exchange does not move it from under a holder. Every
// other file is a copy of its own, with its mode and modification time.
func copyGate(ctx context.Context, from, to string) error {
	type dirMode struct {
		path string
		mode fs.FileMode
	}
	var dirs []dirMode
	err := filepath.WalkDir(from, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		name, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		target := filepath.Join(to, name)
		mode := info.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
		switch {
		case entry.IsDir():
			dirs = append(dirs, dirMode{target, mode})
			if name == "." {
				return nil
			}
			return os.Mkdir(target, 0o700)
		case entry.Type() == fs.ModeSymlink:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case !entry.Type().IsRegular():
			return fmt.Errorf("%s is not a file, a directory or a symbolic link", name)
		case isObjectFile(name) || name == gateRefLockName:
			return os.Link(path, target)
		}
		return copyGateFile(path, target, mode, info.ModTime())
	})
	if err != nil {
		return err
	}
	// From the deepest up, after their files: a mode may not let them in.
	for _, dir := range slices.Backward(dirs) {
		if err := os.Chmod(dir.path, dir.mode); err != nil {
			return err
		}
	}
	return nil
}

func copyGateFile(from, to string, mode fs.FileMode, modified time.Time) (err error) {
	source, err := os.Open(from)
	if err != nil {
		return err
	}
	defer source.Close()
	target, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(target, source)
	if err := errors.Join(err, target.Close()); err != nil {
		return err
	}
	return errors.Join(os.Chmod(to, mode), os.Chtimes(to, modified, modified))
}

// fileGone is the result of a conversion that no longer found a file of the
// gate: put off, unless the gate itself is gone.
func fileGone(bareDir string, cause error) (RefConversion, string, error) {
	if _, err := os.Lstat(bareDir); err != nil {
		return 0, "", fmt.Errorf("the gate is gone: %w", cause)
	}
	return RefsDeferred, deferredChanged, nil
}

// syncCopy syncs the copy to disk. The system cannot cut a sync short, and one
// may also wait for what other programs wrote, so it runs on its own and is left
// behind when ctx ends. It touches only the copy.
func syncCopy(ctx context.Context, copyDir string) error {
	sync := syncTree
	done := make(chan error, 1)
	go func() { done <- sync(ctx, copyDir) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// conversionDirMark is what the name of a directory that a conversion leaves
// beside a gate has between the gate's name and a random number.
const conversionDirMark = ".reftable-"

var conversionDirName = regexp.MustCompile(`\.git` + regexp.QuoteMeta(conversionDirMark) + `[0-9]+$`)

// makeConversionDir makes a directory beside the gate under a name that
// IsRefConversionDir knows.
func makeConversionDir(bareDir string) (string, error) {
	return os.MkdirTemp(filepath.Dir(bareDir), filepath.Base(bareDir)+conversionDirMark+"*")
}

// IsRefConversionDir reports whether name, of an entry in the directory of the
// gates, is one that a conversion left: no gate, only something to delete.
func IsRefConversionDir(name string) bool {
	return conversionDirName.MatchString(name)
}

// SweepRefConversions deletes what conversions left in the directory of the
// gates. It first syncs that directory, and deletes nothing when that fails, so
// that a power cut cannot undo an exchange whose old gate is already deleted.
func SweepRefConversions(reposDir string) error {
	if err := syncDir(reposDir); err != nil {
		return fmt.Errorf("sync the directory of the gates: %w", err)
	}
	entries, err := os.ReadDir(reposDir)
	if err != nil {
		return err
	}
	var failed []error
	for _, entry := range entries {
		if entry.IsDir() && IsRefConversionDir(entry.Name()) {
			failed = append(failed, os.RemoveAll(filepath.Join(reposDir, entry.Name())))
		}
	}
	return errors.Join(failed...)
}

// syncDir writes a directory's entries to disk. Tests set it.
var syncDir = func(path string) error {
	// Windows cannot sync a directory, and exchanges none.
	if runtime.GOOS == "windows" {
		return nil
	}
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// renameGate renames a directory. Tests set it.
var renameGate = os.Rename

// RemoveGate deletes a gate that a conversion may be working on. It takes the
// gate from its path in one step, so that the conversion finds no gate to
// exchange, and deletes it under a name that a sweep knows too.
func RemoveGate(bareDir string) error {
	aside, err := makeConversionDir(bareDir)
	if err == nil {
		// Rename refuses a directory that exists, so only the name is kept. A
		// sweep may have deleted it already.
		if err = os.Remove(aside); errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
	}
	if err == nil {
		if err = renameGate(bareDir, aside); errors.Is(err, fs.ErrNotExist) {
			return nil
		}
	}
	if err != nil {
		// Windows refuses to rename a directory that a program has open.
		return os.RemoveAll(bareDir)
	}
	return os.RemoveAll(aside)
}

// GateFileCount is the number of files below a gate, by which conversions are
// ordered: what one costs grows with them.
func GateFileCount(ctx context.Context, bareDir string) (int, error) {
	count := 0
	err := filepath.WalkDir(bareDir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return ctx.Err()
		}
		count++
		return nil
	})
	return count, err
}
