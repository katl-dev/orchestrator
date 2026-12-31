package measures_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
)

// Rejects comparing sites in report order and giving a refutation a second disposition.
func TestReviewFindingMeasures(t *testing.T) {
	location := func(path string, line int) field.Location {
		t.Helper()
		loc, err := field.NewLocation(path, line, func(string) (int, bool) { return 10, true })
		if err != nil {
			t.Fatal(err)
		}
		return loc
	}
	a, b := location("a.go", 2), location("b.go", 5)
	round := measures.ReviewRound{
		Generation:     2,
		Role:           "reviewer",
		ReviewProfiles: measures.ReviewProfiles{Finder: "fixture/finder/high"},
		Findings: []measures.ReviewFinding{
			{
				Holds:               true,
				Reported:            review.Facts{Elsewhere: []field.Location{a, b}},
				Checked:             &review.Check{Confirmed: []field.Location{b, a, a}},
				ReportedDisposition: review.ArchitectureFollowUp,
				CheckedDisposition:  review.ArchitectureFollowUp,
			},
			{
				Holds:               true,
				Reported:            review.Facts{Elsewhere: []field.Location{a, b}},
				Checked:             &review.Check{Confirmed: []field.Location{location("a.go", 3), b}},
				ReportedDisposition: review.ArchitectureFollowUp,
				CheckedDisposition:  review.Nit,
			},
			{Reported: review.Facts{Elsewhere: []field.Location{a}}, ReportedDisposition: review.Block},
		},
	}
	figures := compute(t, measures.Records{Reviews: measures.ReviewRecords{
		Sequences: []measures.ReviewSequence{{PR: 7, End: measures.ReviewClosed, Rounds: []measures.ReviewRound{round}}},
	}})
	key := measures.ReviewRoleKey{
		ReviewProfileKey: measures.ReviewProfileKey{By: "finder", Profile: round.Finder},
		Role:             round.Role,
	}
	want := measures.ReviewFindingTotals{
		Holds:        2,
		Refuted:      1,
		Corrections:  map[string]int{"elsewhere": 1, "refuted": 1},
		Dispositions: map[string]int{"other": 1},
	}
	if got := figures.Reviews.Findings[key]; !reflect.DeepEqual(got, want) {
		t.Fatalf("finding totals = %+v, want %+v", got, want)
	}
}

// Rejects including a merge before its observation window matures or counting
// bug reports just outside either endpoint of that window.
func TestReviewEscapedDefectBoundaries(t *testing.T) {
	merge := now.Add(-90 * 24 * time.Hour)
	profiles := measures.ReviewProfiles{Finder: "fixture/finder/high", Checker: "fixture/checker/low"}
	figures := compute(t, measures.Records{Reviews: measures.ReviewRecords{
		RiskyMerges: []measures.RiskyMerge{
			{PR: 10, Merged: merge, ReviewProfiles: profiles},
			{PR: 11, Merged: merge.Add(time.Nanosecond), ReviewProfiles: profiles},
			{PR: 12, Merged: merge.Add(-time.Nanosecond), ReviewProfiles: profiles},
		},
		Bugs: []measures.ReviewBug{
			{Issue: 20, PR: 10, Created: merge.Add(-time.Nanosecond)},
			{Issue: 21, PR: 10, Created: merge},
			{Issue: 22, PR: 10, Created: now},
			{Issue: 23, PR: 10, Created: now.Add(time.Nanosecond)},
			{Issue: 24, PR: 11, Created: merge.Add(time.Nanosecond)},
		},
	}})
	want := measures.ReviewDefectTotals{RiskyChanges: 2, EscapedDefects: 2}
	for _, key := range []measures.ReviewProfileKey{
		{By: "finder", Profile: profiles.Finder},
		{By: "checker", Profile: profiles.Checker},
	} {
		if got := figures.Reviews.Defects[key]; got != want {
			t.Errorf("defect totals for %+v = %+v, want %+v", key, got, want)
		}
	}
}
