package control

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/spend"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Reject a fresh allowance on suspension, a double charge on adoption or
// completion, repricing existing usage, and dropping an abandoned checkpoint.
func TestIssueSpendCheckpoints(t *testing.T) {
	f := newFixture(t)
	s := f.s.store
	limits := decidetest.SpendLimits()
	start := time.Now()
	a := ledger.Attempt{Started: start, Role: config.RolePlanner, Purpose: "ordinary", Cost: 3}
	if err := spend.For(s, 7).Grant(a, limits, false); err != nil {
		t.Fatal(err)
	}
	check := func(total, ceiling float64, risky bool) {
		t.Helper()
		d := f.document()
		if d.RecordedSpend() != total || d.Ledger.Ceiling == nil || *d.Ledger.Ceiling != (ledger.Ceiling{Dollars: ceiling, Risky: risky}) {
			t.Fatalf("spend = %v, ceiling = %+v, want %v and %v (risky: %t)", d.RecordedSpend(), d.Ledger.Ceiling, total, ceiling, risky)
		}
	}
	check(3, 5, false)
	if _, err := s.Update(7, func(d *issue.Document) bool {
		return d.Suspend([]time.Time{start}, issue.SuspendedJob{Kind: "plan"}, nil)
	}); err != nil {
		t.Fatal(err)
	}
	check(3, 5, false)
	f.reopenStore()
	s = f.s.store
	check(3, 5, false)
	var sj *issue.SuspendedJob
	_, err := s.Update(7, func(d *issue.Document) bool {
		sj = d.TakeSuspended(7, true)
		return sj != nil
	})
	if err != nil || sj == nil || sj.Attempts[0].Attempt.Purpose != "ordinary" {
		t.Fatalf("adopt = %+v, %v", sj, err)
	}
	check(3, 5, false)
	a.Cost = 7
	limits.RescopeAt.Ordinary = 100
	if err := spend.For(s, 7).Grant(a, limits, true); err != nil {
		t.Fatal(err)
	}
	check(7, 10, true)
	a.Outcome = ledger.OutcomeDone
	for range 2 {
		if _, err := s.Update(7, func(d *issue.Document) bool { return d.CompleteAttempt(7, a) }); err != nil {
			t.Fatal(err)
		}
	}
	check(7, 10, true)
	b := ledger.Attempt{Started: start.Add(time.Second), Role: config.RoleChecker, Purpose: "ordinary", Cost: 2}
	if err := spend.For(s, 7).Grant(b, limits, true); err != nil {
		t.Fatal(err)
	}
	check(9, 10, true)
	f.reopenStore()
	check(9, 10, true)
	got := f.document().Ledger.Attempts[1]
	if got.Outcome != ledger.OutcomeAbandoned || !got.CostIncomplete || got.Cost != 2 || got.Purpose != "ordinary" {
		t.Fatalf("abandoned checkpoint = %+v", got)
	}
}

