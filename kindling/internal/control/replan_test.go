package control

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

const (
	priorPlanText   = "Build the obsolete scheduler"
	priorReviewText = "The obsolete scheduler has no expiry rule"
	newPlanText     = "Extend the existing queue"
	scopeChange     = "Remove scheduling from this issue"
	replanReason    = "The scope exceeds a single change"
)

func replanFixture(t *testing.T, results []string, scripts ...string) (*fixture, *scriptedReviewer) {
	t.Helper()
	return setupReplanFixture(newFiling(t), results, scripts...)
}

func setupReplanFixture(f *fixture, results []string, scripts ...string) (*fixture, *scriptedReviewer) {
	f.s.setSlots(1)
	f.s.config().Limits.Triages = 2
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	for _, role := range []string{config.RolePlanner, config.RoleImplementer, config.RoleTriager, config.RoleDesigner} {
		f.s.config().Roles[role] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	}
	f.s.config().Roles[config.RoleReviewer] = config.RoleSpec{Profiles: []string{"two/d/low", "two/c/low"}}
	h := &scriptedReviewer{results: results, scripts: scripts}
	f.fakeDelivery(h)
	f.edit(func(st *ghState) {
		st.Issue.Labels = labelsNamed("kindling", "area/queue")
		st.Issue.Title, st.Issue.Body = "Change issue scope", "Original scope"
		st.Issue.User.Login = "me"
		st.TrackPR = true
	})
	f.initStore()
	return f, h
}

func triageResult(t *testing.T, action, disposition string) string {
	t.Helper()
	return marshal(t, replanDecision(action, disposition))
}

func replanDecision(action, disposition string) ledger.Triage {
	decision := ledger.Triage{
		Action: action, Reason: replanReason, Guidance: scopeChange, PRDisposition: disposition,
		ReplacementBody: formBody("The issue now covers the queue.", "the queue expires leases."),
		Defect:          issue.DefectNone,
	}
	if action == ledger.TriageSplit {
		decision.Title, decision.Body = "Extract the lease parser", formBody("Read lease files.", "malformed leases are rejected.")
	}
	return decision
}

func planResult(t *testing.T) string {
	t.Helper()
	return marshal(t, plannerResult{Status: "plan", Plan: newPlanText})
}

var replanDelivery = mustTemplated(author.ImplementerResult{Status: ledger.OutcomeDone, Summary: "The replacement scope is delivered.", CommitSubject: "Extend the queue"})

func (f *fixture) seedReplan(priorVerdict string, stop ledger.Attempt) string {
	f.t.Helper()
	var head string
	if priorVerdict != "" {
		head = f.approvedPR(write(f.t, "old-pr.txt"))
	}
	p := planned()
	value := issue.Plan{Started: p.Started, Text: priorPlanText}
	if err := f.s.recordDisplay(context.Background(), 7, func(d *issue.Document) {
		issue.AddRecord(&d.Plans, value, 7, issue.KeyMarker(issue.KindPlan, ledger.TimeKey(p.Started)), renderPlan(value))
	}); err != nil {
		f.t.Fatal(err)
	}
	if head != "" {
		f.clearReviews()
		f.seedReview(issue.Review{Head: head, Verdict: priorVerdict, Profile: "two/d/low", Summary: priorReviewText})
	}
	attempts := []ledger.Attempt{p}
	if head != "" {
		attempts = append(attempts, doneRow(config.RoleImplementer, withProfile("two/c/low"), withHead(head), func(a *ledger.Attempt) { a.Session = "old-session" }), reviewRow(config.RoleReviewer, priorVerdict, head))
	}
	if stop.Role != "" {
		attempts = append(attempts, stop)
	}
	f.record(attempts...)
	return head
}

func (f *fixture) replanStep(want actionKind) {
	f.t.Helper()
	if next := f.next(); next.kind != want {
		f.t.Fatalf("next = %s (%s), want %s, ledger %q", next.kind, next.reason, want, f.outcomes())
	}
	f.must()
	f.s.jobs.Wait()
}

func (f *fixture) restartReplan() {
	f.t.Helper()
	f.restart()
	f.reopenStore()
}

func (f *fixture) resyncReplanScheduled() bool {
	f.edit(func(st *ghState) { st.ListIssues = true })
	f.s.resync(context.Background())
	scheduled := f.s.queued(7)
	f.edit(func(st *ghState) { st.ListIssues = false })
	f.s.resetScheduler()
	return scheduled
}

func briefHas(t *testing.T, brief string, present, absent []string) {
	t.Helper()
	for _, text := range present {
		if !strings.Contains(brief, text) {
			t.Errorf("brief missing %q:\n%s", text, brief)
		}
	}
	for _, text := range absent {
		if strings.Contains(brief, text) {
			t.Errorf("brief includes old material %q:\n%s", text, brief)
		}
	}
}

func plannerSplitNeed() ledger.Need {
	return ledger.Need{
		Kind:    ledger.NeedSplit,
		Summary: "Extract the lease parser",
		What:    formBody("Read lease files.", "malformed leases are rejected."),
		State:   "Use the parser in the queue and expire leases.",
		Why:     "The parser can be tested and merged before the queue calls it.",
		Tools:   []string{},
	}
}

// The planner's request must reach triage before filing or implementation.
// The source waits for the filed part and a fresh plan before delivery.
func TestPlannerSplitWaitsForPartAndFreshPlan(t *testing.T) {
	need := plannerSplitNeed()
	f, h := replanFixture(t, []string{
		marshal(t, plannerResult{Status: "stopped", Need: need}),
		triageResult(t, ledger.TriageSplit, ""),
		planResult(t),
	})

	f.replanStep(actPlan)
	f.replanStep(actTriage)
	if len(h.specs) != 2 || len(f.created()) != 0 {
		t.Fatalf("calls %d, filed %d, want planner and triager before filing", len(h.specs), len(f.created()))
	}
	briefHas(t, h.specs[1].Brief, []string{need.Summary, need.What, need.Why, "**Remains.** " + need.State}, nil)
	f.replanStep(actUnblock)

	filed := f.created()
	st := f.state()
	if len(filed) != 1 || filed[0].Title != need.Summary || !slices.Equal(st.Edges[7], []int{filed[0].Number}) {
		t.Fatalf("filed %+v, blockers %v, want the first part blocking the source", filed, st.Edges[7])
	}
	if !strings.Contains(st.Issue.Body, "the queue expires leases.") {
		t.Fatalf("the source was not rewritten for the remainder: %q", st.Issue.Body)
	}
	f.replanStep(actWait)
	if len(h.specs) != 2 {
		t.Fatalf("a role ran while the part was open, got %d calls", len(h.specs))
	}

	f.edit(func(st *ghState) { st.update(filed[0].Number, func(i *github.Issue) { i.State = "closed" }) })
	f.replanStep(actPlan)
	briefHas(t, h.specs[2].Brief, []string{"the queue expires leases.", scopeChange}, nil)
	if next := f.next(); next.kind != actImplement {
		t.Fatalf("next = %s (%s), want implementation after planning the remainder", next.kind, next.reason)
	}
	d := f.document()
	if plan := d.LatestPlan(); plan == nil || plan.Text != newPlanText || d.Ledger.Last().Outcome != ledger.OutcomeDone {
		t.Fatalf("the fresh plan was not recorded: %+v, ledger %q", plan, f.outcomes())
	}
}

