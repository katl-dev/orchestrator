package workitem

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
)

func (r reviewController) applyReviewAttempt(ctx context.Context, key controlplane.Key, item itemRecord, a controlplane.AttemptRecord) (time.Duration, error) {
	if a.ReviewInput == nil {
		_, err := r.store.SettleFailed(ctx, a.ID)
		return interval, err
	}
	if a.Outcome != measures.OutcomeDone || a.EnvironmentError != "" {
		_, err := r.settle(ctx, a.ID)
		return interval, err
	}
	after, err := r.applyReviewResult(ctx, key, item, a)
	var invalid *roles.Invalid
	if errors.As(err, &invalid) || errors.Is(err, github.ErrReviewTooLong) {
		_, err = r.store.SettleFailed(ctx, a.ID)
		return interval, err
	}
	return after, err
}

func (r reviewController) applyReviewResult(ctx context.Context, key controlplane.Key, item itemRecord, a controlplane.AttemptRecord) (time.Duration, error) {
	input := a.ReviewInput
	if input.Plan != 0 && !slices.ContainsFunc(item.Plans, func(plan Plan) bool { return plan.Generation == input.Plan }) {
		return 0, invalidReview("review input names a foreign plan")
	}
	if (a.Role == reviewer && input.Risky) || (a.Role == riskyReviewer && !input.Risky) ||
		(a.Role != checker && input.Round != 0) {
		return 0, invalidReview("review input does not match the role")
	}
	if a.Role == rechecker {
		if a.ReviewedHead == "" || a.ReviewedHead == a.StartHead {
			return 0, invalidReview("missing earlier reviewed head")
		}
		if err := validateReviewResult(a, roles.Context{}); err != nil {
			return 0, err
		}
		return r.applyRecheck(ctx, key, item, a)
	}
	generation := a.Generation
	if a.Role == checker {
		generation = input.Round
	}
	round, row, err := loadReview(ctx, r.store, key, generation)
	if err != nil {
		return 0, err
	}
	if a.Role == checker && (row.Revision == 0 || round.PR != input.PR || round.Head != a.StartHead || round.Risky != input.Risky || round.Plan != input.Plan || round.Earlier != input.Earlier) {
		return 0, invalidReview("review input does not identify the checker round")
	}
	if round.RenderFailed {
		return 0, github.ErrReviewTooLong
	}
	if round.Verdict != "" {
		return r.finishRecordedReview(ctx, key, item, round, a.ID)
	}
	earlier, previous, err := r.earlierResult(ctx, key, input.Earlier)
	if err != nil {
		return 0, err
	}
	if earlier.Generation != 0 && (earlier.PR != input.PR || earlier.Plan != input.Plan || earlier.Generation >= a.Generation) {
		return 0, invalidReview("foreign earlier review")
	}
	var found reviewerResult
	var checked checkerResult
	if a.Role == checker {
		finder, err := r.store.Attempt(ctx, round.Reviewer)
		if errors.Is(err, controlplane.ErrUnknownAttempt) {
			return 0, invalidReview("reviewer result missing")
		}
		if err != nil {
			return 0, err
		}
		found, err = readReviewer(finder)
		if err != nil {
			return 0, err
		}
		if err := validateReviewResult(a, resultContext(earlier, previous, found)); err != nil {
			return 0, err
		}
		checked, err = readChecker(a, len(found.Findings))
		if err != nil {
			return 0, err
		}
		round.Checker = a.ID
	} else {
		resultCtx := resultContext(earlier, previous, reviewerResult{})
		if err := validateReviewResult(a, resultCtx); err != nil {
			return 0, err
		}
		found, err = readReviewer(a)
		if err != nil {
			return 0, err
		}
		if row.Revision == 0 {
			round = Review{
				Generation: generation, PR: input.PR, Head: a.StartHead, Risky: input.Risky,
				Plan: input.Plan, Earlier: input.Earlier, Reviewer: a.ID,
				Post: github.ReviewRecord{Head: a.StartHead, Plan: strconv.FormatInt(input.Plan, 10)},
			}
			if err := saveReview(ctx, r.store, key, &row, round, "finder"); err != nil {
				return 0, err
			}
		}
		if len(found.Findings) > 0 {
			_, err := r.settle(ctx, a.ID)
			return interval, err
		}
	}

	if round.Decisions == nil {
		round.Decisions = make([]review.Decision, len(found.Findings))
		var added map[string]map[int]bool
		var readable bool
		if earlier.Generation != 0 {
			admitted, err := r.material.HeadAdmitted(ctx, key, Branch(item.Issue), earlier.Head)
			if err != nil {
				return 0, err
			}
			if admitted {
				patch, err := r.repo.ComparePatches(ctx, earlier.Head, round.Head)
				if err != nil && !reviewComparisonUnavailable(err) {
					return 0, err
				}
				if err == nil {
					added, readable = reviewAddedLines(string(patch))
				}
			}
		}
		for _, c := range checked.Checks {
			if c.Holds == "no" {
				continue
			}
			n, _ := strconv.Atoi(c.Finding)
			f := found.Findings[n-1]
			d := review.Judge(f.facts(), review.Check{
				Origin: review.Origin(c.Origin), Trigger: review.Trigger(c.Trigger),
				Consequence: review.Consequence(c.Consequence), Confirmed: locations(c.Confirmed),
			}).Decided
			if earlier.Generation != 0 {
				where := review.DiffUnreadable
				if readable {
					where = review.OffAddedLines
					if added[f.At.Path][f.At.Line] {
						where = review.OnAddedLine
					}
				}
				carriesBlock := false
				if f.Carries != nil {
					n, err := strconv.Atoi(*f.Carries)
					if err != nil || n < 1 || n > len(previous.Findings) {
						return 0, invalidReview("carried finding number out of range")
					}
					carriesBlock = previous.Findings[n-1].Disposition == review.Block
				}
				d = review.LaterRound(d, carriesBlock, where)
			}
			round.Decisions[n-1] = d
		}
		if err := saveReview(ctx, r.store, key, &row, round, "judged"); err != nil {
			return 0, err
		}
	}
	var ds []review.Disposition
	for _, d := range round.Decisions {
		ds = append(ds, d.Disposition)
	}
	verdict := review.VerdictOf(ds, found.OpenDecision != "")
	outputRound := round
	outputRound.Verdict = verdict
	output := judgedOutput(outputRound, found, checked)
	if !round.Post.Submitted || round.Post.Create.Watching(r.now()) {
		progress, err := r.keepReviewPost(ctx, key, &row, &round, output)
		if errors.Is(err, github.ErrReviewTooLong) {
			round.RenderFailed = true
			if saveErr := saveReview(ctx, r.store, key, &row, round, "render-failed"); saveErr != nil {
				return 0, saveErr
			}
		}
		if err != nil || !progress.Done {
			return progress.After, err
		}
	}
	round.Verdict = verdict
	if err := RecordReview(ctx, r.store, item.Issue, round); err != nil {
		return 0, err
	}
	return r.finishRecordedReview(ctx, key, item, round, a.ID)
}

