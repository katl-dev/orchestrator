package control

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/risk"
)

func verdict(outcome, head string) issue.Attempt {
	return reviewRow(config.RoleRiskJudge, outcome, head)
}

// Rejects a verdict that never expires, one that expires on a rebase that kept
// the change, a risky mark that a fix drops, and a judge whose failures leave
// the change unmarked or forever unjudged.
func TestJudgedRisk(t *testing.T) {
	returned := reviewRow(config.RoleRiskyReviewer, issue.OutcomeLowRisk, "h1")
	clean := endedRow("", issue.OutcomeRebased, withFrom("h1"), withHead("h2"))
	resolved := doneRow(config.RoleResolver, withFrom("h1"), withHead("h2"))
	holds := reviewRow(config.RoleRechecker, issue.OutcomeHolds, "h2")
	stale := reviewRow(config.RoleRechecker, issue.OutcomeStale, "h2")
	released := endedRow("", issue.OutcomeReleased)
	otherPlan := verdict(issue.OutcomeRisky, "h1")
	otherPlan.PlanStarted = planStarted

	for _, tt := range []struct {
		name             string
		head             string
		ledger           []issue.Attempt
		marked, unjudged bool
	}{
		{"nothing yet", "h1", nil, false, true},
		{"ordinary", "h1", []issue.Attempt{verdict(issue.OutcomeOrdinary, "h1")}, false, false},
		{"ordinary, then a fix", "h2", []issue.Attempt{verdict(issue.OutcomeOrdinary, "h1"), implemented("h2", 1)}, false, true},
		{"ordinary, then a clean rebase", "h2", []issue.Attempt{verdict(issue.OutcomeOrdinary, "h1"), clean}, false, false},
		{"ordinary, then a resolved rebase whose review holds", "h2", []issue.Attempt{verdict(issue.OutcomeOrdinary, "h1"), resolved, holds}, false, false},
		{"ordinary, then a resolved rebase whose review is stale", "h2", []issue.Attempt{verdict(issue.OutcomeOrdinary, "h1"), resolved, stale}, false, true},
		{"risky", "h1", []issue.Attempt{verdict(issue.OutcomeRisky, "h1")}, true, false},
		{"risky, then a fix", "h2", []issue.Attempt{verdict(issue.OutcomeRisky, "h1"), implemented("h2", 1)}, true, false},
		{"risky, then released", "h2", []issue.Attempt{verdict(issue.OutcomeRisky, "h1"), released, implemented("h2", 1)}, true, false},
		{"risky, then returned", "h1", []issue.Attempt{verdict(issue.OutcomeRisky, "h1"), returned}, false, false},
		{"returned, then a fix", "h2", []issue.Attempt{verdict(issue.OutcomeRisky, "h1"), returned, implemented("h2", 1)}, false, true},
		{"returned, then risky again", "h2", []issue.Attempt{verdict(issue.OutcomeRisky, "h1"), returned, verdict(issue.OutcomeRisky, "h2")}, true, false},
		{"one failure", "h1", []issue.Attempt{failedRow(config.RoleRiskJudge, "", withHead("h1"))}, false, true},
		{"repeated failures", "h1", []issue.Attempt{failedRow(config.RoleRiskJudge, "", withHead("h1")), verdict(issue.OutcomeTimeout, "h1")}, true, false},
		{"operator stops are not failures", "h1", []issue.Attempt{operatorStoppedRow(config.RoleRiskJudge, withHead("h1")), operatorStoppedRow(config.RoleRiskJudge, withHead("h1"))}, false, true},
		{"failures on an earlier change", "h2", []issue.Attempt{failedRow(config.RoleRiskJudge, "", withHead("h1")), failedRow(config.RoleRiskJudge, "", withHead("h1")), implemented("h2", 1)}, false, true},
		{"a verdict under another plan", "h1", []issue.Attempt{otherPlan}, false, true},
	} {
		mark, unjudged := issue.Ledger{Attempts: tt.ledger}.JudgedRisk(tt.head, observed{}.PlanScope())
		if (mark != nil) != tt.marked || unjudged != tt.unjudged {
			t.Errorf("%s: marked %t, unjudged %t; want %t, %t", tt.name, mark != nil, unjudged, tt.marked, tt.unjudged)
		}
	}
}

