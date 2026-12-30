package control

import (
	"context"
	"fmt"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/stage"

	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/lane"
	"github.com/katl-dev/orchestrator/review/spread"
)

// laneEntry is o's place in the merge order, false without an open pull request.
// The lane holds the owned pull requests that are approved, do not conflict
// and whose CI has not failed, pending included. It leaves out pull requests
// waiting on their issue's open prerequisites or a merge-group interruption.
func laneEntry(o observe.Observation) (lane.Entry, bool) {
	if o.PR == nil || o.PR.State != "open" || o.PR.Merged {
		return lane.Entry{}, false
	}
	owned := o.Owned() && !o.WaitsOnBlockers() && o.WaitForInterruption == 0
	resolvingScope := o.Ledger.ScopeDiagnosis() != nil && o.Ledger.CeilingRemainder() == nil
	return lane.Entry{
		PR:      o.PR.Number,
		Owned:   owned,
		InLane:  owned && !resolvingScope && !o.Conflict && o.CI != issue.CIFailure && o.Approved(),
		Behind:  o.Behind,
		Overlap: o.Overlap,
	}, true
}

// viewLocked is what the board reads of the loop. The caller holds mu.
func (s *Kindling) viewLocked() lane.View {
	return lane.View{
		Ranks:    s.ranks,
		Selected: s.selected,
		// Until the first resync's issues have each reconciled, a better-ranked
		// pull request or a ready implementation may be missing.
		Unsettled: s.awaiting != nil && !s.synced,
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
	entry, open := laneEntry(*o)

	s.mu.Lock()
	defer s.mu.Unlock()
	place, wake := s.board.Note(s.viewLocked(), lane.Sighting{
		Issue: o.Issue.Number, Entry: entry, Open: open,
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
	s.wakeLocked(s.board.Merged(s.viewLocked(), merged))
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
		return (s.selected == nil || s.selected[n]) && s.running[n] == nil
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
		if peer.BranchHead != fresh.Head || !s.Selects(peer.Issue) || !peer.Owned() || peer.Ledger.Raised() {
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
