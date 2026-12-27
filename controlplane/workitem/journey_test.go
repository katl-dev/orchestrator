package workitem

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/heads"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

type journeyIntake struct {
	drafts  map[string]filing.Draft
	batches int
	pending bool
	refused bool
	watch   time.Duration
}

func (f *journeyIntake) File(_ context.Context, batch filing.Batch) (filing.Result, time.Duration, error) {
	if batch.Source != 42 || batch.Home != issueNumber {
		return filing.Result{}, 0, fmt.Errorf("unexpected journey batch %+v", batch)
	}
	f.batches++
	if f.refused {
		return filing.Result{State: filing.Refused}, 0, nil
	}
	var numbers []int
	for _, draft := range batch.Drafts {
		f.drafts[draft.Key] = draft
		numbers = append(numbers, 80+len(f.drafts))
	}
	if f.pending {
		f.pending = false
		return filing.Result{State: filing.Filing}, 0, nil
	}
	after := f.watch
	f.watch = 0
	return filing.Result{State: filing.Filed, Issues: numbers}, after, nil
}

func journeyFixture(t *testing.T, marked bool, extra ...string) *fixture {
	t.Helper()
	agents := fixtureAgents(false)
	agents.Roles[journeyRunner] = []agent.Profile{{Harness: "fixture", Model: "plan", Effort: "low"}}
	agents.Roles["journey-runner-exploratory"] = []agent.Profile{{Harness: "fixture", Model: "debug", Effort: "high"}}
	config := append([]string{journeyLabels, "\n[journeys]\nrequires = [\"images\"]\n"}, extra...)
	f := setupWithAgents(t, agents, config...)
	f.repo.prs = []github.PR{{Number: 42, HeadOID: deliveryHead, State: "OPEN", Author: github.Actor{ID: botAccount}}}
	if marked {
		f.repo.prs[0].Labels = []string{"workflow"}
	}
	var spec roles.JourneySpec
	if err := json.Unmarshal([]byte(deliveredJourney), &spec); err != nil {
		t.Fatal(err)
	}
	spec.Config = "Two nodes\nwith verbatim setup"
	if err := recordItemResult(t.Context(), f.store, issueNumber, "test-spec", func(item *itemRecord) {
		item.selectJourney(1, deliveryHead, &spec)
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

func journeyRunnerReport(labels ...string) controlplane.SyncReport {
	return controlplane.SyncReport{
		Labels:                     append([]string{"fixture"}, labels...),
		FreeSlots:                  map[string]int{"agent": 1, "vm": 2},
		SupportsScreenedWorldCalls: true,
	}
}

// Reject granting host commands using placement labels from older settings
// or sending world calls through a runner without the screening capability.
func TestJourneyRunConfigurationChangesBeforeGrant(t *testing.T) {
	f := journeyFixture(t, true)
	f.pass()
	report := journeyRunnerReport("images")
	report.SupportsScreenedWorldCalls = false
	if grants := f.syncReport(report).Granted; len(grants) != 0 {
		t.Fatalf("granted a journey without world call screening: %+v", grants)
	}
	report.SupportsScreenedWorldCalls = true
	config := fixtureTarget + journeyLabels + `
[journeys]
build = ["new-build"]
build_host = true
timeout = "5m"
requires = ["images", "kvm"]
`
	if err := f.store.RecordTarget([]byte(config), "new-config"); err != nil {
		t.Fatal(err)
	}
	if grants := f.syncReport(report).Granted; len(grants) != 0 {
		t.Fatalf("granted stale demand: %+v", grants)
	}
	f.pass()
	if grants := f.syncReport(report).Granted; len(grants) != 0 {
		t.Fatalf("granted fresh demand without kvm: %+v", grants)
	}
	report.Labels = append(report.Labels, "kvm")
	grants := f.syncReport(report).Granted
	if len(grants) != 1 || grants[0].ConfigCommit != "new-config" || !reflect.DeepEqual(grants[0].Journeys.Build, []string{"new-build"}) {
		t.Fatalf("grants = %+v", grants)
	}
}

// Reject settling a replacement PR's grant against an ungranted prior intent.
func TestJourneyRunReplacementPullRequest(t *testing.T) {
	f := journeyFixture(t, true)
	f.pass()
	f.repo.prs[0].State = "CLOSED"
	replacement := f.repo.prs[0]
	replacement.State, replacement.Number = "OPEN", 43
	f.repo.prs = append(f.repo.prs, replacement)
	f.pass()
	f.reportJourneyRun(f.journeyGrant(1), "pass", "")
	runs := f.journeyItem().JourneyRuns
	if len(runs) != 2 || runs[0].State != "pending" || runs[1].PR != 43 || runs[1].State != "passed" {
		t.Fatalf("journey runs = %+v", runs)
	}
}

func (f *fixture) journeyGrant(generation int64) controlplane.LeaseGrant {
	f.t.Helper()
	report := journeyRunnerReport("images")
	grants := f.syncReport(report).Granted
	if len(grants) != 1 || grants[0].Role != journeyRunner || grants[0].Generation != generation {
		f.t.Fatalf("grants = %+v, want journey at generation %d", grants, generation)
	}
	return grants[0]
}

// Reject a spec alone triggering work, omitting setup or selecting the
// profile from the role alone, and losing a pending intent on restart.
func TestJourneyRunDispatch(t *testing.T) {
	for _, marked := range []bool{false, true} {
		t.Run(fmt.Sprint(marked), func(t *testing.T) {
			f := journeyFixture(t, marked)
			f.pass()
			f.restartRemoval()
			f.pass()
			report := journeyRunnerReport()
			if grants := f.syncReport(report).Granted; len(grants) != 0 {
				t.Fatalf("granted without required labels: %+v", grants)
			}
			if !marked {
				report.Labels = append(report.Labels, "images")
				if grants := f.syncReport(report).Granted; len(grants) != 0 {
					t.Fatalf("unmarked change granted a journey: %+v", grants)
				}
				return
			}
			grant := f.journeyGrant(1)
			if grant.StartHead != deliveryHead || grant.Profile != "fixture/debug/high" ||
				!reflect.DeepEqual(grant.JourneySetup, &target.UpSetup{Nodes: 2, Config: "Two nodes\nwith verbatim setup"}) ||
				!reflect.DeepEqual(grant.Slots, map[string]int{"agent": 1, "vm": 2}) {
				t.Fatalf("journey lease: %+v", grant)
			}
			if strings.Contains(grant.Brief, "## Issue") || !strings.Contains(grant.Brief, "Both nodes recover") {
				t.Fatalf("journey brief: %s", grant.Brief)
			}
		})
	}
	t.Run("full", func(t *testing.T) {
		f := journeyFixture(t, true)
		var spec roles.JourneySpec
		if err := json.Unmarshal([]byte(plannedJourney), &spec); err != nil {
			t.Fatal(err)
		}
		if err := recordItemResult(t.Context(), f.store, issueNumber, "full-spec", func(item *itemRecord) {
			item.selectJourney(2, deliveryHead, &spec)
		}); err != nil {
			t.Fatal(err)
		}
		f.pass()
		grant := f.journeyGrant(1)
		if grant.Profile != "fixture/plan/low" || grant.JourneySetup.Nodes != 1 || grant.Slots["vm"] != 1 {
			t.Fatalf("full journey lease: %+v", grant)
		}
	})
}

func (f *fixture) reportJourneyRun(grant controlplane.LeaseGrant, status, severity string) {
	f.t.Helper()
	call := apitransport.WorldCall{Number: 1, Attempt: grant.ID, Position: "operator", Kind: "user", Tool: "recover", Arguments: []string{"--both"}}
	f.recordJourneyCall(grant, call)
	surprises, state := "", "null"
	if severity != "" {
		explains := ""
		if severity == "blocking" {
			explains = `"1"`
		}
		surprises = fmt.Sprintf(`{"call":"1","observed":"Recovery warned","expected":"Quiet recovery","severity":%q,"explains":[%s],"repeated":"no","reproduced":null}`, severity, explains)
		state = `"Read the status at call 1."`
	}
	result := fmt.Sprintf(`{"outcomes":[{"expected":"Both nodes recover","status":%q,"calls":["1"],"observed":"Recovery ran"}],"surprises":[%s],"failed_state":%s}`, status, surprises, state)
	f.sync(controlplane.AttemptReport{ID: grant.ID, Generation: grant.Generation, Result: harnessResult(f.t, result)})
	f.pass()
	f.pass()
}

func (f *fixture) recordJourneyCall(grant controlplane.LeaseGrant, call apitransport.WorldCall) {
	f.t.Helper()
	data, err := json.Marshal(call)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.leases.RecordWorldCall(f.t.Context(), "worker", grant.ID, grant.Generation, int64(call.Number), int64(len(data)), 0, data); err != nil {
		f.t.Fatal(err)
	}
}

// Reject granting a judge from stored journey evidence after head or issue
// admission is withdrawn, even when demand was queued before the change.
func TestJourneyJudgeRefreshesAdmissionBeforeDemand(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trusted int64
		restart bool
	}{
		{name: "head after restart", trusted: 7, restart: true},
		{name: "issue with queued demand", trusted: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := journeyFixture(t, true)
			ctx := t.Context()
			client := materialClient(t)
			cache := github.NewCache(client, nil, nil)
			attribution := heads.New(f.store, client)
			if err := f.store.RecordBranchActivity(ctx, []controlplane.ActivityEntry{{
				ID: 1, ActorID: 8, Ref: "refs/heads/" + Branch(issueNumber), After: deliveryHead, Type: controlplane.ActivityPush,
			}}); err != nil {
				t.Fatal(err)
			}
			f.material = admission.New(cache, client, attribution, []int64{7, 8})
			f.pass()
			f.reportJourneyRun(f.journeyGrant(1), "fail", "blocking")

			f.material = admission.New(cache, client, attribution, []int64{tc.trusted})
			if tc.restart {
				f.restartRemoval()
			}
			f.pass()
			f.noGrant()
			if tc.restart {
				head, _, waiting, err := f.store.HeadWait(ctx, f.key)
				if err != nil || !waiting || head != deliveryHead {
					t.Fatalf("head wait = %q, %t, %v, want wait for %q", head, waiting, err, deliveryHead)
				}
			}

			f.material = admission.New(cache, client, attribution, []int64{7, 8})
			f.pass()
			judge := f.grant(journeyJudge, 2)
			if !strings.Contains(string(judge.Files[journeyRecordFile]), "--both") {
				t.Fatalf("judge did not recover the recorded evidence: %s", judge.Files[journeyRecordFile])
			}
		})
	}
}

// Reject dispatching a CI fix before judging the same head's failed journey,
// and trimming off its cited call or leaving a malformed record in either lease.
func TestJourneyRunJudgedBeforeCIFix(t *testing.T) {
	f := journeyFixture(t, true, ciConfig)
	f.repo.prs[0].BaseRef = "main"
	f.repo.checkRuns = []github.MergeCheckRun{{ID: 1, Name: "CI", AppSlug: "github-actions", Status: "in_progress"}}
	f.pass()
	run := f.journeyGrant(1)
	f.recordJourneyCall(run, apitransport.WorldCall{Number: 2, Attempt: run.ID, Arguments: []string{strings.Repeat("x", apitransport.MaxMessageSize)}})
	f.repo.checkRuns[0].Status, f.repo.checkRuns[0].Conclusion = "completed", "failure"
	f.reportJourneyRun(run, "fail", "blocking")
	checkRecord := func(lease controlplane.LeaseGrant) {
		t.Helper()
		var calls []apitransport.WorldCall
		err := json.Unmarshal(lease.Files[journeyRecordFile], &calls)
		if err != nil || len(calls) != 1 || calls[0].Number != 1 || !reflect.DeepEqual(calls[0].Arguments, []string{"--both"}) {
			t.Fatalf("%s did not get the cited call in a valid record, decode error %v", lease.Role, err)
		}
	}
	judge := f.grant(journeyJudge, 2)
	checkRecord(judge)
	result := `{"judgements":[{"surprise":"1","answer":"real","reason":"Recovery diagnosis","calls":[]}],"cause":null}`
	f.sync(controlplane.AttemptReport{ID: judge.ID, Generation: 2, Result: harnessResult(t, result)})
	f.pass()
	f.pass()
	fix := f.grant(implementer, 3)
	checkRecord(fix)
	if !strings.Contains(fix.Brief, "Recovery diagnosis") || !strings.Contains(fix.Brief, "Failed checks") {
		t.Fatalf("fix omitted evidence: %s", fix.Brief)
	}
}

// Reject recording a pass or retrying after refusal and abandoning the
// Filer's duplicate-comment watch when the batch first reports Filed.
func TestJourneyRunFilingCompletion(t *testing.T) {
	for _, tc := range []struct{ name, answer, severity string }{
		{"watch", "real", "nonblocking"},
		{"refused surprise", "real", "nonblocking"},
		{"refused environment", "environment", "blocking"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := journeyFixture(t, true)
			intake := &journeyIntake{drafts: map[string]filing.Draft{}, refused: tc.name != "watch"}
			if !intake.refused {
				intake.watch = time.Second
			}
			f.filer = intake
			f.pass()
			status := "pass"
			if tc.severity == "blocking" {
				status = "fail"
			}
			f.reportJourneyRun(f.journeyGrant(1), status, tc.severity)
			judge := f.grant(journeyJudge, 2)
			result := fmt.Sprintf(`{"judgements":[{"surprise":"1","answer":%q,"reason":"Diagnosis","calls":[]}],"cause":null}`, tc.answer)
			f.sync(controlplane.AttemptReport{ID: judge.ID, Generation: 2, Result: harnessResult(t, result)})
			f.pass()
			f.pass()
			run := f.journeyItem().JourneyRuns[0]
			if run.State != "failed" || run.Filing == intake.refused || run.FilingRefused != intake.refused {
				t.Fatalf("run after first filing response = %+v", run)
			}
			f.pass()
			f.pass()
			runs := f.journeyItem().JourneyRuns
			if len(runs) != 1 || runs[0].Filing {
				t.Fatalf("filing did not settle: %+v", runs)
			}
			if intake.refused {
				if runs[0].State != "failed" || intake.batches != 1 {
					t.Fatalf("refusal yielded %+v with %d batches", runs[0], intake.batches)
				}
			} else if runs[0].State != "passed" || intake.batches != 2 || len(intake.drafts) != 1 {
				t.Fatalf("watch yielded %+v with %d batches", runs[0], intake.batches)
			}
			report := journeyRunnerReport("images")
			if grants := f.syncReport(report).Granted; len(grants) != 0 {
				t.Fatalf("unexpected retry after filing: %+v", grants)
			}
		})
	}
}

