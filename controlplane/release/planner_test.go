package release_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/internal/githubtest"
	"github.com/katl-dev/orchestrator/controlplane/release"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
)

type plannerFixture struct {
	*release.PlannerFixture
	t *testing.T
}

func plannerSetup(t *testing.T, size int, limits string) plannerFixture {
	t.Helper()
	return plannerFixture{PlannerFixture: release.NewPlannerFixture(t, size, limits), t: t}
}

func (f plannerFixture) wireFiler() {
	f.t.Helper()
	f.SetFiler(func(store *controlplane.Store, client *github.Client, cache *github.Cache, admitter *admission.Admitter, holds *decisions.Decisions) release.TestPlanFiler {
		filer, err := filing.New(store, client, cache, admitter, holds, filing.Config{Now: f.Now})
		if err != nil {
			f.t.Fatal(err)
		}
		return filer
	})
}

func (f plannerFixture) pass() time.Duration {
	f.t.Helper()
	after, err := f.Pass()
	if err != nil {
		f.t.Fatal(err)
	}
	return after
}

func (f plannerFixture) sync(report controlplane.SyncReport) controlplane.SyncAnswer {
	f.t.Helper()
	report.Labels = []string{"fake"}
	answer, err := f.Leases().Sync(f.t.Context(), "runner", report)
	if err != nil {
		f.t.Fatal(err)
	}
	return answer
}

func (f plannerFixture) grants() []controlplane.LeaseGrant {
	f.t.Helper()
	return f.sync(controlplane.SyncReport{FreeSlots: map[string]int{"agent": 1}}).Granted
}

func (f plannerFixture) grant() controlplane.LeaseGrant {
	f.t.Helper()
	grants := f.grants()
	if len(grants) != 1 {
		f.t.Fatalf("grants = %v, want one", grants)
	}
	return grants[0]
}

func (f plannerFixture) noGrant() {
	f.t.Helper()
	if grants := f.grants(); len(grants) != 0 {
		f.t.Fatalf("unexpected grants = %v", grants)
	}
}

func (f plannerFixture) report(grant controlplane.LeaseGrant, result controlplane.AttemptResult) {
	f.t.Helper()
	f.sync(controlplane.SyncReport{Attempts: []controlplane.AttemptReport{{ID: grant.ID, Generation: grant.Generation, Result: &result}}})
}