// A legacy binding can rise on the first risk mark. Price, ordinary settings,
// deferral and replan leave the allowance intact. The current risk still
// selects the cap enforced at the grant boundary.
func TestIssueSpendLegacyBindingAndRisk(t *testing.T) {
	f := newFixture(t)
	f.s.config().Limits = decidetest.SpendLimits()
	f.s.config().Risk.Label = "risk"
	f.record(decidetest.DoneRow(config.RolePlanner, decidetest.WithCost(3)), decidetest.DoneRow(config.RoleReviewer, decidetest.WithCost(18)))
	o, err := f.s.reader.Read(context.Background(), 7)
	if err != nil || o.Spend.Outcome != issues.AtCap || o.Spend.Total != 21 || o.Spend.Ceiling != 5 {
		t.Fatalf("legacy spend = %+v, %v", o.Spend, err)
	}
	f.s.config().Limits.RescopeAt.Ordinary = 100
	f.s.config().Limits.RescopeAt.Risky = 200
	f.seed(func(d *issue.Document) {
		d.Ledger.Attempts = append(d.Ledger.Attempts, decidetest.EndedRow(config.RoleTriager, ledger.OutcomeDeferred), decidetest.EndedRow(ledger.RoleKindling, ledger.OutcomeReplanned))
	})
	f.reopenStore()
	o, err = f.s.reader.Read(context.Background(), 7)
	if err != nil || o.Spend.Outcome != issues.AtCap || o.Spend.Total != 21 || o.Spend.Ceiling != 5 {
		t.Fatalf("legacy spend after settings change and replan = %+v, %v", o.Spend, err)
	}
	f.edit(func(st *githubtest.State) { st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: "risk"}) })
	o, err = f.s.reader.Read(context.Background(), 7)
	if err != nil || o.Spend.Outcome != issues.BelowLimits || o.Spend.Cap != 40 || o.Spend.Ceiling != 200 || o.Spend.Total != 21 {
		t.Fatalf("changed risk spend = %+v, %v", o.Spend, err)
	}
	if err := spend.For(f.s.store, 7).Grant(ledger.Attempt{Started: time.Now(), Role: config.RoleDiagnoser, Purpose: "diagnosis"}, f.s.config().Limits, true); err != nil {
		t.Fatal(err)
	}
	if err := spend.For(f.s.store, 7).Grant(ledger.Attempt{Started: time.Now().Add(time.Second), Role: config.RoleChecker}, f.s.config().Limits, false); !errors.Is(err, jobs.ErrSpendCap) {
		t.Fatalf("grant above ordinary cap = %v", err)
	}
}

// A landed part grants a triage credit, but it cannot refund the charges
// on the source or make a new ceiling available to its replacement plan.
func TestIssueSpendAfterLandedSplit(t *testing.T) {
	f, _ := replanFixture(t, splitResults(t, 1))
	f.s.config().Limits.RescopeAt = issues.DefaultIssueLimits().RescopeAt
	f.s.config().Limits.SpendCap = issues.DefaultIssueLimits().SpendCap
	f.s.config().Limits.Triages = 1
	f.s.config().Models["two/c"] = config.Model{ID: "c", Price: agent.Price{Input: 1e6}}
	part := applySplit(f)
	o, err := f.s.reader.Read(t.Context(), 7)
	if err != nil || o.Spend.Total != 8 || o.Spend.Ceiling != 5 || o.Spend.Outcome != issues.AtCeiling || o.LandedSplits != 0 {
		t.Fatalf("spend while blocked = %+v, landed splits %d, %v", o.Spend, o.LandedSplits, err)
	}
	closeSplitPart(f, part, "completed")
	f.s.config().Limits.RescopeAt.Ordinary = 15
	f.reopenStore()
	o, err = f.s.reader.Read(t.Context(), 7)
	if err != nil || o.Spend.Total != 8 || o.Spend.Ceiling != 5 || o.Spend.Outcome != issues.AtCeiling || o.LandedSplits != 1 || o.Replan == nil {
		t.Fatalf("spend after split = %+v, landed splits %d, replan %+v, %v", o.Spend, o.LandedSplits, o.Replan, err)
	}
}

// A head can acquire a risk mark after an ordinary allowance was bound.
func TestIssueSpendHeadRiskMark(t *testing.T) {
	f, _ := reviewFixture(t, &scriptedReviewer{}, false, "")
	f.s.config().Limits.RescopeAt = issues.DefaultIssueLimits().RescopeAt
	f.s.config().Limits.SpendCap = issues.DefaultIssueLimits().SpendCap
	f.record(decidetest.DoneRow(config.RoleImplementer, decidetest.WithCost(7)))
	o, err := f.s.reader.Read(t.Context(), 7)
	if err != nil || o.Spend.Outcome != issues.AtCeiling || o.Spend.Ceiling != 5 {
		t.Fatalf("ordinary head spend = %+v, %v", o.Spend, err)
	}
	f.s.config().Risk.Paths = []string{"a.go"}
	o, err = f.s.reader.Read(t.Context(), 7)
	if err != nil || !o.Risk.Risky() || o.Spend.Outcome != issues.BelowLimits || o.Spend.Ceiling != 10 || o.Spend.Cap != 40 {
		t.Fatalf("risky head spend = %+v, risk %+v, %v", o.Spend, o.Risk, err)
	}
	if ceiling := f.document().Ledger.Ceiling; ceiling == nil || !ceiling.Risky || ceiling.Dollars != 10 {
		t.Fatalf("risky head stored ceiling = %+v", ceiling)
	}
}

