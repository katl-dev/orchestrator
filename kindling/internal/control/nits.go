package control

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/gitws"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// nitJob makes one cosmetic edit attempt on the green head the approval holds
// for. The pushed commit and its approval settle together.
func (s *Kindling) nitJob(ctx context.Context, j *job, o observed) error {
	n, from := o.issue.Number, o.pr.Head.SHA
	if slices.ContainsFunc(o.ledger.Attempts, func(a Attempt) bool {
		return a.Nit && a.From == from && a.Outcome == outcomeAbandoned
	}) {
		return s.dropNits(ctx, j, o, "The nit attempt was interrupted before the edit could be checked and delivered.")
	}
	sj, resuming := j.resumedWork()
	if !resuming {
		if err := s.ws.Sync(ctx); err != nil {
			return err
		}
	}
	patterns := s.config().Roles[config.RoleImplementer].Paths
	allowed, err := s.ws.BranchChanges(ctx, s.defaultRef(), from, gitws.GlobPathspecs(patterns))
	if err != nil {
		return err
	}
	var editable []Finding
	var uneditable []string
	for _, f := range o.review.Findings {
		if f.Disposition != reviewpolicy.Nit {
			continue
		}
		if slices.Contains(allowed, f.Path) {
			editable = append(editable, f)
		} else {
			uneditable = append(uneditable, f.Path)
		}
	}
	slices.Sort(uneditable)
	uneditable = slices.Compact(uneditable)
	bound := nitFileBound(patterns)
	if len(editable) == 0 {
		return s.dropNits(ctx, j, o, fmt.Sprintf("The nit files %q are outside %s.", uneditable, bound))
	}
	work := sj.Work
	if !resuming {
		work, err = s.ws.Checkout(ctx, n, from)
		if err != nil {
			return err
		}
		j.noteWork(work)
	}
	env, report, err := s.prepareJobWork(ctx, j, work)
	if err != nil {
		return err
	}
	if !resuming && report != "" {
		return s.dropNits(ctx, j, o, "The development shell did not load: "+oneLine(report, 400))
	}
	var brief strings.Builder
	fmt.Fprintf(&brief, "# Nit job\n\n/work holds the approved head %s. Make only the listed nits. Kindling keeps the existing commit message. Return an empty `follow_ups` list.\n\nYou may change only these files:\n", from)
	for _, path := range allowed {
		fmt.Fprintf(&brief, "- %q\n", path)
	}
	brief.WriteString("\n" + nitList(editable))
	edit, _, err := s.mechanical(ctx, j, o, config.RoleImplementer, from, env, work, brief.String(), true, nil, func() (bool, string, error) {
		return s.checkReloaded(ctx, j, &env, work, nil)
	})
	if errors.Is(err, errSwitching) {
		return err
	}
	if err != nil || edit.Outcome != outcomeDone {
		return s.dropNits(ctx, j, o, fmt.Sprintf("The nit attempt ended with %s. %s", edit.Outcome, edit.Detail), edit)
	}
	edit.Head, err = s.ws.Amend(ctx, work)
	if err != nil {
		return s.dropNits(ctx, j, o, err.Error(), edit)
	}
	if edit.Head == from {
		return s.dropNits(ctx, j, o, "The implementer left the approved head unchanged.", edit)
	}
	// Bound the delivered tree after amending so the check's fix commands
	// are subject to the same file limit as the implementer's edits.
	changed, err := s.ws.Changes(ctx, from, edit.Head, nil)
	if err != nil {
		return s.dropNits(ctx, j, o, "Could not check the paths changed by the nit edit: "+err.Error(), edit)
	}
	var stray []string
	for _, path := range changed {
		if !slices.Contains(allowed, path) {
			stray = append(stray, fmt.Sprintf("%q", path))
		}
	}
	if len(stray) != 0 {
		return s.dropNits(ctx, j, o, "The nit edit touched files outside "+bound+": "+strings.Join(stray, ", ")+".", edit)
	}
	source := *o.review
	source.Nits = reviewNits{Status: nitMade}
	note := "The implementer made the nits, the checks passed, and no further review ran."
	if len(uneditable) > 0 {
		source.Nits.Uneditable = uneditable
		source.Nits.Reason = "These nits are in files outside " + bound + ", so the implementer could not make them."
		note = "The implementer made the nits in the files it may change, the checks passed, and no further review ran."
	}
	carry := &pushReview{PR: o.pr.Number, Source: source, Note: note}
	return s.pushDelivery(ctx, j, work, from, []Attempt{edit}, 0, nil, carry)
}

func nitFileBound(patterns []string) string {
	if len(patterns) > 0 {
		return "the approved change or the implementer's configured paths"
	}
	return "the approved change"
}

func nitList(findings []Finding) string {
	var b strings.Builder
	b.WriteString("## Listed nits\n\nLine numbers refer to the reviewed head.\n")
	for _, finding := range findings {
		if finding.Disposition != reviewpolicy.Nit {
			continue
		}
		fmt.Fprintf(&b, "\n### %s:%d\n\n%s\n", finding.Path, finding.Line, finding.Body)
		writeNitEdits(&b, finding.Edits)
	}
	return b.String()
}

// dropNits settles the original review and its attempts before publishing.
// Publication recovers by the review's existing comment key.
func (s *Kindling) dropNits(ctx context.Context, j *job, o observed, reason string, attempts ...Attempt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	n := o.issue.Number
	return s.recordJobDisplay(ctx, j, n, func(d *issueDocument) {
		for _, a := range attempts {
			d.removeRunning(a.Started)
			if a.Nit {
				a.Head = ""
			}
			d.Ledger.Attempts = append(d.Ledger.Attempts, a)
		}
		d.dropNits(o.pr.Number, *o.review, oneLine(reason, 1000))
		if len(attempts) > 0 {
			d.showLedger(n)
		}
	})
}

// restoreNits rolls back only the nit commit. The leased push and its carried
// review recover together through pendingPush if the result is interrupted.
func (s *Kindling) restoreNits(ctx context.Context, j *job, o observed) error {
	n, head := o.issue.Number, o.pr.Head.SHA
	nit := o.ledger.nitDelivery(head)
	if err := s.ws.Sync(ctx); err != nil {
		return err
	}
	doc, err := s.store.load(n)
	if err != nil {
		return err
	}
	records := doc.PullRequests[o.pr.Number]
	for _, record := range slices.Backward(records.Reviews) {
		source := record.Value
		if source.Head != head || !source.PlanStarted.Equal(nit.PlanStarted) || source.Nits.Status != nitMade {
			continue
		}
		start := source
		start.Head = nit.From
		if original := records.findReview(start); original != nil {
			source.Family, source.Author = original.Value.Family, original.Value.Author
		}
		var jobs []string
		for _, job := range o.ciFailed {
			jobs = append(jobs, job.Name)
		}
		reason := "Required CI failed on the nit edit."
		if len(jobs) > 0 {
			reason = "Required CI failed on the nit edit in " + strings.Join(jobs, ", ") + "."
		}
		source.Nits = reviewNits{Status: nitDropped, Reason: reason}
		rec := Attempt{Role: roleKindling, From: head, Head: nit.From, Outcome: outcomeRestored, Started: time.Now()}
		carry := &pushReview{PR: o.pr.Number, Source: source, Note: "Kindling restored the approved head after its nit edit failed CI."}
		return s.pushDelivery(ctx, j, s.ws.Mirror(), head, []Attempt{rec}, 0, nil, carry)
	}
	return fmt.Errorf("no carried nit review recorded for %s", shortSHA(head))
}
