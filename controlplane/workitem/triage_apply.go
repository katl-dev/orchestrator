package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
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
	return slices.ContainsFunc(d.Progress.Releases, func(r triageRelease) bool { return r.Intent }) ||
		slices.ContainsFunc(d.Progress.Transfers, func(t triageTransfer) bool { return t.AddIntent || t.SuccessorVerified })
}

func (d triageDecision) releasesObserved() bool {
	return !slices.ContainsFunc(d.Progress.Releases, func(r triageRelease) bool { return !r.Verified })
}

func (d triageDecision) sharedEffectsObserved() bool {
	p := d.Progress.Disposal
	return (p == nil || p.CommentVerified && p.Closed && p.BranchAbsent) &&
		d.releasesObserved() &&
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

type triageChoice struct {
	Action            string    `json:"action"`
	Reason            string    `json:"reason"`
	Guidance          string    `json:"guidance"`
	Statement         typedNeed `json:"statement"`
	BlockedBy         []int     `json:"blocked_by"`
	ReleaseDependants []int     `json:"release_dependants"`
}

func filesTriagePrerequisite(action string) bool {
	return action == "task" || action == "design"
}

func (c triageChoice) linksPrerequisites() bool {
	return c.Action == "existing" || filesTriagePrerequisite(c.Action)
}

func (d triageDecision) choice() (triageChoice, error) {
	var choice triageChoice
	err := json.Unmarshal(d.Result, &choice)
	return choice, err
}

func (d triageDecision) holdCause() string {
	return fmt.Sprintf("triage-%d", d.Generation)
}

func (d triageDecision) newMerge(pr *PRFact) bool {
	return pr != nil && pr.Merged && !slices.Contains(d.Input.PriorMergedPRs, pr.Number)
}

func (r reconciler) stepTriage(ctx context.Context, row *controlplane.Resource, item itemRecord, d *triageDecision, f Facts, cfg target.Config) (time.Duration, error) {
	key := controlplane.IssueKey(item.Issue)
	var keepDemand bool
	defer func() {
		if !keepDemand {
			r.leases.Withdraw(key.ID)
		}
	}()
	save := func(ctx context.Context, step string) error {
		return r.checkpointTriage(ctx, row, item, d, step)
	}
	choice, decodeErr := d.choice()
	check := func() (string, error) {
		if decodeErr != nil {
			return "", triageRefusal("The recorded triage result could not be read.")
		}
		return r.checkTriageDecision(ctx, key, *d, f, choice)
	}
	direct := choice.Action == "retry" || choice.Action == "maintainer"
	links := choice.linksPrerequisites()
	files := filesTriagePrerequisite(choice.Action)
	checkTarget := func(ctx context.Context) (github.PR, string, error) {
		pr, branch, err := r.checkTriagePR(ctx, item, *d)
		if err != nil {
			return github.PR{}, "", err
		}
		if err := r.checkTriageScope(ctx, item, *d, cfg.Work.ReadyLabel); err != nil {
			return github.PR{}, "", err
		}
		return pr, branch, nil
	}
	file := func() (int, time.Duration, error) {
		result, next, err := r.fileTriagePrerequisite(ctx, item.Issue, *d, cfg.Priority)
		if err != nil {
			return 0, next, err
		}
		switch result.State {
		case filing.Filing, filing.Held:
			return 0, controlplane.Sooner(next, interval), nil
		case filing.Refused:
			// Intake already raised and released the filing hold. Its stored
			// refusal can be recovered even if this checkpoint was interrupted.
			d.Progress.Refusal = "Intake refused the prerequisite after the filing hold was released."
			d.Progress.Superseded = true
			return 0, time.Millisecond, save(ctx, "superseded")
		case filing.Filed:
			if len(result.Issues) == 1 && result.Issues[0] > 0 {
				return result.Issues[0], next, nil
			}
			return 0, next, triageRefusal("Filing did not provide a standing prerequisite issue.")
		default:
			return 0, next, fmt.Errorf("unexpected triage prerequisite filing state %q", result.State)
		}
	}
	prepareWaits := func() (time.Duration, error) {
		if _, _, err := checkTarget(ctx); err != nil {
			return 0, err
		}
		wait := choice
		var next time.Duration
		if files {
			number, after, err := file()
			if err != nil || number == 0 {
				return after, err
			}
			wait.BlockedBy = []int{number}
			wait.ReleaseDependants = nil
			next = after
		}
		var err error
		d.Progress.Transfers, d.Progress.Releases, err = r.planTriageWaits(ctx, item.Issue, wait)
		return next, err
	}
	// The filer owns this hold and its release. While it is active, wait for
	// the filer before checking the target again or staging the source link.
	if decodeErr == nil && files && f.sourceFilingHold && len(d.Progress.Transfers) == 0 {
		number, next, err := file()
		if err == nil && number > 0 {
			r.issues.InvalidateIssue(item.Issue)
			next = time.Millisecond
		}
		return next, err
	}
	// Holds are maintained even if the pull request used for this grant closed.
	// After release the checks run again against the same decision and intents.
	if d.Progress.Refusal != "" {
		cause := fmt.Sprintf("%s-%d", d.holdCause(), d.Progress.HoldRound)
		if !f.canStepStopHold(cause) {
			return interval, nil
		}
		steps := "Resolve the stated conflict on GitHub, then release the hold to recheck the recorded decision."
		if direct || decodeErr != nil || d.checkTriageChoice(choice.Action) != nil {
			steps = "Leave guidance on the issue. Releasing the hold resumes work without this decision."
		} else if links {
			steps = "Fix the stated conflict on GitHub, then release the hold to apply the decision. If it still cannot be applied, work resumes without it."
		}
		why := d.Progress.Refusal
		what := fmt.Sprintf("Application of triage generation %d is paused.", d.Generation)
		if decodeErr == nil && choice.Action != "" {
			what = fmt.Sprintf("Application of %s from triage generation %d is paused.", field.CodeSpan(choice.Action), d.Generation)
		}
		if d.Input != nil && d.Input.Limits != nil {
			limits := f.triageLimits()
			limits.OriginKey, limits.Origin = d.Input.Limits.OriginKey, d.Input.Limits.Origin
			why += "\n\n" + describeTriageLimits(limits)
		}
		state, next, err := r.decisions.Hold(ctx, decisions.HoldRequest{
			Number:   item.Issue,
			Category: decisions.HoldStop,
			Cause:    cause,
			Heading:  "A recorded triage decision needs attention",
			What:     what,
			Why:      why,
			Steps:    steps,
		})
		if err != nil || state != decisions.Released {
			return next, err
		}
		r.issues.InvalidateIssue(item.Issue)
		_, err = check()
		var step string
		if err == nil && links {
			if len(d.Progress.Transfers) == 0 {
				next, err = prepareWaits()
				if err == nil {
					if len(d.Progress.Transfers) == 0 {
						return next, nil
					}
					step = "waits-staged"
				}
			} else {
				err = r.recheckTriageWaits(ctx, *d, files, checkTarget)
			}
		}
		var refusal triageRefusal
		switch {
		case errors.As(err, &refusal), links && errors.Is(err, errTriageMerged):
			d.Progress.Superseded = true
			return time.Millisecond, save(ctx, "superseded")
		case links && errors.Is(err, errTriagePaused):
			return controlplane.Sooner(next, interval), nil
		case err != nil:
			return 0, err
		}
		d.Progress.Refusal = ""
		if disposal := d.Progress.Disposal; disposal != nil {
			disposal.Post.Release()
		}
		return time.Millisecond, save(ctx, step)
	}
	if observed := d.effectObserved(f, choice.Action); observed {
		return time.Millisecond, d.completeTriage(ctx, func(context.Context) (bool, error) {
			return observed, nil
		}, save)
	}
	if f.Hold || f.Unanswered || f.Queued || slices.ContainsFunc(f.Attempts, busy) {
		return interval, nil
	}
	// The action-specific callers own when shared effects are requested. A
	// newly merged delivery can supersede even a decision they have yet to stage.
	rewrite := item.issueRewrite(d.Generation)
	shared := rewrite != nil || d.Progress.Disposal != nil || len(d.Progress.Releases) != 0 || len(d.Progress.Transfers) != 0
	if !direct && !links && !shared && (f.PR == nil || !f.PR.Merged) && decodeErr == nil && d.checkTriageChoice(choice.Action) == nil {
		return interval, nil
	}

	var after time.Duration
	var err error
	if direct && d.newMerge(f.PR) {
		err = d.triageMerge(item)
	} else {
		var role string
		role, err = check()
		if err == nil {
			switch {
			case links && len(d.Progress.Transfers) == 0:
				after, err = prepareWaits()
				if err == nil && len(d.Progress.Transfers) != 0 {
					return time.Millisecond, save(ctx, "waits-staged")
				}
			case !direct || shared:
				after, err = r.stepTriageEffects(ctx, row, item, d, rewrite, cfg.Work.ReadyLabel, files, checkTarget, save)
				if err == nil && after == 0 && links && d.sharedEffectsObserved() {
					observed, observeErr := r.triageWaitObserved(ctx, item.Issue, d.Progress.Transfers)
					err = observeErr
					if err == nil && observed {
						return time.Millisecond, d.completeTriage(ctx, func(context.Context) (bool, error) {
							return observed, nil
						}, save)
					}
				}
			case choice.Action == "maintainer":
				choice.Statement.Kind = "maintainer"
				req := (workStop{need: choice.Statement}).holdRequest(item.Issue)
				req.Cause = d.holdCause()
				// The generation's hold key identifies the same publication on every pass.
				_, after, err = r.decisions.Hold(ctx, req)
			case choice.Action == "retry":
				keepDemand, err = r.retryTriage(ctx, key, item, *d, cfg, role)
			}
		}
	}
	var refusal triageRefusal
	switch {
	case errors.Is(err, errTriageMerged):
		d.Progress.Superseded = true
		return time.Millisecond, save(ctx, "superseded")
	case errors.Is(err, errTriagePaused):
		return controlplane.Sooner(after, interval), nil
	case errors.As(err, &refusal):
		d.Progress.Refusal = refusal.Error()
		d.Progress.HoldRound++
		return time.Millisecond, save(ctx, "")
	default:
		return controlplane.Sooner(after, interval), err
	}
}

func (r reconciler) stepTriageEffects(ctx context.Context, row *controlplane.Resource, item itemRecord, d *triageDecision, rewrite *admission.IssueRewrite, readyLabel string, requireOpen bool, check checkTriageTarget, save triageSave) (time.Duration, error) {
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
			err = r.preflightTriageEffects(ctx, *d, requireOpen)
		}
		if err == nil {
			for i := range d.Progress.Releases {
				err = r.releaseTriageWait(ctx, &d.Progress.Releases[i], check, save)
				if err != nil {
					break
				}
			}
		}
		if err == nil {
			err = r.checkTriageCycles(ctx, d.Progress.Transfers)
		}
		if err == nil && d.Progress.Disposal != nil {
			after, err = r.disposeTriagePR(ctx, item.Issue, d, check, save)
		}
		if err == nil && after == 0 {
			for i := range d.Progress.Transfers {
				err = r.transferTriageWait(ctx, &d.Progress.Transfers[i], requireOpen, check, save)
				if err != nil {
					break
				}
			}
		}
	}
	return after, err
}