// Reject deriving the ceiling from the live risk mark or rebinding it on
// subsequent marks. Observation must checkpoint the raise before a grant.
func TestIssueSpendPersistsFirstRiskRaise(t *testing.T) {
	f, h := replanFixture(t, []string{planResult(t)})
	cfg := f.s.config()
	cfg.Limits = decidetest.SpendLimits()
	cfg.Limits.AttemptTimeout.Duration = time.Minute
	cfg.Risk.Label = "risk"
	cfg.Models["two/c"] = config.Model{ID: "c", Price: agent.Price{Input: 1e6}}

	a := ledger.Attempt{Started: time.Now(), Role: config.RolePlanner, Purpose: "ordinary", Cost: 7}
	if err := spend.For(f.s.store, 7).Grant(a, cfg.Limits, false); err != nil {
		t.Fatal(err)
	}
	a.Outcome = ledger.OutcomeAbandoned
	if _, err := f.s.store.Update(7, func(d *issue.Document) bool { return d.CompleteAttempt(7, a) }); err != nil {
		t.Fatal(err)
	}
	check := func(total, ceiling float64, risky bool, outcome issues.SpendOutcome) {
		t.Helper()
		o, err := f.s.reader.Read(t.Context(), 7)
		if err != nil || o.Spend.Total != total || o.Spend.Ceiling != ceiling || o.SpendRisky != risky || o.Spend.Outcome != outcome {
			t.Fatalf("spend = %+v, %v, want total %v, ceiling %v, risky %t, outcome %v", o.Spend, err, total, ceiling, risky, outcome)
		}
	}
	markRisk := func() {
		f.edit(func(st *githubtest.State) { st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: "risk"}) })
	}
	check(7, 5, false, issues.AtCeiling)
	markRisk()
	check(7, 10, true, issues.BelowLimits)
	f.reopenStore()
	if ceiling := f.document().Ledger.Ceiling; ceiling == nil || !ceiling.Risky || ceiling.Dollars != 10 {
		t.Fatalf("ceiling after restart before grant = %+v", ceiling)
	}
	f.replanStep(decide.ActPlan)
	if len(h.specs) != 1 {
		t.Fatalf("ordinary grants after risk mark = %d, want 1", len(h.specs))
	}
	check(10, 10, true, issues.AtCeiling)
	f.removeLabel("risk")
	check(10, 10, false, issues.AtCeiling)
	cfg.Limits.RescopeAt.Risky = 15
	markRisk()
	check(10, 10, true, issues.AtCeiling)
	f.removeLabel("risk")
	f.seed(func(d *issue.Document) {
		d.Ledger.Attempts = append(d.Ledger.Attempts, decidetest.EndedRow(ledger.RoleKindling, ledger.OutcomeReplanned))
	})
	markRisk()
	check(10, 10, true, issues.AtCeiling)
	if ceiling := f.document().Ledger.Ceiling; ceiling == nil || !ceiling.Risky || ceiling.Dollars != 10 {
		t.Fatalf("ceiling after repeated risk marks and replan = %+v", ceiling)
	}
}

