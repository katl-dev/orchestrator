package workitem

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/github"
	journeyjudge "github.com/katl-dev/orchestrator/controlplane/judge"
	"github.com/katl-dev/orchestrator/internal/apiserver"
	"github.com/katl-dev/orchestrator/internal/apitransport/apitest"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
)

func resetClient(f *fixture, opts ...grpc.DialOption) (apiv1.APIClient, context.Context) {
	f.t.Helper()
	server, err := apiserver.NewServer("maintainer-token", nil, func() (*controlplane.Store, error) {
		return f.store, nil
	}, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(f.t.Context(), 10*time.Second)
	f.t.Cleanup(cancel)
	client := apiv1.NewAPIClient(apitest.Connect(f.t, server, opts...))
	return client, metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer maintainer-token")
}

func resetItem(f *fixture) {
	f.t.Helper()
	client, ctx := resetClient(f)
	if _, err := client.ResetCounters(ctx, &apiv1.ResetCountersRequest{Number: issueNumber, Key: "reset-1"}); err != nil {
		f.t.Fatal(err)
	}
}

// Reject an API reset that records history but leaves earlier spend in the
// issue cap, or removes that spend from the pool.
func TestWorkItemResetRestartsSpendCap(t *testing.T) {
	f := setup(t, "[work.spend_cap]", "ordinary = 5", "risky = 9")
	f.setupStopHolds()
	agents := fixtureAgents(false)
	b, err := budget.New(f.store, agents, f.decisions, budget.Config{
		Now:        func() time.Time { return f.now },
		SpendTerms: SpendTerms(f.store, f.repo),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := b.RecordCalibration(ctx, "primary", "weekly", "", 1); err != nil {
		t.Fatal(err)
	}
	if err := b.RecordReading(ctx, "primary", f.now, agent.PlanUsage{Limits: []agent.LimitRow{{
		Window:   agent.WindowWeekly,
		Used:     20,
		ResetsAt: f.now.Add(24 * time.Hour),
	}}}); err != nil {
		t.Fatal(err)
	}
	grant := controlplane.Grant{
		WorkItem: f.key.ID,
		Role:     implementer,
		Runner:   "worker",
		Charged:  []int{issueNumber},
		Profile:  "fixture/write/medium",
		Rates:    map[string]agent.Price{"write-model": {Input: 2}},
	}
	spend := func(tokens int64) {
		t.Helper()
		a, err := f.store.GrantAttempt(ctx, grant)
		if err != nil {
			t.Fatal(err)
		}
		usage := controlplane.UsageSnapshot{Sequence: 1, Usage: map[string]agent.Tokens{"write-model": {Input: tokens}}}
		if _, err := f.leases.RecordUsage(ctx, "worker", a.ID, a.Generation, usage); err != nil {
			t.Fatal(err)
		}
	}
	assertPacing := func(want float64) {
		t.Helper()
		if _, err := b.Pass(ctx); err != nil {
			t.Fatal(err)
		}
		pacing, _ := b.Pacing()
		if used := pacing.Pools[1].Limits[0].Used; used != want || !b.Admits(grant) {
			t.Fatalf("pool usage = %v, item admitted = %t, want %v and admission", used, b.Admits(grant), want)
		}
	}
	spend(2_000_000)
	assertPacing(24)
	resetItem(f)
	assertPacing(24)
	spend(1_000_000)
	assertPacing(26)
}

// Reject recording a second reset after a lost API response, posting a
// second comment after a lost GitHub response, and skipping posts on holds.
func TestWorkItemResetRecoversLostResponsesWhileHeld(t *testing.T) {
	f := setup(t)
	f.repo.liveLabels = map[string]github.Attribution{issues.ActionNeededLabel: {}}
	f.recordSpendHold()
	f.pass()
	f.phase(WaitMaintainer)

	dropResponse := true
	client, ctx := resetClient(f, grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, reply any, conn *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		err := invoke(ctx, method, req, reply, conn, opts...)
		if err == nil && method == apiv1.API_ResetCounters_FullMethodName && dropResponse {
			dropResponse = false
			return status.Error(codes.Unavailable, "reset response lost")
		}
		return err
	}))
	req := &apiv1.ResetCountersRequest{Number: issueNumber, Key: "reset-1"}
	f.repo.createCommentErr = context.DeadlineExceeded
	f.repo.landCommentOnError = true
	if _, err := client.ResetCounters(ctx, req); status.Code(err) != codes.Unavailable {
		t.Fatalf("first reset = %v, want lost response", err)
	}
	reset, err := client.ResetCounters(ctx, req)
	if err != nil || reset.GetNumber() != issueNumber || reset.GetUrl() != "https://github.com/o/r/issues/7" ||
		reset.GetSequence() <= 0 || reset.GetResetAt() == nil {
		t.Fatalf("recovered reset = %v, %v", reset, err)
	}
	again, err := client.ResetCounters(ctx, req)
	if err != nil || !proto.Equal(again, reset) {
		t.Fatalf("repeat = %v, %v, want %v", again, err, reset)
	}
	if f.repo.creates != 0 || f.repo.commentReads != 0 {
		t.Fatal("the API accessed GitHub before reconciliation")
	}

	f.pass()
	restartPlanController(f)
	f.now = f.now.Add(time.Minute)
	f.pass()
	f.pass()
	_, item := f.phase(WaitMaintainer)
	f.noGrant()
	hold, err := f.store.Get(ctx, controlplane.Key{Kind: controlplane.Decision, ID: "hold/7/spend/cap"})
	if err != nil || hold.Phase != "held" {
		t.Fatalf("hold = %+v, %v", hold, err)
	}
	if _, present := f.repo.liveLabels[issues.ActionNeededLabel]; !present {
		t.Fatal("reset removed the hold label")
	}
	if f.repo.creates != 1 || len(f.repo.comments) != 1 || item.ResetPosts[reset.GetSequence()].ObjectID != f.repo.comments[0].ID {
		t.Fatalf("reset did not recover one comment after %d creates: %v", f.repo.creates, f.repo.comments)
	}
	body := f.repo.comments[0].Body
	marker := issues.Marker(issues.ToolPrefix, "counter-reset", fmt.Sprintf("7/%d", reset.GetSequence()))
	if !strings.Contains(body, reset.GetResetAt().AsTime().Format(time.RFC3339Nano)) ||
		!strings.Contains(body, "An open hold still requires removing the `kindling/action-needed` label on GitHub.") ||
		!strings.HasSuffix(body, marker) {
		t.Fatalf("reset comment = %q", body)
	}

	history, err := client.ListEvents(ctx, &apiv1.ListEventsRequest{Kind: "work_items", ResourceId: "7"})
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, event := range history.GetEvents() {
		if event.GetCause() == "counters reset" {
			count++
			if event.GetSequence() != reset.GetSequence() || !proto.Equal(event.GetRecordedAt(), reset.GetResetAt()) ||
				event.GetFrom() != string(WaitMaintainer) || event.GetTo() != string(WaitMaintainer) {
				t.Fatalf("reset event = %v, want sequence and time from %v and an unchanged hold", event, reset)
			}
		}
	}
	if count != 1 {
		t.Fatalf("history lists %d resets, want one", count)
	}
}

// Reject tying posting to active delivery or making the API depend on GitHub.
func TestWorkItemResetPostsAfterGitHubRecoversOnDoneItem(t *testing.T) {
	f := setup(t)
	f.repo.state = "CLOSED"
	f.pass()
	f.phase(Done)
	f.repo.createCommentErr = &github.StatusError{Status: http.StatusTooManyRequests}
	resetItem(f)
	if _, err := f.reconcile(t.Context(), f.key); err == nil {
		t.Fatal("expected the refused comment to be retried")
	}
	if len(f.repo.comments) != 0 {
		t.Fatal("comment appeared during the failure")
	}
	f.repo.createCommentErr = nil
	f.now = f.now.Add(time.Minute)
	f.pass()
	f.pass()
	f.phase(Done)
	if len(f.repo.comments) != 1 || f.repo.creates != 2 {
		t.Fatalf("comments after recovery = %v, creates = %d", f.repo.comments, f.repo.creates)
	}
}

func reportResetTestFailure(f *fixture, grant controlplane.LeaseGrant) {
	f.t.Helper()
	f.sync(controlplane.AttemptReport{
		ID:         grant.ID,
		Generation: grant.Generation,
		Result:     &controlplane.AttemptResult{Outcome: measures.OutcomeFailed},
	})
	f.pass()
	f.pass()
}

// Reject counting failures at report time and carrying the old debugger streak forward.
func TestWorkItemResetRestartsAuthorFailures(t *testing.T) {
	f := setup(t)
	f.repo.prs = []github.PR{{Number: 42, State: "CLOSED", HeadOID: "closed-head"}}
	f.pass()
	reportResetTestFailure(f, f.grant(implementer, 1))
	late := f.grant(implementer, 2)
	resetItem(f)
	reportResetTestFailure(f, late)
	reportResetTestFailure(f, f.grant(implementer, 3))
	reportResetTestFailure(f, f.grant(implementer, 4))
	f.grant(debugger, 5)
}

// Reject raising a planner retry hold from two failures granted before the reset.
func TestWorkItemResetRestartsPlannerRetries(t *testing.T) {
	f := setup(t)
	f.setupStopHolds()
	f.repo.prs = []github.PR{{Number: 42, State: "CLOSED", HeadOID: "closed-head"}}
	f.pass()
	author := f.grant(implementer, 1)
	f.sync(reportStop(t, author, "handover", "split"))
	f.pass()
	f.pass()
	reportResetTestFailure(f, f.grant(planner, 2))
	late := f.grant(planner, 3)
	resetItem(f)
	reportResetTestFailure(f, late)
	reportResetTestFailure(f, f.grant(planner, 4))
	reportResetTestFailure(f, f.grant(planner, 5))
	f.phase(WaitMaintainer)
	f.noGrant()
}

// Reject counting a rejection recorded after the reset for a pre-reset review
// grant or clearing its verdict on the unchanged head.
func TestWorkItemResetRestartsReviewRejections(t *testing.T) {
	f := setup(t, "[work]\nreview_rounds = 1\n")
	f.repo.prs = []github.PR{{Number: 42, State: "OPEN", HeadOID: "head", Author: github.Actor{ID: botAccount}}}
	f.settleHistoricalStop(implementer, "handover", "retry", nil)
	late, err := f.store.GrantAttempt(t.Context(), controlplane.Grant{WorkItem: f.key.ID, Role: reviewer})
	if err != nil {
		t.Fatal(err)
	}
	resetItem(f)
	result := controlplane.AttemptResult{Outcome: measures.OutcomeDone}
	if _, ok, err := f.store.EndAttempt(t.Context(), late.ID, result); err != nil || !ok {
		t.Fatalf("late review result accepted = %v, error = %v", ok, err)
	}
	if ok, err := f.store.SettleApplied(t.Context(), late.ID); err != nil || !ok {
		t.Fatalf("late review settled = %v, error = %v", ok, err)
	}
	if err := RecordReview(t.Context(), f.store, issueNumber, Review{
		Generation: late.Generation,
		Head:       "head",
		Reviewer:   late.ID,
		Verdict:    review.Changes,
	}); err != nil {
		t.Fatal(err)
	}
	assertPhase := func(want Phase, wantRule int) {
		t.Helper()
		cfg, _, _ := f.store.Target()
		facts, err := f.observe(t.Context(), f.key, itemRecord{Issue: issueNumber}, cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		if phase, rule := Compute(facts); phase != want || rule != wantRule {
			t.Fatalf("rejection gives %s by rule %d, want %s by rule %d", phase, rule, want, wantRule)
		}
	}
	assertPhase(ToFix, 15)

	f.recordReviewVerdict(review.Changes, false)
	assertPhase(ToPlan, 14)
}

// Reject leaving an old plan in the planner allowance after the reset.
func TestWorkItemResetRestartsPlannerAllowance(t *testing.T) {
	f := setup(t)
	f.planFirst()
	resetItem(f)
	f.repo.prs = []github.PR{{Number: 42, State: "OPEN", HeadOID: "head", Author: github.Actor{ID: botAccount}}}
	generation := f.recordReviewVerdict(review.Design, true)
	f.pass()
	f.phase(ToPlan)
	f.grant(planner, generation+1)
}

// Reject applying a reset to the earlier decision that justified a planner
// grant. Its plan must still lead to the first author on the rejected head.
func TestWorkItemResetPreservesHistoricalPlannerRoute(t *testing.T) {
	f := setup(t, "[work]\nreview_rounds = 3\n")
	generation := f.reviewStopFixture(false, review.Changes)
	f.pass()
	p := f.grant(planner, generation+1)
	resetItem(f)
	reportPlan(f, p, planText)
	f.pass()
	f.pass()
	f.phase(ToImplement)
	if a := f.grant(implementer, p.Generation+1); a.StartHead != "head" {
		t.Fatalf("first author started at %s, want head", a.StartHead)
	}
}

// Reject keeping a closed item's exhausted journey blocked or counting its
// late environment judgement by the judge's grant instead of the run's.
func TestWorkItemResetRestartsJourneyFailures(t *testing.T) {
	f := setupJourney(t, plannedJourney, true, journeyConfig)
	pr := f.mergeJourneyPR()
	f.repo.state = "CLOSED"
	invalid := journeyReportBody(strings.Replace(journeyPass, `"1"`, `"2"`, 1), "", "null")
	failJourney := func(gen int64) {
		t.Helper()
		f.pass()
		g := f.journeyGrant(gen)
		if g.StartHead != pr.HeadOID {
			t.Fatalf("journey %d tested %s, want %s", gen, g.StartHead, pr.HeadOID)
		}
		f.endJourney(g, invalid)
		f.pass()
	}
	failJourney(1)
	failJourney(2)
	f.pass()
	late := f.journeyGrant(3)
	client, ctx := resetClient(f.fixture)
	if _, err := client.ResetCounters(ctx, &apiv1.ResetCountersRequest{Number: issueNumber, Key: "reset-1"}); err != nil {
		t.Fatal(err)
	}
	f.endJourney(late, journeyReportBody(journeyFail, journeyBlocking+","+journeyNonblocking, journeyFailedState))
	f.pass()
	f.pass()
	judge := f.grant(journeyjudge.Role, 4)
	f.endReview(judge, mixedJourneyVerdict)
	f.pass()

	failJourney(5)
	failJourney(6)
	failJourney(7)
	f.pass()
	f.noJourneyGrant()
	f.requireJourneyRuns(journeyError, journeyError, journeyFailed, journeyError, journeyError, journeyError)
	if _, err := client.ResetCounters(ctx, &apiv1.ResetCountersRequest{Number: issueNumber, Key: "reset-2"}); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.journeyGrant(8)
}
