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
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

type journeyIntake struct {
	drafts  map[string]filing.Draft
	batches int
	pending bool
}

func (f *journeyIntake) File(_ context.Context, batch filing.Batch) (filing.Result, time.Duration, error) {
	if batch.Source != 42 || batch.Home != issueNumber {
		return filing.Result{}, 0, fmt.Errorf("unexpected journey batch %+v", batch)
	}
	f.batches++
	var numbers []int
	for _, draft := range batch.Drafts {
		f.drafts[draft.Key] = draft
		numbers = append(numbers, 80+len(f.drafts))
	}
	if f.pending {
		f.pending = false
		return filing.Result{State: filing.Filing}, 0, nil
	}
	return filing.Result{State: filing.Filed, Issues: numbers}, 0, nil
}

func journeyFixture(t *testing.T, marked bool) *fixture {
	t.Helper()
	agents := fixtureAgents(false)
	agents.Roles[journeyRunner] = []agent.Profile{{Harness: "fixture", Model: "plan", Effort: "low"}}
	agents.Roles["journey-runner-exploratory"] = []agent.Profile{{Harness: "fixture", Model: "debug", Effort: "high"}}
	f := setupWithAgents(t, agents, journeyLabels, "\n[journeys]\nrequires = [\"images\"]\n")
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

func (f *fixture) journeyGrant(generation int64) controlplane.LeaseGrant {
	f.t.Helper()
	report := controlplane.SyncReport{Labels: []string{"fixture", "images"}, FreeSlots: map[string]int{"agent": 1, "vm": 2}}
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
			report := controlplane.SyncReport{Labels: []string{"fixture"}, FreeSlots: map[string]int{"agent": 1, "vm": 2}}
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
	data, err := json.Marshal(call)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.leases.RecordWorldCall(f.t.Context(), "worker", grant.ID, grant.Generation, 1, int64(len(data)), 0, data); err != nil {
		f.t.Fatal(err)
	}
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
				if grants := f.syncReport(controlplane.SyncReport{
					Labels: []string{"fixture", "images"}, FreeSlots: map[string]int{"agent": 1, "vm": 2},
				}).Granted; len(grants) != 0 {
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
	report := controlplane.SyncReport{
		Labels: []string{"fixture", "images"}, FreeSlots: map[string]int{"agent": 1, "vm": 2},
	}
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
