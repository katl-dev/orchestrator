// Package triagepr owns the pull request a triage decision was made about:
// whether it is still the one triage saw, and closing it and deleting its
// branch. It leaves which decisions keep or close a pull request to its caller.
package triagepr

import (
	"context"
	"fmt"

	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// GitHub is the calls that read and close a pull request.
type GitHub interface {
	Observe(ctx context.Context, n int, branch string) (github.Observation, error)
	PR(ctx context.Context, n int) (*github.PR, error)
	OpenPRs(ctx context.Context) ([]github.PR, error)
	ClosePR(ctx context.Context, n int) error
}

// Git is the branch operations that delete a closed pull request's branch.
type Git interface {
	Sync(ctx context.Context) error
	Mirror() string
	Push(ctx context.Context, dir, branch, expected, head string) error
}

// Publisher publishes the explanation a closure records.
type Publisher interface {
	Record(ctx context.Context, n int, edit func(*issue.Document)) error
}

// Guard checks and disposes of the pull request. All its fields are required.
type Guard struct {
	GitHub    GitHub
	Git       Git
	Publisher Publisher
}

// Check returns the pull request the target names, or a filing.Refusal when it
// or its head is no longer what triage saw. With closing, the branch must also
// still be safe to delete.
func (g *Guard) Check(ctx context.Context, n int, observedPR *github.PR, head string, target *ledger.TriageTarget, closing bool) (*github.PR, error) {
	refuse := filing.Refusal("The pull request or its head changed after triage.")
	if observedPR != nil && (observedPR.Number != target.PR || observedPR.Head.SHA != target.Head) {
		return nil, refuse
	}
	if target.PR == 0 {
		return nil, nil
	}
	pr, err := g.GitHub.PR(ctx, target.PR)
	if github.IsNotFound(err) {
		return nil, refuse
	}
	if err != nil {
		return nil, err
	}
	if pr == nil || target.Head == "" || pr.Merged || pr.Head.SHA != target.Head ||
		(pr.State != "open" && (!closing || pr.State != "closed")) {
		return nil, refuse
	}
	if offer := target.ReviewReplacement; offer != nil {
		if !pr.HeadIn(offer.Repository) || pr.Head.Ref != issue.BranchName(n) || pr.Base.Ref != offer.Source.Target {
			return nil, refuse
		}
	}
	if closing {
		if head != "" && head != target.Head {
			return nil, filing.Refusal("The branch points to a different head than the one shown to triage.")
		}
		if err := g.checkStackBase(ctx, n, target.PR); err != nil {
			return nil, err
		}
	}
	return pr, nil
}

// Dispose closes the pull request of the triage decision a and deletes its
// branch.
func (g *Guard) Dispose(ctx context.Context, n int, a *ledger.Attempt, explanation string) error {
	target := a.TriageTarget
	branch := issue.BranchName(n)
	v, err := g.GitHub.Observe(ctx, n, branch)
	if err != nil {
		return err
	}
	pr, err := g.Check(ctx, n, v.PR, v.BranchHead, target, true)
	if err != nil {
		return err
	}
	if err := checkDisposalSource(v.Issue, pr, target); err != nil {
		return err
	}
	marker, err := issue.EncodeMarker(issue.KindPRClose, a.Started)
	if err != nil {
		return err
	}
	if err := g.Publisher.Record(ctx, n, func(d *issue.Document) {
		d.EditPR(target.PR, func(p *issue.PullRequestRecords) {
			issue.AddRecord(&p.ReplanClosures, a.Started, target.PR, marker, explanation)
		})
	}); err != nil {
		return err
	}
	// A retry reads a closed PR and skips the close, even if the first
	// response was lost. Confirm closure before touching its branch.
	if pr.State == "open" {
		// Publishing the explanation can take several requests. Check the
		// head and stack again immediately before the close.
		v, err := g.GitHub.Observe(ctx, n, branch)
		if err != nil {
			return err
		}
		pr, err := g.Check(ctx, n, v.PR, v.BranchHead, target, true)
		if err != nil {
			return err
		}
		if err := checkDisposalSource(v.Issue, pr, target); err != nil {
			return err
		}
		if pr.State == "open" {
			if err := g.GitHub.ClosePR(ctx, target.PR); err != nil {
				return err
			}
		}
	}
	pr, err = g.GitHub.PR(ctx, target.PR)
	if err != nil {
		return err
	}
	if pr.Merged || pr.Head.SHA != target.Head {
		return filing.Refusal("The pull request merged or changed before its closure could be confirmed.")
	}
	if pr.State != "closed" {
		return fmt.Errorf("PR #%d is not yet closed", target.PR)
	}

	v, err = g.GitHub.Observe(ctx, n, branch)
	if err != nil {
		return err
	}
	if v.PR != nil && (v.PR.State == "open" || v.PR.Merged) {
		return filing.Refusal("An open pull request appeared on the branch before deletion.")
	}
	if err := checkDisposalSource(v.Issue, pr, target); err != nil {
		return err
	}
	switch v.BranchHead {
	case "":
		return nil
	case target.Head:
		if err := g.checkStackBase(ctx, n, target.PR); err != nil {
			return err
		}
		if err := g.Git.Sync(ctx); err != nil {
			return err
		}
		// The lease binds deletion to the recorded head even if the ref
		// changes between observation and push.
		if err := g.Git.Push(ctx, g.Git.Mirror(), branch, target.Head, ""); err != nil {
			return err
		}
	default:
		return filing.Refusal("The branch changed before deletion.")
	}
	v, err = g.GitHub.Observe(ctx, n, branch)
	if err == nil && v.BranchHead != "" {
		err = fmt.Errorf("branch %s is not yet absent", branch)
	}
	return err
}

func checkDisposalSource(source github.Issue, pr *github.PR, target *ledger.TriageTarget) error {
	if target.ReviewReplacement == nil {
		return nil
	}
	if issue.Held(source, pr) {
		return filing.ErrReplacementHeld
	}
	if source.State != "open" || issue.ClosureScope(source) != target.SourceScope {
		return filing.Refusal("The source scope or state changed during pull request disposal.")
	}
	return nil
}

func (g *Guard) checkStackBase(ctx context.Context, n, pr int) error {
	open, err := g.GitHub.OpenPRs(ctx)
	if err != nil {
		return err
	}
	for _, p := range open {
		if p.Number != pr && p.Base.Ref == issue.BranchName(n) {
			return filing.Refusal(fmt.Sprintf("Open PR #%d still uses the issue's branch as its base. Restack it before continuing.", p.Number))
		}
	}
	return nil
}
