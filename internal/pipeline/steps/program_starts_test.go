package steps

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// programStart is one place in the source that starts a program, or calls a
// function that starts what it is given.
type programStart struct {
	file     string // below internal/, with slashes
	function string // a method as Type.name
}

// listedStarts are the functions that may start a program. A command the
// repository's config names starts only through runStepShellCommand, which
// takes the machine's command_launcher: before adding an entry, make sure the
// program it starts is not such a command.
var listedStarts = []programStart{
	// A command the repository's config names, and the runner it goes through.
	{"pipeline/steps/common_exec.go", "runStepShellCommand"},
	{"pipeline/steps/common_exec.go", "runShellCommandWithProcessEnv"},
	// The gate's own git, forge tools and auth checks in the steps.
	{"pipeline/steps/common_exec.go", "stepCmd"},
	{"pipeline/steps/common_exec.go", "stepCmdIn"},
	{"pipeline/steps/common_exec.go", "stepGitRunRawIn"},
	{"pipeline/steps/common_exec.go", "stepAuthConfigured"},
	{"pipeline/steps/host.go", "buildHost"},
	// Agents.
	{"agent/acpx.go", "acpxAgent.runOnce"},
	{"agent/antigravity.go", "antigravityAgent.runOnce"},
	{"agent/claude.go", "claudeAgent.runOnce"},
	{"agent/codex.go", "codexAgent.runOnce"},
	{"agent/copilot.go", "copilotAgent.runOnce"},
	{"agent/grok.go", "grokAgent.runOnce"},
	{"agent/opencode_http.go", "opencodeAgent.detectV2"},
	{"agent/pi.go", "piAgent.runOnce"},
	{"agent/server.go", "startServerWithOptions"},
	{"config/config.go", "probeRovoDevSupport"},
	// git and forge tools the program runs for itself.
	{"eval/objects.go", "Store.storeCaseObjects"},
	{"gate/forklayout.go", "resolveForkParent"},
	{"git/git.go", "FindGitRoot"},
	{"git/git.go", "FindMainRepoRoot"},
	{"git/git.go", "IsDetachedHEAD"},
	{"git/git.go", "RefExists"},
	{"git/git.go", "initBare"},
	{"git/git.go", "runInDirWithEnvAndInputRaw"},
	{"intent/paths.go", "gitOutput"},
	{"scm/scm.go", "AuthConfigured"},
	{"scm/scm.go", "lookupSSHHostname"},
	// The daemon, its processes, containers and the machine's own tools.
	{"cli/doctor.go", "doctorForgeProfiles"},
	{"cli/doctor.go", "newDoctorCmd"},
	{"cli/lifecycle_log.go", "parentCommandLine"},
	{"daemon/bootstrap_capture.go", "startBootstrapCapture"},
	{"daemon/proc_unix.go", "listDaemonProcesses"},
	{"daemon/proc_unix.go", "processStartTimeCommand"},
	{"daemon/proc_unix.go", "processStateCommand"},
	{"daemon/proc_windows.go", "listDaemonProcesses"},
	{"daemon/recover_servers_windows.go", "taskkillProcessTree"},
	{"daemon/selfexec.go", "startDetachedDaemon"},
	{"daemon/service_render.go", "runServiceCommand"},
	{"dockerreap/dockerreap.go", "DockerCLI"},
	{"gatecontext/process_unix.go", "processParentPID"},
	{"procreap/proc_unix.go", "listProcesses"},
	{"procreap/proc_unix.go", "lsofCWDs"},
	{"shellenv/console_interrupt_windows.go", "runWindowsCooperativeCommand"},
	{"shellenv/shell_command_windows.go", "forceKillShellCommand"},
	{"shellenv/shellenv.go", "defaultShellCommandOutput"},
	{"tui/commands.go", "runBrowserCommand"},
	{"update/background.go", "defaultSpawnBackground"},
	{"update/daemon.go", "executablePathForPID"},
	{"update/quarantine_darwin.go", "removeQuarantine"},
	// Test support, built into no release.
	{"e2e/harness.go", "Harness.RunInDirWithEnv"},
	{"e2e/harness.go", "Harness.runGit"},
	{"e2e/harness.go", "Harness.shutdown"},
	{"e2e/harness.go", "buildBinaries"},
	{"e2edaemon/process_unix.go", "FindDaemonsForRoot"},
	{"e2edaemon/process_unix.go", "processAliveOS"},
	{"e2edaemon/process_unix.go", "processCommandLine"},
	{"e2edaemon/process_windows.go", "terminateProcessTree"},
	{"e2edaemon/reaper.go", "tryDaemonStop"},
	{"pipeline/fakecli/main.go", "fakeGitForward"},
	{"pipeline/fakecli/main.go", "fakeGitInterveningPushPassthroughHandler"},
	{"pipeline/fakecli/main.go", "fakeGitMoveHeadPassthroughHandler"},
	{"pipeline/fakecli/main.go", "fakeGitRequireNonInteractiveEnvHandler"},
	{"pipeline/fakecli/main.go", "fakeGitResetAfterCommitPassthroughHandler"},
	{"pipeline/fakecli/main.go", "fakePRHeadSHA"},
	{"pipeline/steps/internal/stepstest/helpers.go", "GitCmd"},
	{"pipeline/steps/internal/stepstest/helpers.go", "Init"},
	{"pipeline/steps/internal/stepstest/helpers.go", "NewTestContext"},
	{"pipeline/steps/internal/stepstest/helpers.go", "RunGitDirect"},
	{"pipeline/steps/internal/stepstest/helpers.go", "makeGitRepoTemplate"},
	{"shellenv/memscopetest/memscopetest_linux.go", "RequireDelegatedMemoryLimit"},
	{"testgit/maintenance.go", "TurnOffRepoAutoMaintenance"},
	{"testhome/testhome.go", "pinGoVars"},
}

