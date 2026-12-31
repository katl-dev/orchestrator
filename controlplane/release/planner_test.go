package release

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/internal/githubtest"
	"github.com/katl-dev/orchestrator/controlplane/selection"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
)

func (f *fixture) plannerGrant(generation int64) controlplane.LeaseGrant {
	f.t.Helper()
	grants := f.syncReleaseRunner()
	if len(grants) != 1 || grants[0].Role != roles.ReleasePlannerRole || grants[0].WorkItem != "release-1-0-plan-1" ||
		grants[0].Generation != generation || grants[0].StartHead != "planning-config" {
		f.t.Fatalf("expected planner generation %d for the default head, got %+v", generation, grants)
	}
	return grants[0]
}

func (f *fixture) reportPlanner(grant controlplane.LeaseGrant, outcome measures.Outcome, body, environmentError string) {
	f.t.Helper()
	// Send the result as the fake runner would, allowing expiry and a late
	// report to be observed in a single sync.
	report := controlplane.AttemptReport{
		ID:         grant.ID,
		Generation: grant.Generation,
		Result: &controlplane.AttemptResult{
			Kind:             controlplane.KindRole,
			Outcome:          outcome,
			Body:             []byte(body),
			EnvironmentError: environmentError,
		},
	}
	_, err := f.leases.Sync(f.t.Context(), "runner", controlplane.SyncReport{Attempts: []controlplane.AttemptReport{report}})
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) plannerAttempt(grant controlplane.LeaseGrant) controlplane.AttemptRecord {
	f.t.Helper()
	attempt, err := f.store.Attempt(f.t.Context(), grant.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return attempt
}

func plannerResult(summary, drafts string, order ...int) string {
	var entries []string
	for _, n := range order {
		entries = append(entries, fmt.Sprintf(`{"number":%d,"reason":"Required release work."}`, n))
	}
	return fmt.Sprintf(`{"status":"plan","issues":[%s],"drafts":[%s],"summary":%q,"need":null}`, strings.Join(entries, ","), drafts, summary)
}

type plannerOrigin struct{ recordBlocker }

func (plannerOrigin) OriginSource(github.Issue, int64) int { return 42 }

// Reject rebuilding a queued brief, deriving the comment mark separately
// from its text, or granting context that differs from what the model saw.
func TestReleasePlannerBriefWhileQueued(t *testing.T) {
	f, rec := plannerFixture(t, 2)
	n := int(rec.Issue.ObjectID)
	f.issue(n).Created = f.now()
	f.filer = plannerOrigin{}
	f.addCandidate(10, rec.Milestone, "p1")
	f.issue(10).AuthorID = githubtest.AppID
	f.issue(10).Title = "Installer `fix`"
	f.setTimedPlacement(10, "milestoned", maintainer, milestoneTitle, f.now())
	f.addCandidate(11, 0, "p1")
	f.issue(11).Title = "Follow up"
	f.setBlockers(11, 10, 99)
	f.api.Blockers[11] = append(f.api.Blockers[11], github.IssueRef{Number: 90, Repository: "other/repo"})
	f.addCandidate(12, rec.Milestone, "p1", selection.SkipLabel)
	f.setTimedPlacement(12, "milestoned", maintainer, milestoneTitle, f.now())
	f.addCandidate(15, 0, "")
	f.issue(15).AuthorID = 500
	f.issue(15).Created = time.Unix(0, 0)
	f.api.Labels[15], f.api.LabelActors[15] = "ready", maintainer
	f.api.Comments[n] = []githubtest.TestComment{
		{ID: 17, AuthorID: maintainer, Body: "Put the installer fixes first.\n```"},
		{ID: 18, AuthorID: 500, Body: "Outside direction."},
	}
	f.resync()
	f.rowPass()
	if got := f.release(Planning); got.Round != 1 || got.CommentsThrough != 17 || got.Plan != nil {
		t.Fatalf("queued planning intent = %+v", got)
	}
	timelines := slices.Clone(f.api.TimelineReads)
	f.api.Comments[n] = append(f.api.Comments[n], githubtest.TestComment{ID: 19, AuthorID: maintainer, Body: "Later direction."})
	f.rowPass()
	if !slices.Equal(f.api.TimelineReads, timelines) {
		t.Errorf("queued pass read additional histories: %v", f.api.TimelineReads[len(timelines):])
	}
	grant := f.plannerGrant(1)
	rc := grant.ResultContext
	if rc == nil || !slices.Equal(rc.ReleaseCandidates, []int{10, 11, 15}) || rc.ReleaseCapacity != 2 || rc.RequiredSection != "Acceptance criteria" || len(grant.Files) != 0 {
		t.Fatalf("planner grant = %+v", grant)
	}
	if attempt := f.plannerAttempt(grant); !slices.Equal(attempt.Charged, []int{n}) {
		t.Errorf("planner charged %v, want [%d]", attempt.Charged, n)
	}
	for _, fragment := range []string{
		fmt.Sprintf("Plan release issue #%d. Capacity 2. Required acceptance section `Acceptance criteria`.", n),
		"- #10 `` Installer `fix` ``, kind `task`, priority `p1`, filed by App from #42, open blockers none, selected issues waiting 1",
		"- #11 `Follow up`, kind `task`, priority `p1`, filed by maintainer, open blockers #10, outside this repository, selected issues waiting 0",
		"- #15, kind `task`, no priority, filed by outside account, open blockers none, selected issues waiting 0",
		"## Candidates placed by the maintainer\n- #10\n\n## Maintainer comments on this release",
		"````\nPut the installer fixes first.\n```\n````",
	} {
		if !strings.Contains(grant.Brief, fragment) {
			t.Errorf("missing %q in the brief:\n%s", fragment, grant.Brief)
		}
	}
	for _, forbidden := range []string{"Outside direction.", "Later direction.", "#12", "#99"} {
		if strings.Contains(grant.Brief, forbidden) {
			t.Errorf("brief included %q", forbidden)
		}
	}
	if got := f.release(Planning).CommentsThrough; got != 17 {
		t.Errorf("comment mark = %d, want 17", got)
	}
	events, err := f.store.Events(t.Context(), controlplane.Key{Kind: controlplane.Release, ID: rec.Key})
	if err != nil {
		t.Fatal(err)
	}
	withheld := 0
	for _, event := range events {
		if event.Cause == "withheld 1 texts from the brief" {
			withheld++
		}
	}
	if withheld != 1 {
		t.Errorf("withheld-text events = %d, want 1", withheld)
	}
	writes := len(f.api.Writes)
	f.rowPass()
	if f.release(Planning).Plan != nil || len(f.api.Writes) != writes {
		t.Fatal("the controller applied a plan during the open attempt")
	}
}

// Reject an unfiltered order, a separate completion path, re-granting after
// settlement, and filing drafts or repeating their events on an apply retry.
func TestReleasePlannerAppliesSettledPlan(t *testing.T) {
	f, rec := plannerFixture(t, 3)
	key := controlplane.Key{Kind: controlplane.Release, ID: rec.Key}
	f.filer = recordBlocker(func(blocker Blocker) BlockerResult {
		t.Errorf("planner attempted to file %q", blocker.Title.Markdown())
		return BlockerResult{}
	})
	f.addCandidate(10, 0, "p0")
	for _, n := range []int{11, 12, 13, 14} {
		f.addCandidate(n, 0, "p1")
	}
	f.setBlockers(14, 11)
	f.resync()
	f.rowPass()
	grant := f.plannerGrant(1)
	f.issue(12).Labels = append(f.issue(12).Labels, selection.SkipLabel)
	f.cache.InvalidateIssue(12)
	const drafts = `{"key":"fix-ci","kind":"task","title":"Fix installer CI","body":"**Acceptance criteria:** CI passes.","workflow":null,"blocks":[14],"mode":"direct","reason":"The affected check is known."},
	{"key":"choose-check","kind":"design","title":"Choose a smoke check","body":"**Acceptance criteria:** The check is specified.","workflow":null,"blocks":[14],"mode":null,"reason":null}`
	const summary = "Stabilise installer checks."
	f.reportPlanner(grant, measures.OutcomeDone, plannerResult(summary, drafts, 12, 14, 13), "")
	f.api.LosePatchResponse = 11
	if _, err := f.reconcile(t.Context(), key); err == nil {
		t.Fatal("planning succeeded with a lost milestone write response")
	}
	if a := f.plannerAttempt(grant); a.State != measures.StateSettled || a.Settlement != measures.SettlementApplied || a.Outcome != measures.OutcomeDone {
		t.Fatalf("planner result was not settled before apply: %+v", a)
	}
	if f.release(Planning).Plan != nil {
		t.Fatal("plan was recorded before milestone apply finished")
	}
	assertDraftEvents := func() {
		t.Helper()
		events, err := f.store.Events(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		var draftEvents []string
		for _, event := range events {
			if strings.HasPrefix(event.Cause, "Release planner drafted ") {
				draftEvents = append(draftEvents, event.Cause)
			}
		}
		if !slices.Equal(draftEvents, []string{"Release planner drafted Fix installer CI", "Release planner drafted Choose a smoke check"}) {
			t.Errorf("draft events = %v", draftEvents)
		}
	}
	assertDraftEvents()
	f.prepared = &preparedJob{}
	f.rowPass()
	f.assertPlanWithSummary(f.release(Working), summary, 11, 14, 10)
	for _, n := range []int{12, 13} {
		if f.issue(n).Milestone != 0 {
			t.Errorf("issue #%d was placed in the milestone", n)
		}
	}
	assertDraftEvents()
	if writes := f.api.Writes; !slices.Equal(writes, []string{"milestone", "issue", "milestone-11-to-1", "milestone-14-to-1", "milestone-10-to-1", fmt.Sprintf("body-%d", rec.Issue.ObjectID)}) {
		t.Errorf("unexpected GitHub writes while applying drafts and plan: %v", writes)
	}
	if grants := f.syncReleaseRunner(); len(grants) != 0 {
		t.Errorf("planner was granted again: %v", grants)
	}
}

// Reject reopening demand after expiry, including when the controller sees
// only a settled and fenced late report. A stopped or invalid result must
// also fall back, and repeated passes must leave the rank plan alone.
func TestReleasePlannerFallsBackToRank(t *testing.T) {
	for _, tc := range []struct {
		name, body, environmentError string
		outcome                      measures.Outcome
		expired                      bool
		wantState                    measures.State
	}{
		{name: "stopped", outcome: measures.OutcomeStopped, wantState: measures.StateSettled},
		{name: "invalid", body: plannerResult("Invalid order.", "", 11, 11), outcome: measures.OutcomeDone, wantState: measures.StateSettled},
		{name: "expired", expired: true, wantState: measures.StateExpired},
		{name: "late environment error", expired: true, environmentError: "shell unavailable", outcome: measures.OutcomeFailed, wantState: measures.StateSettled},
		{name: "late valid result", expired: true, body: plannerResult("Late order.", "", 11, 10), outcome: measures.OutcomeDone, wantState: measures.StateSettled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := plannerFixture(t, 2)
			f.addCandidate(10, 0, "p1")
			f.addCandidate(11, 0, "p1")
			f.resync()
			f.rowPass()
			grant := f.plannerGrant(1)
			if tc.expired {
				f.advance(grant.TimeLeft + time.Second)
			}
			if tc.outcome == "" {
				if _, err := f.store.ExpireAttempt(t.Context(), grant.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				f.reportPlanner(grant, tc.outcome, tc.body, tc.environmentError)
			}
			f.rowPass()
			f.assertPlan(f.release(Working), 10, 11)
			attempt := f.plannerAttempt(grant)
			if attempt.State != tc.wantState {
				t.Errorf("planner attempt state = %s, want %s", attempt.State, tc.wantState)
			}
			if tc.expired && tc.outcome != "" && attempt.Settlement != measures.SettlementFenced {
				t.Errorf("late report settlement = %q, want fenced", attempt.Settlement)
			}
			if tc.name == "invalid" && attempt.Outcome != measures.OutcomeFailed {
				t.Errorf("invalid result settled as %q, want failed", attempt.Outcome)
			}
			writes := len(f.api.Writes)
			f.rowPass()
			if grants := f.syncReleaseRunner(); len(grants) != 0 || len(f.api.Writes) != writes {
				t.Errorf("another pass granted %v with writes %v", grants, f.api.Writes[writes:])
			}
		})
	}
}

// Reject treating an environment error received in time as the rank default
// or retrying it against the old brief and generation.
func TestReleasePlannerRetriesEnvironmentError(t *testing.T) {
	f, rec := plannerFixture(t, 1)
	f.addCandidate(10, 0, "p1")
	f.resync()
	f.rowPass()
	grant := f.plannerGrant(1)
	n := int(rec.Issue.ObjectID)
	f.api.Comments[n] = []githubtest.TestComment{{ID: 25, AuthorID: maintainer, Body: "Use the new brief."}}
	f.reportPlanner(grant, measures.OutcomeFailed, "", "shell unavailable")
	f.rowPass()
	current := f.release(Planning)
	if current.Plan != nil || current.CommentsThrough != 25 || current.Round != 1 {
		t.Fatalf("environment retry recorded %+v", current)
	}
	if a := f.plannerAttempt(grant); a.State != measures.StateSettled || a.Settlement != measures.SettlementApplied {
		t.Errorf("environment failure was not settled: %+v", a)
	}
	if retry := f.plannerGrant(2); !strings.Contains(retry.Brief, "Use the new brief.") {
		t.Errorf("retry used a stale brief: %s", retry.Brief)
	}
}

// Reject granting queued demand after a hold, closure or configuration
// removal, and applying or leaving an ended attempt unsettled while paused.
func TestReleasePlannerPauses(t *testing.T) {
	for _, gate := range []string{"hold", "close", "remove configuration"} {
		for _, stage := range []string{"before demand", "queued", "granted"} {
			t.Run(gate+"/"+stage, func(t *testing.T) {
				f, rec := plannerFixture(t, 2)
				f.addCandidate(10, 0, "p1")
				f.addCandidate(11, 0, "p1")
				f.resync()
				var grant controlplane.LeaseGrant
				if stage != "before demand" {
					f.rowPass()
				}
				if stage == "granted" {
					grant = f.plannerGrant(1)
				}
				n := int(rec.Issue.ObjectID)
				phase := Planning
				switch gate {
				case "hold":
					f.label(n, maintainer)
					phase = Held
				case "close":
					f.issue(n).State = "CLOSED"
				case "remove configuration":
					f.target(false)
				}
				if stage == "granted" {
					f.reportPlanner(grant, measures.OutcomeDone, plannerResult("Keep the installer working.", "", 11, 10), "")
				}
				writes := len(f.api.Writes)
				f.rowPass()
				if grants := f.syncReleaseRunner(); len(grants) != 0 {
					t.Errorf("paused release granted %v", grants)
				}
				if got := f.release(phase); len(f.api.Writes) != writes || got.Plan != nil {
					t.Errorf("paused release applied %+v, writes %v", got, f.api.Writes[writes:])
				}
				if stage == "granted" {
					if attempt := f.plannerAttempt(grant); attempt.State != measures.StateSettled || attempt.Settlement != measures.SettlementApplied {
						t.Errorf("paused attempt not settled: %+v", attempt)
					}
				}
				if gate == "hold" && stage == "granted" {
					f.label(n, 0)
					f.rowPass()
					f.assertPlanWithSummary(f.release(Working), "Keep the installer working.", 11, 10)
				}
				if gate == "hold" && stage == "queued" {
					f.api.Comments[n] = []githubtest.TestComment{{ID: 31, AuthorID: maintainer, Body: "Added during the hold."}}
					f.label(n, 0)
					f.rowPass()
					if grant := f.plannerGrant(1); !strings.Contains(grant.Brief, "Added during the hold.") {
						t.Errorf("requeued brief = %q", grant.Brief)
					}
				}
			})
		}
	}
}

// Reject putting a removed issue back, reading live unrelated work, or
// recording a plan that still mentions a member the cache thinks is open.
func TestReleasePlannerHonoursLiveMilestoneSteering(t *testing.T) {
	f, rec := plannerFixture(t, 3)
	n := int(rec.Issue.ObjectID)
	opened := f.now()
	f.issue(n).Created = opened
	f.addCandidate(10, rec.Milestone, "p0")
	f.setTimedPlacement(10, "milestoned", maintainer, milestoneTitle, opened)
	f.addCandidate(11, 0, "p1")
	f.addCandidate(12, 0, "p1")
	f.addCandidate(13, 0, "p1")
	f.resync()
	f.rowPass()
	grant := f.plannerGrant(1)
	f.issue(10).State = "CLOSED"
	f.issue(11).Updated = opened.Add(time.Second)
	f.setTimedPlacement(11, "demilestoned", maintainer, milestoneTitle, f.issue(11).Updated)
	f.cache.InvalidateIssue(11)
	f.reportPlanner(grant, measures.OutcomeDone, plannerResult("Keep the remaining work.", "", 10, 11, 12), "")

	writes := len(f.api.Writes)
	f.api.IssueReads = nil
	f.rowPass()
	if f.release(Planning).Plan != nil || len(f.api.Writes) != writes || !slices.Contains(f.api.IssueReads, 10) {
		t.Fatal("planner recorded a stale plan or failed to read its closed member live")
	}
	f.rowPass()
	f.assertPlanWithSummary(f.release(Working), "Keep the remaining work.", 12)
	if f.issue(11).Milestone != 0 || slices.Contains(f.api.IssueReads, 13) {
		t.Errorf("planner restored removed work or read unrelated work: reads %v", f.api.IssueReads)
	}
}
