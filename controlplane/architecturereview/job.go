// Package architecturereview prepares architecture judgments and files their
// spread corrections.
package architecturereview

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/sandboxlayout"
	"github.com/katl-dev/orchestrator/target"
)

// IssueAdmission supplies the admitted open-issue text used to score coverage.
type IssueAdmission interface {
	ListedMaterial(context.Context, map[int]github.Issue, string, []admission.ListedPR) (map[int]admission.Material, error)
}

// Prepare attaches one measured review to an ordinary role demand. The
// caller supplies the pinned measurement, source issue and any separate
// duplicate evidence already admitted for a head. False means no profile
// currently has budget for the role.
func Prepare(ctx context.Context, job controlplane.Job, evidence spread.ReviewEvidence, author *string, source int,
	open []github.Issue, cfg target.Config, admit IssueAdmission, profiles *budget.Budget,
) (controlplane.Job, bool, error) {
	if job.StartHead == "" || job.StartHead != evidence.End || job.WritesBranch {
		return controlplane.Job{}, false, errors.New("architecture review requires the pinned read-only checkout")
	}
	mode := "head"
	if evidence.Head == nil {
		author = nil
		mode = "window"
	}
	profile, ok := profiles.Choose(roles.ArchitectureRole, 0, author, "")
	if !ok {
		return controlplane.Job{}, false, nil
	}
	eligible := make(map[int]github.Issue)
	for _, issue := range open {
		if issue.Number > 0 && issue.Number != source && filing.MayCoverSpread(cfg, issue) {
			eligible[issue.Number] = issue
		}
	}
	corpus := make(map[int]issues.Text)
	if len(eligible) != 0 {
		material, err := admit.ListedMaterial(ctx, eligible, cfg.Work.ReadyLabel, nil)
		if err != nil {
			return controlplane.Job{}, false, err
		}
		for number, text := range material {
			if _, offered := eligible[number]; offered && text.Admitted {
				corpus[number] = issues.Text{Title: text.Title.String(), Body: text.Body.String()}
			}
		}
	}
	evidence.Settings = cfg.Spread
	data, validation, err := evidence.Render(corpus, cmp.Or(cfg.Intake.MatchFloor, issues.MatchFloor))
	if err != nil {
		return controlplane.Job{}, false, err
	}
	job.Role, job.Profile, job.Rates = roles.ArchitectureRole, profile.String(), profiles.Rates(profile)
	job.Slots = map[string]int{"agent": 1}
	job.ResultContext = &controlplane.ResultContext{Architecture: validation, RequiredSection: cfg.Intake.RequiredSection}
	job.Brief = fmt.Sprintf("Architecture review of a %s at %s.\n\n%s", mode, job.StartHead, job.Brief)
	if len(data) != 0 {
		job.Files = maps.Clone(job.Files)
		if job.Files == nil {
			job.Files = make(map[string][]byte)
		}
		if _, exists := job.Files[spread.ReviewEvidenceFile]; exists {
			return controlplane.Job{}, false, errors.New("architecture job already carries a spread evidence file")
		}
		job.Files[spread.ReviewEvidenceFile] = data
		job.Brief += fmt.Sprintf("\nRead the numbered spread evidence at %s/%s.\n", sandboxlayout.OutDir, spread.ReviewEvidenceFile)
		// Citation identifiers must continue to match the entire file.
		job.WholeFiles = append(slices.Clone(job.WholeFiles), spread.ReviewEvidenceFile)
	}
	return job, true, nil
}
