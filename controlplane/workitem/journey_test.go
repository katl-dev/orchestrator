package workitem

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	journeyjudge "github.com/katl-dev/orchestrator/controlplane/judge"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/queue"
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
	f.filer = &journeyBatchRecorder{state: filing.Filed}
	if marked {
		f.repo.prs[0].Labels = []string{"workflow"}
	}
	if spec != "" {
		f.selectJourneySpec(spec, 1)
	}
	return f
}

func (f *reviewFixture) restartJourneyController() {
	filer := f.filer
	restartPlanController(f.fixture)
	f.filer = filer
}

func (f *reviewFixture) selectJourneySpec(spec string, gen int64) {
	f.t.Helper()
	var parsed roles.JourneySpec
	if err := json.Unmarshal([]byte(spec), &parsed); err != nil {
		f.t.Fatal(err)
	}
	item, row, err := loadJourneyItem(f.t.Context(), f.store, f.key)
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
		Generation: gen,
		PR:         pr.Number,
		Head:       pr.HeadOID,
		Verdict:    review.Approve,
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *reviewFixture) syncJourney(reports ...controlplane.AttemptReport) []controlplane.LeaseGrant {
	f.t.Helper()
	return f.syncReport(controlplane.SyncReport{
		Labels:                     []string{"fixture", "images"},
		SupportsScreenedWorldCalls: true,
		FreeSlots:                  map[string]int{"agent": 1, "vm": 2},
		Attempts:                   reports,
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

func (f *reviewFixture) mergeJourneyPR() github.PR {
	pr := &f.repo.prs[len(f.repo.prs)-1]
	pr.State, pr.Merged, pr.HeadRef = "MERGED", true, Branch(issueNumber)
	return *pr
}

func (f *reviewFixture) requireMergedJourneyPass(pr github.PR, want bool) {
	f.t.Helper()
	got, err := MergedJourneyPassed(f.t.Context(), f.store, pr)
	if got != want || err != nil {
		f.t.Fatalf("merged PR #%d at %q passed = %v, %v, want %v", pr.Number, pr.HeadOID, got, err, want)
	}
}

func (f *reviewFixture) requireNoFurtherJourneyReads() {
	f.t.Helper()
	prReads, freshReads := f.repo.prReads, f.repo.freshReads
	for range 2 {
		f.pass()
		f.noJourneyGrant()
	}
	if f.repo.prReads != prReads || f.repo.freshReads != freshReads {
		f.t.Fatalf("closed item made %d PR reads and %d fresh issue reads", f.repo.prReads-prReads, f.repo.freshReads-freshReads)
	}
}

// Reject limiting dispatch to live phases, delaying closure, or starting a
// second run when dispatch or settlement is replayed after a restart.
func TestJourneyCatchUpAfterMerge(t *testing.T) {
	for _, state := range []string{"OPEN", "CLOSED"} {
		t.Run(state, func(t *testing.T) {
			f := setupJourney(t, plannedJourney, true, journeyConfig)
			f.repo.state = state
			pr := f.mergeJourneyPR()
			f.pass()
			if state == "OPEN" {
				f.noJourneyGrant()
				f.requireAttempts(0)
				if f.repo.closes != 1 || f.repo.state != "CLOSED" {
					t.Fatalf("issue = %s after %d closes, want closed before dispatch", f.repo.state, f.repo.closes)
				}
				f.pass()
			} else if f.repo.closes != 0 {
				t.Fatalf("already closed issue was closed again %d times", f.repo.closes)
			}
			intent := f.requireJourneyRuns(journeyPending)[0]
			f.requireMergedJourneyPass(pr, false)
			f.restartJourneyController()
			f.pass()
			g := f.journeyGrant(intent.Generation)
			a := f.requireState(g, measures.StateOpen)
			if a.BriefPR != 42 || g.StartHead != pr.HeadOID || a.BriefPRHead != pr.HeadOID ||
				g.JourneySetup == nil || *g.JourneySetup != (target.UpSetup{Nodes: 1, Config: "One node"}) ||
				!strings.Contains(g.Brief, "Use the parser") || !strings.Contains(g.Brief, "Parse input") {
				t.Fatalf("catch-up journey = %+v, attempt = %+v", g, a.Grant)
			}
			f.restartJourneyController()
			f.pass()
			f.noJourneyGrant()
			body := journeyReportBody(journeyPass, "", "null")
			f.endJourney(g, body)
			f.pass()
			f.requireJourneyRuns(journeyPassed)
			f.restartJourneyController()
			if grants := f.syncJourney(controlplane.AttemptReport{
				ID:         g.ID,
				Generation: g.Generation,
				Result:     harnessResult(t, body),
			}); len(grants) != 0 {
				t.Fatalf("repeated report got grants: %+v", grants)
			}
			f.requireNoFurtherJourneyReads()
			f.requireMergedJourneyPass(pr, true)
			f.requireAttempts(1)
		})
	}
}

// Reject losing observation when a Planner supplies the spec after closure.
func TestJourneyCatchUpAfterLateMarkAndSpec(t *testing.T) {
	f := setupJourney(t, "", false, journeyConfig)
	f.repo.state = "CLOSED"
	pr := f.mergeJourneyPR()
	f.pass()
	f.noJourneyGrant()
	f.repo.prs[0].Labels = []string{"workflow"}
	f.pass()
	plannerGrant := f.grant(planner, 1)
	if plannerGrant.StartHead != pr.HeadOID {
		t.Fatalf("late Planner request head = %q, want %q", plannerGrant.StartHead, pr.HeadOID)
	}
	reportJourney(f.fixture, plannerGrant)
	f.pass()
	f.requireJourney(1, deliveredJourney)
	f.pass()
	g := f.journeyGrant(2)
	if g.StartHead != pr.HeadOID || g.JourneySetup == nil || *g.JourneySetup != (target.UpSetup{Nodes: 2, Config: "Two nodes"}) ||
		!strings.Contains(g.Brief, "Both nodes recover") {
		t.Fatalf("catch-up with late spec = %+v", g)
	}
}

// Reject losing an in-flight result or counting a pass on the wrong head.
func TestJourneyCatchUpUsesFinalHead(t *testing.T) {
	for _, timing := range []string{"in progress", "passed on final head", "passed on earlier head"} {
		t.Run(timing, func(t *testing.T) {
			f := setupJourney(t, plannedJourney, true, journeyConfig)
			g := f.startJourney()
			pass := journeyReportBody(journeyPass, "", "null")
			if timing != "in progress" {
				f.endJourney(g, pass)
				f.pass()
				f.requireJourneyRuns(journeyPassed)
			}
			if timing == "passed on earlier head" {
				f.repo.prs[0].HeadOID = "final"
			}
			if timing == "passed on final head" {
				f.selectJourneySpec(deliveredJourney, 2)
			}
			f.repo.state = "CLOSED"
			pr := f.mergeJourneyPR()
			f.pass()
			switch timing {
			case "in progress":
				f.noJourneyGrant()
				f.endJourney(g, pass)
				f.pass()
			case "passed on earlier head":
				f.requireMergedJourneyPass(pr, false)
				retry := f.journeyGrant(2)
				if retry.StartHead != "final" {
					t.Fatalf("catch-up head = %q, want final", retry.StartHead)
				}
				f.requireAttempts(2)
				return
			}
			f.requireMergedJourneyPass(pr, true)
			f.requireNoFurtherJourneyReads()
			f.requireJourneyRuns(journeyPassed)
			f.requireAttempts(1)
		})
	}
}

// Reject keeping a closed item live for a failed run on a head that never merged.
func TestJourneyCatchUpIgnoresOldHeadAwaitingJudge(t *testing.T) {
	f := setupJourney(t, plannedJourney, true, journeyConfig)
	first := f.startJourney()
	f.endFailedJourney(first)
	f.repo.prs[0].HeadOID = "final"
	f.repo.state = "CLOSED"
	pr := f.mergeJourneyPR()
	f.pass()
	f.endJourney(f.journeyGrant(2), journeyReportBody(journeyPass, "", "null"))
	f.pass()
	runs := f.requireJourneyRuns(journeyFailed, journeyPassed)
	if !runs[0].needsJudge() {
		t.Fatal("the previous head's failure was settled by a judge")
	}
	f.requireMergedJourneyPass(pr, true)
	f.requireNoFurtherJourneyReads()
}

// Reject dispatch without a merged, marked PR and setup command, or while held.
func TestJourneyCatchUpEligibility(t *testing.T) {
	for _, tc := range []struct {
		name, config         string
		marked, merged, held bool
	}{
		{"unmarked", journeyConfig, false, true, false},
		{"unmerged", journeyConfig, true, false, false},
		{"no setup", "", true, true, false},
		{"held", journeyConfig, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupJourney(t, plannedJourney, tc.marked, tc.config)
			f.repo.state = "CLOSED"
			if tc.merged {
				f.mergeJourneyPR()
			} else {
				f.repo.prs[0].State = "CLOSED"
			}
			if tc.held {
				f.repo.liveLabels = map[string]github.Attribution{"kindling/action-needed": {}}
			}
			f.pass()
			f.noJourneyGrant()
			f.requireJourneyRuns()
			if tc.held {
				f.repo.liveLabels = nil
				f.pass()
				f.journeyGrant(1)
			} else {
				f.requireNoFurtherJourneyReads()
				f.requireAttempts(0)
			}
		})
	}
}

// Reject keeping terminal runs live or giving up while a fault issue is due.
func TestJourneyCatchUpObservation(t *testing.T) {
	for _, state := range []string{"blocking real", "flake", "errors", "refused fault filing", "pending fault filing"} {
		t.Run(state, func(t *testing.T) {
			f := setupJourney(t, plannedJourney, true, journeyConfig)
			f.repo.state = "CLOSED"
			pr := f.mergeJourneyPR()
			f.pass()
			g := f.journeyGrant(1)
			recorder := &journeyBatchRecorder{state: filing.Filed}
			f.filer = recorder
			switch state {
			case "errors":
				invalid := journeyReportBody(strings.Replace(journeyPass, `"1"`, `"2"`, 1), "", "null")
				for gen := int64(1); gen <= 3; gen++ {
					f.endJourney(g, invalid)
					f.pass()
					f.pass()
					if gen < 3 {
						g = f.journeyGrant(gen + 1)
					}
				}
				f.requireJourneyRuns(journeyError, journeyError, journeyError)
			case "blocking real":
				f.judgeJourney(g, journeyFail, journeyBlocking+","+journeyNonblocking, blockingJourneyVerdict)
				f.selectJourneySpec(deliveredJourney, 3)
			case "flake":
				verdict := `{"judgements":[{"surprise":"1","answer":"flake","reason":"The failure did not reproduce.","calls":["1"]}],"cause":null}`
				f.judgeJourney(g, journeyFail, journeyBlocking, verdict)
			default:
				recorder.state = filing.Refused
				if state == "pending fault filing" {
					recorder.state, recorder.after = filing.Filing, time.Second
				}
				f.judgeJourney(g, journeyFail, journeyBlocking+","+journeyNonblocking, faultJourneyVerdict)
			}
			f.pass()
			f.requireMergedJourneyPass(pr, false)
			if state == "pending fault filing" {
				prReads, freshReads := f.repo.prReads, f.repo.freshReads
				f.pass()
				f.noJourneyGrant()
				if f.repo.prReads <= prReads || f.repo.freshReads <= freshReads {
					t.Fatal("stopped reading GitHub while the environment fault filing was pending")
				}
				recorder.state, recorder.after = filing.Filed, 0
				f.pass()
				f.journeyGrant(3)
				return
			}
			if state == "refused fault filing" && f.requireJourneyRuns(journeyFailed)[0].Filing != string(filing.Refused) {
				t.Fatal("fault filing refusal was not recorded")
			}
			f.requireNoFurtherJourneyReads()
		})
	}
}

// Reject abandoning closed records that predate the merged head checkpoint.
func TestJourneyCatchUpRecoversUnrecordedMergedHead(t *testing.T) {
	for _, passed := range []bool{true, false} {
		t.Run(fmt.Sprintf("passed %t", passed), func(t *testing.T) {
			f := setupJourney(t, plannedJourney, true, journeyConfig)
			f.repo.state = "CLOSED"
			pr := f.mergeJourneyPR()
			f.pass()
			if passed {
				g := f.journeyGrant(1)
				f.endJourney(g, journeyReportBody(journeyPass, "", "null"))
				f.pass()
			}
			item, row, err := loadJourneyItem(t.Context(), f.store, f.key)
			if err != nil {
				t.Fatal(err)
			}
			item.ClosedMergedHead = ""
			if err := f.saveItemProgress(t.Context(), f.key, &row, item); err != nil {
				t.Fatal(err)
			}
			prReads, freshReads := f.repo.prReads, f.repo.freshReads
			f.restartJourneyController()
			f.pass()
			if f.storedItem().ClosedMergedHead != pr.HeadOID ||
				f.repo.prReads != prReads+1 || f.repo.freshReads != freshReads+1 {
				t.Fatal("a live pass did not restore the merged head")
			}
			if passed {
				f.requireNoFurtherJourneyReads()
			} else {
				f.journeyGrant(1)
			}
		})
	}
}

// Reject attributing a pass to another PR or using only the latest merge on an issue.
func TestMergedJourneyPassedUsesSuppliedPullRequest(t *testing.T) {
	f := setupJourney(t, plannedJourney, true, journeyConfig)
	f.repo.state = "CLOSED"
	first := f.mergeJourneyPR()
	f.pass()
	f.endJourney(f.journeyGrant(1), journeyReportBody(journeyPass, "", "null"))
	f.pass()

	unmerged := first
	unmerged.State, unmerged.Merged = "CLOSED", false
	f.requireMergedJourneyPass(unmerged, false)
	unknown := first
	unknown.HeadRef = Branch(issueNumber + 1)
	f.requireMergedJourneyPass(unknown, false)
	fork := first
	fork.IsCrossRepository = true
	f.requireMergedJourneyPass(fork, false)

	second := first
	second.Number++
	f.repo.prs = append(f.repo.prs, second)
	f.requireMergedJourneyPass(second, false)
	// A reopened issue can merge another PR on the same branch.
	f.repo.state, f.repo.prs[1].State, f.repo.prs[1].Merged = "OPEN", "OPEN", false
	f.pass()
	second = f.mergeJourneyPR()
	f.pass()
	f.pass()
	if item := f.storedItem(); item.ClosedMergedPR == nil || *item.ClosedMergedPR != second.Number {
		t.Fatalf("latest closed merge was not PR #%d", second.Number)
	}
	f.requireMergedJourneyPass(first, true)
	f.requireMergedJourneyPass(second, false)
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
		Labels:                     []string{"fixture", "images"},
		SupportsScreenedWorldCalls: true,
		SupportsGateBase:           true,
		FreeSlots:                  map[string]int{"agent": 1, "vm": 2, "build": 1},
	}).Granted
	if len(grants) != 1 || grants[0].Kind() != controlplane.KindGate {
		t.Fatalf("grants = %+v, want the required runner gate", grants)
	}
	gate := grants[0]
	f.pass()
	f.noJourneyGrant()
	result := controlplane.AttemptResult{
		Outcome: measures.OutcomeDone,
		Gate: &controlplane.GateResult{
			Status:      "pass",
			Environment: "shell",
			Report:      []byte(`{"status":"pass","summary":"gate passed","failures":[]}`),
		},
	}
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
	f.recordJourneyCall(g, apitransport.WorldCall{Number: 1, Kind: "user"})
	if grants := f.syncJourney(controlplane.AttemptReport{
		ID:         g.ID,
		Generation: g.Generation,
		Result:     harnessResult(f.t, body),
	}); len(grants) != 0 {
		f.t.Fatalf("unexpected grants while ending journey: %+v", grants)
	}
}

