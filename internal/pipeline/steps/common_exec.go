package steps

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/launcher"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/safeurl"
	"github.com/kunchenguid/no-mistakes/internal/scm"
	"github.com/kunchenguid/no-mistakes/internal/shellenv"
	"github.com/kunchenguid/no-mistakes/internal/winproc"
	"github.com/kunchenguid/no-mistakes/internal/worktrees"
)

func envValue(env []string, key string) (string, bool) {
	return envValueForOS(env, key, runtime.GOOS)
}

func envValueForOS(env []string, key, goos string) (string, bool) {
	prefix := key + "="
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			return strings.TrimPrefix(entry, prefix), true
		}
		if goos == "windows" && len(entry) >= len(prefix) && strings.EqualFold(entry[:len(prefix)], prefix) {
			return entry[len(prefix):], true
		}
	}
	return "", false
}

func envKey(entry string) string {
	key, _, found := strings.Cut(entry, "=")
	if !found {
		key = entry
	}
	if runtime.GOOS == "windows" {
		return strings.ToUpper(key)
	}
	return key
}

func mergeEnv(extra []string) []string {
	if len(extra) == 0 {
		return nil
	}
	merged := make([]string, 0, len(os.Environ())+len(extra))
	overrides := make(map[string]string, len(extra))
	for _, entry := range extra {
		overrides[envKey(entry)] = entry
	}
	for _, entry := range os.Environ() {
		key := envKey(entry)
		if override, ok := overrides[key]; ok {
			merged = append(merged, override)
			delete(overrides, key)
			continue
		}
		merged = append(merged, entry)
	}
	for _, entry := range extra {
		key := envKey(entry)
		if override, ok := overrides[key]; ok {
			merged = append(merged, override)
			delete(overrides, key)
		}
	}
	return merged
}

func executableCandidates(name string, env []string) []string {
	return executableCandidatesForOS(runtime.GOOS, name, env)
}

func executableCandidatesForOS(goos, name string, env []string) []string {
	candidates := []string{name}
	if goos != "windows" || filepath.Ext(name) != "" {
		return candidates
	}
	pathExt := ".COM;.EXE;.BAT;.CMD"
	if customPathExt, ok := envValueForOS(env, "PATHEXT", goos); ok {
		pathExt = customPathExt
	}
	for _, ext := range strings.Split(pathExt, ";") {
		ext = strings.TrimSpace(ext)
		if ext == "" {
			continue
		}
		candidates = append(candidates, name+ext)
	}
	return candidates
}

func findInCustomPath(workDir string, env []string, name string) string {
	customPath, ok := envValue(env, "PATH")
	if !ok {
		return ""
	}
	for _, dir := range filepath.SplitList(customPath) {
		if dir == "" {
			continue
		}
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(workDir, dir)
		}
		for _, candidateName := range executableCandidates(name, env) {
			candidate := filepath.Join(dir, candidateName)
			if fi, err := os.Stat(candidate); err == nil && pathCandidateUsable(runtime.GOOS, candidate, fi) {
				return candidate
			}
		}
	}
	return ""
}

func pathCandidateUsable(goos, path string, fi os.FileInfo) bool {
	if fi.IsDir() {
		return false
	}
	if goos == "windows" {
		return filepath.Ext(path) != ""
	}
	return fi.Mode().Perm()&0o111 != 0
}

func missingFromCustomPath(env []string, name string) string {
	customPath, ok := envValue(env, "PATH")
	if !ok {
		return ""
	}
	missing := filepath.Join(".", executableCandidates(name, env)[0])
	for _, dir := range filepath.SplitList(customPath) {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		return filepath.Join(dir, executableCandidates(name, env)[0])
	}
	return missing
}

// stepCmd creates an exec.Cmd that inherits the StepContext's extra Env, if any.
// When sctx.Env overrides PATH, the binary is resolved from the overridden PATH
// so that tests can inject fake binaries without modifying the process environment.
func stepCmd(sctx *pipeline.StepContext, name string, args ...string) *exec.Cmd {
	return stepCmdIn(sctx, sctx.Ctx, sctx.WorkDir, name, args...)
}

