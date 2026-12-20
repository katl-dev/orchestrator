package control

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func spendLimits() config.Limits {
	limits := withTriage
	policy := issues.DefaultIssueLimits()
	limits.RescopeAt, limits.SpendCap = policy.RescopeAt, policy.SpendCap
	return limits
}

// Reject a fresh allowance on suspension, a double charge on adoption or
// completion, repricing existing usage, and dropping an abandoned checkpoint.
func TestIssueSpendCheckpoints(t *testing.T) {
	f := newFixture(t)
	s := f.s.store
	limits := spendLimits()
	start := time.Now()
	a := Attempt{Started: start, Role: config.RolePlanner, Purpose: "ordinary", Cost: 3}
	if err := s.grantRunning(7, a, limits, false); err != nil {
		t.Fatal(err)
	}
	check := func(total, ceiling float64) {
		t.Helper()
		d := f.document()
		if d.recordedSpend() != total || d.Ledger.Ceiling == nil || d.Ledger.Ceiling.Dollars != ceiling || d.Ledger.Ceiling.Risky {
			t.Fatalf("spend = %v, ceiling = %+v, want %v and %v ordinary", d.recordedSpend(), d.Ledger.Ceiling, total, ceiling)
		}
	}
	check(3, 5)
	if err := s.suspend(7, []time.Time{start}, suspendedJob{Kind: "plan"}, nil); err != nil {
		t.Fatal(err)
	}
	check(3, 5)
	f.reopenStore()
	s = f.s.store
	check(3, 5)
	sj, err := s.takeSuspended(7, true)
	if err != nil || sj == nil || sj.Attempts[0].Attempt.Purpose != "ordinary" {
		t.Fatalf("adopt = %+v, %v", sj, err)
	}
	check(3, 5)
	a.Cost = 7
	limits.RescopeAt.Ordinary = 100
	if err := s.grantRunning(7, a, limits, true); err != nil {
		t.Fatal(err)
	}
	check(7, 5)
	a.Outcome = outcomeDone
	for range 2 {
		if _, err := s.completeAttempt(7, a); err != nil {
			t.Fatal(err)
		}
	}
	check(7, 5)
	b := Attempt{Started: start.Add(time.Second), Role: config.RoleChecker, Purpose: "ordinary", Cost: 2}
	if err := s.grantRunning(7, b, limits, true); err != nil {
		t.Fatal(err)
	}
	check(9, 5)
	f.reopenStore()
	check(9, 5)
	got := f.document().Ledger.Attempts[1]
	if got.Outcome != outcomeAbandoned || !got.CostIncomplete || got.Cost != 2 || got.Purpose != "ordinary" {
		t.Fatalf("abandoned checkpoint = %+v", got)
	}
}

// Reject binding a ceiling again when price, plan, risk or split credit changes.
// The cap is selected from the current risk, and the lower line never denies
// the next grant at this accounting boundary.
func TestIssueSpendLegacyBindingAndRisk(t *testing.T) {
	f := newFixture(t)
	f.s.config().Limits = spendLimits()
	f.s.config().Risk.Label = "risk"
	f.record(doneRow(config.RolePlanner, withCost(3)), doneRow(config.RoleReviewer, withCost(18)))
	o, err := f.s.observe(context.Background(), 7)
	if err != nil || o.spend.outcome != issues.AtCap || o.spend.total != 21 || o.spend.ceiling != 5 {
		t.Fatalf("legacy spend = %+v, %v", o.spend, err)
	}
	f.edit(func(st *ghState) { st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: "risk"}) })
	f.s.config().Limits.RescopeAt.Ordinary = 100
	f.s.config().Limits.RescopeAt.Risky = 200
	f.seed(func(d *issueDocument) {
		d.Ledger.Attempts = append(d.Ledger.Attempts, endedRow(config.RoleTriager, outcomeDeferred), endedRow(roleKindling, outcomeReplanned))
	})
	f.reopenStore()
	o, err = f.s.observe(context.Background(), 7)
	if err != nil || o.spend.outcome != issues.AtCeiling || o.spend.cap != 40 || o.spend.ceiling != 5 || o.spend.total != 21 {
		t.Fatalf("changed risk spend = %+v, %v", o.spend, err)
	}
	if err := f.s.store.grantRunning(7, Attempt{Started: time.Now(), Role: config.RoleDiagnoser, Purpose: "diagnosis"}, f.s.config().Limits, true); err != nil {
		t.Fatal(err)
	}
	if err := f.s.store.grantRunning(7, Attempt{Started: time.Now().Add(time.Second), Role: config.RoleChecker}, f.s.config().Limits, false); !errors.Is(err, errSpendCap) {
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
	o, err := f.s.observe(t.Context(), 7)
	if err != nil || o.spend.total != 8 || o.spend.ceiling != 5 || o.spend.outcome != issues.AtCeiling || o.landedSplits != 0 {
		t.Fatalf("spend while blocked = %+v, landed splits %d, %v", o.spend, o.landedSplits, err)
	}
	closeSplitPart(f, part, "completed")
	f.s.config().Limits.RescopeAt.Ordinary = 15
	f.reopenStore()
	o, err = f.s.observe(t.Context(), 7)
	if err != nil || o.spend.total != 8 || o.spend.ceiling != 5 || o.spend.outcome != issues.AtCeiling || o.landedSplits != 1 || o.replan == nil {
		t.Fatalf("spend after split = %+v, landed splits %d, replan %+v, %v", o.spend, o.landedSplits, o.replan, err)
	}
}

