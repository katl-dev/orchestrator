package release

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/control"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/internal/githubtest"
	"github.com/katl-dev/orchestrator/controlplane/selection"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
)

// Reject dispatching or adopting the old milestone while its rename is
// pending, repeating a landed rename, and tying the create to the cut pass.
func TestReleaseOpensNextMilestoneAfterLostRename(t *testing.T) {
	for _, hold := range []struct {
		name   string
		number int
	}{
		{name: "unheld"},
		{name: "release held", number: runReleaseIssue},
		{name: "control held", number: controlNumber},
	} {
		t.Run(hold.name, func(t *testing.T) {
			f, key := cutFixture(t)
			f.resync()
			due := f.api.Milestones[0].Due
			f.pass(key)
			rec := f.releaseRow(key, Cutting)
			if rec.Version != "2026.12.0" || rec.CutRevision != "root" || rec.CutMoves == nil {
				t.Fatalf("cut checkpoint = %+v", rec)
			}
			f.release("")
			f.pass(controlplane.ReleaseKey)
			if len(f.api.Writes) != 0 {
				t.Fatalf("writes before the rename = %v", f.api.Writes)
			}
			f.release("")

			const renamePath = "/repos/o/r/milestones/1"
			f.api.PatchStatus[renamePath] = http.StatusServiceUnavailable
			if _, err := f.reconcile(t.Context(), key); err == nil {
				t.Fatal("rename failure was ignored")
			}
			delete(f.api.PatchStatus, renamePath)
			f.api.LoseMilestonePatch = true
			if _, err := f.reconcile(t.Context(), key); err == nil {
				t.Fatal("lost rename response was ignored")
			}
			if len(f.releaseRow(key, Cutting).Dispatches) != 0 || len(f.api.Dispatches) != 0 {
				t.Fatal("the cut was dispatched before its GitHub writes succeeded")
			}
			if m := f.api.Milestones[0]; m.Number != 1 || m.Title != "v2026.12.0" || !m.Due.Equal(due) {
				t.Fatalf("renamed milestone = %+v", m)
			}

			// Restart between the rename and create with a fresh cache.
			f.cache = github.NewCache(f.client, nil, nil)
			f.api.ListStatus[decemberTags] = http.StatusServiceUnavailable
			if hold.number != 0 {
				f.label(hold.number, maintainer)
			}
			f.pass(controlplane.ReleaseKey)
			f.pass(controlplane.ReleaseKey)
			if len(f.api.Milestones) != 2 {
				t.Fatalf("milestones after restart = %+v", f.api.Milestones)
			}
			if next := f.api.Milestones[1]; next.Number != 2 || next.Title != milestoneTitle ||
				!next.Due.Equal(f.now().Add(3*24*time.Hour)) || next.Closed {
				t.Fatalf("next milestone = %+v", next)
			}
			if hold.number == controlNumber {
				f.release("")
			} else if next := f.release(Opening); next.Key != "2-0" {
				t.Fatalf("next release = %+v", next)
			}
			if hold.number != 0 {
				f.label(hold.number, 0)
			}
			f.pass(key)
			f.pass(key)
			wantWrites := []string{"milestone-title-1", "milestone", "retitle-8", "dispatch"}
			if !slices.Equal(f.api.Writes, wantWrites) || f.releaseRow(key, Cutting).Version != "2026.12.0" {
				t.Fatalf("recovery wrote %v, want %v and the original version", f.api.Writes, wantWrites)
			}
		})
	}
}

// Reject a saved intent sending before the milestone and live issue match.
func TestReleaseRepairsGitHubBeforeSendingSavedCut(t *testing.T) {
	f, key := cutFixture(t)
	f.changeRelease(key, func(rec *Record) {
		rec.Version, rec.CutRevision = "2026.12.1", "root"
		rec.Dispatches = []Dispatch{{Step: CutStep, Workflow: cutWorkflow, Ref: "main", Version: "2026.12.1", Head: "root"}}
	})
	issue := f.issue(runReleaseIssue)
	body := "1. #10\n\n## Summary\n\nMaintainer edited the plan.\n\n"
	issue.Body = body + issue.Body
	f.api.LosePatchResponse = runReleaseIssue
	if _, err := f.reconcile(t.Context(), key); err == nil {
		t.Fatal("lost retitle response was ignored")
	}
	if len(f.api.Dispatches) != 0 {
		t.Fatal("sent a saved dispatch before confirming the retitle")
	}
	f.pass(key)
	if got := f.api.Writes; !slices.Equal(got, []string{"milestone-title-1", "retitle-8", "dispatch"}) {
		t.Fatalf("cut writes = %v", got)
	}
	if issue.Title != "Release v2026.12.1" || !strings.HasPrefix(issue.Body, body) {
		t.Fatalf("retitled issue = %+v", issue)
	}
	if marker, ok := issues.MarkerKey(issue.Body, issues.ToolPrefix, "release-issue"); !ok || marker != "1-0 v2026.12.1" {
		t.Fatalf("retitled marker = %q, %v", marker, ok)
	}
}

