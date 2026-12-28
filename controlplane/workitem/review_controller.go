package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/sandboxlayout"
	"github.com/katl-dev/orchestrator/target"
)

const (
	reviewer      = "reviewer"
	riskyReviewer = "risky-change-reviewer"
	checker       = "checker"
)

func isReviewerRole(role string) bool {
	return role == reviewer || role == riskyReviewer
}

func isReviewRole(role string) bool {
	return isReviewerRole(role) || role == checker
}

func heldReviewResult(attempt controlplane.AttemptRecord) bool {
	return isReviewRole(attempt.Role) && attempt.State == measures.StateEnded &&
		attempt.Outcome == measures.OutcomeDone && attempt.EnvironmentError == ""
}

type reviewController struct {
	reconciler
}

// NewReviewController schedules review and verification and publishes applied rounds.
func NewReviewController(store *controlplane.Store, leases *controlplane.Leases, pacing *budget.Budget, repo repository, issues issueSource, material materialSource) (*controlplane.Controller, error) {
	r := reviewController{newReconciler(store, leases, pacing, repo, issues, material, nil)}
	return controlplane.NewController(store, controlplane.WorkItem, interval, r.reconcile)
}

func (r reviewController) reconcile(ctx context.Context, key controlplane.Key) (time.Duration, error) {
	cfg, _, configured := r.store.Target()
	if !configured {
		r.leases.WithdrawReview(key.ID)
		return interval, nil
	}
	row, err := r.store.Get(ctx, key)
	if err != nil || row.Revision == 0 {
		r.leases.WithdrawReview(key.ID)
		return interval, err
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		r.leases.WithdrawReview(key.ID)
		return interval, fmt.Errorf("decode WorkItem %s: %w", key.ID, err)
	}
	f, err := r.observe(ctx, key, item, cfg, false)
	if err != nil {
		r.leases.WithdrawReview(key.ID)
		return interval, err
	}
	settled, stepErr := r.applyReviews(ctx, key, item, f)
	var wanted bool
	if stepErr == nil && !settled {
		wanted, stepErr = r.stepReview(ctx, key, item, f, cfg)
	}
	if !wanted || stepErr != nil {
		r.leases.WithdrawReview(key.ID)
	}
	after, postErr := r.publishReviews(ctx, key, f)
	return controlplane.Sooner(interval, after), errors.Join(stepErr, postErr)
}

func (r reviewController) stepReview(ctx context.Context, key controlplane.Key, item itemRecord, f Facts, cfg target.Config) (bool, error) {
	// A code review must never approve a spike report for merge. The Spike
	// reviewer judges the report and its follow-ups (docs/design/roles.md#independence).
	if f.PR == nil || f.PR.Closed || f.PR.Merged || f.Spike {
		return false, nil
	}
	owned, err := r.openedByApp(ctx, f.PR)
	if err != nil || !owned {
		return false, err
	}
	admitted, err := r.material.HeadAdmitted(ctx, key, Branch(item.Issue), f.PR.Head)
	if err != nil || !admitted {
		return false, err
	}
	role := reviewer
	if f.risky() {
		role = riskyReviewer
	}
	attempts := f.Attempts
	var held controlplane.AttemptRecord
	for i, a := range attempts {
		if !busy(a) {
			continue
		}
		if held.ID != "" || !heldReviewResult(a) || a.Role != role || !reviewStillCurrent(f, a) {
			return false, nil
		}
		held = a
		// Hide just the held review from phase computation. Its generation
		// still counts for the next grant, and it stays ended in the store.
		f.Attempts = slices.Delete(slices.Clone(attempts), i, i+1)
	}
	item.observeCheckHead(f.PR, r.now())
	if _, err := r.observeChecks(ctx, key, cfg, Branch(item.Issue), item.Checks, &f); err != nil {
		return false, err
	}
	phase, rule := Compute(f)
	if f.verdict() != "" {
		return false, nil
	}
	var current reviewerResult
	if held.ID == "" {
		if phase != WaitChecks || slices.ContainsFunc(item.Checks.Gates, func(gate ciGateResult) bool {
			return len(cfg.Gates[gate.Gate].Command) != 0 && gate.Result != ciPass
		}) {
			return false, nil
		}
	} else {
		if rule != fixRule && rule != fixRule+2 {
			return false, nil
		}
		current, err = readReviewer(held)
		if err != nil {
			return false, err
		}
		role = checker
	}
	f.Attempts = attempts
	return r.wantReview(ctx, key, item, f, cfg, role, held.ID, current)
}