func (f *reviewFixture) recordJourneyCall(g controlplane.LeaseGrant, call apitransport.WorldCall) {
	f.t.Helper()
	data, err := json.Marshal(call)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.leases.RecordWorldCall(f.t.Context(), "worker", g.ID, g.Generation, int64(call.Number), int64(len(data)), 0, data); err != nil {
		f.t.Fatal(err)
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

const (
	journeyBlocking    = `{"call":"1","observed":"The parser stopped.","expected":"The parser runs.","severity":"blocking","explains":["1"],"repeated":"yes","reproduced":"yes"}`
	journeyNonblocking = `{"call":"1","observed":"There was a warning.","expected":"No warning.","severity":"nonblocking","explains":[],"repeated":"yes","reproduced":"yes"}`
	journeyFailedState = `"Read the parser status at call 1."`
)

var journeyFail = strings.Replace(journeyPass, `"pass"`, `"fail"`, 1)

// Reject trusting unstored calls, accepting changed, missing or reordered
// outcomes, using the current spec during settlement, or losing results when
// the attempt expires or the PR merges.
func TestJourneyRunResults(t *testing.T) {
	const otherPass = `{"expected":"The status is shown","status":"pass","calls":["1"],"observed":"The status appeared."}`
	twoOutcomes := strings.Replace(plannedJourney, `"Input is accepted"`, `"Input is accepted","The status is shown"`, 1)
	for _, tc := range []struct {
		name, spec, result string
		state              journeyState
		replaceSpec, merge bool
	}{
		{name: "pass", result: journeyReportBody(journeyPass, "", "null"), state: journeyPassed},
		{name: "fail", result: journeyReportBody(journeyFail, journeyBlocking, journeyFailedState), state: journeyFailed},
		{name: "unreached", result: journeyReportBody(strings.Replace(journeyPass, `"pass"`, `"unreached"`, 1), journeyBlocking, journeyFailedState), state: journeyFailed},
		{name: "surprise", result: journeyReportBody(journeyPass, journeyNonblocking, journeyFailedState), state: journeyFailed},
		{name: "unstored call", result: journeyReportBody(strings.Replace(journeyPass, `"1"`, `"2"`, 1), "", "null"), state: journeyError},
		{name: "omitted outcome", spec: twoOutcomes, result: journeyReportBody(journeyPass, "", "null"), state: journeyError},
		{name: "reordered outcomes", spec: twoOutcomes, result: journeyReportBody(otherPass+","+journeyPass, "", "null"), state: journeyError},
		{name: "expired", state: journeyError},
		{name: "replaced spec", result: journeyReportBody(journeyPass, "", "null"), state: journeyPassed, replaceSpec: true},
		{name: "failed under replaced spec", result: journeyReportBody(journeyFail, journeyBlocking, journeyFailedState), state: journeyFailed, replaceSpec: true},
		{name: "changed outcome under replaced spec", result: journeyReportBody(otherPass, "", "null"), state: journeyError, replaceSpec: true},
		{name: "merged PR", result: journeyReportBody(journeyPass, "", "null"), state: journeyPassed, merge: true},
		{name: "failed after merge", result: journeyReportBody(journeyFail, journeyBlocking, journeyFailedState), state: journeyFailed, merge: true},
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
			if tc.state == journeyFailed {
				f.pass()
				judge := f.grant(journeyjudge.Role, 2)
				for _, want := range []string{
					"Use the parser",
					"## Surprise 1",
					"## Outcomes",
					"## failed_state",
					"Read the parser status at call 1.",
					"/out/journey-record.json",
					"no standard input or output",
					"The world was not kept",
					"hold has expired",
					"Make no world calls",
				} {
					if !strings.Contains(judge.Brief, want) {
						t.Errorf("judge brief is missing %q", want)
					}
				}
				if strings.Contains(judge.Brief, "Recover a parser") || judge.TrimFileTails || judge.StartHead != run.Head ||
					!maps.Equal(judge.Slots, map[string]int{"agent": 1}) {
					t.Errorf("wrong judge grant: %+v", judge)
				}
				if a := f.requireState(judge, measures.StateOpen); a.BriefPR != run.PR || a.BriefPRHead != run.Head {
					t.Errorf("judge lacked journey identity: %+v", a)
				}
				f.pass()
				f.noJourneyGrant()
				f.requireAttempts(2)
				if tc.merge {
					f.endReview(judge, `{"judgements":[{"surprise":"1","answer":"real","reason":"The parser stopped.","calls":[]}],"cause":null}`)
					f.pass()
					f.requireState(judge, measures.StateSettled)
					if run := f.requireJourneyRuns(journeyFailed)[0]; len(run.Judgements) != 1 || run.Judgements[0].Answer != "real" {
						t.Fatalf("merged journey verdict = %+v", run.Judgements)
					}
				}
			} else if !tc.replaceSpec && tc.state != journeyError {
				f.pass()
				f.noJourneyGrant()
			}
		})
	}
}

