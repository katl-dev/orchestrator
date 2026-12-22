package workitem

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
)

func (r reviewController) mergedReview(ctx context.Context, key controlplane.Key, pr github.PR) (*Review, error) {
	rounds, err := itemReviews(ctx, r.store, key)
	if err != nil {
		return nil, err
	}
	attempts, err := r.store.WorkItemAttempts(ctx, key.ID)
	if err != nil {
		return nil, err
	}
	// The item can have entered a new plan cycle after this PR merged. Resolve
	// the merged head from its own recorded review or re-check, not that plan.
	var last *Review
	var generation int64
	for _, rv := range rounds {
		if rv.PR == pr.Number && rv.Head == pr.HeadOID && rv.Generation > generation {
			copy := rv
			last, generation = &copy, rv.Generation
		}
	}
	for _, a := range attempts {
		if a.Role != rechecker || a.StartHead != pr.HeadOID || a.ReviewInput == nil || a.ReviewInput.PR != pr.Number ||
			a.State != measures.StateSettled || a.Settlement != measures.SettlementApplied || a.Outcome != measures.OutcomeDone || a.Generation <= generation {
			continue
		}
		f := Facts{
			PR: &PRFact{Number: pr.Number, Head: pr.HeadOID}, Reviews: rounds, Attempts: attempts,
			Plans: []Plan{{Generation: a.ReviewInput.Plan}}, Risky: a.ReviewInput.Risky,
		}
		last, generation = carriedReview(f, pr.HeadOID), a.Generation
	}
	return last, nil
}

func (r reviewController) keepMergedReviewCheck(ctx context.Context, key controlplane.Key, pr github.PR) (time.Duration, error) {
	step := fmt.Sprintf("review-check:%d", pr.Number)
	done, err := r.store.StepRecorded(ctx, key, step)
	if err != nil || done {
		return 0, err
	}
	rv, err := r.mergedReview(ctx, key, pr)
	if err != nil || rv == nil {
		return 0, err
	}
	head, row, err := loadReviewHead(ctx, r.store, key, pr.HeadOID)
	if err != nil || row.Revision == 0 {
		return 0, err
	}
	progress, err := r.keepReviewCheck(ctx, key, pr.HeadOID, rv.Risky, rv, &head, &row)
	if err != nil || !progress.Done {
		return progress.After, err
	}
	if progress.After != 0 {
		return progress.After, nil
	}
	// The concluded check has no more state changes once its PR has merged.
	_, err = r.store.RecordEventOnce(ctx, key, step, "merged head review check concluded")
	return 0, err
}

func (r reviewController) fileReviewFollowups(ctx context.Context, key controlplane.Key, item itemRecord, pr github.PR) (time.Duration, error) {
	step := fmt.Sprintf("followups:%d", pr.Number)
	done, err := r.store.StepRecorded(ctx, key, step)
	if err != nil || done {
		return 0, err
	}
	rv, err := r.mergedReview(ctx, key, pr)
	if err != nil {
		return 0, err
	}
	var drafts []filing.Draft
	cfg, _, _ := r.store.Target()
	if rv != nil && rv.Reviewer != "" {
		attempt, err := r.store.Attempt(ctx, rv.Reviewer)
		if err != nil {
			return 0, err
		}
		found, err := readReviewer(attempt)
		if err != nil {
			return 0, err
		}
		if rv.Verdict == review.Approve && found.OpenDecision != "" {
			draft, err := renderReviewDecisionDraft(cfg.Intake, *rv, found.OpenDecision)
			if err != nil {
				return 0, err
			}
			drafts = append(drafts, draft)
		}
		if rv.Checker != "" {
			checked, err := r.store.Attempt(ctx, rv.Checker)
			if err != nil {
				return 0, err
			}
			result, err := readChecker(checked, len(found.Findings))
			if err != nil {
				return 0, err
			}
			sites := make(map[int][]resultSite)
			for _, check := range result.Checks {
				n, _ := strconv.Atoi(check.Finding)
				sites[n] = check.Confirmed
			}
			for i, d := range rv.Decisions {
				if d.Disposition != review.FollowUp && d.Disposition != review.ArchitectureFollowUp {
					continue
				}
				draft, err := renderReviewDraft(cfg.Intake, rv.Generation, i, found.Findings[i], sites[i+1])
				if err != nil {
					return 0, err
				}
				drafts = append(drafts, draft)
			}
		}
	}
	if len(drafts) > 0 {
		if r.filer == nil {
			return interval, nil
		}
		result, after, err := r.filer.File(ctx, filing.Batch{Source: pr.Number, Home: item.Issue, Drafts: drafts})
		if err != nil || result.State != filing.Filed || after != 0 {
			return after, err
		}
	}
	// The filing keys identify repeats even before the step commits.
	_, err = r.store.RecordEventOnce(ctx, key, step, "review follow-ups filed")
	return 0, err
}

func renderReviewDraft(cfg issues.Config, generation int64, i int, f findingResult, sites []resultSite) (filing.Draft, error) {
	finding := f.FollowupFinding
	finding.Elsewhere = sites
	title, body, err := finding.Render(cfg.RequiredSection)
	if err != nil {
		return filing.Draft{}, err
	}
	return filing.Draft{
		Key: fmt.Sprintf("review-%d-%d", generation, i+1), Title: title,
		Body: body, Kind: "task", Defect: f.Question != string(review.QuestionStructure),
	}, nil
}

func renderReviewDecisionDraft(cfg issues.Config, rv Review, decision string) (filing.Draft, error) {
	title, err := field.NewLine(fmt.Sprintf("Decide the open review question on PR #%d", rv.PR), field.LineCap)
	if err != nil {
		return filing.Draft{}, err
	}
	const criterion = "The design records the decision on the question below and the rationale for it."
	acceptance := issues.RequiredSectionLine(cfg.RequiredSection, criterion)
	if acceptance == "" {
		acceptance = criterion
	}
	header := fmt.Sprintf("%s\n\nOpen decision from the review of PR #%d.\n\n", acceptance, rv.PR)
	body, err := field.NewProse(header+decision, field.ProseCap)
	if err != nil {
		header += "Excerpt (the review holds the full question).\n\n"
		body, err = field.NewProse(header+field.PrefixBytes(decision, max(0, field.ProseCap-len(header))), field.ProseCap)
		if err != nil {
			return filing.Draft{}, err
		}
	}
	return filing.Draft{
		Key: fmt.Sprintf("review-%d-decision", rv.Generation), Title: title, Body: body, Kind: "design",
	}, nil
}
