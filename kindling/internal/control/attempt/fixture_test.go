package attempt_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt/attempttest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	err := gitwstest.IsolateGit()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	remove, err := attempttest.InstallTools()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer remove()
	return m.Run()
}

type fixture struct {
	repo    *gitwstest.Repo
	cfg     *config.Config
	slots   *sched.Scheduler // one slot, free
	harness *harness
	runner  *attempt.Runner
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	t.Parallel()
	repo := gitwstest.NewRepo(t)
	repo.Commit("main", map[string]string{"flake.lock": "{\"version\":7}\n"}, "fixture lock")
	ca := filepath.Join(t.TempDir(), "ca")
	if err := os.WriteFile(ca, []byte("fixture trust roots\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f := &fixture{
		repo:    repo,
		harness: &harness{},
		slots:   sched.New(sched.Options{Slots: 1, Order: byNumber{}}),
		cfg: &config.Config{
			StateDir: repo.State,
			Models:   map[string]config.Model{"two/c": {ID: "c"}},
			Limits:   config.Limits{AttemptTimeout: config.Duration{Duration: time.Minute}},
			Commands: config.Commands{Check: []string{"bash", "-ec", ":"}},
		},
	}
	f.runner = &attempt.Runner{
		Config:    func() *config.Config { return f.cfg },
		Workspace: repo.WS,
		Harnesses: map[string]agent.Harness{"two": f.harness},
		Slots:     f.slots,
		Launches:  func(int) attempt.Ledger { return launches{} },
		Machines:  machines{},
		ResultSchema: func(*config.Config, string, json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{}`), nil
		},
		Tracker:    func() *agent.MCPServer { return nil },
		CA:         func() string { return ca },
		DefaultRef: func() string { return "origin/main" },
		Log:        slog.New(slog.DiscardHandler),
	}
	return f
}

// checkout fetches what the test committed and checks out the default branch
// for issue 7.
func (f *fixture) checkout(t *testing.T) string {
	t.Helper()
	f.repo.Fetch()
	work, err := f.repo.WS.Checkout(t.Context(), 7, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	return work
}

type byNumber struct{}

func (byNumber) Before(a, b int) bool { return a < b }

func (byNumber) Urgent(int) bool { return false }

// launches admits every launch and keeps none.
type launches struct{}

func (launches) Admit(time.Time, config.Limits, bool) error { return nil }

func (launches) Grant(ledger.Attempt, config.Limits, jobs.GrantFacts) error { return nil }

func (launches) Holds(time.Time) bool { return false }

func (launches) Save(ledger.Attempt, json.RawMessage) error { return nil }

type machines struct{}

func (machines) RecordMachine(any) (string, error) { return "machine", nil }

// harness runs a script for each turn and reports the result `{}` if the
// script succeeds. It can resume a session and names none. A line "compact" that
// the script prints is a compaction.
type harness struct {
	mu      sync.Mutex
	scripts []string // of the turns in order; a turn past them runs none
	runs    int
}

func (*harness) Name() string                     { return "two" }
func (*harness) Capabilities() agent.Capabilities { return agent.Capabilities{Resume: true} }

func (h *harness) Prepare(agent.Spec) (agent.Launch, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var script string
	if h.runs < len(h.scripts) {
		script = h.scripts[h.runs]
	}
	h.runs++
	return agent.Launch{Argv: []string{"bash", "-ec", script + "\necho ok"}}, nil
}

// Decode emits each compaction as the script reports it, so that a limit can
// stop the turn.
func (*harness) Decode(stream io.Reader, emit func(agent.Event) error) error {
	lines := bufio.NewScanner(stream)
	succeeded := false
	for lines.Scan() {
		succeeded = succeeded || lines.Text() == "ok"
		if lines.Text() == "compact" {
			if err := emit(agent.Event{Kind: agent.EventCompaction}); err != nil {
				return err
			}
		}
	}
	if err := lines.Err(); err != nil || !succeeded {
		return err
	}
	if err := emit(agent.Event{Kind: agent.EventResult, Result: json.RawMessage(`{}`)}); err != nil {
		return err
	}
	return emit(agent.Event{Kind: agent.EventEnd})
}

func write(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// waitFor waits for a command to create path.
func waitFor(ctx context.Context, t *testing.T, path string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", path)
		case <-time.After(5 * time.Millisecond):
		}
	}
}
