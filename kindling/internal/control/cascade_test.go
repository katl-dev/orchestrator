package control

import (
	"reflect"
	"testing"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/architecture"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/closure"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/diagnose"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/epicsplit"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/fix"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/implement"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/nits"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/plan"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/rebase"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/recheck"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/requirement"
	reviewjob "github.com/katl-dev/orchestrator/kindling/internal/control/jobs/review"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/risk"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/scout"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/triage"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// testCascade holds jobs that reach nothing, which is all deciding needs.
func testCascade() cascade {
	return cascade{jobs: jobSet{
		implement: &implement.Job{}, fix: &fix.Job{}, rebase: &rebase.Job{}, nits: &nits.Job{}, restoreNits: &nits.RestoreJob{},
		plan: &plan.Job{}, scout: &scout.Job{}, archReview: &architecture.Job{}, risk: &risk.Job{}, review: &reviewjob.Job{}, recheck: &recheck.Job{},
		triage: &triage.Job{}, diagnose: &diagnose.Job{}, requirement: &requirement.Job{}, grouping: &epicsplit.Job{}, closure: &closure.Job{},
	}}
}

func derive(o observed, limits config.Limits) action { return testCascade().derive(o, limits) }

func deriveNext(o observed, limits config.Limits) action { return testCascade().deriveNext(o, limits) }

func step(o observed, limits config.Limits) action { return testCascade().step(o, limits) }

func triaged(o observed, limits config.Limits) action { return testCascade().triaged(o, limits) }

func ceilingAction(o observed, act action, limits config.Limits) action {
	return testCascade().ceilingAction(o, act, limits)
}

func authorStep(o observed, limits config.Limits, fix *issue.Fix, reason string) action {
	return testCascade().implement(o, limits, fix, reason)
}

// The orders the decided job was built with.
func fixOf(a action) *issue.Fix {
	if o := orderOf[implement.Order](a); o != nil {
		return o.Fix
	}
	if o := orderOf[fix.Order](a); o != nil {
		return &o.Fix
	}
	return nil
}

func freshAuthorOf(a action) bool {
	o := orderOf[implement.Order](a)
	return o != nil && o.FreshAuthor
}

func triageOf(a action) triage.Order {
	if o := orderOf[triage.Order](a); o != nil {
		return *o
	}
	return triage.Order{}
}

// scoutOf is the order of a decided scout, else nil.
func scoutOf(a action) *scout.Order { return orderOf[scout.Order](a) }

// orderOf is the order of type T that the decided job was built with, else nil.
func orderOf[T any](a action) *T {
	v := reflect.ValueOf(a.job)
	if v.Kind() != reflect.Struct {
		return nil
	}
	if f := v.FieldByName("Order"); f.IsValid() {
		if o, ok := f.Interface().(T); ok {
			return &o
		}
	}
	return nil
}

// implementing is the implement step a test runs without deciding it.
func implementing(fix *issue.Fix) action { return testCascade().implementStep("", fix, false) }

func architectureStep(o observed, head string) action { return testCascade().architectureStep(o, head) }

// Rejects renaming a job: status shows these names, and a suspended record is
// adopted only by a job of the same name.
func TestJobNames(t *testing.T) {
	ordinary := observed{}
	risky := observed{Snapshot: issue.Snapshot{Risk: issue.RiskMarks{Label: true}}}
	for _, tc := range []struct {
		kind actionKind
		o    observed
		want string
	}{
		{actImplement, ordinary, "implement"},
		{actFix, ordinary, "fix"},
		{actRebase, ordinary, "rebase"},
		{actNits, ordinary, "nits"},
		{actRestoreNits, ordinary, "restore-nits"},
		{actPlan, ordinary, "plan"},
		{actScout, ordinary, "scout"},
		{actArchReview, ordinary, "architecture"},
		{actJudgeRisk, ordinary, "risk"},
		{actReview, ordinary, "review"},
		{actReview, risky, "risky-review"},
		{actRecheck, ordinary, "recheck"},
		{actTriage, ordinary, "triage"},
		{actDiagnose, ordinary, "diagnosis"},
		{actJudgeRequirement, ordinary, "requirement judge"},
		{actAssessEpicSplit, ordinary, "epic split designer"},
		{actAssessClosure, ordinary, "closure designer"},
	} {
		if got := jobName(tc.o, tc.kind); got != tc.want {
			t.Errorf("jobName(%s) = %q, want %q", tc.kind, got, tc.want)
		}
	}
}

// Rejects losing what an implement step answers, which only its stage shows.
func TestImplementStepStage(t *testing.T) {
	for _, tc := range []struct {
		name string
		fix  *issue.Fix
		want string
	}{
		{"a new delivery", nil, "Updating PR"},
		{"review findings", &issue.Fix{Head: "h"}, "Fixing findings"},
		{"failed CI", &issue.Fix{Head: "h", CI: []github.Job{{}}}, "Fixing CI"},
		{"a failed merge group", &issue.Fix{Head: "h", Group: true}, "Fixing CI"},
	} {
		if got := prStage(observed{}, implementing(tc.fix)); got != tc.want {
			t.Errorf("%s: stage = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Rejects launching a diagnosis the ceiling asked for as ordinary work, which
// the ceiling would refuse.
func TestCeilingDiagnosisIsMarkedAtTheCeiling(t *testing.T) {
	o := observed{Snapshot: issue.Snapshot{Issue: openIssue(), Spend: issue.Spend{Outcome: issues.AtCeiling, Ceiling: 5}}}
	got := ceilingAction(o, action{kind: actImplement, reason: "no pull request yet"}, spendLimits())
	if got.kind != actDiagnose || !got.atCeiling || got.job == nil {
		t.Fatalf("next = %+v, want a diagnosis job granted at the ceiling", got)
	}
}