// A declined split should put triage's guidance in the next planner's brief.
func TestPlannerSplitRetryIncludesTriageGuidance(t *testing.T) {
	const guidance = "Plan the parser and its caller together because they share a private format."
	f, h := replanFixture(t, []string{
		marshal(t, plannerResult{Status: "stopped", Need: plannerSplitNeed()}),
		marshal(t, ledger.Triage{Action: ledger.TriageRetry, Reason: "The first part cannot land alone.", Guidance: guidance, Defect: issue.DefectNone}),
		planResult(t),
	})

	f.replanStep(actPlan)
	f.replanStep(actTriage)
	f.replanStep(actUnblock)
	f.replanStep(actPlan)
	briefHas(t, h.specs[2].Brief, []string{guidance}, nil)
	if next := f.next(); next.kind != actImplement || len(f.created()) != 0 {
		t.Fatalf("next = %s (%s), filed %d, want implementation of the whole issue", next.kind, next.reason, len(f.created()))
	}
}

// Replanning supersedes an earlier deferral, even when no planner has run
// since the deferral was granted to the implementer.
func TestReplacementPlannerOmitsSupersededTriageGuidance(t *testing.T) {
	retry := ledger.Triage{Action: ledger.TriageRetry, Reason: "Expiry is now supported.", Guidance: "Extend the original lease format."}
	need := ledger.Need{
		Kind: ledger.NeedPrerequisite, Summary: "A separate lease change is needed",
		What: "The queue depends on a change to the lease format.", Why: "The format changes independently of the queue.",
	}
	f, h := replanFixture(t, []string{
		marshal(t, retry),
		mustTemplated(author.ImplementerResult{Status: "stopped", Need: need}),
		triageResult(t, ledger.TriageRedo, ""),
		planResult(t),
	})
	f.seedReplan("", stoppedRow(config.RoleImplementer, need, withDetail("")))

	f.replanStep(actTriage)
	f.replanStep(actUnblock)
	f.replanStep(actImplement)
	briefHas(t, h.specs[1].Brief, []string{retry.Guidance}, nil)
	f.replanStep(actTriage)
	f.replanStep(actUnblock)
	f.replanStep(actPlan)
	briefHas(t, h.specs[3].Brief, []string{replanReason, scopeChange}, []string{retry.Reason, retry.Guidance})
}

func TestPlannerSplitRefusesMissingFirstPart(t *testing.T) {
	need := plannerSplitNeed()
	need.What = ""
	result := marshal(t, plannerResult{Status: "stopped", Need: need})
	f, h := replanFixture(t, []string{result, result})

	f.replanStep(actPlan)
	if len(h.specs) != 2 {
		t.Fatalf("got %d calls, want a planner and a repair turn", len(h.specs))
	}
	briefHas(t, h.specs[1].Brief, []string{"what must contain 1 to 4000 characters"}, nil)
	last := f.document().Ledger.Last()
	if last == nil || last.Outcome != ledger.OutcomeFailed || !last.Refused || last.Need != nil {
		t.Fatalf("invalid split recorded as %+v, want a refused result", last)
	}
}

func TestPlannerLengthDoesNotTriggerSplit(t *testing.T) {
	plan := strings.Repeat("Extend the queue.\n", 500)
	f, _ := replanFixture(t, []string{marshal(t, plannerResult{Status: "plan", Plan: plan})})

	f.replanStep(actPlan)
	d := f.document()
	got := d.LatestPlan()
	if d.Ledger.Last().Outcome != ledger.OutcomeDone || got == nil || got.Text != plan {
		t.Fatalf("the long plan was not recorded, ledger %q", f.outcomes())
	}
	if next := f.next(); next.kind != actImplement {
		t.Fatalf("next = %s (%s), want implementation of the long plan", next.kind, next.reason)
	}
}

// A planner split must still go through final triage when either bound is
// spent, and the maintainer decision must become Action needed.
func TestPlannerSplitRespectsTriageBounds(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
	}{
		{"allowance", "spent its ordinary triage allowance"},
		{"generation", "ends a chain of issues that triage filed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := replanFixture(t, []string{
				marshal(t, plannerResult{Status: "stopped", Need: plannerSplitNeed()}),
				marshal(t, ledger.Triage{
					Action: ledger.TriageMaintainer, Reason: "The issue needs a scope decision.",
					Summary: "Decide what can land first", Why: "Kindling cannot apply another split.",
					Do: "Record the decision in the issue body.", Category: "requirement",
				}),
			})
			if tc.name == "allowance" {
				var attempts []ledger.Attempt
				for range f.s.config().Limits.Triages {
					attempts = append(attempts, doneRow(config.RoleTriager),
						kindlingRow(ledger.OutcomeDeferred))
				}
				f.record(attempts...)
			} else {
				f.markOrigin(issue.Origin{For: 9, Key: "lease-format", Generation: maxTriageGeneration})
			}

			f.replanStep(actPlan)
			if next := f.next(); next.kind != actTriage || !triageOf(next).Final {
				t.Fatalf("next = %+v, want final triage", next)
			}
			f.replanStep(actTriage)
			briefHas(t, h.specs[1].Brief, []string{tc.reason, "Return `existing`", "return `maintainer`"}, nil)
			f.replanStep(actEscalate)
			d := f.document()
			assertHeld(t, f)
			if len(f.created()) != 0 ||
				d.Ledger.SpentAttempts(config.RoleImplementer) != 0 {
				t.Fatalf("ledger %q, labels %q, filed %d, want Action needed before filing or implementation",
					f.outcomes(), f.labels(), len(f.created()))
			}
		})
	}
}

