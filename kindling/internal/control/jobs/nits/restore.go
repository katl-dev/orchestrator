package nits

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// RestoreJob rolls back only the nit commit, asking no agent. The leased
// push and its carried review recover together through issue.PendingPush if the
// result is interrupted.
type RestoreJob struct{ git mirror }

// mirror is the Git that the restore's push is made from.
type mirror interface {
	Sync(ctx context.Context) error
}

// NewRestore returns the restore.
func NewRestore(git mirror) *RestoreJob { return &RestoreJob{git: git} }

// Run stages the head that o's nit edit replaced.
func (j *RestoreJob) Run(ctx context.Context, _ jobs.Context, o issue.Snapshot) (issue.Update, error) {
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
		pr:          o.PR.Number,
		planStarted: nit.PlanStarted,
		reason:      reason,
		rec:         ledger.Attempt{Role: ledger.RoleKindling, From: head, Head: nit.From, Outcome: ledger.OutcomeRestored, Started: time.Now()},
	}, nil
}

// restoredNits stages the approved head for the push that replaces the nit
// edit, carrying the review that approved it.
type restoredNits struct {
	pr          int
	planStarted time.Time
	reason      string
	rec         ledger.Attempt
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
		return issue.Delivery{Batch: []ledger.Attempt{r.rec}, Expected: head, Carry: carry}.Apply(n, d)
	}
	return fmt.Errorf("no carried nit review recorded for %s", issue.ShortSHA(head))
}
