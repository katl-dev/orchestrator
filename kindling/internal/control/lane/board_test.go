package lane

import (
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
)

func view(limits config.Limits, keys ...backlog.Key) View {
	byNumber := map[int]backlog.Key{}
	for _, k := range keys {
		byNumber[k.Number] = k
	}
	return View{Ranks: backlog.NewRanking(byNumber), Limits: limits}
}

// waiting is issue n's pull request, approved and waiting in the lane.
func waiting(n, pr int, behind bool) Sighting {
	return Sighting{Issue: n, Open: true, Entry: Entry{PR: pr, Owned: true, InLane: true, Behind: behind}}
}

// Reject conflating the in-flight rank with whether a pull request counts
// toward the cap, or retaining it after a place or pull request goes away.
func TestInFlightFollowsPlacesAndPullRequests(t *testing.T) {
	var b Board
	v := view(config.Limits{})
	check := func(step string, want bool) {
		t.Helper()
		if got := b.InFlight(7); got != want {
			t.Errorf("InFlight(7) %s = %t, want %t", step, got, want)
		}
	}

	check("before claim", false)
	b.Claim(v, 7)
	check("after claim", true)
	b.Settle(v, Outcome{Issue: 7, Implements: true})
	check("after release for a fresh run", false)
	b.Note(v, Sighting{Issue: 7, Open: true, Entry: Entry{PR: 77}})
	check("with an open pull request outside the cap", true)
	b.Note(v, Sighting{Issue: 7, AwaitingPR: true})
	check("after closure without a merge", false)
	b.Note(v, waiting(7, 78, false))
	check("with an open pull request inside the cap", true)
	b.Merged(v, 7)
	check("after merge", false)
}

// Reject ordering the lane by issue rank, under which a low-priority pull
// request waits for as long as better-ranked ones keep arriving; making a p0
// wait behind older pull requests; and letting one that still has to rebase
// overtake one that is up to date and in CI, so that the two race.
func TestLaneOrder(t *testing.T) {
	for _, tc := range []struct {
		name         string
		keys         []backlog.Key
		first, other Sighting
	}{
		{"the older goes first", nil, waiting(3, 73, true), waiting(5, 75, true)},
		{"whatever its rank", []backlog.Key{{Number: 3, Priority: backlog.P1}}, waiting(5, 60, true), waiting(3, 73, true)},
		{"a p0 goes ahead of older ones", []backlog.Key{{Number: 5, Priority: backlog.P0}}, waiting(5, 75, true), waiting(3, 73, true)},
		{"up to date goes ahead of a p0 that is behind", []backlog.Key{{Number: 3, Priority: backlog.P0}}, waiting(5, 75, false), waiting(3, 73, true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b Board
			v := view(config.Limits{}, tc.keys...)
			b.Note(v, tc.other)

			if place, _ := b.Note(v, tc.first); place.Ahead != 0 {
				t.Errorf("the head waits behind PR #%d", place.Ahead)
			}
			if place, _ := b.Note(v, tc.other); place.Ahead != tc.first.Entry.PR {
				t.Errorf("Ahead = %d, want %d", place.Ahead, tc.first.Entry.PR)
			}
		})
	}
}

// Reject counting lower priority work, missing inherited priority, or using
// slot ordering to compare issues of the same priority.
func TestPlannedAheadUsesEffectivePriority(t *testing.T) {
	limits := config.Limits{OpenPRs: 1, PlannedAhead: 2}
	for _, tc := range []struct {
		name      string
		explicit  backlog.Priority
		inherited backlog.Priority
		held      bool
	}{
		{name: "p0", explicit: backlog.P0},
		{name: "p1", explicit: backlog.P1},
		{name: "p2", explicit: backlog.P2, held: true},
		{name: "p3", explicit: backlog.P3, held: true},
		{name: "inherited p1", inherited: backlog.P1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b Board
			v := view(
				limits,
				backlog.Key{Number: 8, Priority: tc.inherited},
				backlog.Key{Number: 11, Priority: backlog.P2},
				backlog.Key{Number: 12, Priority: backlog.P2},
			)
			b.Claim(v, 10)
			for _, n := range []int{11, 12} {
				b.Settle(v, Outcome{Issue: n, Implements: true})
			}

			place, _ := b.Note(v, Sighting{Issue: 8, AwaitingPR: true, Explicit: tc.explicit})
			if got := place.PlansHeld(limits); got != tc.held {
				t.Errorf("plans held = %t (%+v), want %t", got, place, tc.held)
			}
		})
	}
}