// An earlier replan must stay deferred even when GitHub accepts the links
// but omits them from the next observation. Closing only one is insufficient.
func TestReplanWaitsForAllRecordedPrerequisites(t *testing.T) {
	blockers := []int{32, 39, 43}
	f, h := replanFixture(t, []string{
		triageResult(t, ledger.TriageRedo, ""),
		marshal(t, plannerResult{Status: "stopped", Need: ledger.Need{
			Kind: ledger.NeedPrerequisite, Summary: "The plan needs three changes",
			What: "Issues #32, #39 and #43 provide the required records.",
			Why:  "Those records are absent from the default branch.",
		}}),
		marshal(t, ledger.Triage{Action: ledger.TriageExisting, BlockedBy: []int{32, 39, 43, 39}, Reason: "All three changes must land.", Defect: issue.DefectNone}),
	})
	f.seedReplan("", stoppedRow(config.RoleImplementer, ledger.Need{
		Kind: ledger.NeedPrerequisite, Summary: "Check the scope against the default branch",
	}, withDetail("")))
	for _, n := range blockers {
		f.add(github.Issue{Number: n})
	}
	f.replanStep(actTriage)
	f.replanStep(actUnblock)
	f.replanStep(actPlan)
	f.replanStep(actTriage)
	f.edit(func(st *ghState) { st.HideEdges = 7 })
	f.replanStep(actUnblock)

	if st := f.state(); !slices.Equal(st.Hidden[7], blockers) || len(st.Edges[7]) != 0 {
		t.Fatalf("hidden links = %v, visible links = %v, want only hidden links %v", st.Hidden[7], st.Edges[7], blockers)
	}
	history := f.document().Ledger
	last := history.Last()
	if last.Outcome != ledger.OutcomeDeferred || !slices.Equal(last.Blockers, blockers) || !strings.Contains(last.Detail, "#32, #39, #43") {
		t.Fatalf("deferral = %+v, want all prerequisites recorded", last)
	}
	if len(f.commentsOn(7, "**Blocked by #32, #39, #43.**")) != 1 {
		t.Error("the status comment should name all prerequisites")
	}

	wait := func(reason string) {
		t.Helper()
		if next := f.next(); next.kind != actWait || next.reason != reason {
			t.Fatalf("next = %s (%s), want to wait with %q", next.kind, next.reason, reason)
		}
		f.replanStep(actWait)
	}
	wait("blocked by #32, #39, #43")
	wait("blocked by #32, #39, #43")
	f.restartReplan()
	wait("blocked by #32, #39, #43")

	f.edit(func(st *ghState) { st.update(32, func(i *github.Issue) { i.State = "closed" }) })
	wait("blocked by #39, #43")
	f.edit(func(st *ghState) {
		for _, n := range []int{39, 43} {
			st.update(n, func(i *github.Issue) { i.State = "closed" })
		}
	})
	if next := f.next(); next.kind != actPlan {
		t.Errorf("next = %s (%s), want to resume planning", next.kind, next.reason)
	}
	assertNoStatements(t, f)
	assertNotHeld(t, f)
	if len(h.specs) != 3 {
		t.Errorf("got %d model calls and %d escalations while deferred", len(h.specs), len(f.statements()))
	}
}

// A decision containing a closed issue must be refused before creating any
// links, even if an earlier number is a valid prerequisite.
func TestTriageRefusesPartiallyValidPrerequisites(t *testing.T) {
	f := newFiling(t)
	f.add(github.Issue{Number: 32})
	f.add(github.Issue{Number: 39, State: "closed"})
	f.record(triageRow(ledger.Triage{
		Action: ledger.TriageExisting, BlockedBy: []int{32, 39},
	}))
	f.replanStep(actUnblock)

	history := f.document().Ledger
	if last := history.Last(); last.Outcome != ledger.OutcomeRefused || !strings.Contains(last.Detail, "#39 is not an open issue") {
		t.Errorf("last attempt = %+v, want a refusal naming #39", last)
	}
	if got := f.writes("POST issues/7/dependencies/blocked_by"); got != 0 {
		t.Errorf("wrote %d dependency links before validation finished", got)
	}
}

func TestLegacyDeferralWaitsAndCreditsWithoutVisibleLink(t *testing.T) {
	f := newFiling(t)
	f.add(github.Issue{Number: 32})
	f.record(ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Blocker: 32})
	f.restartReplan()

	for _, tc := range []struct {
		state  string
		next   actionKind
		credit int
	}{
		{"open", actWait, 0},
		{"closed", actPlan, 2},
	} {
		f.edit(func(st *ghState) { st.update(32, func(i *github.Issue) { i.State = tc.state }) })
		o, err := f.s.observe(context.Background(), 7)
		if err != nil {
			t.Fatal(err)
		}
		if next := derive(o, f.s.config().Limits); next.kind != tc.next {
			t.Errorf("with #32 %s, next = %s (%s), want %s", tc.state, next.kind, next.reason, tc.next)
		}
		if allowance := attemptAllowance(o.Ledger, config.RoleImplementer, 1, o.blockedBy); allowance != 1+tc.credit {
			t.Errorf("with #32 %s, allowance = %d, want %d", tc.state, allowance, 1+tc.credit)
		}
	}
}

// Reject a missing blocker aborting observation or hiding a later open blocker.
func TestDeletedDeferralBlockerDoesNotBlock(t *testing.T) {
	f := newFiling(t)
	f.add(github.Issue{Number: 32})
	f.add(github.Issue{Number: 39})
	f.record(ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Blockers: []int{32, 39}})
	f.edit(func(st *ghState) { delete(st.Others, 32) })

	o, err := f.s.observe(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(o.blockedBy, []int{39}) {
		t.Fatalf("blockers = %v, want only #39", o.blockedBy)
	}
	if next := derive(o, f.s.config().Limits); next.kind != actWait {
		t.Fatalf("next = %s (%s), want to wait", next.kind, next.reason)
	}

	f.edit(func(st *ghState) { st.update(39, func(i *github.Issue) { i.State = "closed" }) })
	if next := f.next(); next.kind != actPlan {
		t.Fatalf("next = %s (%s), want to resume planning", next.kind, next.reason)
	}
}

// Reject treating a failed read as evidence that a recorded blocker is gone.
func TestRecordedBlockerReadFailure(t *testing.T) {
	f := newFiling(t)
	f.add(github.Issue{Number: 32})
	f.record(ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Blocker: 32})
	f.edit(func(st *ghState) { st.FailOn = "GET issues/32" })

	_, err := f.s.observe(context.Background(), 7)
	if err == nil || !strings.Contains(err.Error(), "observe recorded blocker #32") {
		t.Fatalf("observe error = %v, want the recorded blocker read failure", err)
	}
}

