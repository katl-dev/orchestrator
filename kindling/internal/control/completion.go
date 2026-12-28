package control

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// A completion names either the merged PR or the attempt that decided to close.
type completion struct {
	PR       int       `json:"pr,omitempty"`
	Decision time.Time `json:"decision,omitzero"`
}

type pendingCompletion struct {
	completion
	Reopened int `json:"reopened"`
}

func (c completion) key() string {
	if c.PR != 0 {
		return fmt.Sprintf("pr:%d", c.PR)
	}
	return "decision:" + timeKey(c.Decision)
}

func (l Ledger) lastCompletion() (*Attempt, int) {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if l.Attempts[i].completedIssue() {
			return &l.Attempts[i], i
		}
	}
	return nil, -1
}

func (l Ledger) supersededPlan(p *Plan) bool {
	last, _ := l.lastCompletion()
	return last != nil && !last.Started.Before(p.Started)
}

func (l Ledger) completedPR(pr int) bool {
	return slices.ContainsFunc(l.Attempts, func(a Attempt) bool {
		return a.Completion != nil && a.Completion.PR >= pr
	})
}

func (l Ledger) hasCompletion(c completion) bool {
	if c.PR != 0 {
		return l.completedPR(c.PR)
	}
	return slices.ContainsFunc(l.Attempts, func(a Attempt) bool {
		return a.Completion != nil && a.Completion.Decision.Equal(c.Decision)
	})
}

// Only the fixed lines in fileMerged and groom identify the PR in an old
// closing account. The rest of the account can contain draft titles and links.
var legacyMergedClosing = regexp.MustCompile(`(?m)(?:\AThe (?:pull request|design)|^\[Report\]\(https://github\.com/[^\n]+\)) merged in #([1-9][0-9]*)(?:[.,]| and creates no issues\.)`)

func (d issueDocument) legacyCompletion() *pendingCompletion {
	var c completion
	for n, pr := range d.PullRequests {
		if pr.LegacyClosingRecorded {
			c.PR = max(c.PR, n)
		}
	}

	// A current completion row consumes the old display. It cannot be an
	// account of a decision that was taken in a later cycle.
	legacyMarker, _ := encodeMarker(kindClosing, Closing{})
	last, _ := d.Ledger.lastCompletion()
	if d.Closing != nil && (last == nil || last.Outcome != outcomeCompleted) &&
		(d.Closing.Marker == legacyMarker || d.Closing.Marker == keyMarker(kindClosing, "obsolete")) {
		if match := legacyMergedClosing.FindStringSubmatch(d.Closing.Body); match != nil {
			if pr, err := strconv.Atoi(match[1]); err == nil {
				c.PR = max(c.PR, pr)
			}
		}
		if c.PR == 0 {
			a := d.Ledger.last()
			switch {
			case a != nil && a.Outcome == outcomeMet && a.Met != nil && !a.completedIssue() &&
				(last == nil || d.Closing.Body != metClosingBody(last)):
				// The same old display can survive a closed-met row and a
				// reopen. In that case it still belongs to the prior decision.
				c.Decision = a.Started
			case d.MovedRequirements != nil:
				if decision, _ := (observed{ledger: d.Ledger}).pendingClosure(); decision != nil {
					c.Decision = decision.Started
				}
			}
		}
	}
	if c.PR == 0 && c.Decision.IsZero() || d.Ledger.hasCompletion(c) {
		return nil
	}
	return &pendingCompletion{completion: c}
}

func (d issueDocument) completionIntent() *pendingCompletion {
	if d.Completing != nil {
		return d.Completing
	}
	return d.legacyCompletion()
}

func (s *Kindling) reopenCount(ctx context.Context, n int) (int, error) {
	events, err := s.gh.IssueEvents(ctx, n)
	if err != nil {
		return 0, fmt.Errorf("read reopen events for #%d: %w", n, err)
	}
	count := 0
	for _, event := range events {
		if event.Event == "reopened" {
			count++
		}
	}
	return count, nil
}

func (s *Kindling) recoverCompletion(ctx context.Context, issue github.Issue, pending *pendingCompletion) error {
	landed := issue.State == "closed"
	if !landed {
		count, err := s.reopenCount(ctx, issue.Number)
		if err != nil {
			return err
		}
		landed = count > pending.Reopened
	}
	return s.store.settleCompletion(issue.Number, landed)
}

// The intent is consumed in the same transaction as the row. A repeat can
// only find the same completed PR or decision, so it adds no second row.
func (s *issueStore) settleCompletion(n int, landed bool) error {
	_, err := s.update(n, func(d *issueDocument) bool {
		pending := d.completionIntent()
		if pending == nil {
			return false
		}
		changed := d.Completing != nil
		d.Completing = nil
		if landed {
			return d.recordCompletion(pending.completion) || changed
		}
		return changed
	})
	return err
}

func (d *issueDocument) recordCompletion(c completion) bool {
	if d.Ledger.hasCompletion(c) {
		return false
	}
	d.Ledger.Attempts = append(d.Ledger.Attempts, Attempt{
		Role: roleKindling, Outcome: outcomeCompleted, Completion: &c, Started: time.Now(),
	})
	return true
}

func (s *Kindling) closeCompletedIssue(ctx context.Context, n int) error {
	// Reconcile checks the state and reopen events before repeating a close
	// whose response was lost. The close is the last GitHub write.
	if err := s.gh.CloseIssue(ctx, n); err != nil {
		return err
	}
	return s.store.settleCompletion(n, true)
}
