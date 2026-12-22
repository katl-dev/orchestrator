package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/sandboxlayout"
)

const (
	reviewer      = "reviewer"
	riskyReviewer = "risky-change-reviewer"
	checker       = "checker"
	rechecker     = "rechecker"
)

func reviewRole(role string) bool {
	return role == reviewer || role == riskyReviewer || role == checker || role == rechecker
}

type reviewRepository interface {
	repository
	KeepReview(context.Context, time.Time, string, int, string, github.ReviewOutput, *github.ReviewRecord, github.Scope) (github.Progress, error)
	ReviewHTMLURL(int, int64) string
}

type reviewController struct {
	reconciler
	reviewRepo reviewRepository
	settle     func(context.Context, string) (bool, error)
}

// NewReviewController reconciles the review state of admitted WorkItems.
func NewReviewController(store *controlplane.Store, leases *controlplane.Leases, pacing *budget.Budget, gh *github.Client, cache *github.Cache, admitter *admission.Admitter, filer *filing.Filer) (*controlplane.Controller, error) {
	r := reviewController{reconciler: newReconciler(store, leases, pacing, gh, cache, admitter, nil), reviewRepo: gh}
	r.settle = store.SettleApplied
	if filer != nil {
		r.filer = filer
	}
	return controlplane.NewController(store, controlplane.WorkItem, interval, r.reconcileReview)
}

func (r reviewController) reconcileReview(ctx context.Context, key controlplane.Key) (time.Duration, error) {
	// Each pass recalculates demand from current observations.
	r.leases.WithdrawReview(key.ID)
	row, err := r.store.Get(ctx, key)
	if err != nil || row.Revision == 0 {
		return 0, err
	}
	cfg, commit, configured := r.store.Target()
	if !configured {
		return interval, nil
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return 0, err
	}
	prs, err := r.branchPullRequests(ctx, item)
	if err != nil {
		return interval, err
	}
	app, err := r.repo.AppAccountID(ctx)
	if err != nil {
		return 0, err
	}
	// Finish leases belonging to this item even if its PR has since closed.
	attempts, err := r.store.WorkItemAttempts(ctx, key.ID)
	if err != nil {
		return 0, err
	}
	for _, a := range attempts {
		if a.State == measures.StateEnded && reviewRole(a.Role) {
			if a.ReviewInput == nil || a.ReviewInput.PR <= 0 {
				_, err := r.store.SettleFailed(ctx, a.ID)
				return interval, err
			}
			head, _, err := loadReviewHead(ctx, r.store, key, a.StartHead)
			if err != nil {
				return interval, err
			}
			if head.PR != a.ReviewInput.PR {
				_, err := r.store.SettleFailed(ctx, a.ID)
				return interval, err
			}
			index := slices.IndexFunc(prs, func(p github.PR) bool { return p.Number == a.ReviewInput.PR })
			var pr github.PR
			if index >= 0 {
				pr = prs[index]
			} else {
				pr, err = r.issues.RefreshPR(ctx, a.ReviewInput.PR)
				if errors.Is(err, github.ErrNotFound) {
					_, err := r.store.SettleFailed(ctx, a.ID)
					return interval, err
				}
				if err != nil {
					return interval, err
				}
			}
			if pr.Author.ID != app {
				_, err := r.store.SettleFailed(ctx, a.ID)
				return interval, err
			}
			return r.applyReviewAttempt(ctx, key, item, a)
		}
	}
	if len(prs) == 0 {
		return interval, nil
	}
	pr := latestPullRequest(prs)
	wait := interval
	for _, pr := range prs {
		if pr.Author.ID == app && (pr.Merged || pr.State == "MERGED") {
			checkAfter, checkErr := r.keepMergedReviewCheck(ctx, key, pr)
			filingAfter, filingErr := r.fileReviewFollowups(ctx, key, item, pr)
			watchAfter, watchErr := r.watchReviews(ctx, key, pr.Number)
			for _, after := range []time.Duration{checkAfter, filingAfter, watchAfter} {
				if after > 0 {
					wait = min(wait, after)
				}
			}
			if err := errors.Join(checkErr, filingErr, watchErr); err != nil {
				return wait, err
			}
		}
	}
	if pr.Author.ID != app || !isOpenPullRequest(pr) {
		return wait, nil
	}

	watchAfter, err := r.watchReviews(ctx, key, pr.Number)
	if err != nil {
		return watchAfter, err
	}
	head, headRow, err := loadReviewHead(ctx, r.store, key, pr.HeadOID)
	if err != nil {
		return 0, err
	}
	if headRow.Revision == 0 || !head.matches(pr.Number, pr.BaseOID, commit) {
		var risky bool
		if len(cfg.Risk.Paths) > 0 {
			changed, err := r.repo.ChangedPaths(ctx, pr.BaseRef, pr.HeadOID)
			if err != nil {
				return 0, err
			}
			risky = diffMatches(cfg.Risk.Paths, changed)
		}
		head.PR, head.Base, head.PathsRisky, head.Config = pr.Number, pr.BaseOID, risky, commit
		if err := saveReviewHead(ctx, r.store, key, pr.HeadOID, &headRow, head); err != nil {
			return 0, err
		}
	}
	f, err := r.observe(ctx, key, item, cfg, false)
	if err != nil || f.PR == nil || f.PR.Head != pr.HeadOID || f.Unclassified {
		return interval, err
	}
	progress, err := r.keepReviewCheck(ctx, key, f.PR.Head, f.Risky, reviewInForce(f, f.PR.Head), &head, &headRow)
	if err != nil || !progress.Done {
		return progress.After, err
	}
	if progress.After > 0 {
		wait = min(wait, progress.After)
	}
	if watchAfter > 0 {
		wait = min(wait, watchAfter)
	}
	item.observeCheckHead(f.PR, r.now())
	if _, err := r.observeChecks(ctx, key, cfg, Branch(item.Issue), item.Checks, &f); err != nil {
		return wait, err
	}
	if phase, _ := Compute(f); phase != WaitChecks || f.verdict() != "" {
		return wait, nil
	}
	admitted, err := r.material.HeadAdmitted(ctx, key, Branch(item.Issue), f.PR.Head)
	if err != nil || !admitted {
		return wait, err
	}
	return wait, r.wantReview(ctx, key, item, f, cfg.Work.ReadyLabel)
}