func (f plannerFixture) attempt(grant controlplane.LeaseGrant) controlplane.AttemptRecord {
	f.t.Helper()
	attempt, err := f.Store().Attempt(f.t.Context(), grant.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return attempt
}

func (f plannerFixture) answer(grant controlplane.LeaseGrant, answer string, outcome measures.Outcome) {
	f.t.Helper()
	script := []byte(fmt.Sprintf("{\"Kind\":\"result\",\"Result\":%s}\n{\"Kind\":\"end\",\"End\":\"done\"}\n", answer))
	var result json.RawMessage
	var ended bool
	err := fake.New("", script).Decode(nil, bytes.NewReader(script), func(event agent.Event) error {
		switch event.Kind {
		case agent.EventResult:
			result = event.Result
		case agent.EventEnd:
			ended = event.End == agent.EndDone
		}
		return nil
	})
	if err != nil || !ended || len(result) == 0 {
		f.t.Fatalf("fake harness ended = %t, result = %s, error = %v", ended, result, err)
	}
	role, err := roles.Load(grant.Role)
	if err != nil {
		f.t.Fatal(err)
	}
	c := grant.ResultContext
	err = role.Validate(result, roles.Context{
		ReleaseCandidates: c.ReleaseCandidates, ReleaseCapacity: c.ReleaseCapacity, RequiredSection: c.RequiredSection,
	})
	switch {
	case err != nil && outcome == measures.OutcomeFailed:
		result = nil // The runner's repair turn also returned an invalid result.
	case err != nil || outcome == measures.OutcomeFailed:
		f.t.Fatalf("result validation for outcome %s: %v", outcome, err)
	}
	f.report(grant, controlplane.AttemptResult{Outcome: outcome, Body: result})
}

const stopped = `{"status":"stopped","issues":null,"drafts":null,"summary":null,"need":{"kind":"environment","missing":"Test command","blocks":null,"why":null,"issue":null,"commands":["test"],"tried":null,"state":null,"concluded":null,"suggest":null,"category":null,"scope":null,"steps":null}}`

func plan(numbers []int, drafts ...string) string {
	entries := make([]string, 0, len(numbers))
	for _, n := range numbers {
		entries = append(entries, fmt.Sprintf(`{"number":%d,"reason":"Fits this release."}`, n))
	}
	return fmt.Sprintf(`{"status":"plan","issues":[%s],"drafts":[%s],"summary":"Improve release reliability.","need":null}`,
		strings.Join(entries, ","), strings.Join(drafts, ","))
}

func draft(title, criteria string, waiting int) string {
	return fmt.Sprintf(`{"key":"prerequisite","kind":"task","title":%q,"body":%q,"workflow":null,"blocks":[%d],"mode":"direct","reason":"The affected check is known."}`,
		title, "**Done when:** "+criteria, waiting)
}

func (f plannerFixture) assertPlan(want []int, summary bool) *release.Record {
	f.t.Helper()
	rec := f.Record(release.Working)
	if rec.Plan == nil || !slices.Equal(rec.Plan, want) || rec.Planned != rec.Round {
		f.t.Fatalf("release round %d (planned %d) has plan %v, want %v", rec.Round, rec.Planned, rec.Plan, want)
	}
	var body strings.Builder
	for i, n := range want {
		fmt.Fprintf(&body, "%d. #%d\n", i+1, n)
		if f.Issue(n).Milestone != rec.Milestone {
			f.t.Errorf("issue #%d is not in release milestone %d", n, rec.Milestone)
		}
	}
	if len(want) > 0 {
		body.WriteByte('\n')
	}
	if summary {
		body.WriteString("## Summary\n\nImprove release reliability.\n\n")
	}
	body.WriteString(issues.Marker(issues.ToolPrefix, "release-issue", rec.Key))
	if got := f.Issue(f.ReleaseIssue).Body; got != body.String() {
		f.t.Errorf("release body = %q, want %q", got, body.String())
	}
	return rec
}

// Reject applying a closed candidate, cutting a required issue, forgetting
// to settle an ended attempt, or rewriting an applied round on a repeated pass.
func TestReleasePlannerAppliesAndSettles(t *testing.T) {
	f := plannerSetup(t, 2, "")
	for _, n := range []int{10, 11, 12, 13} {
		f.AddCandidate(n, 0, "p1")
	}
	f.API().FieldValues[13]["Priority"] = "p0"
	f.Issue(10).Title = "Repair the `check`"
	f.Issue(11).Title = "Check retry"
	f.API().Blockers[12] = []github.IssueRef{{Number: 10, Repository: "o/r"}}
	f.Comment(5, release.TestMaintainer, "Keep the release small.")
	f.Comment(6, 99, "Outsider text.")
	f.Resync()
	f.wireFiler()
	f.pass()
	grant := f.grant()
	if grant.Role != roles.ReleasePlannerRole || grant.StartHead != "planning-config" ||
		!slices.Equal(f.attempt(grant).Charged, []int{f.ReleaseIssue}) || grant.ResultContext.ReleaseCapacity != 2 ||
		grant.ResultContext.RequiredSection != "Done when" || !slices.Equal(grant.ResultContext.ReleaseCandidates, []int{13, 10, 11, 12}) {
		t.Fatalf("unexpected planner grant: %+v, context %+v", grant, grant.ResultContext)
	}
	for _, want := range []string{
		"Repair the `check`", "Priority: `p1`", "Kind: `task`", "Filed by: maintainer",
		"Selected issues waiting: 1", "Open blockers: #10", "Keep the release small.",
	} {
		if !strings.Contains(grant.Brief, want) {
			t.Errorf("brief lacks %q:\n%s", want, grant.Brief)
		}
	}
	if strings.Contains(grant.Brief, "Outsider text.") {
		t.Fatal("unadmitted comment reached the brief")
	}
	f.pass()
	f.noGrant()
	f.Issue(11).State = "CLOSED"
	f.InvalidateIssue(11)
	f.answer(grant, plan([]int{11, 12}), measures.OutcomeDone)
	if got := f.attempt(grant).State; got != measures.StateEnded {
		t.Fatalf("attempt after report = %s, want ended", got)
	}
	f.pass()
	f.assertPlan([]int{10, 13}, true)
	if got := f.attempt(grant); got.State != measures.StateSettled || got.Settlement != measures.SettlementApplied {
		t.Fatalf("attempt after apply = %+v, want settled and applied", got)
	}
	writes := slices.Clone(f.API().Writes)
	f.pass()
	f.noGrant()
	if !slices.Equal(f.API().Writes, writes) {
		t.Fatal("repeating an applied round changed GitHub")
	}
}

// Reject treating an unrealised environment as an attempt that ran, and
// leaving a stopped, expired or invalid attempt waiting for another grant.
func TestReleasePlannerFallback(t *testing.T) {
	for _, ending := range []string{"stopped", "invalid after repair", "bad stored result", "expired"} {
		t.Run(ending, func(t *testing.T) {
			f := plannerSetup(t, 1, "")
			f.AddCandidate(10, 0, "p1")
			f.AddCandidate(11, 0, "p1")
			f.Resync()
			f.wireFiler()
			f.pass()
			first := f.grant()
			f.report(first, controlplane.AttemptResult{Outcome: measures.OutcomeFailed, EnvironmentError: "shell unavailable"})
			f.pass()
			grant := f.grant()
			if grant.WorkItem != first.WorkItem || grant.Generation != first.Generation+1 ||
				f.Record(release.Planning).Plan != nil || f.attempt(first).State != measures.StateSettled {
				t.Fatal("environment failure did not settle and retry in the same round")
			}
			switch ending {
			case "stopped":
				f.answer(grant, stopped, measures.OutcomeStopped)
			case "invalid after repair":
				f.answer(grant, plan([]int{999}), measures.OutcomeFailed)
			case "bad stored result":
				bad := strings.Replace(plan([]int{11}), "Improve release reliability.", strings.Repeat("a", 4001), 1)
				f.report(grant, controlplane.AttemptResult{Outcome: measures.OutcomeDone, Body: json.RawMessage(bad)})
			case "expired":
				if _, err := f.Store().ExpireAttempt(t.Context(), grant.ID); err != nil {
					t.Fatal(err)
				}
			}
			f.pass()
			f.assertPlan([]int{10}, false)
			if ending == "bad stored result" && f.attempt(grant).Outcome != measures.OutcomeFailed {
				t.Fatal("over-limit stored result was not settled as failed")
			}
			writes := slices.Clone(f.API().Writes)
			f.pass()
			f.noGrant()
			if !slices.Equal(f.API().Writes, writes) {
				t.Fatal("repeat wrote another rank-order plan")
			}
		})
	}
}

// Reject fetching unplanned issues individually when deriving the apply graph.
func TestReleasePlannerAppliesFromCachedBacklog(t *testing.T) {
	for _, mode := range []string{"planner", "rank order"} {
		t.Run(mode, func(t *testing.T) {
			f := plannerSetup(t, 2, "")
			for n := 10; n < 50; n++ {
				f.AddCandidate(n, 0, "p1")
			}
			f.API().Blockers[10] = []github.IssueRef{{Number: 11, Repository: "o/r"}}
			f.Resync()
			f.wireFiler()
			f.pass()
			grant := f.grant()
			planned := mode == "planner"
			if planned {
				f.answer(grant, plan([]int{10}), measures.OutcomeDone)
			} else {
				f.answer(grant, stopped, measures.OutcomeStopped)
			}
			readsBefore := len(f.API().IssueReads)
			f.assertAfterPass([]int{11, 10}, planned)
			for _, n := range f.API().IssueReads[readsBefore:] {
				if n != f.ReleaseIssue && n != 10 && n != 11 {
					t.Errorf("apply read unplanned issue #%d live", n)
				}
			}
		})
	}
}

// Reject granting work after the release was held or closed while queued.
func TestReleasePlannerWithdrawsDemand(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(fmt.Sprintf("closed=%t", closed), func(t *testing.T) {
			f := plannerSetup(t, 1, "")
			f.Resync()
			f.wireFiler()
			f.Hold(release.TestMaintainer)
			f.pass()
			f.noGrant()
			f.Hold(0)
			f.pass()
			if closed {
				f.Issue(f.ReleaseIssue).State = "CLOSED"
			} else {
				f.Hold(release.TestMaintainer)
			}
			f.pass()
			f.noGrant()
			if !closed {
				f.Hold(0)
				f.pass()
				f.grant()
				f.pass()
				f.noGrant()
			}
		})
	}
}

