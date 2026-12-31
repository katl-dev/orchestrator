package scope

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/internal/holdtest"
	"github.com/katl-dev/orchestrator/controlplane/release"
	"github.com/katl-dev/orchestrator/controlplane/selection"
	"github.com/katl-dev/orchestrator/controlplane/workitem"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
)

// Reject leaving admitted work out of the order, ranking by issue number
// inside a release, or admitting in a different order from the one published.
func TestScopePublishesReleaseWorkOrder(t *testing.T) {
	for _, tc := range []struct {
		name            string
		alreadyAdmitted bool
		wantAdmissions  []string
	}{
		{name: "new work", wantAdmissions: []string{"9 admitted at place 1", "7 admitted at place 2", "3 admitted at place 3"}},
		{name: "mixed work", alreadyAdmitted: true, wantAdmissions: []string{"9 admitted at place 1", "3 admitted at place 3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := recordedStore(t, "[scope]\nmilestone = \"next-release\"\n")
			milestone := github.Milestone{Number: 4, Title: "next-release"}
			record := release.Record{Key: "4-0", Milestone: 4, Issue: github.KeyedCreate{ObjectID: 42}, Plan: []int{7, 3}}
			data, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Write(t.Context(), controlplane.Key{Kind: controlplane.Release, ID: record.Key}, controlplane.Change{
				Phase: string(release.Working),
				Data:  data,
				Cause: "seed release in work",
			}); err != nil {
				t.Fatal(err)
			}

			source := &fakeSource{open: []github.Issue{
				{Number: 3, Milestone: milestone},
				{Number: 7, Milestone: milestone},
				{Number: 9, FieldValues: map[string]string{"Urgency": "p0"}},
				{Number: 10, Milestone: milestone, Labels: map[string]github.Attribution{issues.ActionNeededLabel: {Actor: github.Actor{ID: maintainerID}}}},
				{Number: 11, Milestone: milestone, Labels: map[string]github.Attribution{selection.SkipLabel: {}}},
				{Number: 12, Milestone: milestone, BlockedBy: []github.IssueRef{{Number: 11, Repository: repository}}},
				{Number: 13, Milestone: milestone},
				{Number: 14, Milestone: milestone},
				{Number: 15, Milestone: milestone},
			}}
			for _, n := range []int{10, 11, 12} {
				seedOrderedWorkItem(t, store, n, "admitted")
			}
			seedOrderedWorkItem(t, store, 13, controlplane.WorkItemDone)
			seedOrderedWorkItem(t, store, 14, controlplane.WorkItemWaitMaintainer)
			if tc.alreadyAdmitted {
				seedOrderedWorkItem(t, store, 7, "admitted")
			}
			holds, err := decisions.New(store, holdtest.NewGitHub(), nil, decisions.Config{Prefix: issues.ToolPrefix})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := holds.Hold(t.Context(), decisions.HoldRequest{
				Number:   15,
				Category: decisions.HoldSpend,
				Cause:    "fixture",
				What:     "Wait for a budget decision.",
			}); err != nil {
				t.Fatal(err)
			}

			before := len(events(t, store))
			pass(t, setupScope(store, source, &fakeAdmitter{}))
			checkPublishedOrder(t, store, []controlplane.Ranked{
				{Number: 9, Place: 1, Top: true, DecidedBy: "top priority"},
				{Number: 7, Place: 2, DecidedBy: "release in work"},
				{Number: 3, Place: 3},
			})
			var admissions []string
			for _, event := range events(t, store)[before:] {
				admissions = append(admissions, event.ResourceID+" "+event.Cause)
			}
			if !slices.Equal(admissions, tc.wantAdmissions) {
				t.Errorf("admissions = %v, want %v", admissions, tc.wantAdmissions)
			}
		})
	}
}

// Reject ranking open pull requests or unsettled implementations with unstarted
// work, ranking by settled attempts, or counting a fork's matching branch.
func TestScopeRanksWorkWithoutAPlanningNeedFirst(t *testing.T) {
	store := recordedStore(t, "")
	source := &fakeSource{
		open: []github.Issue{
			{Number: 1, FieldValues: map[string]string{"Urgency": "p1"}},
			{Number: 2, FieldValues: map[string]string{"Urgency": "p2"}},
			{Number: 3, FieldValues: map[string]string{"Urgency": "p2"}},
			{Number: 4, FieldValues: map[string]string{"Urgency": "p1"}},
			{Number: 5, FieldValues: map[string]string{"Urgency": "p1"}},
		},
		prs: []github.PR{
			{Number: 30, HeadRef: workitem.Branch(3)},
			{Number: 40, HeadRef: workitem.Branch(4), IsCrossRepository: true},
		},
	}
	seedOrderedWorkItem(t, store, 1, "admitted")
	seedOrderedWorkItem(t, store, 2, "admitted")
	seedOrderedWorkItem(t, store, 5, "admitted")
	plan, err := store.GrantAttempt(t.Context(), controlplane.Grant{WorkItem: "2", Role: "planner"})
	if err != nil {
		t.Fatal(err)
	}
	if _, apply, err := store.EndAttempt(t.Context(), plan.ID, controlplane.AttemptResult{Outcome: measures.OutcomeDone}); err != nil || !apply {
		t.Fatalf("end planner attempt: apply = %t, err = %v", apply, err)
	}
	if _, err := store.SettleApplied(t.Context(), plan.ID); err != nil {
		t.Fatal(err)
	}
	settled, err := store.GrantAttempt(t.Context(), controlplane.Grant{WorkItem: "1", Role: "implementer"})
	if err != nil {
		t.Fatal(err)
	}
	if _, apply, err := store.EndAttempt(t.Context(), settled.ID, controlplane.AttemptResult{Outcome: measures.OutcomeDone}); err != nil || !apply {
		t.Fatalf("end implementer attempt: apply = %t, err = %v", apply, err)
	}
	if _, err := store.SettleApplied(t.Context(), settled.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GrantAttempt(t.Context(), controlplane.Grant{WorkItem: "5", Role: "implementer"}); err != nil {
		t.Fatal(err)
	}
	pass(t, setupScope(store, source, &fakeAdmitter{}))
	checkPublishedOrder(t, store, []controlplane.Ranked{
		{Number: 5, Place: 1, DecidedBy: "priority"},
		{Number: 3, Place: 2, DecidedBy: "needs a planner run"},
		{Number: 2, Place: 3, DecidedBy: "needs a planner run"},
		{Number: 1, Place: 4, DecidedBy: "number"},
		{Number: 4, Place: 5},
	})
}

func seedOrderedWorkItem(t *testing.T, store *controlplane.Store, n int, phase string) {
	t.Helper()
	if _, err := store.Write(t.Context(), controlplane.IssueKey(n), controlplane.Change{
		Phase: phase,
		Cause: "seed WorkItem",
	}); err != nil {
		t.Fatal(err)
	}
}

func checkPublishedOrder(t *testing.T, store *controlplane.Store, want []controlplane.Ranked) {
	t.Helper()
	if order, published := store.WorkOrder(); !published || !slices.Equal(order, want) {
		t.Fatalf("work order = %+v, published = %t, want %+v", order, published, want)
	}
}
