// Package consolidation owns what a pull request's head still leaves to
// consolidate, given the judgments already recorded about it, and what is filed
// for that: it measures repeated edits, carries judgments across rewrites,
// drafts the follow-ups and binds them to their standing issues. Judging a head
// and rendering its candidates for a model belong to the architectural review,
// and whether and when anything is filed to its caller.
package consolidation

import (
	"context"
	"log/slog"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
)

// Heads answers for the heads of pull requests.
type Heads struct {
	config  func() *config.Config
	base    func() string
	log     *slog.Logger
	git     repository
	tracker tracker
	filing  filing
	trusts  func(login string) bool
}

type repository interface {
	BlobLines(ctx context.Context, rev, path string) ([]string, bool, error)
	BranchChanges(ctx context.Context, base, head string, paths []string) ([]string, error)
	Git(ctx context.Context, dir string, stdin []byte, args ...string) (string, error)
	HasCommit(ctx context.Context, rev string) bool
	LineChanges(ctx context.Context, from, head string, paths []string) (gitws.LineChanges, error)
	LiteralMirrorGit(ctx context.Context) func(...string) ([]byte, error)
	Mirror() string
	Sync(ctx context.Context) error
}

type tracker interface {
	PR(ctx context.Context, n int) (*github.PR, error)
}

type filing interface {
	OpenIssue(ctx context.Context, n int) (i github.Issue, problem string, err error)
}

// New returns a Heads. base names the ref a change is compared against, and
// trusts reports whether text by login may reach a model.
func New(
	cfg func() *config.Config, base func() string, log *slog.Logger, git repository, pulls tracker, filed filing,
	trusts func(login string) bool,
) *Heads {
	return &Heads{config: cfg, base: base, log: log, git: git, tracker: pulls, filing: filed, trusts: trusts}
}

// Measure reads the repeated edits and movement of o's head, whatever has
// already been judged.
func (s *Heads) Measure(ctx context.Context, o issue.Snapshot) (spread.Head, error) {
	return s.measureSpread(ctx, o, nil)
}

// Pending is the measurement of o's head without the candidates an earlier
// judgment or nit delivery already settles.
func (s *Heads) Pending(ctx context.Context, o issue.Snapshot) (spread.Head, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	measurement := spreadMeasurement{s: s, o: o, accounts: true, heads: map[string]spread.Head{}}
	measured, err := measurement.measure(ctx, o.PR.Head.SHA)
	if err != nil {
		return spread.Head{}, err
	}
	if len(measured.Discarded) > 0 {
		s.log.Info("discarded author decision sites", "pr", o.PR.Number, "sites", measured.Discarded)
	}
	return measurement.pending(ctx, measured)
}
