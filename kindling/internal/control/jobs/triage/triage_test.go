package triage

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

type fakeText struct{}

func (fakeText) IssueText(context.Context, issue.Snapshot) (string, error) { return "the issue", nil }
func (fakeText) WriteLinkedWork(context.Context, *brief.Brief, int) error  { return nil }
func (fakeText) WriteStop(*brief.Brief, issue.Snapshot)                    {}
func (fakeText) WriteOpenIssues(context.Context, *brief.Brief, int) error  { return nil }
func (fakeText) RecordedIssue(context.Context, int) (github.Issue, error)  { return github.Issue{}, nil }

func (fakeText) Load(int) (issue.Document, error) { return issue.Document{}, nil }

// These decisions all let the source continue on its original scope or
// abandon a PR without a validated scope transfer.
func TestCeilingRefusesUnavailableDecisions(t *testing.T) {
	const moved = "malformed leases are rejected."
	source := "Read leases and expire them.\n\n**Done when:** " + moved + " the queue expires leases.\n\n**Design:** docs/design/issues.md\n"
	split := ledger.Triage{
		Action:          ledger.TriageSplit,
		Reason:          "Two independent outcomes",
		Guidance:        "The scope changed.",
		PRDisposition:   ledger.PrClose,
		MovedOutcome:    moved,
		Defect:          issue.DefectNone,
		Title:           "Extract the lease parser",
		Body:            "Read lease files.\n\n**Done when:** " + moved + "\n\n**Design:** docs/design/issues.md\n",
		ReplacementBody: "The issue now covers the queue.\n\n**Done when:** the queue expires leases.\n\n**Design:** docs/design/issues.md\n",
	}
	for _, tc := range []struct {
		name     string
		change   func(*ledger.Triage)
		noFiling bool
		refused  bool
	}{
		{name: "a valid split", change: func(*ledger.Triage) {}},
		{name: ledger.TriageRetry, change: func(d *ledger.Triage) { d.Action = ledger.TriageRetry }, refused: true},
		{name: ledger.TriageChange, change: func(d *ledger.Triage) { d.Action = ledger.TriageChange }, refused: true},
		{name: ledger.TriageRedo, change: func(d *ledger.Triage) { d.Action = ledger.TriageRedo }, refused: true},
		{name: ledger.TriageExisting, change: func(d *ledger.Triage) { d.Action = ledger.TriageExisting }, refused: true},
		{name: "keep the PR", change: func(d *ledger.Triage) { d.PRDisposition = ledger.PrKeep }, refused: true},
		{name: "unchanged source", change: func(d *ledger.Triage) { d.ReplacementBody = source }, refused: true},
		{name: "no filing", change: func(*ledger.Triage) {}, noFiling: true, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decision := split
			tc.change(&decision)
			raw, err := json.Marshal(decision)
			if err != nil {
				t.Fatal(err)
			}
			c := &jobstest.Context{Answer: func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) {
				return jobs.Reply{Result: raw}, nil
			}}
			cfg := &config.Config{Roles: map[string]config.RoleSpec{config.RoleTriager: {Profiles: []string{"two/c/low"}}}}
			j := New(func() *config.Config { return cfg }, func() string { return "main" }, fakeText{}, fakeText{})
			pr := &github.PR{Number: 70, State: "open"}
			pr.Head.SHA = "head"
			o := issue.Snapshot{Issue: github.Issue{Number: 7, State: "open", Body: source}, PR: pr}

			update, err := j.With(Order{Restricted: true, AllowFiling: !tc.noFiling}).Run(t.Context(), c, o)
			if err != nil {
				t.Fatal(err)
			}
			var doc issue.Document
			if err := update.Apply(7, &doc); err != nil {
				t.Fatal(err)
			}

			got := doc.Ledger.Last()
			if tc.refused && (got.Outcome != ledger.OutcomeFailed || got.Triage != nil) {
				t.Errorf("attempt = %+v, want the decision refused", got)
			}
			if !tc.refused && (got.Outcome != ledger.OutcomeDone || got.Triage == nil) {
				t.Errorf("attempt = %+v, want the decision to stand", got)
			}
		})
	}
}
