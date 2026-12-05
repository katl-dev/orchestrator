package control

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// handOver makes the issue Action needed: it posts the statement, adds the
// label and records the hold, in that order. A repeat finds the comment by the
// ledger entry that raised it, the label is already set, and the entry is
// written only if the ledger does not end with one. A crash after the label
// leaves recordHold to write the entry.
func (s *Kindling) handOver(ctx context.Context, o observed, st Statement) error {
	n := o.issue.Number
	comments, err := s.gh.Comments(ctx, n)
	if err != nil {
		return err
	}
	l, err := readLedger(comments, s.self)
	if err != nil || l.escalated() {
		return err
	}
	var raisedBy Attempt
	if last := l.last(); last != nil {
		raisedBy = *last
	}
	st.Raised = raisedBy.Started

	posted, _, err := findStatement(comments, s.self, st.Raised)
	if err != nil {
		return err
	}
	if posted == nil {
		body, err := renderStatement(st, raisedBy, o.pr, s.evidence(o))
		if err != nil {
			return err
		}
		if err := s.gh.CreateComment(ctx, n, body); err != nil {
			return err
		}
		if comments, err = s.gh.Comments(ctx, n); err != nil {
			return err
		}
		if posted, _, err = findStatement(comments, s.self, st.Raised); err != nil {
			return err
		}
		if posted == nil {
			posted = &st // not listed yet: recorded without its URL
		}
	}

	s.log.Warn("action needed", "issue", n, "cause", posted.Cause, "summary", posted.Summary)
	if err := s.gh.AddLabel(ctx, n, labelActionNeeded); err != nil {
		return err
	}
	// Only the upgrade rule leads here with the retired label, which the new
	// one now replaces.
	if o.issue.HasLabel(labelStuck) {
		if err := s.gh.RemoveLabel(ctx, n, labelStuck); err != nil {
			return err
		}
	}
	return s.appendAttempt(ctx, n, Attempt{Role: "kindling", Outcome: outcomeEscalated, Statement: posted, Started: time.Now()})
}

// recordHold completes the ledger of an issue that carries the label: with the
// statement kindling posted for it, or as a hold applied by hand. It is the one
// write made while the label is set, and only if the ledger lacks it.
func (s *Kindling) recordHold(ctx context.Context, n int) error {
	comments, err := s.gh.Comments(ctx, n)
	if err != nil {
		return err
	}
	l, err := readLedger(comments, s.self)
	if err != nil || l.escalated() {
		return err
	}
	var raised time.Time
	if last := l.last(); last != nil {
		raised = last.Started
	}
	st, _, err := findStatement(comments, s.self, raised)
	if err != nil {
		return err
	}
	if st == nil {
		st = &Statement{Cause: causeManual, Raised: raised}
	}
	return s.appendAttempt(ctx, n, Attempt{Role: "kindling", Outcome: outcomeEscalated, Statement: st, Started: time.Now()})
}

// release records that the maintainer removed the label. A repeat finds the
// ledger no longer ending with the hold.
func (s *Kindling) release(ctx context.Context, o observed) error {
	n := o.issue.Number
	comments, err := s.gh.Comments(ctx, n)
	if err != nil {
		return err
	}
	l, err := readLedger(comments, s.self)
	if err != nil || !l.escalated() {
		return err
	}
	// A crash between adding the label and removing the retired one leaves
	// both; the hold just released stood for the retired one too.
	st := l.last().Statement
	before := Ledger{Attempts: l.Attempts[:len(l.Attempts)-1]}
	if o.issue.HasLabel(labelStuck) && (st != nil && st.Cause == causeUpgrade || before.derivedHold()) {
		if err := s.gh.RemoveLabel(ctx, n, labelStuck); err != nil {
			return err
		}
	}
	if err := s.appendAttempt(ctx, n, Attempt{Role: "kindling", Outcome: outcomeReleased, Started: time.Now()}); err != nil {
		return err
	}
	s.log.Info("released", "issue", n)
	s.queue.add(n)
	return nil
}

// evidence is the last failing check report and the findings of a review that
// did not approve, as far as kindling holds them.
func (s *Kindling) evidence(o observed) string {
	var b strings.Builder
	if li := o.ledger.lastAuthor(o.authorRole()); li != nil && li.Outcome != outcomeDone {
		if handback, err := os.ReadFile(filepath.Join(s.ws.issueDir(o.issue.Number), "handback.md")); err == nil {
			b.Write(handback)
		}
	}
	if o.review != nil && o.review.Verdict != outcomeApprove {
		b.WriteString("\nLatest review:\n")
		writeReview(&b, o.review)
	}
	return strings.TrimSpace(b.String())
}