func TestTriageFilesTaskWithDependency(t *testing.T) {
	for _, state := range []string{"open", "closed"} {
		t.Run(state, func(t *testing.T) {
			f, _ := replanFixture(t, []string{marshal(t, ledger.Triage{
				Action: ledger.TriageTask, Title: "Adapt the lease parser", Defect: issue.DefectNone,
				Reason:    "The source needs a lease parser that accepts typed needs.",
				Body:      formBody("Use the typed Need when parsing leases.", "the parser accepts leases with typed needs."),
				BlockedBy: []int{30},
			})})
			f.add(github.Issue{Number: 30, State: state, Title: "Add the typed Need"})
			f.record(endedRow(config.RoleImplementer, "blocked", withDetail("The lease parser needs a separate change.")))

			f.replanStep(actTriage)
			f.replanStep(actUnblock)

			st, filed := f.state(), f.created()
			if state == "closed" {
				assertNotHeld(t, f)
				if len(filed) != 0 {
					t.Fatalf("closed blocker should be refused without a label or filed work: writes %v", st.Writes)
				}
				if next := f.next(); next.kind != actTriage || !strings.Contains(next.reason, "#30 is not an open issue") {
					t.Errorf("next = %s (%s), want triage again with the refusal", next.kind, next.reason)
				}
				return
			}
			if len(filed) != 1 {
				t.Fatalf("filed %d issues, want 1: writes %v", len(filed), st.Writes)
			}
			part := filed[0].Number
			if !slices.Equal(st.Edges[part], []int{30}) || !slices.Equal(st.Edges[7], []int{part}) {
				t.Errorf("dependencies = %v, want #%d blocked by #30 and #7 blocked by #%d", st.Edges, part, part)
			}
		})
	}
}

// A kept pull request may have a new head or the same head. Neither its old
// approval nor its old design rejection can decide the new plan's delivery.
// Reject skipping title-only edits, losing them on restart, or using an
// unchanged attempt's proposed subject instead of the existing head's subject.
func TestReplanKeepStartsFullReview(t *testing.T) {
	for _, tc := range []struct {
		name, verdict string
		failEdit      bool
	}{
		{name: "unchanged head", verdict: ledger.OutcomeApprove},
		{name: "retry unchanged head edit", verdict: ledger.OutcomeApprove, failEdit: true},
		{name: "title-only edit", verdict: ledger.OutcomeDesign},
		{name: "retry title-only edit", verdict: ledger.OutcomeDesign, failEdit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			verdict := tc.verdict
			change := "test -e old-pr.txt"
			stop := stoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "scope needs triage", What: "scope needs triage"})
			if verdict == ledger.OutcomeDesign {
				stop = attemptRow("")
				change += "\nprintf replacement > replacement.txt"
			}
			f, h := replanFixture(t, []string{
				triageResult(t, ledger.TriageChange, ledger.PrKeep), planResult(t), replanDelivery, reviewResultJSON(ledger.OutcomeApprove),
			}, "", "", change)
			f.s.config().Limits.Attempts = 1
			if verdict == ledger.OutcomeApprove {
				f.s.config().Limits.Attempts = 2
				// Using a different profile on the same head must leave
				// independence tied to the writer in the original ledger.
				f.s.config().Roles[config.RoleImplementer] = config.RoleSpec{Profiles: []string{"two/d/low"}}
			}
			head := f.seedReplan(verdict, stop)

			f.replanStep(actTriage)
			f.replanStep(actUnblock)
			f.replanStep(actPlan)
			const priorTitle = "Previous pull request title"
			wantTitle := f.repo.Run(f.repo.Origin, "log", "-1", "--format=%s", head)
			if verdict == ledger.OutcomeDesign {
				wantTitle = "Extend the queue"
			}
			f.edit(func(st *ghState) {
				st.PRTitle = priorTitle
				if verdict == ledger.OutcomeDesign {
					st.PRBody = deliveryPRBody(7, "The replacement scope is delivered.")
				}
				if tc.failEdit {
					st.FailOn = "PATCH pulls/70"
				}
			})
			f.replanStep(actImplement)
			if tc.failEdit {
				if got := f.state().PRTitle; got != priorTitle {
					t.Fatalf("title after failed edit = %q, want %q", got, priorTitle)
				}
				f.restartReplan()
				f.replanStep(actOpenPR)
			}
			if got := f.state().PRTitle; got != wantTitle {
				t.Fatalf("kept pull request title = %q, want %q", got, wantTitle)
			}
			f.replanStep(actReview)

			if len(h.specs) != 4 {
				t.Fatalf("got %d model calls with ledger %s", len(h.specs), f.outcomes())
			}
			briefHas(t, h.specs[0].Brief, []string{priorPlanText, priorReviewText, head}, nil)
			briefHas(t, h.specs[1].Brief, []string{priorPlanText, priorReviewText, scopeChange, "queue expires leases"}, nil)
			briefHas(t, h.specs[2].Brief, []string{newPlanText, "pull request #70"}, []string{priorPlanText, priorReviewText, scopeChange})
			briefHas(t, h.specs[3].Brief, []string{newPlanText, "full review"}, []string{priorReviewText, "Earlier review"})
			if h.specs[2].Resume != "" || h.specs[3].Profile.Model != "d" {
				t.Errorf("author resumed %q, reviewer profile %s", h.specs[2].Resume, h.specs[3].Profile)
			}
			st := f.state()
			if st.PR.Number != 70 || f.writes("POST pulls") != 0 || !strings.Contains(st.PRBody, "replacement scope is delivered") {
				t.Errorf("kept PR not updated: %+v, writes %v", st.PR, st.Writes)
			}
			if got := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7)); (got == head) != (verdict == ledger.OutcomeApprove) {
				t.Errorf("%s kept PR head %s, prior head %s", verdict, got, head)
			}
			if len(f.commentsOn(7, priorPlanText)) != 1 || len(f.commentsOn(7, newPlanText)) != 1 {
				t.Error("both the prior plan and the replacement should remain readable")
			}
			if f.next().kind != actMerge {
				t.Errorf("fresh approval did not make PR mergeable: %q", f.outcomes())
			}
		})
	}
}

