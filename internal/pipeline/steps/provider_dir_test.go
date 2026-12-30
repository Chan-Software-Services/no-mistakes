package steps

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/scm"
)

// recordProviderCLIs puts a fake of every provider CLI on the PATH of the
// returned step environment, and one at tools/forgejo-axi under workDir. Each
// notes the directory it was started in. The returned function reads those
// back and forgets them.
func recordProviderCLIs(t *testing.T, workDir string) (env []string, dirs func() []string) {
	t.Helper()
	binDir := t.TempDir()
	log := filepath.Join(t.TempDir(), "dirs")
	script := []byte("#!/bin/sh\npwd -P >> '" + log + "'\n")
	paths := []string{filepath.Join(workDir, "tools", "forgejo-axi")}
	for _, name := range []string{"gh", "glab", "az", "forgejo-axi", "tea"} {
		paths = append(paths, filepath.Join(binDir, name))
	}
	for _, path := range paths {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, script, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env = []string{"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH")}
	return env, func() []string {
		t.Helper()
		data, err := os.ReadFile(log)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(log); err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
}

// filesGate is a gate that keeps its refs as files, with origin as its origin
// unless that is empty.
func filesGate(t *testing.T, origin string) string {
	t.Helper()
	t.Setenv("GIT_DEFAULT_REF_FORMAT", "files")
	gate := filepath.Join(t.TempDir(), "gate.git")
	gitCmd(t, filepath.Dir(gate), "init", "--bare", filepath.Base(gate))
	if origin != "" {
		gitCmd(t, gate, "remote", "add", "origin", origin)
	}
	return gate
}

func TestProviderCLIs_StartWhereTheGateAndTheLauncherSay(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake provider CLIs are shell scripts")
	}
	configHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(configHome, "tea"), 0o755); err != nil {
		t.Fatal(err)
	}
	logins := "logins:\n- name: work\n  url: https://gitea.example.com\n"
	if err := os.WriteFile(filepath.Join(configHome, "tea", "config.yml"), []byte(logins), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("FORGEJO_BASE_URL", "")

	providers := []struct {
		provider scm.Provider
		upstream string
	}{
		{scm.ProviderGitHub, "https://github.com/owner/repo.git"},
		{scm.ProviderGitLab, "https://gitlab.com/owner/repo.git"},
		{scm.ProviderAzureDevOps, "https://dev.azure.com/org/project/_git/repo"},
		{scm.ProviderForgejo, "https://forgejo.example.com/owner/repo.git"},
		{scm.ProviderGitea, "https://gitea.example.com/owner/repo.git"},
	}
	for _, tc := range []struct {
		name       string
		reftable   bool
		launcher   string
		inForgeDir bool
	}{
		{name: "reftable gate", reftable: true, inForgeDir: true},
		{name: "reftable gate with a launcher", reftable: true, launcher: "/opt/launch", inForgeDir: true},
		{name: "files gate with a launcher", launcher: "/opt/launch", inForgeDir: true},
		{name: "files gate without a launcher"},
		{name: "no gate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGateRunFixture(t)
			gate := f.gate
			switch {
			case tc.name == "no gate":
				gate = ""
			case !tc.reftable:
				gate = filesGate(t, f.upstream)
			default:
				if _, err := os.Stat(filepath.Join(gate, "reftable")); err != nil {
					t.Skip("this git cannot make a reftable gate")
				}
			}
			startDir := f.workDir
			if tc.inForgeDir {
				startDir = filepath.Join(gate, "no-mistakes-forge")
			}
			env, dirs := recordProviderCLIs(t, f.workDir)
			checkDirs := func(t *testing.T, what string) {
				t.Helper()
				got := dirs()
				if len(got) == 0 {
					t.Errorf("%s started no CLI", what)
					return
				}
				want, err := filepath.EvalSymlinks(startDir)
				if err != nil {
					t.Errorf("%s: %v", what, err)
					return
				}
				for _, dir := range got {
					if dir != want {
						t.Errorf("%s started a CLI in %s, want %s", what, dir, want)
					}
				}
			}
			for _, p := range providers {
				t.Run(string(p.provider), func(t *testing.T) {
					sctx := newTestContextWithDBRecords(t, &mockAgent{name: "test"}, f.workDir, f.baseSHA, f.headSHA, config.Commands{})
					sctx.GateDir = gate
					sctx.Repo.UpstreamURL = p.upstream
					sctx.Config.CommandLauncher = tc.launcher
					sctx.Env = env

					host, reason := buildHost(sctx, p.provider)
					if host == nil {
						t.Fatalf("no host: %s", reason)
					}
					// The fakes print nothing, so the calls themselves fail.
					_ = host.Available(context.Background())
					_, _ = host.FindPR(context.Background(), "feature", "main")
					checkDirs(t, "the host")
					stepAuthConfigured(sctx, p.provider)
					checkDirs(t, "the auth check")
				})
			}
			t.Run("relative forgejo_axi_path", func(t *testing.T) {
				sctx := newTestContextWithDBRecords(t, &mockAgent{name: "test"}, f.workDir, f.baseSHA, f.headSHA, config.Commands{})
				sctx.GateDir = gate
				sctx.Repo.UpstreamURL = "https://forgejo.example.com/owner/repo.git"
				sctx.Config.CommandLauncher = tc.launcher
				sctx.Config.ForgejoAXIPath = "tools/forgejo-axi"
				sctx.Env = env

				host, reason := buildHost(sctx, scm.ProviderForgejo)
				if host == nil {
					t.Fatalf("no host: %s", reason)
				}
				err := host.Available(context.Background())
				if !tc.inForgeDir {
					checkDirs(t, "the host")
					return
				}
				if got := dirs(); len(got) != 0 {
					t.Errorf("the worktree's CLI started in %v", got)
				}
				if err == nil || !strings.Contains(err.Error(), "not found") {
					t.Errorf("availability = %v, want the CLI not found", err)
				}
			})
		})
	}
}

func TestBuildHost_GivesWhyThereIsNoDirectoryForTheCLI(t *testing.T) {
	f := newGateRunFixture(t)
	sctx := newTestContextWithDBRecords(t, &mockAgent{name: "test"}, f.workDir, f.baseSHA, f.headSHA, config.Commands{})
	sctx.GateDir = filesGate(t, "")
	sctx.Repo.UpstreamURL = "https://github.com/owner/repo.git"
	sctx.Config.CommandLauncher = "/opt/launch"

	host, reason := buildHost(sctx, scm.ProviderGitHub)
	if host != nil || !strings.Contains(reason, "origin") {
		t.Errorf("host = %v, reason = %q, want no host and the gate's missing origin", host, reason)
	}
}
