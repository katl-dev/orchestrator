package author_test

import (
	"encoding/json"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Reject running the turns after a replayed shell reload in the shell the new
// process started with, which lacks the tools the agent was told it has.
func TestReplayedReloadRestoresTheShell(t *testing.T) {
	cfg := &config.Config{Roles: map[string]config.RoleSpec{config.RoleResolver: {Profiles: []string{"two/c/low"}}}}
	m := &author.Mechanic{
		Config:    func() *config.Config { return cfg },
		Base:      func() string { return "base" },
		Git:       jobstest.UnchangedTree{},
		CanResume: func(string) bool { return true },
		Halt:      func() error { return nil },
	}
	c := &jobstest.Context{Answer: func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) {
		return jobs.Reply{Result: json.RawMessage(`{"status":"done"}`), Progress: &issue.RoundProgress{Max: 1, ReloadedResult: new("reloaded")}}, nil
	}}
	tree := &jobstest.Tree{}

	rec, _, err := m.Attempt(t.Context(), c, issue.Snapshot{Issue: github.Issue{Number: 7, State: "open"}}, tree, author.Task{
		Role:  config.RoleResolver,
		Check: func() (bool, string, error) { return true, "", nil },
	})

	if err != nil || rec.Outcome != ledger.OutcomeDone {
		t.Fatalf("attempt = %+v, %v", rec, err)
	}
	if len(tree.Staged) != 1 || !tree.Staged[0] {
		t.Errorf("shell loads = %v, want the tree the next commit would hold", tree.Staged)
	}
}
