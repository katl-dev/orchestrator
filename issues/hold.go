package issues

import (
	"fmt"
	"slices"
	"time"
)

// CoveredHoldPRs lists the pull request recorded when the hold began (if any)
// followed by the pull requests recorded during the hold.
func CoveredHoldPRs(first int, later []int) []int {
	if first == 0 {
		return later
	}
	return append([]int{first}, later...)
}

// ShouldCoverHoldPR reports whether the labelled open pull request must be
// added to the hold. A zero number means no open pull request carries the label.
func ShouldCoverHoldPR(covered []int, labelledOpenPR int) bool {
	return labelledOpenPR != 0 && !slices.Contains(covered, labelledOpenPR)
}

// CoveredHoldPRHeld checks whether any covered pull request still carries the
// label. The caller supplies the read and identifies errors for missing PRs.
func CoveredHoldPRHeld(covered []int, labelled func(int) (bool, error), missing func(error) bool) (bool, error) {
	for _, number := range covered {
		held, err := labelled(number)
		if err != nil {
			if missing(err) {
				continue
			}
			return false, fmt.Errorf("observe held pull request #%d: %w", number, err)
		}
		if held {
			return true, nil
		}
	}
	return false, nil
}

// HoldTimelineEvent is a comment or label event from the item's timeline.
type HoldTimelineEvent struct {
	ID        int64
	Event     string
	Label     string
	CreatedAt time.Time
}

// HoldLabelRemoved reports whether the latest event for label removed it
// during the raise. The timeline must be in GitHub's order. When there is a
// removal, statement returns the statement's GitHub time and the ID of the
// comment on this item that orders a tie (the statement or its pointer).
func HoldLabelRemoved(timeline []HoldTimelineEvent, label string, statement func() (time.Time, int64, error)) (bool, error) {
	for i, event := range slices.Backward(timeline) {
		if !SameLabel(event.Label, label) || (event.Event != "labeled" && event.Event != "unlabeled") {
			continue
		}
		if event.Event == "labeled" {
			return false, nil
		}
		createdAt, comment, err := statement()
		if err != nil {
			return false, err
		}
		if !event.CreatedAt.Equal(createdAt) {
			return event.CreatedAt.After(createdAt), nil
		}
		// Comment and event IDs come from different sequences. The timeline
		// positions settle a tie using the comment on the same item.
		posted := slices.IndexFunc(timeline, func(e HoldTimelineEvent) bool {
			return e.Event == "commented" && e.ID == comment
		})
		if comment == 0 || posted < 0 {
			return false, fmt.Errorf("timeline does not yet order hold comment %d and label removal %d", comment, event.ID)
		}
		return i > posted, nil
	}
	return false, nil
}