// A merge removes the open-head diff from observation, but must not lower
// the cap and strand the merged change's filing.
func TestIssueSpendMergedRisk(t *testing.T) {
	for _, mark := range []string{"paths", "judge", "review"} {
		t.Run(mark, func(t *testing.T) {
			f, head := reviewFixture(t, &scriptedReviewer{}, false, "")
			f.s.config().Limits = decidetest.SpendLimits()
			f.record(decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead(head), decidetest.WithCost(21)))
			switch mark {
			case "paths":
				f.s.config().Risk.Paths = []string{"a.go"}
			case "judge":
				f.s.config().Roles = map[string]config.RoleSpec{config.RoleRiskJudge: {Profiles: []string{"two/c/low"}}}
				f.seed(func(d *issue.Document) {
					d.Ledger.Attempts = append(d.Ledger.Attempts, verdict(ledger.OutcomeRisky, head))
				})
			case "review":
				f.s.config().Risk.Paths = []string{"a.go"}
				f.seedReview(issue.Review{Head: head, Verdict: ledger.OutcomeApprove, Risky: true})
			}
			o, err := f.s.reader.Read(t.Context(), 7)
			if err != nil || o.Spend.Cap != 40 {
				t.Fatalf("open head spend = %+v, %v", o.Spend, err)
			}
			if mark == "review" {
				// Leave the recorded review as the merged head's only risk mark.
				f.s.config().Risk.Paths = nil
			}
			f.repo.Run(f.repo.Origin, "merge", "--squash", issue.BranchName(7))
			f.repo.Run(f.repo.Origin, "commit", "-m", "squash")
			merged := f.repo.Run(f.repo.Origin, "rev-parse", "HEAD")
			f.edit(func(st *githubtest.State) {
				st.PR.State, st.PR.Merged, st.PR.MergeCommitSHA = "closed", true, merged
			})
			f.reopenStore()
			o, err = f.s.reader.Read(t.Context(), 7)
			if err != nil || !o.SpendRisky || o.Spend.Cap != 40 || o.Spend.Total != 21 {
				t.Fatalf("merged head spend = %+v, %v", o.Spend, err)
			}
			if act := deriveUnder(f.s, o, f.s.config().Limits); act.Kind != decide.ActFileDrafts {
				t.Fatalf("merged head action = %+v, want filing", act)
			}
		})
	}
}

// A prepare failure has a ledger row but grants no model attempt. The next
// successful grant must bind the then-current risk class and ceiling.
func TestIssueSpendFirstGrantAfterFailedPreparation(t *testing.T) {
	f, h := replanFixture(t, []string{planResult(t)})
	f.s.config().Risk.Label = "risk"
	f.s.config().Limits = decidetest.SpendLimits()
	f.s.config().Limits.AttemptTimeout.Duration = time.Minute
	f.s.config().Commands.Prepare = []string{"bash", "-ec", "exit 1"}
	f.edit(func(st *githubtest.State) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelNoPlan})
	})
	f.replanStep(decide.ActImplement)
	d := f.document()
	if len(h.specs) != 0 || len(d.Ledger.Attempts) != 1 || !d.Ledger.Attempts[0].FailedPreparation() {
		t.Fatalf("expected pre-launch failure, ledger = %+v", d.Ledger)
	}
	if got := d.Ledger.Attempts[0].Purpose; got != "ordinary" {
		t.Fatalf("preparation failure purpose = %q, want ordinary", got)
	}
	if _, err := f.s.reader.Read(t.Context(), 7); err != nil {
		t.Fatal(err)
	}
	if ceiling := f.document().Ledger.Ceiling; ceiling != nil {
		t.Fatalf("preparation bound a ceiling: %+v", ceiling)
	}
	f.s.config().Limits.RescopeAt.Risky = 12
	f.edit(func(st *githubtest.State) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: "risk"})
	})
	f.s.config().Commands.Prepare = nil
	f.replanStep(decide.ActPlan)
	if ceiling := f.document().Ledger.Ceiling; ceiling == nil || !ceiling.Risky || ceiling.Dollars != 12 {
		t.Fatalf("first grant ceiling = %+v", ceiling)
	}
}

