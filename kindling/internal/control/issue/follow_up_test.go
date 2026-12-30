package issue

import (
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Wrong implementations: the union of the reviews' follow-ups, and the last
// review whatever its head.
func TestReviewFollowUpsAreThoseOfTheLastReviewOfTheHead(t *testing.T) {
	x, y, z := Draft{Key: "x"}, Draft{Key: "y"}, Draft{Key: "z"}
	review := func(head string, d Draft) Review {
		return Review{Head: head, Findings: []Finding{{Location: ledger.Location{Path: "a.go", Line: 1}, Severity: SeverityFollowUp, Draft: &d}}}
	}
	merged := func(head string) Snapshot {
		pr := &github.PR{Number: 70, State: "closed", Merged: true}
		pr.Head.SHA = head
		return Snapshot{PR: pr}
	}
	keys := func(o Snapshot) []string {
		var k []string
		for _, d := range o.ReviewFollowUps() {
			k = append(k, d.Key)
		}
		return k
	}

	tests := []struct {
		name    string
		reviews []Review
		head    string
		want    []string
	}{
		{"the last of the merged head", []Review{review("h0", x), review("h1", y), review("h1", z)}, "h1", []string{"z"}},
		{"reviews of an earlier head only", []Review{review("h1", y)}, "h2", nil},
		{"a review carried to the merged head", []Review{review("h0", x), review("h1", y)}, "h1", []string{"y"}},
		{"no review", nil, "h1", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := merged(tt.head)
			o.Reviews = tt.reviews
			if got := keys(o); !slices.Equal(got, tt.want) {
				t.Errorf("filed %q, want %q", got, tt.want)
			}
		})
	}
}
