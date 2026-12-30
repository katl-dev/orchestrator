// Package nits makes the cosmetic edits an approving review asked for, and
// restores the approved head when required CI fails on them. When either runs
// and how its delivery is pushed are not its decisions.
//
// It imports no other job, nothing of the loop and never control: only
// control/jobs, control/author and packages that import no part of the loop.
package nits

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// Job makes one cosmetic edit attempt on the green head the approval holds
// for. The pushed commit and its approval settle together.
type Job struct {
	cfg      func() *config.Config
	base     func() string
	mechanic *author.Mechanic
	git      tree
}

// tree is the Git that the nit edit reads and writes.
type tree interface {
	Sync(ctx context.Context) error
	BranchChanges(ctx context.Context, base, head string, paths []string) ([]string, error)
	Amend(ctx context.Context, dir string) (string, error)
	Changes(ctx context.Context, from, to string, paths []string) ([]string, error)
}

// New returns the nit edit. base names the ref a change is compared against.
func New(cfg func() *config.Config, base func() string, mechanic *author.Mechanic, git tree) *Job {
	return &Job{cfg: cfg, base: base, mechanic: mechanic, git: git}
}

// drop gives up the nits, recording the attempts made at them. A stopped
// kindling writes nothing, so that the loop settles the launches.
func (j *Job) drop(ctx context.Context, o issue.Snapshot, reason string, attempts ...ledger.Attempt) (issue.Update, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return droppedNits{pr: o.PR.Number, source: *o.Review, reason: reason, attempts: attempts}, nil
}

// Run edits the nits of o's approved head, or drops them.
func (j *Job) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	from := o.PR.Head.SHA
	if slices.ContainsFunc(o.Ledger.Attempts, func(a ledger.Attempt) bool {
		return a.Nit && a.From == from && a.Outcome == ledger.OutcomeAbandoned
	}) {
		return j.drop(ctx, o, "The nit attempt was interrupted before the edit could be checked and delivered.")
	}
	resuming := c.Resume("nits", nil)
	if !resuming {
		if err := j.git.Sync(ctx); err != nil {
			return nil, err
		}
	}
	patterns := j.cfg().Roles[config.RoleImplementer].Paths
	allowed, err := j.git.BranchChanges(ctx, j.base(), from, gitws.GlobPathspecs(patterns))
	if err != nil {
		return nil, err
	}
	var editable []issue.Finding
	var uneditable []string
	for _, f := range o.Review.Findings {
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
		return j.drop(ctx, o, fmt.Sprintf("The nit files %q are outside %s.", uneditable, bound))
	}
	work, err := c.Checkout(ctx, from, false)
	if err != nil {
		return nil, err
	}
	report, err := work.Prepare(ctx)
	if err != nil {
		return nil, err
	}
	if !resuming && report != "" {
		return j.drop(ctx, o, "The development shell did not load: "+ledger.OneLine(report, 400))
	}
	var brief strings.Builder
	fmt.Fprintf(&brief, "# Nit job\n\n/work holds the approved head %s. Make only the listed nits. Kindling keeps the existing commit message. Return an empty `follow_ups` list.\n\nYou may change only these files:\n", from)
	for _, path := range allowed {
		fmt.Fprintf(&brief, "- %q\n", path)
	}
	brief.WriteString("\n" + nitList(editable))

	var edit ledger.Attempt
	err = c.WithSlot(ctx, func(slot jobs.Slot) error {
		var err error
		edit, _, err = j.mechanic.Attempt(ctx, slot, o, work, author.Task{
			Role: config.RoleImplementer, From: from, Brief: brief.String(), Nit: true,
			Check: func() (bool, string, error) { return work.Check(ctx, nil, true) },
		})
		return err
	})
	if edit.Started.IsZero() || errors.Is(err, jobs.ErrSuspended) {
		return nil, err
	}
	if err != nil || edit.Outcome != ledger.OutcomeDone {
		return j.drop(ctx, o, fmt.Sprintf("The nit attempt ended with %s. %s", edit.Outcome, edit.Detail), edit)
	}
	edit.Head, err = j.git.Amend(ctx, work.Dir())
	if err != nil {
		return j.drop(ctx, o, err.Error(), edit)
	}
	if edit.Head == from {
		return j.drop(ctx, o, "The implementer left the approved head unchanged.", edit)
	}
	// Bound the delivered tree after amending so the check's fix commands
	// are subject to the same file limit as the implementer's edits.
	changed, err := j.git.Changes(ctx, from, edit.Head, nil)
	if err != nil {
		return j.drop(ctx, o, "Could not check the paths changed by the nit edit: "+err.Error(), edit)
	}
	var stray []string
	for _, path := range changed {
		if !slices.Contains(allowed, path) {
			stray = append(stray, fmt.Sprintf("%q", path))
		}
	}
	if len(stray) != 0 {
		return j.drop(ctx, o, "The nit edit touched files outside "+bound+": "+strings.Join(stray, ", ")+".", edit)
	}
	source := *o.Review
	source.Nits = issue.ReviewNits{Status: issue.NitMade}
	note := "The implementer made the nits, the checks passed, and no further review ran."
	if len(uneditable) > 0 {
		source.Nits.Uneditable = uneditable
		source.Nits.Reason = "These nits are in files outside " + bound + ", so the implementer could not make them."
		note = "The implementer made the nits in the files it may change, the checks passed, and no further review ran."
	}
	carry := &issue.PushReview{PR: o.PR.Number, Source: source, Note: note}
	return issue.Delivery{Batch: []ledger.Attempt{edit}, Expected: from, Carry: carry}, nil
}

// droppedNits settles the original review and its attempts together.
// Publication recovers by the review's existing comment key.
type droppedNits struct {
	pr       int
	source   issue.Review
	reason   string
	attempts []ledger.Attempt
}

func (r droppedNits) Apply(n int, d *issue.Document) error {
	for _, a := range r.attempts {
		d.RemoveRunning(a.Started)
		if a.Nit {
			a.Head = ""
		}
		d.Ledger.Attempts = append(d.Ledger.Attempts, a)
	}
	d.DropNits(r.pr, r.source, ledger.OneLine(r.reason, 1000))
	if len(r.attempts) > 0 {
		d.ShowLedger(n)
	}
	return nil
}
