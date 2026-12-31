package plan

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

type planDocs struct{ doc issue.Document }

func (d planDocs) Load(int) (issue.Document, error) { return d.doc, nil }

func planBrief(t *testing.T, o issue.Snapshot, doc issue.Document) string {
	t.Helper()
	cfg := &config.Config{Roles: map[string]config.RoleSpec{config.RolePlanner: {Profiles: []string{"two/c/low"}}}}
	j := New(func() *config.Config { return cfg }, func() string { return "main" }, nil, fakeHead{}, fakeText{}, planDocs{doc})
	c := &jobstest.Context{Answer: jobstest.Replies(`{"status":"plan","change":"mechanical","owners":[],"plan":"p"}`)}
	if _, err := j.Run(t.Context(), c, o); err != nil {
		t.Fatal(err)
	}
	return c.Turns[0].Text
}

func deferredBy(decision ledger.Triage) []ledger.Attempt {
	return []ledger.Attempt{
		{Role: config.RoleTriager, Outcome: ledger.OutcomeDone, Triage: &decision},
		{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred},
	}
}

// A declined split puts triage's guidance in the next planner's brief.
func TestPlannerRetryIncludesTriageGuidance(t *testing.T) {
	const guidance = "Plan the parser and its caller together."
	o := issue.Snapshot{Issue: github.Issue{Number: 7}, Ledger: ledger.Ledger{Attempts: deferredBy(ledger.Triage{Action: ledger.TriageRetry, Guidance: guidance})}}

	if got := planBrief(t, o, issue.Document{}); !strings.Contains(got, guidance) {
		t.Errorf("brief lacks the guidance:\n%s", got)
	}
}

// Replanning supersedes an earlier deferral, and only a revision is shown the
// plan it revises.
func TestReplacementPlanBrief(t *testing.T) {
	const stale, prior = "Extend the original lease format.", "Build the obsolete scheduler"
	for _, action := range []string{ledger.TriageRedo, ledger.TriageChange} {
		t.Run(action, func(t *testing.T) {
			decision := ledger.Triage{Action: action, Reason: "The scope exceeds a single change", Guidance: "Remove scheduling"}
			replan := ledger.Attempt{Role: config.RoleTriager, Outcome: ledger.OutcomeDone, Triage: &decision, TriageTarget: &ledger.TriageTarget{}}
			var doc issue.Document
			issue.AddRecord(&doc.Plans, issue.Plan{Text: prior}, 7, "key", prior)
			o := issue.Snapshot{
				Issue:  github.Issue{Number: 7},
				Replan: &replan,
				Ledger: ledger.Ledger{Attempts: append(
					deferredBy(ledger.Triage{Action: ledger.TriageRetry, Guidance: stale}),
					replan, ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeReplanned},
				)},
			}

			got := planBrief(t, o, doc)

			if !strings.Contains(got, decision.Reason) || !strings.Contains(got, decision.Guidance) || strings.Contains(got, stale) {
				t.Errorf("brief has the wrong guidance:\n%s", got)
			}
			if strings.Contains(got, prior) != (action == ledger.TriageChange) {
				t.Errorf("%s brief shows the prior plan wrongly:\n%s", action, got)
			}
		})
	}
}
