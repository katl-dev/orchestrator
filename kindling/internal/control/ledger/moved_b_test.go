package ledger_test

import (
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// movedHarnessRows are two failures that held the issue and its release.
func movedHarnessReleaseRows(after time.Time) []ledger.Attempt {
	failed := after.Add(2 * time.Second)
	return []ledger.Attempt{
		decidetest.FailedRow(config.RoleImplementer, "harness failed", decidetest.WithStarted(after.Add(time.Second))),
		decidetest.FailedRow(config.RoleImplementer, "harness failed", decidetest.WithStarted(failed)),
		decidetest.KindlingRow(ledger.OutcomeEscalated, decidetest.WithStarted(after.Add(3*time.Second)), func(a *ledger.Attempt) {
			a.Statement = &ledger.Statement{Cause: ledger.CauseHarness, Raised: failed}
		}),
		decidetest.KindlingRow(ledger.OutcomeReleased, decidetest.WithStarted(after.Add(4*time.Second))),
	}
}

// Reject reviving a settled stop and letting a finished replacement plan
// consume the implementer's saved stop.
func TestReleasedRequirementSettles(t *testing.T) {
	started := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	released := []ledger.Attempt{
		decidetest.StoppedRow(config.RoleImplementer, movedRequirement(""), decidetest.WithStarted(started)),
		decidetest.KindlingRow(ledger.OutcomeEscalated, decidetest.WithStarted(started.Add(time.Second)), func(a *ledger.Attempt) {
			a.Statement = &ledger.Statement{Cause: ledger.CauseNeed, Raised: started}
		}),
		decidetest.KindlingRow(ledger.OutcomeReleased, decidetest.WithStarted(started.Add(2*time.Second))),
	}
	restated := started.Add(3 * time.Second)
	next := decidetest.WithStarted(restated)
	applied := started.Add(4 * time.Second)
	judged := []ledger.Attempt{
		decidetest.StoppedRow(config.RoleImplementer, movedRequirement(ledger.RequirementLocal), next),
		decidetest.DoneRow(config.RoleRequirementJudge, decidetest.WithStarted(applied), func(a *ledger.Attempt) {
			a.Requirement = &ledger.RequirementJudgment{Stop: restated, Disposition: ledger.RequirementDecide, Applied: applied}
		}),
	}

	for _, tc := range []struct {
		name     string
		stopRole string
		rows     []ledger.Attempt
		live     bool
	}{
		{"implementer delivers", config.RoleImplementer, []ledger.Attempt{decidetest.DoneRow(config.RoleImplementer, next)}, false},
		{"implementer stops", config.RoleImplementer, []ledger.Attempt{decidetest.StoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedDesign}, next)}, false},
		{"planner stops", config.RoleImplementer, []ledger.Attempt{decidetest.StoppedRow(config.RolePlanner, movedRequirement(ledger.RequirementLocal), next)}, false},
		{"planner finds work met", config.RoleImplementer, []ledger.Attempt{decidetest.EndedRow(config.RolePlanner, ledger.OutcomeMet, next)}, false},
		{"implementer reports unchecked met", config.RoleImplementer, []ledger.Attempt{decidetest.EndedRow(config.RoleImplementer, ledger.OutcomeMetUnchecked, next)}, false},
		{"implementer finishes without changes", config.RoleImplementer, []ledger.Attempt{decidetest.EndedRow(config.RoleImplementer, ledger.OutcomeNoChanges, next)}, false},
		{
			"implementer fails then finishes without changes",
			config.RoleImplementer,
			[]ledger.Attempt{
				decidetest.FailedRow(config.RoleImplementer, "harness failed", next),
				decidetest.EndedRow(config.RoleImplementer, ledger.OutcomeNoChanges, decidetest.WithStarted(applied)),
			},
			false,
		},
		{"planner finishes its own job", config.RolePlanner, []ledger.Attempt{decidetest.DoneRow(config.RolePlanner, next)}, false},
		{"planner finishes a replacement plan", config.RoleImplementer, []ledger.Attempt{decidetest.DoneRow(config.RolePlanner, next)}, true},
		{"accepted judgment then harness release", config.RoleImplementer, append(judged, movedHarnessReleaseRows(applied)...), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := ledger.Ledger{Attempts: append(released, tc.rows...)}
			l.Attempts[0].Role = tc.stopRole
			stop := l.ReleasedRequirement()
			if tc.live {
				if stop == nil || !stop.Started.Equal(started) {
					t.Fatalf("want the original saved stop, got %+v", stop)
				}
			} else if stop != nil {
				t.Fatalf("settled stop resurfaced: %+v", stop)
			}
		})
	}
}

func movedRequirement(scope string) ledger.Need {
	return ledger.Need{Kind: ledger.NeedMaintainer, Category: ledger.CategoryRequirement, Scope: scope, Summary: "Decide how admission survives rewrites"}
}
