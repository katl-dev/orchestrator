package issues_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/issues"
)

// Reject releasing the gate on a failed read, even if the next PR is labelled.
func TestCoveredHoldPRHeldReturnsReadError(t *testing.T) {
	readErr := errors.New("read failed")
	held, err := issues.CoveredHoldPRHeld([]int{70, 71}, func(number int) (bool, error) {
		if number == 70 {
			return false, readErr
		}
		return true, nil
	}, func(error) bool { return false })
	if held || !errors.Is(err, readErr) || !strings.Contains(err.Error(), "#70") {
		t.Fatalf("covered hold = %v, error %v, want read error for #70", held, err)
	}
}

// Reject using timestamps alone to order a tie or counting a removal that
// predates the raise or a re-add. Without a removal, the lookup is unnecessary.
func TestHoldLabelRemoved(t *testing.T) {
	const label = "seter/action-needed"
	postedAt := time.Date(2026, time.December, 8, 12, 0, 0, 0, time.UTC)
	comment := issues.HoldTimelineEvent{ID: 20, Event: "commented", CreatedAt: postedAt}
	removal := issues.HoldTimelineEvent{ID: 10, Event: "unlabeled", Label: strings.ToUpper(label), CreatedAt: postedAt}
	before, after := removal, removal
	before.CreatedAt = postedAt.Add(-time.Second)
	after.CreatedAt = postedAt.Add(time.Second)
	readd := issues.HoldTimelineEvent{ID: 11, Event: "labeled", Label: label, CreatedAt: after.CreatedAt}
	otherLabel := issues.HoldTimelineEvent{ID: 12, Event: "labeled", Label: "area/runner", CreatedAt: after.CreatedAt}

	for _, tc := range []struct {
		name     string
		timeline []issues.HoldTimelineEvent
		removed  bool
		lookup   bool
		wantErr  bool
	}{
		{name: "before statement", timeline: []issues.HoldTimelineEvent{before, comment}, lookup: true},
		{name: "after statement", timeline: []issues.HoldTimelineEvent{after}, removed: true, lookup: true},
		{name: "tie before comment", timeline: []issues.HoldTimelineEvent{removal, comment}, lookup: true},
		{name: "tie after comment", timeline: []issues.HoldTimelineEvent{comment, removal, otherLabel}, removed: true, lookup: true},
		{name: "tie without comment", timeline: []issues.HoldTimelineEvent{removal}, lookup: true, wantErr: true},
		{name: "later re-add", timeline: []issues.HoldTimelineEvent{comment, removal, readd}},
		{name: "no removal", timeline: []issues.HoldTimelineEvent{comment, otherLabel}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookedUp := false
			removed, err := issues.HoldLabelRemoved(tc.timeline, label, func() (time.Time, int64, error) {
				lookedUp = true
				return postedAt, comment.ID, nil
			})
			if removed != tc.removed || (err != nil) != tc.wantErr || lookedUp != tc.lookup {
				t.Fatalf("removed = %v, error = %v, comment lookup = %v, want removed = %v, error present = %v, lookup = %v",
					removed, err, lookedUp, tc.removed, tc.wantErr, tc.lookup)
			}
		})
	}
}