// A cap reached while applying a split must leave the original decision in
// force until its issue rewrite and PR disposition have both settled.
func TestIssueSpendFinishesSplitBeforeHold(t *testing.T) {
	f, h := replanFixture(t, []string{triageResult(t, ledger.TriageSplit, ledger.PrClose)})
	f.seedReplan(ledger.OutcomeDesign, decidetest.AttemptRow(""))
	f.seed(func(d *issue.Document) { d.Ledger.Attempts[0].Cost = 21 })
	f.replanStep(decide.ActTriage)
	f.edit(func(st *githubtest.State) { st.Lost, st.FailOn = true, "PATCH pulls/70" })
	if err := f.reconcile(); err == nil || len(f.created()) != 1 ||
		!strings.Contains(f.state().Issue.Body, "queue expires leases") || !branchPushed(f) {
		t.Fatalf("expected interruption during PR disposition: %v", err)
	}
	part := f.created()[0].Number
	f.s.config().Limits.SpendCap.Ordinary = 20
	f.restartReplan()
	f.replanStep(decide.ActUnblock)
	d := f.document()
	decision, _ := d.Ledger.Replan()
	if decision == nil || d.Ledger.Last().Replan == nil || d.Ledger.Last().Replan.SplitPart != part ||
		len(f.created()) != 1 || branchPushed(f) || f.writes("PATCH pulls/70") != 1 ||
		strings.Contains(f.state().Issue.Body, issue.MarkerPrefix(issue.KindSplit)) {
		t.Fatalf("split did not settle exactly once: %+v", d.Ledger)
	}
	f.replanStep(decide.ActEscalate)
	assertHeld(t, f)
	f.removeLabel(issue.LabelActionNeeded)
	f.replanStep(decide.ActRelease)
	closeSplitPart(f, part, "completed")
	requireNext(t, f, decide.ActPlan)
	if len(h.specs) != 1 {
		t.Fatalf("model launches = %d, want only the original triage", len(h.specs))
	}
}

// Reject settling the author's running checkpoint with just the last
// handover launch, losing the interrupted launch's reported usage.
func TestIssueSpendInterruptedHandover(t *testing.T) {
	stopped := mustTemplated(author.ImplementerResult{Status: ledger.OutcomeStopped, Need: ledger.Need{
		Kind: ledger.NeedHandover, Summary: "The check keeps failing", What: "Tried the repair",
		Why: "The failure persists", State: "The check reports the same problem", Suggest: "retry",
	}})
	f, h := switchAuthorFixture(t, []string{replanDelivery, "", stopped}, "", holdChild)
	h.unfinished = []int{1}
	s := f.s
	s.config().Limits.Rounds = 1
	s.config().Limits.HandoverTimeout.Duration = time.Minute
	s.config().Limits.SpendCap.Ordinary = 10
	s.config().Commands.Check = []string{"bash", "-ec", "exit 1"}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if err := s.reconcile(ctx, 7); err != nil {
		t.Fatal(err)
	}
	waitSwitchMarker(t, s.ws.IssueWorktree(7), "ready")
	s.rankBy(map[int]backlog.Key{8: {Number: 8, Priority: backlog.P0}})
	held, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	startSlotless(t, ctx, s, 8, func(ctx context.Context, j *attempt.Job) error {
		return s.sched.WithSlot(ctx, 8, func() error {
			close(held)
			<-release
			return nil
		})
	})
	select {
	case <-held:
	case <-ctx.Done():
		t.Fatal("p0 did not acquire the interrupted handover's slot")
	}
	eventually(t, "handover checkpoint", func() bool { return f.document().RecordedSpend() == 5 })
	// The fixture does not reconcile the p0 job after it finishes. Let the
	// interrupted author enqueue its slot claim before the p0 job requeues itself.
	eventually(t, "interrupted handover waiting for slot", func() bool { return s.claimCount() == 1 })
	finish()
	s.inflight.Wait()
	d := f.document()
	got := d.Ledger.Last()
	if len(h.specs) != 3 || got == nil || got.Outcome != ledger.OutcomeChecksFailed ||
		len(got.Turns) != 3 || got.Cost != 12 || d.RecordedSpend() != 12 || len(d.Running) != 0 {
		t.Fatalf("handover lost spend: %+v, launches %d", d, len(h.specs))
	}
	f.replanStep(decide.ActEscalate)
	assertHeld(t, f)
}