func (r reconciler) recheckTriageWaits(ctx context.Context, d triageDecision, requireOpen bool, check checkTriageTarget) error {
	if _, _, err := check(ctx); err != nil {
		return err
	}
	if err := r.preflightTriageEffects(ctx, d, requireOpen); err != nil {
		return err
	}
	if d.releasesObserved() {
		return r.checkTriageCycles(ctx, d.Progress.Transfers)
	}
	return nil
}

func (r reconciler) triageWaitObserved(ctx context.Context, source int, transfers []triageTransfer) (bool, error) {
	if waiting, pendingOnly := r.store.DependencyWait(source); waiting && !pendingOnly {
		return true, nil
	}
	// A blocker that closed before Scope observed the link cannot
	// appear as a wait in the graph.
	for _, transfer := range transfers {
		blocker, err := r.readTriageIssue(ctx, transfer.Successor)
		if err != nil || blocker.State != "CLOSED" {
			return false, err
		}
	}
	return true, nil
}

func (d triageDecision) effectObserved(f Facts, action string) bool {
	switch action {
	case "retry":
		return slices.ContainsFunc(f.Attempts, func(a controlplane.AttemptRecord) bool {
			return a.Generation > d.Generation && a.Kind() == controlplane.KindRole &&
				isAuthor(a.Role) && a.JourneyRequestGeneration == 0
		})
	case "maintainer":
		return slices.Contains(f.raisedStopHolds, d.holdCause())
	}
	return false
}