// Reject keying drafts only to the release issue, applying before a filing or
// link is visible, or repeating either write after losing its checkpoint.
func TestReleasePlannerFilesDraftsAcrossRestartAndReplan(t *testing.T) {
	f := plannerSetup(t, 3, "")
	f.AddCandidate(10, 0, "p1")
	f.Issue(10).Title = "Bring up the release worker"
	f.Resync()
	f.wireFiler()
	f.pass()
	grant := f.grant()
	f.answer(grant, plan([]int{10}, draft("Pin the gateway clock", "The gateway uses the configured monotonic clock.", 10)), measures.OutcomeDone)
	f.API().IssueOutcomes = []string{"lost"}
	after := f.pass()
	if f.Record(release.Planning).Plan != nil || len(f.API().Created) != 2 {
		t.Fatal("the incomplete filing did not leave planning open")
	}
	f.Advance(max(after, time.Minute))
	f.Restart()
	f.wireFiler()
	f.API().HideNextLink = true
	f.pass()
	if f.Record(release.Planning).Plan != nil {
		t.Fatal("the plan was recorded before its dependency was visible")
	}
	f.Restart()
	f.wireFiler()
	f.pass()
	f.assertPlan([]int{101, 10}, true)
	if got := f.API().Blockers[10]; !slices.Equal(got, []github.IssueRef{{Number: 101, Repository: "o/r"}}) {
		t.Fatalf("first draft's links = %v", got)
	}
	f.Comment(10, release.TestMaintainer, "Add the cleanup before shipping.")
	f.pass()
	replan := f.grant()
	if !strings.Contains(replan.Brief, fmt.Sprintf("Filed by: App from #%d", f.ReleaseIssue)) {
		t.Fatalf("filed work has no source in the re-plan brief: %s", replan.Brief)
	}
	f.answer(replan, plan([]int{10}, draft("Remove stale runner sockets", "A restarted runner removes its abandoned sockets.", 10)), measures.OutcomeDone)
	f.pass()
	f.assertPlan([]int{101, 102, 10}, true)
	for _, write := range []string{"link-10-101", "link-10-102"} {
		if got := countWrites(f.API().Writes, write); got != 1 {
			t.Errorf("%s executed %d times", write, got)
		}
	}
	if len(f.API().Created) != 3 || countWrites(f.API().Writes, "issue") != 3 ||
		!slices.Contains(f.Issue(101).Labels, issues.NoPlanLabel) {
		t.Fatalf("unexpected filed issues or writes: %+v %v", f.API().Created, f.API().Writes)
	}
}

