package control

import (
	"context"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// considerUpdate builds commit in the background and drains kindling for the
// switch to it once that is due. The caller has found the running build behind
// commit.
func (s *Kindling) considerUpdate(ctx context.Context, commit string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil || s.life.closing() || !s.updates.Start(commit, s.updateUrgentLocked()) {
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
	binary, err := s.updates.Build(ctx, commit)

	s.mu.Lock()
	if ctx.Err() != nil || s.life.closing() {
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
	s.life.next = binary
	s.log.Info("draining to switch to a newer kindling", "commit", issue.ShortSHA(commit), "binary", binary)
	s.drainLocked()
	s.mu.Unlock()
}

// Stop drains kindling for the operator, which also abandons a switch to a
// newer build that has not happened yet.
func (s *Kindling) Stop() {
	s.mu.Lock()
	s.life.abandon()
	s.drainLocked()
	s.mu.Unlock()
}

// Next returns the binary to run in place of this one after Run returns, or
// "" when kindling was stopped.
func (s *Kindling) Next() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.life.successor()
}
