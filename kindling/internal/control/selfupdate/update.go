package selfupdate

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/proc"
)

const (
	// updateDelay starts with the first observed source change and batches
	// later merges into the same switch while jobs are running.
	updateDelay   = 30 * time.Minute
	updateTimeout = 30 * time.Minute
	updateRetry   = 30 * time.Minute

	// updateHoldAfter is how long consecutive failed builds on commits that
	// contain a diagnosed fix must span before the maintainer is asked to act.
	updateHoldAfter = 4 * time.Hour
)

type failedBuild struct {
	at     time.Time
	commit string
}

// updateContext ends at the timeout, when the parent ends, or when done closes.
// The caller chooses the lifecycle signal and defers the returned cancel function.
func updateContext(ctx context.Context, done <-chan struct{}) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, updateTimeout)
	go func() {
		select {
		case <-done:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// Start claims the build of commit, which the caller has found the running
// build behind, and reports whether to build it now. urgent is as for Due.
func (u *Updater) Start(commit string, urgent bool) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.config().Self.Update || u.updating || !u.dueLocked(urgent) || u.Now().Sub(u.failed) < updateRetry {
		return false
	}
	u.updating = true
	u.log.Info("building a newer kindling", "commit", issue.ShortSHA(commit))
	return true
}

// Build builds the commit Start claimed. It ends early when done closes. The
// claim lasts until Finish.
func (u *Updater) Build(ctx context.Context, done <-chan struct{}, commit string) (string, error) {
	ctx, cancel := updateContext(ctx, done)
	defer cancel()
	return u.Builder(ctx, commit)
}

// Finish records how the build of commit ended. A caller that abandons the
// switch does not call it, and keeps the claim.
func (u *Updater) Finish(commit string, err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.updating = false
	if err != nil {
		u.failed = u.Now()
		u.failure = fmt.Sprintf("the update to %s failed and is retried after %s: %v", issue.ShortSHA(commit), updateRetry, err)
		u.failures = append(u.failures, failedBuild{at: u.failed, commit: commit})
		u.log.Error(u.failure)
		return
	}
	u.failures = nil
}

// Due reports whether a switch is due: urgent, because an issue waits for a
// newer build or no job is running, or because updateDelay has passed since
// missing source changes were first observed.
func (u *Updater) Due(urgent bool) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.dueLocked(urgent)
}

func (u *Updater) dueLocked(urgent bool) bool {
	return urgent || (!u.behindSince.IsZero() && u.Now().Sub(u.behindSince) >= updateDelay)
}

// BuildNewer refreshes the mirror and, when its default branch holds source
// changes that commit lacks, builds the head. It reports false when there is
// nothing newer or it could not be built, which it logs. It ends early when
// done closes.
func (u *Updater) BuildNewer(ctx context.Context, done <-chan struct{}, commit string) (binary, head string, ok bool) {
	sources := u.config().Self.Sources
	if len(sources) == 0 {
		return "", "", false
	}
	ctx, cancel := updateContext(ctx, done)
	defer cancel()
	if err := u.repo.Sync(ctx); err != nil {
		u.log.Error("fetch the default branch after draining", "err", err)
		return "", "", false
	}
	head, differs, err := u.newerSources(ctx, commit, sources)
	if err != nil {
		u.log.Error("check for newer kindling sources after draining", "err", err)
		return "", "", false
	}
	if !differs {
		return "", "", false
	}

	u.log.Info("building a newer kindling after draining", "commit", issue.ShortSHA(head))
	binary, err = u.Builder(ctx, head)
	if err != nil {
		u.log.Error("the kindling build after draining failed", "commit", issue.ShortSHA(head), "err", err)
		return "", "", false
	}
	return binary, head, true
}

// FailureSince reports a run of failed builds that included merged
// and spanned the hold bound. A later default-branch head contains the earlier
// heads, so only the newest failure old enough to start that span is checked.
func (u *Updater) FailureSince(ctx context.Context, merged string) (string, error) {
	u.mu.Lock()
	var commit string
	if n := len(u.failures); n > 0 {
		cutoff := u.failures[n-1].at.Add(-updateHoldAfter)
		for _, failure := range slices.Backward(u.failures) {
			if !failure.at.After(cutoff) {
				commit = failure.commit
				break
			}
		}
	}
	message := u.failure
	u.mu.Unlock()
	if commit == "" {
		return "", nil
	}
	contains, err := u.repo.Contains(ctx, u.repo.Mirror(), commit, merged)
	if err != nil || !contains {
		return "", err
	}
	return message, nil
}

// Failing reports whether a run of failed builds is under way. A successful
// build ends it even when the switch must wait.
func (u *Updater) Failing() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.failures) > 0
}

// build returns the kindling binary of commit once that binary has accepted
// the configuration and passed its start-up checks, so a build that cannot
// start never replaces a running one. The source comes from the mirror, never
// from the maintainer's checkout. Both paths are replaced by the next build.
func (u *Updater) build(ctx context.Context, commit string) (string, error) {
	cfg := u.config()
	dir := filepath.Join(cfg.StateDir, "update")
	source := filepath.Join(dir, "source")
	if err := os.RemoveAll(source); err != nil {
		return "", err
	}
	if err := os.MkdirAll(source, 0o700); err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(source) }()
	if err := u.repo.MaterializeTree(ctx, u.repo.Mirror(), commit, source); err != nil {
		return "", err
	}

	// The link keeps the build from Nix's garbage collector.
	link := filepath.Join(dir, "build")
	if out, err := proc.NixLocalBuild(ctx, "build", "path:"+source+"#kindling", "--out-link", link).CombinedOutput(); err != nil {
		return "", fmt.Errorf("build: %w: %s", err, outputTail(out))
	}
	root, err := filepath.EvalSymlinks(link)
	if err != nil {
		return "", err
	}
	binary := filepath.Join(root, "bin", "kindling")
	if out, err := proc.TermCommand(ctx, binary, "check", "-config", cfg.Path).CombinedOutput(); err != nil {
		return "", fmt.Errorf("start-up check: %w: %s", err, outputTail(out))
	}
	if _, err := Pin(ctx, cfg.StateDir, binary); err != nil {
		return "", err
	}
	return binary, nil
}

// Pin makes binary the kindling that the user service starts, also after a
// failure, and returns the path the service starts it by. The path stays the
// same while updates replace what it links to. It is separate from the link
// that build writes, which can hold a build that failed its check. Pinning the
// same binary again changes nothing.
func Pin(ctx context.Context, stateDir, binary string) (string, error) {
	root := proc.StoreRoot(binary)
	if root == "" {
		return "", fmt.Errorf("%s is not an installed kindling package", binary)
	}
	dir := filepath.Join(stateDir, "update")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	link := filepath.Join(dir, "current")
	if out, err := proc.NixLocalBuild(ctx, "build", root, "--out-link", link).CombinedOutput(); err != nil {
		return "", fmt.Errorf("pin %s: %w: %s", root, err, outputTail(out))
	}
	return filepath.Join(link, "bin", "kindling"), nil
}

func outputTail(out []byte) string {
	const limit = 2000
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return strings.TrimSpace(strings.ToValidUTF8(string(out), ""))
}
