package finish

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// ParentGitHub is the calls that close a parent.
type ParentGitHub interface {
	Observe(ctx context.Context, number int, branch string) (github.Observation, error)
	Issue(ctx context.Context, number int) (github.Issue, error)
	CloseIssue(ctx context.Context, number int) error
	RepositoryOf(i github.Issue) string
	ParentOf(i github.Issue) int
}

// Claims is the record that a parent is being closed.
type Claims interface {
	ClaimEpic(n, source int, key string) (bool, error)
	ReleaseEpic(n int, closed bool) error
}

// SubIssues reads a parent's sub-issues into its observation.
type SubIssues interface {
	ReadSubIssues(ctx context.Context, o *observe.Observation) error
}

// ParentAccount writes a parent's closing account.
type ParentAccount interface {
	Closing(ctx context.Context, n int, body string, moved *issue.Closing, c *ledger.Completion) error
}

// Parents closes parent issues. All its fields are required.
type Parents struct {
	GitHub    ParentGitHub
	Store     Claims
	Reader    SubIssues
	Publisher ParentAccount
	Log       *slog.Logger
	Selects   func(github.Issue) bool // the issue is one kindling works
	Trusts    func(login string) bool
	Repo      func() string // the repository, as owner/name
	Wake      func(n int)   // queues an issue for reconciliation
}

// Close claims the issue before refreshing membership. The claim
// survives an interrupted close, and every retry observes the state before
// publishing the keyed comment or closing the issue.
func (p *Parents) Close(ctx context.Context, o observe.Observation) error {
	n := o.Issue.Number
	mark, err := issue.OriginOf(o.Issue, p.Trusts)
	if err != nil {
		return err
	}
	var source int
	var key string
	if mark != nil {
		source, key = mark.For, mark.DraftKey()
	}
	claimed, err := p.Store.ClaimEpic(n, source, key)
	if err != nil || !claimed {
		return err
	}
	v, err := p.GitHub.Observe(ctx, n, issue.BranchName(n))
	if err != nil {
		return err
	}
	if v.Issue.State == "closed" {
		return p.Closed(v.Issue)
	}
	o.Issue, o.PR = v.Issue, v.PR
	if !issue.IsParent(o.Issue) || !p.Selects(o.Issue) || o.Held() {
		return p.Store.ReleaseEpic(n, false)
	}
	if err := p.Reader.ReadSubIssues(ctx, &o); err != nil {
		return err
	}
	if decide.Parent(o.Facts).Kind != decide.ActCloseParent {
		return p.Store.ReleaseEpic(n, false)
	}
	var b strings.Builder
	b.WriteString("Every direct sub-issue is closed, so kindling closes this issue:\n\n")
	for _, sub := range o.SubIssues {
		repo := p.GitHub.RepositoryOf(sub)
		if strings.EqualFold(repo, p.Repo()) {
			repo = ""
		}
		fmt.Fprintf(&b, "- %s#%d %s\n", repo, sub.Number, issue.Neutralise(ledger.OneLine(sub.Title, 200)))
	}
	if err := p.Publisher.Closing(ctx, n, b.String(), nil, nil); err != nil {
		return err
	}
	p.Log.Info("closing parent", "issue", n, "sub_issues", len(o.SubIssues))
	if err := p.GitHub.CloseIssue(ctx, n); err != nil {
		return err
	}
	current, err := p.GitHub.Issue(ctx, n)
	if err != nil {
		return err
	}
	if current.State != "closed" {
		return fmt.Errorf("epic #%d is not yet closed", n)
	}
	return p.Closed(current)
}

// Closed retires the claim on a parent whose closure was observed and queues the
// parent above it. Both are safe to repeat.
func (p *Parents) Closed(i github.Issue) error {
	if err := p.Store.ReleaseEpic(i.Number, true); err != nil {
		return err
	}
	if n := p.GitHub.ParentOf(i); n != 0 {
		p.Wake(n)
	}
	return nil
}
