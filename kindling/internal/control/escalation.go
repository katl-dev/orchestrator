package control

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// handOver records the hold and its statement before writing to GitHub.
// The ledger and statement key identify a hold already recorded.
// An update can succeed after observation, ending the reason for a new
// failed-update installation hold.
func (s *Kindling) handOver(ctx context.Context, o observed, st issue.Statement) error {
	n := o.issue.Number
	var updateRecovered bool
	if err := s.store.edit(n, func(d *issue.Document) {
		if d.Ledger.Escalated() || d.Ledger.Raised() {
			return
		}
		if st.Category == issue.CategoryInstallation && errors.Is(o.recoveryProblem, errRecoveryUpdateFailed) && s.updateFailureRunEnded() {
			updateRecovered = true
			return
		}
		var raisedBy issue.Attempt
		if last := d.Ledger.Last(); last != nil {
			raisedBy = *last
		}
		st.Raised = raisedBy.Started
		hold := issue.Attempt{Role: issue.RoleKindling, Outcome: issue.OutcomeRaised, Started: time.Now()}
		if o.pr != nil && o.pr.State == "open" && !o.pr.Merged {
			hold.PR = o.pr.Number
		}
		if saved := d.Statement(st.Raised); saved != nil {
			// A statement from an interrupted handoff already owns this key.
			st = *saved
		} else {
			issue.AddRecord(&d.Statements, st, n, issue.KeyMarker(issue.KindStatement, issue.TimeKey(st.Raised)),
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
		s.sched.Add(n)
		return nil
	}
	return s.finishHold(ctx, o.issue, o.pr)
}

// finishHold resumes the writes for the recorded hold.
func (s *Kindling) finishHold(ctx context.Context, ghIssue github.Issue, pr *github.PR) error {
	n := ghIssue.Number
	doc, err := s.store.load(n)
	if err != nil || !doc.Ledger.Raised() {
		return err
	}
	// Publication recovers the statement's URL by its marker after a lost POST.
	if err := s.publishPending(ctx, n); err != nil {
		return err
	}
	hold := doc.Ledger.Last()
	if hold.PR != 0 {
		// The raise's marker deduplicates the pointer in the store and on GitHub.
		if err := s.recordDisplay(ctx, n, func(d *issue.Document) {
			st := d.Statement(hold.Statement.Raised)
			d.EditPR(hold.PR, func(p *issue.PullRequestRecords) {
				issue.AddRecord(&p.HoldPointers, st.Raised, hold.PR, issue.KeyMarker(issue.KindPointer, issue.TimeKey(st.Raised)), renderHoldPointer(n, *st))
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
	if !ghIssue.HasLabel(labelActionNeeded) {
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
	if err := s.store.edit(n, func(d *issue.Document) {
		hold := d.Ledger.Last()
		hold.Outcome = issue.OutcomeEscalated
		hold.Statement = d.Statement(hold.Statement.Raised)
		d.ShowLedger(n)
	}); err != nil {
		return err
	}
	if removed {
		// The removal came before this record, so no later change on GitHub
		// would bring the pass that releases the hold.
		s.sched.Add(n)
	}
	st := hold.Statement
	s.log.Warn("action needed", "issue", n, "cause", st.Cause, "summary", st.Summary)
	return s.publishPending(ctx, n)
}

// holdLabelRemoved checks each unlabelled item for a removal during the raise.
func (s *Kindling) holdLabelRemoved(ctx context.Context, items []int, doc issue.Document, hold *issue.Attempt) (bool, error) {
	raised := hold.Statement.Raised
	statement := doc.StatementRecord(raised).Display
	for _, n := range items {
		timeline, err := s.gh.IssueTimeline(ctx, n)
		if err != nil {
			return false, err
		}
		events := make([]issues.HoldTimelineEvent, len(timeline))
		for i, event := range timeline {
			events[i] = issues.HoldTimelineEvent{ID: event.ID, Event: event.Event, Label: event.Label.Name, CreatedAt: event.CreatedAt}
		}
		removed, err := issues.HoldLabelRemoved(events, labelActionNeeded, func() (time.Time, int64, error) {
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

// recordHold completes the ledger for a labelled issue or open PR and records
// each open PR seen carrying the label so it can keep the hold after closing.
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
	if doc.Ledger.Escalated() {
		if pr == 0 {
			return nil
		}
		_, err := s.store.update(n, func(d *issue.Document) bool {
			if !d.Ledger.Escalated() {
				return false
			}
			hold := d.Ledger.Last()
			// A repeat finds the PR already covered by the stored hold.
			if !issues.ShouldCoverHoldPR(hold.CoveredPRs(), pr) {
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
		st = &issue.Statement{Cause: issue.CauseManual, Raised: raised}
	}
	return s.appendAttempt(ctx, nil, n, issue.Attempt{Role: issue.RoleKindling, Outcome: issue.OutcomeEscalated, PR: pr, Statement: st, Started: time.Now()})
}

// recordedPRHeld checks whether any covered PR still carries the label, even
// if it is closed or merged. Skip the reads when the issue or open PR already
// holds the issue.
func (s *Kindling) recordedPRHeld(ctx context.Context, v github.Observation, l issue.Ledger) (bool, error) {
	if !l.Escalated() || held(v.Issue, v.PR) {
		return false, nil
	}
	return issues.CoveredHoldPRHeld(l.Last().CoveredPRs(), func(n int) (bool, error) {
		pr := v.PR
		if pr == nil || pr.Number != n {
			var err error
			pr, err = s.gh.PR(ctx, n)
			if err != nil {
				return false, err
			}
		}
		return pr.HasLabel(labelActionNeeded), nil
	}, github.IsNotFound)
}

// release records that the label is gone from the issue, its open PR and all
// covered PRs.
// A repeat finds the ledger no longer ending with the hold.
func (s *Kindling) release(ctx context.Context, o observed) error {
	n := o.issue.Number
	doc, err := s.store.load(n)
	if err != nil || !doc.Ledger.Escalated() {
		return err
	}
	l := doc.Ledger
	st := l.Last().Statement
	released := issue.Attempt{Role: issue.RoleKindling, Outcome: issue.OutcomeReleased, Started: time.Now()}
	if st != nil && st.Cause == issue.CauseUnassignedDrafts {
		released.Head = l.Last().Head
	}
	released.Reversal, err = s.requirementReversal(ctx, o, l)
	if err != nil {
		return err
	}
	if err := s.appendAttempt(ctx, nil, n, released); err != nil {
		return err
	}
	s.log.Info("released", "issue", n)
	s.sched.Add(n)
	return nil
}

// evidence is the last failing check report, the findings of a review that did
// not approve and the diagnosis of the stop, as far as kindling holds them.
func (s *Kindling) evidence(o observed) string {
	var b strings.Builder
	b.WriteString(s.lastCheckReport(o))
	if o.review != nil && o.review.Verdict != issue.OutcomeApprove {
		b.WriteString("\nLatest review:\n")
		writeReview(&b, o.review)
	}
	if d, refused := o.ledger.LastDiagnosis(); d != nil {
		fmt.Fprintf(&b, "\nDiagnosis (%s): %s\n", d.Outcome, d.Detail)
		if refused != "" {
			fmt.Fprintf(&b, "Kindling could not carry it out: %s\n", refused)
		}
	}
	return strings.TrimSpace(b.String())
}

func (s *Kindling) lastCheckReport(o observed) string {
	if last := o.ledger.LastAuthor(o.authorRole()); last == nil || last.Outcome == issue.OutcomeDone {
		return ""
	}
	report, _ := os.ReadFile(filepath.Join(s.ws.IssueDir(o.issue.Number), lastCheckName))
	return strings.TrimSpace(string(report))
}
