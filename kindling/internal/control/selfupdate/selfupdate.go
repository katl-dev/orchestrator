// Package selfupdate decides which build of kindling is running, whether it is
// behind the default branch, when its replacement is due, and how that
// replacement is built, checked and pinned. It leaves to its caller when work
// is waiting on a newer build, and the drain and switch to the replacement.
package selfupdate

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// repository is the mirror of the default branch that builds are compared with
// and made from.
type repository interface {
	Sync(ctx context.Context) error
	Mirror() string
	Git(ctx context.Context, dir string, stdin []byte, args ...string) (string, error)
	Differs(ctx context.Context, from, to string, paths []string) (bool, error)
	CommitWithTree(ctx context.Context, ref, tree string) (string, error)
	HasCommit(ctx context.Context, rev string) bool
	Contains(ctx context.Context, dir, rev, ancestor string) (bool, error)
	MaterializeTree(ctx context.Context, dir, tree, dest string) error
}

// Updater holds what this process knows of its own build and its replacement.
// It never calls back into its caller, so the caller may hold a lock of its own
// around any method that does not take a context.
type Updater struct {
	// Builder returns the binary of a commit, ready to switch to.
	Builder func(ctx context.Context, commit string) (string, error)
	// Now times the update delay, the retry and the run of failed builds.
	Now func() time.Time

	config     func() *config.Config
	log        *slog.Logger
	repo       repository
	defaultRef func() string

	buildMu   sync.Mutex // serializes resolution without blocking status reads
	built     string     // build commit, guarded by buildMu
	builtTree string     // packaged source tree, guarded by buildMu

	mu           sync.Mutex // acquired after buildMu
	buildWarning string     // identity problem shown in status
	behind       string     // warning for the current default-branch head
	behindLogged string     // default-branch head last warned about
	behindSince  time.Time  // first observation of source changes this build lacks
	updating     bool       // a build is in progress
	failed       time.Time
	failure      string
	failures     []failedBuild // failed builds since the last success
}

// New returns the updater of the running binary. cfg returns the configuration
// in force and defaultRef the remote-tracking ref of the default branch.
func New(cfg func() *config.Config, log *slog.Logger, repo repository, defaultRef func() string) *Updater {
	u := &Updater{config: cfg, log: log, repo: repo, defaultRef: defaultRef, Now: time.Now}
	u.Builder = u.build
	u.Identify(readBuildIdentity())
	if u.built == "" && u.builtTree == "" {
		u.setBuildWarning(noBuildIdentity)
	}
	return u
}

// Reconfigure runs store, which puts a new configuration in force, and discards
// what was concluded under settings it changes. No comparison made under the
// old configuration is published afterwards.
func (u *Updater) Reconfigure(store func()) {
	u.mu.Lock()
	defer u.mu.Unlock()
	was := u.config().Self
	store()
	now := u.config().Self
	sourcesChanged := !slices.Equal(was.Sources, now.Sources)
	if sourcesChanged {
		u.behindSince = time.Time{}
	}
	if sourcesChanged || !slices.Equal(was.Rebuild, now.Rebuild) || was.Update != now.Update {
		u.behind = ""
	}
}

// Status returns why the running build cannot be identified and how it is
// behind the default branch. Each is "" when there is nothing to report.
func (u *Updater) Status() (identity, behind string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.buildWarning, u.behind
}