func (r reviewController) keepReviewCheck(ctx context.Context, key controlplane.Key, commit string, risky bool, rv *Review, head *reviewHead, row *controlplane.Resource) (github.Progress, error) {
	check := github.QueuedReviewCheck(issues.ToolPrefix, commit, risky)
	if rv != nil {
		var err error
		check, err = github.ConcludedReviewCheck(issues.ToolPrefix, commit, risky, rv.Verdict, r.reviewRepo.ReviewHTMLURL(rv.PR, rv.Post.Create.ObjectID))
		if err != nil {
			return github.Progress{}, err
		}
	}
	// KeepCheck recovers the existing check by its identity on this head.
	return r.repo.KeepCheck(ctx, r.now(), &head.Check, check, func(ctx context.Context) error {
		delayRefusedPost(&head.Check, r.now())
		return saveReviewHead(ctx, r.store, key, commit, row, *head)
	})
}

func reviewInForce(f Facts, head string) *Review {
	if current := directReview(f, head); current != nil && current.Risky == f.Risky {
		return current
	}
	return carriedReview(f, head)
}

func directReview(f Facts, head string) *Review {
	var current *Review
	for _, rv := range f.Reviews {
		if rv.Head == head &&
			(rv.PR == 0 || rv.PR == f.PR.Number && rv.Plan == latestPlan(f.Plans).Generation) &&
			(current == nil || current.Generation < rv.Generation) {
			copy := rv
			current = &copy
		}
	}
	return current
}

func carriedReview(f Facts, head string) *Review {
	var latest *controlplane.AttemptRecord
	for _, a := range f.Attempts {
		if a.Role == rechecker && a.StartHead == head && a.State == measures.StateSettled &&
			a.Settlement == measures.SettlementApplied && a.Outcome == measures.OutcomeDone &&
			a.ReviewInput != nil && a.ReviewInput.PR == f.PR.Number &&
			a.ReviewInput.Plan == latestPlan(f.Plans).Generation &&
			(latest == nil || a.Generation > latest.Generation) {
			copy := a
			latest = &copy
		}
	}
	if latest == nil || latest.ReviewInput.Risky != f.Risky || latest.ReviewedHead == head || latest.ReviewedHead == "" {
		return nil
	}
	// A later direct review supersedes this re-check even if its class no
	// longer matches the head. An obsolete approval cannot become effective.
	if current := directReview(f, head); current != nil && current.Generation > latest.Generation {
		return nil
	}
	var result struct{ Verdict string }
	if json.Unmarshal(latest.Result, &result) != nil || result.Verdict != "holds" {
		return nil
	}
	// Only earlier attempts may supply the approval, fencing a malformed cycle.
	f.Attempts = slices.DeleteFunc(slices.Clone(f.Attempts), func(a controlplane.AttemptRecord) bool { return a.Generation >= latest.Generation })
	f.Reviews = slices.DeleteFunc(slices.Clone(f.Reviews), func(rv Review) bool { return rv.Generation >= latest.Generation })
	if rv := reviewInForce(f, latest.ReviewedHead); rv != nil && rv.Verdict == review.Approve {
		return rv
	}
	return nil
}