// Reject losing cited calls behind a large diagnosis, letting model text
// open a fence, or using JSON controls that fail field validation.
func TestJourneyDraftPreservesCallAndAcceptance(t *testing.T) {
	var report journeyReport
	result := fmt.Sprintf(`{"surprises":[{"call":"2","observed":%q,"expected":%q}]}`,
		strings.Repeat("警", 1000), strings.Repeat("界", 1000))
	if err := json.Unmarshal([]byte(result), &report); err != nil {
		t.Fatal(err)
	}
	calls := []apitransport.WorldCall{
		{Number: 1, Arguments: []string{strings.Repeat("x", 4000)}},
		{Number: 2, Arguments: []string{"cited\x7f"}},
	}
	for _, reason := range []string{"Diagnosis\n```", strings.Repeat("世", 1485) + "\nDiagnosis"} {
		draft, err := journeyDraft(journeyRun{PR: 42, Generation: 1}, report, calls,
			[]journeyJudgement{{Surprise: 1, Answer: "real", Reason: reason}}, "Done when", false)
		if err != nil {
			t.Fatal(err)
		}
		body := draft.Body.Markdown()
		if !strings.Contains(body, "Judge:") || !strings.Contains(body, `cited\u007f`) || !issues.HasSection(body, "Done when") {
			t.Fatalf("draft lost diagnosis, cited call or acceptance section: %s", body)
		}
	}
}

