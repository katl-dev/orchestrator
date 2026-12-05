package control

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// handOver makes the issue Action needed: it posts the statement, adds the
// label and records the hold, in that order. A repeat finds the comment by its
// key, or without one by the ledger entry that raised it, and rewrites it if its
// facts have changed or another statement was tried since. The label is already
// set, and the entry is written only if the ledger does not end with one. A
// crash after the label leaves recordHold to write the entry.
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

	all, err := postedStatements(comments, s.self)
	if err != nil {
		return err
	}
	mine := lastTried(all, func(p Statement) bool {
		return p.Key == st.Key && (st.Key != "" || p.Raised.Equal(st.Raised))
	})
	var posted *Statement
	if mine != nil && mine.sameFacts(st) && mine.comment == lastTried(all, func(Statement) bool { return true }).comment {
		posted = &mine.Statement
	} else {
		st.Tried = time.Now()
		// A keyed cause comes from the issue graph, so no attempt raised it
		// and no attempt's evidence bears on it.
		by, evidence := raisedBy, ""
		if st.Key == "" {
			evidence = s.evidence(o)
		} else {
			by = Attempt{}
		}
		body, err := renderStatement(st, by, o.pr, evidence)
		if err != nil {
			return err
		}
		if mine == nil {
			err = s.gh.CreateComment(ctx, n, body)
		} else {
			err = s.gh.EditComment(ctx, mine.comment, body)
		}
		if err != nil {
			return err
		}
		if comments, err = s.gh.Comments(ctx, n); err != nil {
			return err
		}
		if all, err = postedStatements(comments, s.self); err != nil {
			return err
		}
		if p := lastTried(all, func(p Statement) bool { return p.Tried.Equal(st.Tried) }); p != nil {
			posted = &p.Statement
		} else {
			posted = &st // not listed yet: recorded without its URL
		}
	}

	// Whatever happens next, the release of this hold has to be looked for.
	s.noteHold(n, true)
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
	all, err := postedStatements(comments, s.self)
	if err != nil {
		return err
	}
	st := &Statement{Cause: causeManual, Raised: raised}
	if p := lastTried(all, func(p Statement) bool { return p.Raised.Equal(raised) }); p != nil {
		st = &p.Statement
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