func (r reviewController) finishRecordedReview(ctx context.Context, key controlplane.Key, item itemRecord, round Review, id string) (time.Duration, error) {
	// The recorded PR can be absent from a branch listing or superseded by
	// another PR. Observe it by number before concluding its own head check.
	pr, err := r.issues.RefreshPR(ctx, round.PR)
	if err != nil {
		return 0, err
	}
	head, row, err := loadReviewHead(ctx, r.store, key, round.Head)
	if err != nil {
		return 0, err
	}
	if row.Revision != 0 && head.PR == round.PR && (isOpenPullRequest(pr) || pr.Merged || pr.State == "MERGED") {
		conclude := pr.HeadOID != round.Head
		if !conclude {
			cfg, commit, _ := r.store.Target()
			snapshot, err := r.issues.Issue(ctx, item.Issue)
			if err != nil {
				return 0, err
			}
			risky := head.PathsRisky || riskMarked(snapshot, pr.Labels, item.Plans, cfg.Risk.Label)
			// A changed class, base or plan keeps its own queued check.
			conclude = head.matches(pr.Number, pr.BaseOID, commit) &&
				risky == round.Risky && round.Plan == latestPlan(item.Plans).Generation
		}
		if conclude {
			progress, err := r.keepReviewCheck(ctx, key, round.Head, round.Risky, &round, &head, &row)
			if err != nil || !progress.Done {
				return progress.After, err
			}
		}
	}
	_, err = r.settle(ctx, id)
	return interval, err
}

