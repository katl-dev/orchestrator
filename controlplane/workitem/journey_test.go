package workitem

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

const journeyConfig = `
[journeys]
build = ["build-world"]
up = ["start-world"]
clean = ["clean-world"]
requires = ["images"]
timeout = "1m"
`

func setupJourney(t *testing.T, spec string, marked bool, config ...string) *reviewFixture {
	t.Helper()
	agents := reviewAgents()
	agents.Roles[journeyRunner] = []agent.Profile{{Harness: "fixture", Model: "plan", Effort: "low"}}
	agents.Roles["journey-runner-exploratory"] = []agent.Profile{{Harness: "fixture", Model: "write", Effort: "medium"}}
	f := setupReviewWithAgents(t, agents, append([]string{journeyLabels}, config...)...)
	if marked {
		f.repo.prs[0].Labels = []string{"workflow"}
	}
	f.selectJourneySpec(spec, 1)
	return f
}

func (f *reviewFixture) selectJourneySpec(spec string, gen int64) {
	f.t.Helper()
	var parsed roles.JourneySpec
	if err := json.Unmarshal([]byte(spec), &parsed); err != nil {
		f.t.Fatal(err)
	}
	item, row, err := f.journeyItem(f.t.Context(), f.key)
	if err != nil {
		f.t.Fatal(err)
	}
	item.selectJourney(gen, f.repo.prs[0].HeadOID, &parsed)
	if err := f.saveItemProgress(f.t.Context(), f.key, &row, item); err != nil {
		f.t.Fatal(err)
	}
}