// Reject planning before a failed move settles, moving issues that are no
// longer eligible, and repeating moves once the next release starts to plan.
func TestReleaseMovesUnfinishedIssuesBeforePlanning(t *testing.T) {
	f, key := cutFixture(t)
	cfgText := strings.Replace(baseConfig, `options = ["p0"]`, `options = ["p0", "p1"]`, 1) + releaseConfig
	if err := f.store.RecordTarget([]byte(cfgText), "two-priorities"); err != nil {
		t.Fatal(err)
	}
	f.api.Milestones[0].Due = f.now().Add(-time.Hour)
	for _, n := range []int{10, 11, 12, 13, 14, 19} {
		f.addCandidate(n, 1, "p1")
	}
	f.issue(12).State = "CLOSED"
	f.setTimedPlacement(10, "milestoned", maintainer, milestoneTitle, f.now())
	f.resync()
	f.pass(key)
	f.api.FieldValues[19]["Priority"] = "p0"
	f.pass(key)
	f.pass(controlplane.ReleaseKey)
	nextKey := controlplane.Key{Kind: controlplane.Release, ID: "2-0"}
	f.enableRoleLeases(roles.ReleasePlannerRole)
	if _, err := f.cache.Issue(t.Context(), 13); err != nil {
		t.Fatal(err)
	}
	f.api.FieldValues[13]["Priority"] = "p0"
	f.label(runReleaseIssue, maintainer)
	const movePath = "/repos/o/r/issues/11"
	f.api.PatchStatus[movePath] = http.StatusServiceUnavailable
	if _, err := f.reconcile(t.Context(), nextKey); err == nil {
		t.Fatal("failed issue move was ignored")
	}
	if next := f.releaseRow(nextKey, Planning); next.Issue.ObjectID == 0 || next.Round != 0 || next.Plan != nil {
		t.Fatalf("planner started after a failed move: %+v", next)
	}
	delete(f.api.PatchStatus, movePath)
	f.api.LosePatchResponse = 11
	if _, err := f.reconcile(t.Context(), nextKey); err == nil {
		t.Fatal("lost issue move response was ignored")
	}
	if next := f.releaseRow(nextKey, Planning); next.Issue.ObjectID == 0 || next.Round != 0 || next.Plan != nil {
		t.Fatalf("planner started before moves finished: %+v", next)
	}
	if move := f.releaseRow(key, Cutting).CutMoves; move.Done || !slices.Equal(move.Issues, []int{10, 11, 14}) {
		t.Fatalf("move intent = %+v", move)
	}
	f.issue(runReleaseIssue).State = "CLOSED"
	f.issue(14).State = "CLOSED"
	f.pass(nextKey)
	if next := f.releaseRow(nextKey, Planning); next.Round != 1 {
		t.Fatalf("planner did not start after moves: %+v", next)
	}
	if move := f.releaseRow(key, Cutting).CutMoves; !move.Done || !slices.Equal(move.Issues, []int{10, 11}) {
		t.Fatalf("completed moves = %+v", move)
	}
	for n, milestone := range map[int]int{8: 1, 10: 2, 11: 2, 12: 1, 13: 1, 14: 1, 19: 1} {
		if got := f.issue(n).Milestone; got != milestone {
			t.Errorf("issue #%d milestone = %d, want %d", n, got, milestone)
		}
	}
	if slices.Contains(f.api.Writes, "milestone-13-to-2") || slices.Contains(f.api.Writes, "milestone-19-to-2") {
		t.Fatalf("moved top-priority work: %v", f.api.Writes)
	}
	cfg, _, _ := f.store.Target()
	skip, err := IssueSkipper(t.Context(), f.store, githubtest.AppID)
	if err != nil {
		t.Fatal(err)
	}
	view, err := selection.Collect(t.Context(), cfg, repository, f.cache.OpenIssues(), f.cache, f.admitter, control.Record{}, githubtest.AppID, skip)
	if err != nil || view.Milestone != 2 {
		t.Fatalf("scope milestone = %d, %v, want 2 with old titles invalidated", view.Milestone, err)
	}
	f.api.LoseCommentResponse = true
	commentDelay, err := f.reconcile(t.Context(), key)
	if err != nil || commentDelay <= 0 {
		t.Fatalf("lost comment response = %v, retry %v", err, commentDelay)
	}
	f.advance(commentDelay)
	f.pass(key)
	f.pass(key)
	comments := f.api.Comments[runReleaseIssue]
	if len(comments) != 1 || !strings.HasPrefix(comments[0].Body, "Moved to the next release:\n\n- #10\n- #11\n\n") {
		t.Fatalf("move comments = %+v", comments)
	}

	grants := f.syncReleaseRunner()
	if len(grants) != 1 || grants[0].WorkItem != "release-2-0-plan-1" {
		t.Fatalf("next planner grants = %+v", grants)
	}
	f.addCandidate(20, 1, "p1")
	f.resync()
	f.reportPlanner(grants[0], measures.OutcomeStopped, "", "")
	f.pass(nextKey)
	if !slices.Contains(f.releaseRow(nextKey, Working).Plan, 10) || f.issue(10).Milestone != 2 {
		t.Fatal("the next plan lost a maintainer-placed issue")
	}
	if f.issue(20).Milestone != 1 {
		t.Fatal("repeated the moves while the new release was planning")
	}
}

