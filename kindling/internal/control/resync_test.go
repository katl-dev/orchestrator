package control

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Reject per-waiter reports, divergent waiting reasons, and a stall that
// persists when a selected task gets a pull request. The fake also records
// every GitHub mutation.
func TestResyncReportsStalledSelection(t *testing.T) {
	f := priorityFixture(t, labelTask)
	f.add(labelled(25, labelTask))
	f.add(labelled(30, labelTask))
	f.add(labelled(13, labelTask, "kindling/skip"))
	f.edit(func(st *ghState) { st.Edges = map[int][]int{7: {13}, 25: {13}, 30: {13}} })

	ctx := context.Background()
	f.s.resync(ctx)
	st := f.s.snapshot()
	if !st.Stalled || len(st.DeadEnds) != 1 || st.DeadEnds[0].Number != 13 ||
		!slices.Equal(st.DeadEnds[0].Holds, []int{7, 25, 30}) {
		t.Fatalf("stalled = %v, dead ends = %+v, want #13 holding #7, #25 and #30", st.Stalled, st.DeadEnds)
	}
	for _, n := range []int{7, 25, 30} {
		k := slices.IndexFunc(st.Issues, func(i IssueState) bool { return i.Number == n })
		if k < 0 || !strings.Contains(st.Issues[k].Reason, "not worked: carries `kindling/skip`") {
			t.Errorf("status for #%d lacks its blocker's reason: %+v", n, st.Issues)
		}
	}

	f.edit(func(st *ghState) {
		pr := *openPR("h1", true)
		pr.Head.Ref = branchName(25)
		st.OtherPRs = []github.PR{pr}
	})
	f.s.resync(ctx)
	if st := f.s.snapshot(); st.Stalled {
		t.Error("selection is stalled with an open PR on #25")
	}
	if writes := f.state().Writes; len(writes) != 0 {
		t.Errorf("resync wrote to GitHub: %v", writes)
	}
}

// Reject replacing the last complete report with an incomplete resync.
func TestResyncKeepsReportWhenLineageUnreadable(t *testing.T) {
	f := priorityFixture(t, labelTask)
	f.add(labelled(13, "kindling/skip"))
	f.edit(func(st *ghState) { st.Edges = map[int][]int{7: {13}} })
	ctx := context.Background()
	f.s.resync(ctx)
	before := f.s.snapshot()
	if !before.Stalled || len(before.DeadEnds) != 1 {
		t.Fatalf("initial report: stalled = %v, dead ends = %+v", before.Stalled, before.DeadEnds)
	}

	f.edit(func(st *ghState) {
		st.Edges = nil
		st.Parents = map[int]int{7: 99} // the fake has no issue 99 to read
	})
	f.s.resync(ctx)
	after := f.s.snapshot()
	if after.Stalled != before.Stalled || !reflect.DeepEqual(after.DeadEnds, before.DeadEnds) {
		t.Errorf("incomplete resync replaced report: stalled = %v, dead ends = %+v", after.Stalled, after.DeadEnds)
	}
}

// Reject reporting the cycle without spelling out its dependency edges.
func TestResyncSpellsOutDependencyCycle(t *testing.T) {
	f := priorityFixture(t, labelTask)
	f.add(labelled(3, labelTask))
	f.add(labelled(5, labelTask))
	f.edit(func(st *ghState) { st.Edges = map[int][]int{3: {5}, 5: {7}, 7: {3}} })

	f.s.resync(context.Background())
	st := f.s.snapshot()
	const want = "#3 is blocked by #5; #5 is blocked by #7; #7 is blocked by #3"
	if len(st.Cycles) != 1 || st.Cycles[0].Text != want || !slices.Equal(st.Cycles[0].Members, []int{3, 5, 7}) {
		t.Errorf("cycles = %+v, want %q", st.Cycles, want)
	}
}

// A resync must not reconcile a ready issue that nothing it reads has changed
// since its last reconcile, which spends a GitHub read per issue per poll. It
// must still reconcile one that changed, one with a pull request, whose checks
// and reviews do not move the issue, and every issue at the sweep.
func TestResyncReconcilesOnlyWhatChanged(t *testing.T) {
	f := priorityFixture(t, labelTask)
	f.s.config().Slots = 0 // reconcile only asks for a slot
	base := time.Date(2026, 12, 8, 21, 0, 0, 0, time.UTC)
	f.edit(func(st *ghState) { st.Issue.UpdatedAt = base })
	f.add(github.Issue{Number: 11, Labels: []github.Label{{Name: labelTask}}, UpdatedAt: base})
	f.add(github.Issue{Number: 12, Labels: []github.Label{{Name: labelTask}}, UpdatedAt: base})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resync := func() []int {
		t.Helper()
		f.s.resync(ctx)
		var got []int
		for f.s.queue.len() > 0 {
			n := nextPriorityIssue(t, ctx, f.s)
			if err := f.s.reconcileListed(ctx, n); err != nil {
				t.Fatalf("reconcile #%d: %v", n, err)
			}
			f.s.queue.done(n)
			got = append(got, n)
		}
		slices.Sort(got)
		return got
	}

	first := resync()
	unchanged := resync()
	f.edit(func(st *ghState) { st.update(11, func(i *github.Issue) { i.UpdatedAt = base.Add(time.Minute) }) })
	changed := resync()
	f.edit(func(st *ghState) {
		pr := *openPR("h1", true)
		pr.Head.Ref = branchName(12)
		st.OtherPRs = append(st.OtherPRs, pr)
	})
	// Queued only: reconciling the pull request would take steps on it.
	f.s.resync(ctx)
	var withPR []int
	for f.s.queue.len() > 0 {
		n := nextPriorityIssue(t, ctx, f.s)
		f.s.queue.done(n)
		withPR = append(withPR, n)
	}
	f.s.swept = time.Now().Add(-sweepInterval)
	swept := resync()

	if !slices.Equal(first, []int{7, 11, 12}) {
		t.Errorf("first resync reconciled %v, want every ready issue", first)
	}
	if len(unchanged) != 0 {
		t.Errorf("an unchanged resync reconciled %v, want none", unchanged)
	}
	if !slices.Equal(changed, []int{11}) {
		t.Errorf("after #11 changed the resync reconciled %v, want [11]", changed)
	}
	if !slices.Equal(withPR, []int{12}) {
		t.Errorf("after #12 opened a pull request the resync queued %v, want [12]", withPR)
	}
	if !slices.Contains(swept, 7) || !slices.Contains(swept, 11) {
		t.Errorf("the sweep reconciled %v, want every ready issue", swept)
	}
}