func (r reviewController) earlierResult(ctx context.Context, key controlplane.Key, generation int64) (Review, reviewerResult, error) {
	if generation == 0 {
		return Review{}, reviewerResult{}, nil
	}
	rv, _, err := loadReview(ctx, r.store, key, generation)
	if err != nil {
		return rv, reviewerResult{}, err
	}
	if rv.Generation != generation || rv.Reviewer == "" || rv.Verdict == "" {
		return rv, reviewerResult{}, invalidReview("earlier review missing")
	}
	a, err := r.store.Attempt(ctx, rv.Reviewer)
	if errors.Is(err, controlplane.ErrUnknownAttempt) {
		return rv, reviewerResult{}, invalidReview("earlier reviewer result missing")
	}
	if err != nil {
		return rv, reviewerResult{}, err
	}
	result, err := readReviewer(a)
	if err != nil || rv.Checker == "" {
		return rv, result, err
	}
	checked, err := r.store.Attempt(ctx, rv.Checker)
	if errors.Is(err, controlplane.ErrUnknownAttempt) {
		return rv, result, invalidReview("earlier checker result missing")
	}
	if err != nil {
		return rv, result, err
	}
	c, err := readChecker(checked, len(result.Findings))
	if err != nil {
		return rv, result, err
	}
	var verified []findingResult
	for _, check := range c.Checks {
		if check.Holds != "yes" {
			continue
		}
		n, _ := strconv.Atoi(check.Finding)
		if n > len(rv.Decisions) {
			return rv, result, invalidReview("earlier finding decision missing")
		}
		f := result.Findings[n-1]
		f.Origin, f.Trigger, f.Consequence, f.Elsewhere = check.Origin, check.Trigger, check.Consequence, check.Confirmed
		f.Disposition = rv.Decisions[n-1].Disposition
		verified = append(verified, f)
	}
	result.Findings = verified
	return rv, result, nil
}

