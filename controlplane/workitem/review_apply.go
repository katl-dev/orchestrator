package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
)

func (r reviewController) applyReviews(ctx context.Context, key controlplane.Key, item itemRecord, f Facts) (bool, error) {
	if !slices.ContainsFunc(f.Attempts, endedReview) {
		return false, nil
	}
	// Observation omits reviews for a closed issue. A completed checker
	// still applies to the head it judged.
	reviews, err := itemReviews(ctx, r.store, key)
	if err != nil {
		return false, err
	}
	f.setReviews(reviews)
	// Attempts are ordered by generation. Apply a checker before examining
	// its held reviewer, which might now be on a superseded head.
	for _, a := range slices.Backward(f.Attempts) {
		if !endedReview(a) {
			continue
		}
		if a.Role == roles.ArchitectureRole {
			return r.applyHeadArchitecture(ctx, key, a)
		}
		if !heldReviewResult(a) {
			return r.store.SettleApplied(ctx, a.ID)
		}
		settled, err := r.applyReview(ctx, key, item, f, a)
		if settled || err != nil {
			return settled, err
		}
	}
	return false, nil
}

func endedReview(a controlplane.AttemptRecord) bool {
	return a.State == measures.StateEnded && isReviewRole(a.Role)
}

func (r reviewController) applyReview(ctx context.Context, key controlplane.Key, item itemRecord, f Facts, a controlplane.AttemptRecord) (bool, error) {
	if a.Role == rechecker {
		return r.applyRecheck(ctx, item.Issue, f, a)
	}
	finder := a
	if a.Role == checker {
		var ok bool
		finder, ok = reviewAttempt(f.Attempts, a.ReviewAttempt)
		if !ok || !isReviewerRole(finder.Role) || finder.Generation >= a.Generation ||
			finder.Outcome != measures.OutcomeDone || finder.EnvironmentError != "" ||
			finder.BriefPR != a.BriefPR || finder.BriefPRHead != a.BriefPRHead {
			return r.failReview(ctx, a)
		}
	}
	if slices.ContainsFunc(f.Reviews, func(rv Review) bool { return rv.Generation == finder.Generation }) {
		return r.settleReview(ctx, a, finder)
	}

	history := f.before(finder.Generation)
	pr := PRFact{}
	if f.PR != nil {
		pr = *f.PR
	}
	pr.Number, pr.Head = finder.BriefPR, finder.BriefPRHead
	history.PR = &pr
	earlier, previous, err := earlierReview(history, finder.Role)
	if err != nil {
		return false, err
	}

	if err := validateStoredReview(finder, reviewResultContext(finder.Role, earlier, previous, reviewerResult{}, nil)); err != nil {
		return r.rejectInvalidReview(ctx, a, err)
	}
	found, err := readReviewer(finder)
	if err != nil {
		return r.failReview(ctx, a)
	}

	var checks []checkedFinding
	if a.Role == checker {
		var investigation *spikeInvestigation
		if finder.Role == spikeReviewer {
			// Validate against the head and review class that were briefed,
			// even if the pull request or issue has changed since.
			author, err := r.reviewAuthor(ctx, history)
			if err != nil {
				return false, err
			}
			investigation, err = readSpikeInvestigation(author)
			if err != nil {
				return false, err
			}
		}
		resultContext := reviewResultContext(a.Role, earlier, previous, found, investigation)
		resultContext.OpenIssues = a.OpenIssues
		if finder.Role != spikeReviewer {
			drafts, waiting, err := r.authorFollowUps(ctx, history.Attempts, finder.BriefPRHead)
			if err != nil || waiting {
				return false, err
			}
			resultContext.FollowUpKeys = authorFollowUpKeys(drafts)
		}
		if err := validateStoredReview(a, resultContext); err != nil {
			return r.rejectInvalidReview(ctx, a, err)
		}
		checks, err = readReviewChecks(a, len(found.Findings))
		if err != nil {
			return r.failReview(ctx, a)
		}
	}
	if a.Role != checker && len(found.Findings) != 0 {
		if reviewStillCurrent(f, a) {
			return false, nil
		}
		// The generation identifies this supersession on replay.
		if _, err := r.store.RecordEventOnce(ctx, key, fmt.Sprintf("review-superseded:%d", a.Generation),
			fmt.Sprintf("review attempt %d superseded before verification", a.Generation)); err != nil {
			return false, err
		}
		return r.store.SettleApplied(ctx, a.ID)
	}

	rv, err := r.judgeReview(ctx, finder, earlier, previous, found, checks)
	if err != nil {
		return false, err
	}
	rv.Post = github.ReviewRecord{Head: rv.Head, Plan: strconv.FormatInt(latestPlan(history.Plans).Generation, 10)}
	if a.Role == checker {
		rv.Checker = a.ID
	}
	if err := RecordReview(ctx, r.store, item.Issue, rv); err != nil {
		return false, err
	}
	return r.settleReview(ctx, a, finder)
}

