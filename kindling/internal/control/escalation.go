package control

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
	// Publication recovers the statement's URL by its marker after a lost POST.
	if err := s.publishPending(ctx, n); err != nil {
		return err
	}
	hold := doc.Ledger.last()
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
	// Publication stored the GitHub addresses of the statement and pointer.
	if doc, err = s.store.load(n); err != nil {
		return err
	}
	// The observation settles a repeat for each label it shows. An absent one
	// was either never added or removed by the maintainer, which GitHub's
	// events tell apart. A recorded PR that is no longer the one observed
	// counts as absent, and adding a label it still carries is a no-op.
	var unlabelled []int
	if !issue.HasLabel(labelActionNeeded) {
		unlabelled = append(unlabelled, n)
	}
	if hold.PR != 0 && (pr == nil || pr.Number != hold.PR || !pr.HasLabel(labelActionNeeded)) {
		unlabelled = append(unlabelled, hold.PR)
	}
	removed, err := s.holdLabelRemoved(ctx, unlabelled, doc, hold)
	if err != nil {
		return err
	}
	// Once the maintainer has removed one label the raise adds neither, so a
	// label write that keeps failing cannot keep the hold from being released.
	if !removed {
		for _, item := range unlabelled {
			if err := s.gh.AddLabel(ctx, item, labelActionNeeded); err != nil {
				return err
			}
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
	if removed {
		// The removal came before this record, so no later change on GitHub
		// would bring the pass that releases the hold.
		s.queue.add(n)
	}
	st := hold.Statement
	s.log.Warn("action needed", "issue", n, "cause", st.Cause, "summary", st.Summary)
	return s.publishPending(ctx, n)
}

// holdLabelRemoved reports whether kindling/action-needed was removed from any
// of the issues or pull requests after the hold's statement was posted. Both
// times are GitHub's, so the local clock does not matter, and an earlier hold's
// removal does not count.
//
// Deliberate duplication: holdLabelRemoved in controlplane/decisions/hold.go
// checks the same removal rule. Join the rule when both controllers can share
// the observation in #1780.
func (s *Kindling) holdLabelRemoved(ctx context.Context, items []int, doc issueDocument, hold *Attempt) (bool, error) {
	raised := hold.Statement.Raised
	statement := doc.statementRecord(raised).Display
	for _, n := range items {
		events, err := s.gh.IssueEvents(ctx, n)
		if err != nil {
			return false, err
		}
		var event github.IssueEvent
		for _, e := range slices.Backward(events) {
			if e.Label.Name == labelActionNeeded && (e.Event == "labeled" || e.Event == "unlabeled") {
				event = e
				break
			}
		}
		if event.Event != "unlabeled" {
			continue
		}
		switch event.CreatedAt.Compare(statement.CreatedAt) {
		case 1:
			return true, nil
		case 0:
			// Comment IDs and label event IDs are distinct sequences. The
			// item's timeline orders both even if their timestamps tie.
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
			after, err := s.removalAfterComment(ctx, n, event.ID, comment)
			if err != nil || after {
				return after, err
			}
		}
	}
	return false, nil
}

func (s *Kindling) removalAfterComment(ctx context.Context, n int, removal, comment int64) (bool, error) {
	timeline, err := s.gh.IssueTimeline(ctx, n)
	if err != nil {
		return false, err
	}
	removed := slices.IndexFunc(timeline, func(e github.IssueEvent) bool { return e.Event == "unlabeled" && e.ID == removal })
	posted := slices.IndexFunc(timeline, func(e github.IssueEvent) bool { return e.Event == "commented" && e.ID == comment })
	if removed < 0 || posted < 0 {
		return false, fmt.Errorf("timeline for #%d does not yet order hold comment %d and label removal %d", n, comment, removal)
	}
	return removed > posted, nil
}

// recordHold completes the ledger for a labelled issue or open PR: with the
// statement kindling posted for it, or as a hold applied by hand. It records
// the open PR if that carries the label, so that closing the PR does not end
// the hold. It is the one write made while the label is set, and only if the
// ledger lacks the hold or needs to record the PR now carrying it.
func (s *Kindling) recordHold(ctx context.Context, o observed) error {
	n := o.issue.Number
	var pr int
	if o.openPRHeld() {
		pr = o.pr.Number
	}
	doc, err := s.store.load(n)
	if err != nil {
		return err
	}
	if doc.Ledger.escalated() {
		if !o.needsHoldPR() {
			return nil
		}
		_, err := s.store.update(n, func(d *issueDocument) bool {
			if !d.Ledger.escalated() || d.Ledger.last().PR != o.ledger.last().PR {
				return false
			}
			d.Ledger.last().PR = pr
			return true
		})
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
	return s.appendAttempt(ctx, n, Attempt{Role: roleKindling, Outcome: outcomeEscalated, PR: pr, Statement: st, Started: time.Now()})
}

// recordedPRHeld reports whether the pull request of a recorded hold still
// carries the label, even if it is closed or merged. Only the label's removal
// ends the hold. Skip the read when a live label already holds the issue,
// unless a labelled replacement may need to take over the record.
//
// Deliberate duplication: labelHolds in controlplane/decisions/hold.go checks
// the same coverage rule. Join the rule when both controllers can share the
// observation in #1780.
func (s *Kindling) recordedPRHeld(ctx context.Context, v github.Observation, l Ledger) (bool, error) {
	if !l.escalated() || l.last().PR == 0 {
		return false, nil
	}
	pr, recorded := v.PR, l.last().PR
	replacementHeld := pr != nil && pr.Number != recorded && held(github.Issue{}, pr)
	if held(v.Issue, pr) && !replacementHeld {
		return false, nil
	}
	if pr == nil || pr.Number != recorded {
		var err error
		pr, err = s.gh.PR(ctx, recorded)
		if github.IsNotFound(err) {
			// Nothing is left to remove the label from.
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("observe held pull request #%d: %w", recorded, err)
		}
	}
	return pr.HasLabel(labelActionNeeded), nil
}

// release records that neither the issue, its open PR nor the hold's recorded
// PR carries the label.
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

func (d issueDocument) statementRecord(raised time.Time) *displayRecord[Statement] {
	for i := range d.Statements {
		if d.Statements[i].Value.Raised.Equal(raised) {
			return &d.Statements[i]
		}
	}
	return nil
}

func (d issueDocument) statement(raised time.Time) *Statement {
	r := d.statementRecord(raised)
	if r == nil {
		return nil
	}
	st := r.Value
	st.URL = r.Display.URL
	return &st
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