func (r reconciler) checkTriageDecision(ctx context.Context, key controlplane.Key, d triageDecision, f Facts, choice triageChoice) (string, error) {
	if err := d.checkTriageChoice(choice.Action); err != nil {
		return "", err
	}
	switch choice.Action {
	case "task":
		if strings.TrimSpace(choice.Guidance) == "" {
			return "", triageRefusal("A prerequisite task requires guidance for the next attempt.")
		}
	case "retry":
		if strings.TrimSpace(choice.Guidance) == "" {
			return "", triageRefusal("Retry requires guidance for the next attempt.")
		}
		role, err := r.triageRetryRole(ctx, key, d, f)
		if err != nil {
			return "", err
		}
		if role == "" {
			return "", triageRefusal("Retry could not identify the stop it must resume.")
		}
		return role, nil
	case "maintainer":
		s := choice.Statement
		if _, ok := maintainerReasons[s.Category]; !ok {
			return "", triageRefusal("A maintainer decision requires a recognised category.")
		}
		for _, text := range []string{s.Missing, s.Blocks, s.Why, s.Steps} {
			if strings.TrimSpace(text) == "" {
				return "", triageRefusal("A maintainer decision requires all four statement fields.")
			}
		}
	}
	return "", nil
}

func (r reconciler) triageRetryRole(ctx context.Context, key controlplane.Key, d triageDecision, f Facts) (string, error) {
	for _, a := range f.Attempts {
		if a.ID == d.Input.Stop && a.Generation < d.Generation && a.JourneyRequestGeneration == 0 && authorStop(a) {
			return a.Role, nil
		}
	}
	if strings.HasPrefix(d.Input.Stop, "review-") {
		reviews, err := itemReviews(ctx, r.store, key)
		if err != nil {
			return "", err
		}
		for _, rv := range reviews {
			if rv.Generation < d.Generation && (workStop{review: rv}).cause() == d.Input.Stop {
				return implementer, nil
			}
		}
	}
	return "", nil
}

