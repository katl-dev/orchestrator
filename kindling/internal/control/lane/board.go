// Package lane owns the capacity kindling shares between issues: which hold a
// place under the cap on open pull requests or wait for one, which first plans
// are held, the order of the merge lane, and which issues are already in
// flight. It leaves to its caller what an observation entitles an issue to
// and what each issue does next.
//
// A change that may let a waiting issue proceed returns the issues to look at
// again, and the caller must queue them.
package lane

import (
	"maps"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
)

// Entry records an open pull request or a first implementation (PR is 0).
// First implementations and entries from the listing count only toward the
// cap. The issue's pass determines whether a pull request joins the merge order.
type Entry struct {
	PR int
	// Owned means the entry counts against the cap. A pull request counts if
	// kindling would merge it itself and it is free to proceed on its prerequisites.
	Owned   bool
	InLane  bool // eligible for merge ordering
	Behind  bool
	Overlap spread.OverlapHead
}

// Ranks is the priority each issue is worked at.
type Ranks interface {
	Of(n int) backlog.Key
	Urgent(n int) bool
}

// View is the caller's state a Board call reads. It must be read under the
// same lock as the call.
type View struct {
	Ranks     Ranks
	Selected  map[int]bool // nil selects every issue
	Unsettled bool         // see Place.Unsettled
	Limits    config.Limits
}

func (v View) selects(n int) bool { return v.Selected == nil || v.Selected[n] }

// Board is runtime state, lost on restart. It has no lock: the caller
// serialises every call, and queues the returned issues before it releases
// that lock, so that no issue starts waiting between a change and its wakeup.
// The zero value is empty.
type Board struct {
	// entries holds open pull requests and first implementations. After a
	// resync chooses a selection, an entry belongs to a selected issue or a
	// running first implementation.
	entries map[int]Entry
	capped  map[int]bool // issues waiting for room under the cap

	// Ready first implementations can wait on either the open PR cap or a
	// slot. Held plans record their last observed explicit priority for
	// reconsideration between passes.
	ready     map[int]bool
	heldPlans map[int]backlog.Priority

	// listed holds the last resync's open pull requests, which name overlap
	// peers to observe and supply no readiness evidence.
	listed map[int]*github.PR
}

// Entry returns the place issue n holds, if any.
func (b *Board) Entry(n int) (Entry, bool) {
	e, ok := b.entries[n]
	return e, ok
}

// InFlight reports whether n has an open pull request or holds a place for
// its first implementation. Listed pull requests count before their pass,
// including those that do not count against the cap.
func (b *Board) InFlight(n int) bool {
	_, entered := b.entries[n]
	_, listed := b.listed[n]
	return entered || listed
}

// Capped reports whether issue n waits for room under the cap.
func (b *Board) Capped(n int) bool { return b.capped[n] }

// Listed returns issue n's open pull request from the last listing, or nil.
func (b *Board) Listed(n int) *github.PR { return b.listed[n] }

// Count counts the issues other than n holding a place under the cap.
func (b *Board) Count(n int) int {
	count := 0
	for m, e := range b.entries {
		if m != n && e.Owned {
			count++
		}
	}
	return count
}

// Sighting is what one pass saw of an issue.
type Sighting struct {
	Issue      int
	Entry      Entry // the open pull request's, when Open
	Open       bool  // the issue has an open pull request
	AwaitingPR bool  // the issue is open and has no pull request at all
	Explicit   backlog.Priority
}

// Note records a sighting's place in the merge order and reads the order for
// its issue. The head of the lane is derived from the entries each time and
// never stored.
func (b *Board) Note(v View, s Sighting) (Place, []int) {
	n, entry := s.Issue, s.Entry
	previous := b.entries[n]
	selected := v.selects(n)
	if s.Open && selected {
		b.set(n, entry)
	} else {
		delete(b.listed, n)
		if s.AwaitingPR && selected && previous.PR == 0 {
			entry = previous // The next action settles any first implementation.
		} else {
			delete(b.entries, n)
			entry = Entry{}
		}
	}
	var wake []int
	if previous.Owned && !entry.Owned {
		wake = b.freed(v, wake)
	}
	place := b.place(v, n, s.Explicit)
	if entry.InLane {
		best, bestIssue := entry, n
		for m, e := range b.entries {
			if m != n && e.InLane && before(v.Ranks, m, e, bestIssue, best) {
				best, bestIssue = e, m
			}
		}
		if bestIssue != n {
			place.Ahead = best.PR
		}
	}
	return place, wake
}