// A head can acquire a risk mark after an ordinary allowance was bound.
func TestIssueSpendHeadRiskMark(t *testing.T) {
	f, _ := reviewFixture(t, &scriptedReviewer{}, false, "")
	f.s.config().Limits.RescopeAt = issues.DefaultIssueLimits().RescopeAt
	f.s.config().Limits.SpendCap = issues.DefaultIssueLimits().SpendCap
	f.record(doneRow(config.RoleImplementer, withCost(21)))
	o, err := f.s.observe(t.Context(), 7)
	if err != nil || o.spend.outcome != issues.AtCap {
		t.Fatalf("ordinary head spend = %+v, %v", o.spend, err)
	}
	f.s.config().Risk.Paths = []string{"a.go"}
	o, err = f.s.observe(t.Context(), 7)
	if err != nil || !o.risk.risky() || o.spend.outcome != issues.AtCeiling || o.spend.ceiling != 5 || o.spend.cap != 40 {
		t.Fatalf("risky head spend = %+v, risk %+v, %v", o.spend, o.risk, err)
	}
}

// Reject using the spend label to choose a design's reviewer, and using the
// design's ordinary reviewer class to select its spend limits.
func TestIssueSpendDesignRiskLabel(t *testing.T) {
	h := &scriptedReviewer{results: []string{reviewResultJSON(outcomeApprove)}}
	f, head := reviewFixture(t, h, false, "")
	f.s.config().Issues.DesignLabel = "kind/design"
	f.s.config().Risk.Label = "risk"
	f.s.config().Limits = spendLimits()
	f.s.config().Limits.AttemptTimeout.Duration = time.Minute
	f.s.config().Slots = 1
	f.edit(func(st *ghState) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: "kind/design"})
		st.PR.Labels = append(st.PR.Labels, github.Label{Name: "risk"})
	})
	f.record(doneRow(config.RoleDesigner, withHead(head), withCost(21)))
	o, err := f.s.observe(t.Context(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if !o.design() || o.reviewRole() != config.RoleReviewer || o.spend.outcome != issues.AtCeiling ||
		o.spend.cap != 40 || o.spend.ceiling != 10 || !o.spend.risky {
		t.Fatalf("design role = %s, risk = %+v, spend = %+v", o.reviewRole(), o.risk, o.spend)
	}
	if ceiling := f.document().Ledger.Ceiling; ceiling == nil || ceiling.Dollars != 10 || !ceiling.Risky {
		t.Fatalf("design ceiling = %+v", ceiling)
	}
	if act := derive(o, f.s.config().Limits); act.kind != actMerge {
		t.Fatalf("green design action = %+v, want merge", act)
	}
	// Designs normally skip review. Exercise the review job explicitly to
	// check its brief and the spend class used by actual attempt admission.
	if err := f.s.start(t.Context(), o, action{kind: actReview}, "review", func(ctx context.Context) error {
		return f.s.reviewJob(ctx, o, "two/c/low", "two/c/low")
	}); err != nil {
		t.Fatal(err)
	}
	f.s.jobs.Wait()
	d := f.document()
	if len(h.specs) != 1 || strings.Contains(h.specs[0].Brief, "## Risk") ||
		len(d.Ledger.Attempts) != 2 || d.Ledger.Attempts[1].Role != config.RoleReviewer || d.recordedSpend() != 24 {
		t.Fatalf("design review launches = %d, ledger = %+v", len(h.specs), d.Ledger)
	}
}

// Reject diagnosing the spend hold, including when one harness report crosses
// both lines, and carrying the old allowance across a maintainer release.
func TestIssueSpendFakeHarnessHoldAndRelease(t *testing.T) {
	f, h := replanFixture(t, []string{planResult(t)})
	f.s.config().Limits = spendLimits()
	f.s.config().Limits.AttemptTimeout.Duration = time.Minute
	f.s.config().Risk.Label = "risk"
	f.edit(func(st *ghState) { st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: "risk"}) })
	f.s.config().Limits.RescopeAt.Risky = 2
	f.s.config().Limits.SpendCap.Risky = 3
	f.s.config().Models = map[string]config.Model{"two/c": {ID: "c", Price: agent.Price{Input: 1e6}}}
	f.s.config().Roles[config.RoleDiagnoser] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.replanStep(actPlan)
	if d := f.document(); d.recordedSpend() != 3 || d.Ledger.Ceiling == nil || d.Ledger.Ceiling.Dollars != 2 || !d.Ledger.Ceiling.Risky {
		t.Fatalf("plan spend = %+v", d.Ledger)
	}
	f.s.config().Models["two/c"] = config.Model{ID: "c"}
	f.reopenStore()
	for range 2 {
		f.must()
	}
	assertHeld(t, f)
	d := f.document()
	if len(h.specs) != 1 || len(d.Statements) != 1 || d.Statements[0].Value.Cause != causeSpend || d.recordedSpend() != 3 {
		t.Fatalf("hold = %+v, calls = %d, spend = %v", d.Statements, len(h.specs), d.recordedSpend())
	}
	f.removeLabel(labelActionNeeded)
	f.must()
	d = f.document()
	if d.Ledger.Ceiling != nil || d.recordedSpend() != 0 {
		t.Fatalf("released allowance = %+v", d.Ledger)
	}
}

