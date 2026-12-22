package testhome

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The paths name nothing on disk, so they are measured as written.
func TestSocketBase(t *testing.T) {
	// 53 bytes: the longest base a socket still fits under.
	longest := "/nonexistent/" + strings.Repeat("a", 40)
	for _, tc := range []struct {
		name, goos, tmp, want string
	}{
		{"a run's own directory", "linux", "/tmp/agent-team-T974/team-checks.abc123/tmp", "/tmp/agent-team-T974/team-checks.abc123/tmp"},
		{"the longest path that fits", "linux", longest, longest},
		{"one byte more", "linux", longest + "a", "/tmp"},
		{"macOS's resolved default TMPDIR", "darwin", "/private/var/folders/zz/" + strings.Repeat("z", 30) + "/T", "/tmp"},
		{"a macOS run's own directory", "darwin", "/private/tmp/agent-team-T974/team-checks.abc123/tmp", "/private/tmp/agent-team-T974/team-checks.abc123/tmp"},
		{"Windows with a long one", "windows", longest + strings.Repeat("a", 60), longest + strings.Repeat("a", 60)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := socketBase(tc.goos, tc.tmp); got != tc.want {
				t.Errorf("socketBase(%q, %q) = %q, want %q", tc.goos, tc.tmp, got, tc.want)
			}
		})
	}
}

// A daemon may bind the resolved path, so a short link to a long directory is
// too long. The links are named relative to their directory, which keeps them
// short whatever TMPDIR the run has.
func TestSocketBaseMeasuresTheResolvedPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symbolic links, and Windows paths are not measured")
	}
	dir := t.TempDir()
	long := filepath.Join(dir, strings.Repeat("l", 60))
	for _, err := range []error{
		os.Mkdir(long, 0o700),
		os.Mkdir(filepath.Join(dir, "short"), 0o700),
		os.Symlink(long, filepath.Join(dir, "to-long")),
		os.Symlink("short", filepath.Join(dir, "to-short")),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)

	if got := socketBase("linux", "to-long"); got != "/tmp" {
		t.Errorf("socketBase of a short link to a long directory = %q, want /tmp", got)
	}
	// The path comes back as given, not resolved.
	if got := socketBase("linux", "to-short"); got != "to-short" {
		t.Errorf("socketBase of a short link to a short directory = %q, want the link", got)
	}
}
