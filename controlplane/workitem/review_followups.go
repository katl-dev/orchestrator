package workitem

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/target"
)

func (r reviewController) stepReviewFollowups(ctx context.Context, key controlplane.Key, issue int, cfg target.Config, attempts []controlplane.AttemptRecord) (time.Duration, error) {
	rounds, err := itemReviews(ctx, r.store, key)
	if err != nil {
		return 0, err
	}
	// Review rows still identify the PRs after WorkItem has observed closure.
	seen := make(map[int]bool)
	var after time.Duration
	var filingErr error
	for _, rv := range rounds {
		if rv.PR == 0 || seen[rv.PR] {
			continue
		}
		seen[rv.PR] = true
		next, err := r.fileReviewFollowups(ctx, key, rv.PR, issue, cfg, rounds, attempts)
		after = controlplane.Sooner(after, next)
		if errors.Is(err, controlplane.ErrConflict) {
			// Queue-removal filing can advance the same PR's Filing row.
			r.store.Requeue(key)
		} else if err != nil {
			filingErr = errors.Join(filingErr, fmt.Errorf("file review follow-ups for #%d: %w", rv.PR, err))
		}
	}
	return after, filingErr
}

func (r reviewController) fileReviewFollowups(ctx context.Context, key controlplane.Key, number, issue int, cfg target.Config, rounds []Review, attempts []controlplane.AttemptRecord) (time.Duration, error) {
	step := fmt.Sprintf("followups:%d", number)
	done, err := r.store.StepRecorded(ctx, key, step)
	if err != nil || done {
		return 0, err
	}
	pr, err := r.issues.PR(ctx, number)
	if errors.Is(err, github.ErrNotFound) {
		return 0, nil
	}
	if err != nil || !pr.Merged && pr.State != "MERGED" {
		return 0, err
	}
	// A checker can finish after a manual merge and record a newer round.
	if slices.ContainsFunc(attempts, func(a controlplane.AttemptRecord) bool {
		return isReviewRole(a.Role) && busy(a) && a.BriefPR == number && a.BriefPRHead == pr.HeadOID
	}) {
		return 0, nil
	}
	rv, err := mergedReview(pr, rounds)
	if err != nil {
		return 0, err
	}
	drafts, err := reviewDrafts(cfg, rv, attempts)
	if err != nil {
		return 0, err
	}
	cause := fmt.Sprintf("no review follow-ups for #%d", number)
	if len(drafts) > 0 {
		if r.filer == nil {
			return 0, errors.New("review follow-up filing is unavailable")
		}
		// The stable draft keys and PR origin marker detect repeats before
		// this step is recorded, including a create whose response was lost.
		result, after, err := r.filer.File(ctx, filing.Batch{Source: number, Home: issue, Drafts: drafts})
		switch {
		case err != nil:
			return after, err
		case result.State == filing.Refused:
			cause = fmt.Sprintf("review follow-up filing refused for #%d", number)
		case result.State == filing.Filed && after == 0:
			cause = fmt.Sprintf("review follow-ups filed for #%d", number)
		default:
			return after, nil
		}
	}
	_, err = r.store.RecordEventOnce(ctx, key, step, cause)
	return 0, err
}

func mergedReview(pr github.PR, rounds []Review) (Review, error) {
	// The plan and risk class may have changed since the merged head was judged.
	var last Review
	for _, rv := range rounds {
		if rv.PR == pr.Number && rv.Head == pr.HeadOID && rv.Generation > last.Generation {
			last = rv
		}
	}
	if last.CarriedFrom != 0 {
		i := slices.IndexFunc(rounds, func(rv Review) bool {
			return rv.PR == pr.Number && rv.Generation == last.CarriedFrom
		})
		if i < 0 {
			return Review{}, fmt.Errorf("review %d is missing source review %d", last.Generation, last.CarriedFrom)
		}
		last = rounds[i]
	}
	return last, nil
}