func (r reviewController) applyRecheck(ctx context.Context, issue int, f Facts, a controlplane.AttemptRecord) (bool, error) {
	if err := validateStoredReview(a, &controlplane.ResultContext{}); err != nil {
		return r.rejectInvalidReview(ctx, a, err)
	}
	var result struct {
		Verdict string `json:"verdict"`
	}
	if err := json.Unmarshal(a.Result, &result); err != nil {
		return r.failReview(ctx, a)
	}
	if result.Verdict == "holds" {
		var source Review
		for _, rv := range f.Reviews {
			if rv.PR == a.BriefPR && rv.Head == a.ReviewedHead && rv.Generation < a.Generation && rv.Generation > source.Generation {
				source = rv
			}
		}
		if source.Verdict == review.Approve && source.Generation > latestPlan(f.before(a.Generation).Plans).Generation {
			if err := RecordReview(ctx, r.store, issue, Review{
				Generation:  a.Generation,
				PR:          a.BriefPR,
				Head:        a.StartHead,
				Verdict:     review.Approve,
				Risky:       source.Risky,
				Spike:       source.Spike,
				CarriedFrom: source.Generation,
			}); err != nil {
				return false, err
			}
		}
	}
	return r.store.SettleApplied(ctx, a.ID)
}

func reviewStillCurrent(f Facts, finder controlplane.AttemptRecord) bool {
	return !f.IssueClosed && f.PR != nil && !f.PR.Closed && !f.PR.Merged &&
		finder.BriefPR == f.PR.Number && finder.BriefPRHead == f.PR.Head &&
		finder.Role == f.reviewerRole() && finder.Generation > latestPlan(f.Plans).Generation
}

func (r reviewController) settleReview(ctx context.Context, a, finder controlplane.AttemptRecord) (bool, error) {
	// Keep the reviewer ended until the checker has settled so the WorkItem
	// cannot act on the recorded verdict between the two settlements.
	settled, err := r.store.SettleApplied(ctx, a.ID)
	if err != nil || a.ID == finder.ID || finder.State == measures.StateSettled {
		return settled, err
	}
	other, err := r.store.SettleApplied(ctx, finder.ID)
	return settled || other, err
}

func validateStoredReview(a controlplane.AttemptRecord, c *controlplane.ResultContext) error {
	template, err := roles.Load(a.Role)
	if err != nil {
		return err
	}
	return template.ValidateStoredUnder(a.Result, roles.Context{
		LaterRound:      c.LaterRound,
		EarlierFindings: c.EarlierFindings,
		Elsewhere:       c.Elsewhere,
		FollowUpKeys:    c.FollowUpKeys,
		OpenIssues:      c.OpenIssues,
	})
}

func (r reviewController) rejectInvalidReview(ctx context.Context, a controlplane.AttemptRecord, err error) (bool, error) {
	var invalid *roles.Invalid
	if errors.As(err, &invalid) {
		return r.settleInvalidResult(ctx, a, invalid)
	}
	return false, err
}

func (r reviewController) failReview(ctx context.Context, a controlplane.AttemptRecord) (bool, error) {
	slog.Warn("cannot decode review result", "role", a.Role, "attempt", a.ID)
	return r.store.SettleFailed(ctx, a.ID)
}

func (r reviewController) judgeReview(ctx context.Context, finder controlplane.AttemptRecord, earlier Review, previous []findingResult, found reviewerResult, checks []checkedFinding) (Review, error) {
	rv := Review{
		Generation:   finder.Generation,
		PR:           finder.BriefPR,
		Head:         finder.BriefPRHead,
		Reviewer:     finder.ID,
		Risky:        finder.Role == riskyReviewer,
		Spike:        finder.Role == spikeReviewer,
		Dispositions: make([]review.Disposition, len(found.Findings)),
		Findings:     make([]recordedFinding, len(found.Findings)),
	}
	for i, check := range checks {
		f := found.Findings[i]
		facts := f.facts()
		entry := &rv.Findings[i]
		entry.Reported = reportedFindingFacts{
			Question:    facts.Question,
			Origin:      facts.Origin,
			Trigger:     facts.Trigger,
			Consequence: facts.Consequence,
			HasEdit:     len(f.Edit) > 0,
			Elsewhere:   f.Elsewhere,
		}
		if check.Holds == "no" {
			entry.ReportedDisposition = review.Decide(facts).Disposition
			continue
		}
		judgement := review.Judge(facts, review.Check{
			Origin:      review.Origin(check.Origin),
			Trigger:     review.Trigger(check.Trigger),
			Consequence: review.Consequence(check.Consequence),
			Confirmed:   siteLocations(check.Confirmed),
		})
		entry.Holds = true
		entry.Checked = &checkedFindingFacts{
			Origin:      judgement.Verified.Origin,
			Trigger:     judgement.Verified.Trigger,
			Consequence: judgement.Verified.Consequence,
			Confirmed:   check.Confirmed,
		}
		entry.ReportedDisposition = judgement.Reported.Disposition
		entry.CheckedDisposition = judgement.Decided.Disposition
		d := judgement.Decided
		if earlier.Generation != 0 && d.Disposition == review.Block {
			carriesBlock := false
			if f.Carries != nil {
				n, err := strconv.Atoi(*f.Carries)
				if err != nil || n < 1 || n > len(previous) {
					return Review{}, fmt.Errorf("review %d has invalid carry number %q", finder.Generation, *f.Carries)
				}
				carriesBlock = previous[n-1].Disposition == review.Block
			}
			added := review.DiffUnreadable
			if !carriesBlock {
				at, _ := f.At.location()
				var err error
				added, err = r.repo.LineAdded(ctx, earlier.Head, rv.Head, at)
				if err != nil {
					if !reviewComparisonUnavailable(err) {
						return Review{}, err
					}
					added = review.DiffUnreadable
				}
			}
			d = review.LaterRound(d, judgement.Verified.Origin, carriesBlock, added)
		}
		rv.Dispositions[i] = d.Disposition
		if d.Capped {
			rv.Capped = append(rv.Capped, i+1)
		}
	}
	rv.Verdict = review.VerdictOf(rv.Dispositions, found.OpenDecision != "")
	return rv, nil
}
