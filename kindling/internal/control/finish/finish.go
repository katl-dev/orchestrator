// Package finish completes issues: of a delivered one it files what the
// delivery leaves behind, writes the closing account, records the completion and
// closes it, and it closes a parent whose sub-issues are all closed. It owns the
// order of those writes, and how a repeat after an interruption finds each one.
//
// It does not decide that an issue is complete, which is decide's, or take a
// hold a filing calls for, which it returns to its caller. It closes no issue as
// obsolete, which is obsolete's. The closing texts that recognise legacy records
// and the completion record itself are publish's.
package finish

import (
	"context"
	"log/slog"

	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Filer files the drafts a delivery leaves behind.
type Filer interface {
	File(ctx context.Context, source, home int, note string, drafts []issue.Draft, hooks ...filing.Hooks) ([]filing.Standing, error)
	RecordFollowUps(n, source int, drafts []issue.Draft, stood []filing.Standing) error
}

// Publisher writes a delivered issue's closing account and closes it.
type Publisher interface {
	Closing(ctx context.Context, n int, body string, moved *issue.Closing, c *ledger.Completion) error
	CloseCompleted(ctx context.Context, n int) error
}

// Store is the recorded document of a delivered issue.
type Store interface {
	Edit(n int, edit func(*issue.Document)) error
}

// Dependants reads the open issues an issue blocks.
type Dependants interface {
	OpenDependants(ctx context.Context, n int) ([]github.Issue, error)
}

// Completer completes a delivered issue. All its fields are required.
type Completer struct {
	GitHub    Dependants
	Store     Store
	Filer     Filer
	Publisher Publisher
	Log       *slog.Logger
	// Append records a completed ledger entry and publishes it.
	Append        func(ctx context.Context, n int, a ledger.Attempt) error
	Repo          func() string // the repository, as owner/name
	DefaultBranch func() string
}
