package control

import (
	"context"
	"fmt"

	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/lane"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/stage"
	"github.com/katl-dev/orchestrator/review/spread"
)

// viewLocked is what the board reads of the loop. The caller holds mu.
func (s *Kindling) viewLocked() lane.View {
	return lane.View{
		Ranks:    s.ranks,
		Selected: s.poll.selected,
		// Until the first resync's issues have each reconciled, a better-ranked
		// pull request or a ready implementation may be missing.
		Unsettled: s.revisit.Unsettled(),
		Limits:    s.config().Limits,
	}
}

// wakeLocked queues the issues a change to the board may let proceed. The
// caller holds mu since that change. Repeats are safe because the queue
// deduplicates them.
func (s *Kindling) wakeLocked(issues []int) {
	for _, n := range issues {
		s.sched.Add(n)
	}
}

// noteLane records o's place in the merge order and reads o's place for the
// rule.
func (s *Kindling) noteLane(o *observe.Observation) {
	entry, open := decide.LaneEntry(o.Facts)
	if open {
		entry.Overlap = o.Overlap
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	place, wake := s.board.Note(s.viewLocked(), lane.Sighting{
		Issue:      o.Issue.Number,
		Entry:      entry,
		Open:       open,
		AwaitingPR: o.PR == nil && o.Issue.State == "open",
		Explicit:   backlog.ExplicitPriority(o.Issue),
	})
	s.wakeLocked(wake)
	o.Place = place
}

// requeueAfterMerge reconsiders, as a resync does, every other issue with an
// open pull request and every issue the cap holds back, since the merge moved
// the default branch and freed a place under the cap. It queues the merged
// issue too, whose drafts and closing are due now that its change is on the
// default branch. A repeat only queues the issues again, which the queue
// deduplicates.
func (s *Kindling) requeueAfterMerge(merged int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	wake := s.board.Merged(s.viewLocked(), merged)
	s.setProgressLocked(merged, false)
	s.wakeLocked(wake)
}

// preferReadyOverlap finds peers in the lane or the last resync listing. Only
// a fresh observation of an older ready overlap can defer a write. Resync
// revisits waiting PRs, and direct merges requeue them.
func (s *Kindling) preferReadyOverlap(ctx context.Context, o observe.Observation, act decide.Action) decide.Action {
	if !decide.MergeReady(act) {
		return act
	}
	subject := o.Overlap
	subject.Ready = subject.Head == o.BranchHead
	// Kindling has no release controller, so only effective p0 applies here.
	subject.Top = o.Place.P0
	s.mu.Lock()
	candidates := s.board.Overlapping(subject, func(n int) bool {
		return s.poll.admits(n) && s.running[n] == nil
	})
	s.mu.Unlock()

	var peers []spread.OverlapHead
	issuesByPR := map[int]int{}
	for _, n := range candidates {
		peer, err := s.reader.Read(ctx, n)
		if err != nil {
			s.log.Warn("observe ready overlap", "issue", n, "err", err)
			continue
		}
		fresh := peer.Overlap
		if peer.BranchHead != fresh.Head || !s.works.Selects(peer.Issue) || !peer.Owned() || peer.Ledger.Raised() {
			continue
		}
		fresh.Ready = decide.MergeReady(s.cascade().Derive(peer.Facts))
		peers = append(peers, fresh)
		issuesByPR[fresh.PR] = n
	}
	if ahead := spread.OlderReadyOverlap(subject, peers, !s.config().Merge.Queue); ahead != 0 {
		s.sched.Add(issuesByPR[ahead])
		return decide.Action{Kind: decide.ActWait, WaitStage: stage.WaitingToMerge, Reason: fmt.Sprintf("PR #%d moves or splits code; waiting for older ready overlapping PR #%d", subject.PR, ahead)}
	}
	return act
}
