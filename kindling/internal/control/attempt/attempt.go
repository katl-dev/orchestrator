// Package attempt runs the agent turns of a job and owns what they need: the
// worktree and its development shell, the sandbox, the launch and its spend,
// interruption and replay. It implements jobs.Context. Which jobs run, what a
// launch is admitted against and what becomes of a suspended job are the
// loop's.
//
// It imports no job, nothing of the loop and never control: it declares the
// ledger and the slots it uses.
package attempt

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Runner runs the turns and commands of jobs. Every field is set before use.
type Runner struct {
	Config    func() *config.Config
	Workspace *gitws.Workspace
	Harnesses map[string]agent.Harness
	Slots     Slots
	// Launches keeps the launches of the jobs that set no Ledger of their own.
	Launches func(issue int) Ledger
	Machines interface {
		RecordMachine(record any) (string, error)
	}
	// ResultSchema is the schema of a turn of role, given the one the turn
	// names, which is nil for the role's own.
	ResultSchema func(cfg *config.Config, role string, turn json.RawMessage) (json.RawMessage, error)
	Tracker      func() *agent.MCPServer // the tracker that agents read
	CA           func() string           // the pinned certificate bundle
	DefaultRef   func() string
	Log          *slog.Logger

	shells sync.Map // Git tree to *shellRealization
}

// Slots admits a turn and lets it be interrupted for a slot.
type Slots interface {
	// BeginTurn waits for the slot to be ready to use.
	BeginTurn(ctx context.Context, issue int, interrupt context.CancelCauseFunc) error
	// Launch starts the turn if admission is still open.
	Launch(ctx context.Context, start func() error) error
	EndTurn(issue int)
	// WithSlot calls fn while the issue's job holds a slot.
	WithSlot(ctx context.Context, issue int, fn func() error) error
}

// Ledger is where the runner keeps an attempt while it runs.
type Ledger interface {
	// Admit refuses with jobs.ErrSpendCap a launch that may not be made.
	Admit(started time.Time, limits config.Limits, risky bool) error
	// Grant stores the pending launch before its child starts.
	Grant(a ledger.Attempt, limits config.Limits, facts jobs.GrantFacts) error
	// Holds reports whether a launch of the attempt may be stored.
	Holds(started time.Time) bool
	// Save stores a, with the result of a launch that completed or nil.
	Save(a ledger.Attempt, result json.RawMessage) error
}
