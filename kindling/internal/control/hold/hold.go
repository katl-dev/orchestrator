// Package hold owns how an issue is held for the maintainer: the statement of
// what to do, its publication and labels, the record of a label applied by
// hand, and the record of its release. A repeat of any of them finds what an
// earlier one wrote. It leaves why and when to hold or release to its caller.
package hold

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Store is the recorded documents a hold reads and writes.
type Store interface {
	Load(n int) (issue.Document, error)
	Edit(n int, edit func(*issue.Document)) error
	Update(n int, edit func(*issue.Document) bool) (bool, error)
}

// Publisher publishes what a hold records.
type Publisher interface {
	Record(ctx context.Context, n int, edit func(*issue.Document)) error
	Pending(ctx context.Context, n int) error
}

// GitHub is the label calls a hold makes.
type GitHub interface {
	AddLabel(ctx context.Context, n int, label string) error
	IssueTimeline(ctx context.Context, n int) ([]github.IssueEvent, error)
}

// Holder raises and releases holds. All its fields are required.
type Holder struct {
	Store     Store
	Publisher Publisher
	GitHub    GitHub
	Log       *slog.Logger
	// Append records a completed ledger entry and publishes it.
	Append func(ctx context.Context, n int, a ledger.Attempt) error
	// Reversal reads whether the maintainer reversed a requirement decision
	// during the hold being released.
	Reversal func(context.Context, issue.Snapshot, ledger.Ledger) (*ledger.RequirementReversal, error)
	// LastCheckReport is the report a statement gives as evidence.
	LastCheckReport func(issue.Snapshot) string
	// Wake queues another pass over an issue.
	Wake func(n int)
}

// Raise records the hold and its statement before writing to GitHub.
// The ledger and statement key identify a hold already recorded.
//
// The reason for a hold can end after the caller observed it, so moot is asked
// under the issue's document lock, only when no hold is recorded yet. When it
// reports true nothing is recorded or written and dropped is true.
func (h *Holder) Raise(ctx context.Context, o issue.Snapshot, st ledger.Statement, moot func() bool) (dropped bool, err error) {
	n := o.Issue.Number
	if err := h.Store.Edit(n, func(d *issue.Document) {
		if d.Ledger.Escalated() || d.Ledger.Raised() {
			return
		}
		if moot() {
			dropped = true
			return
		}
		var raisedBy ledger.Attempt
		if last := d.Ledger.Last(); last != nil {
			raisedBy = *last
		}
		st.Raised = raisedBy.Started
		hold := ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeRaised, Started: time.Now()}
		if o.PR != nil && o.PR.State == "open" && !o.PR.Merged {
			hold.PR = o.PR.Number
		}
		if saved := d.Statement(st.Raised); saved != nil {
			// A statement from an interrupted handoff already owns this key.
			st = *saved
		} else {
			issue.AddRecord(&d.Statements, st, n, issue.KeyMarker(issue.KindStatement, ledger.TimeKey(st.Raised)),
				renderStatement(st, raisedBy, o.PR, hold.PR, h.evidence(o)))
		}
		hold.Statement = &st
		if o.PR != nil && o.PR.Merged {
			hold.Head = o.PR.Head.SHA
		}
		d.Ledger.Attempts = append(d.Ledger.Attempts, hold)
	}); err != nil {
		return false, err
	}
	if dropped {
		return true, nil
	}
	return false, h.Finish(ctx, o.Issue, o.PR)
}

// Finish resumes the writes for the recorded hold.
func (h *Holder) Finish(ctx context.Context, ghIssue github.Issue, pr *github.PR) error {
	n := ghIssue.Number
	doc, err := h.Store.Load(n)
	if err != nil || !doc.Ledger.Raised() {
		return err
	}
	// Publication recovers the statement's URL by its marker after a lost POST.
	if err := h.Publisher.Pending(ctx, n); err != nil {
		return err
	}
	hold := doc.Ledger.Last()
	if hold.PR != 0 {
		// The raise's marker deduplicates the pointer in the store and on GitHub.
		if err := h.Publisher.Record(ctx, n, func(d *issue.Document) {
			st := d.Statement(hold.Statement.Raised)
			d.EditPR(hold.PR, func(p *issue.PullRequestRecords) {
				issue.AddRecord(&p.HoldPointers, st.Raised, hold.PR, issue.KeyMarker(issue.KindPointer, ledger.TimeKey(st.Raised)), renderHoldPointer(n, *st))
			})
		}); err != nil {
			return err
		}
	}
	// Publication stored the GitHub addresses of the statement and pointer.
	if doc, err = h.Store.Load(n); err != nil {
		return err
	}
	// The observation settles a repeat for each label it shows. An absent one
	// was either never added or removed by the maintainer, which GitHub's
	// events tell apart. A recorded PR that is no longer the one observed
	// counts as absent, and adding a label it still carries is a no-op.
	var unlabelled []int
	if !ghIssue.HasLabel(issue.LabelActionNeeded) {
		unlabelled = append(unlabelled, n)
	}
	if hold.PR != 0 && (pr == nil || pr.Number != hold.PR || !pr.HasLabel(issue.LabelActionNeeded)) {
		unlabelled = append(unlabelled, hold.PR)
	}
	removed, err := h.labelRemoved(ctx, unlabelled, doc, hold)
	if err != nil {
		return err
	}
	// Once the maintainer has removed one label the raise adds neither, so a
	// label write that keeps failing cannot keep the hold from being released.
	if !removed {
		for _, item := range unlabelled {
			if err := h.GitHub.AddLabel(ctx, item, issue.LabelActionNeeded); err != nil {
				return err
			}
		}
	}
	// The updated outcome skips this transition on a later pass. The ledger
	// display keeps its key if publication of that transition is interrupted.
	if err := h.Store.Edit(n, func(d *issue.Document) {
		hold := d.Ledger.Last()
		hold.Outcome = ledger.OutcomeEscalated
		hold.Statement = d.Statement(hold.Statement.Raised)
		d.ShowLedger(n)
	}); err != nil {
		return err
	}
	if removed {
		// The removal came before this record, so no later change on GitHub
		// would bring the pass that releases the hold.
		h.Wake(n)
	}
	st := hold.Statement
	h.Log.Warn("action needed", "issue", n, "cause", st.Cause, "summary", st.Summary)
	return h.Publisher.Pending(ctx, n)
}

