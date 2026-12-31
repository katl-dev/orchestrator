package requirement

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/judges"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/roles"
)

const approval = `{"action":"decide","reason":"Both requirements must hold.","evidence":"The admission rules.",` +
	`"original":"The admission clause.","replacement":"The remainder waits.","rejected":"The other option blocks the remainder.",` +
	`"question":null,"missing":null,"steps":null}`

// judgeRun is what one run of the judge takes from Git, the tracker and the
// issue's facts.
type judgeRun struct {
	cfg  *config.Config
	live github.Issue
}

func (judgeRun) Head(context.Context, string) (string, error) { return "base", nil }

func (judgeRun) RevisionDiff(context.Context, string, string, string) (string, error) { return "", nil }

func (r judgeRun) Observe(context.Context, int, string) (github.Observation, error) {
	return github.Observation{Issue: r.live}, nil
}

func (judgeRun) Selects(github.Issue) bool { return true }

func (judgeRun) RequirementComments(context.Context, int) ([]github.Comment, error) { return nil, nil }

func (judgeRun) WriteIssueText(*brief.Brief, github.Issue, []github.Comment) {}

func (judgeRun) WriteStopEvidence(*brief.Brief, issue.Snapshot) {}

// newRun returns a judge of an issue that stands stopped on a requirement.
func newRun(t *testing.T) (*judgeRun, issue.Snapshot) {
	t.Helper()
	template, err := roles.Load(config.RoleRequirementJudge)
	if err != nil {
		t.Fatal(err)
	}
	observed := github.Issue{Number: 7, State: "open", Body: "Original scope"}
	stop := ledger.Attempt{Role: config.RoleImplementer, Profile: "two/c/low", Started: time.Now().Add(-time.Minute)}
	stop.Stop(ledger.Need{Kind: ledger.NeedMaintainer, Category: ledger.CategoryRequirement, Summary: "Two requirements conflict"})
	return &judgeRun{
		live: observed,
		cfg: &config.Config{
			Models:    map[string]config.Model{"two/c": {Family: "x"}, "two/d": {Family: "y"}},
			Roles:     map[string]config.RoleSpec{config.RoleRequirementJudge: {Profiles: []string{"two/c/low", "two/d/low"}}},
			Templates: map[string]*roles.Template{config.RoleRequirementJudge: template},
		},
	}, issue.Snapshot{Issue: observed, Ledger: ledger.Ledger{Attempts: []ledger.Attempt{stop}}}
}

// run judges o and returns the recorded judgment.
func (r *judgeRun) run(t *testing.T, c *jobstest.Context, o issue.Snapshot) ledger.Attempt {
	t.Helper()
	get := func() *config.Config { return r.cfg }
	update, err := New(get, func() string { return "main" }, judges.New(get), r, r, r).Run(t.Context(), c, o)
	if err != nil {
		t.Fatal(err)
	}
	var doc issue.Document
	if err := update.Apply(o.Issue.Number, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Ledger.Attempts[len(doc.Ledger.Attempts)-1]
}

// Reject running the judge on the attempt's timeout rather than the shorter one
// its template sets, and giving the format repair a compaction allowance of its
// own, which it would get on a second record or a second limit.
func TestTurnsKeepTheTemplateLimits(t *testing.T) {
	r, o := newRun(t)
	limits := &r.cfg.Templates[config.RoleRequirementJudge].Limits
	limits.TurnRuntime, limits.Compactions = 200*time.Millisecond, 2
	var records []*ledger.Attempt
	c := &jobstest.Context{}
	c.Answer = func(rec *ledger.Attempt, _ jobs.Turn) (jobs.Reply, error) {
		records = append(records, rec)
		if len(records) == 1 {
			return jobs.Reply{Result: []byte(`{"action":"approve"}`), Session: "s1", Launched: true}, nil
		}
		return jobs.Reply{Result: []byte(approval), Session: "s1", Launched: true}, nil
	}

	r.run(t, c, o)

	if len(c.Turns) != 2 || records[0] != records[1] {
		t.Fatalf("turns = %+v, want a turn and its repair on one record", c.Turns)
	}
	for _, turn := range c.Turns {
		if turn.Timeout != 200*time.Millisecond || turn.Compactions == nil || turn.Compactions.Max != 2 ||
			!strings.Contains(turn.Compactions.Exceeded.Error(), "exceeded the compaction limit") {
			t.Errorf("turn limits = %s, %+v, want the template's", turn.Timeout, turn.Compactions)
		}
	}
}

// Reject judging what the pass observed when the issue has changed since.
func TestObservesTheIssueAgainBeforeAsking(t *testing.T) {
	r, o := newRun(t)
	r.live.Body += "\n\nAlso keep the old marker."
	c := &jobstest.Context{}

	got := r.run(t, c, o)

	if len(c.Turns) != 0 || got.Outcome != ledger.OutcomeFailed || !strings.Contains(got.Detail, "changed before judgment") {
		t.Fatalf("turns = %d, judgment = %+v", len(c.Turns), got)
	}
}