// before reports whether lane member a goes ahead of b: an up-to-date pull
// request first, then a p0 issue's, then the older pull request. Age decides,
// where rank decides who takes a slot, so that no pull request is overtaken by
// one opened after it, a p0 aside, and its wait is bounded by the pull requests
// already ahead of it.
func before(ranks Ranks, a int, ea Entry, b int, eb Entry) bool {
	if ea.Behind != eb.Behind {
		return !ea.Behind
	}
	if pa, pb := ranks.Urgent(a), ranks.Urgent(b); pa != pb {
		return pa
	}
	return ea.PR < eb.PR
}

// Claim gives a first implementation that starts now its place. The caller
// must have counted the cap under the same lock.
func (b *Board) Claim(v View, n int) []int {
	b.set(n, Entry{Owned: true})
	return b.removeReady(v, n, nil)
}

// MarkCapped records that issue n waits for room under the cap.
func (b *Board) MarkCapped(n int) {
	if b.capped == nil {
		b.capped = map[int]bool{}
	}
	b.capped[n] = true
}

// Outcome is what a pass decided for an issue, as far as capacity follows
// from it.
type Outcome struct {
	Issue      int
	HasPR      bool // open or not
	CapWait    bool // it waits for room under the cap
	PlanWait   bool // its first plan waits on limits.planned_ahead
	Implements bool // the author runs next
	Resumes    bool // a suspended implementation is to continue
	OpensPR    bool // a finished delivery is about to open its pull request
	Blocked    bool // the issue has open blockers
	P0         bool
	Explicit   backlog.Priority
}

// Settle records what a pass decided. Work about to open a pull request or to
// resume keeps a place; a fresh run or retry claims its place at admission.
func (b *Board) Settle(v View, o Outcome) []int {
	n := o.Issue
	capped := o.CapWait && !o.HasPR
	if capped {
		b.MarkCapped(n)
	} else {
		delete(b.capped, n)
	}
	delete(b.heldPlans, n)

	var wake []int
	if (capped || o.Implements) && !o.HasPR && !o.P0 && !o.Resumes && !o.Blocked && v.selects(n) {
		if b.ready == nil {
			b.ready = map[int]bool{}
		}
		b.ready[n] = true
	} else {
		wake = b.removeReady(v, n, wake)
	}
	if !o.HasPR {
		if o.OpensPR || (o.Implements && o.Resumes) {
			b.set(n, Entry{Owned: true})
		} else {
			wake = b.release(v, n, wake)
		}
	}
	if o.PlanWait && v.selects(n) {
		if b.heldPlans == nil {
			b.heldPlans = map[int]backlog.Priority{}
		}
		b.heldPlans[n] = o.Explicit
		// Capacity or the first sync may have settled since the pass read it.
		wake = b.wakePlan(v, n, o.Explicit, wake)
	}
	return wake
}

// StandDown drops what issue n claims or waits for without a pull request,
// when it is held. An open pull request's entry is left to the next sighting.
func (b *Board) StandDown(v View, n int) []int {
	delete(b.heldPlans, n)
	wake := b.removeReady(v, n, nil)
	return b.release(v, n, wake)
}

// Merged drops the merged issue's pull request and returns it, every other
// issue with one, since the default branch moved, and the issues the freed
// place may admit.
func (b *Board) Merged(v View, merged int) []int {
	delete(b.entries, merged)
	delete(b.listed, merged)
	wake := []int{merged}
	for n, e := range b.entries {
		if e.PR != 0 {
			wake = append(wake, n)
		}
	}
	return b.freed(v, wake)
}

// Synced reconsiders the held plans once every issue has been seen.
func (b *Board) Synced(v View) []int { return b.wakePlans(v, nil) }

