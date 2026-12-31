package release

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/heads"
	"github.com/katl-dev/orchestrator/controlplane/internal/githubtest"
	"github.com/katl-dev/orchestrator/controlplane/selection"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
)

func planningFixture(t *testing.T, size int) (*fixture, *Record) {
	t.Helper()
	f, rec := plannerFixture(t, size)
	key := controlplane.Key{Kind: controlplane.Release, ID: rec.Key}
	row, err := read(t.Context(), f.store, key)
	if err != nil {
		t.Fatal(err)
	}
	row.Round = 1
	if err := row.save(t.Context(), f.store, Planning, ""); err != nil {
		t.Fatal(err)
	}
	// The rank-order cases start after the planner stopped.
	err = f.leases.Want(controlplane.Job{
		Grant: controlplane.Grant{
			WorkItem:  row.plannerItem(),
			Role:      roles.ReleasePlannerRole,
			Profile:   "fake/model/default",
			Charged:   []int{int(rec.Issue.ObjectID)},
			StartHead: "planning-config",
		},
		Owner:      controlplane.Release,
		Generation: 1,
		Slots:      map[string]int{"agent": 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.reportPlanner(f.plannerGrant(1), measures.OutcomeStopped, "", "")
	return f, &row.Record
}

func plannerFixture(t *testing.T, size int) (*fixture, *Record) {
	t.Helper()
	f := setup(t)
	cfg := strings.Replace(baseConfig, `options = ["p0"]`, `options = ["p0", "p1"]`, 1) +
		"\n[intake]\nrequired_section = \"Acceptance criteria\"\n" +
		strings.Replace(releaseConfig, "[release]\n", fmt.Sprintf("[release]\nsize = %d\n", size), 1)
	if err := f.store.RecordTarget([]byte(cfg), "planning-config"); err != nil {
		t.Fatal(err)
	}
	f.checkpointControl()
	f.pass(controlplane.ReleaseKey)
	f.rowPass()
	f.enableRoleLeases(roles.ReleasePlannerRole)
	return f, f.release(Planning)
}

func timedPlanningFixture(t *testing.T, size int) (*fixture, *Record, time.Time) {
	t.Helper()
	f, rec := planningFixture(t, size)
	opened := f.now()
	f.issue(int(rec.Issue.ObjectID)).Created = opened
	return f, rec, opened
}

func (f *fixture) resync() {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.t.Context(), 5*time.Second)
	defer cancel()
	f.cache = github.NewCache(f.client, nil, func([]byte, string) error {
		cancel()
		return nil
	})
	f.admitter = admission.New(f.cache, f.client, heads.New(f.store, f.client), []int64{maintainer})
	f.cache.Run(ctx, slog.New(slog.NewTextHandler(f.t.Output(), nil)))
	if !f.cache.HasResynced() {
		f.t.Fatal("repository cache did not resync")
	}
}

func (f *fixture) addCandidate(n, milestone int, priority string, labels ...string) {
	f.api.Issues = append(f.api.Issues, githubtest.TestIssue{
		PostedIssue: githubtest.PostedIssue{Number: n, Milestone: milestone, Labels: labels},
		AuthorID:    maintainer,
		State:       "OPEN",
	})
	if priority != "" {
		f.api.FieldValues[n] = map[string]string{"Priority": priority}
	}
}

func (f *fixture) setBlockers(n int, blockers ...int) {
	for _, b := range blockers {
		f.api.Blockers[n] = append(f.api.Blockers[n], github.IssueRef{Number: b, Repository: repository})
	}
}

func (f *fixture) setPlacement(n int, action string, actor int64, title string) {
	f.setTimedPlacement(n, action, actor, title, time.Time{})
}

func (f *fixture) setTimedPlacement(n int, action string, actor int64, title string, at time.Time) {
	event := github.IssueEvent{Event: action, CreatedAt: at}
	event.Actor.ID = actor
	event.Milestone.Title = title
	f.api.IssueEvents[n] = append(f.api.IssueEvents[n], event)
}

func (f *fixture) issue(n int) *githubtest.TestIssue {
	f.t.Helper()
	for i := range f.api.Issues {
		if f.api.Issues[i].Number == n {
			return &f.api.Issues[i]
		}
	}
	f.t.Fatalf("missing issue #%d", n)
	return nil
}

func (f *fixture) assertPlan(rec *Record, want ...int) {
	f.t.Helper()
	f.assertPlanWithSummary(rec, "", want...)
}

func (f *fixture) assertPlanWithSummary(rec *Record, summary string, want ...int) {
	f.t.Helper()
	if rec.Plan == nil || !slices.Equal(rec.Plan, want) {
		f.t.Fatalf("recorded plan = %#v, want %v", rec.Plan, want)
	}
	var lines []string
	for i, n := range want {
		if got := f.issue(n).Milestone; got != rec.Milestone {
			f.t.Errorf("issue #%d milestone = %d, want %d", n, got, rec.Milestone)
		}
		lines = append(lines, fmt.Sprintf("%d. #%d", i+1, n))
	}
	if len(lines) > 0 {
		lines = append(lines, "")
	}
	if summary != "" {
		lines = append(lines, "## Summary", "", summary, "")
	}
	lines = append(lines, issues.Marker(issues.ToolPrefix, issueKind, rec.Key))
	issue := f.issue(int(rec.Issue.ObjectID))
	if want := strings.Join(lines, "\n"); issue.Body != want || issue.Milestone != rec.Milestone {
		f.t.Errorf("release issue = %+v, want milestone %d and body %q", issue, rec.Milestone, want)
	}
}

// Reject ranking only ready work, ignoring open pull requests, and writing the
// release issue or its milestones again after the plan has been recorded.
func TestReleasePlansInRankOrder(t *testing.T) {
	f, _ := planningFixture(t, 8)
	f.addCandidate(10, 0, "p1")
	f.addCandidate(11, 0, "p0")
	f.addCandidate(12, 0, "")
	f.addCandidate(13, 0, "p1", "design")
	f.addCandidate(14, 0, "")
	f.setBlockers(12, 13)
	f.api.PullRequests = []github.PR{{Number: 80, HeadRef: f.branch(12), State: "OPEN"}}
	f.resync()

	f.rowPass()
	f.assertPlan(f.release(Working), 11, 13, 12, 10, 14)
	writes := len(f.api.Writes)
	f.rowPass()
	if got := len(f.api.Writes); got != writes {
		t.Fatalf("repeat wrote %v", f.api.Writes[writes:])
	}
}

// Reject ranking by attempt history, accepting superseded or unapplied plans,
// or using a journey planner's result in place of a delivery plan.
func TestReleasePlanRanksLatestAppliedDeliveryPlanFirst(t *testing.T) {
	f, _ := planningFixture(t, 8)
	for _, n := range []int{10, 11, 12, 13, 14} {
		f.addCandidate(n, 0, "p1")
	}
	recordPlanner := func(n int, outcome measures.Outcome, applied, journey bool) {
		t.Helper()
		grant := controlplane.Grant{WorkItem: controlplane.IssueKey(n).ID, Role: "planner"}
		if journey {
			grant.JourneyRequestGeneration = 1
		}
		attempt, err := f.store.GrantAttempt(t.Context(), grant)
		if err != nil {
			t.Fatal(err)
		}
		if _, apply, err := f.store.EndAttempt(t.Context(), attempt.ID, controlplane.AttemptResult{Outcome: outcome}); err != nil || !apply {
			t.Fatalf("end planner attempt: apply = %t, err = %v", apply, err)
		}
		if applied {
			if _, err := f.store.SettleApplied(t.Context(), attempt.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	recordPlanner(10, measures.OutcomeFailed, true, false)
	recordPlanner(11, measures.OutcomeDone, true, false)
	recordPlanner(11, measures.OutcomeFailed, true, true)
	recordPlanner(12, measures.OutcomeDone, true, false)
	recordPlanner(12, measures.OutcomeFailed, true, false)
	recordPlanner(13, measures.OutcomeDone, true, true)
	recordPlanner(14, measures.OutcomeDone, false, false)
	f.resync()

	f.rowPass()
	f.assertPlan(f.release(Working), 11, 10, 12, 13, 14)
}

// Reject ranking open pull requests with planned work, or treating every
// attempt as an implementation in flight.
func TestReleasePlanRanksInFlightWorkFirst(t *testing.T) {
	f, _ := planningFixture(t, 8)
	f.addCandidate(10, 0, "p1")
	for _, n := range []int{11, 12, 13, 14, 15, 16} {
		f.addCandidate(n, 0, "")
	}
	f.api.PullRequests = []github.PR{{Number: 80, HeadRef: f.branch(13), State: "OPEN"}}

	for _, tc := range []struct {
		number  int
		role    string
		settled bool
		journey int64
	}{
		{number: 10, role: "planner", settled: true},
		{number: 11, role: "planner", settled: true},
		{number: 12, role: "implementer"},
		{number: 14, role: "investigator"},
		{number: 15, role: "implementer", journey: 1},
		{number: 16, role: "implementer", settled: true},
	} {
		a, err := f.store.GrantAttempt(t.Context(), controlplane.Grant{
			WorkItem:                 controlplane.IssueKey(tc.number).ID,
			Role:                     tc.role,
			JourneyRequestGeneration: tc.journey,
		})
		if err != nil {
			t.Fatal(err)
		}
		if tc.settled {
			if _, apply, err := f.store.EndAttempt(t.Context(), a.ID, controlplane.AttemptResult{Outcome: measures.OutcomeDone}); err != nil || !apply {
				t.Fatalf("end attempt for #%d: apply = %t, err = %v", tc.number, apply, err)
			}
			if _, err := f.store.SettleApplied(t.Context(), a.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	f.resync()

	f.rowPass()
	f.assertPlan(f.release(Working), 12, 13, 14, 10, 11, 15, 16)
}

// Reject cutting before identifying mandatory issues and their transitive
// blockers, or dropping an unprioritized design that blocks selected work.
func TestReleasePlanProtectsRequiredWorkPastCut(t *testing.T) {
	f, rec := planningFixture(t, 2)
	for _, n := range []int{10, 11, 14} {
		f.addCandidate(n, 0, "p0")
	}
	f.addCandidate(15, 0, "p1")
	f.addCandidate(20, rec.Milestone, "p1")
	f.setPlacement(20, "milestoned", maintainer, milestoneTitle)
	f.addCandidate(21, 0, "", "design")
	f.addCandidate(22, 0, "")
	f.setBlockers(20, 21)
	f.setBlockers(21, 22)
	f.api.PullRequests = []github.PR{
		{Number: 80, HeadRef: f.branch(15), State: "OPEN"},
		{Number: 81, HeadRef: f.branch(20), State: "OPEN"},
	}
	f.resync()

	f.rowPass()
	f.assertPlan(f.release(Working), 10, 11, 14, 22, 21, 20)
	if got := f.issue(15).Milestone; got != 0 {
		t.Errorf("cut issue #15 was placed in milestone %d", got)
	}
}

// Reject clearing issues with started work, unknown placement, or maintainer
// placement, including after an App move between two release milestones.
func TestReleasePlanClearsOnlyUnstartedAppPlacements(t *testing.T) {
	f, rec := planningFixture(t, 1)
	m := rec.Milestone
	f.addCandidate(10, 0, "p0")
	for _, n := range []int{11, 12, 13, 14, 15, 17, 18, 19} {
		f.addCandidate(n, m, "p1", selection.SkipLabel)
	}
	f.addCandidate(16, m, "p1")
	for _, n := range []int{11, 12, 13, 14, 15, 16, 17} {
		f.setPlacement(n, "milestoned", githubtest.AppID, milestoneTitle)
	}
	f.addCandidate(20, m, "p1")
	f.setPlacement(20, "milestoned", maintainer, milestoneTitle)
	f.setPlacement(20, "demilestoned", githubtest.AppID, "v2026.12.1")
	f.setPlacement(20, "milestoned", githubtest.AppID, milestoneTitle)
	f.setPlacement(11, "milestoned", maintainer, "Backlog")
	f.setPlacement(11, "demilestoned", githubtest.AppID, "Backlog")
	f.setPlacement(11, "milestoned", githubtest.AppID, milestoneTitle)
	f.setPlacement(12, "milestoned", maintainer, "v2026.12.1")
	f.setPlacement(12, "demilestoned", githubtest.AppID, "v2026.12.1")
	f.setPlacement(12, "milestoned", githubtest.AppID, milestoneTitle)
	f.setPlacement(17, "milestoned", maintainer, "v2026.12.1")
	f.setPlacement(17, "demilestoned", maintainer, "v2026.12.1")
	f.setPlacement(17, "milestoned", githubtest.AppID, milestoneTitle)
	f.setPlacement(18, "milestoned", maintainer, milestoneTitle)
	f.setPlacement(19, "milestoned", 500, milestoneTitle)
	f.api.PullRequests = []github.PR{
		{Number: 90, HeadRef: f.branch(13), State: "CLOSED"},
		{Number: 91, HeadRef: f.branch(14), State: "OPEN"},
	}
	if _, err := f.store.GrantAttempt(t.Context(), controlplane.Grant{WorkItem: "15", Role: "implementer"}); err != nil {
		t.Fatal(err)
	}
	f.issue(controlNumber).Milestone = m
	f.setPlacement(controlNumber, "milestoned", githubtest.AppID, milestoneTitle)
	f.resync()

	f.rowPass()
	f.assertPlan(f.release(Working), 10, 20)
	for _, n := range []int{11, 16, 17} {
		if got := f.issue(n).Milestone; got != 0 {
			t.Errorf("App-placed unstarted issue #%d kept milestone %d", n, got)
		}
	}
	for _, n := range []int{controlNumber, 12, 13, 14, 15, 18, 19} {
		if got := f.issue(n).Milestone; got != m {
			t.Errorf("issue #%d has milestone %d, want %d", n, got, m)
		}
	}
}

// Reject extending selection through skipped, held, unadmitted or foreign
// release issues, and treating the release issue as a candidate.
func TestReleasePlanExcludesIneligibleIssues(t *testing.T) {
	f, rec := planningFixture(t, 20)
	f.addCandidate(10, 0, "p1")
	f.addCandidate(11, 0, "p0", selection.SkipLabel)
	f.addCandidate(12, 0, "p0")
	f.label(12, maintainer)
	f.addCandidate(13, 0, "p0")
	f.issue(13).AuthorID = 300
	f.addCandidate(14, 2, "p0")
	f.api.Milestones = append(f.api.Milestones, githubtest.TestMilestone{Number: 2, Title: "v2026.12.1"})
	other := storedRelease{Record: Record{Key: "2-0", Milestone: 2}}
	if err := other.save(t.Context(), f.store, Opening, "fixture release"); err != nil {
		t.Fatal(err)
	}
	f.addCandidate(15, 0, "p0")
	if _, _, err := f.holds.Hold(t.Context(), decisions.HoldRequest{
		Number:   15,
		Category: decisions.HoldSpend,
		Cause:    "fixture",
		What:     "Spend hold",
	}); err != nil {
		t.Fatal(err)
	}
	f.addCandidate(16, 0, "")
	f.issue(16).IssueType = "Epic"
	f.setBlockers(10, 11, 12, 13, 14, 15, 16, int(rec.Issue.ObjectID))
	f.resync()

	key := controlplane.Key{Kind: controlplane.Release, ID: rec.Key}
	f.pass(key)
	planned, err := read(t.Context(), f.store, key)
	if err != nil || planned.row.Phase != string(Working) {
		t.Fatalf("planned release = %+v, %v", planned, err)
	}
	f.assertPlan(&planned.Record, 10)
	if got := f.issue(14).Milestone; got != 2 {
		t.Errorf("issue #14 moved out of the other release to %d", got)
	}
}

// Reject persisting a plan from a partial read or starting work while the
// release is held, then verify that releasing the hold lets planning resume.
func TestReleasePlanWaitsForCachePriorityAndHold(t *testing.T) {
	f, rec := planningFixture(t, 8)
	f.addCandidate(10, 0, "p1")
	writes := len(f.api.Writes)
	f.rowPass()
	if f.release(Planning).Plan != nil || len(f.api.Writes) != writes {
		t.Fatal("planning before a cache resync changed the release")
	}

	f.resync()
	config := strings.Replace(baseConfig, `options = ["p0"]`, `options = ["p0", "missing"]`, 1) + releaseConfig
	if err := f.store.RecordTarget([]byte(config), "missing-field-option"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.reconcile(t.Context(), controlplane.Key{Kind: controlplane.Release, ID: rec.Key}); err == nil {
		t.Fatal("planning reported no error for an unreadable priority")
	}
	if f.release(Planning).Plan != nil || len(f.api.Writes) != writes {
		t.Fatal("planning with an unreadable priority changed the release")
	}

	f.target(true)
	for _, actor := range []int{maintainer, githubtest.AppID} {
		f.label(int(rec.Issue.ObjectID), actor)
		f.rowPass()
		if f.release(Held).Plan != nil || len(f.api.Writes) != writes {
			t.Fatalf("planning while held by %d changed the release", actor)
		}
	}
	f.label(int(rec.Issue.ObjectID), 0)
	f.rowPass()
	f.assertPlan(f.release(Working), 10)
}

// Reject recording before all writes finish or repeating one whose response
// was lost, whether the lost response was for a milestone or the plan body.
func TestReleasePlanResumesPartialApply(t *testing.T) {
	for _, failBody := range []bool{false, true} {
		t.Run(fmt.Sprintf("body=%v", failBody), func(t *testing.T) {
			f, rec := planningFixture(t, 2)
			n := int(rec.Issue.ObjectID)
			f.addCandidate(10, 0, "p0")
			f.addCandidate(11, 0, "p1")
			f.resync()

			f.api.LosePatchResponse = 10
			if failBody {
				f.api.LosePatchResponse = n
			}
			if _, err := f.reconcile(t.Context(), controlplane.Key{Kind: controlplane.Release, ID: rec.Key}); err == nil {
				t.Fatal("planning succeeded with a lost write response")
			}
			if f.release(Planning).Plan != nil || f.issue(10).Milestone != rec.Milestone {
				t.Fatal("the release did not retain its partial apply without a plan")
			}
			f.resync()
			f.rowPass()
			f.assertPlan(f.release(Working), 10, 11)
			want := []string{"milestone", "issue", "milestone-10-to-1", "milestone-11-to-1", fmt.Sprintf("body-%d", n)}
			if got := f.api.Writes; !slices.Equal(got, want) {
				t.Fatalf("writes after retry = %v, want %v", got, want)
			}
		})
	}
}

// Reject assuming the cached milestone is still current at write time.
func TestReleasePlanStopsWhenMilestoneChanges(t *testing.T) {
	f, rec := planningFixture(t, 2)
	f.addCandidate(10, 0, "p0")
	f.addCandidate(11, 0, "p1")
	f.resync()
	f.api.AfterWrite = func(write string) {
		if write == "milestone-10-to-1" {
			f.issue(11).Milestone = rec.Milestone
			f.setPlacement(11, "milestoned", maintainer, milestoneTitle)
		}
	}
	f.rowPass()
	if f.release(Planning).Plan != nil || len(f.api.Writes) != 3 {
		t.Fatalf("planning over a stale milestone made writes %v", f.api.Writes)
	}
	f.rowPass()
	f.assertPlan(f.release(Working), 10, 11)
}

// Reject clearing an issue that the maintainer re-added to the same milestone
// while the plan was being applied.
func TestReleasePlanStopsWhenPlacementChanges(t *testing.T) {
	f, rec := planningFixture(t, 1)
	f.addCandidate(10, 0, "p0")
	f.addCandidate(11, rec.Milestone, "p1")
	f.setPlacement(11, "milestoned", githubtest.AppID, milestoneTitle)
	f.resync()
	f.api.AfterWrite = func(write string) {
		if write == "milestone-10-to-1" {
			f.setPlacement(11, "demilestoned", maintainer, milestoneTitle)
			f.setPlacement(11, "milestoned", maintainer, milestoneTitle)
		}
	}
	f.rowPass()
	if f.release(Planning).Plan != nil || len(f.api.Writes) != 3 {
		t.Fatalf("planning over a stale placement made writes %v", f.api.Writes)
	}
	f.rowPass()
	f.assertPlan(f.release(Working), 10, 11)
}

// Reject looking at history only for milestone members or letting plan
// completion put back a removed issue as required work or as a blocker.
func TestReleasePlanLeavesTakenOutIssuesOutside(t *testing.T) {
	f, rec, opened := timedPlanningFixture(t, 3)
	f.addCandidate(10, 0, "p0")
	f.addCandidate(11, 0, "p1")
	f.addCandidate(12, 0, "p1")
	f.setBlockers(12, 11)
	for _, n := range []int{10, 11} {
		f.issue(n).Updated = opened
		f.setTimedPlacement(n, "demilestoned", maintainer, milestoneTitle, opened)
	}
	f.issue(12).Updated = opened.Add(time.Minute)
	f.resync()

	writes := len(f.api.Writes)
	f.rowPass()
	f.assertPlan(f.release(Working), 12)
	want := []string{"milestone-12-to-1", fmt.Sprintf("body-%d", rec.Issue.ObjectID)}
	if got := f.api.Writes[writes:]; !slices.Equal(got, want) {
		t.Errorf("plan writes = %v, want %v", got, want)
	}
}

// Reject treating a removal as final or allowing a subsequent placement by
// the App or an untrusted account to undo it.
func TestReleasePlanRestoresOnlyTrustedHumanPlacements(t *testing.T) {
	for _, tc := range []struct {
		name        string
		actor       int64
		wantPlan    []int
		wantRemoved bool
	}{
		{name: "maintainer", actor: maintainer, wantPlan: []int{10, 11}},
		{name: "app", actor: githubtest.AppID, wantPlan: []int{10}, wantRemoved: true},
		{name: "untrusted", actor: 500, wantPlan: []int{10}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, rec, opened := timedPlanningFixture(t, 1)
			f.addCandidate(10, 0, "p0")
			f.issue(10).Updated = opened.Add(time.Minute)
			f.addCandidate(11, rec.Milestone, "p1")
			removed, restored := opened.Add(time.Minute), opened.Add(2*time.Minute)
			f.issue(11).Updated = restored
			f.setTimedPlacement(11, "demilestoned", maintainer, milestoneTitle, removed)
			f.setTimedPlacement(11, "milestoned", tc.actor, milestoneTitle, restored)
			f.resync()

			f.rowPass()
			f.assertPlan(f.release(Working), tc.wantPlan...)
			if removed := f.issue(11).Milestone == 0; removed != tc.wantRemoved {
				t.Errorf("issue #11 removed from milestone = %v, want %v", removed, tc.wantRemoved)
			}
		})
	}
}

// Reject counting App or untrusted removals as steering, carrying over a
// removal from a prior release, or counting removals from another milestone.
func TestReleasePlanIgnoresUnrelatedRemovals(t *testing.T) {
	f, _, opened := timedPlanningFixture(t, 4)
	recent := opened.Add(time.Minute)
	for _, n := range []int{10, 11, 12, 13} {
		f.addCandidate(n, 0, "p1")
		f.issue(n).Updated = recent
	}
	f.setTimedPlacement(10, "demilestoned", githubtest.AppID, milestoneTitle, recent)
	f.setTimedPlacement(11, "demilestoned", 500, milestoneTitle, recent)
	f.setTimedPlacement(12, "demilestoned", maintainer, milestoneTitle, opened.Add(-time.Minute))
	f.setTimedPlacement(13, "demilestoned", maintainer, "Backlog", recent)
	f.resync()

	f.rowPass()
	f.assertPlan(f.release(Working), 10, 11, 12, 13)
}

// Reject using a timestamp from the stale initial list after collection
// refreshes the issue and sees its new milestone and update time.
func TestReleasePlanUsesRefreshedUpdateTime(t *testing.T) {
	f, rec, opened := timedPlanningFixture(t, 1)
	f.addCandidate(10, rec.Milestone, "p0")
	f.issue(10).Updated = opened.Add(-time.Minute)
	f.resync()

	removed := opened.Add(time.Minute)
	f.issue(10).Milestone = 0
	f.issue(10).Updated = removed
	f.setTimedPlacement(10, "demilestoned", maintainer, milestoneTitle, removed)
	f.cache.InvalidateIssue(10)

	f.rowPass()
	f.assertPlan(f.release(Working))
	if got := f.issue(10).Milestone; got != 0 {
		t.Errorf("removed issue #10 was assigned milestone %d", got)
	}
}

// Reject making live issue reads for cut or skipped candidates, rereading
// a member's history during derivation or rewriting its existing milestone.
func TestReleasePlanLimitsLiveReads(t *testing.T) {
	f, rec, opened := timedPlanningFixture(t, 1)
	f.addCandidate(10, rec.Milestone, "p1")
	f.issue(10).Updated = opened.Add(time.Minute)
	f.setTimedPlacement(10, "milestoned", maintainer, milestoneTitle, f.issue(10).Updated)
	f.addCandidate(11, 0, "p1")
	f.issue(11).Updated = opened.Add(-time.Minute)
	f.addCandidate(12, 0, "p1", selection.SkipLabel)
	f.issue(12).Updated = opened.Add(time.Minute)
	f.resync()

	f.api.IssueReads = nil
	f.api.TimelineReads = nil
	releaseIssue := int(rec.Issue.ObjectID)
	writes := len(f.api.Writes)
	f.rowPass()
	f.assertPlan(f.release(Working), 10)
	for _, n := range f.api.IssueReads {
		if n != releaseIssue && n != 10 {
			t.Errorf("unexpected single-issue read of #%d", n)
		}
	}
	if !slices.Contains(f.api.IssueReads, 10) {
		t.Error("planned milestone member #10 was never read live")
	}
	timelines := slices.DeleteFunc(slices.Clone(f.api.TimelineReads), func(n int) bool { return n == releaseIssue })
	if want := []int{10}; !slices.Equal(timelines, want) {
		t.Errorf("candidate timeline reads = %v, want %v", timelines, want)
	}
	if got, want := f.api.Writes[writes:], []string{fmt.Sprintf("body-%d", releaseIssue)}; !slices.Equal(got, want) {
		t.Errorf("plan writes = %v, want %v", got, want)
	}
}

// Reject recording a plan from a stale open member, dropping it and
// recording in the same pass, or requiring a resync to recover.
func TestReleasePlanRetriesAfterMemberCloses(t *testing.T) {
	f, rec, opened := timedPlanningFixture(t, 2)
	f.addCandidate(10, rec.Milestone, "p0")
	f.issue(10).Updated = opened.Add(time.Minute)
	f.setTimedPlacement(10, "milestoned", maintainer, milestoneTitle, f.issue(10).Updated)
	f.addCandidate(11, 0, "p1")
	f.issue(11).Updated = opened.Add(time.Minute)
	f.resync()

	f.issue(10).State = "CLOSED"
	n := int(rec.Issue.ObjectID)
	body := f.issue(n).Body
	f.rowPass()
	if f.release(Planning).Plan != nil || f.issue(n).Body != body {
		t.Fatal("planning recorded a plan after a member closed")
	}

	f.rowPass()
	f.assertPlan(f.release(Working), 11)
}

// Reject storing nil when there is nothing to plan, or looping on a cycle.
func TestReleasePlanEmptyAndCyclic(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		f, _ := planningFixture(t, 2)
		f.resync()
		f.rowPass()
		f.assertPlan(f.release(Working))
	})
	t.Run("cycle", func(t *testing.T) {
		f, _ := planningFixture(t, 2)
		f.addCandidate(10, 0, "p0")
		f.addCandidate(11, 0, "p1")
		f.setBlockers(10, 11)
		f.setBlockers(11, 10)
		f.resync()
		f.rowPass()
		f.assertPlan(f.release(Working), 11, 10)
	})
}

// Reject omitting candidates a later planner leaves out and visiting multiple
// blockers in the stored link order instead of rank order.
func TestCompletePlanAddsRequiredCandidatesAndOrdersBlockers(t *testing.T) {
	order := []int{1}
	rank := []int{1, 2, 3, 4, 5, 6}
	mustKeep := map[int]bool{4: true, 5: true}
	blockedBy := map[int][]int{1: {3, 2}, 4: {6}}
	if got, want := completePlan(order, rank, mustKeep, blockedBy, 6), []int{2, 3, 1, 6, 4, 5}; !slices.Equal(got, want) {
		t.Fatalf("completed plan = %v, want %v", got, want)
	}
}