// Reject reading only holds for a closed issue, which would let a merged
// change request a journey spec or judge while its Decision is unanswered.
func TestClosedIssueJourneyDispatchWaitsForDecision(t *testing.T) {
	waitForDecision := func(f *fixture) (answer func()) {
		f.t.Helper()
		key := controlplane.Key{Kind: controlplane.Decision, ID: "7/journey-direction/fixture"}
		data := json.RawMessage(fmt.Sprintf(`{"question":{"Target":%d}}`, issueNumber))
		if _, err := f.store.Write(f.t.Context(), key, controlplane.Change{
			Phase: "waiting",
			Cause: "waiting for a decision",
			Data:  data,
		}); err != nil {
			f.t.Fatal(err)
		}
		return func() {
			f.t.Helper()
			if _, err := f.store.Write(f.t.Context(), key, controlplane.Change{
				ExpectedRevision: 1,
				Phase:            "answered",
				Cause:            "decision answered",
				Data:             data,
			}); err != nil {
				f.t.Fatal(err)
			}
		}
	}

	t.Run("spec request", func(t *testing.T) {
		f := setup(t, journeyLabels)
		f.markedHead(true)
		answer := waitForDecision(f)
		f.pass()
		f.pass()
		_, item := f.phase(Done)
		if item.JourneyRequest != nil {
			t.Fatalf("requested a spec while the Decision was unanswered: %+v", item.JourneyRequest)
		}
		f.noGrant()

		answer()
		f.pass()
		_, item = f.phase(Done)
		if item.JourneyRequest == nil || item.JourneyRequest.Head != deliveryHead {
			t.Fatalf("spec request after answer = %+v", item.JourneyRequest)
		}
		f.grant(planner, 1)
	})

	t.Run("judge", func(t *testing.T) {
		f := setupJourney(t, plannedJourney, true, journeyConfig)
		f.approveJourneyHead(1)
		f.pass()
		grant := f.journeyGrant(1)
		f.repo.prs[0].State, f.repo.state = "MERGED", "CLOSED"
		f.pass()
		answer := waitForDecision(f.fixture)
		f.endJourney(grant, journeyReportBody(journeyFail, journeyBlocking, journeyFailedState))
		f.pass()
		f.pass()
		f.phase(Done)
		f.requireState(grant, measures.StateSettled)
		if run := f.requireJourneyRuns(journeyFailed)[0]; run.JudgeGeneration != 0 {
			t.Fatalf("judge generation while the Decision was unanswered = %d", run.JudgeGeneration)
		}
		f.noJourneyGrant()

		answer()
		f.pass()
		f.grant(journeyjudge.Role, 2)
	})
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
				f.restartJourneyController()
				f.pass()
				if after := f.requireJourneyRuns(journeyPending)[0]; after.Generation != before.Generation {
					t.Fatalf("restart changed generation from %d to %d", before.Generation, after.Generation)
				}
			}
			g := f.journeyGrant(1)
			if point == "grant" {
				f.restartJourneyController()
				f.pass()
				f.noJourneyGrant()
			}
			if point == "record" {
				invalid := strings.Replace(journeyPass, `"1"`, `"2"`, 1)
				f.endJourney(g, journeyReportBody(invalid, "", "null"))
				item, row, err := loadJourneyItem(t.Context(), f.store, f.key)
				if err != nil {
					t.Fatal(err)
				}
				if err := f.recordJourneyRuns(t.Context(), f.key, &row, &item, f.requireAttempts(1)); err != nil {
					t.Fatal(err)
				}
				f.requireJourneyRuns(journeyError)
				f.restartJourneyController()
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

func (f *reviewFixture) startJourney() controlplane.LeaseGrant {
	f.t.Helper()
	f.approveJourneyHead(1)
	f.pass()
	return f.journeyGrant(1)
}

func (f *reviewFixture) endFailedJourney(g controlplane.LeaseGrant) {
	f.t.Helper()
	f.endJourney(g, journeyReportBody(journeyFail, journeyBlocking+","+journeyNonblocking, journeyFailedState))
	f.pass()
	f.requireJourneyRuns(journeyFailed)
}

const mixedJourneyVerdict = `{"judgements":[
	{"surprise":"1","answer":"flake","reason":"The race was transient.","calls":["1"]},
	{"surprise":"2","answer":"environment","reason":"The host logged a warning.","calls":[]}
],"cause":{"title":"Host warning","body":"The warning came from the host."}}`

const blockingJourneyVerdict = `{"judgements":[
	{"surprise":"1","answer":"real","reason":"The failing input reproduced the parser regression.","calls":["1"]},
	{"surprise":"2","answer":"real","reason":"The unrelated warning is harmless.","calls":[]}
],"cause":null}`

func requireJourneyFixBrief(t *testing.T, brief, head string) {
	t.Helper()
	for _, want := range []string{
		"## Failed journey on " + head,
		"### Surprise 1",
		"The parser stopped.",
		"The failing input reproduced the parser regression.",
		"## Outcomes",
		"Input is accepted",
		"## failed_state",
		"Read the parser status at call 1.",
		"/out/" + journeyRecordFile,
	} {
		if !strings.Contains(brief, want) {
			t.Errorf("fix brief lacks %q: %s", want, brief)
		}
	}
	if strings.Contains(brief, "The unrelated warning is harmless.") {
		t.Error("fix brief includes a nonblocking judgement")
	}
}

func requireJourneyFixFile(t *testing.T, fix controlplane.LeaseGrant) {
	t.Helper()
	var calls []apitransport.WorldCall
	if err := json.Unmarshal(fix.Files[journeyRecordFile], &calls); err != nil {
		t.Fatalf("invalid journey record: %v", err)
	}
	if len(calls) == 0 || calls[0].Number != 1 || calls[0].Kind != "user" ||
		!slices.Equal(fix.WholeFiles, []string{journeyRecordFile}) {
		t.Fatalf("fix lease lacks a protected record of call 1: %+v", calls)
	}
}

// Reject adding evidence only for rule 15 or rebasing away a judged head.
func TestJourneyFixKeepsEvidenceAcrossCauses(t *testing.T) {
	for _, cause := range []string{"passing checks", "failed CI", "failed_checks", "merge_conflict"} {
		t.Run(cause, func(t *testing.T) {
			f := setupJourney(t, plannedJourney, true, journeyConfig, ciConfig)
			f.repo.checkRuns = []github.MergeCheckRun{{ID: 1, Name: "CI", AppSlug: "github-actions", Conclusion: "success"}}
			if cause == "failed_checks" {
				record := MergeRecord{PR: 42, Head: f.repo.prs[0].HeadOID}
				if err := WriteMerge(t.Context(), f.store, f.key, controlplane.Resource{}, record, MergeQueued, "", "queued"); err != nil {
					t.Fatal(err)
				}
			}
			runner := f.startJourney()
			f.endFailedJourney(runner)
			if cause == "failed CI" {
				f.repo.checkRuns[0].Conclusion = "failure"
			}
			if cause == "merge_conflict" {
				f.addRemoval(MergeRemoval{
					PR:           42,
					Head:         runner.StartHead,
					RemovalEvent: queue.RemovalEvent{ID: "conflict", Reason: cause},
				})
			}
			f.pass()
			judge := f.grant(journeyjudge.Role, 2)
			f.endReview(judge, blockingJourneyVerdict)
			f.pass()
			f.pass()
			generation := int64(3)
			var evidence []string
			switch cause {
			case "failed CI":
				evidence = []string{"## Failed checks"}
			case "failed_checks":
				f.phase(Queued)
				f.noRebaseOrModelGrant()
				f.addRemoval(MergeRemoval{
					PR:           42,
					Head:         runner.StartHead,
					Checks:       []FailedCheck{{ID: 11, Name: "merge tests", Conclusion: "failure"}},
					RemovalEvent: queue.RemovalEvent{ID: "checks", Reason: cause},
				})
				f.pass() // The missing job log is recorded as unavailable.
				f.pass()
				mergeJudge := f.grant(journeyjudge.Role, 3)
				f.endReview(mergeJudge, `{"judgements":[{"surprise":"1","answer":"real","reason":"Merge tests reproduced the failure.","calls":[]}],"cause":null}`)
				f.pass()
				generation++
				evidence = []string{"## Merge queue removal", "Merge tests reproduced the failure.", "merge tests"}
			case "merge_conflict":
				f.noRebaseOrModelGrant()
				evidence = []string{"## Rebase onto " + defaultHead, "Rebase the branch onto this commit.", "No mechanical rebase ran"}
			}
			f.pass()
			f.phase(ToFix)
			grants := f.rebaseGrants()
			if len(grants) != 1 || grants[0].Role != implementer || grants[0].Generation != generation || grants[0].StartHead != runner.StartHead {
				t.Fatalf("grants = %+v, want implementer on %s at generation %d", grants, runner.StartHead, generation)
			}
			fix := grants[0]
			requireJourneyFixBrief(t, fix.Brief, runner.StartHead)
			requireJourneyFixFile(t, fix)
			for _, want := range evidence {
				if !strings.Contains(fix.Brief, want) {
					t.Errorf("fix brief lacks %q: %s", want, fix.Brief)
				}
			}
		})
	}
}

// Reject losing the journey on resume, tailing its JSON, or mutating cached logs.
func TestJourneyFixResumesWithEvidenceAndLargeCILog(t *testing.T) {
	f := setupJourney(t, plannedJourney, true, journeyConfig, ciConfig)
	author, err := f.store.GrantAttempt(t.Context(), controlplane.Grant{
		WorkItem: f.key.ID,
		Runner:   "worker",
		Role:     implementer,
		Profile:  "fixture/write/medium",
	})
	if err != nil {
		t.Fatal(err)
	}
	const session = "earlier-implementer-session"
	if _, applied, err := f.store.EndAttempt(t.Context(), author.ID, controlplane.AttemptResult{Outcome: measures.OutcomeDone, Session: session}); err != nil || !applied {
		t.Fatalf("end author: %t, %v", applied, err)
	}
	if _, err := f.store.SettleApplied(t.Context(), author.ID); err != nil {
		t.Fatal(err)
	}
	f.repo.checkRuns = []github.MergeCheckRun{{ID: 1, Name: "CI", AppSlug: "github-actions", Conclusion: "success"}}
	f.approveJourneyHead(1)
	f.pass()
	runner := f.journeyGrant(2)
	f.recordJourneyCall(runner, apitransport.WorldCall{Number: 2, Kind: "user", Arguments: []string{strings.Repeat("input", 20000)}})
	f.endFailedJourney(runner)
	f.pass()
	judge := f.grant(journeyjudge.Role, 3)
	f.endReview(judge, blockingJourneyVerdict)
	f.pass()
	f.repo.checkRuns[0].Conclusion = "failure"
	const lastLine = "CI log ends here\n"
	f.repo.jobLogs = map[int64][]byte{1: []byte(strings.Repeat("history\n", apitransport.MaxLeaseFilesSize/8) + lastLine)}
	f.pass()
	f.pass()
	fix := f.grant(implementer, 4)
	if fix.Resume != session {
		t.Fatalf("resume = %q, want %q", fix.Resume, session)
	}
	requireJourneyFixBrief(t, fix.Brief, runner.StartHead)
	requireJourneyFixBrief(t, fix.ResumeBrief, runner.StartHead)
	requireJourneyFixFile(t, fix)
	const logName = "ci-1-CI.log"
	cached := f.ciReports[f.key.ID].files
	log := fix.Files[logName]
	if _, attached := cached[journeyRecordFile]; attached || len(cached) != 1 || len(cached[logName]) <= len(log) ||
		!bytes.HasSuffix(log, []byte(lastLine)) || !fix.TrimFileTails || apitransport.LeaseFilesSize(fix.Files) > apitransport.MaxLeaseFilesSize {
		t.Fatalf("log was not tailed independently of the cache: cached = %d bytes, lease = %d bytes", len(cached[logName]), len(log))
	}
}

// Reject treating all real judgements or all blocking severities as defects.
func TestJourneyFixRequiresBlockingReal(t *testing.T) {
	for _, tc := range []struct {
		name, verdict string
		fix           bool
	}{
		{"nonblocking real", strings.Replace(blockingJourneyVerdict, `"answer":"real"`, `"answer":"flake"`, 1), false},
		{"blocking flake", mixedJourneyVerdict, false},
		{"blocking real", blockingJourneyVerdict, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupJourney(t, plannedJourney, true, journeyConfig)
			runner := f.startJourney()
			f.endFailedJourney(runner)
			f.pass()
			judge := f.grant(journeyjudge.Role, 2)
			f.endReview(judge, tc.verdict)
			f.pass()
			f.pass()
			cfg, _, _ := f.store.Target()
			facts, err := f.observe(t.Context(), f.key, f.storedItem(), cfg, true)
			if err != nil {
				t.Fatal(err)
			}
			facts.ChecksPassed, facts.NitsSettled = true, true
			pr, head := readyHead(facts)
			if tc.fix {
				if pr != 0 || head != "" {
					t.Fatalf("judged head still ready: #%d %s", pr, head)
				}
				f.grant(implementer, 3)
			} else {
				if pr != 42 || head != runner.StartHead {
					t.Fatalf("ready head = #%d %q, want #42 %q", pr, head, runner.StartHead)
				}
				if tc.verdict == mixedJourneyVerdict {
					f.journeyGrant(3)
				} else {
					f.noJourneyGrant()
				}
			}
		})
	}
}

