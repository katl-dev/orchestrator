package selfupdate

import (
	"context"
	"fmt"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// Set by the Kindling package. The store reference keeps the tree file with
// the binary.
var sourceTreeFile string

const noBuildIdentity = "build carries no identity; the rebuild rule is off"

func readBuildIdentity() (commit, tree string) {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" && setting.Value != "" {
				return setting.Value, ""
			}
		}
	}
	if sourceTreeFile != "" {
		if data, err := os.ReadFile(sourceTreeFile); err == nil {
			return "", strings.TrimSpace(string(data))
		}
	}
	return "", ""
}

// Identify replaces what the running binary carries of its source: the commit it
// was built from, or else the packaged source tree.
func (u *Updater) Identify(commit, tree string) {
	u.buildMu.Lock()
	defer u.buildMu.Unlock()
	u.built, u.builtTree = commit, tree
}

// SyncBuild refreshes the mirror and returns the commit in it that the running
// kindling was built from, or "" when its build cannot be identified.
func (u *Updater) SyncBuild(ctx context.Context) (string, error) {
	u.buildMu.Lock()
	hasIdentity := u.built != "" || u.builtTree != ""
	u.buildMu.Unlock()
	if !hasIdentity {
		u.setBuildWarning(noBuildIdentity)
		return "", nil
	}
	if err := u.repo.Sync(ctx); err != nil {
		return "", err
	}
	return u.resolveBuild(ctx)
}

// resolveBuild uses the default branch's first-parent history to identify the
// packaged tree. A later fetch can bring in a commit whose tree matches.
func (u *Updater) resolveBuild(ctx context.Context) (string, error) {
	u.buildMu.Lock()
	defer u.buildMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	if u.built == "" {
		ref := u.defaultRef()
		commit, err := u.repo.CommitWithTree(ctx, ref, u.builtTree)
		if err != nil {
			return "", err
		}
		if commit == "" {
			u.setBuildWarning(fmt.Sprintf("build tree %s matches no commit on %s; the rebuild rule is off", issue.ShortSHA(u.builtTree), ref))
			return "", nil
		}
		u.built = commit
	} else if !u.repo.HasCommit(ctx, u.built) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		u.setBuildWarning(fmt.Sprintf("mirror lacks the build commit %s; the rebuild rule is off", issue.ShortSHA(u.built)))
		return "", nil
	}
	u.setBuildWarning("")
	return u.built, nil
}

func (u *Updater) setBuildWarning(warning string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.config().Self.Sources) == 0 || warning == u.buildWarning {
		return
	}
	u.buildWarning = warning
	if warning != "" {
		u.behind = ""
		u.log.Warn(warning)
	}
}

// Check compares the running build with the default branch, publishes the
// result and returns the head it found the build behind, or "" when the build
// is current or cannot be compared. Calls must not overlap, so that a head is
// compared and reported once per observation.
func (u *Updater) Check(ctx context.Context) (string, error) {
	cfg := u.config()
	if len(cfg.Self.Sources) == 0 {
		return "", nil
	}
	built, err := u.SyncBuild(ctx)
	if err != nil || built == "" {
		return "", err
	}
	head, differs, err := u.newerSources(ctx, built, cfg.Self.Sources)
	if err != nil || !u.noteBuild(cfg, differs, built, head) {
		return "", err
	}
	return head, nil
}

// newerSources compares a build commit with the default branch in the mirror.
func (u *Updater) newerSources(ctx context.Context, built string, sources []string) (string, bool, error) {
	head, err := u.repo.Git(ctx, u.repo.Mirror(), nil, "rev-parse", u.defaultRef())
	if err != nil {
		return "", false, err
	}
	differs, err := u.repo.Differs(ctx, built, head, sources)
	return head, differs, err
}

// noteBuild publishes the comparison of the running build with the default
// branch and reports whether the build is behind.
func (u *Updater) noteBuild(cfg *config.Config, differs bool, built, head string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	// Reconfigure clears stale status. Publish the comparison only if its
	// configuration is still active.
	if u.config() != cfg {
		return false
	}
	if !differs {
		u.behind = ""
		u.behindSince = time.Time{}
		return false
	}
	if u.behindSince.IsZero() {
		u.behindSince = u.Now()
	}
	u.behind = fmt.Sprintf("default branch %s holds changes under self.sources that this build (%s) lacks; ", issue.ShortSHA(head), issue.ShortSHA(built))
	if cfg.Self.Update {
		u.behind += "kindling updates itself"
		if u.failure != "" {
			u.behind += ", but " + u.failure
		}
	} else {
		u.behind += "to run them:" + issue.IndentedRebuild(strings.Join(cfg.Self.Rebuild, "\n"))
	}
	if head != u.behindLogged {
		u.log.Warn(u.behind)
		u.behindLogged = head
	}
	return true
}
