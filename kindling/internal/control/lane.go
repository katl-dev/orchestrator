package control

import (
	"context"
	"fmt"

	"github.com/katl-dev/orchestrator/kindling/internal/control/stage"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/lane"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/review/spread"
)

// owned reports whether kindling would merge the open pull request itself:
// not one that changes kindling and has no trusted login's approval, which
// waits for it, and not one held by the action-needed label. A change to
// kindling that holds such an approval takes its place in the merge lane and
// counts against the cap like any other.
func (o observed) owned() bool {
	return o.Issue.State == "open" && !o.held() &&
		o.PR != nil && o.PR.State == "open" && !o.PR.Merged && (len(o.own) == 0 || o.maintainerApproved)
}

// approved reports whether the head holds an approving review. A head that
// rebases the approved one counts while it awaits its recheck, so a head that
// has just been rebased keeps its place in the lane. A head under diagnosed
// recovery counts only once its full review approves it.
func (o observed) approved() bool {
	if o.Review == nil || o.Review.Verdict != ledger.OutcomeApprove {
		return false
	}
	head := o.PR.Head.SHA
	return (o.Review.Head == head && !o.Rereview) || o.carriesRebasedReview(head)
}

// carriesRebasedReview reports whether a head rebases the reviewed one and
// carries that review while its recheck is owed, provided no recheck was
// refused. Diagnosed recovery owes a full review and never carries one.
func (o observed) carriesRebasedReview(head string) bool {
	return !o.Rereview && o.Review != nil && o.Review.Head != head &&
		o.Ledger.RewriteOf(head, o.Review.Head) && !o.Ledger.RecheckRefused(head, o.PlanScope())
}

// laneEntry is o's place in the merge order, false without an open pull request.
// The lane holds the owned pull requests that are approved, do not conflict
// and whose CI has not failed, pending included. It leaves out pull requests
// waiting on their issue's open prerequisites or a merge-group interruption.
func (o observed) laneEntry() (lane.Entry, bool) {
	if o.PR == nil || o.PR.State != "open" || o.PR.Merged {
		return lane.Entry{}, false
	}
	owned := o.owned() && !o.waitsOnBlockers() && o.waitForInterruption == 0
	resolvingScope := o.Ledger.ScopeDiagnosis() != nil && o.Ledger.CeilingRemainder() == nil
	return lane.Entry{
		PR:      o.PR.Number,
		Owned:   owned,
		InLane:  owned && !resolvingScope && !o.conflict && o.CI != issue.CIFailure && o.approved(),
		Behind:  o.behind,
		Overlap: o.overlap,
	}, true
}

// atCap reports whether a first implementation must wait for the cap on open
// pull requests, and the wait that says so.
func atCap(o observed, limits config.Limits) (action, bool) {
	if !o.place.Full(limits.OpenPRs) || (o.PR == nil && continuesImplementation(o.Suspended)) {
		return action{}, false
	}
	return action{kind: actWait, cause: waitOpenPRs, reason: fmt.Sprintf("%d open pull requests or first implementations yet to open one (limits.open_prs is %d)", o.place.OpenPRs, limits.OpenPRs)}, true
}

// atPlannedAhead holds first plans before step can choose actPlan, so the
// direct-delivery trial cannot assign either arm while the issue is held.
func atPlannedAhead(o observed, limits config.Limits) (action, bool) {
	if !o.place.PlansHeld(limits) || (o.Suspended != nil && o.Suspended.Kind == actPlan.String()) {
		return action{}, false
	}
	waiting := o.place.Waiting(limits.OpenPRs)
	if o.place.Unsettled {
		return action{kind: actWait, cause: waitPlannedAhead, reason: fmt.Sprintf("waiting for the first pass over ready issues (%d first implementations waiting for a place, limits.planned_ahead is %d)", waiting, limits.PlannedAhead)}, true
	}
	return action{kind: actWait, cause: waitPlannedAhead, reason: fmt.Sprintf("%d first implementations of equal or higher priority waiting for a place (limits.planned_ahead is %d)", waiting, limits.PlannedAhead)}, true
}

func continuesImplementation(j *issue.SuspendedJob) bool {
	return j != nil && j.Kind == actImplement.String()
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
func (s *Kindling) noteLane(o *observed) {
	entry, open := o.laneEntry()

	s.mu.Lock()
	defer s.mu.Unlock()
	place, wake := s.board.Note(s.viewLocked(), lane.Sighting{
		Issue: o.Issue.Number, Entry: entry, Open: open,
		AwaitingPR: o.PR == nil && o.Issue.State == "open",
		Explicit:   backlog.ExplicitPriority(o.Issue),
	})
	s.wakeLocked(wake)
	o.place = place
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
func (s *Kindling) preferReadyOverlap(ctx context.Context, o observed, act action) action {
	if !mergeReady(act) {
		return act
	}
	subject := o.overlap
	subject.Ready = subject.Head == o.BranchHead
	// Kindling has no release controller, so only effective p0 applies here.
	subject.Top = o.place.P0
	s.mu.Lock()
	candidates := s.board.Overlapping(subject, func(n int) bool {
		return (s.selected == nil || s.selected[n]) && s.running[n] == nil
	})
	s.mu.Unlock()

	var peers []spread.OverlapHead
	issuesByPR := map[int]int{}
	for _, n := range candidates {
		peer, err := s.observe(ctx, n)
		if err != nil {
			s.log.Warn("observe ready overlap", "issue", n, "err", err)
			continue
		}
		fresh := peer.overlap
		if peer.BranchHead != fresh.Head || !s.Selects(peer.Issue) || !peer.owned() || peer.Ledger.Raised() {
			continue
		}
		fresh.Ready = mergeReady(s.cascade().derive(peer, s.config().Limits))
		peers = append(peers, fresh)
		issuesByPR[fresh.PR] = n
	}
	if ahead := spread.OlderReadyOverlap(subject, peers, !o.queueConfigured); ahead != 0 {
		s.sched.Add(issuesByPR[ahead])
		return action{kind: actWait, waitStage: stage.WaitingToMerge, reason: fmt.Sprintf("PR #%d moves or splits code; waiting for older ready overlapping PR #%d", subject.PR, ahead)}
	}
	return act
}
