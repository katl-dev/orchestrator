package workitem

import (
	"context"
	"strconv"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
)

// stepCycleHolds advances an existing escalation even after the graph changes.
// Scope supplies a new cause only on a fresh graph pass after release.
func (r reconciler) stepCycleHolds(ctx context.Context, key controlplane.Key) (time.Duration, error) {
	number, err := strconv.Atoi(key.ID)
	if err != nil {
		return 0, nil
	}
	fact := r.store.Dependencies(number)
	holds, err := decisions.ListHolds(ctx, r.store)
	if err != nil {
		return 0, err
	}
	var after time.Duration
	for _, hold := range holds {
		if hold.Number != number || hold.Category != decisions.HoldDependencyCycle {
			continue
		}
		if hold.Active() {
			if r.decisions == nil {
				return interval, nil
			}
			state, next, err := r.decisions.PollHold(ctx, number, hold.Category, hold.Cause)
			if state == decisions.Released && err == nil {
				// Refresh the cycle's endpoints before Scope evaluates a new
				// hold. The maintainer may have edited a link without its
				// webhook reaching the cache yet.
				for _, member := range fact.Cycle.Members {
					r.issues.InvalidateIssue(member)
				}
				r.store.Requeue(controlplane.ScopeKey)
			}
			return max(next, time.Millisecond), err
		}
		if hold.Phase == string(decisions.Released) && hold.Cause == fact.Raise {
			fact.Raise = ""
		}
		if r.decisions != nil {
			next, err := r.decisions.WatchReleasedHold(ctx, number, hold.Category, hold.Cause)
			if err != nil {
				return 0, err
			}
			after = controlplane.Sooner(after, next)
		}
	}
	// Skip GitHub reads while a resync is pending. Hold checks the cause at commit.
	if fact.Raise != "" && r.decisions != nil && !r.store.DependencyGraphPending() {
		// Scope may have observed a different representative before an
		// earlier issue recorded its hold. The current hold wins.
		for _, hold := range holds {
			if hold.PreventsCycleHold(number, fact.Cycle.Members) {
				return interval, nil
			}
		}
		_, next, err := r.decisions.Hold(ctx, decisions.HoldRequest{
			Number:   number,
			Category: decisions.HoldDependencyCycle,
			Cause:    fact.Raise,
			Cycle:    &fact.Cycle,
		})
		return max(next, time.Millisecond), err
	}
	return after, nil
}
