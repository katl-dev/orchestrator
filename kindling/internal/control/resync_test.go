package control

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// A resync must not reconcile a ready issue that nothing it reads has changed
// since its last reconcile, which spends a GitHub read per issue per poll. It
// must still reconcile one that changed, one with a pull request, whose checks
// and reviews do not move the issue, and every issue at the sweep.
func TestResyncReconcilesOnlyWhatChanged(t *testing.T) {
	f := priorityFixture(t, labelTask)
	f.s.cfg.Slots = 0 // reconcile only asks for a slot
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