// Reject using the spend label to choose a design's reviewer, and using the
// design's ordinary reviewer class to select its spend limits.
func TestIssueSpendDesignRiskLabel(t *testing.T) {
	h := &scriptedReviewer{results: []string{jobstest.ReviewResultJSON(ledger.OutcomeApprove)}}
	f, head := reviewFixture(t, h, false, "")
	f.s.config().Issues.DesignLabel = "kind/design"
	f.s.config().Risk.Label = "risk"
	f.s.config().Limits = decidetest.SpendLimits()
	f.s.config().Limits.AttemptTimeout.Duration = time.Minute
	f.s.setSlots(1)
	f.edit(func(st *githubtest.State) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: "kind/design"})
		st.PR.Labels = append(st.PR.Labels, github.Label{Name: "risk"})
	})
	f.record(decidetest.DoneRow(config.RoleDesigner, decidetest.WithHead(head), decidetest.WithCost(21)))
	o, err := f.s.reader.Read(t.Context(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if !o.Design() || o.ReviewRole() != config.RoleDesignReviewer || o.Spend.Outcome != issues.AtCeiling ||
		o.Spend.Cap != 40 || o.Spend.Ceiling != 10 || !o.SpendRisky {
		t.Fatalf("design role = %s, risk = %+v, spend = %+v", o.ReviewRole(), o.Risk, o.Spend)
	}
	if ceiling := f.document().Ledger.Ceiling; ceiling == nil || ceiling.Dollars != 10 || !ceiling.Risky {
		t.Fatalf("design ceiling = %+v", ceiling)
	}
	below := o
	below.Spend = issue.Spend{}
	if act := derive(below, f.s.config().Limits); act.Kind != decide.ActReview {
		t.Fatalf("green design action before the spend gate = %+v, want review", act)
	}
	// Exercise the review job directly to inspect its spend class at admission.
	if err := f.s.start(t.Context(), o, decide.Action{Kind: decide.ActReview}, "review", func(ctx context.Context, j *attempt.Job) error {
		return runReviewJob(f.s, ctx, j, o, "two/c/low", "two/c/low")
	}); err != nil {
		t.Fatal(err)
	}
	f.s.inflight.Wait()
	d := f.document()
	if len(h.specs) != 1 || strings.Contains(h.specs[0].Brief, "## Risk") ||
		len(d.Ledger.Attempts) != 2 || d.Ledger.Attempts[1].Role != config.RoleDesignReviewer || d.RecordedSpend() != 24 {
		t.Fatalf("design review launches = %d, ledger = %+v", len(h.specs), d.Ledger)
	}
}

// Reject diagnosing the spend hold, including when one harness report crosses
// both lines, and carrying the old allowance across a maintainer release.
func TestIssueSpendFakeHarnessHoldAndRelease(t *testing.T) {
	f, h := replanFixture(t, []string{planResult(t)})
	f.s.config().Limits = decidetest.SpendLimits()
	f.s.config().Limits.AttemptTimeout.Duration = time.Minute
	f.s.config().Risk.Label = "risk"
	f.edit(func(st *githubtest.State) { st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: "risk"}) })
	f.s.config().Limits.RescopeAt.Risky = 2
	f.s.config().Limits.SpendCap.Risky = 3
	f.s.config().Models = map[string]config.Model{"two/c": {ID: "c", Price: agent.Price{Input: 1e6}}}
	f.s.config().Roles[config.RoleDiagnoser] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.replanStep(decide.ActPlan)
	if d := f.document(); d.RecordedSpend() != 3 || d.Ledger.Ceiling == nil || d.Ledger.Ceiling.Dollars != 2 || !d.Ledger.Ceiling.Risky {
		t.Fatalf("plan spend = %+v", d.Ledger)
	}
	f.s.config().Models["two/c"] = config.Model{ID: "c"}
	f.reopenStore()
	for range 2 {
		f.must()
	}
	assertHeld(t, f)
	d := f.document()
	if len(h.specs) != 1 || len(d.Statements) != 1 || d.Statements[0].Value.Cause != ledger.CauseSpend || d.RecordedSpend() != 3 {
		t.Fatalf("hold = %+v, calls = %d, spend = %v", d.Statements, len(h.specs), d.RecordedSpend())
	}
	f.removeLabel(issue.LabelActionNeeded)
	f.must()
	d = f.document()
	if d.Ledger.Ceiling != nil || d.RecordedSpend() != 0 {
		t.Fatalf("released allowance = %+v", d.Ledger)
	}
}