// The current plan gets its own round limit and retains the PR's previous
// reviewer if that profile is still independent of the replacement writer.
func TestReplanKeepStartsWithFreshReviewAllowance(t *testing.T) {
	raw := reviewResultJSON(ledger.OutcomeChanges, blockingAt("replacement.txt", 1, issue.GroundDoneWhen, 0))
	f, h := replanFixture(t, []string{
		triageResult(t, ledger.TriageChange, ledger.PrKeep), planResult(t), replanDelivery,
		raw, confirmReview(raw),
		replanDelivery,
	}, "", "", "printf 'replacement\\n' > replacement.txt", "", "", "printf 'fixed\\n' > replacement.txt")
	f.s.config().Limits.ReviewRounds = 2
	f.s.config().Roles[config.RoleReviewer] = config.RoleSpec{Profiles: []string{"two/c/low", "two/d/low"}}
	f.s.config().Models["two/e"] = config.Model{Family: "z"}
	f.s.config().Roles[config.RoleImplementer] = config.RoleSpec{Profiles: []string{"two/e/low"}}
	f.seedReplan(ledger.OutcomeChanges, attemptRow(""))
	head := f.repo.Commit(issue.BranchName(7), map[string]string{"old-pr.txt": "Answer the first review.\n"}, "Answer the first review")
	f.seedReview(issue.Review{Head: head, Verdict: ledger.OutcomeChanges, Profile: "two/d/low", Summary: priorReviewText})
	f.record(append(f.ledger(),
		doneRow(config.RoleImplementer, withProfile("two/c/low"), withHead(head)),
		reviewRow(config.RoleReviewer, ledger.OutcomeChanges, head, withProfile("two/d/low")),
	)...)

	f.replanStep(actTriage)
	f.replanStep(actUnblock)
	f.replanStep(actPlan)
	f.replanStep(actImplement)
	f.replanStep(actReview)
	f.replanStep(actImplement)

	if len(h.specs) != 6 {
		t.Fatalf("got %d model calls, ledger %q", len(h.specs), f.outcomes())
	}
	if got := h.specs[3].Profile.String(); got != "two/d/low" {
		t.Errorf("first review of the replacement used %s, want the PR's previous independent reviewer", got)
	}
	briefHas(t, h.specs[5].Brief, []string{"Review findings", "defect at replacement.txt:1"}, []string{priorReviewText})
}

// A lost successful push must deliver the checked head even when the next
// attempt would be outside the author allowance.
func TestReplanKeepRecoversLostPushResponse(t *testing.T) {
	f, h := setupReplanFixture(newSerialFiling(t), []string{
		triageResult(t, ledger.TriageChange, ledger.PrKeep), planResult(t), replanDelivery, reviewResultJSON(ledger.OutcomeApprove),
	}, "", "", "printf 'replacement\\n' > replacement.txt")
	f.s.config().Limits.Attempts = 1
	before := f.seedReplan(ledger.OutcomeDesign, attemptRow(""))
	f.replanStep(actTriage)
	f.replanStep(actUnblock)
	f.replanStep(actPlan)

	f.interruptPush(true)
	f.replanStep(actImplement)
	if got := f.lastAttempt(config.RoleImplementer).Outcome; got != ledger.OutcomePushing {
		t.Fatalf("outcome after lost response = %s, want pushing", got)
	}

	after := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
	if after == before || f.repo.Run(f.repo.Origin, "show", after+":replacement.txt") != "replacement" {
		t.Fatal("the push did not persist the replacement")
	}
	f.must() // settle in the same process and update the kept pull request
	if f.writes("PATCH pulls/70") != 1 || !strings.Contains(f.state().PRBody, "The replacement scope is delivered.") {
		t.Fatalf("kept PR was not updated with the replacement: %q", f.state().Writes)
	}
	f.replanStep(actReview)
	if len(h.specs) != 4 || f.state().PR.Number != 70 || f.next().kind != actMerge {
		t.Fatalf("checked delivery on the kept PR did not reach fresh approval: %q", f.outcomes())
	}
}

// interruptPush captures the durable issue document at the boundary and
// returns an error either before the remote write or after it has landed.
func (f *fixture) interruptPush(land bool) string {
	t := f.t
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	snapshot := filepath.Join(t.TempDir(), "before-push.db")
	// The snapshot is copied at the push boundary after the write commits.
	const losePushResponse = `#!/bin/sh
for arg do
	if [ "$arg" = push ]; then
		cp "$KINDLING_TEST_STORE" "$KINDLING_TEST_PUSH_SNAPSHOT" || exit $?
		if [ -f "$KINDLING_TEST_STORE-wal" ]; then
			cp "$KINDLING_TEST_STORE-wal" "$KINDLING_TEST_PUSH_SNAPSHOT-wal" || exit $?
		fi
		if [ "$KINDLING_TEST_LAND_PUSH" = yes ]; then
			"$KINDLING_TEST_GIT" "$@" || exit $?
		fi
		exit 1
	fi
done
exec "$KINDLING_TEST_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(losePushResponse), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KINDLING_TEST_GIT", git)
	t.Setenv("KINDLING_TEST_STORE", f.s.store.Path())
	t.Setenv("KINDLING_TEST_PUSH_SNAPSHOT", snapshot)
	t.Setenv("KINDLING_TEST_LAND_PUSH", "")
	if land {
		t.Setenv("KINDLING_TEST_LAND_PUSH", "yes")
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return snapshot
}

// stallPush logs each offered refspec and stalls until the caller cancels Git.
// Unsetting the stall marker lets later pushes go through while still logging.
func (f *fixture) stallPush(land bool) (marker, log string) {
	t := f.t
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin, state := t.TempDir(), t.TempDir()
	marker = filepath.Join(state, "push-stalled")
	log = filepath.Join(state, "push-log")
	const stall = `#!/bin/sh
log_push() {
	while [ "$#" -gt 0 ] && [ "$1" != push ]; do
		shift
	done
	[ "$#" -gt 0 ] || return 1
	printf '%s\n' "$3" >> "$KINDLING_TEST_PUSH_LOG" || exit 1
}
if log_push "$@" && [ -n "$KINDLING_TEST_PUSH_STALL" ]; then
	if [ "$KINDLING_TEST_PUSH_LAND" = yes ]; then
		"$KINDLING_TEST_GIT" "$@" || exit $?
	fi
	: > "$KINDLING_TEST_PUSH_STALL" || exit 1
	exec sleep 30
fi
exec "$KINDLING_TEST_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(stall), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KINDLING_TEST_GIT", git)
	t.Setenv("KINDLING_TEST_PUSH_STALL", marker)
	t.Setenv("KINDLING_TEST_PUSH_LOG", log)
	t.Setenv("KINDLING_TEST_PUSH_LAND", "")
	if land {
		t.Setenv("KINDLING_TEST_PUSH_LAND", "yes")
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return marker, log
}