// Listing is what a resync found.
type Listing struct {
	Open map[int]*github.PR // open pull requests by issue
	// Candidates are the issues that hold a place until their pass says
	// otherwise, with the pull request's number, or 0 for unfinished delivery.
	Candidates              map[int]int
	WithPR, Ready, Selected map[int]bool
	Running, Seen           func(n int) bool // Seen means reconciled before
}

// Resync drops what the listing no longer supports and counts listed pull
// requests and unfinished deliveries. It returns waiting issues that can
// proceed under the new listing's capacity and ranks.
func (b *Board) Resync(v View, l Listing) []int {
	b.listed = l.Open
	maps.DeleteFunc(b.entries, func(n int, e Entry) bool {
		if e.PR == 0 && l.Running(n) {
			return false
		}
		return !l.Selected[n] || (!l.WithPR[n] && !l.Ready[n])
	})
	// The issue's pass corrects the count, and an entry it already recorded
	// takes precedence.
	for n, pr := range l.Candidates {
		if _, known := b.entries[n]; known {
			continue
		}
		// A running first implementation already claimed its place at launch.
		if pr == 0 && (l.Seen(n) || !l.Ready[n] || l.Running(n)) {
			continue
		}
		b.set(n, Entry{PR: pr, Owned: true})
	}
	maps.DeleteFunc(b.ready, func(n int, _ bool) bool { return !l.Ready[n] || !l.Selected[n] })
	maps.DeleteFunc(b.heldPlans, func(n int, _ backlog.Priority) bool { return !l.Ready[n] || !l.Selected[n] })

	// Room may have opened before a pass recorded its cap wait, or a waiter
	// may have become p0 without changing its own issue.
	var wake []int
	for n := range b.capped {
		if l.Ready[n] && l.Selected[n] && !b.place(v, n, backlog.Unprioritised).Full(v.Limits.OpenPRs) {
			wake = append(wake, n)
		}
	}
	return b.wakePlans(v, wake)
}

// Overlapping returns the eligible issues, from the entries and the last
// listing, whose pull requests may be older overlaps of subject.
func (b *Board) Overlapping(subject spread.OverlapHead, eligible func(n int) bool) []int {
	var found []int
	consider := func(n int, overlap spread.OverlapHead) {
		if eligible(n) && subject.OverlapsOlder(overlap) {
			found = append(found, n)
		}
	}
	for n, e := range b.entries {
		consider(n, e.Overlap)
	}
	for n, pr := range b.listed {
		// An entry counted toward the cap may still lack an observation.
		if b.entries[n].Overlap.PR != 0 {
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
	return found
}

func (b *Board) set(n int, e Entry) {
	if b.entries == nil {
		b.entries = map[int]Entry{}
	}
	b.entries[n] = e
}

// release drops a first implementation's place.
func (b *Board) release(v View, n int, wake []int) []int {
	if e, ok := b.entries[n]; ok && e.PR == 0 {
		delete(b.entries, n)
		wake = b.freed(v, wake)
	}
	return wake
}

func (b *Board) removeReady(v View, n int, wake []int) []int {
	if b.ready[n] {
		delete(b.ready, n)
		wake = b.wakePlans(v, wake)
	}
	return wake
}

// freed returns what waits for capacity.
func (b *Board) freed(v View, wake []int) []int {
	for n, capped := range b.capped {
		if capped {
			wake = append(wake, n)
		}
	}
	return b.wakePlans(v, wake)
}

func (b *Board) wakePlans(v View, wake []int) []int {
	for n, explicit := range b.heldPlans {
		wake = b.wakePlan(v, n, explicit, wake)
	}
	return wake
}

func (b *Board) wakePlan(v View, n int, explicit backlog.Priority, wake []int) []int {
	if v.selects(n) && !b.place(v, n, explicit).PlansHeld(v.Limits) {
		wake = append(wake, n)
	}
	return wake
}

func (b *Board) place(v View, n int, explicit backlog.Priority) Place {
	p := max(explicit, v.Ranks.Of(n).Priority)
	ready := 0
	for m := range b.ready {
		if other := v.Ranks.Of(m).Priority; m != n && other != backlog.P0 && other >= p {
			ready++
		}
	}
	return Place{Unsettled: v.Unsettled, OpenPRs: b.Count(n), P0: p == backlog.P0, Ready: ready}
}