// Reject treating a surprise with passing outcomes as a pass, failing to
// distinguish blocking results, or repeating the filing on reconciliation.
func TestJourneyRunJudgements(t *testing.T) {
	for _, tc := range []struct{ name, status, severity, answer, state string }{
		{"clean", "pass", "", "", "passed"},
		{"warning", "pass", "nonblocking", "real", "passed"},
		{"blocking", "fail", "blocking", "real", "failed"},
		{"environment", "fail", "blocking", "environment", "failed"},
		{"invalid judgement", "fail", "blocking", "invalid", "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := journeyFixture(t, true)
			intake := &journeyIntake{drafts: map[string]filing.Draft{}, pending: tc.name == "warning"}
			f.filer = intake
			f.pass()
			grant := f.journeyGrant(1)
			f.reportJourneyRun(grant, tc.status, tc.severity)
			if tc.answer == "" {
				if grants := f.syncReport(journeyRunnerReport("images")).Granted; len(grants) != 0 {
					t.Fatalf("passed journey scheduled additional work: %+v", grants)
				}
			} else {
				judge := f.grant(journeyJudge, 2)
				for _, want := range []string{"Recovery warned", "Both nodes recover", "Make no world calls"} {
					if !strings.Contains(judge.Brief, want) {
						t.Fatalf("judge brief lacks %q: %s", want, judge.Brief)
					}
				}
				if !strings.Contains(string(judge.Files[journeyRecordFile]), "--both") {
					t.Fatalf("judge lacks recorded arguments: %s", judge.Files[journeyRecordFile])
				}
				answer := tc.answer
				number := "1"
				if answer == "invalid" {
					answer, number = "flake", "2"
				}
				result := fmt.Sprintf(`{"judgements":[{"surprise":%q,"answer":%q,"reason":"Recovery diagnosis","calls":[]}],"cause":null}`, number, answer)
				f.sync(controlplane.AttemptReport{ID: judge.ID, Generation: 2, Result: harnessResult(t, result)})
				f.pass()
				f.pass()
				f.pass()
				f.pass()
			}
			run := f.journeyItem().JourneyRuns[0]
			if run.State != tc.state || run.PR != 42 || run.Head != deliveryHead || run.SpecGeneration != 1 {
				t.Fatalf("run = %+v, want %s", run, tc.state)
			}
			switch tc.name {
			case "clean":
				f.repo.prs[0].HeadOID = "new-head"
				f.pass()
				if grant := f.journeyGrant(2); grant.StartHead != "new-head" {
					t.Fatalf("pass was carried to another head: %+v", grant)
				}
			case "blocking", "invalid judgement":
				f.phase(ToFix)
				fix := f.grant(implementer, 3)
				reason := "Recovery diagnosis"
				if tc.name == "invalid judgement" {
					reason = "no valid verdict"
				}
				if !strings.Contains(fix.Brief, reason) || !strings.Contains(string(fix.Files[journeyRecordFile]), "--both") {
					t.Fatalf("fix lost journey evidence: %s %s", fix.Brief, fix.Files[journeyRecordFile])
				}
			case "warning", "environment":
				wantBatches := 1
				if tc.name == "warning" {
					wantBatches = 2
				}
				if len(intake.drafts) != 1 || intake.batches != wantBatches {
					t.Fatalf("filing calls = %d, drafts = %+v", intake.batches, intake.drafts)
				}
				key := "journey-1-surprise-1"
				if tc.name == "environment" {
					key = "journey-1-environment"
					rerun := f.journeyItem().JourneyRuns[1]
					if !reflect.DeepEqual(rerun.Avoid, []string{"worker"}) {
						t.Fatalf("retry avoidance = %v", rerun.Avoid)
					}
					f.journeyGrant(3)
				} else {
					f.noGrant()
				}
				draft := intake.drafts[key]
				if draft.Defect != (tc.name == "warning") || !strings.Contains(draft.Body.Markdown(), "--both") || !strings.Contains(draft.Body.Markdown(), "Recovery diagnosis") {
					t.Fatalf("draft = %+v", draft)
				}
			}
		})
	}
}