func (r reviewController) wantReview(ctx context.Context, key controlplane.Key, item itemRecord, f Facts, cfg target.Config, role, reviewAttempt string, current reviewerResult) (bool, error) {
	author, err := r.reviewAuthor(ctx, f)
	if err != nil {
		return false, err
	}
	var previous string
	for _, a := range slices.Backward(f.Attempts) {
		if a.Role == role && a.BriefPR == f.PR.Number && a.Outcome == measures.OutcomeDone && a.EnvironmentError == "" {
			previous = a.Profile
			break
		}
	}
	profile, ok := r.budget.Choose(role, 0, author, previous)
	if !ok {
		return false, nil
	}
	earlier, verified, err := earlierReview(f)
	if err != nil {
		return false, err
	}
	generation := nextGeneration(f.Attempts)
	grant := controlplane.Grant{
		WorkItem: key.ID, Role: role, Profile: profile.String(), Rates: r.budget.Rates(profile),
		Charged: []int{item.Issue}, StartHead: f.PR.Head, BriefPR: f.PR.Number, BriefPRHead: f.PR.Head,
		ReviewAttempt: reviewAttempt,
	}
	brief, admitted, err := r.brief(ctx, item, f, grant, generation, cfg.Work.ReadyLabel, cfg.Intake.RequiredSection)
	if err != nil || !admitted {
		return false, err
	}
	brief += reviewFindingsBrief(earlier, verified, current)
	files, instructions, err := r.reviewPatches(ctx, key, item.Issue, *f.PR, role, earlier)
	if err != nil {
		return false, err
	}
	err = r.leases.Want(controlplane.Job{
		Grant: grant, Owner: controlplane.Review, P0: f.P0, Generation: generation,
		Brief: brief + instructions, Slots: map[string]int{"agent": 1}, Files: files, TrimFileTails: true,
		ResultContext: reviewResultContext(role, earlier, verified, current),
	})
	return err == nil, err
}

func (r reviewController) reviewAuthor(ctx context.Context, f Facts) (*string, error) {
	head := f.PR.Head
	for _, a := range slices.Backward(f.Attempts) {
		if !a.WritesBranch {
			continue
		}
		pushes, err := r.store.Pushes(ctx, a.ID)
		if err != nil {
			return nil, err
		}
		for _, push := range slices.Backward(pushes) {
			if push.Commit != head || push.Outcome != controlplane.PushMoved {
				continue
			}
			if a.Role == controlplane.RebaseRole {
				// A mechanical rebase inherits the author of the head it replaced.
				head = push.Replaces
				break
			}
			if a.Profile == "" {
				return nil, nil
			}
			return &a.Profile, nil
		}
	}
	return nil, nil
}

func (r reviewController) reviewPatches(ctx context.Context, key controlplane.Key, issue int, pr PRFact, role string, earlier Review) (map[string][]byte, string, error) {
	diff, err := r.repo.ComparePatches(ctx, pr.comparisonBase(), pr.Head)
	if err != nil {
		return nil, "", err
	}
	files := map[string][]byte{"review.patch": diff}
	instructions := fmt.Sprintf("\nRead the comparison of head %s against its base at %s/review.patch.\n", pr.Head, sandboxlayout.OutDir)
	if role != checker && earlier.Generation != 0 {
		admitted, err := r.material.HeadAdmitted(ctx, key, Branch(issue), earlier.Head)
		if err != nil {
			return nil, "", err
		}
		if admitted {
			diff, err := r.repo.ComparePatches(ctx, earlier.Head, pr.Head)
			if err != nil && !reviewComparisonUnavailable(err) {
				return nil, "", err
			}
			if err == nil {
				files["earlier.patch"] = diff
			}
		}
		if _, ok := files["earlier.patch"]; ok {
			instructions += fmt.Sprintf("Read GitHub's comparison from the merge base of the earlier and current heads at %s/earlier.patch.\n", sandboxlayout.OutDir)
		} else {
			instructions += "The comparison with the earlier head is unavailable. Judge the current head with the earlier findings above.\n"
		}
	}
	if !apitransport.FitLeaseFiles(files, nil) {
		return nil, "", errors.New("review comparison files cannot fit in a lease")
	}
	instructions += "The comparisons may omit their beginning or patches for large files. The worktree has the files for the current head.\n"
	return files, instructions, nil
}

// An earlier commit or its comparison can disappear after a rewrite.
// Transient transport and service failures still get a retry.
func reviewComparisonUnavailable(err error) bool {
	if errors.Is(err, github.ErrNotFound) {
		return true
	}
	var status *github.StatusError
	if !errors.As(err, &status) {
		return false
	}
	switch status.Status {
	case http.StatusNotFound, http.StatusConflict, http.StatusGone, http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}