// A judge's failures must reach the risky-change reviewer instead of stopping
// the issue, alone or beside one failure of another role.
func TestJudgeFailuresDoNotStopTheIssue(t *testing.T) {
	failed := failedRow(config.RoleRiskJudge, "", withHead("h1"))
	reviewer := failedRow(config.RoleRiskyReviewer, "", withHead("h1"))
	for name, ledger := range map[string][]issue.Attempt{
		"judge only":              {failed, failed},
		"judge then one reviewer": {failed, failed, reviewer},
	} {
		o := observed{Snapshot: issue.Snapshot{Issue: openIssue(), PR: openPR("h1", false), CI: issue.CISuccess, Ledger: issue.Ledger{Attempts: ledger}}}
		o.Risk.Judged, o.riskUnjudged = o.Ledger.JudgedRisk("h1", o.PlanScope())
		if got := derive(o, testLimits); got.kind != actReview || o.ReviewRole() != config.RoleRiskyReviewer {
			t.Errorf("%s: %v (%s) by %s, want a risky-change review", name, got.kind, got.reason, o.ReviewRole())
		}
	}
	o := observed{Snapshot: issue.Snapshot{Issue: openIssue(), PR: openPR("h1", false), CI: issue.CISuccess, Ledger: issue.Ledger{Attempts: []issue.Attempt{reviewer, failed, reviewer}}}}
	if got := derive(o, testLimits); got.kind != actEscalate {
		t.Errorf("two reviewer failures around a judge's: %v, want escalate", got.kind)
	}
}

func riskFixture(t *testing.T, results ...string) (*fixture, *scriptedReviewer) {
	t.Helper()
	f := newFixture(t)
	f.s.config().Limits.FiledDrafts = 20
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	two := config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.s.config().Roles[config.RoleRiskJudge] = two
	f.s.config().Roles[config.RoleReviewer] = two
	f.s.config().Roles[config.RoleRiskyReviewer] = two
	f.s.config().Risk = config.Risk{Paths: []string{"risky/"}, Label: "risk"}
	h := &scriptedReviewer{results: results}
	f.fakeDelivery(h)
	f.approvedPR(write(t, "file.txt"))
	f.clearReviews()
	return f, h
}

func (f *fixture) judgeRisk() {
	f.t.Helper()
	requireNext(f.t, f, actJudgeRisk)
	o, err := f.s.observe(context.Background(), 7)
	if err == nil {
		err = f.s.perform(f.s.risk, o)(context.Background(), jobOf(o))
	}
	if err != nil {
		f.t.Fatal(err)
	}
}

func lowRiskResult(t *testing.T, reason any, review string) string {
	t.Helper()
	var result map[string]any
	if err := json.Unmarshal([]byte(review), &result); err != nil {
		t.Fatal(err)
	}
	result[lowRiskField] = reason
	return mustJSON(result)
}

const (
	riskyVerdict    = `{"verdict":"risky","category":"trust","path":"file.txt","reason":"It could skip a review. Ask @maintainer."}`
	ordinaryVerdict = `{"verdict":"ordinary","category":"","path":"","reason":"Only wording."}`
)

// The hand-back is not a review. Rejects reading its empty findings as an
// approval, which merges an unreviewed change, offering it again or judging
// again on the same head, and a repair turn that loses the field.
func TestLowRiskGoesToTheOrdinaryReviewer(t *testing.T) {
	finding := blockingAt("file.txt", 1, issue.GroundRegression, 0)
	f, h := riskFixture(
		t, riskyVerdict,
		lowRiskResult(t, "Only wording changes.", reviewResultJSON(issue.OutcomeChanges, finding)),
		lowRiskResult(t, "Only wording changes.", reviewResultJSON(issue.OutcomeApprove)),
		reviewResultJSON(issue.OutcomeApprove),
	)
	f.judgeRisk()
	requireNext(t, f, actReview)
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}

	if got := f.postedReviews(); len(got) != 0 {
		t.Fatalf("the hand-back posted reviews %+v", got)
	}
	last := f.lastAttempt(config.RoleRiskyReviewer)
	if last.Outcome != issue.OutcomeLowRisk || last.Detail != "Only wording changes." {
		t.Fatalf("risky reviewer's attempt = %+v, want low_risk", last)
	}
	for _, i := range []int{1, 2} {
		if !strings.Contains(string(h.specs[i].ResultSchema), `"low_risk"`) {
			t.Errorf("risky review turn %d has no low_risk field", i)
		}
	}
	if brief := h.specs[1].Brief; !strings.Contains(brief, "trust in file.txt: It could skip a review. Ask @\u200bmaintainer.") || !strings.Contains(brief, "set `low_risk`") {
		t.Errorf("risky brief does not give the judge's reason and the hand-back:\n%s", brief)
	}

	requireNext(t, f, actReview)
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	reviews := f.postedReviews()
	if len(reviews) != 1 || reviews[0].Risky || reviews[0].Verdict != issue.OutcomeApprove {
		t.Fatalf("reviews = %+v, want one ordinary approval", reviews)
	}
	if strings.Contains(string(h.specs[3].ResultSchema), `"low_risk"`) {
		t.Error("the ordinary reviewer was offered low_risk")
	}
	requireNext(t, f, actMerge)
}

