// Package jobs is the contract between kindling's loop and a job, and what
// every job needs to meet it: asking for a repair of a refused result, telling
// a stop from a failure and escalating along a role's profiles. A job decides
// and the loop acts. What only some jobs share belongs in a package of its own.
//
// It imports no job, nothing of the loop and never control: only packages that
// import no part of the loop, such as control/issue.
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

var (
	// ErrSpendCap refuses a launch that the issue's spend limits do not admit.
	ErrSpendCap = errors.New("issue spend cap reached")
	// ErrGrantObservation delays a grant when its live inputs could not be read.
	ErrGrantObservation = errors.New("could not observe grant inputs")
)

// Stopping reports whether err ends a job without a verdict on its work:
// kindling is stopping or the spend cap refused a launch.
func Stopping(ctx context.Context, err error) bool {
	return err != nil && (ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, ErrSpendCap) ||
		errors.Is(err, issue.ErrDiagnosisReobserve) || errors.Is(err, issue.ErrDeliveryReobserve) ||
		errors.Is(err, ErrGrantObservation))
}

// GrantFacts carries live facts to the transaction that compares spend.
type GrantFacts struct {
	Risky   bool
	Blocked bool
}

// Job is one bounded piece of work on an issue that needs a model. It
// decides and the loop acts: Run writes nothing durable itself and returns the
// change to store. The loop applies a non-nil update even beside an error,
// because it is what finished before the failure. When Stopping reports true
// for an error, Run returns it with a nil update.
type Job interface {
	Run(ctx context.Context, c Context, o issue.Snapshot) (issue.Update, error)
}

// Context is what the loop lends a running job.
type Context interface {
	// Open checks out rev for the job, or returns the worktree a suspended
	// predecessor left. A head whose shell does not load gets the base's.
	Open(ctx context.Context, rev string) (Work, error)
	// Checkout is Open without the shell, for a job that prepares the tree it
	// is going to change. A side checkout is a tree of its own, which leaves
	// the issue's worktree as its author left it and is never resumed.
	Checkout(ctx context.Context, rev string, side bool) (Work, error)
	// Resume loads what a suspended run saved under key, leaving state as it
	// is when there is none, and reports whether this run continues one. A nil
	// state only asks.
	Resume(key string, state any) bool
	// Save names what to hand to the run that continues this one. The loop
	// reads state only after Run has returned.
	Save(key string, state any)
	// Stamp marks an attempt that is recorded without a launch with the
	// purpose of the job's grant, which a launch would have given it.
	Stamp(rec *ledger.Attempt)
	// WithSlot calls fn while the job holds a slot, waiting for one if the
	// job was admitted without.
	WithSlot(ctx context.Context, fn func(Slot) error) error
}

// Work is a checkout and the development shell it declares, which the
// agents asked on it and the commands run on it use. Its operations load and
// replace that shell, so a job never holds it.
type Work interface {
	Dir() string
	EnvID() string // identifies the shell the next turn would run in
	// Shell loads the shell of the checked-out commit, or with staged of the
	// tree the next commit would hold. A report says why it does not load; the
	// tree then keeps the shell it had, or takes the base's if it had none.
	Shell(ctx context.Context, staged bool) (report string, err error)
	// Prepare loads the shell and runs the target's prepare command. A resumed
	// job only loads the shell, leaving the worktree as it was left.
	Prepare(ctx context.Context) (report string, err error)
	// Install runs the target's prepare command, if any, in the loaded shell. A
	// failure reports a command that ran and failed.
	Install(ctx context.Context) (failure string, err error)
	// Refresh takes the shell the tree now declares and prepares the tree for
	// it. A report says why it could not.
	Refresh(ctx context.Context) (report string, err error)
	// Check runs the fix and check commands, failing on conflict markers left
	// in conflicted. With reload it first takes the shell the tree now declares.
	Check(ctx context.Context, conflicted []string, reload bool) (passed bool, report string, err error)
	Provides(tool string) bool
}

// Slot is a held slot, valid until the function it was passed to returns.
type Slot interface {
	// Ask runs one agent turn and adds its spend to rec. It records the launch
	// before the agent starts and the spend before it returns.
	Ask(ctx context.Context, w Work, rec *ledger.Attempt, t Turn) (Reply, error)
}

type Turn struct {
	Text    string
	Session string            // continue this session, from an earlier reply
	Fresh   string            // the whole brief, for when session cannot be continued
	Files   map[string]string // placed in /launch
	Schema  json.RawMessage   // nil for the role's own; a turn with one is read-only
	Timeout time.Duration     // zero for the attempt's
	// Baseline is what session had used before rec first ran it, when an
	// earlier attempt started the session.
	Baseline []agent.Usage
	// Once returns a slot interruption to the job, which decides whether it
	// spends the grant.
	Once         bool
	Compactions  *CompactionLimit // nil for no limit
	Instructions *Instructions    // nil for the role's configured ones
	// Progress is stored with the turn and returned when it is replayed. The
	// job may keep updating it until the next turn.
	Progress *issue.RoundProgress
}

// CompactionLimit fails an attempt that compacts more than max times.
type CompactionLimit struct {
	Max      int
	Exceeded error // why the attempt failed
}

// Instructions replace what the role is configured with.
type Instructions struct {
	Text string
	Web  bool
}

type Reply struct {
	Outcome  string // "" when the agent returned a result, else failed or timeout
	Detail   string
	Result   json.RawMessage
	Session  string               // "" when the session cannot be continued
	Progress *issue.RoundProgress // that of the replayed or interrupted turn
	Launched bool                 // a launch of rec is recorded, whether or not Ask failed
}
