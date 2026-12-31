package plan

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/roles"
)

type fakeHead struct{}

func (fakeHead) Head(context.Context, string) (string, error) { return "base", nil }

type fakeText struct{}

func (fakeText) IssueText(context.Context, issue.Snapshot) (string, error) { return "the issue", nil }

// run plans a new issue with agents that always answer answer, and returns the
// turns asked and what the job's update stores.
func run(t *testing.T, answer any) (*jobstest.Context, issue.Document) {
	t.Helper()
	raw, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	c := &jobstest.Context{Answer: func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) {
		return jobs.Reply{Result: raw, Session: "s1"}, nil
	}}
	cfg := &config.Config{Roles: map[string]config.RoleSpec{config.RolePlanner: {Profiles: []string{"two/c/low"}}}}
	j := New(func() *config.Config { return cfg }, func() string { return "main" }, nil, fakeHead{}, fakeText{}, nil)
	update, err := j.Run(t.Context(), c, issue.Snapshot{Issue: github.Issue{Number: 7, State: "open"}})
	if err != nil {
		t.Fatal(err)
	}
	var doc issue.Document
	if err := update.Apply(7, &doc); err != nil {
		t.Fatal(err)
	}
	return c, doc
}

func TestPlannerSplitRefusesMissingFirstPart(t *testing.T) {
	need := ledger.Need{
		Kind:    ledger.NeedSplit,
		Summary: "Extract the lease parser",
		State:   "Use the parser in the queue and expire leases.",
		Why:     "The parser can be tested and merged before the queue calls it.",
		Tools:   []string{},
	}

	c, doc := run(t, Result{Status: "stopped", Need: need})

	if len(c.Turns) != 2 {
		t.Fatalf("got %d calls, want a planner and a repair turn", len(c.Turns))
	}
	if !strings.Contains(c.Turns[1].Text, "what must contain 1 to 4000 characters") {
		t.Errorf("repair turn does not name the missing field:\n%s", c.Turns[1].Text)
	}
	last := doc.Ledger.Last()
	if last == nil || last.Outcome != ledger.OutcomeFailed || !last.Refused || last.Need != nil {
		t.Fatalf("invalid split recorded as %+v, want a refused result", last)
	}
}

func TestPlannerLengthDoesNotTriggerSplit(t *testing.T) {
	text := strings.Repeat("Extend the queue.\n", 500)

	_, doc := run(t, Result{DecisionOwners: roles.DecisionOwners{Change: new(roles.MechanicalChange), Owners: []roles.OwnerRow{}}, Status: "plan", Plan: text})

	got := doc.LatestPlan()
	if doc.Ledger.Last().Outcome != ledger.OutcomeDone || got == nil || got.Text != text {
		t.Fatalf("the long plan was not recorded: %+v", doc.Ledger.Attempts)
	}
}
