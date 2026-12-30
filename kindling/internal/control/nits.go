package control

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// nitsJob makes one cosmetic edit attempt on the green head the approval holds
// for. The pushed commit and its approval settle together.
type nitsJob struct {
	cfg      func() *config.Config
	base     func() string
	mechanic *author.Mechanic
	git      interface {
		Sync(ctx context.Context) error
		BranchChanges(ctx context.Context, base, head string, paths []string) ([]string, error)
		Amend(ctx context.Context, dir string) (string, error)
		Changes(ctx context.Context, from, to string, paths []string) ([]string, error)
	}
}

// drop gives up the nits, recording the attempts made at them. A stopped
// kindling writes nothing, so that the loop settles the launches.
func (j *nitsJob) drop(ctx context.Context, o issue.Snapshot, reason string, attempts ...issue.Attempt) (issue.Update, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return droppedNits{pr: o.PR.Number, source: *o.Review, reason: reason, attempts: attempts}, nil
}

func (j *nitsJob) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	from := o.PR.Head.SHA
	if slices.ContainsFunc(o.Ledger.Attempts, func(a issue.Attempt) bool {
		return a.Nit && a.From == from && a.Outcome == issue.OutcomeAbandoned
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
		return j.drop(ctx, o, "The development shell did not load: "+issue.OneLine(report, 400))
	}
	var brief strings.Builder
	fmt.Fprintf(&brief, "# Nit job\n\n/work holds the approved head %s. Make only the listed nits. Kindling keeps the existing commit message. Return an empty `follow_ups` list.\n\nYou may change only these files:\n", from)
	for _, path := range allowed {
		fmt.Fprintf(&brief, "- %q\n", path)
	}
	brief.WriteString("\n" + nitList(editable))

	var edit issue.Attempt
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
	if err != nil || edit.Outcome != issue.OutcomeDone {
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
	return issue.Delivery{Batch: []issue.Attempt{edit}, Expected: from, Carry: carry}, nil
}

func nitFileBound(patterns []string) string {
	if len(patterns) > 0 {
		return "the approved change or the implementer's configured paths"
	}
	return "the approved change"
}

func nitList(findings []issue.Finding) string {
	var b strings.Builder
	b.WriteString("## Listed nits\n\nLine numbers refer to the reviewed head.\n")
	for _, finding := range findings {
		if finding.Disposition != reviewpolicy.Nit {
			continue
		}
		fmt.Fprintf(&b, "\n### %s:%d\n\n%s\n", finding.Path, finding.Line, finding.Body)
		issue.WriteNitEdits(&b, finding.Edits)
	}
	return b.String()
}

// droppedNits settles the original review and its attempts together.
// Publication recovers by the review's existing comment key.
type droppedNits struct {
	pr       int
	source   issue.Review
	reason   string
	attempts []issue.Attempt
}

func (r droppedNits) Apply(n int, d *issue.Document) error {
	for _, a := range r.attempts {
		d.RemoveRunning(a.Started)
		if a.Nit {
			a.Head = ""
		}
		d.Ledger.Attempts = append(d.Ledger.Attempts, a)
	}
	d.DropNits(r.pr, r.source, issue.OneLine(r.reason, 1000))
	if len(r.attempts) > 0 {
		d.ShowLedger(n)
	}
	return nil
}

// restoreNitsJob rolls back only the nit commit, asking no agent. The leased
// push and its carried review recover together through issue.PendingPush if the
// result is interrupted.
type restoreNitsJob struct {
	git interface {
		Sync(ctx context.Context) error
	}
}

func (j *restoreNitsJob) Run(ctx context.Context, _ jobs.Context, o issue.Snapshot) (issue.Update, error) {
	head := o.PR.Head.SHA
	nit := o.Ledger.NitDelivery(head)
	// The push is made from the mirror, which must hold the approved head.
	if err := j.git.Sync(ctx); err != nil {
		return nil, err
	}
	var jobs []string
	for _, job := range o.CIFailed {
		jobs = append(jobs, job.Name)
	}
	reason := "Required CI failed on the nit edit."
	if len(jobs) > 0 {
		reason = "Required CI failed on the nit edit in " + strings.Join(jobs, ", ") + "."
	}
	return restoredNits{
		pr: o.PR.Number, planStarted: nit.PlanStarted, reason: reason,
		rec: issue.Attempt{Role: issue.RoleKindling, From: head, Head: nit.From, Outcome: issue.OutcomeRestored, Started: time.Now()},
	}, nil
}

// restoredNits stages the approved head for the push that replaces the nit
// edit, carrying the review that approved it.
type restoredNits struct {
	pr          int
	planStarted time.Time
	reason      string
	rec         issue.Attempt
}

func (r restoredNits) Apply(n int, d *issue.Document) error {
	head := r.rec.From
	records := d.PullRequests[r.pr]
	for _, record := range slices.Backward(records.Reviews) {
		source := record.Value
		if source.Head != head || !source.PlanStarted.Equal(r.planStarted) || source.Nits.Status != issue.NitMade {
			continue
		}
		start := source
		start.Head = r.rec.Head
		if original := records.FindReview(start); original != nil {
			source.Family, source.Author = original.Value.Family, original.Value.Author
		}
		source.Nits = issue.ReviewNits{Status: issue.NitDropped, Reason: r.reason}
		carry := &issue.PushReview{PR: r.pr, Source: source, Note: "Kindling restored the approved head after its nit edit failed CI."}
		return issue.Delivery{Batch: []issue.Attempt{r.rec}, Expected: head, Carry: carry}.Apply(n, d)
	}
	return fmt.Errorf("no carried nit review recorded for %s", issue.ShortSHA(head))
}
