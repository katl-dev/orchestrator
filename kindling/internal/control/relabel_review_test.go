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

// Reject choosing review by label, skipping risk or architecture observation,
// dropping a rejection, and treating legacy or abandoned work as a code head.
func TestRelabelledTaskKeepsCodeReview(t *testing.T) {
	for _, tt := range []struct {
		name, path, verdict         string
		designer, legacy, abandoned bool
		reviewer                    string
		next                        decide.ActionKind
	}{
		{name: "unreviewed", path: "app/change.txt", reviewer: config.RoleReviewer, next: decide.ActJudgeRisk},
		{name: "code to scout", path: "app/change.go", reviewer: config.RoleReviewer, next: decide.ActScout},
		{name: "risk path with ordinary approval", path: "risky/change.txt", verdict: ledger.OutcomeApprove, reviewer: config.RoleRiskyReviewer, next: decide.ActReview},
		{name: "rejected", path: "app/change.txt", verdict: ledger.OutcomeChanges, reviewer: config.RoleReviewer, next: decide.ActImplement},
		{name: "designer head", path: "risky/change.go", designer: true, reviewer: config.RoleDesignReviewer, next: decide.ActReview},
		{name: "legacy designer head", path: "risky/change.go", legacy: true, reviewer: config.RoleDesignReviewer, next: decide.ActReview},
		{name: "fresh design after abandoned task", path: "risky/change.go", designer: true, abandoned: true, reviewer: config.RoleDesignReviewer, next: decide.ActReview},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFiling(t)
			cfg := f.s.config()
			cfg.Architecture = config.Architecture{Code: []string{"**/*.go"}, MinAdded: 1}
			cfg.Merge.Queue = true
			cfg.Risk.Paths = []string{"risky/"}
			cfg.Roles = map[string]config.RoleSpec{config.RoleRiskJudge: {Profiles: []string{"one/a/low"}}}
			head := f.approvedPR(write(t, tt.path))
			f.clearReviews()
			author := decidetest.Implemented(head, 1)
			if tt.designer {
				author = decidetest.DesignDone(head)
			} else if !tt.legacy {
				author.Turns = []ledger.ExecutionEvidence{{}}
			}
			if tt.abandoned {
				old := decidetest.Implemented("abandoned", 1)
				old.Turns = []ledger.ExecutionEvidence{{}}
				f.record(old, author)
			} else {
				f.record(author)
			}
			if tt.verdict != "" {
				f.seedReview(issue.Review{Head: head, Verdict: tt.verdict})
			}
			f.edit(func(st *githubtest.State) {
				st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: cfg.Issues.DesignLabel})
				st.MergeQueueOn = true
			})

			o, err := f.s.reader.Read(t.Context(), 7)
			if err != nil {
				t.Fatal(err)
			}
			if o.AuthorRole() != config.RoleDesigner || o.ReviewRole() != tt.reviewer {
				t.Errorf("author = %s, reviewer = %s, want designer and %s", o.AuthorRole(), o.ReviewRole(), tt.reviewer)
			}
			if lane, ok := decide.LaneEntry(o.Facts); !ok || lane.InLane {
				t.Errorf("lane = %+v, want open PR outside the lane", lane)
			}
			if act := deriveUnder(f.s, o, cfg.Limits); act.Kind != tt.next {
				t.Fatalf("derive = %s (%s), want %s", act.Kind, act.Reason, tt.next)
			}
			if tt.designer && !tt.abandoned {
				f.seedReview(issue.Review{Head: head, Verdict: ledger.OutcomeApprove})
				requireNext(t, f, decide.ActQueue)
			}
		})
	}
}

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