// Reject deriving the plan from stale blockers after a retry finds the link.
func TestReleasePlannerReadsConfirmedDraftLinkOnRetry(t *testing.T) {
	f := plannerSetup(t, 2, "")
	f.AddCandidate(10, 0, "p1")
	f.Issue(10).Title = "Bring up the release worker"
	f.Resync()
	f.wireFiler()
	f.pass()
	grant := f.grant()
	f.answer(grant, plan([]int{10}, draft("Pin the gateway clock", "The gateway uses the configured monotonic clock.", 10)), measures.OutcomeDone)
	f.API().HideNextLink = true
	f.pass()
	if f.Record(release.Planning).Plan != nil {
		t.Fatal("plan recorded before the link was visible")
	}
	// The waiting issue still has its original cached snapshot on the retry.
	f.assertAfterPass([]int{101, 10}, true)
	if got := countWrites(f.API().Writes, "link-10-101"); got != 1 {
		t.Fatalf("draft link written %d times, want one", got)
	}
}

func countWrites(writes []string, want string) int {
	count := 0
	for _, write := range writes {
		if write == want {
			count++
		}
	}
	return count
}

// Reject treating the filing cap as a pending create or dependency to zero.
func TestReleasePlannerDraftCap(t *testing.T) {
	f := plannerSetup(t, 3, "found_filed = 1\n")
	f.AddCandidate(10, 0, "p1")
	f.Issue(10).Title = "Bring up the release worker"
	f.Resync()
	f.wireFiler()
	f.pass()
	grant := f.grant()
	unfiled := strings.Replace(draft("Remove stale runner sockets", "A restarted runner removes its abandoned sockets.", 10),
		"\"prerequisite\"", "\"socket-cleanup\"", 1)
	f.answer(grant, plan([]int{10}, draft("Pin the gateway clock", "The gateway uses the configured monotonic clock.", 10), unfiled), measures.OutcomeDone)
	f.pass()
	f.assertPlan([]int{101, 10}, true)
	if got := f.API().Blockers[10]; len(got) != 1 || got[0].Number != 101 || len(f.API().Created) != 2 {
		t.Fatalf("filing past the cap created issues or links: %+v, %v", f.API().Created, got)
	}
}

