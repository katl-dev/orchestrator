package control

import (
	"context"
	"fmt"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
)

func (s *Kindling) considerPlanningTrial(ctx context.Context, o *observe.Observation, act decide.Action, doc issue.Document, hasPR bool) error {
	if !o.Trial.State.Enrolling() || o.Trial.Decision != nil {
		return nil
	}
	if act.Kind == decide.ActWait || act.Kind == decide.ActNone {
		return nil
	}
	cfg := s.config()
	source, exclusion, ok := trialCandidate(*o, act, doc, hasPR, cfg)
	if !ok {
		return nil
	}

	var siteExclusion string
	if exclusion == "" {
		var err error
		siteExclusion, err = s.trialSiteExclusion(ctx, source.Origin.At, cfg.Risk.Paths)
		if err != nil {
			// An unread site leaves no trial decision, and the failed pass holds dispatch.
			return err
		}
	}

	// Recheck durable evidence and work against the document in the assignment
	// transaction. A later pass can check a site that this pass did not read.
	trial, err := s.store.DecidePlanningTrial(o.Issue.Number, time.Now, nil, func(current issue.Document) (issue.FiledReviewFollowUp, string, bool) {
		candidate, reason, decided := trialCandidate(*o, act, current, hasPR, cfg)
		if decided && reason == "" {
			if exclusion != "" || candidate.Origin.At != source.Origin.At {
				return candidate, "", false
			}
			reason = siteExclusion
		}
		return candidate, reason, decided
	})
	o.Trial = trial
	return err
}

// trialCandidate distinguishes a permanent exclusion from a candidate that
// merely waits for the ordinary initial plan action.
func trialCandidate(o observe.Observation, act decide.Action, doc issue.Document, hasPR bool, cfg *config.Config) (source issue.FiledReviewFollowUp, reason string, decideNow bool) {
	if len(doc.FiledReviewFollowUps) == 0 {
		return source, "", false
	}
	source, reason = trialSource(doc.FiledReviewFollowUps)
	if reason != "" {
		return source, reason, true
	}
	_, judgeEnabled := cfg.Roles[config.RoleRiskJudge]
	switch {
	case filing.Revision(o.Issue.Title, o.Issue.Body) != source.Revision:
		reason = "changed-revision"
	case cfg.Risk.Label != "" && o.Issue.HasLabel(cfg.Risk.Label):
		reason = "risk-label"
	case o.Issue.HasLabel(issue.LabelNoPlan) || o.AuthorRole() != config.RoleImplementer:
		reason = "explicit-route"
	case !judgeEnabled:
		reason = "risk-judge-disabled"
	case len(doc.Ledger.Attempts) != 0 || len(doc.Running) != 0 || doc.Suspended != nil:
		reason = "prior-attempt"
	case len(doc.Plans) != 0:
		reason = "prior-plan"
	case hasPR || len(doc.PullRequests) != 0:
		reason = "prior-pr"
	case o.BranchHead != "" || doc.Push != nil:
		reason = "prior-branch"
	}
	return source, reason, reason != "" || act.Kind == decide.ActPlan && act.InitialPlan
}

func trialSource(records []issue.FiledReviewFollowUp) (issue.FiledReviewFollowUp, string) {
	// Later matches can add records to an issue created by an eligible source.
	// Count the first filing's exclusion only when none proves creation.
	firstReason := ""
	for i, source := range records {
		reason := source.Exclusion
		if reason == "" {
			reason = source.Origin.Exclusion
		}
		if reason == "" {
			origin := source.Origin
			switch {
			case source.SourcePR <= 0 || source.Key == "" || source.Revision.Title == "" || source.Revision.Body == "" ||
				origin.Head == "" || origin.Round <= 0 || origin.Finding <= 0 || origin.At.Path == "" || origin.At.Line <= 0:
				reason = "missing-review-provenance"
			default:
				return source, ""
			}
		}
		if i == 0 {
			firstReason = reason
		}
	}
	return records[0], firstReason
}

const trialSiteTimeout = 15 * time.Second

func (s *Kindling) trialSiteExclusion(ctx context.Context, at ledger.Location, paths []string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, trialSiteTimeout)
	defer cancel()
	if err := s.ws.Sync(ctx); err != nil {
		return "", fmt.Errorf("fetch default branch for planning trial: %w", err)
	}
	ref := s.id.defaultRef()
	base, err := s.ws.Git(ctx, s.ws.Mirror(), nil, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve default branch %s for planning trial: %w", ref, err)
	}
	lines, found, err := s.ws.BlobLines(ctx, base, at.Path)
	if err != nil {
		return "", fmt.Errorf("read planning trial site %s:%d: %w", at.Path, at.Line, err)
	}
	if !found || at.Line > len(lines) {
		return "site-missing", nil
	}
	risky, err := s.ws.TreePathMatches(ctx, base, at.Path, paths)
	if err != nil {
		return "", fmt.Errorf("match planning trial site %s against risk paths: %w", at.Path, err)
	}
	if risky {
		return "risk-path", nil
	}
	return "", nil
}
