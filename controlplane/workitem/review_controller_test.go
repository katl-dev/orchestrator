package workitem

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/measures"
)

type reviewFixture struct {
	*fixture
	reviews reviewController
}

func setupReview(t *testing.T, config ...string) *reviewFixture {
	t.Helper()
	agents := fixtureAgents(false)
	agents.Families = map[string]string{"plan-model": "first", "write-model": "first", "fallback-model": "second", "debug-model": "author"}
	for _, role := range []string{reviewer, riskyReviewer, checker, rechecker} {
		agents.Roles[role] = agents.Roles[planner]
	}
	f := setupWithAgents(t, agents, config...)
	f.repo.prs = []github.PR{{Number: 42, State: "OPEN", BaseRef: "main", BaseOID: defaultHead, HeadOID: "head", Author: github.Actor{ID: botAccount}}}
	return &reviewFixture{fixture: f, reviews: reviewController{f.reconciler}}
}

func (f *reviewFixture) reviewPass() {
	f.t.Helper()
	if _, err := f.reviews.reconcile(f.t.Context(), f.key); err != nil {
		f.t.Fatal(err)
	}
}

func (f *reviewFixture) endReview(g controlplane.LeaseGrant, body string) controlplane.AttemptReport {
	f.t.Helper()
	report := controlplane.AttemptReport{ID: g.ID, Generation: g.Generation, Result: harnessResult(f.t, body)}
	if grants := f.sync(report).Granted; len(grants) != 0 {
		f.t.Fatalf("unexpected grants while ending %s: %+v", g.Role, grants)
	}
	return report
}

func (f *reviewFixture) requireState(g controlplane.LeaseGrant, state measures.State) controlplane.AttemptRecord {
	f.t.Helper()
	attempt, err := f.store.Attempt(f.t.Context(), g.ID)
	if err != nil || attempt.State != state {
		f.t.Fatalf("%s state = %s, want %s (error %v)", g.Role, attempt.State, state, err)
	}
	return attempt
}

const (
	noReviewFindings = `{"summary":"Approved.","findings":[],"open_decision":null}`
	foundDefect      = `{"summary":"Found an error.","findings":[{"question":"defect","at":{"path":"main.go","line":2},"origin":"change","trigger":"operator","consequence":"wrong_result","effect":"The input fails.","on_main":"The input succeeds.","elsewhere":[{"path":"main.go","line":3},{"path":"runner.go","line":1}],"evidence":"The changed parser rejects <empty> input.","edit":null,"title":"Handle empty input","done_when":"Empty input succeeds.","carries":null}],"open_decision":null}`
	confirmedDefect  = `{"checks":[{"finding":"1","holds":"yes","reason":"The parser rejects empty input.","origin":"change","trigger":"ordinary","consequence":"wrong_result","confirmed":[{"path":"main.go","line":3}],"duplicate":null,"group":null}]}`
)

func confirmedBlock() string {
	return strings.Replace(confirmedDefect, `[{"path":"main.go","line":3}]`, "[]", 1)
}

// Review selection must use the current risk class, carry top priority and
// brief the reviewer on the admitted comparison and the plan in force.
func TestReviewStartsForHeadClass(t *testing.T) {
	for _, role := range []string{reviewer, riskyReviewer} {
		t.Run(role, func(t *testing.T) {
			f := setupReview(t, "[work]\ngrace = { top = \"2m\", other = \"7m\" }")
			f.repo.fieldValues = map[string]string{"Priority": "p0"}
			plan := Plan{Generation: 1, Text: "Keep the parser strict."}
			if role == riskyReviewer {
				plan.Risk = []PlanRisk{{Category: "trust", Reason: "Parses registry input"}}
			}
			// The plan consumes a generation even though no author has run.
			a, err := f.store.GrantAttempt(t.Context(), controlplane.Grant{Runner: "worker", WorkItem: f.key.ID, Role: planner})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.store.ExpireAttempt(t.Context(), a.ID); err != nil {
				t.Fatal(err)
			}
			if err := RecordPlan(t.Context(), f.store, issueNumber, plan); err != nil {
				t.Fatal(err)
			}
			f.reviewPass()
			lease := f.grant(role, 2)
			if lease.TimeLeft != 2*time.Minute || string(lease.Files["review.patch"]) != "+change" ||
				!strings.Contains(lease.Brief, plan.Text) || strings.Contains(lease.Brief, "Parses registry input") != (role == riskyReviewer) {
				t.Fatalf("review grant lacks priority, comparison, or plan evidence: %+v", lease)
			}
			got := f.requireState(lease, measures.StateOpen)
			if got.BriefPR != 42 || got.BriefPRHead != lease.StartHead || !slices.Equal(got.Charged, []int{issueNumber}) {
				t.Fatalf("stored review grant = %+v", got.Grant)
			}
		})
	}
}

