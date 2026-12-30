package epicsplit_test

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/epicsplit"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/roles"
)

// Reject asking the Designer on the role's instructions or the attempt's
// timeout in place of the split template's.
func TestEpicGroupingAsksOnTheSplitTemplate(t *testing.T) {
	template, err := roles.Load("designer-split")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Roles: map[string]config.RoleSpec{config.RoleDesigner: {Profiles: []string{"two/c/low"}}}}
	cfg.Limits.AttemptTimeout.Duration = 100 * template.Limits.TurnRuntime
	j := epicsplit.New(func() *config.Config { return cfg }, func() string { return "main" })
	c := &jobstest.Context{Answer: func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) {
		return jobs.Reply{Outcome: ledger.OutcomeFailed}, nil
	}}
	if _, err := j.Run(t.Context(), c, issue.Snapshot{EpicSplit: &issue.EpicSplit{Brief: "group"}}); err != nil {
		t.Fatal(err)
	}
	if len(c.Turns) != 1 {
		t.Fatalf("turns = %d", len(c.Turns))
	}
	turn := c.Turns[0]
	if turn.Instructions == nil || !strings.Contains(turn.Instructions.Text, "epic split mode") ||
		turn.Timeout != template.Limits.TurnRuntime || template.Limits.TurnRuntime <= 0 {
		t.Errorf("instructions = %+v, timeout = %v", turn.Instructions, turn.Timeout)
	}
}
