package workitem

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review/spread"
)

type costHistory struct {
	t   *testing.T
	prs []github.PR
}

func (h costHistory) MergeHistory(_ context.Context, base string, commits []string) ([]github.PR, error) {
	h.t.Helper()
	if base != "trunk" || !slices.Equal(commits, []string{"squash", "direct", "fork", "manual", "head"}) {
		h.t.Fatalf("history request %q %v", base, commits)
	}
	return h.prs, nil
}

// A squash is joined by its merge commit, and only a repository-local
// WorkItem branch earns attribution. The preceding merge need not appear
// among the requested changes.
func TestObserveChangeCostsJoinsMergeCommitAndWorkBranch(t *testing.T) {
	store := fixtureStore(t)
	ctx := t.Context()
	record, err := store.GrantAttempt(ctx, controlplane.Grant{
		WorkItem: "7",
		Role:     "reviewer",
		Charged:  []int{7},
		Rates:    map[string]agent.Price{"model": {Input: 3}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, apply, err := store.EndAttempt(ctx, record.ID, controlplane.AttemptResult{
		Outcome:       measures.OutcomeDone,
		UsageSequence: 1,
		UsageFinal:    true,
		Usage:         map[string]agent.Tokens{"model": {Input: 1_000_000}},
	}); err != nil || !apply {
		t.Fatalf("end: %t %v", apply, err)
	}
	when := record.Granted.Add(time.Minute)
	history := costHistory{
		t: t,
		prs: []github.PR{
			{Number: 40, HeadRef: Branch(7), BaseRef: "release", MergeOID: "old", Merged: true, MergedAt: record.Granted.Add(-time.Hour)},
			{Number: 41, HeadRef: Branch(7), BaseRef: "trunk", MergeOID: "squash", HeadOID: "head", Merged: true, MergedAt: when},
			{Number: 42, HeadRef: Branch(7), BaseRef: "trunk", MergeOID: "fork", IsCrossRepository: true, Merged: true, MergedAt: record.Granted.Add(time.Second)},
			{Number: 43, HeadRef: "human", BaseRef: "trunk", MergeOID: "manual", Merged: true, MergedAt: when},
		},
	}
	changes := []spread.Change{{Commit: "squash"}, {Commit: "direct"}, {Commit: "fork"}, {Commit: "manual"}, {Commit: "head"}}
	if err := ObserveChangeCosts(ctx, store, history, "trunk", changes); err != nil {
		t.Fatal(err)
	}
	got := changes[0]
	if got.PR != 41 || got.Cost.Dollars == nil || *got.Cost.Dollars != 3 ||
		got.Cost.Attempts == nil || *got.Cost.Attempts != 1 || got.Cost.FixRounds == nil || *got.Cost.FixRounds != 0 {
		t.Fatalf("squash cost = %+v", got)
	}
	for i, pr := range []int{0, 42, 43, 0} {
		got := changes[i+1]
		if got.PR != pr || got.Cost != (spread.Cost{}) {
			t.Errorf("change %s = %+v, want PR %d and unknown cost", got.Commit, got, pr)
		}
	}
}
