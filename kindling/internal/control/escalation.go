package control

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// handOver records the statement and its hold before either GitHub write.
func (s *Kindling) handOver(ctx context.Context, o observed, st Statement) error {
	n := o.issue.Number
	if err := s.store.edit(n, func(d *issueDocument) {
		if d.Ledger.escalated() || d.Ledger.raised() {
			return
		}
		var raisedBy Attempt
		if last := d.Ledger.last(); last != nil {
			raisedBy = *last
		}
		st.Raised = raisedBy.Started
		if saved := d.statement(st.Raised); saved != nil {
			// A statement from an interrupted handoff already owns this key.
			st = *saved
		} else {
			addRecord(&d.Statements, st, n, keyMarker(kindStatement, timeKey(st.Raised)),
				renderStatement(st, raisedBy, o.pr, s.evidence(o)))
		}
		hold := Attempt{
			Role: roleKindling, Outcome: outcomeRaised, Statement: &st, Started: time.Now(),
		}
		if o.pr != nil && o.pr.Merged {
			hold.Head = o.pr.Head.SHA
		}
		d.Ledger.Attempts = append(d.Ledger.Attempts, hold)
	}); err != nil {
		return err
	}
	return s.finishHold(ctx, o.issue)
}

// finishHold resumes from the statement's marker and the observed label.
func (s *Kindling) finishHold(ctx context.Context, issue github.Issue) error {
	n := issue.Number
	doc, err := s.store.load(n)
	if err != nil || !doc.Ledger.raised() {
		return err
	}
	if err := s.publishPending(ctx, n); err != nil {
		return err
	}
	if !issue.HasLabel(labelActionNeeded) {
		if err := s.gh.AddLabel(ctx, n, labelActionNeeded); err != nil {
			return err
		}
	}
	if err := s.store.edit(n, func(d *issueDocument) {
		hold := d.Ledger.last()
		hold.Outcome = outcomeEscalated
		hold.Statement = d.statement(hold.Statement.Raised)
		d.showLedger(n)
	}); err != nil {
		return err
	}
	st := doc.Ledger.last().Statement
	s.log.Warn("action needed", "issue", n, "cause", st.Cause, "summary", st.Summary)
	return s.publishPending(ctx, n)
}

// recordHold completes the ledger of an issue that carries the label: with the
// statement kindling posted for it, or as a hold applied by hand. It is the one
// write made while the label is set, and only if the ledger lacks it.
func (s *Kindling) recordHold(ctx context.Context, n int) error {
	doc, err := s.store.load(n)
	if err != nil || doc.Ledger.escalated() {
		return err
	}
	var raised time.Time
	if last := doc.Ledger.last(); last != nil {
		raised = last.Started
	}
	st := doc.statement(raised)
	if st == nil {
		st = &Statement{Cause: causeManual, Raised: raised}
	}
	return s.appendAttempt(ctx, n, Attempt{Role: roleKindling, Outcome: outcomeEscalated, Statement: st, Started: time.Now()})
}

// release records that the maintainer removed the label. A repeat finds the
// ledger no longer ending with the hold.
func (s *Kindling) release(ctx context.Context, o observed) error {
	n := o.issue.Number
	doc, err := s.store.load(n)
	if err != nil || !doc.Ledger.escalated() {
		return err
	}
	l := doc.Ledger
	st := l.last().Statement
	released := Attempt{Role: roleKindling, Outcome: outcomeReleased, Started: time.Now()}
	if st != nil && st.Cause == causeUnassignedDrafts {
		released.Head = l.last().Head
	}
	if err := s.appendAttempt(ctx, n, released); err != nil {
		return err
	}
	s.log.Info("released", "issue", n)
	s.queue.add(n)
	return nil
}

func (d issueDocument) statement(raised time.Time) *Statement {
	for _, r := range d.Statements {
		if r.Value.Raised.Equal(raised) {
			st := r.Value
			st.URL = r.Display.URL
			return &st
		}
	}
	return nil
}

// evidence is the last failing check report and the findings of a review that
// did not approve, as far as kindling holds them.
func (s *Kindling) evidence(o observed) string {
	var b strings.Builder
	b.WriteString(s.lastCheckReport(o))
	if o.review != nil && o.review.Verdict != outcomeApprove {
		b.WriteString("\nLatest review:\n")
		writeReview(&b, o.review)
	}
	return strings.TrimSpace(b.String())
}

func (s *Kindling) lastCheckReport(o observed) string {
	if last := o.ledger.lastAuthor(o.authorRole()); last == nil || last.Outcome == outcomeDone {
		return ""
	}
	report, _ := os.ReadFile(filepath.Join(s.ws.issueDir(o.issue.Number), lastCheckName))
	return strings.TrimSpace(string(report))
}
