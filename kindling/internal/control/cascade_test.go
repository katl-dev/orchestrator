package control

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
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
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
)

// testCascade holds jobs that reach nothing, which is all deciding needs.
//
// Deliberate duplication: testCascade in decide/cascade_test.go builds the same. Join
// them if decide offers a cascade without jobs.
func testCascade() decide.Cascade {
	return decide.Cascade{Jobs: decide.Jobs{
		Implement: &implement.Job{}, Fix: &fix.Job{}, Rebase: &rebase.Job{}, Nits: &nits.Job{}, RestoreNits: &nits.RestoreJob{},
		Plan: &plan.Job{}, Scout: &scout.Job{}, ArchReview: &architecture.Job{}, Risk: &risk.Job{}, Review: &reviewjob.Job{}, Recheck: &recheck.Job{},
		Triage: &triage.Job{}, Diagnose: &diagnose.Job{}, Requirement: &requirement.Job{}, Grouping: &epicsplit.Job{}, Closure: &closure.Job{},
	}}
}

// ruled is testCascade under the given limits and no other configuration.
func ruled(limits config.Limits) decide.Cascade {
	c := testCascade()
	c.Rules.Limits = limits
	return c
}

func derive(o observe.Observation, limits config.Limits) decide.Action {
	return ruled(limits).Derive(o.Facts)
}

// deriveUnder is derive under the rest of s's configuration, for an issue s
// observed.
func deriveUnder(s *Kindling, o observe.Observation, limits config.Limits) decide.Action {
	c := testCascade()
	c.Rules = s.rules()
	c.Rules.Limits = limits
	c.Rules.NoRequirementJudge, c.Rules.NoDiagnoser = false, false
	return c.Derive(o.Facts)
}

// deriveQueued is derive with merge.queue on.
func deriveQueued(o observe.Observation, limits config.Limits) decide.Action {
	c := ruled(limits)
	c.Rules.QueueConfigured = true
	return c.Derive(o.Facts)
}

// implementing is an implement step a test runs without deciding it.
func implementing(fix *issue.Fix) decide.Action {
	return decide.Action{Kind: decide.ActImplement, Job: testCascade().Jobs.Implement.With(implement.Order{Fix: fix})}
}

func freshAuthorOf(a decide.Action) bool {
	o := decidetest.OrderOf[implement.Order](a.Job)
	return o != nil && o.FreshAuthor
}

// Rejects renaming a job: status shows these names, and a suspended record is
// adopted only by a job of the same name.
func TestJobNames(t *testing.T) {
	ordinary := observe.Observation{}
	risky := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Risk: issue.RiskMarks{Label: true}}}}
	for _, tc := range []struct {
		kind decide.ActionKind
		o    observe.Observation
		want string
	}{
		{decide.ActImplement, ordinary, "implement"},
		{decide.ActFix, ordinary, "fix"},
		{decide.ActRebase, ordinary, "rebase"},
		{decide.ActNits, ordinary, "nits"},
		{decide.ActRestoreNits, ordinary, "restore-nits"},
		{decide.ActPlan, ordinary, "plan"},
		{decide.ActScout, ordinary, "scout"},
		{decide.ActArchReview, ordinary, "architecture"},
		{decide.ActJudgeRisk, ordinary, "risk"},
		{decide.ActReview, ordinary, "review"},
		{decide.ActReview, risky, "risky-review"},
		{decide.ActRecheck, ordinary, "recheck"},
		{decide.ActTriage, ordinary, "triage"},
		{decide.ActDiagnose, ordinary, "diagnosis"},
		{decide.ActJudgeRequirement, ordinary, "requirement judge"},
		{decide.ActAssessEpicSplit, ordinary, "epic split designer"},
		{decide.ActAssessClosure, ordinary, "closure designer"},
	} {
		if got := jobName(tc.o, tc.kind); got != tc.want {
			t.Errorf("jobName(%s) = %q, want %q", tc.kind, got, tc.want)
		}
	}
}

// Rejects a stage that does not name what an implement step answers.
func TestImplementStepStage(t *testing.T) {
	for _, tc := range []struct {
		repairs decide.Repair
		want    string
	}{
		{decide.RepairNone, "Updating PR"},
		{decide.RepairFindings, "Fixing findings"},
		{decide.RepairCI, "Fixing CI"},
	} {
		if got := prStage(observe.Observation{}, decide.Action{Kind: decide.ActImplement, Repairs: tc.repairs}); got != tc.want {
			t.Errorf("repairs %d: stage = %q, want %q", tc.repairs, got, tc.want)
		}
	}
}
