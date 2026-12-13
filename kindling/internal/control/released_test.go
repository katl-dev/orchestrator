package control

import (
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

var blockedNeed = &Need{
	Kind: needPrerequisite, Summary: "Blocked by #30, #31: both change the queue",
	What: "The queue needs the typed Need.", Why: "The planner cannot change two issues' code.",
}

// stoppedBy is the ledger of a hold that the maintainer released.
func stoppedBy(role string, need *Need) []Attempt {
	return []Attempt{
		{Role: role, Outcome: outcomeStopped, Need: need},
		{Role: config.RoleTriager, Outcome: outcomeDone, Triage: &Triage{Action: triageMaintainer}},
		{Role: roleKindling, Outcome: outcomeEscalated},
		{Role: roleKindling, Outcome: outcomeReleased},
	}
}

func TestNeedNamedIssues(t *testing.T) {
	for _, tc := range []struct {
		name string
		need Need
		want []int
	}{
		{"summary list", Need{Summary: "Blocked by #30, #31: x"}, []int{30, 31}},
		{"issue and summary without duplicates, zero or itself", Need{Issue: 31, Summary: "Blocked by #7, #30, #31: x"}, []int{31, 30}},
		// A number that the summary mentions elsewhere is not a named blocker.
		{"other summary", Need{Summary: "Needs #30 first"}, nil},
		{"list after the prefix", Need{Summary: "Blocked by #30: see #31"}, []int{30}},
	} {
		if got := tc.need.namedIssues(7); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestReleasedPrerequisite(t *testing.T) {
	other := &Need{Kind: needDesign, Summary: "Blocked by #30: x"}
	for _, tc := range []struct {
		name     string
		attempts []Attempt
		want     bool
	}{
		{"planner prerequisite", stoppedBy(config.RolePlanner, blockedNeed), true},
		{"another kind of need", stoppedBy(config.RolePlanner, other), false},
		{"not the last entry", append(stoppedBy(config.RolePlanner, blockedNeed), Attempt{Role: config.RoleImplementer, Outcome: outcomeFailed}), false},
		{"an attempt between the stop and the hold", append([]Attempt{{Role: config.RoleImplementer, Outcome: outcomeStopped, Need: blockedNeed}, {Role: config.RoleImplementer, Outcome: outcomeFailed}}, stoppedBy(config.RolePlanner, other)[1:]...), false},
	} {
		if got := (Ledger{Attempts: tc.attempts}).releasedPrerequisite() != nil; got != tc.want {
			t.Errorf("%s: found = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestDeriveReleasedPrerequisite(t *testing.T) {
	limits := withTriage
	released := func(role string, need *Need) Ledger { return Ledger{Attempts: stoppedBy(role, need)} }
	replan := &Attempt{Triage: &Triage{Action: triageChange}}
	other := &Need{Kind: needDesign, Summary: "Blocked by #30: x"}

	for _, tc := range []struct {
		name string
		o    observed
		want actionKind
	}{
		{"triage instead of the same plan", observed{issue: openIssue(), namedOpen: []int{30}, ledger: released(config.RolePlanner, blockedNeed)}, actTriage},
		{"inside a replan", observed{issue: openIssue(), replan: replan, namedOpen: []int{30}, ledger: released(config.RolePlanner, blockedNeed)}, actTriage},
		{"a blocker GitHub records", observed{issue: openIssue(), blockedBy: []int{30}, namedOpen: []int{30}, ledger: released(config.RolePlanner, blockedNeed)}, actWait},
		{"every named issue closed", observed{issue: openIssue(), ledger: released(config.RolePlanner, blockedNeed)}, actPlan},
		{"another kind of stop", observed{issue: openIssue(), ledger: released(config.RolePlanner, other)}, actPlan},
	} {
		got := derive(tc.o, limits)
		if got.kind != tc.want {
			t.Errorf("%s: %v (%s), want %v", tc.name, got.kind, got.reason, tc.want)
		}
	}
}

func TestReleasedPrerequisiteApplies(t *testing.T) {
	open := &github.PR{State: "open"}
	for _, tc := range []struct {
		name string
		o    observed
		role string
		want bool
	}{
		{"planner", observed{}, config.RolePlanner, true},
		{"planner with a kept pull request", observed{pr: open}, config.RolePlanner, true},
		{"implementer without a pull request", observed{}, config.RoleImplementer, true},
		{"implementer with an open pull request", observed{pr: open}, config.RoleImplementer, false},
		// Only a final triage is left, which would hand the issue straight back.
		{"at the generation bound", observed{generation: maxTriageGeneration}, config.RolePlanner, false},
	} {
		tc.o.issue, tc.o.ledger = openIssue(), Ledger{Attempts: stoppedBy(tc.role, blockedNeed)}
		if got := tc.o.releasedPrerequisite() != nil; got != tc.want {
			t.Errorf("%s: applies = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func releasedFixture(t *testing.T, results ...string) (*fixture, *scriptedReviewer) {
	f, h := replanFixture(t, results)
	f.add(github.Issue{Number: 30, State: "closed"})
	f.add(github.Issue{Number: 31})
	f.record(stoppedBy(config.RolePlanner, blockedNeed)...)
	return f, h
}

func TestReleasedPrerequisiteObservation(t *testing.T) {
	t.Run("only the second named issue is open", func(t *testing.T) {
		f, _ := releasedFixture(t)
		if got := f.next(); got.kind != actTriage {
			t.Fatalf("next = %v (%s), want triage", got.kind, got.reason)
		}
	})
	t.Run("every named issue closed", func(t *testing.T) {
		f, _ := releasedFixture(t)
		f.add(github.Issue{Number: 31, State: "closed"})
		if got := f.next(); got.kind != actPlan {
			t.Fatalf("next = %v (%s), want plan", got.kind, got.reason)
		}
	})
	t.Run("a number that does not exist counts as closed", func(t *testing.T) {
		f, _ := releasedFixture(t)
		f.record(stoppedBy(config.RolePlanner, &Need{Kind: needPrerequisite, Summary: "Blocked by #99:"})...)
		if got := f.next(); got.kind != actPlan {
			t.Fatalf("next = %v (%s), want plan", got.kind, got.reason)
		}
	})
	t.Run("a blocker GitHub already records", func(t *testing.T) {
		f, _ := releasedFixture(t)
		f.edit(func(st *ghState) { st.Blockers = []github.Issue{{Number: 31, State: "open"}} })
		if got := f.next(); got.kind != actWait || !strings.Contains(got.reason, "blocked by #31") {
			t.Fatalf("next = %v (%s), want wait on #31", got.kind, got.reason)
		}
	})
}

// Triage is asked once: when it says to go ahead, the planner runs, and its
// brief shows why the issue stopped although the history starts at the release.
func TestTriageAfterReleasedPrerequisite(t *testing.T) {
	f, h := releasedFixture(t, marshal(t, Triage{Action: triageRetry, Defect: defectNone, Reason: "The maintainer said to go ahead."}))

	f.replanStep(actTriage)
	if len(h.specs) != 1 {
		t.Fatalf("%d harness calls, want the triager's only", len(h.specs))
	}
	briefHas(t, h.specs[0].Brief, []string{
		blockedNeed.What, blockedNeed.Why, "released the hold while #31", "remained open",
	}, []string{"#30,"})

	f.replanStep(actUnblock)
	if got := f.next(); got.kind != actPlan {
		t.Fatalf("after triage retried, next = %v (%s), want plan", got.kind, got.reason)
	}
	if n := (Ledger{Attempts: f.ledger()}).triages(); n != 1 {
		t.Errorf("triages since the release = %d, want 1", n)
	}
}
