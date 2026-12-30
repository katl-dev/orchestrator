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
func testCascade() Cascade {
	return Cascade{Jobs: Jobs{
		Implement: &implement.Job{}, Fix: &fix.Job{}, Rebase: &rebase.Job{}, Nits: &nits.Job{}, RestoreNits: &nits.RestoreJob{},
		Plan: &plan.Job{}, Scout: &scout.Job{}, ArchReview: &architecture.Job{}, Risk: &risk.Job{}, Review: &reviewjob.Job{}, Recheck: &recheck.Job{},
		Triage: &triage.Job{}, Diagnose: &diagnose.Job{}, Requirement: &requirement.Job{}, Grouping: &epicsplit.Job{}, Closure: &closure.Job{},
	}}
}

// ruled is testCascade under the given limits and no other configuration.
func ruled(limits config.Limits) Cascade {
	c := testCascade()
	c.Rules.Limits = limits
	return c
}

func derive(o Observation, limits config.Limits) Action { return ruled(limits).Derive(o.Facts) }

// deriveUnder is derive under the rest of s's configuration, for an issue s
// observed.
func deriveUnder(s *Kindling, o Observation, limits config.Limits) Action {
	c := testCascade()
	c.Rules = s.rules()
	c.Rules.Limits = limits
	c.Rules.NoRequirementJudge, c.Rules.NoDiagnoser = false, false
	return c.Derive(o.Facts)
}

// deriveQueued is derive with merge.queue on.
func deriveQueued(o Observation, limits config.Limits) Action {
	c := ruled(limits)
	c.Rules.QueueConfigured = true
	return c.Derive(o.Facts)
}

func deriveNext(o Observation, limits config.Limits) Action {
	return ruled(limits).deriveNext(o.Facts, limits)
}

func step(o Observation, limits config.Limits) Action { return ruled(limits).step(o.Facts, limits) }

func triaged(o Observation, limits config.Limits) Action {
	return ruled(limits).triaged(o.Facts, limits)
}

func ceilingAction(o Observation, act Action, limits config.Limits) Action {
	return ruled(limits).ceilingAction(o.Facts, act, limits)
}

func authorStep(o Observation, limits config.Limits, fix *issue.Fix, reason string) Action {
	return ruled(limits).implement(o.Facts, limits, fix, reason)
}

// The orders the decided job was built with.
func fixOf(a Action) *issue.Fix {
	if o := orderOf[implement.Order](a); o != nil {
		return o.Fix
	}
	if o := orderOf[fix.Order](a); o != nil {
		return &o.Fix
	}
	return nil
}

func freshAuthorOf(a Action) bool {
	o := orderOf[implement.Order](a)
	return o != nil && o.FreshAuthor
}

func triageOf(a Action) triage.Order {
	if o := orderOf[triage.Order](a); o != nil {
		return *o
	}
	return triage.Order{}
}

// scoutOf is the order of a decided scout, else nil.
func scoutOf(a Action) *scout.Order { return orderOf[scout.Order](a) }

// orderOf is the order of type T that the decided job was built with, else nil.
func orderOf[T any](a Action) *T {
	v := reflect.ValueOf(a.Job)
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
func implementing(fix *issue.Fix) Action { return testCascade().implementStep("", fix, false) }

// Rejects renaming a job: status shows these names, and a suspended record is
// adopted only by a job of the same name.
func TestJobNames(t *testing.T) {
	ordinary := Observation{}
	risky := Observation{Facts: Facts{Snapshot: issue.Snapshot{Risk: issue.RiskMarks{Label: true}}}}
	for _, tc := range []struct {
		kind ActionKind
		o    Observation
		want string
	}{
		{ActImplement, ordinary, "implement"},
		{ActFix, ordinary, "fix"},
		{ActRebase, ordinary, "rebase"},
		{ActNits, ordinary, "nits"},
		{ActRestoreNits, ordinary, "restore-nits"},
		{ActPlan, ordinary, "plan"},
		{ActScout, ordinary, "scout"},
		{ActArchReview, ordinary, "architecture"},
		{ActJudgeRisk, ordinary, "risk"},
		{ActReview, ordinary, "review"},
		{ActReview, risky, "risky-review"},
		{ActRecheck, ordinary, "recheck"},
		{ActTriage, ordinary, "triage"},
		{ActDiagnose, ordinary, "diagnosis"},
		{ActJudgeRequirement, ordinary, "requirement judge"},
		{ActAssessEpicSplit, ordinary, "epic split designer"},
		{ActAssessClosure, ordinary, "closure designer"},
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
		if got := prStage(Observation{}, implementing(tc.fix)); got != tc.want {
			t.Errorf("%s: stage = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Rejects launching a diagnosis the ceiling asked for as ordinary work, which
// the ceiling would refuse.
func TestCeilingDiagnosisIsMarkedAtTheCeiling(t *testing.T) {
	o := Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue(), Spend: issue.Spend{Outcome: issues.AtCeiling, Ceiling: 5}}}}
	got := ceilingAction(o, Action{Kind: ActImplement, Reason: "no pull request yet"}, spendLimits())
	if got.Kind != ActDiagnose || !got.AtCeiling || got.Job == nil {
		t.Fatalf("next = %+v, want a diagnosis job granted at the ceiling", got)
	}
}