// Reject leaving work held by the cap until the next resync when a counted
// pull request stops counting or closes, or an implementation ends without one,
// and waking issues that no longer wait.
func TestFreedCapacityWakesCappedIssues(t *testing.T) {
	v := view(config.Limits{OpenPRs: 1})
	for name, free := range map[string]func(*Board) []int{
		"stops counting": func(b *Board) []int {
			_, wake := b.Note(v, Sighting{Issue: 11, Open: true, Entry: Entry{PR: 81}})
			return wake
		},
		"closes": func(b *Board) []int {
			_, wake := b.Note(v, Sighting{Issue: 11})
			return wake
		},
		"is held": func(b *Board) []int {
			b.Note(v, Sighting{Issue: 11})
			b.Claim(v, 12)
			return b.StandDown(v, 12)
		},
		"ends without a pull request": func(b *Board) []int {
			b.Note(v, Sighting{Issue: 11})
			b.Claim(v, 12)
			return b.Settle(v, Outcome{Issue: 12})
		},
	} {
		t.Run(name, func(t *testing.T) {
			var b Board
			b.Note(v, waiting(11, 81, false))
			b.MarkCapped(7)
			b.MarkCapped(8)
			b.Settle(v, Outcome{Issue: 8})

			if wake := free(&b); !slices.Equal(wake, []int{7}) {
				t.Errorf("woke %v, want [7]", wake)
			}
		})
	}
}

// Reject leaving a held plan until the next resync once the implementations
// ahead of it no longer wait, or waking it while they still do.
func TestHeldPlanWakesWhenTheBacklogFalls(t *testing.T) {
	v := view(config.Limits{OpenPRs: 1, PlannedAhead: 1})
	var b Board
	b.Note(v, waiting(11, 81, false))
	for _, n := range []int{8, 9} {
		b.Settle(v, Outcome{Issue: n, Implements: true})
	}
	if wake := b.Settle(v, Outcome{Issue: 7, PlanWait: true}); len(wake) != 0 {
		t.Fatalf("woke %v while two implementations wait", wake)
	}

	if wake := b.StandDown(v, 8); len(wake) != 0 {
		t.Errorf("woke %v while an implementation still waits", wake)
	}
	if wake := b.StandDown(v, 9); !slices.Equal(wake, []int{7}) {
		t.Errorf("woke %v, want [7]", wake)
	}
}

// Reject recording a held plan without rechecking it: capacity that freed
// after the pass read it would wake nothing, and the plan would wait for the
// next resync.
func TestPlanHeldAfterCapacityFreedWakesAtOnce(t *testing.T) {
	var b Board

	wake := b.Settle(view(config.Limits{OpenPRs: 1, PlannedAhead: 1}), Outcome{Issue: 7, PlanWait: true})

	if !slices.Equal(wake, []int{7}) {
		t.Errorf("woke %v, want [7]", wake)
	}
}

// Reject waking every waiter on every resync, or waking only when an entry
// drops, which misses late cap waits and newly urgent issues.
func TestResyncWakesCapacityWaitsThatCanProceed(t *testing.T) {
	for _, tc := range []struct {
		name            string
		dropPR          bool
		freedBeforeWait bool
		holdPlan        bool
		promote         bool
		notReady        bool
		want            []int
	}{
		{name: "listing drops the counted PR", dropPR: true, holdPlan: true, want: []int{7, 9}},
		{name: "place freed before the capped pass settled", freedBeforeWait: true, want: []int{7}},
		{name: "cap remains full", holdPlan: true},
		{name: "only the newly urgent issue can pass the full cap", promote: true, want: []int{7}},
		{name: "capped issue is no longer ready", dropPR: true, notReady: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b Board
			limits := config.Limits{OpenPRs: 1, PlannedAhead: 1}
			v := view(limits)
			b.Note(v, waiting(11, 81, false))
			if tc.freedBeforeWait {
				b.Note(v, Sighting{Issue: 7, AwaitingPR: true})
				b.Note(v, Sighting{Issue: 11})
			}
			b.Settle(v, Outcome{Issue: 7, CapWait: true})
			if tc.holdPlan {
				if wake := b.Settle(v, Outcome{Issue: 9, PlanWait: true}); len(wake) != 0 {
					t.Fatalf("plan woke while the cap was full: %v", wake)
				}
			}
			if tc.promote {
				b.Settle(v, Outcome{Issue: 8, CapWait: true})
				v = view(limits, backlog.Key{Number: 7, Priority: backlog.P0})
			}

			v.Selected = map[int]bool{7: true, 8: tc.promote, 9: tc.holdPlan, 11: true}
			wake := b.Resync(v, Listing{
				Ready:    map[int]bool{7: !tc.notReady, 8: tc.promote, 9: tc.holdPlan},
				Selected: v.Selected,
				WithPR:   map[int]bool{11: !tc.dropPR && !tc.freedBeforeWait},
			})
			slices.Sort(wake)
			if !slices.Equal(wake, tc.want) {
				t.Errorf("resync woke %v, want %v", wake, tc.want)
			}
		})
	}
}
