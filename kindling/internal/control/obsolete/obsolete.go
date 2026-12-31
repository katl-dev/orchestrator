// Package obsolete owns closing an issue as obsolete once the closure is
// assessed: moving its remaining work and dependencies elsewhere, disposing of
// its pull request and closing it. A repeat resumes from what GitHub and the
// store show. It leaves what follows a refusal to its caller.
package obsolete

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/tracker"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// The source changing is found when assessing and again when transferring.
const (
	SourceChanged               = filing.Refusal(issue.SourceChanged)
	SourceChangedDuringTransfer = filing.Refusal("The source issue scope changed during the transfer.")
)

// GitHub is the issue calls a closure makes.
type GitHub interface {
	Issue(ctx context.Context, n int) (github.Issue, error)
	SetIssueBody(ctx context.Context, n int, body, expected string) error
	BlockedBy(ctx context.Context, n int) ([]github.Issue, error)
	Blocking(ctx context.Context, n int) ([]github.Issue, error)
	ParentOf(i github.Issue) int
	RepositoryOf(i github.Issue) string
	PRForBranch(ctx context.Context, branch string) (*github.PR, error)
	CloseObsoleteIssue(ctx context.Context, n int) error
}

// Store is the recorded assessments a closure reads.
type Store interface {
	Load(n int) (issue.Document, error)
}

// Filer files and links the work that outlives the source issue.
type Filer interface {
	OpenIssue(ctx context.Context, n int) (github.Issue, string, error)
	ApplyLinks(ctx context.Context, links []filing.Link) error
	File(ctx context.Context, source, home int, note string, drafts []issue.Draft, hooks ...filing.Hooks) ([]filing.Standing, error)
}

// PullRequests is the pull request the closed issue leaves behind.
type PullRequests interface {
	Check(ctx context.Context, n int, observed *github.PR, head string, target *ledger.TriageTarget, closing bool) (*github.PR, error)
	Dispose(ctx context.Context, n int, a *ledger.Attempt, explanation string) error
}

// Publisher publishes the closing account and records the closure complete.
type Publisher interface {
	Closing(ctx context.Context, n int, body string, moved *issue.Closing, c *ledger.Completion) error
	Completed(n int) error
}

// Closer closes obsolete issues. All its fields are required.
type Closer struct {
	GitHub       GitHub
	Store        Store
	Filer        Filer
	PullRequests PullRequests
	Publisher    Publisher
	// Repo is the target repository, whose issues alone can take a dependency.
	Repo func() string
	// Render returns a body as a model may read it, and whether it is admitted.
	Render func(login, text string) (string, bool)
}

