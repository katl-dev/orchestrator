package control

import (
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Labels alone decide whether an implementer issue is planned. Each case rejects
// an implementation that plans every issue, ignores the risk label, matches
// every label when the risk label is empty, or reads the pull request's risk.
func TestNoPlanLabelDecidesPlanning(t *testing.T) {
	for _, tt := range []struct {
		name   string
		labels []string
		risk   string
		want   ActionKind
	}{
		{"unlabelled", nil, "risk", ActPlan},
		{"labelled", []string{issue.LabelNoPlan}, "risk", ActImplement},
		{"labelled and risky", []string{issue.LabelNoPlan, "risk"}, "risk", ActPlan},
		{"risk label unset matches nothing", []string{issue.LabelNoPlan, "area/queue"}, "", ActImplement},
		{"unrelated labels", []string{"area/queue"}, "risk", ActPlan},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFiling(t)
			f.s.config().Risk.Label = tt.risk
			f.edit(func(st *githubtest.State) {
				for _, l := range tt.labels {
					st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: l})
				}
			})

			if got := f.next(); got.Kind != tt.want {
				t.Errorf("next = %s (%s), want %s", got.Kind, got.Reason, tt.want)
			}
		})
	}
}

// Each case rejects filing every draft of a design the same way: the design,
// spike and epic drafts must not carry the label, nor an existing issue gain it.
func TestMergedDesignLabelsOnlyItsTasks(t *testing.T) {
	f := newFiling(t, "kind/design")
	started := designDone("h1")
	started.Started = time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	mergedDesign(f, started)
	spike := filingtest.BudgetDraft()
	spike.Kind = issue.DraftSpike
	design := named(filingtest.TableDraft(), "decide", "Decide the table")
	design.Kind = issue.DraftDesign
	existing := filingtest.LeaseDraft()
	f.add(github.Issue{Number: 50, Title: existing.Title, Body: existing.Body})
	f.postDrafts(started.Started, existing, named(filingtest.TableDraft(), "task", "Render the table"), design, spike)

	f.must()

	labelled := map[string]bool{}
	for _, i := range f.created() {
		labelled[i.Title] = f.state().View(i.Number).HasLabel(issue.LabelNoPlan)
	}
	want := map[string]bool{"Render the table": true, "Decide the table": false, spike.Title: false}
	if len(labelled) != len(want) {
		t.Fatalf("filed %v, want %v", labelled, want)
	}
	for title, no := range want {
		if labelled[title] != no {
			t.Errorf("%q labelled %v, want %v", title, labelled[title], no)
		}
	}
	if f.state().View(50).HasLabel(issue.LabelNoPlan) {
		t.Error("an existing issue that stands for a draft was relabelled")
	}
}

// Rejects labelling whatever fileMerged files: an implementer's follow-up, a
// reviewer's and a triage task all go through the planner.
func TestOtherDraftsAreNotLabelledNoPlan(t *testing.T) {
	t.Run("follow-up of a merged task", func(t *testing.T) {
		f := mergedWithAuthorFollowUp(t)
		f.must()
		if len(f.created()) != 1 || f.state().View(f.created()[0].Number).HasLabel(issue.LabelNoPlan) {
			t.Errorf("filed %+v, want one task without %s", f.created(), issue.LabelNoPlan)
		}
	})
	t.Run("task filed by triage", func(t *testing.T) {
		f := newFiling(t)
		f.record(f.triagedDefect(ledger.TriageTask, issue.DefectNone))
		f.must()
		if got := f.createdLabels(); slices.Contains(got, issue.LabelNoPlan) {
			t.Errorf("labels %v include %s", got, issue.LabelNoPlan)
		}
	})
}

func handoverStop(suggest string) ledger.Attempt {
	return stoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedHandover, Suggest: suggest, Summary: "Out of context", What: "The queue work is half done.", Why: "The scope is wider than it looks.", State: "Two files edited."}, withProfile("two/c/low"))
}

