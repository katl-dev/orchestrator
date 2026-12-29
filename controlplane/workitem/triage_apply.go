package workitem

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/roles"
)

type triageRefusal string

func (e triageRefusal) Error() string { return string(e) }

var (
	errTriagePaused = errors.New("triage effects paused by a hold")
	errTriageMerged = errors.New("delivery merged before triage effects")
)

// checkedTriagePart keeps each task's filing inputs together. Coverage and
// workflow validation apply to each draft before a replacement can be staged.
type checkedTriagePart struct {
	issues.ReplacementPart
	Workflow          *roles.OperatorWorkflow `json:"workflow"`
	FailsCheck        bool                    `json:"fails_check,omitempty"`
	DefectPullRequest int                     `json:"defect_pull_request,omitempty"`
}

func (part checkedTriagePart) validateWorkflow() error {
	if part.Workflow == nil {
		return nil
	}
	return part.Workflow.Validate(part.Kind)
}

type triageSave func(context.Context, string) error

func (d triageDecision) startedEffects() bool {
	if p := d.Progress.Disposal; p != nil && !p.Post.IntentAt.IsZero() {
		return true
	}
	return slices.ContainsFunc(d.Progress.Transfers, func(t triageTransfer) bool { return t.AddIntent || t.SuccessorVerified })
}

func (d triageDecision) sharedEffectsObserved() bool {
	p := d.Progress.Disposal
	return (p == nil || p.CommentVerified && p.Closed && p.BranchAbsent) &&
		!slices.ContainsFunc(d.Progress.Transfers, func(t triageTransfer) bool { return !t.done() })
}

// completeTriage is called after the action's own effect is confirmed. A
// replacement's account, filings and source closure are separate from these
// shared checkpoints and remain the application caller's responsibility.
func (d *triageDecision) completeTriage(ctx context.Context, confirm func(context.Context) (bool, error), save triageSave) error {
	if d.Progress.Completed {
		return nil
	}
	if d.Input == nil || d.Progress.Superseded || d.Progress.Refusal != "" || !d.sharedEffectsObserved() {
		return errors.New("triage decision has unverified effects")
	}
	observed, err := confirm(ctx)
	if err != nil {
		return err
	}
	if !observed {
		return errors.New("triage action has not been observed")
	}
	d.Progress.Completed = true
	if err := save(ctx, "complete"); err != nil {
		d.Progress.Completed = false
		return err
	}
	return nil
}

