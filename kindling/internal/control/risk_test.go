package control

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/risk"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func verdict(outcome, head string) ledger.Attempt {
	return reviewRow(config.RoleRiskJudge, outcome, head)
}

// A judge's failures must reach the risky-change reviewer instead of stopping
// the issue, alone or beside one failure of another role.
func TestJudgeFailuresDoNotStopTheIssue(t *testing.T) {
	failed := failedRow(config.RoleRiskJudge, "", withHead("h1"))
	reviewer := failedRow(config.RoleRiskyReviewer, "", withHead("h1"))
	for name, history := range map[string][]ledger.Attempt{
		"judge only":              {failed, failed},
		"judge then one reviewer": {failed, failed, reviewer},
	} {
		o := Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue(), PR: githubtest.OpenPR("h1", false), CI: issue.CISuccess, Ledger: ledger.Ledger{Attempts: history}}}}
		o.Risk.Judged, o.RiskUnjudged = o.Ledger.JudgedRisk("h1", o.PlanScope())
		if got := derive(o, testLimits); got.Kind != ActReview || o.ReviewRole() != config.RoleRiskyReviewer {
			t.Errorf("%s: %v (%s) by %s, want a risky-change review", name, got.Kind, got.Reason, o.ReviewRole())
		}
	}
	o := Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue(), PR: githubtest.OpenPR("h1", false), CI: issue.CISuccess, Ledger: ledger.Ledger{Attempts: []ledger.Attempt{reviewer, failed, reviewer}}}}}
	if got := derive(o, testLimits); got.Kind != ActEscalate {
		t.Errorf("two reviewer failures around a judge's: %v, want escalate", got.Kind)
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
	requireNext(f.t, f, ActJudgeRisk)
	o, err := f.s.observe(context.Background(), 7)
	if err == nil {
		err = f.s.perform(f.s.jobs.Risk, o)(context.Background(), jobOf(o))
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
	result["low_risk"] = reason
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
		lowRiskResult(t, "Only wording changes.", reviewResultJSON(ledger.OutcomeChanges, finding)),
		lowRiskResult(t, "Only wording changes.", reviewResultJSON(ledger.OutcomeApprove)),
		reviewResultJSON(ledger.OutcomeApprove),
	)
	f.judgeRisk()
	requireNext(t, f, ActReview)
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}

	if got := f.postedReviews(); len(got) != 0 {
		t.Fatalf("the hand-back posted reviews %+v", got)
	}
	last := f.lastAttempt(config.RoleRiskyReviewer)
	if last.Outcome != ledger.OutcomeLowRisk || last.Detail != "Only wording changes." {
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

	requireNext(t, f, ActReview)
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	reviews := f.postedReviews()
	if len(reviews) != 1 || reviews[0].Risky || reviews[0].Verdict != ledger.OutcomeApprove {
		t.Fatalf("reviews = %+v, want one ordinary approval", reviews)
	}
	if strings.Contains(string(h.specs[3].ResultSchema), `"low_risk"`) {
		t.Error("the ordinary reviewer was offered low_risk")
	}
	requireNext(t, f, ActMerge)
}

func TestOrdinaryVerdictGetsTheOrdinaryReviewer(t *testing.T) {
	f, h := riskFixture(t, ordinaryVerdict)
	f.judgeRisk()
	requireNext(t, f, ActReview)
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
			f.edit(func(st *githubtest.State) { st.Issue.Labels = append(st.Issue.Labels, openIssue("risk").Labels...) })
		}, config.RoleRiskyReviewer},
		{"path", func(f *fixture) { f.s.config().Risk.Paths = []string{"file.txt"} }, config.RoleRiskyReviewer},
		{"no judge configured", func(f *fixture) { delete(f.s.config().Roles, config.RoleRiskJudge) }, config.RoleReviewer},
		{"later risky round", func(f *fixture) {
			f.record(verdict(ledger.OutcomeRisky, "earlier"))
			f.seedReview(issue.Review{Head: "earlier", Verdict: ledger.OutcomeChanges, Risky: true})
		}, config.RoleRiskyReviewer},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, _ := riskFixture(t)
			tt.setup(f)

			requireNext(t, f, ActReview)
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