func (r reviewController) wantReview(ctx context.Context, key controlplane.Key, item itemRecord, f Facts, readyLabel string) error {
	rounds, err := reviewRounds(ctx, r.store, key)
	if err != nil {
		return err
	}
	plan := latestPlan(f.Plans).Generation
	input := controlplane.ReviewInput{PR: f.PR.Number, Plan: plan, Risky: f.Risky}
	role := reviewer
	if f.Risky {
		role = riskyReviewer
	}
	var pending Review
	for _, rv := range rounds {
		if rv.PR != f.PR.Number || rv.Plan != plan {
			continue
		}
		if rv.Head == f.PR.Head && rv.Risky == f.Risky && rv.RenderFailed {
			return nil
		}
		if rv.Head == f.PR.Head && rv.Risky == f.Risky && rv.Verdict == "" && rv.Generation > pending.Generation {
			pending = rv
		}
		if rv.Head != f.PR.Head && rv.Verdict != "" && rv.Generation > input.Earlier {
			input.Earlier = rv.Generation
		}
	}
	var author *string
	var reviewedHead string
	authorHead := f.PR.Head
	for i := len(f.Attempts) - 1; i >= 0; i-- {
		a := f.Attempts[i]
		if !a.WritesBranch {
			continue
		}
		pushes, err := r.store.Pushes(ctx, a.ID)
		if err != nil {
			return err
		}
		moved := false
		for _, push := range slices.Backward(pushes) {
			if push.Commit != authorHead || push.Outcome != controlplane.PushMoved {
				continue
			}
			moved = true
			if a.Profile != "" {
				author = &a.Profile
			}
			if authorHead == f.PR.Head && pending.Generation == 0 && a.Role == controlplane.RebaseRole {
				if prior := reviewInForce(f, push.Replaces); prior != nil && prior.Verdict == review.Approve &&
					!slices.ContainsFunc(f.Attempts, func(a controlplane.AttemptRecord) bool {
						return a.Role == rechecker && a.StartHead == f.PR.Head && a.ReviewedHead == push.Replaces && a.State == measures.StateSettled && a.Outcome == measures.OutcomeDone && a.Settlement == measures.SettlementApplied &&
							a.ReviewInput != nil && a.ReviewInput.PR == input.PR && a.ReviewInput.Plan == input.Plan && a.ReviewInput.Risky == input.Risky
					}) {
					admitted, err := r.material.HeadAdmitted(ctx, key, Branch(item.Issue), push.Replaces)
					if err != nil {
						return err
					}
					if admitted {
						role, reviewedHead = rechecker, push.Replaces
					}
				}
			}
			if a.Role == controlplane.RebaseRole {
				// A mechanical rebase has no author profile. Follow the
				// replaced commit to find the profile that wrote the change.
				authorHead = push.Replaces
				moved = false
			}
			break
		}
		if moved {
			break
		}
	}
	var current reviewerResult
	if pending.Generation != 0 {
		role, input.Round, input.Earlier = checker, pending.Generation, pending.Earlier
		a, err := r.store.Attempt(ctx, pending.Reviewer)
		if err != nil {
			return err
		}
		current, err = readReviewer(a)
		if err != nil {
			return err
		}
	}
	previousProfile := ""
	for _, a := range slices.Backward(f.Attempts) {
		if a.Role == role && a.ReviewInput != nil && a.ReviewInput.PR == input.PR {
			previousProfile = a.Profile
			break
		}
	}
	profile, ok := r.budget.ChooseKeeping(role, author, previousProfile)
	if !ok {
		return nil
	}
	earlier, previous, err := r.earlierResult(ctx, key, input.Earlier)
	if err != nil {
		return err
	}
	generation := nextGeneration(f.Attempts)
	brief, admitted, err := r.brief(ctx, item, Facts{PR: f.PR}, controlplane.Grant{Role: role}, generation, readyLabel)
	if err != nil || !admitted {
		return err
	}
	resultCtx := resultContext(earlier, previous, current)
	brief += reviewFindingsBrief(earlier, previous, current)
	var files map[string][]byte
	if role != rechecker {
		// The head was admitted before dispatch. Attach the comparison of the
		// admitted commits so the read-only worktree need not expose the mirror.
		base := f.PR.BaseOID
		if base == "" {
			base = f.PR.Base
		}
		diff, err := r.repo.ComparePatches(ctx, base, f.PR.Head)
		if err != nil {
			return err
		}
		files = map[string][]byte{"review.patch": diff}
		brief += fmt.Sprintf("\nRead the comparison of head %s against its base at %s/review.patch.\n", f.PR.Head, sandboxlayout.OutDir)
		if earlier.Generation != 0 {
			admitted, err := r.material.HeadAdmitted(ctx, key, Branch(item.Issue), earlier.Head)
			if err != nil {
				return err
			}
			if admitted {
				diff, err := r.repo.ComparePatches(ctx, earlier.Head, f.PR.Head)
				if err != nil && !reviewComparisonUnavailable(err) {
					return err
				}
				if err == nil {
					files["earlier.patch"] = diff
					brief += fmt.Sprintf("Read the comparison with the earlier head at %s/earlier.patch.\n", sandboxlayout.OutDir)
				}
			}
			if _, ok := files["earlier.patch"]; !ok {
				brief += "\nThe comparison with the earlier head is unavailable. Judge the current head with the earlier findings above.\n"
			}
		}
		if !apitransport.FitLeaseFiles(files, nil) {
			return errors.New("review comparison files cannot fit in a lease")
		}
		brief += fmt.Sprintf("The attached comparisons may omit their beginning to fit the lease. Read any omitted part of the PR #%d diff with the tracker, and judge the head named above.\n", f.PR.Number)
	}
	return r.leases.Want(controlplane.Job{
		Owner: controlplane.Review, P0: f.P0, Generation: generation, Brief: brief, Slots: map[string]int{"agent": 1},
		Files:         files,
		TrimFileTails: len(files) != 0,
		ResultContext: leaseContext(resultCtx),
		Grant: controlplane.Grant{
			WorkItem: key.ID, Role: role, Profile: profile.String(), Rates: r.budget.Rates(profile),
			Charged: []int{item.Issue}, StartHead: f.PR.Head, ReviewedHead: reviewedHead, ReviewInput: &input,
		},
	})
}

// An earlier commit or its comparison can cease to be available after a
// rewrite. Transient transport and service failures still get a retry.
func reviewComparisonUnavailable(err error) bool {
	if errors.Is(err, github.ErrNotFound) {
		return true
	}
	var status *github.StatusError
	if !errors.As(err, &status) {
		return false
	}
	switch status.Status {
	case http.StatusNotFound, http.StatusGone, http.StatusConflict, http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}
