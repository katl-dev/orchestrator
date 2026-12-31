// Package delivery owns how checked work reaches GitHub: the leased push an
// issue's document has staged and its settlement, the pull request opened or
// edited for the delivered head, and the merge or enqueue of a pull request. It
// leaves when to do any of these, and what follows a merge, to its caller. It
// takes no lock of the loop's.
package delivery

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// UpdatingGitHub is the activity a step shows while it writes to GitHub.
const UpdatingGitHub = "updating GitHub"

// Step shows what the running job is doing until restore is called. A pass
// with no job has a nil Step.
type Step func(activity string) (restore func())

func (s Step) show(activity string) (restore func()) {
	if s == nil {
		return func() {}
	}
	return s(activity)
}

// Store is the recorded documents delivery reads and writes.
type Store interface {
	Load(n int) (issue.Document, error)
	Edit(n int, edit func(*issue.Document)) error
	Update(n int, edit func(*issue.Document) bool) (bool, error)
}

// Git is the workspace operations delivery makes.
type Git interface {
	Mirror() string
	Push(ctx context.Context, dir, branch, expected, head string) error
	Drop(ctx context.Context, n int) error
	DropCommit(ctx context.Context, n int, commit string) error
}

// GitHub is the pull request calls delivery makes.
type GitHub interface {
	PRForBranch(ctx context.Context, branch string) (*github.PR, error)
	CreatePR(ctx context.Context, head, base, title, body string, draft bool) (int, error)
	EditPR(ctx context.Context, n int, title, body string) error
	MarkReady(ctx context.Context, n int) error
	CommitMessage(ctx context.Context, sha string) (string, error)
	Merge(ctx context.Context, n int, head, title, message string) error
	Enqueue(ctx context.Context, n int, head string) error
}

// Publisher publishes the displays an issue's document has pending.
type Publisher interface {
	Pending(ctx context.Context, n int) error
}

// Deliverer carries out deliveries. All its fields are required.
type Deliverer struct {
	Store         Store
	Git           Git
	GitHub        GitHub
	Publisher     Publisher
	Log           *slog.Logger
	DefaultBranch func() string
}

// pullRequestUpdate is an issue.Update after which the pull request of the
// issue is opened or updated.
type pullRequestUpdate interface {
	PullRequest() (issue.PullRequest, bool)
}

// Apply finds the interface by assertion, so a mismatch would only stop pull
// requests from opening.
var _ pullRequestUpdate = issue.Delivery{}

// Apply stores issue n's update in one transaction, then carries out what the
// document has pending: the staged push, then the displays, and for an
// author's delivery the pull request. A repeat finds the attempts already
// completed, repeats a push only under its lease and finds each published
// display by its marker.
func (d *Deliverer) Apply(ctx context.Context, n int, step Step, update issue.Update) error {
	var refused error
	if _, err := d.Store.Update(n, func(doc *issue.Document) bool {
		refused = update.Apply(n, doc)
		return refused == nil
	}); err != nil {
		return err
	}
	if refused != nil {
		return refused
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.Push(ctx, n, step); err != nil {
		return err
	}
	restore := step.show(UpdatingGitHub)
	err := d.Publisher.Pending(ctx, n)
	restore()
	if err != nil {
		return err
	}
	delivered, ok := update.(pullRequestUpdate)
	if !ok {
		return nil
	}
	pr, ok := delivered.PullRequest()
	if !ok {
		return nil
	}
	// The delivery supersedes whatever an unfinished attempt left.
	if err := d.Git.Drop(ctx, n); err != nil {
		d.Log.Warn("drop kept work", "issue", n, "err", err)
	}
	return d.ensurePR(ctx, n, step, pr.Text.Title, pr.Text.Summary, pr.Kept)
}

// Push makes the leased push that issue n's document has staged and settles it
// as landed. It does nothing without a staged push, or with one that has a
// saved error. It saves a push error only while ctx is live: a cancelled or
// timed-out push leaves no error, so a later pass may repeat it. A saved error
// means Git or GitHub answered, and the next pass settles from a fresh
// observation instead of repeating. The push is made from the mirror, which
// holds the commits of every worktree and outlives them.
func (d *Deliverer) Push(ctx context.Context, n int, step Step) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	doc, err := d.Store.Load(n)
	if err != nil {
		return err
	}
	head, pending := doc.PendingHead()
	if !pending || doc.Push.Error != "" {
		return nil
	}
	restore := step.show("pushing")
	err = d.Git.Push(ctx, d.Git.Mirror(), issue.BranchName(n), doc.Push.Expected, head)
	restore()
	if err != nil {
		if ctx.Err() == nil {
			// Repeating this write only overwrites the pending push's error field.
			if storeErr := d.Store.Edit(n, func(doc *issue.Document) {
				if doc.Push != nil {
					doc.Push.Error = issue.TruncateBytes(err.Error(), 2000)
				}
			}); storeErr != nil {
				d.Log.Error("record push error", "issue", n, "err", storeErr)
			}
		}
		return err
	}
	return d.Settle(ctx, n, true)
}

// Settle records whether the pending push reached the branch. Kept work that
// landed is dropped first, so a failed drop leaves the push pending and the
// next pass repeats the settlement. A repeat finds no ref.
func (d *Deliverer) Settle(ctx context.Context, n int, landed bool) error {
	if landed {
		doc, err := d.Store.Load(n)
		if err != nil {
			return err
		}
		if head, pending := doc.PendingHead(); pending {
			// A rebase or an amendment can land while the ref holds a stopped
			// author's unfinished work, which only its own commit may clear.
			if err := d.Git.DropCommit(ctx, n, head); err != nil {
				return fmt.Errorf("drop delivered work: %w", err)
			}
		}
	}
	return d.Store.Edit(n, func(doc *issue.Document) { doc.SettlePush(n, landed) })
}
