package control

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Reject dropping the code review when a designer answers a rejection by
// editing documentation on top of the original head.
func TestDesignerFixKeepsCodeReview(t *testing.T) {
	f, _ := setupDesign(newFiling(t), designResult(t))
	path := "risky/task.txt"
	f.s.config().Risk.Paths = []string{"risky/"}
	head := f.approvedPR(write(t, path))
	f.clearReviews()
	author := decidetest.Implemented(head, 1)
	author.Turns = []ledger.ExecutionEvidence{{}}
	f.record(author)
	f.seedReview(issue.Review{Head: head, Verdict: ledger.OutcomeChanges, Risky: true})
	f.edit(func(st *githubtest.State) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: f.s.config().Issues.DesignLabel})
		st.TrackPR = true
	})

	o, err := f.s.reader.Read(t.Context(), 7)
	if err != nil {
		t.Fatal(err)
	}
	act := deriveUnder(f.s, o, f.s.config().Limits)
	if act.Kind != decide.ActImplement || decidetest.FixOf(act.Job) == nil || decidetest.FixOf(act.Job).Head != head {
		t.Fatalf("derive = %+v, want the designer to fix the rejected head", act)
	}
	if err := runImplement(f.s, t.Context(), jobOf(o), o, act); err != nil {
		t.Fatal(err)
	}
	rec := f.lastAttempt(config.RoleDesigner)
	if rec.Outcome != ledger.OutcomeDone || rec.Head == "" || rec.Head == head || !rec.ContinuesCodeHead {
		t.Fatalf("designer attempt = %+v, want new head carrying code review", rec)
	}
	o, err = f.s.reader.Read(t.Context(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if o.PR.Head.SHA != rec.Head || o.ReviewRole() != config.RoleRiskyReviewer {
		t.Errorf("PR head = %s, reviewer = %s, want new head %s and risky-change review", o.PR.Head.SHA, o.ReviewRole(), rec.Head)
	}
	if act := deriveUnder(f.s, o, f.s.config().Limits); act.Kind != decide.ActReview {
		t.Errorf("derive = %s (%s), want review of the designer's new head", act.Kind, act.Reason)
	}
}
