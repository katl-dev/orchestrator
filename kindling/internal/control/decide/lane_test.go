package decide

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/lane"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// lanePR is issue n's approved, green pull request, behind the default branch,
// whose number is 70+n. Lower issue numbers rank first.
//
// Deliberate duplication: lanePR in control/lane_test.go builds the same facts. Join
// them if a third package needs them.
func lanePR(n int, edit ...func(*Facts)) Facts {
	o := Facts{
		Snapshot: issue.Snapshot{
			Issue:  github.Issue{Number: n, State: "open"},
			PR:     &github.PR{Number: 70 + n, State: "open"},
			CI:     issue.CISuccess,
			Review: &issue.Review{Head: "h", Verdict: ledger.OutcomeApprove},
		},
		Behind: true,
	}
	o.PR.Head.SHA = "h"
	for _, e := range edit {
		e(&o)
	}
	return o
}

// Reject holding replans, saved sessions or triage, and applying the limit
// when either setting is disabled.
func TestPlannedAheadExemptions(t *testing.T) {
	limits := decidetest.Limits
	limits.OpenPRs, limits.PlannedAhead = 1, 1
	for _, tt := range []struct {
		name string
		edit func(*Facts, *config.Limits)
		want ActionKind
	}{
		{"ordinary first plan", func(*Facts, *config.Limits) {}, ActWait},
		{
			"replan with PR",
			func(o *Facts, _ *config.Limits) {
				o.PR = githubtest.OpenPR("head", true)
				o.Replan = &ledger.Attempt{Triage: &ledger.Triage{Action: ledger.TriageRedo}}
			},
			ActPlan,
		},
		{
			"replan without PR",
			func(o *Facts, _ *config.Limits) {
				o.Replan = &ledger.Attempt{Triage: &ledger.Triage{Action: ledger.TriageRedo}}
			},
			ActPlan,
		},
		{
			"saved plan",
			func(o *Facts, _ *config.Limits) {
				o.Suspended = &issue.SuspendedJob{Kind: ActPlan.String()}
			},
			ActPlan,
		},
		{
			"plan before triage",
			func(o *Facts, _ *config.Limits) {
				o.Ledger.Attempts = []ledger.Attempt{decidetest.HandoverStop("design")}
			},
			ActPlanStop,
		},
		{
			"triage after planner budget",
			func(o *Facts, limits *config.Limits) {
				limits.Attempts = 1
				o.Ledger.Attempts = []ledger.Attempt{decidetest.FailedRow(config.RolePlanner, "")}
			},
			ActTriage,
		},
		{"zero planning limit", func(_ *Facts, limits *config.Limits) { limits.PlannedAhead = 0 }, ActPlan},
		{"zero pull request cap", func(_ *Facts, limits *config.Limits) { limits.OpenPRs = 0 }, ActPlan},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue()}, Place: lane.Place{OpenPRs: 1, Ready: 1, Unsettled: true}}
			limits := limits
			tt.edit(&o, &limits)
			if act := derive(o, limits); act.Kind != tt.want {
				t.Errorf("next = %s (%s), want %s", act.Kind, act.Reason, tt.want)
			}
		})
	}
}

// Reject merging a head while the maintainer's scope question about it is open,
// or holding it once triage has split off the remainder.
func TestLaneEntryHoldsAnUnresolvedScopeDiagnosis(t *testing.T) {
	diagnosis := ledger.Attempt{
		Role:    config.RoleDiagnoser,
		Purpose: ledger.PurposeCeilingDiagnosis,
		Outcome: ledger.OutcomeDone,
		Triage:  &ledger.Triage{Action: ledger.DiagnosisScope},
	}
	remainder := ledger.Attempt{Role: ledger.RoleKindling, Purpose: ledger.PurposeCeilingTriage, Replan: &ledger.ReplanCompletion{}}
	for _, tt := range []struct {
		name     string
		attempts []ledger.Attempt
		inLane   bool
	}{
		{"no diagnosis", nil, true},
		{"scope unresolved", []ledger.Attempt{diagnosis}, false},
		{"remainder split off", []ledger.Attempt{diagnosis, remainder}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			entry, open := LaneEntry(lanePR(1, func(o *Facts) { o.Ledger.Attempts = tt.attempts }))
			if !open || !entry.Owned || entry.InLane != tt.inLane {
				t.Errorf("entry = %+v, open %t; want owned and in lane %t", entry, open, tt.inLane)
			}
		})
	}
}