func (f *reviewFixture) approveJourneyHead(gen int64) {
	f.t.Helper()
	pr := latestPullRequest(f.repo.prs)
	if err := RecordReview(f.t.Context(), f.store, issueNumber, Review{
		Generation: gen, PR: pr.Number, Head: pr.HeadOID, Verdict: review.Approve,
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *reviewFixture) syncJourney(reports ...controlplane.AttemptReport) []controlplane.LeaseGrant {
	f.t.Helper()
	return f.syncReport(controlplane.SyncReport{
		Labels: []string{"fixture", "images"}, SupportsScreenedWorldCalls: true,
		FreeSlots: map[string]int{"agent": 1, "vm": 2}, Attempts: reports,
	}).Granted
}

func (f *reviewFixture) journeyGrant(gen int64) controlplane.LeaseGrant {
	f.t.Helper()
	grants := f.syncJourney()
	if len(grants) != 1 || grants[0].Role != journeyRunner || grants[0].Generation != gen {
		f.t.Fatalf("grants = %+v, want one %s at generation %d", grants, journeyRunner, gen)
	}
	return grants[0]
}

func (f *reviewFixture) noJourneyGrant() {
	f.t.Helper()
	if grants := f.syncJourney(); len(grants) != 0 {
		f.t.Fatalf("unexpected grants: %+v", grants)
	}
}

// Reject dispatch without the mark or setup command, the wrong profile or
// setup for the spec's mode, and a brief carrying authoring context.
func TestJourneyRunDispatch(t *testing.T) {
	for _, tc := range []struct {
		name, spec, config, profile, setup string
		marked                             bool
		nodes                              int
	}{
		{"full", plannedJourney, journeyConfig, "fixture/plan/low", "One node", true, 1},
		{"exploratory", deliveredJourney, journeyConfig, "fixture/write/medium", "Two nodes", true, 2},
		{"unmarked", plannedJourney, journeyConfig, "", "", false, 0},
		{"no up command", plannedJourney, "", "", "", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupJourney(t, tc.spec, tc.marked, tc.config)
			f.repo.issueBody = "Private issue description."
			f.repo.prs[0].Body = "Private PR description."
			if err := RecordPlan(t.Context(), f.store, issueNumber, Plan{Generation: 1, Text: "Private plan description."}); err != nil {
				t.Fatal(err)
			}
			f.approveJourneyHead(2)
			f.pass()
			if tc.nodes == 0 {
				f.noJourneyGrant()
				f.requireAttempts(0)
				return
			}
			grant := f.journeyGrant(1)
			if grant.Profile != tc.profile || grant.JourneySetup == nil ||
				*grant.JourneySetup != (target.UpSetup{Nodes: tc.nodes, Config: tc.setup}) ||
				!maps.Equal(grant.Slots, map[string]int{"agent": 1, "vm": tc.nodes}) {
				t.Fatalf("journey profile, setup or slots are wrong: %+v", grant)
			}
			before, body, found := strings.Cut(grant.Brief, "```\n")
			body, after, closed := strings.Cut(body, "```\n")
			if !found || !closed || strings.TrimSpace(before) != "## Journey spec in force" || after != "" {
				t.Fatalf("brief contains material outside the spec: %s", grant.Brief)
			}
			var got, want roles.JourneySpec
			if err := json.Unmarshal([]byte(body), &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(tc.spec), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("brief spec = %+v, want %+v", got, want)
			}
			a := f.requireState(grant, measures.StateOpen)
			if a.BriefPR != 42 || a.StartHead != "head" || a.BriefPRHead != "head" {
				t.Fatalf("journey target = %+v", a.Grant)
			}
			f.pass()
			f.noJourneyGrant()
		})
	}
}

// Reject letting an unapproved journey take the attempt that review needs.
func TestJourneyRunWaitsForReview(t *testing.T) {
	f := setupJourney(t, plannedJourney, true, journeyConfig)
	f.pass()
	f.noJourneyGrant()
	f.reviewPass()
	grants := f.syncJourney()
	if len(grants) != 1 || grants[0].Role != reviewer {
		t.Fatalf("grants = %+v, want the reviewer", grants)
	}
	g := grants[0]
	f.pass()
	f.noJourneyGrant()
	f.endReview(g, noReviewFindings)
	f.approveJourneyHead(1)
	if _, err := f.store.SettleApplied(t.Context(), g.ID); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.journeyGrant(2)
}

// Reject replacing runner gate demand with a journey, or leaving the journey
// unqueued after the runner gate publishes its result.
func TestJourneyRunWaitsForRunnerGate(t *testing.T) {
	f := setupJourney(t, plannedJourney, true, journeyConfig, reviewRunnerGate)
	f.reconciler.repo = journeyGateRepository{f.repo}
	f.approveJourneyHead(1)
	f.pass()
	grants := f.syncReport(controlplane.SyncReport{
		Labels: []string{"fixture", "images"}, SupportsScreenedWorldCalls: true, SupportsGateBase: true,
		FreeSlots: map[string]int{"agent": 1, "vm": 2, "build": 1},
	}).Granted
	if len(grants) != 1 || grants[0].Kind() != controlplane.KindGate {
		t.Fatalf("grants = %+v, want the required runner gate", grants)
	}
	gate := grants[0]
	f.pass()
	f.noJourneyGrant()
	result := controlplane.AttemptResult{Outcome: measures.OutcomeDone, Gate: &controlplane.GateResult{
		Status: "pass", Environment: "shell", Report: []byte(`{"status":"pass","summary":"gate passed","failures":[]}`),
	}}
	if _, _, err := f.store.EndAttempt(t.Context(), gate.ID, result); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.requireState(gate, measures.StateSettled)
	f.pass()
	f.journeyGrant(2)
}

type journeyGateRepository struct{ repository }

func (journeyGateRepository) KeepCheck(ctx context.Context, _ time.Time, intent *github.KeyedCreate, _ github.Check, save func(context.Context) error) (github.Progress, error) {
	intent.ObjectID = 1
	return github.Progress{Done: true}, save(ctx)
}

// Reject requiring the ready-to-merge phase after the PR enters the queue.
func TestJourneyRunStartsWhileQueued(t *testing.T) {
	f := setupJourney(t, plannedJourney, true, journeyConfig)
	f.approveJourneyHead(1)
	if err := WriteMerge(t.Context(), f.store, f.key, controlplane.Resource{}, MergeRecord{PR: 42, Head: "head"}, MergeQueued, "", "queued"); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.phase(Queued)
	f.journeyGrant(1)
}

type journeyAdmission struct {
	materialSource
	issueAdmitted bool
}

func (m journeyAdmission) IssueMaterial(context.Context, int, string) (admission.Material, error) {
	return admission.Material{Admitted: m.issueAdmitted}, nil
}

// Reject a head-only admission check, or leaving queued demand behind when
// an outsider edit makes the issue ineligible.
func TestJourneyRunChecksAdmission(t *testing.T) {
	for _, reason := range []string{"foreign PR", "unadmitted head", "issue withdrawn"} {
		t.Run(reason, func(t *testing.T) {
			f := setupJourney(t, plannedJourney, true, journeyConfig)
			f.approveJourneyHead(1)
			switch reason {
			case "foreign PR":
				f.repo.prs[0].Author.ID = botAccount + 1
			case "unadmitted head":
				f.material = reviewAdmission{materialSource: f.material, revoked: "head"}
			case "issue withdrawn":
				f.pass()
				f.requireJourneyRuns(journeyPending)
				f.material = journeyAdmission{materialSource: f.material}
			}
			f.pass()
			f.noJourneyGrant()
			f.requireAttempts(0)
		})
	}
}

func (f *reviewFixture) requireJourneyRuns(states ...journeyState) []journeyRun {
	f.t.Helper()
	runs := f.storedItem().JourneyRuns
	if len(runs) != len(states) {
		f.t.Fatalf("journey runs = %+v, want states %v", runs, states)
	}
	for i, run := range runs {
		if run.State != states[i] {
			f.t.Fatalf("journey run %d = %+v, want state %s", i, run, states[i])
		}
	}
	return runs
}

func (f *reviewFixture) replaceJourneyPR() {
	old := &f.repo.prs[0]
	replacement := *old
	old.State = "CLOSED"
	replacement.Number++
	f.repo.prs = append(f.repo.prs, replacement)
}

const journeyPass = `{"expected":"Input is accepted","status":"pass","calls":["1"],"observed":"The input was accepted."}`

func journeyReportBody(outcomes, surprises, failedState string) string {
	return fmt.Sprintf(`{"outcomes":[%s],"surprises":[%s],"failed_state":%s}`, outcomes, surprises, failedState)
}

func (f *reviewFixture) endJourney(g controlplane.LeaseGrant, body string) {
	f.t.Helper()
	call, err := json.Marshal(apitransport.WorldCall{Number: 1, Kind: "user"})
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.leases.RecordWorldCall(f.t.Context(), "worker", g.ID, g.Generation, 1, int64(len(call)), 0, call); err != nil {
		f.t.Fatal(err)
	}
	if grants := f.syncJourney(controlplane.AttemptReport{
		ID: g.ID, Generation: g.Generation, Result: harnessResult(f.t, body),
	}); len(grants) != 0 {
		f.t.Fatalf("unexpected grants while ending journey: %+v", grants)
	}
}

// Reject applying a result by generation and head alone when the two PRs
// share a commit, including when both have the same pending generation.
func TestJourneyRunReplacementPR(t *testing.T) {
	for _, firstGranted := range []bool{false, true} {
		t.Run(fmt.Sprintf("first granted %t", firstGranted), func(t *testing.T) {
			f := setupJourney(t, plannedJourney, true, journeyConfig)
			f.approveJourneyHead(1)
			f.pass()
			var grant controlplane.LeaseGrant
			if firstGranted {
				grant = f.journeyGrant(1)
			}
			f.replaceJourneyPR()
			f.approveJourneyHead(2)
			f.pass()
			if firstGranted {
				f.noJourneyGrant()
			} else {
				grant = f.journeyGrant(1)
			}
			f.endJourney(grant, journeyReportBody(journeyPass, "", "null"))
			f.pass()
			if firstGranted {
				run := f.requireJourneyRuns(journeyPassed)[0]
				if run.PR != 42 || run.Head != "head" {
					t.Fatalf("result recorded for wrong run: %+v", run)
				}
				f.pass()
				f.journeyGrant(2)
			} else {
				runs := f.requireJourneyRuns(journeyPending, journeyPassed)
				if runs[0].PR != 42 || runs[1].PR != 43 || runs[1].Head != "head" || runs[0].Generation != runs[1].Generation {
					t.Fatalf("wrong runs after PR replacement: %+v", runs)
				}
			}
		})
	}
}

// Reject trusting unstored calls, accepting changed, missing or reordered
// outcomes, using the current spec during settlement, or losing results when
// the attempt expires or the PR merges.
func TestJourneyRunResults(t *testing.T) {
	const (
		blocking    = `{"call":"1","observed":"The parser stopped.","expected":"The parser runs.","severity":"blocking","explains":["1"],"repeated":"yes","reproduced":"yes"}`
		nonblocking = `{"call":"1","observed":"There was a warning.","expected":"No warning.","severity":"nonblocking","explains":[],"repeated":"yes","reproduced":"yes"}`
		failedState = `"Read the parser status at call 1."`
		otherPass   = `{"expected":"The status is shown","status":"pass","calls":["1"],"observed":"The status appeared."}`
	)
	twoOutcomes := strings.Replace(plannedJourney, `"Input is accepted"`, `"Input is accepted","The status is shown"`, 1)
	for _, tc := range []struct {
		name, spec, result string
		state              journeyState
		replaceSpec, merge bool
	}{
		{name: "pass", result: journeyReportBody(journeyPass, "", "null"), state: journeyPassed},
		{name: "fail", result: journeyReportBody(strings.Replace(journeyPass, `"pass"`, `"fail"`, 1), blocking, failedState), state: journeyFailed},
		{name: "unreached", result: journeyReportBody(strings.Replace(journeyPass, `"pass"`, `"unreached"`, 1), blocking, failedState), state: journeyFailed},
		{name: "surprise", result: journeyReportBody(journeyPass, nonblocking, failedState), state: journeyFailed},
		{name: "unstored call", result: journeyReportBody(strings.Replace(journeyPass, `"1"`, `"2"`, 1), "", "null"), state: journeyError},
		{name: "omitted outcome", spec: twoOutcomes, result: journeyReportBody(journeyPass, "", "null"), state: journeyError},
		{name: "reordered outcomes", spec: twoOutcomes, result: journeyReportBody(otherPass+","+journeyPass, "", "null"), state: journeyError},
		{name: "expired", state: journeyError},
		{name: "replaced spec", result: journeyReportBody(journeyPass, "", "null"), state: journeyPassed, replaceSpec: true},
		{name: "changed outcome under replaced spec", result: journeyReportBody(otherPass, "", "null"), state: journeyError, replaceSpec: true},
		{name: "merged PR", result: journeyReportBody(journeyPass, "", "null"), state: journeyPassed, merge: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := tc.spec
			if spec == "" {
				spec = plannedJourney
			}
			f := setupJourney(t, spec, true, journeyConfig)
			f.approveJourneyHead(1)
			f.pass()
			grant := f.journeyGrant(1)
			if tc.replaceSpec {
				f.selectJourneySpec(deliveredJourney, 2)
			}
			if tc.merge {
				f.repo.prs[0].State, f.repo.state = "MERGED", "CLOSED"
				f.pass()
			}
			if tc.result == "" {
				if _, err := f.store.ExpireAttempt(t.Context(), grant.ID); err != nil {
					t.Fatal(err)
				}
				f.pass()
				f.requireJourneyRuns(journeyError, journeyPending)
				return
			}
			f.endJourney(grant, tc.result)
			f.pass()
			run := f.requireJourneyRuns(tc.state)[0]
			if run.PR != 42 || run.Head != "head" || run.Selection.Generation != 1 || run.Selection.Spec.Expect[0] != "Input is accepted" {
				t.Fatalf("result recorded for wrong journey: %+v", run)
			}
			want := measures.OutcomeDone
			if tc.state == journeyError {
				want = measures.OutcomeFailed
			}
			if a := f.requireState(grant, measures.StateSettled); a.Outcome != want {
				t.Fatalf("attempt outcome = %s, want %s", a.Outcome, want)
			}
			if !tc.replaceSpec && tc.state != journeyError {
				f.pass()
				f.noJourneyGrant()
			}
		})
	}
}