// Reject deferring or cutting a second release before the first issue closes.
func TestReleaseWaitsForOpenCut(t *testing.T) {
	f, first := cutFixture(t)
	f.resync()
	f.pass(first)
	f.pass(first)
	f.pass(controlplane.ReleaseKey)
	f.rowPass()
	second := controlplane.Key{Kind: controlplane.Release, ID: "2-0"}
	f.changeRelease(second, func(rec *Record) { rec.Plan = []int{} })
	due := f.now().Add(-time.Hour)
	f.api.Milestones[1].Due = due
	f.api.Releases = []githubtest.TestRelease{{Tag: "v2026.11.9"}}
	f.api.Comparisons["v2026.11.9...root"] = githubtest.TestComparison{MergeBase: "root"}
	f.pass(second)
	if rec := f.release(Working); rec.DueDeferral != nil || !f.api.Milestones[1].Due.Equal(due) {
		t.Fatalf("second release deferred with an open cut: %+v", rec)
	}
	f.api.Releases = nil
	f.pass(second)
	f.release(Working)
	f.issue(runReleaseIssue).State = "CLOSED"
	f.pass(second)
	if rec := f.releaseRow(second, Cutting); rec.Version != "2026.12.1" || rec.CutRevision != "root" {
		t.Fatalf("second cut checkpoint = %+v", rec)
	}
}

