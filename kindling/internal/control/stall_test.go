package control

import (
	"context"
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func stallIssue(n int, labels ...string) github.Issue {
	i := githubtest.Labelled(n, labels...)
	i.ID, i.State, i.User.Login = int64(n)*1000, "open", "me"
	return i
}

// Reject treating a blocker with a held PR as able to progress.
func TestResyncClassifiesBlockerHeldOnPullRequest(t *testing.T) {
	f := priorityFixture(t, issue.LabelTask)
	f.s.setSlots(0)
	f.add(githubtest.Labelled(13, issue.LabelTask))
	f.edit(func(st *githubtest.State) {
		pr := githubtest.OpenPR("head", false)
		pr.Head.Ref = issue.BranchName(13)
		pr.Labels = []github.Label{{Name: issue.LabelActionNeeded}}
		st.PR = pr
		st.Edges = map[int][]int{7: {13}}
	})

	f.s.resync(context.Background())
	ends := f.s.snapshot().DeadEnds
	if len(ends) != 1 || ends[0].Number != 13 || ends[0].Reason != "is Action needed" ||
		!slices.Equal(ends[0].Holds, []int{7}) || !f.s.snapshot().Stalled {
		t.Errorf("resync reported %+v, want a stall on #13 holding #7", ends)
	}
}

// Reject stopping selection at a design or marking its spike a dead end.
func TestResyncSelectsSpikeBehindDesign(t *testing.T) {
	f := priorityFixture(t, issue.LabelTask)
	f.s.setSlots(0)
	f.add(githubtest.Labelled(13, "kind/design"))
	f.add(githubtest.Labelled(14, "kind/spike"))
	f.add(githubtest.Labelled(15, "kind/spike"))
	f.edit(func(st *githubtest.State) { st.Edges = map[int][]int{7: {13}, 13: {14}, 14: {15}} })

	f.s.resync(context.Background())
	if !f.s.poll.selected[14] || !f.s.poll.selected[15] || len(f.s.snapshot().DeadEnds) != 0 {
		t.Errorf("selection = %v, dead ends = %+v", f.s.poll.selected, f.s.snapshot().DeadEnds)
	}
}