// Close carries out the assessed closure of o's issue. A filing.Refusal says
// why the recorded closure cannot be carried out.
func (c *Closer) Close(ctx context.Context, o issue.Snapshot, decision, assessment *ledger.Attempt) error {
	if assessment.Outcome != issue.ClosureClose {
		return filing.Refusal("The designer could not establish that the issue should close. " + assessment.Detail)
	}
	target, n := decision.TriageTarget, o.Issue.Number
	if target == nil || issue.ClosureScope(o.Issue) != target.SourceScope {
		return SourceChanged
	}
	doc, err := c.Store.Load(n)
	if err != nil {
		return err
	}
	key := issue.KeyMarker(issue.KindClosure, ledger.TimeKey(decision.Started))
	k := slices.IndexFunc(doc.ClosureAssessments, func(rec issue.DisplayRecord[issue.ClosureResult]) bool {
		return rec.Display.Marker == key
	})
	if k < 0 || doc.ClosureAssessments[k].Value.Verdict != issue.ClosureClose {
		return filing.Refusal("The recorded closure account is missing or does not match the ledger.")
	}
	r := doc.ClosureAssessments[k].Value
	if assessment.Purpose == ledger.PurposeCeilingClosure && (assessment.TriageTarget == nil || !assessment.TriageTarget.AllowFiling) && len(r.Drafts) > 0 {
		return filing.Refusal("The ceiling closure cannot file drafts at the filing bound.")
	}
	if problem := answers.ValidateClosure(r, o.Issue); problem != "" {
		return filing.Refusal(problem)
	}
	if _, err := c.PullRequests.Check(ctx, n, o.PR, o.BranchHead, target, true); err != nil {
		return err
	}
	destinations, err := c.destinations(ctx, r.Replacements)
	if err != nil {
		return err
	}
	blockers, dependants, err := c.DirectDependencies(ctx, n)
	if err != nil {
		return err
	}

	// Keep the source scheduled if a later pass must finish after the PR
	// closes. The marker contributes no authority and does not change scope.
	marker, err := issue.EncodeMarker(issue.KindClosingPending, decision.Started)
	if err != nil {
		return err
	}
	prepare := func() error {
		if target.PR != 0 && !strings.Contains(o.Issue.Body, marker) {
			marked := o.Issue.Body + "\n\n" + marker
			if len(marked) > issue.MaxCommentBody {
				return filing.Refusal("There is no room in the source issue for the pending closure marker.")
			}
			if err := filing.ReplaceBody(ctx, c.GitHub, o.Issue, marked); err != nil {
				return err
			}
		}
		for k, move := range r.Replacements {
			i := destinations[k]
			if err := filing.ReplaceBody(ctx, c.GitHub, i, issue.ReplacementBody(i, move.Body)); err != nil {
				return err
			}
		}
		return nil
	}
	drafts := slices.Clone(r.Drafts)
	for k := range drafts {
		drafts[k].Distinct = true
		drafts[k].Generation = o.Generation + 1
		drafts[k].OriginKey = issue.ClosureDraftKey(decision.Started, drafts[k].Key)
	}
	var verified []github.Issue
	verify := func(filed []filing.Standing) error {
		for _, f := range filed {
			destinations = append(destinations, f.Issue)
		}
		if err := c.transferLinks(ctx, blockers, dependants, destinations); err != nil {
			return err
		}
		if target.PR != 0 {
			explanation := fmt.Sprintf("**Closed as obsolete.**\n\n%s\n\nSee the closure assessment on issue #%d.", issue.Neutralise(assessment.Detail), n)
			if err := c.PullRequests.Dispose(ctx, n, decision, explanation); err != nil {
				return err
			}
		}

		// Recheck the bodies, filed destinations and live waits after PR
		// disposal. Transfers stay visible if a changed endpoint needs repair.
		verified, err = c.destinations(ctx, r.Replacements)
		if err != nil {
			return err
		}
		for k, move := range r.Replacements {
			if i := verified[k]; i.Body != issue.ReplacementBody(i, move.Body) {
				return filing.Refusal(fmt.Sprintf("The replacement for #%d is no longer visible.", i.Number))
			}
		}
		for _, f := range filed {
			i, problem, err := c.Filer.OpenIssue(ctx, f.Issue.Number)
			if err != nil {
				return err
			}
			if problem != "" || i.ID != f.Issue.ID {
				return filing.Refusal(fmt.Sprintf("The filed destination #%d is no longer open.", f.Issue.Number))
			}
			verified = append(verified, i)
		}
		blockers, dependants, err = c.DirectDependencies(ctx, n)
		if err != nil {
			return err
		}
		if err := c.transferLinks(ctx, blockers, dependants, verified); err != nil {
			return err
		}

		return nil
	}
	filed, err := c.Filer.File(ctx, n, n, fmt.Sprintf("_Opened by kindling to carry work from #%d._", n), drafts, filing.Hooks{
		Before:       prepare,
		Verify:       verify,
		Destinations: destinations,
	})
	if err != nil {
		return err
	}

	return c.finish(ctx, n, decision, r, verified, filed)
}

func (c *Closer) destinations(ctx context.Context, moves []issue.ClosureReplacement) ([]github.Issue, error) {
	var destinations []github.Issue
	for _, move := range moves {
		i, problem, err := c.Filer.OpenIssue(ctx, move.Issue)
		if err != nil {
			return nil, err
		}
		if problem != "" {
			return nil, filing.Refusal(problem)
		}
		i.Parent = c.GitHub.ParentOf(i)
		visible, admitted := c.Render(i.User.Login, i.Body)
		if !admitted {
			return nil, filing.Refusal(fmt.Sprintf("The body of #%d is withheld, so its requirements cannot be preserved.", i.Number))
		}
		body := issue.ReplacementBody(i, move.Body)
		if len(body) > issue.MaxCommentBody {
			return nil, filing.Refusal(fmt.Sprintf("The replacement for #%d exceeds GitHub's body limit.", i.Number))
		}
		if i.Body != body && tracker.BodyRevision(visible) != move.Revision {
			return nil, filing.Refusal(fmt.Sprintf("The body of #%d changed after the designer read it. Its edit has been preserved.", i.Number))
		}
		destinations = append(destinations, i)
	}
	return destinations, nil
}