// Reject filing a new issue for a match, treating a refused cycle as pending,
// or recording that refusal again when applying the release body is retried.
func TestReleasePlannerLinksIntakeMatches(t *testing.T) {
	for _, cycle := range []bool{false, true} {
		t.Run(fmt.Sprintf("cycle=%t", cycle), func(t *testing.T) {
			f := plannerSetup(t, 2, "")
			f.AddCandidate(10, 0, "p1")
			f.Issue(10).Title = "Bring up the release worker"
			f.AddCandidate(11, 0, "p1")
			f.Issue(11).Title = "Pin the gateway clock"
			f.Issue(11).Body = "**Done when:** The gateway uses the configured monotonic clock."
			if cycle {
				f.API().Blockers[11] = []github.IssueRef{{Number: 10, Repository: "o/r"}}
			}
			f.Resync()
			f.wireFiler()
			f.pass()
			grant := f.grant()
			f.answer(grant, plan([]int{10}, draft(f.Issue(11).Title, "The gateway uses the configured monotonic clock.", 10)), measures.OutcomeDone)
			f.API().LosePatchResponse = f.ReleaseIssue
			if _, err := f.Pass(); err == nil {
				t.Fatal("expected the response to the plan body write to be lost")
			}
			f.pass()
			want := []int{11, 10}
			if cycle {
				want = []int{10}
			}
			f.assertPlan(want, true)
			events, err := f.Store().Events(t.Context(), f.Key)
			if err != nil {
				t.Fatal(err)
			}
			refusals := 0
			for _, event := range events {
				if strings.Contains(event.Cause, "would create a dependency cycle") {
					refusals++
				}
			}
			wantLinks, wantRefusals := 1, 0
			if cycle {
				wantLinks, wantRefusals = 0, 1
			}
			if len(f.API().Created) != 1 || countWrites(f.API().Writes, "comment-11") != 1 ||
				countWrites(f.API().Writes, "link-10-11") != wantLinks || refusals != wantRefusals {
				t.Fatalf("unexpected intake outcome: writes %v, refusal events %d", f.API().Writes, refusals)
			}
		})
	}
}