// Reject skipping a newer result or letting an unrelated or unobserved run mask a defect.
func TestJourneyFixUsesLatestResultForOpenPullRequest(t *testing.T) {
	pr := PRFact{Number: 42, Head: "head"}
	failed := journeyRun{
		PR:         pr.Number,
		Head:       pr.Head,
		State:      journeyFailed,
		Judgements: []journeyJudgement{{Surprise: 1, Answer: "real", Blocking: true}},
	}
	item := itemRecord{JourneyRuns: []journeyRun{
		failed,
		{PR: pr.Number, Head: pr.Head, State: journeyPending},
		{PR: pr.Number, Head: pr.Head, State: journeyError},
		{PR: pr.Number, Head: "other-head", State: journeyPassed},
		{PR: 43, Head: pr.Head, State: journeyPassed},
	}}
	if got := item.journeyToFix(&pr); got != &item.JourneyRuns[0] {
		t.Fatalf("run to fix = %+v, want the latest result for this pull request and head", got)
	}
	for _, ended := range []PRFact{
		{Number: pr.Number, Head: pr.Head, Closed: true},
		{Number: pr.Number, Head: pr.Head, Merged: true},
	} {
		if got := item.journeyToFix(&ended); got != nil {
			t.Fatalf("ended pull request selected a journey to fix: %+v", got)
		}
	}
	for _, state := range []journeyState{journeyPassed, journeyFailed} {
		item.JourneyRuns[1] = journeyRun{PR: pr.Number, Head: pr.Head, State: state}
		if got := item.journeyToFix(&pr); got != nil {
			t.Fatalf("older defect selected despite a newer %s result: %+v", state, got)
		}
	}
}

