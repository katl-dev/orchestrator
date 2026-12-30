package ledger

import (
	"slices"
	"testing"
)

// Reject dropping prerequisite evidence at a hold boundary or retaining an
// older record after a later entry releases the blocker.
func TestRecordedPrerequisites(t *testing.T) {
	for _, tc := range []struct {
		name     string
		attempts []Attempt
		want     []int
	}{
		{
			name: "links and deferrals across release",
			attempts: []Attempt{
				{Outcome: OutcomeDeferred, Blocker: 30},
				{Outcome: OutcomeReleased},
				{Outcome: OutcomeLinked, Blockers: []int{31, 32}, ReleasedBlockers: []int{32}},
				{Outcome: OutcomeDeferred, Blocker: 31, Blockers: []int{33}},
				{Outcome: OutcomeReplanned, Blockers: []int{34}},
				{Outcome: OutcomeLinked, Blockers: []int{35}},
				{Outcome: OutcomeDeferred},
			},
			want: []int{30, 31, 33, 35},
		},
		{
			name: "recorded again after blocker release",
			attempts: []Attempt{
				{Outcome: OutcomeDeferred, Blocker: 30},
				{Outcome: OutcomeReplanned, Blockers: []int{30}, ReleasedBlockers: []int{30}},
				{Outcome: OutcomeLinked, Blockers: []int{30}},
			},
			want: []int{30},
		},
		{
			name: "later deferral releases earlier blocker",
			attempts: []Attempt{
				{Outcome: OutcomeDeferred, Blocker: 30},
				{Outcome: OutcomeReleased},
				{Outcome: OutcomeDeferred, Blocker: 30, ReleasedBlockers: []int{30}},
			},
		},
		{
			name: "replan releases earlier blocker",
			attempts: []Attempt{
				{Outcome: OutcomeDeferred, Blocker: 30},
				{Outcome: OutcomeReplanned, Blockers: []int{30}, ReleasedBlockers: []int{30}},
			},
		},
		{
			name: "legacy stuck hold",
			attempts: []Attempt{
				{Outcome: OutcomeDeferred, Blocker: 30},
				{Outcome: OutcomeStuck},
			},
			want: []int{30},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := Ledger{Attempts: tc.attempts}
			if got := l.RecordedPrerequisites(); !slices.Equal(got, tc.want) {
				t.Fatalf("recorded prerequisites = %v, want %v", got, tc.want)
			}
		})
	}
}
