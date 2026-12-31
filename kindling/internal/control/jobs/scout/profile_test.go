package scout

import (
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Only a judging review that asked for a wider search escalates the scout.
// Reject escalating for rows that reuse the architecture role outside judging,
// or for a stored structure finding.
func TestProfileEscalatesAfterMissedCandidates(t *testing.T) {
	planStarted := time.Date(2026, 12, 3, 20, 0, 0, 0, time.UTC)
	scout := ledger.Attempt{Role: config.RoleScout, Head: "h1", Outcome: ledger.OutcomeDone, PlanStarted: planStarted}
	judge := ledger.Attempt{Role: config.RoleArchitecture, Head: "h1", Outcome: ledger.OutcomeMore, PlanStarted: planStarted}
	nit, closure, stopped := judge, judge, judge
	nit.Nit = true
	closure.ClosureFor = planStarted
	stopped.Outcome = ledger.OutcomeStopped
	j := New(func() *config.Config {
		return &config.Config{Roles: map[string]config.RoleSpec{
			config.RoleScout: {Profiles: []string{"one/a/low", "two/b/low"}},
		}}
	}, nil, nil, nil)
	for _, tc := range []struct {
		name    string
		review  ledger.Attempt
		reviews []issue.Review
		want    string
	}{
		{"wider search", judge, nil, "two/b/low"},
		{"nit", nit, nil, "one/a/low"},
		{"closure", closure, nil, "one/a/low"},
		{"operator stop", stopped, nil, "one/a/low"},
		{
			"stored structure finding",
			scout,
			[]issue.Review{{
				Head:     "h1",
				Verdict:  ledger.OutcomeApprove,
				Findings: []issue.Finding{{Severity: "structure", Body: "a second name resolver"}},
			}},
			"one/a/low",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := issue.Snapshot{
				Plan:    &issue.Plan{Started: planStarted},
				Replan:  &ledger.Attempt{},
				Ledger:  ledger.Ledger{Attempts: []ledger.Attempt{scout, tc.review}},
				Reviews: tc.reviews,
			}
			if got := j.profile(o); got != tc.want {
				t.Errorf("scout profile = %q, want %q", got, tc.want)
			}
		})
	}
}
