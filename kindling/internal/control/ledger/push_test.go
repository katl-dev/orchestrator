package ledger

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

func TestTrailingPushFailures(t *testing.T) {
	missed := endedRow("", OutcomePushFailed, withHead("missed"))
	delivered := doneRow(config.RoleImplementer, withHead("delivered"))
	unchanged := doneRow(config.RoleImplementer, withHead("unchanged"))
	unchanged.Unchanged = true
	rebased := rebasedRow("old", "rebased")
	scouted := doneRow(config.RoleScout, withHead("read"))
	for _, tc := range []struct {
		name     string
		attempts []Attempt
		want     int
	}{
		{
			"review, harness failure and operator stop preserve the streak",
			[]Attempt{missed, reviewed(OutcomeApprove), failedRow("", ""), operatorStoppedRow(""), missed},
			2,
		},
		{"delivered head resets the streak", []Attempt{missed, delivered, missed}, 1},
		{"rebased head resets the streak", []Attempt{missed, rebased, missed}, 1},
		{"unchanged head preserves the streak", []Attempt{missed, unchanged, missed}, 2},
		{"a head a scout only read preserves the streak", []Attempt{missed, scouted, missed}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := Ledger{Attempts: tc.attempts}
			if got := l.TrailingPushFailures(); got != tc.want {
				t.Errorf("trailing push failures = %d, want %d", got, tc.want)
			}
		})
	}
}