// A null low_risk sends the findings to the checker. Applying the finder's
// facts directly would request changes even though the checker refutes them.
func TestRiskyReviewerCanKeepTheChange(t *testing.T) {
	raw := reviewResultJSON(issue.OutcomeChanges, blockingAt("file.txt", 1, issue.GroundRegression, 0))
	check := `{"checks":[{"finding":"1","holds":"no","reason":"The branch is unreachable.","origin":null,"trigger":null,"consequence":null,"confirmed":null,"duplicate":null,"group":null}]}`
	f, h := riskFixture(t, riskyVerdict, lowRiskResult(t, nil, raw), check)
	f.judgeRisk()
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	if got := f.postedReviews(); len(got) != 1 || !got[0].Risky || got[0].Verdict != issue.OutcomeApprove || len(got[0].Refuted) != 1 {
		t.Fatalf("reviews = %+v, want one risky approval with a refuted finding, attempts = %+v", got, f.ledger())
	}
	if len(h.specs) != 3 || strings.Contains(string(h.specs[2].ResultSchema), `"low_risk"`) {
		t.Fatal("want a checker turn with the checker schema")
	}
	requireNext(t, f, actMerge)
}

func TestOrdinaryVerdictGetsTheOrdinaryReviewer(t *testing.T) {
	f, h := riskFixture(t, ordinaryVerdict)
	f.judgeRisk()
	requireNext(t, f, actReview)
	o, err := f.s.observe(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if o.ReviewRole() != config.RoleReviewer {
		t.Errorf("role = %s, want the ordinary reviewer", o.ReviewRole())
	}
	if len(h.specs) != 1 || h.specs[0].Web || string(h.specs[0].ResultSchema) != string(risk.Schema) {
		t.Errorf("judge ran %d times, want once with its own schema and no web tools", len(h.specs))
	}
}

// The maintainer's marks need no judge and cannot be handed back, and a later
// risky round keeps the findings that a hand-back would drop.
func TestWhenTheChangeIsNeitherJudgedNorReturnable(t *testing.T) {
	for _, tt := range []struct {
		name  string
		setup func(f *fixture)
		role  string
	}{
		{"label", func(f *fixture) {
			f.edit(func(st *ghState) { st.Issue.Labels = append(st.Issue.Labels, openIssue("risk").Labels...) })
		}, config.RoleRiskyReviewer},
		{"path", func(f *fixture) { f.s.config().Risk.Paths = []string{"file.txt"} }, config.RoleRiskyReviewer},
		{"no judge configured", func(f *fixture) { delete(f.s.config().Roles, config.RoleRiskJudge) }, config.RoleReviewer},
		{"later risky round", func(f *fixture) {
			f.record(verdict(issue.OutcomeRisky, "earlier"))
			f.seedReview(issue.Review{Head: "earlier", Verdict: issue.OutcomeChanges, Risky: true})
		}, config.RoleRiskyReviewer},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, _ := riskFixture(t)
			tt.setup(f)

			requireNext(t, f, actReview)
			o, err := f.s.observe(context.Background(), 7)
			if err != nil {
				t.Fatal(err)
			}
			if o.ReviewRole() != tt.role || o.Returnable() {
				t.Errorf("role %s, returnable %t; want %s, not returnable", o.ReviewRole(), o.Returnable(), tt.role)
			}
		})
	}
}

// Plans stored before the judge carry marks, which must decode and mark nothing.
func TestStoredPlanMarksAreIgnored(t *testing.T) {
	var doc issue.Document
	err := json.Unmarshal([]byte(`{"plans":[{"value":{"text":"Do it.","risk":[{"category":"boot","reason":"r"}]}}]}`), &doc)
	if err != nil {
		t.Fatal(err)
	}
	if p := doc.LatestPlan(); p == nil || p.Text != "Do it." {
		t.Fatalf("plan = %+v, want the stored text", p)
	}
}

func TestWithLowRiskRequiresTheField(t *testing.T) {
	raw, err := withLowRisk(reviewerTemplate.Schema())
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Required   []string
		Properties map[string]json.RawMessage
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	// Strict output needs every property to be required.
	if len(schema.Required) != len(schema.Properties) || schema.Properties[lowRiskField] == nil || schema.Properties["findings"] == nil {
		t.Errorf("required %q for %d properties", schema.Required, len(schema.Properties))
	}
}