// stepCmdIn is stepCmd for a command that runs under ctx and starts in dir.
func stepCmdIn(sctx *pipeline.StepContext, ctx context.Context, dir, name string, args ...string) *exec.Cmd {
	resolved := name
	missingFromPath := false
	if len(sctx.Env) > 0 && !hasExecutablePathSeparator(name) {
		if candidate := findInCustomPath(dir, sctx.Env, name); candidate != "" {
			resolved = candidate
		} else if _, ok := envValue(sctx.Env, "PATH"); ok {
			resolved = missingFromCustomPath(sctx.Env, name)
			missingFromPath = true
		}
	}
	cmd := exec.CommandContext(ctx, resolved, args...)
	cmd.Dir = dir
	winproc.Harden(cmd)
	if env := stepEnvironment(sctx); env != nil {
		cmd.Env = env
	}
	if missingFromPath {
		cmd.Err = &exec.Error{Name: name, Err: exec.ErrNotFound}
	}
	return cmd
}

func stepEnvironment(sctx *pipeline.StepContext) []string {
	var env []string
	if len(sctx.Env) > 0 {
		env = mergeEnv(sctx.Env)
	}
	if sctx.ForgeContext != nil && !sctx.ForgeContext.Environment.Empty() {
		env = sctx.ForgeContext.Environment.Apply(env)
	}
	return env
}

// stepGitRun runs git with the StepContext's environment plus the standard
// non-interactive git overrides. It is like git.Run but respects sctx.Env so
// step-scoped PATH and credential environment stay in effect.
func stepGitRun(sctx *pipeline.StepContext, args ...string) (string, error) {
	out, err := stepGitRunRaw(sctx, args...)
	return strings.TrimSpace(out), err
}

// stepGitRunRaw preserves NUL-delimited paths and porcelain status columns.
func stepGitRunRaw(sctx *pipeline.StepContext, args ...string) (string, error) {
	return stepGitRunRawIn(sctx, sctx.WorkDir, args...)
}

// remoteGitDir is where a step runs the git that reaches a remote: the run's
// gate repository, and the worktree only where the run has no gate, as in unit
// tests and eval. Such a command names a commit by its id, since the gate's HEAD
// is not the run's.
func remoteGitDir(sctx *pipeline.StepContext) string {
	if sctx.GateDir != "" {
		return sctx.GateDir
	}
	return sctx.WorkDir
}

// stepGateGitRun is stepGitRun in remoteGitDir.
func stepGateGitRun(sctx *pipeline.StepContext, args ...string) (string, error) {
	out, err := stepGitRunRawIn(sctx, remoteGitDir(sctx), args...)
	return strings.TrimSpace(out), err
}

// stepGitRunRawIn runs git in dir, which it names to git when dir is the gate, so
// that a bare repository is opened under safe.bareRepository=explicit too.
func stepGitRunRawIn(sctx *pipeline.StepContext, dir string, args ...string) (string, error) {
	argv := args
	if dir == sctx.GateDir && dir != "" {
		argv = append([]string{"--git-dir=" + dir}, args...)
	}
	// Git in the worktree starts as a project command does. Git in the gate
	// keeps its login.
	var run launcher.Run
	if sctx.WorkDir != "" && worktrees.Contains(sctx.WorkDir, dir) {
		if sctx.GateDir != "" {
			if err := git.RefuseRemoteInWorktree(args); err != nil {
				return "", err
			}
		}
		run = launcher.Run{Dir: sctx.WorkDir, Path: sctx.Config.CommandLauncher}
	}
	cmd := stepCmd(sctx, "git", argv...)
	cmd.Dir = dir
	cmd.Env = git.NonInteractiveEnvFrom(cmd.Env, dir)
	if err := run.Wrap(cmd); err != nil {
		return "", fmt.Errorf("git %s: %w", safeurl.RedactText(strings.Join(args, " ")), err)
	}
	out, err := cmd.Output()
	if err != nil {
		stderr := ""
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = strings.TrimSpace(string(ee.Stderr))
		}
		err = run.Refusal(cmd, err, safeurl.RedactText(stderr))
		return "", fmt.Errorf("git %s: %w: %s", safeurl.RedactText(strings.Join(args, " ")), err, safeurl.RedactText(stderr))
	}
	return string(out), nil
}

func stepGitHeadSHA(sctx *pipeline.StepContext) (string, error) {
	return stepGitRun(sctx, "rev-parse", "HEAD")
}

// stepGatePushCommit pushes an explicit commit to a remote ref from
// remoteGitDir with the StepContext's environment, mirroring git.PushCommit's
// argument assembly. The explicit source SHA (rather than HEAD) is what lets a
// caller publish exactly the commit it verified, even if the worktree moves
// underneath it.
func stepGatePushCommit(sctx *pipeline.StepContext, remote, commitSHA, ref, expectedSHA string, forceWithLease bool) error {
	args := []string{"push", remote}
	if forceWithLease {
		if expectedSHA != "" {
			args = append(args, fmt.Sprintf("--force-with-lease=%s:%s", ref, expectedSHA))
		} else {
			args = append(args, "--force-with-lease")
		}
	}
	args = append(args, commitSHA+":"+ref)
	_, err := stepGateGitRun(sctx, args...)
	return err
}