func reviewDrafts(cfg target.Config, rv Review, attempts []controlplane.AttemptRecord) ([]filing.Draft, error) {
	if rv.Reviewer == "" {
		return nil, nil
	}
	found, checks, err := recordedReviewResults(rv, attempts)
	if err != nil {
		return nil, err
	}
	var drafts []filing.Draft
	for i, disposition := range rv.Dispositions {
		if disposition != review.FollowUp && disposition != review.ArchitectureFollowUp || checks[i].Holds == "no" {
			continue
		}
		drafts = append(drafts, renderReviewDraft(cfg, rv.Generation, i+1, found.Findings[i].verified(checks[i], disposition)))
	}
	if rv.Verdict == review.Approve && found.OpenDecision != "" {
		drafts = append(drafts, renderReviewDecision(cfg, rv.Generation, found.OpenDecision))
	}
	return drafts, nil
}

// Deliberate duplication: findingDraft in kindling/internal/control/review.go
// also builds drafts from verified findings. Join them once the control plane
// renders grouped findings (#583).
func renderReviewDraft(cfg target.Config, generation int64, number int, f findingResult) filing.Draft {
	var sites []string
	for _, at := range siteLocations(append([]resultSite{f.At}, f.Elsewhere...)) {
		sites = append(sites, github.RenderLocation(at))
	}
	criterion := fmt.Sprintf("**%s:** %s", cfg.Intake.RequiredSection, f.DoneWhen)
	priority := cfg.Priority.FoundWorkOption()
	if second := cfg.Priority.Option(2); f.Disposition == review.ArchitectureFollowUp && second != "" {
		priority = second
	}
	return filing.Draft{
		Key: fmt.Sprintf("review-%d-finding-%d", generation, number), Title: reviewLine(f.Title),
		Body: reviewDraftBody(criterion, "\n\nSites: "+strings.Join(sites, ", "), f.Effect, f.Evidence),
		Kind: "task", Defect: f.Question == string(review.Defect), Priority: priority,
	}
}

func renderReviewDecision(cfg target.Config, generation int64, decision string) filing.Draft {
	const titlePrefix = "Decide: "
	title := titlePrefix + reviewDraftExcerpt(strings.Join(strings.Fields(decision), " "), field.LineCap-len(titlePrefix))
	criterion := fmt.Sprintf("**%s:** A design records the decision and its reason.", cfg.Intake.RequiredSection)
	return filing.Draft{
		Key: fmt.Sprintf("review-%d-decision", generation), Title: reviewLine(title),
		Body: reviewDraftBody(criterion, "", decision), Kind: "design", Priority: cfg.Priority.FoundWorkOption(),
	}
}

func reviewDraftBody(criterion, sites string, prose ...string) field.Prose {
	// Reserve the acceptance section and its sites before excerpting evidence.
	criterion = field.Neutralise(criterion)
	sites = reviewDraftExcerpt(field.Neutralise(sites), field.ProseCap-len(criterion))
	var body strings.Builder
	const separator = "\n\n"
	budget := (field.ProseCap - len(criterion) - len(sites)) / len(prose)
	for _, value := range prose {
		quote := "> " + strings.ReplaceAll(field.Neutralise(strings.TrimSpace(value)), "\n", "\n> ")
		if budget > len("> …")+len(separator) {
			body.WriteString(reviewDraftExcerpt(quote, budget-len(separator)))
			body.WriteString(separator)
		}
	}
	body.WriteString(criterion)
	body.WriteString(sites)
	return reviewProse(body.String())
}

func reviewDraftExcerpt(text string, limit int) string {
	const ellipsis = "…"
	if len(text) <= limit {
		return text
	}
	if limit < len(ellipsis) {
		return ""
	}
	return strings.TrimRight(evidencePrefix(text, limit-len(ellipsis)), " \t\n") + ellipsis
}