// DirectDependencies reads both sides of a closure's direct GitHub edges.
func (c *Closer) DirectDependencies(ctx context.Context, n int) (blockers, dependants []github.Issue, err error) {
	if blockers, err = c.GitHub.BlockedBy(ctx, n); err != nil {
		return nil, nil, err
	}
	dependants, err = c.GitHub.Blocking(ctx, n)
	return blockers, dependants, err
}

func (c *Closer) transferLinks(ctx context.Context, blockers, dependants, destinations []github.Issue) error {
	var links []filing.Link
	for _, d := range destinations {
		for _, b := range blockers {
			links = append(links, filing.Link{Waiting: d, Blocker: b})
		}
		for _, w := range dependants {
			links = append(links, filing.Link{Waiting: w, Blocker: d})
		}
	}
	for _, l := range links {
		if l.Waiting.State != "open" || l.Blocker.State != "open" || l.Waiting.ID == l.Blocker.ID {
			continue
		}
		for _, i := range []github.Issue{l.Waiting, l.Blocker} {
			if !strings.EqualFold(c.GitHub.RepositoryOf(i), c.Repo()) {
				return filing.Refusal(fmt.Sprintf("Cannot safely transfer an edge involving %s#%d.", c.GitHub.RepositoryOf(i), i.Number))
			}
		}
	}
	return c.Filer.ApplyLinks(ctx, links)
}

func (c *Closer) finish(ctx context.Context, n int, decision *ledger.Attempt, r issue.ClosureResult, destinations []github.Issue, filed []filing.Standing) error {
	target := decision.TriageTarget
	var moved []int
	for _, i := range destinations {
		moved = append(moved, i.Number)
	}
	slices.Sort(moved)
	closing := issue.Closing{Moved: slices.Compact(moved)}
	var b strings.Builder
	b.WriteString("**Closing as not planned.**\n\n" + issue.Neutralise(r.Reason))
	if target.PR != 0 {
		fmt.Fprintf(&b, "\n\nClosed PR #%d without merging. Its work remains available through the pull-request ref.", target.PR)
	}
	draftNumbers := map[string]int{}
	for k, d := range r.Drafts {
		draftNumbers[d.Key] = filed[k].Issue.Number
	}
	for _, row := range r.Account {
		fmt.Fprintf(&b, "\n\n- %s — %s", ledger.OneLine(issue.Neutralise(row.Quote), issue.MaxCommentBody), row.Disposition)
		if row.Issue > 0 {
			fmt.Fprintf(&b, " into #%d", row.Issue)
		}
		if row.Draft != "" {
			fmt.Fprintf(&b, " filed as #%d", draftNumbers[row.Draft])
		}
		if row.Evidence != "" {
			fmt.Fprintf(&b, ". %s", issue.Neutralise(row.Evidence))
		}
	}
	if open, err := c.sourceOpen(ctx, n, target); err != nil || !open {
		return err
	}

	// The keyed comment and a fresh issue read settle a replay. The close
	// request is the last write after the account and its transfers are visible.
	if err := c.Publisher.Closing(ctx, n, b.String(), &closing, &ledger.Completion{Decision: decision.Started}); err != nil {
		return err
	}
	if open, err := c.sourceOpen(ctx, n, target); err != nil || !open {
		return err
	}
	if err := c.GitHub.CloseObsoleteIssue(ctx, n); err != nil {
		return err
	}
	current, err := c.GitHub.Issue(ctx, n)
	if err != nil {
		return err
	}
	if current.State != "closed" || current.StateReason != "not_planned" {
		return fmt.Errorf("issue #%d is not yet closed as not planned", n)
	}
	return c.Publisher.Completed(n)
}

func (c *Closer) sourceOpen(ctx context.Context, n int, target *ledger.TriageTarget) (bool, error) {
	i, err := c.GitHub.Issue(ctx, n)
	if err != nil || i.State != "open" {
		return false, err
	}
	pr, err := c.GitHub.PRForBranch(ctx, issue.BranchName(n))
	if err != nil || issue.Held(i, pr) {
		return false, err
	}
	i.Parent = c.GitHub.ParentOf(i)
	if issue.ClosureScope(i) != target.SourceScope {
		return false, SourceChangedDuringTransfer
	}
	return true, nil
}
