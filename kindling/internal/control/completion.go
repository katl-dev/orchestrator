package control

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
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

func (l Ledger) afterCompletion() []Attempt {
	_, i := l.lastCompletion()
	return l.Attempts[i+1:]
}

func (l Ledger) supersededPlan(p *Plan) bool {
	// Ledger order decides because the wall clock can move back between runs.
	// Started only identifies the planner row that wrote the plan.
	after := l.afterCompletion()
	if len(after) == len(l.Attempts) {
		return false // No completion.
	}
	return !slices.ContainsFunc(after, func(a Attempt) bool {
		return authored(a, config.RolePlanner) && a.Outcome == outcomeDone && a.Started.Equal(p.Started)
	})
}

func (l Ledger) completedPR(pr int) bool {
	return slices.ContainsFunc(l.Attempts, func(a Attempt) bool {
		return a.Completion != nil && a.Completion.PR >= pr
	})
}

// An open issue starts a new cycle after its merged PR was completed.
// Keep a newly observed merge visible so filing can still run.
func (l Ledger) withoutCompletedPR(issue github.Issue, pr *github.PR) *github.PR {
	if issue.State == "open" && pr != nil && pr.Merged && l.completedPR(pr.Number) {
		return nil
	}
	return pr
}

func (l Ledger) hasCompletion(c completion) bool {
	if c.PR != 0 {
		return l.completedPR(c.PR)
	}
	return slices.ContainsFunc(l.Attempts, func(a Attempt) bool {
		return a.Completion != nil && a.Completion.Decision.Equal(c.Decision)
	})
}

// Only fileMerged writes this opening line. A report line can also occur
// inside model prose and must match the header rendered for the observed PR.
var legacyMergedClosing = regexp.MustCompile(`^The (?:pull request|design) merged in #([1-9][0-9]*)(?: and creates no issues\.|, and kindling filed the issues it creates:\n)`)

// legacyCompletion recovers a legacy record without GitHub writes. The bool
// identifies records backed by the saved display, whose address can be reused.
func (d issueDocument) legacyCompletion(pr *github.PR, repo, branch string) (*pendingCompletion, bool) {
	// A current completion row consumes the old display. It cannot be an
	// account of a decision that was taken in a later cycle.
	last, _ := d.Ledger.lastCompletion()
	if d.Closing != nil && (last == nil || last.Outcome != outcomeCompleted) {
		c := d.legacyDisplayCompletion(pr, last, repo, branch)
		if (c.PR != 0 || !c.Decision.IsZero()) && !d.Ledger.hasCompletion(c) {
			return &pendingCompletion{completion: c}, true
		}
	}
	var n int
	for number, records := range d.PullRequests {
		if records.LegacyClosingRecorded {
			n = max(n, number)
		}
	}
	if n != 0 && !d.Ledger.completedPR(n) {
		return &pendingCompletion{completion: completion{PR: n}}, false
	}
	return nil, false
}

func (d issueDocument) legacyDisplayCompletion(pr *github.PR, last *Attempt, repo, branch string) completion {
	legacyMarker, _ := encodeMarker(kindClosing, Closing{})
	switch d.Closing.Marker {
	case keyMarker(kindClosing, "obsolete"):
		if d.MovedRequirements != nil {
			if decision, _ := (observed{ledger: d.Ledger}).pendingClosure(); decision != nil {
				return completion{Decision: decision.Started}
			}
		}
	case legacyMarker:
		body := d.Closing.Body
		if match := legacyMergedClosing.FindStringSubmatch(body); match != nil {
			if n, err := strconv.Atoi(match[1]); err == nil {
				return completion{PR: n}
			}
		}
		if pr != nil && pr.Merged {
			if inv := d.Ledger.mergedInvestigation(pr.Head.SHA); inv != nil &&
				strings.HasPrefix(body, groomClosingHeader(inv, pr.Number, repo, branch)) {
				return completion{PR: pr.Number}
			}
		}
		a := d.Ledger.last()
		if a != nil && a.Outcome == outcomeMet && a.Met != nil && !a.completedIssue() &&
			body == metClosingBody(a) && (last == nil || body != metClosingBody(last)) {
			// An identical account can still belong to a prior closed-met row.
			return completion{Decision: a.Started}
		}
	}
	return completion{}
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

func (s *Kindling) recoverCompletion(ctx context.Context, v github.Observation, doc *issueDocument) error {
	pending, legacyDisplay := doc.Completing, false
	if pending == nil {
		pending, legacyDisplay = doc.legacyCompletion(v.PR, s.config().Repo, s.defaultBranch)
	}
	if pending == nil {
		return nil
	}
	n := v.Issue.Number
	landed := v.Issue.State == "closed"
	if !landed {
		count, err := s.reopenCount(ctx, n)
		if err != nil {
			return err
		}
		landed = count > pending.Reopened
	}
	var err error
	switch {
	case !landed && legacyDisplay:
		err = s.rekeyLegacyClosing(ctx, n, *doc.Closing, pending.completion)
	default:
		err = s.store.settleCompletion(n, landed, pending)
	}
	if err == nil {
		*doc, err = s.store.load(n)
	}
	return err
}

// The intent is consumed in the same transaction as the row. A repeat can
// only find the same completed PR or decision, so it adds no second row.
func (s *issueStore) settleCompletion(n int, landed bool, recovered *pendingCompletion) error {
	_, err := s.update(n, func(d *issueDocument) bool {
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
	return s.store.settleCompletion(n, true, nil)
}