// Reject clearing the defect by replacing its spec or carrying it to the fixed head.
func TestJourneyFixFollowsHead(t *testing.T) {
	f := setupJourney(t, plannedJourney, true, journeyConfig)
	runner := f.startJourney()
	f.endFailedJourney(runner)
	f.pass()
	judge := f.grant(journeyjudge.Role, 2)
	f.endReview(judge, blockingJourneyVerdict)
	f.pass()
	f.selectJourneySpec(strings.Replace(plannedJourney, "Input is accepted", "The parser responds", 1), 3)
	f.pass()
	f.phase(ToFix)
	fix := f.grant(implementer, 3)
	requireJourneyFixBrief(t, fix.Brief, runner.StartHead)
	push := controlplane.Push{AttemptID: fix.ID, Number: 1, Kind: controlplane.PushPassing, Commit: deliveryHead, Replaces: fix.StartHead, Environment: "shell"}
	if _, move, err := f.store.RecordPush(t.Context(), push); err != nil || !move {
		t.Fatalf("record fix push: %t, %v", move, err)
	}
	if err := f.store.RecordPushOutcome(t.Context(), fix.ID, push.Number, controlplane.PushMoved); err != nil {
		t.Fatal(err)
	}
	f.repo.branch, f.repo.prs[0].HeadOID = push.Commit, push.Commit
	f.endReview(fix, implementerResult(deliverySummary, deliveryRisk))
	f.pass()
	f.approveJourneyHead(4)
	f.pass()
	f.phase(MakeNits)
	next := f.journeyGrant(4)
	if next.StartHead != push.Commit || len(next.Files) != 0 {
		t.Fatalf("journey did not start cleanly on the delivered head: %+v", next)
	}
}

