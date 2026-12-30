// Package intake owns bringing issues' labels, type and duplicates to the form
// selection reads. It admits hand-opened tasks, closes those that repeat an
// open issue, and aligns epics' types and labels. Which issues kindling admits,
// which it then selects, how a comment is published and what becomes of the
// epic reports belong to its caller.
package intake

import (
	"context"
	"log/slog"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

type hub interface {
	Items(ctx context.Context, since time.Time) ([]github.Issue, error)
	OpenIssues(ctx context.Context, labels []string) ([]github.Issue, error)
	Issue(ctx context.Context, n int) (github.Issue, error)
	ParentOf(i github.Issue) int
	AddLabel(ctx context.Context, n int, label string) error
	RemoveLabel(ctx context.Context, n int, label string) error
	SetIssueType(ctx context.Context, n int, name string) (github.Issue, error)
	CloseObsoleteIssue(ctx context.Context, n int) error
}

type documents interface {
	Load(n int) (issue.Document, error)
	Edit(n int, edit func(*issue.Document)) error
}

type corpus interface {
	Comparable(i github.Issue, d issue.Draft, source, home, parent int, now time.Time) bool
}

// Deps is what intake reads and writes through.
type Deps struct {
	Config func() *config.Config
	Log    *slog.Logger
	GitHub hub
	Store  documents
	Corpus corpus
	// Self is the login kindling acts as, known once it has started.
	Self    func() string
	Trusts  func(login string) bool
	Selects func(github.Issue) bool // whether kindling admits the issue at all
	// Record saves an edit that stages displays and publishes them; Publish
	// retries the ones the document has pending. Both detect a repeat.
	Record  func(ctx context.Context, n int, edit func(*issue.Document)) error
	Publish func(ctx context.Context, n int) error
}

// Intake prepares issues for selection. It keeps no state of its own.
type Intake struct{ d Deps }

// New returns an Intake over d.
func New(d Deps) *Intake { return &Intake{d} }
