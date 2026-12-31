// Package publish owns how what the store records about an issue reaches
// GitHub: its displays, its closing account and the completion that account
// announces. A write whose response was lost is recognised on the next call. It
// leaves what to record, and when to close an issue, to its callers.
package publish

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Store is the recorded documents publication reads and writes.
type Store interface {
	// Lock takes one issue's document lock, under which Read and Save are called.
	Lock(n int) func()
	Read(n int) (issue.Document, error)
	Save(n int, d *issue.Document) error
	Load(n int) (issue.Document, error)
	Edit(n int, edit func(*issue.Document)) error
	Update(n int, edit func(*issue.Document) bool) (bool, error)
}

// GitHub is the issue and comment calls publication makes.
type GitHub interface {
	Issue(ctx context.Context, n int) (github.Issue, error)
	IssueEvents(ctx context.Context, n int) ([]github.IssueEvent, error)
	Comments(ctx context.Context, n int) ([]github.Comment, error)
	CreateComment(ctx context.Context, n int, body string) (github.Comment, error)
	UpdateComment(ctx context.Context, id int64, body string) error
	CloseIssue(ctx context.Context, n int) error
}

// Publisher publishes recorded displays. All its fields are required.
type Publisher struct {
	Store  Store
	GitHub GitHub
	Log    *slog.Logger
	// Trusts reports whether a comment by the login may be taken for kindling's.
	Trusts func(login string) bool
	// Repo and DefaultBranch name what a legacy closing account links to.
	Repo          func() string
	DefaultBranch func() string
}

func (p *Publisher) Interrupted(ctx context.Context, pending []int) {
	for _, n := range pending {
		if err := p.displays(ctx, n, func(doc *issue.Document, visit func(*issue.Display)) {
			if d := doc.LedgerDisplay; d != nil && d.Pending {
				visit(d)
			}
		}); err != nil {
			p.Log.Warn("publish interrupted attempts", "issue", n, "err", err)
		}
	}
}

func (p *Publisher) Record(ctx context.Context, n int, edit func(*issue.Document)) error {
	if err := p.Store.Edit(n, edit); err != nil {
		return err
	}
	return p.Pending(ctx, n)
}

// Append adds one line to issue n's ledger and publishes it. The ledger is read
// again first, so it never overwrites an entry written since the caller observed
// it, and a line already recorded is left alone.
func (p *Publisher) Append(ctx context.Context, n int, a ledger.Attempt) error {
	added, err := p.Store.Update(n, func(d *issue.Document) bool {
		return d.CompleteAttempt(n, a)
	})
	if err != nil || !added {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return p.Pending(ctx, n)
}

func (p *Publisher) Pending(ctx context.Context, n int) error {
	return p.displays(ctx, n, (*issue.Document).Displays)
}

// Hold the issue lock through publication and address recording. A write that
// reached GitHub without recording its address is found by its exact key.
func (p *Publisher) displays(ctx context.Context, n int, selectDisplays func(*issue.Document, func(*issue.Display))) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	defer p.Store.Lock(n)()
	doc, err := p.Store.Read(n)
	if err != nil {
		return err
	}
	// A staged draft has a display, but only a completed attempt can
	// publish it. Imported addresses remain valid even for older rows.
	waiting := make(map[*issue.Display]bool)
	for i := range doc.Drafts {
		r := &doc.Drafts[i]
		if r.Display.ID == 0 && !slices.ContainsFunc(doc.Ledger.Attempts, func(a ledger.Attempt) bool {
			return a.Started.Equal(r.Value.Started) && a.Outcome == ledger.OutcomeDone
		}) {
			waiting[&r.Display] = true
		}
	}
	selectDisplays(&doc, func(d *issue.Display) {
		// A duplicate display on another issue can also be settled without an
		// address when that issue has been deleted.
		duplicate := d.Destination != n && strings.HasPrefix(d.Marker, issue.MarkerPrefix(issue.KindDraft))
		if waiting[d] || err != nil || (!d.Pending && (d.ID != 0 || duplicate)) {
			return
		}
		err = p.comment(ctx, d)
		if duplicate && github.IsNotFound(err) {
			// Optional publication on a deleted match must not prevent filing
			// from rechecking the pin. Confirm the issue itself is missing.
			if _, lookupErr := p.GitHub.Issue(ctx, d.Destination); github.IsNotFound(lookupErr) {
				d.Pending = false
				err = nil
			} else if lookupErr != nil {
				err = lookupErr
			}
		}
		if err == nil {
			err = p.Store.Save(n, &doc)
		}
	})
	return err
}