// Reject losing a comment between demand and grant, clearing an active plan
// during re-planning, or reading comments again after the round limit.
func TestReleasePlannerReplansFromMaintainerComments(t *testing.T) {
	f := plannerSetup(t, 2, "replans = 1\n")
	for _, n := range []int{10, 11, 12} {
		f.AddCandidate(n, 0, "p1")
	}
	f.Resync()
	f.wireFiler()
	f.Comment(1, release.TestMaintainer, "Ship the worker improvements.")
	f.pass()
	f.Comment(2, release.TestMaintainer, "Latest direction before the grant.")
	f.pass()
	first := f.grant()
	if strings.Contains(first.Brief, "Latest direction") || f.Record(release.Planning).CommentsThrough != 1 {
		t.Fatal("the queued brief advanced its comment boundary")
	}
	f.Comment(3, release.TestMaintainer, "Consider the existing worker fix.")
	f.Comment(4, githubtest.AppID, "App text")
	f.Comment(5, 99, "Outsider text")
	f.answer(first, plan([]int{10, 11}), measures.OutcomeDone)
	rec := f.assertAfterPass([]int{10, 11}, true)
	if rec.Round != 1 {
		t.Fatalf("first round = %d", rec.Round)
	}

	f.Issue(12).Milestone = rec.Milestone
	f.Placement(12, "milestoned", release.TestMaintainer, f.Now())
	f.AddCandidate(13, 0, "p0")
	f.API().PullRequests = []github.PR{{Number: 50, State: "OPEN", HeadRef: "issue-11"}}
	f.Resync()
	f.wireFiler()
	f.pass()
	second := f.grant()
	working := f.Record(release.Working)
	if working.Round != 2 || working.Planned != 1 || working.CommentsThrough != 3 ||
		!slices.Equal(working.Plan, []int{10, 11}) {
		t.Fatalf("re-plan changed the active plan before replacement: %+v", working)
	}
	if !strings.Contains(second.Brief, "Latest direction") || !strings.Contains(second.Brief, "existing worker fix") ||
		!strings.Contains(second.Brief, "## Issues placed by the maintainer\n\n- #12") ||
		strings.Contains(second.Brief, "App text") || strings.Contains(second.Brief, "Outsider text") {
		t.Fatalf("re-plan brief did not use the trusted direction and placements: %s", second.Brief)
	}
	f.answer(second, stopped, measures.OutcomeStopped)
	f.assertAfterPass([]int{13, 12}, false)
	if f.Issue(10).Milestone != 0 || f.Issue(11).Milestone != rec.Milestone {
		t.Fatal("the re-plan did not remove only the omitted, unstarted App placement")
	}
	reads := len(f.API().CommentReads)
	f.Comment(6, release.TestMaintainer, "Beyond the re-plan limit.")
	f.pass()
	f.noGrant()
	if len(f.API().CommentReads) != reads || f.Record(release.Working).CommentsThrough != 3 {
		t.Fatal("the controller read or advanced comments at the re-plan limit")
	}
}

// Reject counting closed issues against the new plan's capacity or dropping
// them from the milestone when they leave the plan's order.
func TestReleasePlannerReplansWithFullOpenCapacity(t *testing.T) {
	for _, mode := range []string{"planner", "rank order"} {
		t.Run(mode, func(t *testing.T) {
			f := plannerSetup(t, 3, "")
			for n := 10; n <= 14; n++ {
				f.AddCandidate(n, 0, "p1")
			}
			f.Resync()
			f.wireFiler()
			f.pass()
			f.answer(f.grant(), plan([]int{10, 11, 12}), measures.OutcomeDone)
			first := f.assertAfterPass([]int{10, 11, 12}, true)
			for _, n := range []int{10, 11} {
				f.Issue(n).State = "CLOSED"
			}
			f.Resync()
			f.wireFiler()
			f.Comment(1, release.TestMaintainer, "Plan the remaining open work.")
			f.pass()
			grant := f.grant()
			if c := grant.ResultContext; c.ReleaseCapacity != 3 || !slices.Equal(c.ReleaseCandidates, []int{12, 13, 14}) {
				t.Fatalf("re-plan has capacity %d and candidates %v, want 3 and [12 13 14]", c.ReleaseCapacity, c.ReleaseCandidates)
			}
			if mode == "planner" {
				want := []int{14, 13, 12}
				f.answer(grant, plan(want), measures.OutcomeDone)
				f.assertAfterPass(want, true)
			} else {
				f.answer(grant, stopped, measures.OutcomeStopped)
				f.assertAfterPass([]int{12, 13, 14}, false)
			}
			for _, n := range []int{10, 11} {
				if got := f.Issue(n).Milestone; got != first.Milestone {
					t.Errorf("closed issue #%d has milestone %d, want %d", n, got, first.Milestone)
				}
			}
		})
	}
}

// Reject trusting a cached state for a planned issue whose milestone needs no write.
func TestReleasePlannerChecksUnchangedMilestone(t *testing.T) {
	f := plannerSetup(t, 2, "")
	f.AddCandidate(10, 0, "p1")
	f.AddCandidate(11, 0, "p1")
	f.Resync()
	f.wireFiler()
	f.pass()
	f.answer(f.grant(), plan([]int{10, 11}), measures.OutcomeDone)
	first := f.assertAfterPass([]int{10, 11}, true)
	f.Resync()
	f.wireFiler()
	f.Comment(1, release.TestMaintainer, "Keep both fixes if they are still open.")
	f.pass()
	grant := f.grant()
	// Leave the cache stale to exercise the live guard at apply time.
	f.Issue(10).State = "CLOSED"
	f.answer(grant, plan([]int{10, 11}), measures.OutcomeDone)
	writesBefore := len(f.API().Writes)
	f.pass()
	if rec := f.Record(release.Working); rec.Planned != first.Planned || !slices.Equal(rec.Plan, first.Plan) {
		t.Fatalf("stale candidate replaced the active plan: %+v", rec)
	}
	if got := f.API().Writes[writesBefore:]; len(got) != 0 {
		t.Fatalf("apply over a stale candidate wrote %v", got)
	}
	f.assertAfterPass([]int{11}, true)
	if got := f.API().Writes[writesBefore:]; !slices.Equal(got, []string{fmt.Sprintf("body-%d", f.ReleaseIssue)}) {
		t.Fatalf("retry writes = %v, want only the updated release body", got)
	}
}