// labelRemoved checks each unlabelled item for a removal during the raise.
func (h *Holder) labelRemoved(ctx context.Context, items []int, doc issue.Document, hold *ledger.Attempt) (bool, error) {
	raised := hold.Statement.Raised
	statement := doc.StatementRecord(raised).Display
	for _, n := range items {
		timeline, err := h.GitHub.IssueTimeline(ctx, n)
		if err != nil {
			return false, err
		}
		events := make([]issues.HoldTimelineEvent, len(timeline))
		for i, event := range timeline {
			events[i] = issues.HoldTimelineEvent{ID: event.ID, Event: event.Event, Label: event.Label.Name, CreatedAt: event.CreatedAt}
		}
		removed, err := issues.HoldLabelRemoved(events, issue.LabelActionNeeded, func() (time.Time, int64, error) {
			comment := statement.ID
			if n == hold.PR {
				comment = 0
				for _, p := range doc.PullRequests[n].HoldPointers {
					if p.Value.Equal(raised) {
						comment = p.Display.ID
						break
					}
				}
			}
			return statement.CreatedAt, comment, nil
		})
		if err != nil {
			return false, fmt.Errorf("check hold label removal on #%d: %w", n, err)
		}
		if removed {
			return true, nil
		}
	}
	return false, nil
}

// Record completes the ledger for a labelled issue or open PR and records
// each open PR seen carrying the label so it can keep the hold after closing.
func (h *Holder) Record(ctx context.Context, o issue.Snapshot) error {
	n := o.Issue.Number
	var pr int
	if issue.Held(github.Issue{}, o.PR) {
		pr = o.PR.Number
	}
	doc, err := h.Store.Load(n)
	if err != nil {
		return err
	}
	if doc.Ledger.Escalated() {
		if pr == 0 {
			return nil
		}
		_, err := h.Store.Update(n, func(d *issue.Document) bool {
			if !d.Ledger.Escalated() {
				return false
			}
			hold := d.Ledger.Last()
			// A repeat finds the PR already covered by the stored hold.
			if !issues.ShouldCoverHoldPR(hold.CoveredHoldPRs(), pr) {
				return false
			}
			hold.AdditionalHoldPRs = append(hold.AdditionalHoldPRs, pr)
			return true
		})
		return err
	}
	var raised time.Time
	if last := doc.Ledger.Last(); last != nil {
		raised = last.Started
	}
	st := doc.Statement(raised)
	if st == nil {
		st = &ledger.Statement{Cause: ledger.CauseManual, Raised: raised}
	}
	return h.Append(ctx, n, ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeEscalated, PR: pr, Statement: st, Started: time.Now()})
}

// Release records that the label is gone from the issue, its open PR and all
// covered PRs.
// A repeat finds the ledger no longer ending with the hold.
func (h *Holder) Release(ctx context.Context, o issue.Snapshot) error {
	n := o.Issue.Number
	doc, err := h.Store.Load(n)
	if err != nil || !doc.Ledger.Escalated() {
		return err
	}
	l := doc.Ledger
	st := l.Last().Statement
	released := ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeReleased, Started: time.Now()}
	if st != nil && st.Cause == ledger.CauseUnassignedDrafts {
		released.Head = l.Last().Head
	}
	released.Reversal, err = h.Reversal(ctx, o, l)
	if err != nil {
		return err
	}
	if err := h.Append(ctx, n, released); err != nil {
		return err
	}
	h.Log.Info("released", "issue", n)
	h.Wake(n)
	return nil
}

// evidence is the last failing check report, the findings of a review that did
// not approve and the diagnosis of the stop, as far as kindling holds them.
func (h *Holder) evidence(o issue.Snapshot) string {
	var b strings.Builder
	b.WriteString(h.LastCheckReport(o))
	if o.Review != nil && o.Review.Verdict != ledger.OutcomeApprove {
		b.WriteString("\nLatest review:\n")
		issue.WriteReview(&b, o.Review)
	}
	if d, refused := o.Ledger.LastDiagnosis(); d != nil {
		fmt.Fprintf(&b, "\nDiagnosis (%s): %s\n", d.Outcome, d.Detail)
		if refused != "" {
			fmt.Fprintf(&b, "Kindling could not carry it out: %s\n", refused)
		}
	}
	return strings.TrimSpace(b.String())
}
