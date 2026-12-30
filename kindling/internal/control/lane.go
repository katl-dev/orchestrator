package control

import (
	"context"
	"fmt"

	"github.com/katl-dev/orchestrator/kindling/internal/control/stage"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/review/spread"
)

// laneEntry records an open pull request or a first implementation (pr is 0).
// First implementations and entries from the listing count only toward the
// cap. The issue's pass determines whether a pull request joins the merge order.
type laneEntry struct {
	pr int
	// owned means the entry counts against the cap. A pull request counts if
	// kindling would merge it itself and it is free to proceed on its prerequisites.
	owned   bool
	inLane  bool // eligible for merge ordering, excluding PRs waiting on their issue's open prerequisites
	behind  bool
	overlap spread.OverlapHead
}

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
func (o observed) laneEntry() (laneEntry, bool) {
	if o.PR == nil || o.PR.State != "open" || o.PR.Merged {
		return laneEntry{}, false
	}
	owned := o.owned() && !o.waitsOnBlockers() && o.waitForInterruption == 0
	resolvingScope := o.Ledger.ScopeDiagnosis() != nil && o.Ledger.CeilingRemainder() == nil
	return laneEntry{
		pr:      o.PR.Number,
		owned:   owned,
		inLane:  owned && !resolvingScope && !o.conflict && o.CI != issue.CIFailure && o.approved(),
		behind:  o.behind,
		overlap: o.overlap,
	}, true
}

// atCap reports whether a first implementation must wait for the cap on open
// pull requests, and the wait that says so.
func atCap(o observed, limits config.Limits) (action, bool) {
	if limits.OpenPRs == 0 || o.p0 || o.openPRs < limits.OpenPRs || (o.PR == nil && continuesImplementation(o.Suspended)) {
		return action{}, false
	}
	return action{kind: actWait, reason: fmt.Sprintf("%d open pull requests or first implementations yet to open one (limits.open_prs is %d)", o.openPRs, limits.OpenPRs)}, true
}

// atPlannedAhead holds first plans before step can choose actPlan, so the
// direct-delivery trial cannot assign either arm while the issue is held.
func atPlannedAhead(o observed, limits config.Limits) (action, bool) {
	if limits.PlannedAhead == 0 || limits.OpenPRs == 0 || o.p0 ||
		(o.Suspended != nil && o.Suspended.Kind == actPlan.String()) {
		return action{}, false
	}
	free := max(0, limits.OpenPRs-o.openPRs)
	waiting := max(0, o.readyImplementations-free)
	if o.laneUnsettled {
		return action{kind: actWait, reason: fmt.Sprintf("waiting for the first pass over ready issues (%d first implementations waiting for a place, limits.planned_ahead is %d)", waiting, limits.PlannedAhead)}, true
	}
	if waiting < limits.PlannedAhead {
		return action{}, false
	}
	return action{kind: actWait, reason: fmt.Sprintf("%d first implementations of equal or higher priority waiting for a place (limits.planned_ahead is %d)", waiting, limits.PlannedAhead)}, true
}

func continuesImplementation(j *issue.SuspendedJob) bool {
	return j != nil && j.Kind == actImplement.String()
}

// countLaneLocked counts the other issues holding a place under the cap.
func (s *Kindling) countLaneLocked(n int) int {
	count := 0
	for m, entry := range s.lane {
		if m != n && entry.owned {
			count++
		}
	}
	return count
}

func (s *Kindling) setLaneLocked(n int, entry laneEntry) {
	if s.lane == nil {
		s.lane = map[int]laneEntry{}
	}
	s.lane[n] = entry
}

// settleImplementationLocked keeps a place for work about to open a pull
// request or to resume. A fresh run or retry claims its place at admission.
func (s *Kindling) settleImplementationLocked(o observed, act action) {
	if o.PR != nil {
		return
	}
	n := o.Issue.Number
	if act.kind == actOpenPR || (act.kind == actImplement && continuesImplementation(o.Suspended)) {
		s.setLaneLocked(n, laneEntry{owned: true})
		return
	}
	s.releaseImplementationLocked(n)
}

func (s *Kindling) releaseImplementationLocked(n int) {
	if entry, ok := s.lane[n]; ok && entry.pr == 0 {
		delete(s.lane, n)
		s.requeueCappedLocked()
	}
}

func (s *Kindling) markCappedLocked(n int) {
	if s.capped == nil {
		s.capped = map[int]bool{}
	}
	s.capped[n] = true
}

func (s *Kindling) settleReadyImplementationLocked(o observed, ready bool) {
	n := o.Issue.Number
	if !ready || o.PR != nil || o.p0 || continuesImplementation(o.Suspended) || len(o.blockedBy) > 0 ||
		(s.selected != nil && !s.selected[n]) {
		s.removeReadyImplementationLocked(n)
		return
	}
	if s.readyImplementations == nil {
		s.readyImplementations = map[int]bool{}
	}
	s.readyImplementations[n] = true
}

