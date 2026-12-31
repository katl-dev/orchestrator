package issue

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func TestReleasedPrerequisiteApplies(t *testing.T) {
	open := &github.PR{State: "open"}
	for _, tc := range []struct {
		name       string
		pr         *github.PR
		generation int
		role       string
	}{
		{name: "planner", role: config.RolePlanner},
		{name: "planner with a kept pull request", pr: open, role: config.RolePlanner},
		{name: "implementer without a pull request", role: config.RoleImplementer},
		{name: "implementer with an open pull request", pr: open, role: config.RoleImplementer},
		{name: "at the generation bound", generation: 2, role: config.RolePlanner},
	} {
		stop := ledger.Attempt{Role: tc.role}
		stop.Stop(ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "Blocked by #30, #31: both change the queue"})
		o := Snapshot{
			Issue:      github.Issue{Number: 7, State: "open"},
			PR:         tc.pr,
			Generation: tc.generation,
			Ledger: ledger.Ledger{Attempts: []ledger.Attempt{
				stop,
				{Role: config.RoleTriager, Outcome: ledger.OutcomeDone, Triage: &ledger.Triage{Action: ledger.TriageMaintainer}},
				{Role: ledger.RoleKindling, Outcome: ledger.OutcomeEscalated},
				{Role: ledger.RoleKindling, Outcome: ledger.OutcomeReleased},
			}},
		}
		if o.ReleasedPrerequisite() == nil {
			t.Errorf("%s: the released prerequisite does not apply", tc.name)
		}
	}
}