// retryTriage reports whether to preserve the demand and its session wait.
func (r reconciler) retryTriage(ctx context.Context, key controlplane.Key, item itemRecord, d triageDecision, cfg target.Config, stopped string) (bool, error) {
	// Reconstruct the delivery facts past the stop without saving the copy.
	item.TriageDecisions = slices.Clone(item.TriageDecisions)
	for i := range item.TriageDecisions {
		if item.TriageDecisions[i].Generation == d.Generation {
			item.TriageDecisions[i].Progress.Completed = true
		}
	}
	f, err := r.observe(ctx, key, item, cfg, true)
	if err != nil {
		return false, err
	}
	if item.Checks != nil {
		checks := *item.Checks
		item.Checks = &checks
	}
	item.PreviousEvidence = maps.Clone(item.PreviousEvidence)
	item.observeCheckHead(f.PR, r.now())
	checks, err := r.observeChecks(ctx, key, cfg, Branch(item.Issue), item.Checks, &f)
	if err != nil {
		return false, err
	}
	phase, rule := Compute(f)
	switch phase {
	case WaitBlockers:
		if f.dependencyPendingOnly && !f.SplitBlocked {
			r.leases.PauseDemand(key.ID)
			return true, nil
		}
		return false, nil
	case Done, WaitMaintainer, WaitAnswer, AtWork, Queued:
		return false, nil
	}
	// A report can merge between the two observations. A grant after the
	// merge would supersede that report.
	if d.newMerge(f.PR) {
		return false, d.triageMerge(item)
	}
	if f.PR != nil && !f.PR.Closed && !f.PR.Merged {
		owned, err := r.openedByApp(ctx, f.PR)
		if err != nil || !owned {
			return false, err
		}
	}
	var runs []github.MergeCheckRun
	if checks != nil {
		runs = checks.runs
	}
	// Use the same issue observation for role selection, phase and brief.
	role := stopped
	if f.Spike {
		role = investigator
	} else if stopped == investigator {
		role = implementer
	}
	// The lease generation fence rejects stale demand. The next pass finds
	// the attempt in the store even if it has already ended or expired.
	_, err = r.dispatch(ctx, key, item, f, rule, role, nextGeneration(f.Attempts), cfg.Work.ReadyLabel, runs, nil)
	return err == nil, err
}

func (f Facts) triageGuidance() string {
	author := f.latestAuthor()
	var latest int64
	var guidance string
	for _, d := range f.triageDecisions {
		if d.Progress.Superseded || d.JourneyRequestGeneration != 0 || d.Generation < author.Generation || d.Generation <= latest {
			continue
		}
		choice, err := d.choice()
		if err == nil && (choice.Action == "retry" || choice.Action == "task" && d.Progress.Completed) &&
			strings.TrimSpace(choice.Guidance) != "" {
			latest = d.Generation
			guidance = fmt.Sprintf("\n## Triage guidance\n\n%s\n\n%s\n", field.Neutralise(choice.Reason), field.Neutralise(choice.Guidance))
		}
	}
	if round := f.prerequisites; round.matches(author.ID) && round.Refusal != "" && f.prerequisiteHoldReleased(author.ID) {
		guidance += fmt.Sprintf("\n## Named prerequisites\n\n%s\n", field.Neutralise(round.Refusal))
	}
	return guidance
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
