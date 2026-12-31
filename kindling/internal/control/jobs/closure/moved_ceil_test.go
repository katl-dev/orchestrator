package closure

import (
	"context"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

type ceilFacts struct{}

func (ceilFacts) IssueText(context.Context, issue.Snapshot) (string, error) { return "the issue", nil }
func (ceilFacts) WriteLinkedWork(context.Context, *brief.Brief, int) error  { return nil }
func (ceilFacts) Triageable(issue.Snapshot) bool                            { return true }

// Rejects filing from a ceiling assessment whose decision left no filing
// allowance, and assessing an issue that changed since the decision.
func TestCeilingClosureBounds(t *testing.T) {
	const drafting = `{"verdict":"close","reason":"Moved","drafts":[{"title":"t"}],"account":[]}`
	for _, tc := range []struct {
		name    string
		changed bool
		turns   int
		refused string
	}{
		{name: "drafts at the filing bound", turns: 2, refused: "The ceiling closure cannot file drafts"},
		{name: "changed issue", changed: true, refused: issue.SourceChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := github.Issue{Number: 7, State: "open", Body: "Do it."}
			o := issue.Snapshot{
				Issue: source,
				Ledger: ledger.Ledger{Attempts: []ledger.Attempt{{
					Role:         config.RoleTriager,
					Outcome:      ledger.OutcomeDone,
					Purpose:      ledger.PurposeCeilingTriage,
					Triage:       &ledger.Triage{Action: ledger.TriageClose, Reason: "Done elsewhere.", Evidence: "#9"},
					TriageTarget: &ledger.TriageTarget{SourceScope: issue.ClosureScope(source)},
				}}},
			}
			if tc.changed {
				o.Issue.Body += "\nchanged"
			}
			c := &jobstest.Context{Answer: jobstest.Replies(drafting, drafting)}
			cfg := &config.Config{Roles: map[string]config.RoleSpec{config.RoleDesigner: {Profiles: []string{"two/c/low"}}}}
			j := New(func() *config.Config { return cfg }, func() string { return "main" }, ceilFacts{})

			update, err := j.Run(t.Context(), c, o)
			if err != nil {
				t.Fatal(err)
			}
			var d issue.Document
			if err := update.Apply(7, &d); err != nil {
				t.Fatal(err)
			}

			last := d.Ledger.Last()
			if len(c.Turns) != tc.turns || last.Outcome == issue.ClosureClose || !strings.Contains(last.Detail, tc.refused) {
				t.Fatalf("turns %d, attempt %+v", len(c.Turns), last)
			}
			if tc.turns > 0 && !strings.Contains(c.Turns[0].Text, "Return no new drafts") {
				t.Errorf("brief does not forbid drafts:\n%s", c.Turns[0].Text)
			}
		})
	}
}