// Reject preserving report order when an earlier surprise does not block.
func TestJourneyFixPrioritizesBlockingCalls(t *testing.T) {
	f := setupJourney(t, plannedJourney, true, journeyConfig)
	runner := f.startJourney()
	f.recordJourneyCall(runner, apitransport.WorldCall{Number: 2, Kind: "user"})
	other := strings.Replace(journeyNonblocking, `"call":"1"`, `"call":"2"`, 1)
	f.endJourney(runner, journeyReportBody(journeyFail, other+","+journeyBlocking, journeyFailedState))
	f.pass()
	f.pass()
	judge := f.grant(journeyjudge.Role, 2)
	f.endReview(judge, `{"judgements":[
		{"surprise":"1","answer":"real","reason":"The warning is unrelated.","calls":["2"]},
		{"surprise":"2","answer":"real","reason":"The parser failed again.","calls":["1"]}
	],"cause":null}`)
	f.pass()
	f.pass()
	fix := f.grant(implementer, 3)
	requireJourneyFixFile(t, fix)
	if !strings.Contains(fix.Brief, "### Surprise 2") || strings.Contains(fix.Brief, "### Surprise 1") {
		t.Fatalf("fix brief did not preserve the blocking surprise number: %s", fix.Brief)
	}
}

// Reject using the facts from before the expired judge's verdict was recorded.
func TestJourneyFixPrecedesRebaseWhenJudgeExpires(t *testing.T) {
	f := setupJourney(t, plannedJourney, true, journeyConfig)
	runner := f.startJourney()
	f.endFailedJourney(runner)
	f.pass()
	judge := f.grant(journeyjudge.Role, 2)
	f.addRemoval(MergeRemoval{
		PR:           42,
		Head:         runner.StartHead,
		RemovalEvent: queue.RemovalEvent{ID: "conflict", Reason: "merge_conflict"},
	})
	if _, err := f.store.ExpireAttempt(t.Context(), judge.ID); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.noRebaseOrModelGrant()
	f.pass()
	fix := f.grant(implementer, 3)
	if !strings.Contains(fix.Brief, journeyjudge.InvalidVerdict) || !strings.Contains(fix.Brief, "## Rebase onto "+defaultHead) {
		t.Fatalf("expired judge's fix brief = %q", fix.Brief)
	}
	requireJourneyFixFile(t, fix)
}