// Reject a duplicate lease when the controller loses in-memory demand or
// restarts before applying the recorded outcome to the attempt.
func TestJourneyRunRestarts(t *testing.T) {
	for _, point := range []string{"intent", "grant", "record"} {
		t.Run(point, func(t *testing.T) {
			f := setupJourney(t, plannedJourney, true, journeyConfig)
			f.approveJourneyHead(1)
			f.pass()
			if point == "intent" {
				before := f.requireJourneyRuns(journeyPending)[0]
				restartPlanController(f.fixture)
				f.pass()
				if after := f.requireJourneyRuns(journeyPending)[0]; after.Generation != before.Generation {
					t.Fatalf("restart changed generation from %d to %d", before.Generation, after.Generation)
				}
			}
			g := f.journeyGrant(1)
			if point == "grant" {
				restartPlanController(f.fixture)
				f.pass()
				f.noJourneyGrant()
			}
			if point == "record" {
				invalid := strings.Replace(journeyPass, `"1"`, `"2"`, 1)
				f.endJourney(g, journeyReportBody(invalid, "", "null"))
				if err := f.recordJourneyRuns(t.Context(), f.key, f.requireAttempts(1)); err != nil {
					t.Fatal(err)
				}
				f.requireJourneyRuns(journeyError)
				restartPlanController(f.fixture)
				f.pass()
				if a := f.requireState(g, measures.StateSettled); a.Outcome != measures.OutcomeFailed {
					t.Fatalf("restart accepted invalid report: %+v", a)
				}
				f.requireJourneyRuns(journeyError)
			} else {
				f.endJourney(g, journeyReportBody(journeyPass, "", "null"))
				f.pass()
				f.requireJourneyRuns(journeyPassed)
			}
			f.noJourneyGrant()
			f.requireAttempts(1)
		})
	}
}