// An unplanned issue gets one plan for each stop that means it did not
// converge. Each case also names the stop that must still go to triage or the
// maintainer, so an implementation that plans every stop fails.
func TestUnplannedStopsGoToOnePlan(t *testing.T) {
	impl1 := implemented("h1", 1)
	prerequisite := attemptRow(config.RoleImplementer)
	prerequisite.Stop(ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "needs x", What: "x", Why: "y"})
	design := attemptRow(config.RoleImplementer)
	design.Stop(ledger.Need{Kind: ledger.NeedDesign, Summary: "needs a design", What: "x", Why: "y"})
	maintainer := attemptRow(config.RoleImplementer)
	maintainer.Stop(ledger.Need{Kind: ledger.NeedMaintainer, Summary: "needs you", What: "x", Why: "y", Do: "act", Category: "access"})
	plannerSpent := []ledger.Attempt{failedRow(config.RolePlanner, ""), failedRow(config.RolePlanner, ""), failedRow(config.RolePlanner, "")}
	implFailed := []ledger.Attempt{failedRow(config.RoleImplementer, ""), failedRow(config.RoleImplementer, "")}
	pushFailed := []ledger.Attempt{impl(ledger.OutcomePushFailed, "", 1), impl(ledger.OutcomePushFailed, "", 1)}

	for _, tt := range []struct {
		name string
		o    Observation
		want ActionKind
	}{
		{"handover suggests design", Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{handoverStop("design")}}}}}, ActPlanStop},
		{"handover suggests split", Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{handoverStop("split")}}}}}, ActPlanStop},
		// Without a pull request only a no-plan issue reaches the implementer unplanned.
		{"spent attempts", Observation{
			Facts: Facts{
				Snapshot: issue.Snapshot{
					Issue: openIssue(),
					Ledger: ledger.Ledger{Attempts: []ledger.Attempt{
						impl(ledger.OutcomeChecksFailed, "", 1), impl(ledger.OutcomeNoProgress, "", 1), impl(ledger.OutcomeChecksFailed, "", 1),
					}},
				},
				NoPlan: true,
			},
		}, ActPlanStop},
		{"review rounds", rejected(nil, impl1, reviewed(ledger.OutcomeChanges), impl1, reviewed(ledger.OutcomeChanges), impl1, reviewed(ledger.OutcomeChanges)), ActPlanStop},
		{"review asks for a design", rejected(nil, impl1, reviewed(ledger.OutcomeDesign)), ActPlanStop},

		{"the same handover on a planned issue", Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue(), Plan: inForce, Ledger: ledger.Ledger{Attempts: []ledger.Attempt{planned(), handoverStop("design")}}}}}, ActTriage},
		{"the same rounds on a planned issue", rejected(inForce, impl1, reviewed(ledger.OutcomeChanges), impl1, reviewed(ledger.OutcomeChanges), impl1, reviewed(ledger.OutcomeChanges)), ActTriage},
		{"the same design review on a planned issue", rejected(inForce, impl1, reviewed(ledger.OutcomeDesign)), ActTriage},
		{"prerequisite", Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{prerequisite}}}}}, ActTriage},
		{"design need", Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{design}}}}}, ActTriage},
		{"maintainer need", Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{maintainer}}}}}, ActEscalate},
		{"harness failures", Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: ledger.Ledger{Attempts: implFailed}}}}, ActEscalate},
		{"push failures", Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: ledger.Ledger{Attempts: pushFailed}}}}, ActEscalate},
		{"a planner that spent its attempts", Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: ledger.Ledger{Attempts: append(slices.Clone(plannerSpent), handoverStop("design"))}}}}, ActTriage},
		{"a design issue", Observation{
			Facts: Facts{
				Snapshot: issue.Snapshot{
					Issue:  openIssue(),
					Author: config.RoleDesigner,
					Ledger: ledger.Ledger{Attempts: []ledger.Attempt{
						endedRow(config.RoleDesigner, ledger.OutcomeChecksFailed), endedRow(config.RoleDesigner, ledger.OutcomeChecksFailed), endedRow(config.RoleDesigner, ledger.OutcomeChecksFailed),
					}},
				},
			},
		}, ActTriage},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := derive(tt.o, withTriage); got.Kind != tt.want {
				t.Errorf("derive = %s (%s), want %s", got.Kind, got.Reason, tt.want)
			}
		})
	}
}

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
		{name: "handover suggests design", stop: func(string) []ledger.Attempt { return []ledger.Attempt{handoverStop("design")} }},
		{name: "handover suggests split", stop: func(string) []ledger.Attempt { return []ledger.Attempt{handoverStop("split")} }},
		{
			name: "spent attempts", limits: func(l *config.Limits) { l.Attempts = 1 }, verdict: ledger.OutcomeChanges,
			stop: func(head string) []ledger.Attempt {
				if head == "" {
					return []ledger.Attempt{endedRow(config.RoleImplementer, ledger.OutcomeChecksFailed, withProfile("two/c/low"))}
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
						doneRow(config.RoleImplementer, withProfile("two/c/low"), withHead(head), func(a *ledger.Attempt) { a.Session = "old-session" }),
						reviewRow(config.RoleReviewer, stop.verdict, head))
				}
				if stop.stop != nil {
					attempts = append(attempts, stop.stop(head)...)
				}
				f.record(attempts...)

				f.replanStep(ActPlanStop)
				entry := f.document().Ledger.Last()
				if entry.Role != ledger.RoleKindling || entry.Outcome != ledger.OutcomeReplanned || entry.Triage == nil || entry.Replan == nil ||
					!entry.Replan.TriageStarted.Equal(entry.Started) || (entry.Triage.PRDisposition == ledger.PrKeep) != withPR {
					t.Fatalf("entry = %+v", entry)
				}
				if got := f.state().Issue.Body; got != "Original scope" {
					t.Errorf("the issue body was rewritten: %q", got)
				}
				f.replanStep(ActPlan)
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

				f.replanStep(ActImplement)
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
				o, err := f.s.observe(t.Context(), 7)
				if err != nil {
					t.Fatal(err)
				}
				if rounds, _ := o.Ledger.Rejections(o.PlanScope(), config.RoleImplementer); rounds != 0 {
					t.Errorf("review rounds after the plan = %d, want 0", rounds)
				}

				// The issue has now had a plan: the same stop goes to triage.
				o.Ledger.Attempts = append(slices.Clone(o.Ledger.Attempts), handoverStop("design"))
				o.PR, o.Review = nil, nil
				if got := deriveUnder(f.s, o, f.s.config().Limits); got.Kind != ActTriage {
					t.Errorf("second stop: derive = %s (%s), want triage", got.Kind, got.Reason)
				}
			})
		}
	}
}
