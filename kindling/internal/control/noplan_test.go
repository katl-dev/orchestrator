package control

import (
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Labels alone decide whether an implementer issue is planned. Each case rejects
// an implementation that plans every issue, ignores the risk label, matches
// every label when the risk label is empty, or reads the pull request's risk.
func TestNoPlanLabelDecidesPlanning(t *testing.T) {
	for _, tt := range []struct {
		name   string
		labels []string
		risk   string
		want   actionKind
	}{
		{"unlabelled", nil, "risk", actPlan},
		{"labelled", []string{labelNoPlan}, "risk", actImplement},
		{"labelled and risky", []string{labelNoPlan, "risk"}, "risk", actPlan},
		{"risk label unset matches nothing", []string{labelNoPlan, "area/queue"}, "", actImplement},
		{"unrelated labels", []string{"area/queue"}, "risk", actPlan},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFiling(t)
			f.s.config().Risk.Label = tt.risk
			f.edit(func(st *ghState) {
				for _, l := range tt.labels {
					st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: l})
				}
			})

			if got := f.next(); got.kind != tt.want {
				t.Errorf("next = %s (%s), want %s", got.kind, got.reason, tt.want)
			}
		})
	}
}

// Each case rejects filing every draft of a design the same way: the design,
// spike and epic drafts must not carry the label, nor an existing issue gain it.
func TestMergedDesignLabelsOnlyItsTasks(t *testing.T) {
	f := newFiling(t, "kind/design")
	started := designed(outcomeDone, "h1")
	started.Started = time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	mergedDesign(f, started)
	spike := budgetDraft()
	spike.Kind = draftSpike
	design := named(tableDraft(), "decide", "Decide the table")
	design.Kind = draftDesign
	existing := leaseDraft()
	f.add(github.Issue{Number: 50, Title: existing.Title, Body: existing.Body})
	f.postDrafts(started.Started, existing, named(tableDraft(), "task", "Render the table"), design, spike)

	f.must()

	labelled := map[string]bool{}
	for _, i := range f.created() {
		labelled[i.Title] = f.state().view(i.Number).HasLabel(labelNoPlan)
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
	if f.state().view(50).HasLabel(labelNoPlan) {
		t.Error("an existing issue that stands for a draft was relabelled")
	}
}

// Rejects labelling whatever fileMerged files: an implementer's follow-up, a
// reviewer's and a triage task all go through the planner.
func TestOtherDraftsAreNotLabelledNoPlan(t *testing.T) {
	t.Run("follow-up of a merged task", func(t *testing.T) {
		f := mergedWithAuthorFollowUp(t)
		f.must()
		if len(f.created()) != 1 || f.state().view(f.created()[0].Number).HasLabel(labelNoPlan) {
			t.Errorf("filed %+v, want one task without %s", f.created(), labelNoPlan)
		}
	})
	t.Run("task filed by triage", func(t *testing.T) {
		f := newFiling(t)
		f.record(f.triagedDefect(triageTask, defectNone))
		f.must()
		if got := f.createdLabels(); slices.Contains(got, labelNoPlan) {
			t.Errorf("labels %v include %s", got, labelNoPlan)
		}
	})
}

func handoverStop(suggest string) Attempt {
	a := Attempt{Role: config.RoleImplementer, Profile: "two/c/low"}
	a.stop(Need{Kind: needHandover, Suggest: suggest, Summary: "Out of context", What: "The queue work is half done.", Why: "The scope is wider than it looks.", State: "Two files edited."})
	return a
}

// An unplanned issue gets one plan for each stop that means it did not
// converge. Each case also names the stop that must still go to triage or the
// maintainer, so an implementation that plans every stop fails.
func TestUnplannedStopsGoToOnePlan(t *testing.T) {
	impl1 := impl(outcomeDone, "h1", 1)
	prerequisite := Attempt{Role: config.RoleImplementer}
	prerequisite.stop(Need{Kind: needPrerequisite, Summary: "needs x", What: "x", Why: "y"})
	design := Attempt{Role: config.RoleImplementer}
	design.stop(Need{Kind: needDesign, Summary: "needs a design", What: "x", Why: "y"})
	maintainer := Attempt{Role: config.RoleImplementer}
	maintainer.stop(Need{Kind: needMaintainer, Summary: "needs you", What: "x", Why: "y", Do: "act", Category: "access"})
	plannerSpent := []Attempt{{Role: config.RolePlanner, Outcome: outcomeFailed}, {Role: config.RolePlanner, Outcome: outcomeFailed}, {Role: config.RolePlanner, Outcome: outcomeFailed}}
	implFailed := []Attempt{{Role: config.RoleImplementer, Outcome: outcomeFailed}, {Role: config.RoleImplementer, Outcome: outcomeFailed}}
	pushFailed := []Attempt{impl(outcomePushFailed, "", 1), impl(outcomePushFailed, "", 1)}

	for _, tt := range []struct {
		name string
		o    observed
		want actionKind
	}{
		{"handover suggests design", observed{issue: openIssue(), ledger: Ledger{Attempts: []Attempt{handoverStop("design")}}}, actPlanStop},
		{"handover suggests split", observed{issue: openIssue(), ledger: Ledger{Attempts: []Attempt{handoverStop("split")}}}, actPlanStop},
		// Without a pull request only a no-plan issue reaches the implementer unplanned.
		{"spent attempts", observed{issue: openIssue(), noPlan: true, ledger: Ledger{Attempts: []Attempt{
			impl(outcomeChecksFailed, "", 1), impl(outcomeNoProgress, "", 1), impl(outcomeChecksFailed, "", 1),
		}}}, actPlanStop},
		{"review rounds", rejected(nil, impl1, reviewed(outcomeChanges), impl1, reviewed(outcomeChanges), impl1, reviewed(outcomeChanges)), actPlanStop},
		{"review asks for a design", rejected(nil, impl1, reviewed(outcomeDesign)), actPlanStop},

		{"the same handover on a planned issue", observed{issue: openIssue(), plan: inForce, ledger: Ledger{Attempts: []Attempt{planned(), handoverStop("design")}}}, actTriage},
		{"the same rounds on a planned issue", rejected(inForce, impl1, reviewed(outcomeChanges), impl1, reviewed(outcomeChanges), impl1, reviewed(outcomeChanges)), actTriage},
		{"the same design review on a planned issue", rejected(inForce, impl1, reviewed(outcomeDesign)), actTriage},
		{"prerequisite", observed{issue: openIssue(), ledger: Ledger{Attempts: []Attempt{prerequisite}}}, actTriage},
		{"design need", observed{issue: openIssue(), ledger: Ledger{Attempts: []Attempt{design}}}, actTriage},
		{"maintainer need", observed{issue: openIssue(), ledger: Ledger{Attempts: []Attempt{maintainer}}}, actEscalate},
		{"harness failures", observed{issue: openIssue(), ledger: Ledger{Attempts: implFailed}}, actEscalate},
		{"push failures", observed{issue: openIssue(), ledger: Ledger{Attempts: pushFailed}}, actEscalate},
		{"a planner that spent its attempts", observed{issue: openIssue(), ledger: Ledger{Attempts: append(slices.Clone(plannerSpent), handoverStop("design"))}}, actTriage},
		{"a design issue", observed{issue: openIssue(), author: config.RoleDesigner, ledger: Ledger{Attempts: []Attempt{
			{Role: config.RoleDesigner, Outcome: outcomeChecksFailed}, {Role: config.RoleDesigner, Outcome: outcomeChecksFailed}, {Role: config.RoleDesigner, Outcome: outcomeChecksFailed},
		}}}, actTriage},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := derive(tt.o, withTriage); got.kind != tt.want {
				t.Errorf("derive = %s (%s), want %s", got.kind, got.reason, tt.want)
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
	stop    func(head string) []Attempt
	verdict string
}

func deliveryStops() []failedDelivery {
	return []failedDelivery{
		{name: "handover suggests design", stop: func(string) []Attempt { return []Attempt{handoverStop("design")} }},
		{name: "handover suggests split", stop: func(string) []Attempt { return []Attempt{handoverStop("split")} }},
		{
			name: "spent attempts", limits: func(l *config.Limits) { l.Attempts = 1 }, verdict: outcomeChanges,
			stop: func(head string) []Attempt {
				if head == "" {
					return []Attempt{{Role: config.RoleImplementer, Profile: "two/c/low", Outcome: outcomeChecksFailed}}
				}
				return nil
			},
		},
		{name: "review rounds", prOnly: true, limits: func(l *config.Limits) { l.ReviewRounds = 1 }, verdict: outcomeChanges},
		{name: "review asks for a design", prOnly: true, verdict: outcomeDesign},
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
				f.edit(func(st *ghState) { st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: labelNoPlan}) })
				if stop.limits != nil {
					stop.limits(&f.s.config().Limits)
				}
				var attempts []Attempt
				head := ""
				if withPR {
					head = f.approvedPR(write(t, "old-pr.txt"))
					f.clearReviews()
					f.seedReview(Review{Head: head, Verdict: stop.verdict, Profile: "two/d/low", Summary: priorReviewText})
					attempts = append(attempts,
						Attempt{Role: config.RoleImplementer, Profile: "two/c/low", Session: "old-session", Outcome: outcomeDone, Head: head},
						Attempt{Role: config.RoleReviewer, Outcome: stop.verdict, Head: head})
				}
				if stop.stop != nil {
					attempts = append(attempts, stop.stop(head)...)
				}
				f.record(attempts...)

				f.replanStep(actPlanStop)
				entry := f.document().Ledger.last()
				if entry.Role != roleKindling || entry.Outcome != outcomeReplanned || entry.Triage == nil || entry.Replan == nil ||
					!entry.Replan.TriageStarted.Equal(entry.Started) || (entry.Triage.PRDisposition == prKeep) != withPR {
					t.Fatalf("entry = %+v", entry)
				}
				if got := f.state().Issue.Body; got != "Original scope" {
					t.Errorf("the issue body was rewritten: %q", got)
				}
				f.replanStep(actPlan)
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

				f.replanStep(actImplement)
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
				if rounds, _ := o.ledger.rejections(o.planScope(), config.RoleImplementer); rounds != 0 {
					t.Errorf("review rounds after the plan = %d, want 0", rounds)
				}

				// The issue has now had a plan: the same stop goes to triage.
				o.ledger.Attempts = append(slices.Clone(o.ledger.Attempts), handoverStop("design"))
				o.pr, o.review = nil, nil
				if got := derive(o, f.s.config().Limits); got.kind != actTriage {
					t.Errorf("second stop: derive = %s (%s), want triage", got.kind, got.reason)
				}
			})
		}
	}
}