// A finder and checker are separate bounded attempts even when dispatched as
// one review job. The finder can reach the cap before the checker is granted.
func TestIssueSpendStopsCheckerGrant(t *testing.T) {
	result := reviewResultJSON(outcomeChanges, blockingAt("a.go", 3, groundRegression, 0))
	h := &scriptedReviewer{results: []string{result, confirmReview(result)}}
	f, _ := reviewFixture(t, h, false, "")
	f.s.config().Limits.RescopeAt.Ordinary = 2
	f.s.config().Limits.SpendCap.Ordinary = 3
	f.s.config().Slots = 1
	o, err := f.s.observe(t.Context(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.start(t.Context(), o, action{kind: actReview}, "review", func(ctx context.Context) error {
		return f.s.reviewJob(ctx, o, "two/c/low", "two/c/low")
	}); err != nil {
		t.Fatal(err)
	}
	f.s.jobs.Wait()
	d := f.document()
	if len(h.specs) != 1 || len(d.Running) != 0 || len(d.Ledger.Attempts) != 1 ||
		d.recordedSpend() != 3 || len(f.postedReviews()) != 0 {
		t.Fatalf("checker admission: calls = %d, document = %+v", len(h.specs), d)
	}
	f.must()
	if d := f.document(); !d.Ledger.escalated() || len(d.Statements) != 1 || d.Statements[0].Value.Cause != causeSpend {
		t.Fatalf("checker stop did not become a spend hold: %+v", d)
	}
}

// The outer cap must settle a suspended identity before writing the hold.
// Releasing that hold must not adopt the suspended grant into the new window.
func TestIssueSpendSettlesSuspendedBeforeHold(t *testing.T) {
	f := newFixture(t)
	f.s.config().Limits = spendLimits()
	started := time.Now()
	a := Attempt{Started: started, Role: config.RolePlanner, Purpose: "ordinary", Cost: 21}
	if err := f.s.store.grantRunning(7, a, f.s.config().Limits, false); err != nil {
		t.Fatal(err)
	}
	if err := f.s.store.suspend(7, []time.Time{started}, suspendedJob{Kind: "plan"}, nil); err != nil {
		t.Fatal(err)
	}
	f.reopenStore()
	f.must()
	d := f.document()
	if d.Suspended != nil || len(d.Running) != 0 || d.recordedSpend() != 21 ||
		len(d.Ledger.Attempts) != 2 || !d.Ledger.Attempts[0].Started.Equal(started) || !d.Ledger.escalated() {
		t.Fatalf("held suspended attempt = %+v", d)
	}
	f.removeLabel(labelActionNeeded)
	f.must()
	d = f.document()
	if d.recordedSpend() != 0 || d.Ledger.Ceiling != nil || d.Suspended != nil {
		t.Fatalf("release retained suspended spend = %+v", d)
	}
}

// A lost record cannot be recovered by inspecting a GitHub ledger display.
func TestIssueSpendRestoredAndMissingStore(t *testing.T) {
	f := newFixture(t, labelActionNeeded)
	f.s.config().Limits = spendLimits()
	f.record(doneRow(config.RoleReviewer, withCost(4)))
	if _, err := f.s.observe(t.Context(), 7); err != nil {
		t.Fatal(err)
	}
	f.must()
	path := f.s.store.path
	if err := f.s.store.close(); err != nil {
		t.Fatal(err)
	}
	backup, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f.reopenStore()
	f.seed(func(d *issueDocument) {
		d.Ledger.Attempts = append(d.Ledger.Attempts, doneRow(config.RoleChecker, withCost(30)))
	})
	if err := f.s.store.close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, backup, 0o600); err != nil {
		t.Fatal(err)
	}
	f.reopenStore()
	if d := f.document(); d.recordedSpend() != 4 || d.Ledger.Ceiling.Dollars != 5 {
		t.Fatalf("restored allowance = %+v", d.Ledger)
	}
	if err := f.s.store.close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	f.reopenStore()
	requireNext(t, f, actRecordHold)
	f.must()
	if d := f.document(); d.recordedSpend() != 0 || d.Ledger.Ceiling != nil || !d.Ledger.escalated() {
		t.Fatalf("missing store allowance = %+v", d.Ledger)
	}
}