// Reject letting CI or a queue rebase take the next attempt on the failed head.
func TestJourneyJudgePrecedesHeadReplacement(t *testing.T) {
	for _, reason := range []string{"CI failure", "merge_conflict"} {
		t.Run(reason, func(t *testing.T) {
			f := setupJourney(t, plannedJourney, true, journeyConfig, ciConfig)
			f.repo.checkRuns = []github.MergeCheckRun{{ID: 1, Name: "CI", AppSlug: "github-actions", Conclusion: "success"}}
			runner := f.startJourney()
			if reason == "CI failure" {
				f.repo.checkRuns[0].Conclusion = "failure"
			} else {
				f.addRemoval(MergeRemoval{
					PR:           42,
					Head:         runner.StartHead,
					RemovalEvent: queue.RemovalEvent{ID: "conflict", Reason: reason},
				})
			}
			f.pass()
			f.endFailedJourney(runner)
			f.pass()
			grants := f.rebaseGrants()
			if len(grants) != 1 || grants[0].Role != journeyjudge.Role || grants[0].StartHead != runner.StartHead {
				t.Fatalf("expected judge before head replacement, got %+v", grants)
			}
			judge := grants[0]
			f.pass()
			f.noRebaseOrModelGrant()
			f.endReview(judge, mixedJourneyVerdict)
			f.pass()
			if run := f.requireJourneyRuns(journeyFailed)[0]; len(run.Judgements) != 2 {
				t.Fatalf("judge did not record verdict: %+v", run)
			}
			f.pass()
			if reason == "CI failure" {
				f.grant(implementer, 3)
			} else if grants := f.rebaseGrants(); len(grants) != 1 || grants[0].Role != controlplane.RebaseRole || grants[0].Generation != 3 {
				t.Fatalf("expected rebase after judging, got %+v", grants)
			}
		})
	}
}

// Reject consuming a merge judge's intent when the journey judge uses its generation.
func TestJourneyJudgeSharesRemovalGeneration(t *testing.T) {
	f := setupJourney(t, plannedJourney, true, journeyConfig)
	runner := f.startJourney()
	f.addRemoval(MergeRemoval{
		PR:           42,
		Head:         runner.StartHead,
		RemovalEvent: queue.RemovalEvent{ID: "checks", Reason: "failed_checks"},
	})
	f.pass()
	intent := f.recordedRemoval(0).JudgeGeneration
	if intent == 0 {
		t.Fatal("removal did not save a judge intent during the journey")
	}
	f.endFailedJourney(runner)
	f.pass()
	judge := f.grant(journeyjudge.Role, intent)
	f.endReview(judge, mixedJourneyVerdict)
	f.pass()
	f.pass()
	if removal := f.recordedRemoval(0); removal.Verdict != "" || removal.Settled != "" {
		t.Fatalf("journey verdict applied to the removal: %+v", removal)
	}
	mergeJudge := f.grant(journeyjudge.Role, intent+1)
	if a := f.requireState(mergeJudge, measures.StateOpen); a.BriefPR != 0 {
		t.Fatalf("removal judge recorded as a journey judge: %+v", a)
	}
	f.pass()
	f.phase(AtWork)
}

// Reject dispatch with withdrawn admission and stale demand that survives refusal.
func TestJourneyJudgeChecksAdmission(t *testing.T) {
	for _, queued := range []bool{false, true} {
		for _, reason := range []string{"foreign PR", "unadmitted head", "issue withdrawn", "closed issue", "closed PR", "replaced head"} {
			t.Run(fmt.Sprintf("%s queued=%t", reason, queued), func(t *testing.T) {
				f := setupJourney(t, plannedJourney, true, journeyConfig)
				f.endFailedJourney(f.startJourney())
				if queued {
					f.pass()
					if run := f.requireJourneyRuns(journeyFailed)[0]; run.JudgeGeneration == 0 {
						t.Fatal("judge demand was not queued")
					}
				}
				switch reason {
				case "foreign PR":
					f.repo.prs[0].Author.ID = botAccount + 1
				case "unadmitted head":
					f.material = reviewAdmission{materialSource: f.material, revoked: "head"}
				case "issue withdrawn":
					f.material = journeyAdmission{materialSource: f.material}
				case "closed issue":
					f.repo.state = "CLOSED"
				case "closed PR":
					f.repo.prs[0].State = "CLOSED"
				case "replaced head":
					f.repo.prs[0].HeadOID = "external-head"
				}
				f.pass()
				if reason == "closed PR" {
					f.grant(implementer, 2)
				} else {
					f.noJourneyGrant()
					f.requireAttempts(1)
				}
			})
		}
	}
}

// Reject slicing encoded JSON or spending the budget before preserving every citation.
func TestJourneyJudgeKeepsCitedCalls(t *testing.T) {
	const otherPass = `{"expected":"The status is shown","status":"pass","calls":["1"],"observed":"The status appeared."}`
	spec := strings.Replace(plannedJourney, `"Input is accepted"`, `"The status is shown","Input is accepted"`, 1)
	f := setupJourney(t, spec, true, journeyConfig)
	runner := f.startJourney()
	large := strings.Repeat("<\\", apitransport.MaxLeaseFilesSize/2)
	f.recordJourneyCall(runner, apitransport.WorldCall{Number: 2, Kind: "user", Arguments: []string{large}})
	f.recordJourneyCall(runner, apitransport.WorldCall{Number: 3, Kind: "user", Arguments: []string{large}})
	var cited []string
	for number := 4; number <= 23; number++ {
		cited = append(cited, strconv.Quote(strconv.Itoa(number)))
		f.recordJourneyCall(runner, apitransport.WorldCall{Number: uint64(number), Kind: "user", Arguments: []string{large[:20000]}})
	}
	f.recordJourneyCall(runner, apitransport.WorldCall{Number: 24, Kind: "user"})
	outcome := strings.Replace(journeyFail, `["1"]`, "["+strings.Join(cited, ",")+"]", 1)
	surprise := strings.Replace(journeyBlocking, `"call":"1"`, `"call":"3"`, 1)
	surprise = strings.Replace(surprise, `"explains":["1"]`, `"explains":["2"]`, 1)
	otherSurprise := strings.Replace(journeyNonblocking, `"call":"1"`, `"call":"24"`, 1)
	f.endJourney(runner, journeyReportBody(otherPass+","+outcome, surprise+","+otherSurprise, journeyFailedState))
	f.pass()
	f.pass()
	judge := f.grant(journeyjudge.Role, 2)
	data := judge.Files[journeyRecordFile]
	var calls []struct {
		Number  int
		Summary string `json:"truncated_details"`
	}
	if len(data) > apitransport.MaxLeaseFilesSize/2 || judge.TrimFileTails ||
		!strings.Contains(judge.Brief, "calls file was limited") {
		t.Fatal("judge calls file exceeded the limit or the brief did not report limiting")
	}
	if err := json.Unmarshal(data, &calls); err != nil {
		t.Fatalf("calls file is invalid: %v", err)
	}
	want := []int{3, 24}
	for number := 4; number <= 23; number++ {
		want = append(want, number)
	}
	want = append(want, 1)
	var got []int
	for _, call := range calls {
		if call.Number == 3 && call.Summary == "" {
			t.Error("oversized cited call was not summarized")
		}
		got = append(got, call.Number)
	}
	if len(got) < len(want) || !slices.Equal(got[:len(want)], want) || slices.Contains(got, 2) {
		t.Fatalf("call numbers = %v, want cited prefix %v and no oversized uncited call", got, want)
	}
}