// programStartUses returns each use in one source file of the ways to start a
// program, with what is used.
func programStartUses(t *testing.T, file string, src []byte) map[programStart][]string {
	t.Helper()
	parsed, err := parser.ParseFile(token.NewFileSet(), file, src, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Standard-library and shellenv functions that start a program, by import
	// path.
	const shellenvPath = "github.com/kunchenguid/no-mistakes/internal/shellenv"
	imported := map[string][]string{
		"os":         {"StartProcess"},
		"os/exec":    {"Command", "CommandContext", "Cmd"},
		shellenvPath: {"CombinedOutputShellCommand"},
	}
	// The same ways under the names their own package calls them by.
	local := map[string][]string{
		"pipeline/steps": {"stepCmd", "stepCmdIn", "runShellCommandWithProcessEnv"},
		"shellenv":       {"CombinedOutputShellCommand"},
	}[path.Dir(file)]

	uses := map[programStart][]string{}
	imports := map[string]string{}
	for _, spec := range parsed.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			t.Fatal(err)
		}
		name := path.Base(importPath)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		if _, watched := imported[importPath]; watched && name == "." {
			at := programStart{file: file}
			uses[at] = append(uses[at], "dot import of "+importPath)
		}
		imports[name] = importPath
	}

	// selected names what a selector uses when it is one of the watched
	// functions or types of an imported package.
	selected := func(expr ast.Expr) (string, bool) {
		selector, ok := expr.(*ast.SelectorExpr)
		if !ok {
			return "", false
		}
		pkg, ok := selector.X.(*ast.Ident)
		if !ok || pkg.Obj != nil || !slices.Contains(imported[imports[pkg.Name]], selector.Sel.Name) {
			return "", false
		}
		return path.Base(imports[pkg.Name]) + "." + selector.Sel.Name, true
	}

	inspect := func(function string, node ast.Node) {
		at := programStart{file: file, function: function}
		var visit func(ast.Node) bool
		visit = func(node ast.Node) bool {
			switch node := node.(type) {
			case *ast.CompositeLit:
				if name, ok := selected(node.Type); ok {
					uses[at] = append(uses[at], name+"{}")
				}
			case *ast.SelectorExpr:
				// exec.Cmd as a type starts nothing; only its literal does.
				if name, ok := selected(node); ok && name != "exec.Cmd" {
					uses[at] = append(uses[at], name)
				}
				ast.Inspect(node.X, visit)
				return false
			case *ast.Ident:
				if slices.Contains(local, node.Name) {
					uses[at] = append(uses[at], node.Name)
				}
			}
			return true
		}
		ast.Inspect(node, visit)
	}

	for _, decl := range parsed.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			name := decl.Name.Name
			if decl.Recv != nil {
				receiver := decl.Recv.List[0].Type
				if star, ok := receiver.(*ast.StarExpr); ok {
					receiver = star.X
				}
				if ident, ok := receiver.(*ast.Ident); ok {
					name = ident.Name + "." + name
				}
			}
			if decl.Body != nil {
				inspect(name, decl.Body)
			}
		case *ast.GenDecl:
			for _, spec := range decl.Specs {
				value, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for _, expr := range value.Values {
					inspect(value.Names[0].Name, expr)
				}
			}
		}
	}
	return uses
}