func (r reviewController) keepReviewPost(ctx context.Context, key controlplane.Key, row *controlplane.Resource, round *Review, output github.ReviewOutput) (github.Progress, error) {
	rounds, err := reviewRounds(ctx, r.store, key)
	if err != nil {
		return github.Progress{}, err
	}
	return r.reviewRepo.KeepReview(ctx, r.now(), issues.ToolPrefix, round.PR, round.Reviewer, output, &round.Post, github.Scope{
		// KeepReview recovers pending or submitted reviews by attempt marker.
		Save: func(ctx context.Context) error {
			delayRefusedPost(&round.Post.Create, r.now())
			return saveReview(ctx, r.store, key, row, *round, "")
		},
		Checkpointed: func(_ context.Context, _, marker string) (int64, time.Time, bool, error) {
			for _, other := range rounds {
				if github.ReviewKey(other.PR, other.Reviewer) == marker && other.Post.Create.ObjectID != 0 {
					return other.Post.Create.ObjectID, other.Post.Create.IntentAt, true, nil
				}
			}
			return 0, time.Time{}, false, nil
		},
		Retired: func(ctx context.Context, _, _ string, id int64, delay time.Duration) error {
			return r.store.RecordEvent(ctx, key, fmt.Sprintf("stray review %d retired %s after intent", id, delay))
		},
	})
}

func (r reviewController) watchReviews(ctx context.Context, key controlplane.Key, pr int) (time.Duration, error) {
	rounds, err := itemReviews(ctx, r.store, key)
	if err != nil {
		return 0, err
	}
	var after time.Duration
	for _, rv := range rounds {
		if rv.PR != pr || !rv.Post.Create.Watching(r.now()) {
			continue
		}
		finder, err := r.store.Attempt(ctx, rv.Reviewer)
		if err != nil {
			return 0, err
		}
		found, err := readReviewer(finder)
		if err != nil {
			return 0, err
		}
		var checked checkerResult
		if rv.Checker != "" {
			a, err := r.store.Attempt(ctx, rv.Checker)
			if err != nil {
				return 0, err
			}
			checked, err = readChecker(a, len(found.Findings))
			if err != nil {
				return 0, err
			}
		}
		_, row, err := loadReview(ctx, r.store, key, rv.Generation)
		if err != nil {
			return 0, err
		}
		progress, err := r.keepReviewPost(ctx, key, &row, &rv, judgedOutput(rv, found, checked))
		if err != nil {
			return progress.After, err
		}
		if progress.After > 0 && (after == 0 || progress.After < after) {
			after = progress.After
		}
	}
	return after, nil
}

// reviewAddedLines uses the shared unified-diff parser. Missing patches and
// truncated hunks cannot establish that a finding is off added lines.
func reviewAddedLines(patch string) (map[string]map[int]bool, bool) {
	if strings.HasPrefix(patch, "Comparison incomplete") {
		return nil, false
	}
	files := 0
	for line, inHunk := range gitdiff.PatchLines(patch) {
		if !inHunk && strings.HasPrefix(line, "diff --git ") {
			files++
		}
	}
	added := make(map[string]map[int]bool)
	for hunk := range gitdiff.Hunks(patch) {
		if hunk.New.Path == "" || hunk.New.Line < 0 {
			return nil, false
		}
		lines := added[hunk.New.Path]
		if lines == nil {
			lines = make(map[int]bool)
			added[hunk.New.Path] = lines
		}
		newLine, oldCount := hunk.New.Line, 0
		for _, line := range hunk.Lines {
			switch line[0] {
			case '+':
				lines[newLine] = true
				newLine++
			case ' ':
				newLine++
				oldCount++
			case '-':
				oldCount++
			}
		}
		if newLine-hunk.New.Line != hunk.New.Lines || oldCount != hunk.Old.Lines {
			return nil, false
		}
	}
	return added, len(added) == files && (files != 0 || patch == "")
}

func (r reviewController) applyRecheck(ctx context.Context, key controlplane.Key, item itemRecord, a controlplane.AttemptRecord) (time.Duration, error) {
	cfg, _, _ := r.store.Target()
	f, err := r.observe(ctx, key, item, cfg, false)
	if err != nil {
		return 0, err
	}
	if f.PR != nil && f.PR.Number == a.ReviewInput.PR && f.PR.Head == a.StartHead && !f.Unclassified {
		// Evaluate the validated result as applied before settling it. The check
		// uses the same identity on retries, and settlement exposes the carried
		// verdict to the WorkItem only after the check has been kept.
		for i := range f.Attempts {
			if f.Attempts[i].ID == a.ID {
				f.Attempts[i].State = measures.StateSettled
				f.Attempts[i].Settlement = measures.SettlementApplied
			}
		}
		if rv := carriedReview(f, a.StartHead); rv != nil {
			head, row, err := loadReviewHead(ctx, r.store, key, a.StartHead)
			if err != nil {
				return 0, err
			}
			progress, err := r.keepReviewCheck(ctx, key, a.StartHead, f.Risky, rv, &head, &row)
			if err != nil || !progress.Done {
				return progress.After, err
			}
		}
	}
	_, err = r.settle(ctx, a.ID)
	return interval, err
}