func (p *Publisher) comment(ctx context.Context, d *issue.Display) error {
	body := d.Text()
	if d.ID != 0 {
		return p.update(ctx, d, body)
	}

	comments, err := p.GitHub.Comments(ctx, d.Destination)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(comments, func(c github.Comment) bool {
		return p.Trusts(c.User.Login) && strings.Contains(c.Body, d.Marker)
	})
	var posted github.Comment
	if i >= 0 {
		posted = comments[i]
	} else {
		posted, err = p.GitHub.CreateComment(ctx, d.Destination, body)
		if err != nil {
			return err
		}
	}
	if posted.ID == 0 {
		return fmt.Errorf("comment on #%d has no GitHub ID", d.Destination)
	}
	d.SetAddress(posted)
	if i >= 0 && posted.Body != body {
		// A singleton may have a newer desired body than the recovered POST.
		return p.update(ctx, d, body)
	}
	d.Pending = false
	return nil
}

func (p *Publisher) update(ctx context.Context, d *issue.Display, body string) error {
	if err := p.GitHub.UpdateComment(ctx, d.ID, body); err != nil && !github.IsNotFound(err) {
		return err
	}
	d.Pending = false
	return nil
}

// The ledger can be committed before its PR display. Recover that display
// before taking another step, including on heads with a correctness verdict.
func (p *Publisher) Architectures(ctx context.Context, o issue.Snapshot, doc issue.Document) error {
	if o.PR == nil || o.DesignReview() || o.Issue.State != "open" {
		return nil
	}
	head, scope, pr := o.PR.Head.SHA, o.PlanScope(), o.PR.Number
	recorded := map[string]bool{}
	for _, p := range doc.PullRequests {
		for _, r := range p.Architectures {
			recorded[ledger.TimeKey(r.Value)] = true
		}
	}
	var missing []ledger.Attempt
	for _, a := range o.Ledger.Attempts {
		if a.Role != config.RoleArchitecture || (!a.ArchJudgment() && a.Outcome != ledger.OutcomeMore && len(a.SpreadCandidates) == 0) ||
			a.Started.IsZero() || recorded[ledger.TimeKey(a.Started)] {
			continue
		}
		if a.PR == pr || a.PR == 0 && a.PlanStarted.Equal(scope) && o.Ledger.KeptChange(head, a.Head) {
			missing = append(missing, a)
		}
	}
	if last := o.Ledger.IncompleteArchitecture(head, scope); last != nil && !slices.ContainsFunc(doc.PullRequests[pr].Architectures, func(r issue.DisplayRecord[time.Time]) bool {
		return r.Value.Equal(last.Started)
	}) {
		missing = append(missing, *last)
	}
	if len(missing) > 0 {
		return p.Record(ctx, o.Issue.Number, func(d *issue.Document) { d.AddArchitectures(pr, missing...) })
	}
	return nil
}

func (p *Publisher) rekeyLegacyClosing(ctx context.Context, n int, old issue.Display, c ledger.Completion) error {
	if old.ID == 0 {
		// The legacy POST may have landed without recording its address.
		comments, err := p.GitHub.Comments(ctx, n)
		if err != nil {
			return err
		}
		expected := old.Text()
		i := slices.IndexFunc(comments, func(comment github.Comment) bool {
			return p.Trusts(comment.User.Login) && comment.Body == expected
		})
		if i >= 0 {
			old.SetAddress(comments[i])
		}
	}
	old.Marker, old.Pending = issue.KeyMarker(issue.KindClosing, c.Key()), true
	// Save the new key with the old address so publication retries edit the
	// same comment even across a restart.
	return p.Store.Edit(n, func(d *issue.Document) { d.Closing = &old })
}

func (p *Publisher) Closing(ctx context.Context, n int, body string, moved *issue.Closing, c *ledger.Completion) error {
	var marker string
	var pending *issue.PendingCompletion
	if c == nil {
		var err error
		marker, err = issue.EncodeMarker(issue.KindClosing, issue.Closing{})
		if err != nil {
			return err
		}
	} else {
		count, err := p.reopenCount(ctx, n)
		if err != nil {
			return err
		}
		pending = &issue.PendingCompletion{Completion: *c, Reopened: count}
		marker = issue.KeyMarker(issue.KindClosing, c.Key())
	}
	if moved != nil {
		if len(body)+len(marker)+len("\n\n\n") > issue.MaxCommentBody {
			return filing.Refusal("The closing account exceeds GitHub's comment limit.")
		}
	}
	var expected string
	if err := p.Record(ctx, n, func(d *issue.Document) {
		d.MovedRequirements = moved
		d.Completing = pending
		if d.Closing != nil && d.Closing.Marker != marker {
			d.Closing = nil
		}
		issue.SetDisplay(&d.Closing, n, marker, body)
		expected = d.Closing.Text()
	}); err != nil || moved == nil {
		return err
	}
	// Confirm the account is visible before releasing the obsolete issue's
	// dependants. The display's key recovers a post with a lost response.
	comments, err := p.GitHub.Comments(ctx, n)
	if err == nil && !slices.ContainsFunc(comments, func(c github.Comment) bool {
		return p.Trusts(c.User.Login) && c.Body == expected
	}) {
		return fmt.Errorf("closing account for #%d is not visible yet", n)
	}
	return err
}