// A lost close response must leave one closure, one explanation and no
// branch. The next author must start on the default branch and open a new PR.
func TestReplanCloseRecoversLostResponse(t *testing.T) {
	f, h := replanFixture(t, []string{triageResult(t, ledger.TriageChange, ledger.PrClose), planResult(t), replanDelivery},
		"", "", "test ! -e old-pr.txt\nprintf replacement > replacement.txt")
	f.seedReplan(ledger.OutcomeDesign, attemptRow(""))
	f.replanStep(actTriage)
	f.edit(func(st *ghState) { st.Lost, st.FailOn = true, "PATCH pulls/70" })
	if err := f.reconcile(); err == nil || f.state().PR.State != "closed" || !branchPushed(f) {
		t.Fatalf("lost response did not leave a closed PR and the original branch: %v", err)
	}

	f.restartReplan()
	f.replanStep(actUnblock)
	if f.writes("PATCH pulls/70") != 1 || len(f.commentsOn(70, replanReason)) != 1 || branchPushed(f) {
		t.Fatalf("close did not settle exactly once: writes %q, branch present %v", f.state().Writes, branchPushed(f))
	}
	f.edit(func(st *ghState) {
		delete(st.Comments, 7)
		delete(st.Comments, 70)
	})
	f.replanStep(actPlan)
	f.replanStep(actImplement)
	briefHas(t, h.specs[1].Brief, []string{priorReviewText, priorPlanText}, nil)
	briefHas(t, h.specs[2].Brief, []string{newPlanText, "default branch"}, []string{priorPlanText, priorReviewText})
	if st := f.state(); st.PR.Number == 70 || st.PR.State != "open" {
		t.Errorf("delivery did not open a different pull request: %+v", st.PR)
	}
}

func TestReplanRefusesInvalidOrChangedPullRequest(t *testing.T) {
	for _, changed := range []bool{false, true} {
		name := "missing disposition"
		disposition := ""
		if changed {
			name, disposition = "changed head", ledger.PrClose
		}
		t.Run(name, func(t *testing.T) {
			f, _ := replanFixture(t, []string{triageResult(t, ledger.TriageRedo, disposition)})
			f.seedReplan(ledger.OutcomeDesign, attemptRow(""))
			f.replanStep(actTriage)
			if changed {
				f.repo.Commit(issue.BranchName(7), map[string]string{"elsewhere.txt": "updated"}, "another push")
				f.repo.Run(f.repo.Origin, "checkout", "-q", "main")
			}
			f.replanStep(actUnblock)
			st := f.state()
			assertNotHeld(t, f)
			if f.next().kind != actTriage || st.Issue.Body != "Original scope" || st.PR.State != "open" || f.writes("PATCH pulls/70") != 0 || !branchPushed(f) {
				t.Errorf("invalid decision did not leave the work intact: issue %+v, PR %+v, writes %v", st.Issue, st.PR, st.Writes)
			}
		})
	}
}

// Only the replacement issue body must fit on GitHub. Prior attempts and
// the full decision survive independently of the ledger display.
func TestReplanChecksGitHubBodyLimit(t *testing.T) {
	for _, tc := range []struct {
		name            string
		prior, decision int
		refused         bool
	}{
		{"oversized issue body", 0, 66 << 10, true},
		{"fits despite large prior attempts", 28 << 10, 50 << 10, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decision := replanDecision(ledger.TriageRedo, ledger.PrClose)
			decision.ReplacementBody = formBody(strings.Repeat("x", tc.decision), "the queue expires leases.")
			f, h := replanFixture(t, []string{marshal(t, decision)})
			f.seedReplan(ledger.OutcomeDesign, attemptRow(""))
			if tc.prior != 0 {
				if err := f.s.appendAttempt(context.Background(), nil, 7, reviewRow(config.RoleReviewer, ledger.OutcomeApprove, "", withDetail(strings.Repeat("p", tc.prior)))); err != nil {
					t.Fatal(err)
				}
			}

			f.replanStep(actTriage)
			if entries := f.ledger(); entries[len(entries)-1].Role != config.RoleTriager {
				t.Fatalf("the refused decision did not count as a triage attempt: %s", f.outcomes())
			}
			f.restartReplan()
			f.replanStep(actUnblock)

			st := f.state()
			if !tc.refused {
				assertNotHeld(t, f)
				if len(h.specs) != 1 || st.Issue.Body != strings.TrimSpace(decision.ReplacementBody) || st.PR.State != "closed" {
					t.Fatalf("the stored replan did not apply: writes %v, ledger %s", st.Writes, f.outcomes())
				}
				return
			}
			assertNotHeld(t, f)
			if len(h.specs) != 1 || st.Issue.Body != "Original scope" || st.PR.State != "open" {
				t.Fatalf("oversize decision did not preserve the original work: %s", f.outcomes())
			}
			if next := f.next(); next.kind != actTriage || !strings.Contains(next.reason, "exceeds GitHub's body limit") {
				t.Errorf("next = %s, %q, want triage with the refusal", next.kind, next.reason)
			}
		})
	}
}

func TestReplanRejectsMissingScopeBeforeWrites(t *testing.T) {
	for _, tc := range []struct {
		name, action string
	}{
		{"replacement is blank", ledger.TriageRedo},
		{"split first part has no Done when", ledger.TriageSplit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decision := replanDecision(tc.action, ledger.PrClose)
			const original = "Original scope"
			if tc.action == ledger.TriageRedo {
				decision.ReplacementBody = "  "
			} else {
				decision.Body = "The first part reads leases."
			}
			f, _ := replanFixture(t, []string{marshal(t, decision)})
			f.seedReplan(ledger.OutcomeDesign, attemptRow(""))
			f.addEpic(20)
			f.edit(func(st *ghState) {
				st.Issue.Body, st.Parent = original, 20
			})

			f.replanStep(actTriage)
			f.replanStep(actUnblock)

			st := f.state()
			assertNotHeld(t, f)
			if f.next().kind != actTriage || st.Issue.Body != original || st.PR.State != "open" || !branchPushed(f) || f.writes("PATCH issues/7") != 0 || f.writes("POST issues") != 0 || f.writes("PATCH pulls/70") != 0 {
				t.Errorf("invalid scope changed the source, filed work or applied the disposition: %v", st.Writes)
			}
		})
	}
}

