package controlplane

import (
	"cmp"
	"slices"
)

// Progress orders work within a priority band. The zero value is ready work.
type Progress int

const (
	InFlight Progress = iota - 1
	ReadyToImplement
	NeedsPlan
)

// OrderIssue holds the facts about one open issue that the work order reads.
// The caller derives them; WorkOrder reads no store, no GitHub and no
// configuration.
type OrderIssue struct {
	Number int
	// Priority is 0 for none; a higher value is more urgent.
	Priority int
	// Selected marks an issue that counts as waiting work for its blockers.
	Selected bool
	// Progress ranks a ready issue by its stage of delivery.
	Progress Progress
	// ReleasePath marks an admitted finding or backport of a cut release, and
	// the Release controller's attempts for a release from its cut until its
	// final publishes or it is abandoned, and for the release its cut opened.
	// Such attempts are keyed by their release issue's number. The release
	// planner's attempt before a cut is not on the path. A finding that still
	// waits on open blockers is not Ready but keeps this mark, which puts its
	// blockers on the path.
	ReleasePath bool
	// Ready marks work that may be ranked: an admitted WorkItem whose
	// blockers have merged and that is neither held nor skipped, an issue
	// ready to be admitted, or a Release controller attempt. An issue that is
	// not ready is never returned but still raises its blockers.
	Ready bool
}

// OrderInput is everything WorkOrder ranks.
type OrderInput struct {
	// Open lists every open issue, ready or not.
	Open []OrderIssue
	// BlockedBy maps an issue to the issues it waits on.
	BlockedBy map[int][]int
	// TopPriority is the Priority value that counts as the top one.
	TopPriority int
	// Milestone and Plan describe the release in work: its milestone's issues
	// and the plan's order. Both are nil when no release is in work.
	Milestone map[int]bool
	Plan      []int
}

// Ranked is one ready issue's place in the work order.
type Ranked struct {
	Number int
	// Place counts from 1, best first.
	Place int64
	// Top is true on the release path and at the effective top priority.
	Top bool
	// DecidedBy is the first key that puts this issue ahead of the next.
	// It is empty on the last entry.
	DecidedBy DecidingKey
	// Unblocks counts selected issues that wait on this issue.
	Unblocks int
}

// DecidingKey names a comparison in the work order.
type DecidingKey string

type orderKey struct {
	number   int
	ready    bool
	path     bool
	top      bool
	progress Progress
	priority int
	release  int // plan index; later for milestone issues outside the plan, last outside the milestone
	unblocks int
}

// WorkOrder ranks ready work by the keys of docs/design/control-plane.md#the-work-order
// and returns it best first. It is the one owner of that order: the Scope
// controller's admission, the maintainer's work-order read and the Order field
// of a lease's Job take their values from it. The Job's P0 takes the same Top
// decision through EffectiveTop.
//
// Deliberate duplication: kindling/internal/control/backlog/rank.go (Progress,
// Key, dependants) ranks the same way without the release keys. Joining them is
// worth it once kindling ranks through this function or the Scope controller
// replaces kindling's scheduler.
func WorkOrder(in OrderInput) []Ranked {
	keys := effectiveKeys(in)
	planned := make(map[int]int, len(in.Plan))
	for idx, n := range in.Plan {
		if _, dup := planned[n]; !dup {
			planned[n] = idx
		}
	}
	var ready []*orderKey
	for n, k := range keys {
		if !k.ready {
			continue
		}
		switch idx, inPlan := planned[n]; {
		case in.Milestone[n] && inPlan:
			k.release = idx
		case in.Milestone[n]:
			k.release = len(in.Plan)
		default:
			k.release = len(in.Plan) + 1
		}
		ready = append(ready, k)
	}
	slices.SortFunc(ready, func(a, b *orderKey) int {
		result, _ := compareOrder(a, b)
		return result
	})

	out := make([]Ranked, len(ready))
	for i, k := range ready {
		out[i] = Ranked{Number: k.number, Place: int64(i + 1), Top: isTop(k), Unblocks: k.unblocks}
		if i+1 < len(ready) {
			_, out[i].DecidedBy = compareOrder(k, ready[i+1])
		}
	}
	return out
}

// EffectiveTop reports whether an open issue is on the release path or at
// the effective top priority, regardless of whether it is ready to rank.
func EffectiveTop(in OrderInput, number int) bool {
	k := effectiveKeys(in)[number]
	return k != nil && isTop(k)
}

func isTop(k *orderKey) bool {
	return k.path || k.top
}

func effectiveKeys(in OrderInput) map[int]*orderKey {
	open := make(map[int]OrderIssue, len(in.Open))
	for _, i := range in.Open {
		open[i.Number] = i
	}
	keys := make(map[int]*orderKey, len(open))
	for n, i := range open {
		keys[n] = &orderKey{number: n, ready: i.Ready, path: i.ReleasePath, progress: i.Progress, priority: i.Priority}
	}

	// Each open issue carries its priority, its release-path mark and, when
	// selected, a count of one to every open issue it reaches. The seen set
	// counts a waiter once per blocker through cycles and diamonds.
	for n, w := range open {
		seen := map[int]bool{n: true}
		for stack := slices.Clone(in.BlockedBy[n]); len(stack) > 0; {
			b := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[b] {
				continue
			}
			seen[b] = true
			k, ok := keys[b]
			if !ok {
				continue
			}
			k.priority = max(k.priority, w.Priority)
			k.path = k.path || w.ReleasePath
			if w.Selected {
				k.unblocks++
			}
			stack = append(stack, in.BlockedBy[b]...)
		}
	}

	for _, k := range keys {
		k.top = in.TopPriority > 0 && k.priority >= in.TopPriority
	}
	return keys
}

var orderComparisons = [...]struct {
	key     DecidingKey
	compare func(a, b *orderKey) int
}{
	{"release path", func(a, b *orderKey) int { return cmpTrueFirst(a.path, b.path) }},
	{"top priority", func(a, b *orderKey) int { return cmpTrueFirst(a.top, b.top) }},
	// Progress covers in flight, ready to implement and needs a planner run.
	// The name is the decided-by key that the API reports.
	{"needs a planner run", func(a, b *orderKey) int { return cmp.Compare(a.progress, b.progress) }},
	{"priority", func(a, b *orderKey) int { return cmp.Compare(b.priority, a.priority) }},
	{"release in work", func(a, b *orderKey) int { return cmp.Compare(a.release, b.release) }},
	{"waiting work", func(a, b *orderKey) int { return cmp.Compare(b.unblocks, a.unblocks) }},
	{"number", func(a, b *orderKey) int { return cmp.Compare(a.number, b.number) }},
}

func compareOrder(a, b *orderKey) (int, DecidingKey) {
	for _, comparison := range orderComparisons {
		if result := comparison.compare(a, b); result != 0 {
			return result, comparison.key
		}
	}
	return 0, ""
}

func cmpTrueFirst(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return -1
	}
	return 1
}