// Reject accepting partial verdicts or spent, or losing runner severity while applying a verdict.
func TestJourneyJudgeRecordsVerdict(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		outcome    measures.Outcome
	}{
		{"valid", mixedJourneyVerdict, measures.OutcomeDone},
		{"wrong number", strings.Replace(mixedJourneyVerdict, `"surprise":"1"`, `"surprise":"3"`, 1), measures.OutcomeDone},
		{"range", strings.Replace(mixedJourneyVerdict, `"surprise":"1"`, `"surprise":"1-2"`, 1), measures.OutcomeDone},
		{"spent", strings.Replace(mixedJourneyVerdict, `"answer":"flake"`, `"answer":"spent"`, 1), measures.OutcomeDone},
		{"missing entry", `{"judgements":[{"surprise":"1","answer":"flake","reason":"The race was transient.","calls":[]}],"cause":null}`, measures.OutcomeDone},
		{"failed", mixedJourneyVerdict, measures.OutcomeFailed},
		{"expired", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupJourney(t, plannedJourney, true, journeyConfig)
			f.endFailedJourney(f.startJourney())
			f.pass()
			judge := f.grant(journeyjudge.Role, 2)
			if tc.outcome == "" {
				if _, err := f.store.ExpireAttempt(t.Context(), judge.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				result := harnessResult(t, tc.body)
				result.Outcome = tc.outcome
				f.sync(controlplane.AttemptReport{ID: judge.ID, Generation: judge.Generation, Result: result})
			}
			f.pass()
			want := []journeyJudgement{
				{Surprise: 1, Answer: "real", Reason: "The Journey judge produced no valid verdict.", Blocking: true},
				{Surprise: 2, Answer: "real", Reason: "The Journey judge produced no valid verdict."},
			}
			if tc.name == "valid" {
				want[0].Answer, want[0].Reason = "flake", "The race was transient."
				want[1].Answer, want[1].Reason = "environment", "The host logged a warning."
			}
			if run := f.requireJourneyRuns(journeyFailed)[0]; !slices.Equal(run.Judgements, want) {
				t.Fatalf("judgements = %+v, want %+v", run.Judgements, want)
			}
			if tc.outcome != "" {
				if a := f.requireState(judge, measures.StateSettled); a.Settlement != measures.SettlementApplied {
					t.Fatalf("settlement = %s, want applied", a.Settlement)
				}
			}
			f.restartJourneyController()
			f.pass()
			if tc.name == "valid" {
				f.journeyGrant(3)
			} else {
				f.grant(implementer, 3)
			}
		})
	}
}

// Reject duplicate judges across intent, grant and verdict persistence boundaries.
func TestJourneyJudgeRestarts(t *testing.T) {
	for _, point := range []string{"intent", "grant", "record"} {
		t.Run(point, func(t *testing.T) {
			f := setupJourney(t, plannedJourney, true, journeyConfig)
			f.endFailedJourney(f.startJourney())
			f.pass()
			intent := f.requireJourneyRuns(journeyFailed)[0].JudgeGeneration
			if point == "intent" {
				f.restartJourneyController()
				f.pass()
				if got := f.requireJourneyRuns(journeyFailed)[0].JudgeGeneration; got != intent {
					t.Fatalf("intent generation changed from %d to %d", intent, got)
				}
			}
			judge := f.grant(journeyjudge.Role, 2)
			if point == "grant" {
				f.restartJourneyController()
				f.pass()
				f.noJourneyGrant()
			}
			f.endReview(judge, mixedJourneyVerdict)
			if point == "record" {
				item, row, err := loadJourneyItem(t.Context(), f.store, f.key)
				if err != nil {
					t.Fatal(err)
				}
				if err := f.recordJourneyRuns(t.Context(), f.key, &row, &item, f.requireAttempts(2)); err != nil {
					t.Fatal(err)
				}
				if run := f.requireJourneyRuns(journeyFailed)[0]; len(run.Judgements) != 2 {
					t.Fatalf("verdict not persisted before restart: %+v", run)
				}
				f.requireState(judge, measures.StateEnded)
				f.restartJourneyController()
			}
			f.pass()
			f.requireState(judge, measures.StateSettled)
			if run := f.storedItem().JourneyRuns[0]; run.State != journeyFailed || len(run.Judgements) != 2 {
				t.Fatalf("restart lost judgements: %+v", run)
			}
			f.pass()
			f.journeyGrant(3)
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
	f.endJourney(g, journeyReportBody(journeyPass, journeyNonblocking, journeyFailedState))
	checkReady(f.requireState(g, measures.StateEnded))
	f.pass()
	f.requireJourneyRuns(journeyFailed)
	a := f.requireState(g, measures.StateSettled)
	checkReady(a)
	f.pass()
	judge := f.grant(journeyjudge.Role, 2)
	checkReady(f.requireState(judge, measures.StateOpen))
	failedAuthor := controlplane.AttemptRecord{
		Grant:      controlplane.Grant{Role: implementer},
		State:      measures.StateSettled,
		Settlement: measures.SettlementApplied,
		Outcome:    measures.OutcomeFailed,
	}
	if got := nextRole(ToFix, Facts{Attempts: []controlplane.AttemptRecord{failedAuthor, a, failedAuthor}}); got != debugger {
		t.Fatalf("journey report cleared the author failure streak, next role = %s", got)
	}
	a.Outcome = measures.OutcomeFailed
	if got := nextRole(ToFix, Facts{Attempts: []controlplane.AttemptRecord{failedAuthor, a}}); got != implementer {
		t.Fatalf("journey error counted as an author failure, next role = %s", got)
	}
}