// Reject counting errors per PR or spec instead of per head, and carrying
// the old head's exhaustion over to a new head.
func TestJourneyRunLimitsErrorsByHead(t *testing.T) {
	f := setupJourney(t, plannedJourney, true, journeyConfig)
	f.approveJourneyHead(1)
	invalid := journeyReportBody(strings.Replace(journeyPass, `"1"`, `"2"`, 1), "", "null")
	for gen := int64(1); gen <= 3; gen++ {
		f.pass()
		g := f.journeyGrant(gen)
		f.endJourney(g, invalid)
		f.pass()
		if gen == 1 {
			f.selectJourneySpec(strings.Replace(plannedJourney, "Use the parser", "Retry using the parser", 1), 2)
		}
	}
	f.pass()
	f.noJourneyGrant()
	f.requireJourneyRuns(journeyError, journeyError, journeyError)
	f.replaceJourneyPR()
	f.approveJourneyHead(2)
	f.pass()
	f.noJourneyGrant()
	f.requireAttempts(3)
	f.repo.prs[1].HeadOID = "next"
	f.approveJourneyHead(3)
	f.pass()
	if g := f.journeyGrant(4); g.StartHead != "next" {
		t.Fatalf("new run tested %q, want next", g.StartHead)
	}
}

// Reject taking the head out of merge readiness during a journey, counting
// a journey error as an author failure, or clearing earlier author failures
// after a valid journey report records a failed outcome.
func TestJourneyRunLeavesDeliveryReady(t *testing.T) {
	f := setupJourney(t, plannedJourney, true, journeyConfig)
	f.approveJourneyHead(1)
	f.pass()
	g := f.journeyGrant(1)
	checkReady := func(a controlplane.AttemptRecord) {
		t.Helper()
		cfg, _, _ := f.store.Target()
		facts, err := f.observe(t.Context(), f.key, f.storedItem(), cfg, true)
		if err != nil {
			t.Fatal(err)
		}
		facts.ChecksPassed, facts.NitsSettled = true, true
		if pr, head := readyHead(facts); pr != 42 || head != a.StartHead {
			t.Fatalf("ready head during %s journey = #%d %q, want #42 %q", a.State, pr, head, a.StartHead)
		}
	}
	checkReady(f.requireState(g, measures.StateOpen))
	const surprise = `{"call":"1","observed":"A warning.","expected":"No warning.","severity":"nonblocking","explains":[],"repeated":"no","reproduced":null}`
	f.endJourney(g, journeyReportBody(journeyPass, surprise, `"Read status at call 1."`))
	checkReady(f.requireState(g, measures.StateEnded))
	f.pass()
	f.requireJourneyRuns(journeyFailed)
	a := f.requireState(g, measures.StateSettled)
	checkReady(a)
	failedAuthor := controlplane.AttemptRecord{
		Grant: controlplane.Grant{Role: implementer}, State: measures.StateSettled,
		Settlement: measures.SettlementApplied, Outcome: measures.OutcomeFailed,
	}
	if got := nextRole(ToFix, Facts{Attempts: []controlplane.AttemptRecord{failedAuthor, a, failedAuthor}}); got != debugger {
		t.Fatalf("journey report cleared the author failure streak, next role = %s", got)
	}
	a.Outcome = measures.OutcomeFailed
	if got := nextRole(ToFix, Facts{Attempts: []controlplane.AttemptRecord{failedAuthor, a}}); got != implementer {
		t.Fatalf("journey error counted as an author failure, next role = %s", got)
	}
}
