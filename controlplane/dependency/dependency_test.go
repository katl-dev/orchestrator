package dependency

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

// Rejects counting each proposed link against the original list independently.
func TestCheckCapacityForSet(t *testing.T) {
	item := github.Issue{Number: 1}
	for n := range 99 {
		item.BlockedBy = append(item.BlockedBy, issues.IssueRef{Number: 100 + n, Repository: "o/r"})
	}
	graph := Graph{Repository: "o/r"}
	if why := graph.CheckCapacity(item, []int{100, 2, 2}); why != "" {
		t.Fatalf("existing and repeated links consumed extra places: %s", why)
	}
	if why := graph.CheckCapacity(item, []int{100, 2, 3}); !strings.Contains(why, "#1 cannot be recorded as blocked by #3. It has 100 blockers") {
		t.Fatalf("capacity refusal = %q", why)
	}
}

// Rejects discarding a preceding verified addition when the next read lags.
func TestEnsureCountsPreviouslyVerifiedBlockers(t *testing.T) {
	ref := func(n int) issues.IssueRef { return issues.IssueRef{Number: n, Repository: "o/r"} }
	var visible []issues.IssueRef
	for n := range 99 {
		visible = append(visible, ref(100+n))
	}
	graph := Graph{
		Repository: "o/r",
		Read: func(_ context.Context, n int) (github.Issue, error) {
			return github.Issue{Number: n, State: "OPEN", BlockedBy: visible}, nil
		},
		Add: func(context.Context, int, int) error {
			t.Fatal("submitted a link with no room")
			return nil
		},
	}
	link := Link{Waiting: 1, Blocker: 2}
	present, why, err := graph.Ensure(t.Context(), &link, map[int][]issues.IssueRef{1: {ref(199), ref(100)}}, nil)
	if present || err != nil || !strings.Contains(why, "100 blockers and the limit is 100") {
		t.Fatalf("Ensure = %v, %q, %v", present, why, err)
	}
}

// Rejects submitting the same permanent refusal again when the read-back
// failed after the write. A fresh observation may still show success.
func TestEnsureResumesRejectedWriteByObservation(t *testing.T) {
	var reads, writes int
	var saved Link
	unavailable := errors.New("dependency list unavailable")
	graph := Graph{
		Repository: "o/r",
		Read: func(_ context.Context, n int) (github.Issue, error) {
			item := github.Issue{Number: n, State: "OPEN"}
			if n == 1 {
				reads++
				switch reads {
				case 2:
					return github.Issue{}, unavailable
				case 3:
					item.BlockedBy = []issues.IssueRef{{Number: 2, Repository: "o/r"}}
				}
			}
			return item, nil
		},
		Add: func(context.Context, int, int) error {
			writes++
			return &github.StatusError{Status: http.StatusUnprocessableEntity}
		},
	}
	link := Link{Waiting: 1, Blocker: 2}
	present, why, err := graph.Ensure(t.Context(), &link, nil, func() error {
		saved = link
		return nil
	})
	if present || why != "" || !errors.Is(err, unavailable) || saved.Rejection == nil {
		t.Fatalf("first Ensure = %v, %q, %v, saved = %+v", present, why, err, saved)
	}
	present, why, err = graph.Ensure(t.Context(), &saved, nil, nil)
	if !present || why != "" || err != nil || writes != 1 {
		t.Fatalf("recovered Ensure = %v, %q, %v after %d writes", present, why, err, writes)
	}
}
