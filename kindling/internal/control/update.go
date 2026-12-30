package control

import (
	"context"
	"errors"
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

type updateFailure struct {
	at     time.Time
	commit string
}

var errSwitching = errors.New("kindling is switching to a newer build")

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

// considerUpdate builds commit in the background and drains kindling for the
// switch to it, when an issue waits for a newer build, when no job is running
// or when updateDelay has passed since missing source changes were first
// observed. The caller has found the running build behind commit.
func (s *Kindling) considerUpdate(ctx context.Context, commit string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.config().Self.Update || s.stopped || s.draining || s.updating || !s.updateDueLocked() || time.Since(s.updateFailed) < updateRetry {
		return
	}
	s.updating = true
	s.log.Info("building a newer kindling", "commit", issue.ShortSHA(commit))
	s.jobs.Go(func() { s.update(ctx, commit) })
}

// recoveryUpdateError reports a run of failed builds that included merged
// and spanned the hold bound. A later default-branch head contains the earlier
// heads, so only the newest failure old enough to start that span is checked.
func (s *Kindling) recoveryUpdateError(ctx context.Context, merged string) (string, error) {
	s.mu.Lock()
	var commit string
	if n := len(s.updateFailures); n > 0 {
		cutoff := s.updateFailures[n-1].at.Add(-updateHoldAfter)
		for _, failure := range slices.Backward(s.updateFailures) {
			if !failure.at.After(cutoff) {
				commit = failure.commit
				break
			}
		}
	}
	message := s.updateError
	s.mu.Unlock()
	if commit == "" {
		return "", nil
	}
	contains, err := s.ws.Contains(ctx, s.ws.Mirror(), commit, merged)
	if err != nil || !contains {
		return "", err
	}
	return message, nil
}

// updateFailureRunEnded reports whether the observed run of failed builds has
// ended. A successful build clears it even when the switch must wait.
func (s *Kindling) updateFailureRunEnded() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.updateFailures) == 0
}

// updateDueLocked reports whether an update is due. The caller holds mu.
func (s *Kindling) updateDueLocked() bool {
	return len(s.awaitingBuild) > 0 || len(s.running) == 0 ||
		(!s.behindSince.IsZero() && time.Since(s.behindSince) >= updateDelay)
}

func (s *Kindling) update(ctx context.Context, commit string) {
	// A stop must not wait for the build, and a requested resync's context
	// outlives the drain.
	ctx, cancel := updateContext(ctx, s.drained)
	defer cancel()
	binary, err := s.buildUpdate(ctx, commit)

	s.mu.Lock()
	s.updating = false
	if s.stopped || s.draining {
		s.mu.Unlock()
		return
	}
	if err != nil {
		s.updateFailed = time.Now()
		s.updateError = fmt.Sprintf("the update to %s failed and is retried after %s: %v", issue.ShortSHA(commit), updateRetry, err)
		s.updateFailures = append(s.updateFailures, updateFailure{at: s.updateFailed, commit: commit})
		s.log.Error(s.updateError)
		s.mu.Unlock()
		return
	}
	s.updateFailures = nil
	if !s.updateDueLocked() {
		s.mu.Unlock()
		s.log.Info("the kindling switch waits until the update is due", "commit", issue.ShortSHA(commit))
		return
	}
	s.next, s.nextCommit = binary, commit
	s.mu.Unlock()
	s.log.Info("draining to switch to a newer kindling", "commit", issue.ShortSHA(commit), "binary", binary)
	s.drainForSwitch()
}

func (s *Kindling) drainForSwitch() {
	s.mu.Lock()
	if !s.stopped {
		s.switching = true
		s.sched.Switch(errSwitching)
	}
	s.mu.Unlock()
	s.Drain()
}

func (s *Kindling) switchHalt() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.switching {
		return errSwitching
	}
	return nil
}

func stopping(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, errSwitching) || errors.Is(err, errSpendCap)
}

// rebuildAfterDrain checks once for changes that landed while jobs were finishing.
// The first checked build remains the fallback if refreshing or building fails.
func (s *Kindling) rebuildAfterDrain(ctx context.Context) {
	s.mu.Lock()
	commit := s.nextCommit
	pending := s.next != "" && !s.stopped
	s.mu.Unlock()
	sources := s.config().Self.Sources
	if !pending || len(sources) == 0 {
		return
	}

	// Watch for a stop because the drain signal is already closed.
	ctx, cancel := updateContext(ctx, s.stop)
	defer cancel()
	if err := s.ws.Sync(ctx); err != nil {
		s.log.Error("fetch the default branch after draining", "err", err)
		return
	}
	head, differs, err := s.newerSources(ctx, commit, sources)
	if err != nil {
		s.log.Error("check for newer kindling sources after draining", "err", err)
		return
	}
	if !differs {
		return
	}

	s.log.Info("building a newer kindling after draining", "commit", issue.ShortSHA(head))
	binary, err := s.buildUpdate(ctx, head)
	if err != nil {
		s.log.Error("the kindling build after draining failed", "commit", issue.ShortSHA(head), "err", err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.stopped {
		s.next, s.nextCommit = binary, head
	}
}

// build returns the kindling binary of commit once that binary has accepted
// the configuration and passed its start-up checks, so a build that cannot
// start never replaces a running one. The source comes from the mirror, never
// from the maintainer's checkout. Both paths are replaced by the next build.
func (s *Kindling) build(ctx context.Context, commit string) (string, error) {
	cfg := s.config()
	dir := filepath.Join(cfg.StateDir, "update")
	source := filepath.Join(dir, "source")
	if err := os.RemoveAll(source); err != nil {
		return "", err
	}
	if err := os.MkdirAll(source, 0o700); err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(source) }()
	if err := s.ws.MaterializeTree(ctx, s.ws.Mirror(), commit, source); err != nil {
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

// Stop drains kindling for the operator, which also abandons a switch to a
// newer build that has not happened yet.
func (s *Kindling) Stop() {
	s.mu.Lock()
	if !s.stopped {
		s.stopped = true
		close(s.stop)
	}
	s.mu.Unlock()
	s.Drain()
}

// Next returns the binary to run in place of this one after Run returns, or
// "" when kindling was stopped.
func (s *Kindling) Next() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return ""
	}
	return s.next
}