func (r reconciler) stepTriage(ctx context.Context, row *controlplane.Resource, item itemRecord, d *triageDecision, f Facts, readyLabel string) (time.Duration, error) {
	save := func(ctx context.Context, step string) error {
		return r.checkpointTriage(ctx, row, item, d, step)
	}
	// Holds are maintained even if the pull request used for this grant closed.
	// After release the checks run again against the same decision and intents.
	if d.Progress.Refusal != "" {
		cause := fmt.Sprintf("triage-%d-%d", d.Generation, d.Progress.HoldRound)
		if f.Hold && !slices.Contains(f.activeStopHolds, cause) {
			return interval, nil
		}
		state, next, err := r.decisions.Hold(ctx, decisions.HoldRequest{
			Number: item.Issue, Category: decisions.HoldStop, Cause: cause,
			Heading: "A recorded triage decision needs attention",
			What:    fmt.Sprintf("Application of triage generation %d is paused.", d.Generation),
			Why:     d.Progress.Refusal, Steps: "Resolve the stated conflict on GitHub, then release the hold to recheck the recorded decision.",
		})
		if err != nil || state != decisions.Released {
			return next, err
		}
		d.Progress.Refusal = ""
		r.issues.InvalidateIssue(item.Issue)
		return time.Millisecond, save(ctx, "")
	}
	if f.Hold || f.Unanswered || f.Queued || slices.ContainsFunc(f.Attempts, busy) {
		return interval, nil
	}
	// The action-specific callers own when shared effects are requested. A
	// newly merged delivery can supersede even a decision they have yet to stage.
	rewrite := item.issueRewrite(d.Generation)
	if rewrite == nil && d.Progress.Disposal == nil && len(d.Progress.Transfers) == 0 && (f.PR == nil || !f.PR.Merged) {
		return interval, nil
	}
	check := func(ctx context.Context) (github.PR, string, error) {
		pr, branch, err := r.checkTriagePR(ctx, item, *d)
		if err != nil {
			return github.PR{}, "", err
		}
		if err := r.checkTriageScope(ctx, item, *d, readyLabel); err != nil {
			return github.PR{}, "", err
		}
		return pr, branch, nil
	}
	var after time.Duration
	var err error
	if rewrite != nil && rewrite.Result == nil {
		// Only resume an intent staged by the action caller. The pending
		// decision alone does not start the rewrite or any other effect.
		if _, _, err = r.checkTriagePR(ctx, item, *d); err == nil {
			var verified bool
			verified, err = r.rewriteTriageBody(ctx, row, item, d, readyLabel)
			if verified {
				after = time.Millisecond
			}
		}
	} else {
		_, _, err = check(ctx)
		if err == nil {
			err = r.preflightTriageEffects(ctx, *d)
		}
		if err == nil && d.Progress.Disposal != nil {
			after, err = r.disposeTriagePR(ctx, item.Issue, d, check, save)
		}
		if err == nil && after == 0 {
			for i := range d.Progress.Transfers {
				err = r.transferTriageWait(ctx, &d.Progress.Transfers[i], check, save)
				if err != nil {
					break
				}
			}
		}
	}
	var refusal triageRefusal
	switch {
	case errors.Is(err, errTriageMerged):
		d.Progress.Superseded = true
		return time.Millisecond, save(ctx, "superseded")
	case errors.Is(err, errTriagePaused):
		return interval, nil
	case errors.As(err, &refusal):
		d.Progress.Refusal = refusal.Error()
		d.Progress.HoldRound++
		return time.Millisecond, save(ctx, "")
	default:
		return controlplane.Sooner(after, interval), err
	}
}

func (r reconciler) checkTriageScope(ctx context.Context, item itemRecord, d triageDecision, readyLabel string) error {
	if d.Input == nil || d.Input.SourceRevision == "" || d.Input.Stop == "" || d.Input.Plan != latestPlan(item.Plans).Generation {
		return triageRefusal("The plan shown to triage is no longer in force.")
	}
	snapshot, err := r.issues.RefreshIssue(ctx, item.Issue)
	if errors.Is(err, github.ErrNotFound) || err == nil && snapshot.State != "OPEN" {
		return triageRefusal("The source issue is no longer open.")
	}
	if err != nil {
		return err
	}
	if err := r.checkTriageEndpointHolds(ctx, snapshot, 0); err != nil {
		return err
	}
	material, err := r.material.IssueMaterial(ctx, item.Issue, readyLabel)
	if err != nil {
		return err
	}
	matches := triageSourceRevision(material) == d.Input.SourceRevision
	if rewrite := item.issueRewrite(d.Generation); rewrite != nil && rewrite.Result != nil {
		matches = material.RewriteRevision == rewrite.OutputRevision().Key()
	}
	if !material.Admitted || !matches {
		return triageRefusal("The admitted source scope changed after triage.")
	}
	return nil
}

func (r reconciler) checkTriageEndpointHolds(ctx context.Context, issue github.Issue, other int) error {
	for label := range issue.Labels {
		if isActionNeeded(label) {
			return errTriagePaused
		}
	}
	holds, err := decisions.ListHolds(ctx, r.store)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(holds, func(h decisions.HoldView) bool {
		return h.Active() && (h.Number == issue.Number || h.Number == other)
	}) {
		return errTriagePaused
	}
	return nil
}