// providerDir is where a run's provider CLIs start. On a gate that keeps its
// refs as reftable, and on any gate when a launcher is set, that is the gate's
// forge directory, so that no CLI, and no git it starts, meets the worktree, a
// bare repository or reftable. Otherwise, and without a gate, it is the
// worktree.
func providerDir(sctx *pipeline.StepContext) (string, error) {
	if sctx.GateDir == "" {
		return sctx.WorkDir, nil
	}
	if sctx.Config == nil || sctx.Config.CommandLauncher == "" {
		tables, err := git.HasReftables(sctx.GateDir)
		if err != nil {
			return "", err
		}
		if !tables {
			return sctx.WorkDir, nil
		}
	}
	return git.ForgeDir(sctx.Ctx, sctx.GateDir)
}

// stepCLIAvailable checks whether the provider CLI binary is available to a
// command that starts in dir, respecting any custom PATH in sctx.Env.
func stepCLIAvailable(sctx *pipeline.StepContext, dir string, provider scm.Provider) bool {
	return stepExecutableAvailable(sctx, dir, provider.CLIName())
}

// stepExecutableAvailable is stepCLIAvailable for an executable's name or path;
// a relative path is looked for under dir.
func stepExecutableAvailable(sctx *pipeline.StepContext, dir, name string) bool {
	if name == "" {
		return false
	}
	if hasExecutablePathSeparator(name) {
		candidate := name
		if !filepath.IsAbs(candidate) && dir != "" {
			candidate = filepath.Join(dir, candidate)
		}
		fi, err := os.Stat(candidate)
		return err == nil && pathCandidateUsable(runtime.GOOS, candidate, fi)
	}
	if len(sctx.Env) == 0 {
		_, err := exec.LookPath(name)
		return err == nil
	}
	if candidate := findInCustomPath(dir, sctx.Env, name); candidate != "" {
		return true
	}
	_, ok := envValue(sctx.Env, "PATH")
	if ok {
		return false
	}
	_, err := exec.LookPath(name)
	return err == nil
}

func hasExecutablePathSeparator(name string) bool {
	return strings.ContainsRune(name, filepath.Separator) || (filepath.Separator != '/' && strings.ContainsRune(name, '/'))
}

// stepAuthConfigured checks whether the provider CLI is authenticated,
// using sctx.Env to resolve the binary and pass environment variables.
func stepAuthConfigured(sctx *pipeline.StepContext, provider scm.Provider) bool {
	args := provider.AuthCheckCommand()
	if len(args) == 0 {
		return false
	}
	dir, err := providerDir(sctx)
	if err != nil {
		return false
	}
	return stepCmdIn(sctx, sctx.Ctx, dir, args[0], args[1:]...).Run() == nil
}

// runStepShellCommand runs one command the repository's config names, through
// the machine's command_launcher when there is one. Every such command starts
// here.
func runStepShellCommand(sctx *pipeline.StepContext, cmdStr string) (string, int, error) {
	run := launcher.Run{Dir: sctx.WorkDir, Path: sctx.Config.CommandLauncher}
	return runShellCommandWithProcessEnv(sctx.Ctx, sctx.WorkDir, stepEnvironment(sctx), run, cmdStr)
}

// runShellCommandWithProcessEnv runs a shell command and returns its
// stdout+stderr and exit code. A non-zero exit code is not an error: the error
// is for a command that could not be started, a *launcher.RefusedError among
// them.
func runShellCommandWithProcessEnv(ctx context.Context, dir string, env []string, run launcher.Run, cmdStr string) (string, int, error) {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd.exe", "/c", cmdStr)
	} else {
		cmd = exec.CommandContext(ctx, "sh", "-c", shellenv.OwnOOMScoreScript(cmdStr))
	}
	shellenv.ConfigureCooperativeShellCommand(cmd)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = env
	}
	if err := run.Wrap(cmd); err != nil {
		return "", -1, err
	}
	out, err := shellenv.CombinedOutputShellCommand(cmd)
	// A launcher's refusal is an exit code too, so it is read first.
	var refused *launcher.RefusedError
	if refusal := run.Refusal(cmd, err, string(out)); errors.As(refusal, &refused) {
		return string(out), -1, refusal
	}
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return string(out), ee.ExitCode(), nil
		}
		return string(out), -1, fmt.Errorf("run command %q: %w", cmdStr, err)
	}
	return string(out), 0, nil
}