// Reject accepting a result that cites absent evidence, and unbounded
// retries of a failing machine on the same head.
func TestJourneyRunInvalidResultAndRetryLimit(t *testing.T) {
	f := journeyFixture(t, true)
	for generation := int64(1); generation <= 3; generation++ {
		f.pass()
		grant := f.journeyGrant(generation)
		result := `{"outcomes":[{"expected":"Both nodes recover","status":"pass","calls":["1"],"observed":"Recovery ran"}],"surprises":[],"failed_state":null}`
		f.sync(controlplane.AttemptReport{ID: grant.ID, Generation: generation, Result: harnessResult(t, result)})
		f.pass()
		if run := f.journeyItem().JourneyRuns[generation-1]; run.State != "error" {
			t.Fatalf("invalid result recorded as %+v", run)
		}
		attempt, err := f.store.Attempt(t.Context(), grant.ID)
		if err != nil || attempt.Outcome != measures.OutcomeFailed {
			t.Fatalf("invalid result settled as %+v, error %v", attempt, err)
		}
	}
	f.pass()
	report := journeyRunnerReport("images")
	if grants := f.syncReport(report).Granted; len(grants) != 0 {
		t.Fatalf("journey exceeded retry limit: %+v", grants)
	}
	f.repo.prs[0].HeadOID = "new-head"
	f.pass()
	if grant := f.journeyGrant(4); grant.StartHead != "new-head" {
		t.Fatalf("new head was not exercised: %+v", grant)
	}
}

