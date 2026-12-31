// Package observe owns what kindling reads about one issue before it decides:
// which GitHub, store and repository reads make up the facts package decide
// takes, how a merge group's jobs are classified and whether a maintainer's
// review holds for the head. What to do with the facts, the capacity board's
// Place, the status shown and every GitHub write are the caller's.
//
// Reading can write the store, with each write found done on a repeat:
// package spend binds the issue's ceiling, a ceiling fault recorded in the old
// form is promoted onto its grant, and a completion that only a closing
// comment records is recorded against its pull request, and an elapsed trial
// window permanently closes enrollment. Reading also fetches
// into the git mirror.
//
// A Reader takes none of the loop's locks. It runs outside the step lock,
// including for the overlap peers of a ready pull request and for the resync's
// filing homes, so a caller that acts on what it read checks it again.
//
// It never imports control.
package observe

import (
	"context"
	"log/slog"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief/facts"
	"github.com/katl-dev/orchestrator/kindling/internal/control/consolidation"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/publish"
	"github.com/katl-dev/orchestrator/kindling/internal/control/selfupdate"
	"github.com/katl-dev/orchestrator/kindling/internal/control/status"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
)

// Observation is everything kindling knows about one issue, read from GitHub
// and the issue store on each reconcile: the Facts the rule decides from, and
// what only carrying out a step and ordering merges read.
type Observation struct {
	decide.Facts

	Trial store.TrialObservation

	LabelCopies []string // labels kindling recorded as its copies on pr
	// Overlap holds current movement and complete changed-directory facts.
	Overlap          spread.OverlapHead
	SpendRisky       bool   // the class that chose Spend's allowances
	InterruptedGroup string // commit for an interruption to record, when known
	// Change identifies the head's change when Own is not empty.
	Change            string
	ArchitectureStats status.ArchitectureStats
	Spread            consolidation.Filing
	// UnassignedDrafts are stored follow-ups needing a maintainer's decision
	// when the merged head has no recorded author.
	UnassignedDrafts []issue.Draft
}

// Reader builds Observations. TrustedLogins, Self and DefaultBranch are asked
// at each use, since they are known only once the loop runs.
type Reader struct {
	Config        func() *config.Config
	Log           *slog.Logger
	GitHub        *github.Client
	Store         *store.Store
	Git           *gitws.Workspace
	Filer         *filing.Filer
	Publisher     *publish.Publisher
	Consolidation *consolidation.Heads
	Updates       *selfupdate.Updater
	Facts         *facts.Facts
	// Recorded reads an issue that a record names, the zero issue when GitHub
	// no longer has it.
	Recorded      func(ctx context.Context, n int) (github.Issue, error)
	Trusts        func(login string) bool
	TrustedLogins func() []string
	Self          func() string
	DefaultBranch func() string
	DefaultRef    func() string
}
