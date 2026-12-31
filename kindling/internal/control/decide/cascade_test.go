package decide

import (
	"testing"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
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
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// testCascade holds jobs that reach nothing, which is all deciding needs.
//
// Deliberate duplication: testCascade in control/cascade_test.go builds the same. Join
// them if decide offers a cascade without jobs.
func testCascade() Cascade {
	return Cascade{Jobs: Jobs{
		Implement:   &implement.Job{},
		Fix:         &fix.Job{},
		Rebase:      &rebase.Job{},
		Nits:        &nits.Job{},
		RestoreNits: &nits.RestoreJob{},
		Plan:        &plan.Job{},
		Scout:       &scout.Job{},
		ArchReview:  &architecture.Job{},
		Risk:        &risk.Job{},
		Review:      &reviewjob.Job{},
		Recheck:     &recheck.Job{},
		Triage:      &triage.Job{},
		Diagnose:    &diagnose.Job{},
		Requirement: &requirement.Job{},
		Grouping:    &epicsplit.Job{},
		Closure:     &closure.Job{},
	}}
}

// ruled is testCascade under the given limits and no other configuration.
func ruled(limits config.Limits) Cascade {
	c := testCascade()
	c.Rules.Limits = limits
	return c
}

func derive(o Facts, limits config.Limits) Action { return ruled(limits).Derive(o) }

// deriveQueued is derive with merge.queue on.
func deriveQueued(o Facts, limits config.Limits) Action {
	c := ruled(limits)
	c.Rules.QueueConfigured = true
	return c.Derive(o)
}

func step(o Facts, limits config.Limits) Action { return ruled(limits).step(o, limits) }

func triaged(o Facts, limits config.Limits) Action {
	return ruled(limits).triaged(o, limits)
}

func ceilingAction(o Facts, act Action, limits config.Limits) Action {
	return ruled(limits).ceilingAction(o, act, limits)
}

func authorStep(o Facts, limits config.Limits, fix *issue.Fix, reason string) Action {
	return ruled(limits).implement(o, limits, fix, reason)
}

// Rejects launching a diagnosis the ceiling asked for as ordinary work, which
// the ceiling would refuse.
func TestCeilingDiagnosisIsMarkedAtTheCeiling(t *testing.T) {
	o := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Spend: issue.Spend{Outcome: issues.AtCeiling, Ceiling: 5}}}
	got := ceilingAction(o, Action{Kind: ActImplement, Reason: "no pull request yet"}, decidetest.SpendLimits())
	if got.Kind != ActDiagnose || !got.AtCeiling || got.Job == nil {
		t.Fatalf("next = %+v, want a diagnosis job granted at the ceiling", got)
	}
}

// Rejects losing what an implement step answers, which only its stage shows.
func TestImplementStepRepairs(t *testing.T) {
	for _, tc := range []struct {
		name string
		fix  *issue.Fix
		want Repair
	}{
		{"a new delivery", nil, RepairNone},
		{"review findings", &issue.Fix{Head: "h"}, RepairFindings},
		{"failed CI", &issue.Fix{Head: "h", CI: []github.Job{{}}}, RepairCI},
		{"a failed merge group", &issue.Fix{Head: "h", Group: true}, RepairCI},
	} {
		if got := testCascade().implementStep("", tc.fix, false).Repairs; got != tc.want {
			t.Errorf("%s: repairs = %d, want %d", tc.name, got, tc.want)
		}
	}
}
