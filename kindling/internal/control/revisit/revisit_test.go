package revisit

import (
	"errors"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Reject queueing an unchanged issue on every listing, missing a change to the
// issue or its pull request, and never sweeping again.
func TestListingFindsWhatChanged(t *testing.T) {
	var b Board
	now := time.Now()
	i := github.Issue{Number: 7, UpdatedAt: now}
	list := func(at time.Time, pr *github.PR) (sweep, changed bool) {
		sweep = b.Relist(at)
		changed = b.List(7, i, nil, pr)
		fp, _ := b.Listed(7)
		b.Passed(7, fp)
		return sweep, changed
	}

	if sweep, changed := list(now, nil); !sweep || !changed {
		t.Errorf("first listing: sweep %t, changed %t, want both", sweep, changed)
	}
	if sweep, changed := list(now.Add(time.Minute), nil); sweep || changed {
		t.Errorf("unchanged: sweep %t, changed %t, want neither", sweep, changed)
	}
	if _, changed := list(now.Add(time.Minute), &github.PR{Number: 70}); !changed {
		t.Error("a new pull request went unnoticed")
	}
	b.Forget(7)
	if _, changed := list(now.Add(time.Minute), &github.PR{Number: 70}); !changed {
		t.Error("a forgotten issue was skipped")
	}
	if sweep, _ := list(now.Add(sweepInterval), nil); !sweep {
		t.Error("no sweep after the interval")
	}
	b.SweepNext()
	if sweep, _ := list(now.Add(sweepInterval), nil); !sweep {
		t.Error("no sweep when asked for")
	}
}

// Reject retrying without end, which hammers GitHub on a permanent failure,
// and retrying into a spent rate limit.
func TestFailuresAreRetriedAFewTimes(t *testing.T) {
	var b Board
	failure := errors.New("not yet recorded")
	for range len(retryDelays) {
		if _, retry := b.Failed(7, failure); !retry {
			t.Fatal("a failed pass was not retried")
		}
	}
	if _, retry := b.Failed(7, failure); retry {
		t.Error("a failure past the last delay was retried before the resync")
	}
	if _, retry := b.Failed(8, &github.ErrRateLimited{}); retry {
		t.Error("a spent rate limit was retried")
	}
	b.Settled(7)
	if _, retry := b.Failed(7, failure); !retry {
		t.Error("a success did not end the run of failures")
	}
}
