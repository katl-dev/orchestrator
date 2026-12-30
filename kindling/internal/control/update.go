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
	if s.stopped || s.draining || !s.updates.Start(commit, s.updateUrgentLocked()) {
		return
	}
	s.inflight.Go(func() { s.update(ctx, commit) })
}

// updateUrgentLocked reports whether a switch should not wait to batch later
// merges. The caller holds mu.
func (s *Kindling) updateUrgentLocked() bool {
	return len(s.awaitingBuild) > 0 || len(s.running) == 0
}

func (s *Kindling) update(ctx context.Context, commit string) {
	// A stop must not wait for the build, and a requested resync's context
	// outlives the drain.
	binary, err := s.updates.Build(ctx, s.drained, commit)

	s.mu.Lock()
	if s.stopped || s.draining {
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
	s.next, s.nextCommit = binary, commit
	s.mu.Unlock()
	s.log.Info("draining to switch to a newer kindling", "commit", issue.ShortSHA(commit), "binary", binary)
	s.drainForSwitch()
}

func (s *Kindling) drainForSwitch() {
	s.mu.Lock()
	if !s.stopped {
		s.switching = true
		s.sched.Switch(jobs.ErrSuspended)
	}
	s.mu.Unlock()
	s.Drain()
}

func (s *Kindling) switchHalt() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.switching {
		return jobs.ErrSuspended
	}
	return nil
}

// rebuildAfterDrain checks once for changes that landed while jobs were finishing.
// The first checked build remains the fallback if refreshing or building fails.
func (s *Kindling) rebuildAfterDrain(ctx context.Context) {
	s.mu.Lock()
	commit := s.nextCommit
	pending := s.next != "" && !s.stopped
	s.mu.Unlock()
	if !pending {
		return
	}

	// Watch for a stop because the drain signal is already closed.
	binary, head, ok := s.updates.BuildNewer(ctx, s.stop, commit)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.stopped {
		s.next, s.nextCommit = binary, head
	}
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
