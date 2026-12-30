package git

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"time"
)

const (
	refFormatReftable = "reftable"
	refFormatFiles    = "files"
)

// initRefFormatOption is the `git init` option that names a bare repository's
// ref format, "" for a git that does not know it (before 2.44, or a version
// that cannot be read). A repository that exists keeps its own format, since
// `git init` over it with no option drops extensions.refstorage and with the
// other format fails; a new one is reftable where ReftableSupported says so.
func initRefFormatOption(ctx context.Context, bareDir string) (string, error) {
	version := gitVersion(ctx)
	if !gitVersionAtLeast(version, 2, 44) {
		return "", nil
	}
	format := refFormatFiles
	config := filepath.Join(bareDir, "config")
	switch _, err := os.Stat(config); {
	case errors.Is(err, fs.ErrNotExist):
		if reftableSupported(runtime.GOOS, version) {
			format = refFormatReftable
		}
	case err != nil:
		return "", fmt.Errorf("read the gate's ref format: %w", err)
	default:
		stored, err := configFileValue(ctx, config, refStorageKey)
		if err != nil {
			return "", fmt.Errorf("read the gate's ref format: %w", err)
		}
		if stored == refFormatReftable {
			format = refFormatReftable
		}
	}
	return "--ref-format=" + format, nil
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

var errGateRefsInUse = errors.New("the gate's refs are in use by another no-mistakes process; try again")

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
			return nil, errGateRefsInUse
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
