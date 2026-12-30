package decide

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// A generic wait label would hide the difference between CI and a prerequisite.
func TestPRStage(t *testing.T) {
	for _, tt := range []struct {
		want string
		o    Facts
	}{
		{"Running CI", Facts{Snapshot: issue.Snapshot{CI: issue.CIPending}, BlockedBy: []int{9}}},
		{"Blocked", Facts{Snapshot: issue.Snapshot{CI: issue.CIPending, Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.KindlingRow(ledger.OutcomeDeferred)}}}, BlockedBy: []int{9}}},
		{"Resolving conflicts", Facts{Conflict: true}},
		{"Review", Facts{Snapshot: issue.Snapshot{CI: issue.CISuccess}}},
		{"Fixing findings", rejected(decidetest.InForce, decidetest.Reviewed(ledger.OutcomeChanges))},
	} {
		o := tt.o
		o.Issue = decidetest.OpenIssue()
		o.PR = githubtest.OpenPR("h1", true)
		a := derive(o, decidetest.Limits)
		if got := ShownStage(o, a); got != tt.want {
			t.Errorf("%s: got %q, want %q", a.Reason, got, tt.want)
		}
	}
}

// Rejects renaming a job: status shows these names, and a suspended record is
// adopted only by a job of the same name.
func TestJobNames(t *testing.T) {
	ordinary := Facts{}
	risky := Facts{Snapshot: issue.Snapshot{Risk: issue.RiskMarks{Label: true}}}
	for _, tc := range []struct {
		kind ActionKind
		o    Facts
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
		if got := JobName(tc.o, tc.kind); got != tc.want {
			t.Errorf("JobName(%s) = %q, want %q", tc.kind, got, tc.want)
		}
	}
}

// Rejects a stage that does not name what an implement step answers.
func TestImplementStepStage(t *testing.T) {
	for _, tc := range []struct {
		repairs Repair
		want    string
	}{
		{RepairNone, "Updating PR"},
		{RepairFindings, "Fixing findings"},
		{RepairCI, "Fixing CI"},
	} {
		if got := ShownStage(Facts{}, Action{Kind: ActImplement, Repairs: tc.repairs}); got != tc.want {
			t.Errorf("repairs %d: stage = %q, want %q", tc.repairs, got, tc.want)
		}
	}
}