func (s *Kindling) removeReadyImplementationLocked(n int) {
	if s.readyImplementations[n] {
		delete(s.readyImplementations, n)
		s.requeuePlansLocked()
	}
}

func (s *Kindling) countReadyImplementationsLocked(n int, subject backlog.Priority) int {
	count := 0
	for m := range s.readyImplementations {
		if p := s.ranks.of(m).Priority; m != n && p != backlog.P0 && p >= subject {
			count++
		}
	}
	return count
}

func (s *Kindling) noteCapacityLocked(n int, explicit backlog.Priority, o *observed) {
	// Until the first resync's issues have each reconciled, a better-ranked
	// pull request or a ready implementation may be missing.
	o.laneUnsettled = s.awaiting != nil && !s.synced
	o.openPRs = s.countLaneLocked(n)
	p := max(explicit, s.ranks.of(n).Priority)
	o.p0 = p == backlog.P0
	o.readyImplementations = s.countReadyImplementationsLocked(n, p)
}

func (s *Kindling) requeuePlanIfReadyLocked(n int, explicit backlog.Priority, limits config.Limits) {
	if s.selected != nil && !s.selected[n] {
		return
	}
	var o observed
	s.noteCapacityLocked(n, explicit, &o)
	if _, held := atPlannedAhead(o, limits); !held {
		s.sched.Add(n)
	}
}

func (s *Kindling) requeuePlansLocked() {
	if len(s.heldPlans) == 0 {
		return
	}
	limits := s.config().Limits
	for n, explicit := range s.heldPlans {
		s.requeuePlanIfReadyLocked(n, explicit, limits)
	}
}

// noteLane records o's place in the merge order and reads the order for o: the
// pull request o waits behind, the other issues it counts against, and the
// ready implementations that could hold its first plan.
// The head of the lane is the first by laneBefore, derived from the entries
// each time and never stored.
func (s *Kindling) noteLane(o *observed) {
	entry, open := o.laneEntry()
	n := o.Issue.Number

	s.mu.Lock()
	defer s.mu.Unlock()
	previous := s.lane[n]
	selected := s.selected == nil || s.selected[n]
	if open && selected {
		s.setLaneLocked(n, entry)
	} else {
		delete(s.listedPRs, n)
		if o.PR == nil && o.Issue.State == "open" && selected && previous.pr == 0 {
			entry = previous // The next action settles any first implementation.
		} else {
			delete(s.lane, n)
			entry = laneEntry{}
		}
	}
	if previous.owned && !entry.owned {
		s.requeueCappedLocked()
	}
	s.noteCapacityLocked(n, backlog.ExplicitPriority(o.Issue), o)
	o.laneAhead = 0
	if entry.inLane {
		best, bestIssue := entry, n
		for m, e := range s.lane {
			if m != n && e.inLane && s.laneBefore(m, e, bestIssue, best) {
				best, bestIssue = e, m
			}
		}
		if bestIssue != n {
			o.laneAhead = best.pr
		}
	}
}

// laneBefore reports whether lane member a goes ahead of b: an up-to-date
// pull request first, then a p0 issue's, then the older pull request. Age
// decides, where rank decides who takes a slot, so that no pull request is
// overtaken by one opened after it, a p0 aside, and its wait is bounded by the
// pull requests already ahead of it. The caller holds mu.
func (s *Kindling) laneBefore(a int, ea laneEntry, b int, eb laneEntry) bool {
	if ea.behind != eb.behind {
		return !ea.behind
	}
	if pa, pb := s.ranks.Urgent(a), s.ranks.Urgent(b); pa != pb {
		return pa
	}
	return ea.pr < eb.pr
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
	delete(s.lane, merged)
	delete(s.listedPRs, merged)
	s.sched.Add(merged)
	for n, entry := range s.lane {
		if entry.pr != 0 {
			s.sched.Add(n)
		}
	}
	s.requeueCappedLocked()
}

// requeueCappedLocked reconsiders issues when capacity opens up. Repeated
// additions are safe because the queue deduplicates them. The caller holds mu.
func (s *Kindling) requeueCappedLocked() {
	for n, capped := range s.capped {
		if capped {
			s.sched.Add(n)
		}
	}
	s.requeuePlansLocked()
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
	subject.Top = o.p0
	s.mu.Lock()
	var candidates []int
	consider := func(n int, overlap spread.OverlapHead) {
		if (s.selected == nil || s.selected[n]) && s.running[n] == nil &&
			subject.OverlapsOlder(overlap) {
			candidates = append(candidates, n)
		}
	}
	for n, entry := range s.lane {
		consider(n, entry.overlap)
	}
	for n, pr := range s.listedPRs {
		// An entry counted toward the cap may still lack an observation.
		if s.lane[n].overlap.PR != 0 {
			continue
		}
		// The listing lacks paths. Assume overlap to decide what to observe.
		consider(n, spread.OverlapHead{
			PR:      pr.Number,
			Head:    pr.Head.SHA,
			Base:    pr.Base.Ref,
			Changed: subject.Movement,
		})
	}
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
