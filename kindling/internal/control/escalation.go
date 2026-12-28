package control

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// handOver records the hold and its statement before writing to GitHub.
// The ledger and statement key identify a hold already recorded.
// An update can succeed after observation, ending the reason for a new
// failed-update installation hold.
func (s *Kindling) handOver(ctx context.Context, o observed, st Statement) error {
	n := o.issue.Number
	var updateRecovered bool
	if err := s.store.edit(n, func(d *issueDocument) {
		if d.Ledger.escalated() || d.Ledger.raised() {
			return
		}
		if st.Category == categoryInstallation && errors.Is(o.recoveryProblem, errRecoveryUpdateFailed) && s.updateFailureRunEnded() {
			updateRecovered = true
			return
		}
		var raisedBy Attempt
		if last := d.Ledger.last(); last != nil {
			raisedBy = *last
		}
		st.Raised = raisedBy.Started
		hold := Attempt{Role: roleKindling, Outcome: outcomeRaised, Started: time.Now()}
		if o.pr != nil && o.pr.State == "open" && !o.pr.Merged {
			hold.PR = o.pr.Number
		}
		if saved := d.statement(st.Raised); saved != nil {
			// A statement from an interrupted handoff already owns this key.
			st = *saved
		} else {
			addRecord(&d.Statements, st, n, keyMarker(kindStatement, timeKey(st.Raised)),
				renderStatement(st, raisedBy, o.pr, hold.PR, s.evidence(o)))
		}
		hold.Statement = &st
		if o.pr != nil && o.pr.Merged {
			hold.Head = o.pr.Head.SHA
		}
		d.Ledger.Attempts = append(d.Ledger.Attempts, hold)
	}); err != nil {
		return err
	}
	if updateRecovered {
		s.log.Info("skipping installation hold after a successful kindling update", "issue", n)
		s.queue.add(n)
		return nil
	}
	return s.finishHold(ctx, o.issue, o.pr)
}

// finishHold resumes the writes for the recorded hold.
func (s *Kindling) finishHold(ctx context.Context, issue github.Issue, pr *github.PR) error {
	n := issue.Number
	doc, err := s.store.load(n)
	if err != nil || !doc.Ledger.raised() {
		return err
	}
	hold := doc.Ledger.last()
	// Publication recovers the statement's URL by its marker after a lost POST.
	if err := s.publishPending(ctx, n); err != nil {
		return err
	}
	if hold.PR != 0 {
		// The raise's marker deduplicates the pointer in the store and on GitHub.
		if err := s.recordDisplay(ctx, n, func(d *issueDocument) {
			st := d.statement(hold.Statement.Raised)
			d.editPR(hold.PR, func(p *pullRequestRecords) {
				addRecord(&p.HoldPointers, st.Raised, hold.PR, keyMarker(kindPointer, timeKey(st.Raised)), renderHoldPointer(n, *st))
			})
		}); err != nil {
			return err
		}
	}
	// A fresh issue read shows whether the label was already added.
	if !issue.HasLabel(labelActionNeeded) {
		if err := s.gh.AddLabel(ctx, n, labelActionNeeded); err != nil {
			return err
		}
	}
	// The observed PR label settles a repeat for that PR. If the recorded PR
	// is no longer the one observed, adding the same label again is a no-op.
	if hold.PR != 0 && (pr == nil || pr.Number != hold.PR || !pr.HasLabel(labelActionNeeded)) {
		if err := s.gh.AddLabel(ctx, hold.PR, labelActionNeeded); err != nil {
			return err
		}
	}
	// The updated outcome skips this transition on a later pass. The ledger
	// display keeps its key if publication of that transition is interrupted.
	if err := s.store.edit(n, func(d *issueDocument) {
		hold := d.Ledger.last()
		hold.Outcome = outcomeEscalated
		hold.Statement = d.statement(hold.Statement.Raised)
		d.showLedger(n)
	}); err != nil {
		return err
	}
	st := hold.Statement
	s.log.Warn("action needed", "issue", n, "cause", st.Cause, "summary", st.Summary)
	return s.publishPending(ctx, n)
}

// recordHold completes the ledger for a labelled issue or open PR: with the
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

// release records that neither the issue nor its open PR carries the label.
// A repeat finds the ledger no longer ending with the hold.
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
	released.Reversal, err = s.requirementReversal(ctx, o, l)
	if err != nil {
		return err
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

// evidence is the last failing check report, the findings of a review that did
// not approve and the diagnosis of the stop, as far as kindling holds them.
func (s *Kindling) evidence(o observed) string {
	var b strings.Builder
	b.WriteString(s.lastCheckReport(o))
	if o.review != nil && o.review.Verdict != outcomeApprove {
		b.WriteString("\nLatest review:\n")
		writeReview(&b, o.review)
	}
	if d, refused := o.ledger.lastDiagnosis(); d != nil {
		fmt.Fprintf(&b, "\nDiagnosis (%s): %s\n", d.Outcome, d.Detail)
		if refused != "" {
			fmt.Fprintf(&b, "Kindling could not carry it out: %s\n", refused)
		}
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