// Reject blocking the merge queue on an outstanding journey, as distinct
// from the judge settling a merge-queue removal.
func TestJourneyRunMergeReadiness(t *testing.T) {
	facts := Facts{
		PR:           &PRFact{Number: 42, Head: deliveryHead},
		Reviews:      []Review{{Head: deliveryHead, Generation: 1, Verdict: review.Approve}},
		ChecksPassed: true, NitsSettled: true,
		journeyRuns: []journeyRun{{PR: 42, Head: deliveryHead, Generation: 2, JudgeGeneration: 3}},
	}
	for _, attempt := range []controlplane.AttemptRecord{
		{Grant: controlplane.Grant{Role: journeyRunner, StartHead: deliveryHead}, Generation: 2, State: measures.StateOpen},
		{Grant: controlplane.Grant{Role: journeyJudge, StartHead: deliveryHead, BriefPR: 42}, Generation: 3, State: measures.StateOpen},
	} {
		facts.Attempts = []controlplane.AttemptRecord{attempt}
		if phase, _ := Compute(facts); phase != ReadyToMerge {
			t.Fatalf("journey attempt blocks merge: %s", phase)
		}
	}
	facts.Attempts[0].BriefPR = 0
	if phase, _ := Compute(facts); phase != AtWork {
		t.Fatalf("merge queue judge treated like a journey judge: %s", phase)
	}
}