func (f plannerFixture) assertAfterPass(want []int, summary bool) *release.Record {
	f.t.Helper()
	f.pass()
	return f.assertPlan(want, summary)
}

// Reject re-planning from App or outsider comments, including for plans
// recorded before round tracking existed.
func TestReleasePlannerStartsLegacyReplanOnlyFromTrustedComment(t *testing.T) {
	f := plannerSetup(t, 1, "replans = 1\n")
	f.Resync()
	f.wireFiler()
	f.SetLegacyPlan([]int{})
	f.Comment(1, githubtest.AppID, "App text")
	f.Comment(2, 99, "Outsider text")
	f.pass()
	f.noGrant()
	if f.Record(release.Working).Round != 0 {
		t.Fatal("an untrusted comment opened a re-plan")
	}
	f.Comment(3, release.TestMaintainer, "New direction")
	f.pass()
	if grant := f.grant(); grant.WorkItem != "release-"+f.Key.ID+"-2" {
		t.Fatalf("legacy re-plan identity = %q", grant.WorkItem)
	}
}

// Reject putting a removed issue in either a model plan or rank-order
// fallback, and attributing an earlier release's or another actor's removal.
func TestReleasePlannerHonoursMaintainerRemovals(t *testing.T) {
	f := plannerSetup(t, 8, "")
	for _, n := range []int{10, 11, 12, 13, 14, 15, 16, 17} {
		f.AddCandidate(n, 0, "p1")
		f.Issue(n).Updated = f.Now().Add(time.Minute)
	}
	f.API().FieldValues[10]["Priority"] = "p0"
	f.Placement(10, "demilestoned", release.TestMaintainer, f.Now())
	f.Placement(11, "demilestoned", release.TestMaintainer, f.Now())
	f.Placement(12, "demilestoned", githubtest.AppID, f.Now())
	f.Placement(13, "demilestoned", 99, f.Now())
	f.Placement(14, "demilestoned", release.TestMaintainer, f.Now().Add(-time.Minute))
	f.Issue(17).Updated = f.Now().Add(-time.Minute)
	f.API().Blockers[15] = []github.IssueRef{{Number: 10, Repository: "o/r"}}
	f.Resync()
	f.wireFiler()
	f.pass()
	reads := len(f.API().TimelineReads)
	f.pass()
	if len(f.API().TimelineReads) != reads || slices.Contains(f.API().TimelineReads, 17) {
		t.Fatal("queued demand repeated a timeline read or fetched history for an issue unchanged since before opening")
	}
	first := f.grant()
	if !slices.Equal(first.ResultContext.ReleaseCandidates, []int{12, 13, 14, 15, 16, 17}) {
		t.Fatalf("candidates with milestone removals = %v", first.ResultContext.ReleaseCandidates)
	}
	f.Placement(16, "demilestoned", release.TestMaintainer, f.Now().Add(time.Minute))
	f.answer(first, plan([]int{15, 16}), measures.OutcomeDone)
	f.assertAfterPass([]int{15}, true)
	f.Comment(1, release.TestMaintainer, "Restore the urgent work.")
	f.Issue(10).Milestone = f.Record(release.Working).Milestone
	f.Placement(10, "milestoned", release.TestMaintainer, f.Now().Add(2*time.Minute))
	f.Resync()
	f.wireFiler()
	f.pass()
	second := f.grant()
	f.answer(second, stopped, measures.OutcomeStopped)
	f.assertAfterPass([]int{10, 12, 13, 14, 15, 17}, false)
}
