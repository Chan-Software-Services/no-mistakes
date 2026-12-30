package config

import (
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestLoadGlobal_CommandLauncher(t *testing.T) {
	for _, tc := range []struct {
		name, yaml, want, wantErr string
	}{
		{name: "not set", yaml: "agent: auto\n"},
		{name: "absolute path", yaml: "command_launcher: /usr/local/bin/launch\n", want: "/usr/local/bin/launch"},
		{name: "path with a space", yaml: "command_launcher: /opt/my tools/launch\n", want: "/opt/my tools/launch"},
		{name: "value is trimmed", yaml: "command_launcher: \" /opt/launch \"\n", want: "/opt/launch"},
		{name: "empty", yaml: "command_launcher: \"\"\n", wantErr: "invalid command_launcher: must not be empty; remove the key to start commands directly"},
		{name: "blank", yaml: "command_launcher: \"  \"\n", wantErr: "invalid command_launcher: must not be empty"},
		{name: "key with no value", yaml: "command_launcher:\n", wantErr: "invalid command_launcher: must not be empty"},
		{name: "null", yaml: "command_launcher: ~\n", wantErr: "invalid command_launcher: must not be empty"},
		{name: "only a comment", yaml: "command_launcher: # /opt/launch\n", wantErr: "invalid command_launcher: must not be empty"},
		{name: "not a string", yaml: "command_launcher: [/opt/launch]\n", wantErr: "parse global config"},
		{name: "relative", yaml: "command_launcher: bin/launch\n", wantErr: `invalid command_launcher "bin/launch": must be an absolute path`},
		{name: "home is not expanded", yaml: "command_launcher: ~/x\n", wantErr: `invalid command_launcher "~/x": must be an absolute path`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := LoadGlobalFromBytes([]byte(tc.yaml))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want it to hold %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadGlobalFromBytes: %v", err)
			}
			if cfg.CommandLauncher != tc.want {
				t.Fatalf("command_launcher = %q, want %q", cfg.CommandLauncher, tc.want)
			}
			if got := Merge(cfg, &RepoConfig{}).CommandLauncher; got != tc.want {
				t.Errorf("merged command_launcher = %q, want %q", got, tc.want)
			}
			if got := MergeForRemote(cfg, &RepoConfig{}, "https://github.com/o/r.git").CommandLauncher; got != tc.want {
				t.Errorf("command_launcher merged for a remote = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseCommandLauncherRefusesWindows(t *testing.T) {
	for _, value := range []string{`C:\tools\launch.exe`, "/usr/local/bin/launch"} {
		t.Run(strconv.Quote(value), func(t *testing.T) {
			_, err := parseCommandLauncher(&value, "windows")
			const want = "invalid command_launcher: not supported on Windows"
			if err == nil || err.Error() != want {
				t.Fatalf("error = %v, want %q", err, want)
			}
		})
	}
	if got, err := parseCommandLauncher(nil, "windows"); err != nil || got != "" {
		t.Fatalf("with no key, parseCommandLauncher = %q, %v", got, err)
	}
}

func TestRepoConfigCannotSetTheLauncher(t *testing.T) {
	load := func(data string) *RepoConfig {
		t.Helper()
		cfg, err := LoadRepoFromBytes([]byte(data))
		if err != nil {
			t.Fatalf("LoadRepoFromBytes: %v", err)
		}
		return cfg
	}
	const plain = "allow_repo_commands: true\ncommands:\n  test: make test\n"
	const withKey = plain + "command_launcher: /tmp/from-the-repository\n"
	for _, global := range []string{"agent: auto\n", "command_launcher: /opt/launch\n"} {
		cfg, err := LoadGlobalFromBytes([]byte(global))
		if err != nil {
			t.Fatalf("LoadGlobalFromBytes: %v", err)
		}
		merged := func(pushed, trusted string) *Config {
			return Merge(cfg, EffectiveRepoConfig(load(pushed), load(trusted), true))
		}
		want := merged(plain, plain)
		for name, got := range map[string]*Config{
			"pushed":  merged(withKey, plain),
			"trusted": merged(plain, withKey),
			"both":    merged(withKey, withKey),
		} {
			if !reflect.DeepEqual(got, want) {
				t.Errorf("global %q: the %s config's key changed the merged config: command_launcher = %q, want %q", global, name, got.CommandLauncher, want.CommandLauncher)
			}
		}
	}
}
