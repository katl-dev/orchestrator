package observe

import (
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

var reviewClock = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

// review is a review by login, submitted minutes after the clock's start.
func review(login, state, commit string, minutes int) github.Review {
	return github.Review{
		ID:          int64(minutes),
		User:        github.User{Login: login},
		State:       state,
		CommitID:    commit,
		SubmittedAt: reviewClock.Add(time.Duration(minutes) * time.Minute),
	}
}

func commitsOf(rs []github.Review) []string {
	var found []string
	for _, r := range rs {
		found = append(found, r.CommitID)
	}
	return found
}

// Only a trusted login's latest verdict counts, and the bot account's never
// does. Each case names the reading it rejects.
func TestReviewVerdicts(t *testing.T) {
	trusted := []string{"a", "b", "me"}
	for _, tt := range []struct {
		name      string
		reviews   []github.Review
		approvals []string // commits of the approving verdicts
		requests  int
	}{
		{"an approval", []github.Review{review("a", "APPROVED", "h1", 1)}, []string{"h1"}, 0},
		{"a login outside the list", []github.Review{review("stranger", "APPROVED", "h1", 1)}, nil, 0},
		// Trusting whoever kindling admits would let the bot's own review
		// approve its change.
		{"the bot, though listed", []github.Review{review("me", "APPROVED", "h1", 1)}, nil, 0},
		{"a request after an approval", []github.Review{review("a", "APPROVED", "h1", 1), review("a", "CHANGES_REQUESTED", "h1", 2)}, nil, 1},
		{"an approval after a request", []github.Review{review("a", "CHANGES_REQUESTED", "h1", 1), review("a", "APPROVED", "h2", 2)}, []string{"h2"}, 0},
		{"an approval and another login's request", []github.Review{review("a", "APPROVED", "h1", 1), review("b", "CHANGES_REQUESTED", "h1", 2)}, []string{"h1"}, 1},
		{"a comment after an approval", []github.Review{review("a", "APPROVED", "h1", 1), review("a", "COMMENTED", "h2", 2)}, []string{"h1"}, 0},
		{"a pending review", []github.Review{review("a", "PENDING", "h1", 1)}, nil, 0},
		// Falling back to the first approval would bring back what the
		// maintainer withdrew.
		{"a dismissal after two approvals", []github.Review{review("a", "APPROVED", "h1", 1), review("a", "APPROVED", "h2", 2), review("a", "DISMISSED", "h2", 3)}, nil, 0},
		{"a dismissed request", []github.Review{review("a", "CHANGES_REQUESTED", "h1", 1), review("a", "DISMISSED", "h1", 2)}, nil, 0},
		// The API lists reviews oldest first, but the verdict is the latest
		// by time and not by position.
		{"out of order", []github.Review{review("a", "CHANGES_REQUESTED", "h1", 2), review("a", "APPROVED", "h1", 1)}, nil, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := reviewVerdicts(tt.reviews, trusted, "me")
			if !slices.Equal(commitsOf(got.approvals), tt.approvals) || len(got.requests) != tt.requests {
				t.Errorf("approvals %v, requests %d; want %v, %d", commitsOf(got.approvals), len(got.requests), tt.approvals, tt.requests)
			}
		})
	}
}
