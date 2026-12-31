package control

import (
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// failedDelivery seeds an unplanned issue that did not converge, with or
// without an open pull request. Each stop ends in the one plan.
type failedDelivery struct {
	name    string
	prOnly  bool
	limits  func(*config.Limits)
	stop    func(head string) []ledger.Attempt
	verdict string
}

func deliveryStops() []failedDelivery {
	return []failedDelivery{
		{name: "handover suggests design", stop: func(string) []ledger.Attempt { return []ledger.Attempt{decidetest.HandoverStop("design")} }},
		{name: "handover suggests split", stop: func(string) []ledger.Attempt { return []ledger.Attempt{decidetest.HandoverStop("split")} }},
		{
			name:    "spent attempts",
			limits:  func(l *config.Limits) { l.Attempts = 1 },
			verdict: ledger.OutcomeChanges,
			stop: func(head string) []ledger.Attempt {
				if head == "" {
					return []ledger.Attempt{decidetest.EndedRow(config.RoleImplementer, ledger.OutcomeChecksFailed, decidetest.WithProfile("two/c/low"))}
				}
				return nil
			},
		},
		{name: "review rounds", prOnly: true, limits: func(l *config.Limits) { l.ReviewRounds = 1 }, verdict: ledger.OutcomeChanges},
		{name: "review asks for a design", prOnly: true, verdict: ledger.OutcomeDesign},
	}
}

// Each stop leads to a planner, which is shown why the issue stopped and not a
// triage rewrite, and then to exactly one fresh author attempt with that plan,
// on the open pull request or from the default branch. Rejects: planning
// through triage, resuming the old session, a second plan, review rounds that
// carry over, and a later stop skipping triage.
func TestUnplannedStopGetsOnePlanThenOneAttempt(t *testing.T) {
	for _, stop := range deliveryStops() {
		for _, withPR := range []bool{false, true} {
			if stop.prOnly && !withPR {
				continue
			}
			name := stop.name + "/no PR"
			if withPR {
				name = stop.name + "/open PR"
			}
			t.Run(name, func(t *testing.T) {
				script := "printf replacement > replacement.txt"
				if withPR {
					script = "test -e old-pr.txt\n" + script
				}
				f, h := replanFixture(t, []string{planResult(t), replanDelivery}, "", script)
				// An issue with no pull request reaches the implementer unplanned only by its label.
				f.edit(func(st *githubtest.State) {
					st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelNoPlan})
				})
				if stop.limits != nil {
					stop.limits(&f.s.config().Limits)
				}
				var attempts []ledger.Attempt
				head := ""
				if withPR {
					head = f.approvedPR(write(t, "old-pr.txt"))
					f.clearReviews()
					f.seedReview(issue.Review{Head: head, Verdict: stop.verdict, Profile: "two/d/low", Summary: priorReviewText})
					attempts = append(attempts,
						decidetest.DoneRow(config.RoleImplementer, decidetest.WithProfile("two/c/low"), decidetest.WithHead(head), func(a *ledger.Attempt) { a.Session = "old-session" }),
						decidetest.ReviewRow(config.RoleReviewer, stop.verdict, head))
				}
				if stop.stop != nil {
					attempts = append(attempts, stop.stop(head)...)
				}
				f.record(attempts...)

				f.replanStep(decide.ActPlanStop)
				entry := f.document().Ledger.Last()
				if entry.Role != ledger.RoleKindling || entry.Outcome != ledger.OutcomeReplanned || entry.Triage == nil || entry.Replan == nil ||
					!entry.Replan.TriageStarted.Equal(entry.Started) || (entry.Triage.PRDisposition == ledger.PrKeep) != withPR {
					t.Fatalf("entry = %+v", entry)
				}
				if got := f.state().Issue.Body; got != "Original scope" {
					t.Errorf("the issue body was rewritten: %q", got)
				}
				f.replanStep(decide.ActPlan)
				if n := len(h.specs); n != 1 {
					t.Fatalf("%d model calls, want one plan", n)
				}
				brief := h.specs[0].Brief
				briefHas(t, brief, []string{"went to an implementer without a plan"}, []string{"Triage reason and guidance", "triage rewrote", "Plan afresh"})
				if withPR {
					briefHas(t, brief, []string{"Pull request #70"}, nil)
					if stop.verdict != "" {
						briefHas(t, brief, []string{priorReviewText}, nil)
					}
				}

				f.replanStep(decide.ActImplement)
				if len(h.specs) != 2 || h.specs[1].Resume != "" {
					t.Fatalf("%d model calls, resume %q, want one fresh author attempt", len(h.specs), h.specs[1].Resume)
				}
				briefHas(t, h.specs[1].Brief, []string{newPlanText}, nil)
				if withPR {
					briefHas(t, h.specs[1].Brief, []string{"pull request #70"}, nil)
				}
				d := f.document()
				fresh := 0
				for _, a := range d.Ledger.Attempts {
					if a.Role == config.RoleImplementer && !a.PlanStarted.IsZero() {
						fresh++
					}
				}
				if fresh != 1 {
					t.Errorf("%d author attempts under the plan, ledger %q", fresh, f.outcomes())
				}
				o, err := f.s.reader.Read(t.Context(), 7)
				if err != nil {
					t.Fatal(err)
				}
				if rounds, _ := o.Ledger.Rejections(o.PlanScope(), config.RoleImplementer); rounds != 0 {
					t.Errorf("review rounds after the plan = %d, want 0", rounds)
				}

				// The issue has now had a plan: the same stop goes to triage.
				o.Ledger.Attempts = append(slices.Clone(o.Ledger.Attempts), decidetest.HandoverStop("design"))
				o.PR, o.Review = nil, nil
				if got := deriveUnder(f.s, o, f.s.config().Limits); got.Kind != decide.ActTriage {
					t.Errorf("second stop: derive = %s (%s), want triage", got.Kind, got.Reason)
				}
			})
		}
	}
}