// A finder and checker are separate bounded attempts even when dispatched as
// one review job. The finder can reach the cap before the checker is granted.
func TestIssueSpendStopsCheckerGrant(t *testing.T) {
	result := jobstest.ReviewResultJSON(ledger.OutcomeChanges, jobstest.BlockingAt("a.go", 3, issue.GroundRegression, 0))
	h := &scriptedReviewer{results: []string{result, jobstest.ConfirmReview(result)}}
	f, _ := reviewFixture(t, h, false, "")
	f.s.config().Limits.RescopeAt.Ordinary = 2
	f.s.config().Limits.SpendCap.Ordinary = 3
	f.s.setSlots(1)
	o, err := f.s.reader.Read(t.Context(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.start(t.Context(), o, decide.Action{Kind: decide.ActReview}, "review", func(ctx context.Context, j *attempt.Job) error {
		return runReviewJob(f.s, ctx, j, o, "two/c/low", "two/c/low")
	}); err != nil {
		t.Fatal(err)
	}
	f.s.inflight.Wait()
	d := f.document()
	if len(h.specs) != 1 || len(d.Running) != 0 || len(d.Ledger.Attempts) != 1 ||
		d.RecordedSpend() != 3 || len(f.postedReviews()) != 0 {
		t.Fatalf("checker admission: calls = %d, document = %+v", len(h.specs), d)
	}
	f.must()
	if d := f.document(); !d.Ledger.Escalated() || len(d.Statements) != 1 || d.Statements[0].Value.Cause != ledger.CauseSpend {
		t.Fatalf("checker stop did not become a spend hold: %+v", d)
	}
}

// The outer cap must settle a suspended identity before writing the hold.
// Releasing that hold must not adopt the suspended grant into the new window.
func TestIssueSpendSettlesSuspendedBeforeHold(t *testing.T) {
	f := newFixture(t)
	f.s.config().Limits = decidetest.SpendLimits()
	started := time.Now()
	a := ledger.Attempt{Started: started, Role: config.RolePlanner, Purpose: "ordinary", Cost: 21}
	if err := spend.For(f.s.store, 7).Grant(a, f.s.config().Limits, false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.store.Update(7, func(d *issue.Document) bool {
		return d.Suspend([]time.Time{started}, issue.SuspendedJob{Kind: "plan"}, nil)
	}); err != nil {
		t.Fatal(err)
	}
	f.reopenStore()
	f.must()
	d := f.document()
	if d.Suspended != nil || len(d.Running) != 0 || d.RecordedSpend() != 21 ||
		len(d.Ledger.Attempts) != 2 || !d.Ledger.Attempts[0].Started.Equal(started) || !d.Ledger.Escalated() {
		t.Fatalf("held suspended attempt = %+v", d)
	}
	f.removeLabel(issue.LabelActionNeeded)
	f.must()
	d = f.document()
	if d.RecordedSpend() != 0 || d.Ledger.Ceiling != nil || d.Suspended != nil {
		t.Fatalf("release retained suspended spend = %+v", d)
	}
}

// A lost record cannot be recovered by inspecting a GitHub ledger display.
func TestIssueSpendRestoredAndMissingStore(t *testing.T) {
	f := newFixture(t, issue.LabelActionNeeded)
	f.s.config().Limits = decidetest.SpendLimits()
	f.record(decidetest.DoneRow(config.RoleReviewer, decidetest.WithCost(4)))
	if _, err := f.s.reader.Read(t.Context(), 7); err != nil {
		t.Fatal(err)
	}
	f.must()
	path := f.s.store.Path()
	if err := f.s.store.Close(); err != nil {
		t.Fatal(err)
	}
	backup, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f.reopenStore()
	f.seed(func(d *issue.Document) {
		d.Ledger.Attempts = append(d.Ledger.Attempts, decidetest.DoneRow(config.RoleChecker, decidetest.WithCost(30)))
	})
	if err := f.s.store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, backup, 0o600); err != nil {
		t.Fatal(err)
	}
	f.reopenStore()
	if d := f.document(); d.RecordedSpend() != 4 || d.Ledger.Ceiling.Dollars != 5 {
		t.Fatalf("restored allowance = %+v", d.Ledger)
	}
	if err := f.s.store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	f.reopenStore()
	requireNext(t, f, decide.ActRecordHold)
	f.must()
	if d := f.document(); d.RecordedSpend() != 0 || d.Ledger.Ceiling != nil || !d.Ledger.Escalated() {
		t.Fatalf("missing store allowance = %+v", d.Ledger)
	}
}
