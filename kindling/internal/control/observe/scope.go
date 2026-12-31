package observe

import (
	"context"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// ScopeEvidence reads the charges for the open PR seen by the diagnosis.
func (rd *Reader) ScopeEvidence(ctx context.Context, o issue.Snapshot) (*ledger.ScopeEvidence, error) {
	source := o.DiagnosisScopeSource()
	if source.PR == 0 {
		return nil, nil
	}
	doc, err := rd.Store.Load(o.Issue.Number)
	if err != nil {
		return nil, err
	}
	return rd.scopeEvidence(ctx, o, doc, source), nil
}

// RevisionDiff reads the patch through the workspace's read-only diff path.
func (rd *Reader) RevisionDiff(ctx context.Context, dir, base, head string) (string, error) {
	return rd.Git.RevisionDiff(ctx, dir, base, head)
}

// CheckDiagnosisSource verifies the live source before admitting diagnosis.
func (rd *Reader) CheckDiagnosisSource(ctx context.Context, n int, source ledger.ScopeSource) error {
	live, err := rd.GitHub.Observe(ctx, n, issue.BranchName(n))
	if err != nil {
		return err
	}
	if !issue.MatchesLiveDiagnosisSource(live, source) {
		return issue.ErrDiagnosisReobserve
	}
	return nil
}

func checkedScopeFindings(r issue.Review) []issues.ScopeFinding {
	var findings []issues.ScopeFinding
	for _, f := range r.Findings {
		provenance := issues.ProvenanceUnknown
		if f.Carries > 0 {
			provenance = issues.FindingCarried
		} else if f.Number > 0 && f.Verified != nil {
			provenance = issues.FindingNew
		}
		findings = append(findings, issues.ScopeFinding{ID: r.ScopeFindingID(f), Disposition: f.Disposition, Provenance: provenance})
	}
	return findings
}

func (rd *Reader) scopeEvidence(ctx context.Context, o issue.Snapshot, doc issue.Document, source ledger.ScopeSource) *ledger.ScopeEvidence {
	e := &ledger.ScopeEvidence{Source: source}
	e.Observations.ReviewCharges, e.Observations.TotalCharges = doc.ScopeCharges()
	rounds, _ := o.Ledger.RejectionRounds(o.PlanScope(), o.AuthorRole(), source.PR)
	byAttempt := make(map[time.Time]issue.Review)
	for _, r := range o.Reviews {
		if !r.Started.IsZero() && r.Carried == nil && r.MatchesRequirement(o.Ledger) && r.PlanStarted.Equal(o.PlanScope()) {
			byAttempt[r.Started.UTC()] = r
		}
	}
	addChecked := func(findings []issues.ScopeFinding) {
		for _, f := range findings {
			if f.ID != "" && f.Disposition == reviewpolicy.Block && f.Provenance != issues.ProvenanceUnknown &&
				!slices.Contains(e.Checked, f.ID) {
				e.Checked = append(e.Checked, f.ID)
			}
		}
	}
	for _, a := range rounds {
		round := ledger.ScopeRejection{Review: a.Started, Head: a.Head}
		if r, ok := byAttempt[a.Started.UTC()]; ok && r.Head == a.Head && r.Verdict == a.Outcome {
			round.Known = true
			round.Findings = checkedScopeFindings(r)
			addChecked(round.Findings)
		}
		e.Rejections = append(e.Rejections, round)
	}
	if r := o.ScopeReview(); r != nil {
		addChecked(checkedScopeFindings(*r))
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	base, files, lines, err := rd.Git.ChangeCounts(ctx, o.DiffBase(rd.DefaultRef()), source.Head)
	if err == nil {
		e.Base = base
		e.Observations.Files, e.Observations.ChangedLines = &files, &lines
	}
	return e
}

// ReplacementDiff admits the PR as a whole before exposing its pinned patch.
func (rd *Reader) ReplacementDiff(ctx context.Context, dir string, n int, evidence *ledger.ScopeEvidence) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	source := evidence.Source
	if err := rd.CheckDiagnosisSource(ctx, n, source); err != nil {
		return "", err
	}
	pr, err := rd.GitHub.Issue(ctx, source.PR)
	if github.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if pr.PullRequest == nil || !rd.Trusts(pr.User.Login) || !rd.Git.HasCommit(ctx, source.Head) {
		return "", nil
	}
	return rd.RevisionDiff(ctx, dir, evidence.Base, source.Head)
}