// An exclusion in only one risk class would still review some spike reports.
func TestReviewSkipsSpike(t *testing.T) {
	for _, role := range []string{reviewer, riskyReviewer} {
		t.Run(role, func(t *testing.T) {
			f := setupReview(t, riskConfig)
			if role == riskyReviewer {
				f.repo.prs[0].Labels = []string{"risk/change"}
			}
			f.repo.liveLabels = map[string]github.Attribution{"spike": {}}
			f.reviewPass()
			f.noGrant()
		})
	}
}

// Skipping just the reviewer selection would still let held findings start a checker.
func TestReviewLeavesHeldResultOnSpike(t *testing.T) {
	f := setupReview(t)
	f.reviewPass()
	g := f.grant(reviewer, 1)
	f.endReview(g, foundDefect)
	f.repo.liveLabels = map[string]github.Attribution{"spike": {}}
	f.pass()
	f.reviewPass()
	f.requireState(g, measures.StateEnded)
	f.noGrant()
}

// Returning without withdrawing demand would let the runner take the old review job.
func TestReviewWithdrawsDemandForSpike(t *testing.T) {
	f := setupReview(t)
	f.reviewPass()
	f.repo.liveLabels = map[string]github.Attribution{"spike": {}}
	f.reviewPass()
	f.noGrant()
}

// A CI failure after the start of a review must not strand its findings.
// Discarding the held result, or scheduling after a completed check, also fails.
func TestReviewHoldsResults(t *testing.T) {
	for _, ciFailed := range []bool{false, true} {
		t.Run(fmt.Sprintf("CI failed %t", ciFailed), func(t *testing.T) {
			f := setupReview(t, ciConfig)
			f.reviewPass() // No CI result yet.
			g := f.grant(reviewer, 1)
			report := f.endReview(g, foundDefect)
			if ciFailed {
				f.repo.checkRuns = []github.MergeCheckRun{{ID: 1, Name: "CI", AppSlug: "github-actions", Conclusion: "failure"}}
			}
			f.pass()
			f.reviewPass()
			f.pass()
			grants := f.sync(report).Granted
			if len(grants) != 1 || grants[0].Role != checker || grants[0].Generation != 2 {
				t.Fatalf("after re-reporting reviewer, grants = %+v, want checker", grants)
			}
			c := grants[0]
			f.requireState(g, measures.StateEnded)
			record := f.requireState(c, measures.StateOpen)
			if record.ReviewAttempt != g.ID || !strings.Contains(c.Brief, "<empty>") {
				t.Fatalf("checker does not see the held findings: %+v", c)
			}
			f.endReview(c, confirmedDefect)
			f.pass()
			f.requireState(g, measures.StateEnded)
			f.requireState(c, measures.StateEnded)
			f.phase(AtWork)
			f.reviewPass()
			f.noGrant()
			f.requireState(g, measures.StateSettled)
			f.requireState(c, measures.StateSettled)
		})
	}

	t.Run("no findings", func(t *testing.T) {
		f := setupReview(t)
		f.reviewPass()
		g := f.grant(reviewer, 1)
		f.endReview(g, noReviewFindings)
		f.pass()
		f.reviewPass()
		f.noGrant()
		f.requireState(g, measures.StateSettled)
	})
}

// Review failures must settle for retry, without becoming author failures.
func TestReviewRetriesFailedReviewer(t *testing.T) {
	f := setupReview(t, ciConfig)
	for generation := int64(1); generation <= 2; generation++ {
		f.reviewPass()
		g := f.grant(reviewer, generation)
		f.sync(controlplane.AttemptReport{ID: g.ID, Generation: g.Generation, Result: &controlplane.AttemptResult{Outcome: measures.OutcomeFailed}})
		f.reviewPass()
		f.noGrant()
		f.pass()
		f.requireState(g, measures.StateSettled)
	}
	f.reviewPass()
	g := f.grant(reviewer, 3)
	if _, err := f.store.ExpireAttempt(t.Context(), g.ID); err != nil {
		t.Fatal(err)
	}
	f.repo.checkRuns = []github.MergeCheckRun{{ID: 1, Name: "CI", AppSlug: "github-actions", Conclusion: "failure"}}
	f.pass()
	f.grant(implementer, 4)
}

const reviewRunnerGate = `
[gates.vm]
command = ["vm"]
timeout = "1h"
`

