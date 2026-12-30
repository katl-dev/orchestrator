package ledger

import (
	"reflect"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// Reject treating grouping as a new decision or looking past a subsequent
// refusal or planner attempt.
func TestPendingCeilingSplit(t *testing.T) {
	decision := triageRow(Triage{Action: TriageSplit}, withStarted(planStarted))
	decision.Purpose = PurposeCeilingTriage
	hold := endedRow(RoleKindling, OutcomeEscalated)
	release := endedRow(RoleKindling, OutcomeReleased)
	group := Attempt{Role: config.RoleDesigner, Purpose: PurposeEpicSplit, Outcome: OutcomeDone}
	failedGroup := group
	failedGroup.Outcome = OutcomeFailed
	for _, tc := range []struct {
		name  string
		after []Attempt
		want  *Attempt
	}{
		{"failed grouping", []Attempt{hold, release, failedGroup}, &decision},
		{"two groupings", []Attempt{hold, release, group, group}, &decision},
		{"refused split", []Attempt{release, group, endedRow(RoleKindling, OutcomeRefused)}, nil},
		{"later plan", []Attempt{release, group, planned()}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := Ledger{Attempts: append([]Attempt{decision}, tc.after...)}
			if got := l.PendingCeilingSplit(); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("pending split = %+v, want %+v", got, tc.want)
			}
		})
	}
}