// A split must find its own issue after a lost response even if a similar
// issue exists or the issue it filed has already closed.
func TestReplanSplitRecoversFilingAndWaits(t *testing.T) {
	for _, tc := range []struct {
		name, failure      string
		epic, closed, keep bool
	}{
		{"standalone after create", "POST issues", false, false, false},
		{"sibling after link", "POST issues/7/dependencies/blocked_by", true, false, false},
		{"closed after create", "POST issues", false, true, false},
		{"kept pull request after link", "POST issues/7/dependencies/blocked_by", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disposition, verdict := "", ""
			authorScript := "test ! -e old-pr.txt"
			if tc.keep {
				disposition, verdict = ledger.PrKeep, ledger.OutcomeDesign
				authorScript = "test -e old-pr.txt"
			}
			f, h := replanFixture(t, []string{triageResult(t, ledger.TriageSplit, disposition), planResult(t), replanDelivery},
				"", "test ! -e old-pr.txt", authorScript+"\nprintf replacement > replacement.txt")
			f.seedReplan(verdict, stoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "split the work", What: "split the work"}))
			f.add(github.Issue{Number: 30, Title: "Extract the lease parser", Body: formBody("Read lease files.", "malformed leases are rejected.")})
			if tc.epic {
				f.addEpic(20)
				sibling := github.Issue{ID: 21000, Number: 21, State: "open", Body: "**Accepts:** #20"}
				f.add(sibling)
				f.edit(func(st *ghState) {
					st.Parent, st.Parents = 20, map[int]int{21: 20}
					st.SubIssues = map[int][]github.Issue{20: {st.Issue, sibling}}
				})
			}
			f.replanStep(actTriage)
			f.edit(func(st *ghState) { st.Lost, st.FailOn = true, tc.failure })
			if err := f.reconcile(); err == nil || len(f.created()) != 1 {
				t.Fatalf("failure did not persist the first filing: %v, writes %q", err, f.state().Writes)
			}
			part := f.created()[0].Number
			if tc.closed {
				f.edit(func(st *ghState) { st.update(part, func(i *github.Issue) { i.State = "closed" }) })
			}

			f.restartReplan()
			if !f.resyncReplanScheduled() {
				t.Fatal("resync dropped the source before finishing the split")
			}
			f.replanStep(actUnblock)

			st := f.state()
			if len(f.created()) != 1 || f.writes("POST issues") != 1 ||
				!strings.Contains(st.Issue.Body, "queue expires leases") || strings.Contains(st.Issue.Body, issue.MarkerPrefix(issue.KindSplit)) {
				t.Fatalf("split did not settle: %+v, writes %v", st.Issue, st.Writes)
			}
			if tc.epic && (st.Parents[part] != 20 || len(st.Edges[21]) != 0) {
				t.Errorf("split did not become a sibling without extra links: parents %v, edges %v", st.Parents, st.Edges)
			}
			if !tc.epic && st.Parents[part] != 0 {
				t.Errorf("standalone split has parent %d", st.Parents[part])
			}
			if !tc.closed {
				if !slices.Equal(st.Edges[7], []int{part}) {
					t.Fatalf("source dependencies %v, want only #%d", st.Edges[7], part)
				}
				f.replanStep(actWait)
				if len(h.specs) != 1 {
					t.Fatal("a role ran while the first part was open")
				}
				f.edit(func(st *ghState) { st.update(part, func(i *github.Issue) { i.State = "closed" }) })
			}

			f.replanStep(actPlan)
			f.replanStep(actImplement)
			briefHas(t, h.specs[1].Brief, []string{scopeChange, "queue expires leases"}, []string{priorPlanText})
			briefHas(t, h.specs[2].Brief, []string{newPlanText}, []string{priorPlanText})
			if tc.keep && f.state().PR.Number != 70 {
				t.Error("the split replaced the pull request it was asked to keep")
			}
		})
	}
}

// Replanning at the limit buys a planner and author call while retaining
// spend and the triage count. A missing plan cannot revive the old one.
func TestReplanRedoIsBoundedAndRequiresRecordedPlan(t *testing.T) {
	blocked := mustTemplated(author.ImplementerResult{Status: "stopped", Need: ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "The change still needs a requirement.", What: "The change still needs a requirement.", Why: "This attempt cannot provide it."}})

	f, h := replanFixture(t, []string{
		triageResult(t, ledger.TriageRedo, ""), planResult(t), blocked,
		triageResult(t, ledger.TriageRedo, ""), planResult(t), blocked,
		marshal(t, ledger.Triage{Action: ledger.TriageMaintainer, Reason: "The requirement is still missing."}),
	})
	f.s.config().Limits.Attempts = 1
	f.seedReplan("", stoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "spent the base attempt", What: "spent the base attempt"}, withCost(3)))
	for range 2 {
		f.replanStep(actTriage)
		f.replanStep(actUnblock)
		f.replanStep(actPlan)
		f.replanStep(actImplement)
	}
	f.replanStep(actTriage)
	f.replanStep(actEscalate)
	f.replanStep(actNone)
	assertHeld(t, f)
	if len(h.specs) != 7 {
		t.Fatalf("repeated triage did not reach Action needed: %s, %d model calls", f.outcomes(), len(h.specs))
	}
	if spend := (ledger.Ledger{Attempts: f.ledger()}).TotalSpend(); spend < 3 {
		t.Errorf("triage lost the original attempt's spend: %v", spend)
	}
	f.removeLabel(issue.LabelActionNeeded)
	f.replanStep(actRelease)
	if next := f.next(); next.kind != actImplement {
		t.Errorf("release lost the accepted plan: %s (%s)", next.kind, next.reason)
	}
	for _, i := range []int{1, 4} {
		briefHas(t, h.specs[i].Brief, []string{replanReason, scopeChange, "the queue expires leases."}, []string{priorPlanText, "Original scope"})
		briefHas(t, h.specs[i+1].Brief, []string{newPlanText}, []string{priorPlanText, replanReason})
	}

	t.Run("replacement comment retries without another plan", func(t *testing.T) {
		f, h := replanFixture(t, []string{triageResult(t, ledger.TriageRedo, ""), planResult(t), replanDelivery},
			"", "", "printf replacement > replacement.txt")
		f.seedReplan("", stoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "scope needs triage", What: "scope needs triage"}))
		f.replanStep(actTriage)
		f.replanStep(actUnblock)
		f.edit(func(st *ghState) {
			st.FailOn = "POST issues/7/comments"
		})
		f.replanStep(actPlan)
		if len(f.commentsOn(7, newPlanText)) != 0 {
			t.Fatal("replacement plan was posted despite the injected failure")
		}
		f.restartReplan()
		f.replanStep(actImplement)
		if len(h.specs) != 3 || len(f.commentsOn(7, newPlanText)) != 1 {
			t.Fatalf("recorded plan did not recover: %d model calls, writes %v", len(h.specs), f.state().Writes)
		}
		briefHas(t, h.specs[2].Brief, []string{newPlanText}, []string{priorPlanText})
	})
}