// Checking only the phase would let the reviewer race the required runner gate.
func TestReviewWaitsForRunnerGate(t *testing.T) {
	f := setupReview(t, reviewRunnerGate)
	f.reviewPass()
	f.noGrant()
	f.pass()
	grants := f.syncReport(controlplane.SyncReport{SupportsGateBase: true, FreeSlots: map[string]int{"build": 1}}).Granted
	if len(grants) != 1 || grants[0].Kind() != controlplane.KindGate {
		t.Fatalf("grants = %+v, want the required runner gate", grants)
	}
	gate := grants[0]
	// Record the runner's passing evidence without exercising GitHub check
	// publication, which the gate controller's tests cover.
	result := controlplane.AttemptResult{Outcome: measures.OutcomeDone, Gate: &controlplane.GateResult{
		Status: "pass", Environment: "shell", Report: []byte(`{"status":"pass","summary":"gate passed","failures":[]}`),
	}}
	if _, _, err := f.store.EndAttempt(t.Context(), gate.ID, result); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SettleApplied(t.Context(), gate.ID); err != nil {
		t.Fatal(err)
	}
	f.reviewPass()
	f.grant(reviewer, 2)
}

// Reject either pass replacing the other controller's demand for the item.
func TestReviewDemandCoexistsWithJourneySpec(t *testing.T) {
	for _, reviewFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("review first %t", reviewFirst), func(t *testing.T) {
			f := setupReview(t, journeyLabels)
			f.repo.prs[0].Labels = []string{"workflow"}
			if reviewFirst {
				f.reviewPass()
				f.pass()
			} else {
				f.pass()
				f.reviewPass()
			}
			roles := make(map[string]bool)
			f.syncReport(controlplane.SyncReport{
				Labels: []string{"fixture", "alternate"}, FreeSlots: map[string]int{"agent": 1},
				AdmitGrant: func(_ controlplane.SyncAnswer, lease *controlplane.LeaseGrant) bool {
					roles[lease.Role] = true
					return false
				},
			})
			if !maps.Equal(roles, map[string]bool{reviewer: true, planner: true}) {
				t.Fatalf("candidate grants = %v, want reviewer and journey planner", roles)
			}
		})
	}
}

// Runner gate and journey dispatch both need the ownership check even when
// the WorkItem phase itself does not ask for an author.
func TestReviewLeavesForeignPullRequestAlone(t *testing.T) {
	for _, config := range []string{"", reviewRunnerGate} {
		f := setupReview(t, journeyLabels, config)
		f.repo.prs[0].Labels = []string{"workflow"}
		f.repo.prs[0].Author.ID = botAccount + 1
		f.pass()
		f.reviewPass()
		if grants := f.syncReport(controlplane.SyncReport{
			SupportsGateBase: true, Labels: []string{"fixture", "alternate"}, FreeSlots: map[string]int{"agent": 1, "build": 1},
		}).Granted; len(grants) != 0 {
			t.Fatalf("foreign PR was granted work: %+v", grants)
		}
		if attempts, err := f.store.WorkItemAttempts(t.Context(), f.key.ID); err != nil || len(attempts) != 0 {
			t.Fatalf("foreign PR has attempts: %v (%v)", attempts, err)
		}
		if f.repo.checkWrites != 0 || f.repo.patchReads != 0 {
			t.Fatalf("foreign PR caused %d check writes and %d patch comparisons", f.repo.checkWrites, f.repo.patchReads)
		}
	}
}

type reviewAdmission struct {
	fakeMaterial
	revoked string
}

func (m reviewAdmission) HeadAdmitted(_ context.Context, _ controlplane.Key, _, head string) (bool, error) {
	return head != m.revoked, nil
}

// Revoking just the earlier head must remove both its patch and the comparison
// request. The durable finding still belongs in the later round.
func TestReviewRechecksEarlierHeadAdmission(t *testing.T) {
	f := setupReview(t)
	f.reviewPass()
	g := f.grant(reviewer, 1)
	f.endReview(g, foundDefect)
	f.reviewPass()
	c := f.grant(checker, 2)
	f.endReview(c, confirmedBlock())
	f.reviewPass()
	f.repo.prs[0].HeadOID = "next"
	f.reviews.material = reviewAdmission{fakeMaterial: true, revoked: g.StartHead}
	f.reviewPass()
	later := f.grant(reviewer, 3)
	if _, exists := later.Files["earlier.patch"]; exists || slices.Contains(f.repo.patchBases, g.StartHead) {
		t.Fatalf("revoked head reached a comparison: bases %v, files %v", f.repo.patchBases, later.Files)
	}
	if !strings.Contains(later.Brief, "comparison with the earlier head is unavailable") ||
		!strings.Contains(later.Brief, `"disposition":"block"`) || !strings.Contains(later.Brief, `"trigger":"ordinary"`) ||
		!strings.Contains(later.Brief, "Finding 1") || strings.Contains(later.Brief, "runner.go") {
		t.Fatalf("later brief lacks the verified finding or includes unconfirmed sites: %s", later.Brief)
	}
	if context := later.ResultContext; context == nil || !context.LaterRound || context.EarlierFindings != 1 {
		t.Fatalf("later review context = %+v", context)
	}
}

