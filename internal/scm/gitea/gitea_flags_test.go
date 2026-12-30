package gitea

import (
	"context"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/scm"
)

// Every tea call names its login and, where tea api does not carry it in the
// endpoint, its repository, so that no call takes either from the directory it
// starts in.
func TestEveryTeaCallNamesItsLoginAndRepository(t *testing.T) {
	t.Parallel()

	answers := giteaTestCmdFactory(map[string]giteaTestResponse{
		"tea api --login work /user": {stdout: `{"login":"someuser"}`},
		"tea pulls list --repo owner/repo --login work --fields index,title,state,url,head,base --output json": {
			stdout: `[{"index":"7","head":"feature/x","base":"main","url":"https://gitea.example.com/owner/repo/pulls/7"}]`,
		},
		"tea pulls create --repo owner/repo --login work --head feature/x --base main --title t --description b": {},
		"tea pulls edit 7 --repo owner/repo --login work --title t --description b":                              {},
		"tea api --login work --method PATCH --field base=main /repos/owner/repo/pulls/7":                        {},
		"tea api --login work /repos/owner/repo/pulls/7":                                                         {stdout: `{"number":7,"title":"t","body":"b"}`},
		"tea pulls 7 --repo owner/repo --login work --output json": {
			stdout: `{"index":7,"state":"open","head":"feature/x","headSha":"abc123"}`,
		},
		"tea actions runs list --repo owner/repo --login work --branch feature/x --output json": {
			stdout: `[{"id":"10","branch":"feature/x"}]`,
		},
		"tea api --login work /repos/owner/repo/actions/runs/10/jobs": {
			stdout: `{"jobs":[{"id":11,"name":"build","status":"completed","conclusion":"failure","head_sha":"abc123"}]}`,
		},
		"tea actions runs logs 10 --job 11 --repo owner/repo --login work": {stdout: "boom"},
	})

	var calls [][]string
	host := New(func(ctx context.Context, name string, args ...string) *exec.Cmd {
		calls = append(calls, append([]string{name}, args...))
		return answers(ctx, name, args...)
	}, func() bool { return true }, "gitea.example.com", "work", "owner/repo")

	ctx := context.Background()
	pr := &scm.PR{Number: "7"}
	content := scm.PRContent{Title: "t", Body: "b"}
	methods := []struct {
		name string
		call func() error
	}{
		{"Available", func() error { return host.Available(ctx) }},
		{"FindPR", func() error { _, err := host.FindPR(ctx, "feature/x", "main"); return err }},
		{"CreatePR", func() error { _, err := host.CreatePR(ctx, "feature/x", "main", content); return err }},
		{"UpdatePR", func() error { _, err := host.UpdatePR(ctx, pr, content); return err }},
		{"SetPRBaseBranch", func() error { return host.SetPRBaseBranch(ctx, pr, "main") }},
		{"GetPRContent", func() error { _, err := host.GetPRContent(ctx, pr); return err }},
		{"GetPRState", func() error { _, err := host.GetPRState(ctx, pr); return err }},
		{"GetChecks", func() error { _, err := host.GetChecks(ctx, pr); return err }},
		{"FetchFailedCheckLogs", func() error {
			_, err := host.FetchFailedCheckLogs(ctx, pr, "feature/x", "abc123", []string{"build"})
			return err
		}},
	}
	for _, method := range methods {
		before := len(calls)
		if err := method.call(); err != nil {
			t.Fatalf("%s() error = %v", method.name, err)
		}
		if len(calls) == before {
			t.Fatalf("%s() started no tea", method.name)
		}
	}

	flag := func(call []string, name, value string) bool {
		i := slices.Index(call, name)
		return i >= 0 && i+1 < len(call) && call[i+1] == value
	}
	for _, call := range calls {
		if !flag(call, "--login", "work") {
			t.Errorf("call without --login: %s", strings.Join(call, " "))
		}
		if call[1] != "api" && !flag(call, "--repo", "owner/repo") {
			t.Errorf("call without --repo: %s", strings.Join(call, " "))
		}
	}
}
