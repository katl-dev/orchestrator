package publish

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Only finish.Completer.Merged writes this opening line. A report line can also occur
// inside model prose and must match the header rendered for the observed PR.
var legacyMergedClosing = regexp.MustCompile(`^The (?:pull request|design) merged in #([1-9][0-9]*)(?: and creates no issues\.|, and kindling filed the issues it creates:\n)`)

// legacyCompletion recovers a legacy record without GitHub writes. The bool
// identifies records backed by the saved display, whose address can be reused.
func legacyCompletion(d issue.Document, pr *github.PR, repo, branch string) (*issue.PendingCompletion, bool) {
	// A current completion row consumes the old display. It cannot be an
	// account of a decision that was taken in a later cycle.
	last, _ := d.Ledger.LastCompletion()
	if d.Closing != nil && (last == nil || last.Outcome != ledger.OutcomeCompleted) {
		c := legacyDisplayCompletion(d, pr, last, repo, branch)
		if (c.PR != 0 || !c.Decision.IsZero()) && !d.Ledger.HasCompletion(c) {
			return &issue.PendingCompletion{Completion: c}, true
		}
	}
	var n int
	for number, records := range d.PullRequests {
		if records.LegacyClosingRecorded {
			n = max(n, number)
		}
	}
	if n != 0 && !d.Ledger.CompletedPR(n) {
		return &issue.PendingCompletion{Completion: ledger.Completion{PR: n}}, false
	}
	return nil, false
}

func legacyDisplayCompletion(d issue.Document, pr *github.PR, last *ledger.Attempt, repo, branch string) ledger.Completion {
	legacyMarker, _ := issue.EncodeMarker(issue.KindClosing, issue.Closing{})
	switch d.Closing.Marker {
	case issue.KeyMarker(issue.KindClosing, "obsolete"):
		if d.MovedRequirements != nil {
			if decision, _ := (issue.Snapshot{Ledger: d.Ledger}).PendingClosure(); decision != nil {
				return ledger.Completion{Decision: decision.Started}
			}
		}
	case legacyMarker:
		body := d.Closing.Body
		if match := legacyMergedClosing.FindStringSubmatch(body); match != nil {
			if n, err := strconv.Atoi(match[1]); err == nil {
				return ledger.Completion{PR: n}
			}
		}
		if pr != nil && pr.Merged {
			if inv := d.Ledger.MergedInvestigation(pr.Head.SHA); inv != nil &&
				strings.HasPrefix(body, GroomClosingHeader(inv, pr.Number, repo, branch)) {
				return ledger.Completion{PR: pr.Number}
			}
		}
		a := d.Ledger.Last()
		if a != nil && a.Outcome == ledger.OutcomeMet && a.Met != nil && !a.CompletedIssue() &&
			body == MetClosingBody(a) && (last == nil || body != MetClosingBody(last)) {
			// An identical account can still belong to a prior closed-met row.
			return ledger.Completion{Decision: a.Started}
		}
	}
	return ledger.Completion{}
}

func (p *Publisher) reopenCount(ctx context.Context, n int) (int, error) {
	events, err := p.GitHub.IssueEvents(ctx, n)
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

func (p *Publisher) Recover(ctx context.Context, v github.Observation, doc *issue.Document) error {
	pending, legacyDisplay := doc.Completing, false
	if pending == nil {
		pending, legacyDisplay = legacyCompletion(*doc, v.PR, p.Repo(), p.DefaultBranch())
	}
	if pending == nil {
		return nil
	}
	if doc.ReplacementBatch.Pending() && pending.Decision.Equal(doc.ReplacementBatch.Grant) {
		// The replacement verifies the close reason and all recorded
		// transfers before consuming its completion intent.
		return nil
	}
	n := v.Issue.Number
	landed := v.Issue.State == "closed"
	if !landed {
		count, err := p.reopenCount(ctx, n)
		if err != nil {
			return err
		}
		landed = count > pending.Reopened
	}
	var err error
	switch {
	case !landed && legacyDisplay:
		err = p.rekeyLegacyClosing(ctx, n, *doc.Closing, pending.Completion)
	default:
		err = p.settleCompletion(n, landed, pending)
	}
	if err == nil {
		*doc, err = p.Store.Load(n)
	}
	return err
}

// Completed settles the completion recorded for issue n, whose close has landed.
func (p *Publisher) Completed(n int) error {
	return p.settleCompletion(n, true, nil)
}

// LegacyPR is the pull request whose merge a legacy record of the issue names as
// its completion, or zero.
func (p *Publisher) LegacyPR(d issue.Document, pr *github.PR) int {
	if legacy, _ := legacyCompletion(d, pr, p.Repo(), p.DefaultBranch()); legacy != nil {
		return legacy.PR
	}
	return 0
}

// The intent is consumed in the same transaction as the row. A repeat can
// only find the same completed PR or decision, so it adds no second row.
func (p *Publisher) settleCompletion(n int, landed bool, recovered *issue.PendingCompletion) error {
	_, err := p.Store.Update(n, func(d *issue.Document) bool {
		pending := d.Completing
		if pending == nil {
			pending = recovered
		}
		if pending == nil {
			return false
		}
		changed := d.Completing != nil
		d.Completing = nil
		if landed {
			return d.RecordCompletion(pending.Completion) || changed
		}
		return changed
	})
	return err
}

func (p *Publisher) CloseCompleted(ctx context.Context, n int) error {
	// Reconcile checks the state and reopen events before repeating a close
	// whose response was lost. The close is the last GitHub write.
	if err := p.GitHub.CloseIssue(ctx, n); err != nil {
		return err
	}
	return p.Completed(n)
}