func (f *reviewFixture) moveReviewHead(role, head string, turns ...controlplane.TurnGrant) {
	f.t.Helper()
	ctx := f.t.Context()
	old := f.repo.prs[0].HeadOID
	grant := controlplane.Grant{
		Runner: "worker", WorkItem: f.key.ID, Role: role, WritesBranch: true,
		Branch: Branch(issueNumber), StartHead: old,
	}
	switch role {
	case controlplane.RebaseRole:
		grant.Inputs = controlplane.LeaseInputs{KindInputs: controlplane.RebaseInputs{Onto: defaultHead, Turns: turns}}
	case debugger:
		grant.Profile = "fixture/debug/high"
	default:
		grant.Profile = "fixture/write/medium"
	}
	a, err := f.store.GrantAttempt(ctx, grant)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, turn := range turns {
		if err := f.leases.RecordTurnUsage(ctx, grant.Runner, a.ID, a.Generation, controlplane.TurnUsage{
			Role: turn.Role, Usage: controlplane.UsageSnapshot{Sequence: 1}, Final: true,
		}); err != nil {
			f.t.Fatal(err)
		}
	}
	push := controlplane.Push{AttemptID: a.ID, Number: 1, Commit: head, Replaces: old, Kind: controlplane.PushPassing, Environment: "shell"}
	if _, move, err := f.store.RecordPush(ctx, push); err != nil || !move {
		f.t.Fatalf("push = %t (%v)", move, err)
	}
	if err := f.store.RecordPushOutcome(ctx, a.ID, 1, controlplane.PushMoved); err != nil {
		f.t.Fatal(err)
	}
	if _, apply, err := f.store.EndAttempt(ctx, a.ID, controlplane.AttemptResult{Outcome: measures.OutcomeDone}); err != nil || !apply {
		f.t.Fatalf("end author = %t (%v)", apply, err)
	}
	if _, err := f.store.SettleApplied(ctx, a.ID); err != nil {
		f.t.Fatal(err)
	}
	f.repo.prs[0].HeadOID = head
}

// Both judges look past a mechanical rebase to the attempt that wrote the head.
func TestReviewProfilesDifferFromHeadAuthor(t *testing.T) {
	f := setupReview(t)
	f.moveReviewHead(implementer, "authored")
	f.moveReviewHead(controlplane.RebaseRole, "rebased")
	f.reviewPass()
	g := f.grant(reviewer, 3)
	f.requireProfile(g, "alternate/plan/low", "fallback-model", agent.Price{Input: 4})
	f.endReview(g, foundDefect)
	f.reviewPass()
	c := f.grant(checker, 4)
	f.requireProfile(c, "alternate/plan/low", "fallback-model", agent.Price{Input: 4})
}

// Reject choosing a different reviewer or checker after the cheaper profiles
// become available again, while the previous profiles remain independent.
func TestReviewKeepsIndependentProfiles(t *testing.T) {
	f := setupReview(t)
	f.moveReviewHead(debugger, "authored")
	ctx := t.Context()
	reset := f.now.Add(time.Minute)
	if err := f.budget.RecordReading(ctx, "primary", f.now, agent.PlanUsage{Limits: []agent.LimitRow{
		{Window: agent.WindowWeekly, Used: 100, ResetsAt: reset},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.budget.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	f.reviewPass()
	g := f.grant(reviewer, 2)
	f.requireProfile(g, "alternate/plan/low", "fallback-model", agent.Price{Input: 4})
	f.endReview(g, foundDefect)
	f.reviewPass()
	c := f.grant(checker, 3)
	f.requireProfile(c, "alternate/plan/low", "fallback-model", agent.Price{Input: 4})
	f.endReview(c, confirmedBlock())
	f.reviewPass()

	f.now = reset
	if _, err := f.budget.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	f.moveReviewHead(debugger, "next")
	f.reviewPass()
	g = f.grant(reviewer, 5)
	f.requireProfile(g, "alternate/plan/low", "fallback-model", agent.Price{Input: 4})
	if _, ok := g.Files["earlier.patch"]; !ok {
		t.Fatalf("later reviewer is missing the admitted earlier comparison: %+v", g.Files)
	}
	f.endReview(g, strings.Replace(foundDefect, `"carries":null`, `"carries":"1"`, 1))
	f.reviewPass()
	c = f.grant(checker, 6)
	f.requireProfile(c, "alternate/plan/low", "fallback-model", agent.Price{Input: 4})
}
