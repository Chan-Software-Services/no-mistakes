package cli

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/paths"
)

// serveSilentDaemon holds p's socket like a stuck daemon: it takes each
// connection and, of the health checks, answers only the first healthReplies.
// It answers every gate-context request and no shutdown request.
func serveSilentDaemon(t *testing.T, p *paths.Paths, healthReplies int32) {
	t.Helper()
	release := make(chan struct{})
	var asked atomic.Int32
	srv := ipc.NewServer()
	srv.Handle(ipc.MethodHealth, func(context.Context, json.RawMessage) (interface{}, error) {
		if asked.Add(1) > healthReplies {
			<-release
		}
		return &ipc.HealthResult{Status: "ok"}, nil
	})
	srv.Handle(ipc.MethodGateContext, func(context.Context, json.RawMessage) (interface{}, error) {
		return &ipc.GateContextResult{}, nil
	})
	srv.Handle(ipc.MethodShutdown, func(context.Context, json.RawMessage) (interface{}, error) {
		<-release
		return &ipc.ShutdownResult{OK: true}, nil
	})
	if err := srv.Listen(p.Socket()); err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.ServeReady() }()
	t.Cleanup(func() {
		close(release)
		srv.Close()
		<-served
	})
}

// setupRegisteredRepo is a test repo with a gate record and one pending run,
// entered as the working directory, with no daemon started.
func setupRegisteredRepo(t *testing.T) (*paths.Paths, string) {
	t.Helper()
	setupTestRepo(t)
	p := paths.WithRoot(os.Getenv("NM_HOME"))
	if err := p.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	root, err := git.FindGitRoot(".")
	if err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(p.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	repo, err := database.InsertRepo(root, "git@github.com:user/project.git", "main")
	if err != nil {
		t.Fatal(err)
	}
	run, err := database.InsertRun(repo.ID, "feature-a", "aaa111", "000")
	if err != nil {
		t.Fatal(err)
	}
	return p, run.ID
}

func TestViewsShowASilentDaemonAsNotAnswering(t *testing.T) {
	for _, view := range []string{"axi", "status", "doctor"} {
		t.Run(view, func(t *testing.T) {
			p, _ := setupRegisteredRepo(t)
			t.Setenv("NM_TEST_DAEMON_HEALTH_TIMEOUT", "100ms")
			serveSilentDaemon(t, p, 0)

			out, err := executeCmd(view)
			if err != nil || !strings.Contains(out, "not answering") {
				t.Fatalf("%s over a silent daemon: err=%v, want it shown as not answering\n%s", view, err, out)
			}
		})
	}
}

func TestPipelineControlIsRefusedOverASilentDaemon(t *testing.T) {
	for _, args := range [][]string{{"rerun"}, {"eject"}, {"axi", "abort"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			p, _ := setupRegisteredRepo(t)
			t.Setenv("NM_TEST_DAEMON_HEALTH_TIMEOUT", "100ms")
			serveSilentDaemon(t, p, 0)

			out, err := executeCmd(args...)
			if err == nil || !strings.Contains(err.Error(), "inspect daemon for gate execution context") || !ipc.IsUnanswered(err) {
				t.Fatalf("%v over a silent daemon: err=%v, want the gate guard's refusal\n%s", args, err, out)
			}
		})
	}
}

// The daemon answers the gate guard and then stops answering, so the database
// is not the last word on the run.
func TestAxiAbortRunSaysTheDaemonDidNotAnswer(t *testing.T) {
	p, runID := setupRegisteredRepo(t)
	// Long enough for the one reply to arrive on a loaded machine.
	t.Setenv("NM_TEST_DAEMON_HEALTH_TIMEOUT", "2s")
	serveSilentDaemon(t, p, 1)

	out, err := executeCmd("axi", "abort", "--run", runID)
	if err == nil || !strings.Contains(out, "abort run:") || !strings.Contains(out, "did not answer") {
		t.Fatalf("axi abort --run: err=%v, want it to say the daemon did not answer\n%s", err, out)
	}
}

// A silent daemon may still be the one that loaded the config, so it is what
// gets reported, not the broken file.
func TestAxiAnswerReportsASilentDaemonBeforeABrokenGlobalConfig(t *testing.T) {
	p, _ := setupRegisteredRepo(t)
	if err := os.WriteFile(p.ConfigFile(), []byte("agent: ["), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NM_TEST_DAEMON_HEALTH_TIMEOUT", "100ms")
	serveSilentDaemon(t, p, 0)

	out, err := executeCmd("axi", "answer", "--question", "q1", "--answer", "yes")
	if err == nil || !strings.Contains(out, "did not answer") {
		t.Fatalf("axi answer: err=%v, want it to say the daemon did not answer\n%s", err, out)
	}
}