// A backup taken before carryover was checkpointed can still own the cut.
// The next planner must inherit its live open work without another resync.
func TestReleaseCarriesOverFromLegacyCheckpointAfterRename(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "with move checkpoint"
		if legacy {
			name = "legacy checkpoint"
		}
		t.Run(name, func(t *testing.T) {
			f, key := cutFixture(t)
			cfg := strings.Replace(baseConfig, `options = ["p0"]`, `options = ["p0", "p1"]`, 1) + releaseConfig
			if err := f.store.RecordTarget([]byte(cfg), "two-priorities"); err != nil {
				t.Fatal(err)
			}
			f.api.Milestones[0].Due = f.now().Add(-time.Hour)
			f.addCandidate(10, 1, "p1")
			f.issue(10).State = "CLOSED"
			f.resync()
			f.issue(10).State = "OPEN"
			f.addCandidate(11, 1, "p1")
			f.cache.InvalidateIssue(10)
			f.cache.InvalidateIssue(11)
			f.pass(key)
			f.pass(key)
			if legacy {
				f.changeRelease(key, func(rec *Record) { rec.CutMoves = nil })
			}
			f.pass(controlplane.ReleaseKey)
			f.enableRoleLeases(roles.ReleasePlannerRole)
			f.api.AfterWrite = func(write string) {
				if write == "milestone-10-to-2" {
					f.addCandidate(12, 1, "p1")
				}
			}
			f.rowPass()
			if next := f.release(Planning); next.Round != 0 {
				t.Fatalf("planner started while new work was still in the cut: %+v", next)
			}
			f.rowPass()
			if next := f.release(Planning); next.Round != 1 {
				t.Fatalf("next planner did not start: %+v", next)
			}
			for _, n := range []int{10, 11, 12} {
				if got := f.issue(n).Milestone; got != 2 {
					t.Errorf("issue #%d is in milestone %d, want 2", n, got)
				}
			}
			if moves := f.releaseRow(key, Cutting).CutMoves; moves == nil || !moves.Done ||
				!slices.Equal(moves.Issues, []int{10, 11, 12}) {
				t.Fatalf("completed moves = %+v", moves)
			}
			grants := f.syncReleaseRunner()
			if len(grants) != 1 || grants[0].ResultContext == nil {
				t.Fatalf("next planner grants = %+v", grants)
			}
			if got := grants[0].ResultContext.ReleaseCandidates; !slices.Equal(got, []int{10, 11, 12}) {
				t.Fatalf("next plan candidates = %v, want [10 11 12]", got)
			}
		})
	}
}

// Reject leaving a checkpointed cut in the configured milestone when its
// issue closes between the store write and the rename.
func TestClosedReleaseFinishesPendingRename(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "version and revision"
		if legacy {
			name = "legacy version only"
		}
		t.Run(name, func(t *testing.T) {
			f, key := cutFixture(t)
			f.resync()
			if legacy {
				f.changeRelease(key, func(rec *Record) { rec.Version = "2026.12.0" })
			} else {
				f.pass(key)
			}
			f.issue(runReleaseIssue).State = "CLOSED"
			f.pass(key)
			f.pass(controlplane.ReleaseKey)
			if got := f.api.Milestones[0]; got.Number != 1 || got.Title != "v2026.12.0" {
				t.Fatalf("version milestone = %+v", got)
			}
			if next := f.release(Opening); next.Key != "2-0" || len(f.api.Milestones) != 2 {
				t.Fatalf("next release = %+v, milestones = %+v", next, f.api.Milestones)
			}
			if rec := f.releaseRow(key, Cutting); len(rec.Dispatches) != 0 || len(f.api.Dispatches) != 0 {
				t.Fatalf("closed release recorded or sent a dispatch: %+v", rec.Dispatches)
			}
		})
	}
}

// A deleted historical issue is no longer an open cut.
func TestReleaseIgnoresDeletedHistoricalCutIssue(t *testing.T) {
	f, first := cutFixture(t)
	f.resync()
	f.pass(first)
	f.pass(first)
	f.pass(controlplane.ReleaseKey)
	f.rowPass()
	second := controlplane.Key{Kind: controlplane.Release, ID: "2-0"}
	f.changeRelease(second, func(rec *Record) { rec.Plan = []int{} })
	f.api.Issues = slices.DeleteFunc(f.api.Issues, func(issue githubtest.TestIssue) bool {
		return issue.Number == runReleaseIssue
	})
	f.pass(second)
	if rec := f.releaseRow(second, Cutting); rec.Version != "2026.12.1" || rec.CutRevision != "root" {
		t.Fatalf("cut after deleting the first release issue = %+v", rec)
	}
}

func TestReleaseRejectsVersionMilestoneConfiguration(t *testing.T) {
	f := setup(t)
	f.checkpointControl()
	cfg := strings.Replace(baseConfig, `"next-release"`, `"v2026.12.0"`, 1) + releaseConfig
	if err := f.store.RecordTarget([]byte(cfg), "version-title"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.reconcile(t.Context(), controlplane.ReleaseKey); err == nil || !strings.Contains(err.Error(), "matches a release version") {
		t.Fatalf("version-title configuration error = %v", err)
	}
	if len(f.api.Writes) != 0 {
		t.Fatalf("invalid release configuration wrote %v", f.api.Writes)
	}
}
