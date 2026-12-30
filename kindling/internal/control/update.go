package control

import (
	"context"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
)

// considerUpdate builds commit in the background and drains kindling for the
// switch to it once that is due. The caller has found the running build behind
// commit.
func (s *Kindling) considerUpdate(ctx context.Context, commit string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.life.closing() || !s.updates.Start(commit, s.updateUrgentLocked()) {
		return
	}
	s.inflight.Go(func() { s.update(ctx, commit) })
}

// updateUrgentLocked reports whether a switch should not wait to batch later
// merges. The caller holds mu.
func (s *Kindling) updateUrgentLocked() bool {
	return s.life.buildAwaited() || len(s.running) == 0
}

func (s *Kindling) update(ctx context.Context, commit string) {
	// A stop must not wait for the build, and a requested resync's context
	// outlives the drain.
	binary, err := s.updates.Build(ctx, s.life.drained, commit)

	s.mu.Lock()
	if s.life.closing() {
		s.mu.Unlock()
		return
	}
	s.updates.Finish(commit, err)
	if err != nil {
		s.mu.Unlock()
		return
	}
	if !s.updates.Due(s.updateUrgentLocked()) {
		s.mu.Unlock()
		s.log.Info("the kindling switch waits until the update is due", "commit", issue.ShortSHA(commit))
		return
	}
	s.life.replaceWith(binary, commit)
	s.mu.Unlock()
	s.log.Info("draining to switch to a newer kindling", "commit", issue.ShortSHA(commit), "binary", binary)
	s.drainForSwitch()
}

func (s *Kindling) drainForSwitch() {
	s.mu.Lock()
	if s.life.beginSwitch() {
		s.sched.Switch(jobs.ErrSuspended)
	}
	s.mu.Unlock()
	s.Drain()
}

func (s *Kindling) switchHalt() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.life.switching {
		return jobs.ErrSuspended
	}
	return nil
}

// rebuildAfterDrain checks once for changes that landed while jobs were finishing.
// The first checked build remains the fallback if refreshing or building fails.
func (s *Kindling) rebuildAfterDrain(ctx context.Context) {
	s.mu.Lock()
	commit, pending := s.life.pendingSwitch()
	s.mu.Unlock()
	if !pending {
		return
	}

	// Watch for a stop because the drain signal is already closed.
	binary, head, ok := s.updates.BuildNewer(ctx, s.life.stop, commit)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.life.replaceWith(binary, head)
}

// Stop drains kindling for the operator, which also abandons a switch to a
// newer build that has not happened yet.
func (s *Kindling) Stop() {
	s.mu.Lock()
	s.life.abandon()
	s.mu.Unlock()
	s.Drain()
}

// Next returns the binary to run in place of this one after Run returns, or
// "" when kindling was stopped.
func (s *Kindling) Next() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.life.successor()
}