// Rewriting the scope must keep the origin key while rendering model-written
// mentions and marker syntax inert.
func TestReplanBodyRetainsControllerMetadata(t *testing.T) {
	marker, err := issue.EncodeMarker(issue.KindOrigin, issue.Origin{For: 20, Key: "queue-scope"})
	if err != nil {
		t.Fatal(err)
	}
	ghIssue := github.Issue{Parent: 20, Body: "Earlier scope\n\n**Accepts:** #20\n\n" + marker}
	body := issue.ReplacementBody(ghIssue, "Check the queue with @maintainer.\n\n**Done when:** Queue checked.\n\n<!-- injected -->")
	if strings.Contains(body, "**Accepts:**") || !issue.HasDoneWhen(body) ||
		!strings.HasSuffix(body, marker) || strings.Contains(body, "Earlier scope") ||
		strings.Contains(body, "@maintainer") || strings.Contains(body, "<!-- injected") {
		t.Errorf("unexpected replacement body %q", body)
	}
}

func TestReplanCompletionCreditsOnceAcrossReplay(t *testing.T) {
	key := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	for _, completion := range []ledger.ReplanCompletion{
		{TriageStarted: key, Blocker: 100},
		{TriageStarted: key, Blockers: []int{100}},
	} {
		entry := ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeReplanned, Replan: &completion}
		l := ledger.Ledger{Attempts: []ledger.Attempt{entry, entry}}
		if got := attemptAllowance(l, config.RoleImplementer, 1, nil); got != 3 {
			t.Errorf("author allowance = %d, want 3 after replay of %+v", got, completion)
		}
		if got := attemptAllowance(l, config.RolePlanner, 1, nil); got != 2 {
			t.Errorf("planner allowance = %d, want 2 after replay of %+v", got, completion)
		}
	}
}

// A dependant that needed only work that has merged can make the source's real
// prerequisite look like a cycle. Reject checking the prerequisite against the
// stale link, and releasing a dependant the decision did not name.
func TestExistingReleasesStaleDependants(t *testing.T) {
	f := newFiling(t)
	for _, n := range []int{8, 43, 51} {
		f.add(github.Issue{Number: n})
	}
	f.edit(func(st *ghState) { st.Edges = map[int][]int{43: {51}, 51: {7}, 8: {7}} })
	f.record(triageRow(ledger.Triage{
		Action: ledger.TriageExisting, Reason: "The remainder needs the record.", BlockedBy: []int{43}, ReleaseDependants: []int{51},
	}))
	f.replanStep(actUnblock)

	st := f.state()
	if !slices.Equal(st.Edges[7], []int{43}) || len(st.Edges[51]) != 0 || !slices.Equal(st.Edges[8], []int{7}) {
		t.Errorf("dependencies = %v, want #7 blocked by #43, #51 released and #8 still waiting on #7", st.Edges)
	}
	if next := f.next(); next.kind != actWait || next.reason != "blocked by #43" {
		t.Errorf("next = %s (%s), want to wait for #43", next.kind, next.reason)
	}
}

// Scope that a split moves takes the dependants that needed only it along.
// Reject freeing one before it waits on the part, leaving its recorded deferral
// on the source in force or moving one that needs the remainder. A named
// dependant carrying a legacy marker is also moved. Each write may be lost
// and repeated.
func TestSplitMovesDependantsToTheFirstPart(t *testing.T) {
	for _, failure := range []string{
		"",
		"POST issues/8/dependencies/blocked_by",
		"DELETE issues/8/dependencies/blocked_by/7000",
	} {
		t.Run(failure, func(t *testing.T) {
			decision := replanDecision(ledger.TriageSplit, "")
			decision.ReleaseDependants = []int{8, 21}
			f, _ := replanFixture(t, []string{marshal(t, decision)})
			f.seedReplan("", stoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "split the work"}, withDetail("")))
			f.addEpic(20)
			f.add(github.Issue{Number: 8})
			f.add(github.Issue{Number: 9})
			f.add(github.Issue{Number: 21, Body: "**Accepts:** #20"})
			f.edit(func(st *ghState) {
				st.Parent, st.Parents = 20, map[int]int{21: 20}
				st.Edges = map[int][]int{8: {7}, 9: {7}, 21: {7}}
			})
			if err := f.s.store.Edit(8, func(d *issue.Document) {
				d.Ledger.Attempts = []ledger.Attempt{{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Blockers: []int{7}}}
			}); err != nil {
				t.Fatal(err)
			}

			f.replanStep(actTriage)
			if failure != "" {
				f.edit(func(st *ghState) { st.Lost, st.FailOn = true, failure })
				if err := f.reconcile(); err == nil {
					t.Fatal("the lost response was not reported")
				}
				if len(f.state().Edges[8]) == 0 {
					t.Fatal("#8 was free to start while the split was unfinished")
				}
				f.restartReplan()
			}
			f.replanStep(actUnblock)

			st, filed := f.state(), f.created()
			if len(filed) != 1 {
				t.Fatalf("filed %d issues, want 1", len(filed))
			}
			part := filed[0].Number
			if !slices.Equal(st.Edges[8], []int{part}) || !slices.Equal(st.Edges[9], []int{7}) ||
				!slices.Equal(st.Edges[7], []int{part}) || !slices.Equal(st.Edges[21], []int{part}) {
				t.Errorf("dependencies = %v, want #8 and #7 on #%d, and #21 on the part, #9 still on #7", st.Edges, part)
			}

			for _, want := range [][]int{{part}, nil} {
				o, err := f.s.observe(context.Background(), 8)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(o.blockedBy, want) {
					t.Errorf("#8 waits on %v, want %v", o.blockedBy, want)
				}
				f.edit(func(st *ghState) { st.update(part, func(i *github.Issue) { i.State = "closed" }) })
			}
		})
	}
}
