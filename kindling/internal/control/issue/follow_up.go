package issue

import (
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// ReviewFollowUps returns the drafts of the follow-up findings of the last
// review of the pull request's head, in finding order, and none when no review
// is of that head. An earlier head's review is not filed, because what it asked
// for may already be in the change.
func (o Snapshot) ReviewFollowUps() []Draft {
	for i := len(o.Reviews) - 1; i >= 0; i-- {
		r := o.Reviews[i]
		if r.Head != o.PR.Head.SHA {
			continue
		}
		var drafts []Draft
		for j, f := range r.Findings {
			if !f.FilesFollowUp() {
				continue
			}
			d := *f.Draft
			d.ReviewOrigin = &ReviewFollowUpOrigin{
				Head:      r.Head,
				Round:     i + 1,
				Finding:   j + 1,
				At:        f.Location,
				Exclusion: reviewFollowUpExclusion(r, f),
			}
			if f.DraftEvidence != nil {
				d.ReviewOrigin.CoveredSites = f.DraftEvidence.CoveredSites
			}
			sites := map[ledger.Location]bool{f.Location: true}
			for _, site := range d.ReviewOrigin.CoveredSites {
				sites[site] = true
			}
			if f.Verified != nil {
				for _, site := range f.Verified.Elsewhere {
					sites[site] = true
				}
			}
			d.ReviewOrigin.AdditionalSites = len(sites) - 1
			drafts = append(drafts, d)
		}
		return drafts
	}
	return nil
}

func reviewFollowUpExclusion(r Review, f Finding) string {
	switch {
	case r.Risky || r.ReviewerRole == config.RoleRiskyReviewer:
		return "risky-review"
	case r.ReviewerRole == "" || r.Head == "" || f.DraftEvidence == nil || f.Verified == nil || f.Path == "" || f.Line <= 0:
		return "missing-review-provenance"
	case r.ReviewerRole != config.RoleReviewer:
		return "non-ordinary-review"
	case f.DraftEvidence.Members != 1:
		return "grouped-findings"
	case f.Disposition == reviewpolicy.ArchitectureFollowUp:
		return "architectural-finding"
	case f.Capped:
		return "capped-blocker"
	case f.Disposition != reviewpolicy.FollowUp:
		return "non-follow-up-disposition"
	case len(f.DraftEvidence.CoveredSites) > 0:
		return "covered-findings"
	case len(f.Verified.Elsewhere) > 0:
		return "additional-sites"
	default:
		return f.DraftEvidence.Exclusion
	}
}