// shellRunner is the only function that may use
// runShellCommandWithProcessEnv, which starts a command with whatever
// launcher.Run it is given: listing a function for a start of its own does not
// allow it this one.
var shellRunner = programStart{"pipeline/steps/common_exec.go", "runStepShellCommand"}

// unlistedStarts names each use of a way to start a program that stands in a
// function not allowed it.
func unlistedStarts(uses map[programStart][]string) []string {
	var found []string
	for at, what := range uses {
		for _, use := range what {
			allowed := slices.Contains(listedStarts, at)
			if use == "runShellCommandWithProcessEnv" {
				allowed = at == shellRunner
			}
			if !allowed {
				found = append(found, at.file+": "+at.function+" uses "+use)
			}
		}
	}
	slices.Sort(found)
	return found
}

func TestOnlyListedFunctionsStartPrograms(t *testing.T) {
	t.Parallel()

	t.Run("the source below internal/", func(t *testing.T) {
		t.Parallel()
		internal := filepath.Join("..", "..")
		uses := map[programStart][]string{}
		err := filepath.WalkDir(internal, func(file string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(file, ".go") || strings.HasSuffix(file, "_test.go") {
				return nil
			}
			src, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			below, err := filepath.Rel(internal, file)
			if err != nil {
				return err
			}
			for at, what := range programStartUses(t, filepath.ToSlash(below), src) {
				uses[at] = append(uses[at], what...)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		for _, found := range unlistedStarts(uses) {
			t.Errorf("%s: a program the repository's config names must start through runStepShellCommand; list any other in listedStarts", found)
		}
		for _, listed := range listedStarts {
			if len(uses[listed]) == 0 {
				t.Errorf("listedStarts names %s in %s, which starts no program", listed.function, listed.file)
			}
		}
	})

	for _, tc := range []struct {
		name, file, src, want string
	}{
		{
			name: "a shell started in the daemon",
			file: "daemon/planted.go",
			src: `package daemon

import "os/exec"

func startShell() error { return exec.Command("sh", "-c", "true").Run() }
`,
			want: "daemon/planted.go: startShell uses exec.Command",
		},
		{
			name: "a shell command run without the machine's launcher",
			file: "pipeline/steps/planted.go",
			src: `package steps

import (
	"context"

	"github.com/kunchenguid/no-mistakes/internal/launcher"
)

func skipTheLauncher(ctx context.Context) {
	runShellCommandWithProcessEnv(ctx, ".", nil, launcher.Run{}, "true")
}
`,
			want: "pipeline/steps/planted.go: skipTheLauncher uses runShellCommandWithProcessEnv",
		},
		{
			name: "a shell command run without the launcher by a function listed for another start",
			file: "pipeline/steps/host.go",
			src: `package steps

import (
	"context"

	"github.com/kunchenguid/no-mistakes/internal/launcher"
)

func buildHost(ctx context.Context) {
	runShellCommandWithProcessEnv(ctx, ".", nil, launcher.Run{}, "true")
}
`,
			want: "pipeline/steps/host.go: buildHost uses runShellCommandWithProcessEnv",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			found := unlistedStarts(programStartUses(t, tc.file, []byte(tc.src)))
			if !slices.Equal(found, []string{tc.want}) {
				t.Errorf("unlisted starts = %q, want %q", found, tc.want)
			}
		})
	}
}
