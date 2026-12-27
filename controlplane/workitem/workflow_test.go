package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
)

func route(command string) *roles.OperatorWorkflow {
	return &roles.OperatorWorkflow{
		Start: "The fixture is running.", Commands: command, Progress: "The fixture reports progress.",
		Errors: "Retry after restoring the fixture.", End: "The fixture reports success.",
	}
}

type workflowFiling struct {
	filing.IssueWorkflows
}

func (f workflowFiling) Workflows(context.Context, int) (filing.IssueWorkflows, error) {
	return f.IssueWorkflows, nil
}

func (workflowFiling) File(context.Context, filing.Batch) (filing.Result, time.Duration, error) {
	return filing.Result{}, 0, errors.New("unexpected filing")
}

func (f *fixture) seedRecordedWorkflow() {
	f.t.Helper()
	ctx := f.t.Context()
	row, err := f.store.Get(ctx, f.key)
	if err != nil {
		f.t.Fatal(err)
	}
	item := f.journeyItem()
	item.seedWorkflow(&filing.WorkflowDraft{Source: 2, Key: "parser", Workflow: route("fixture parse")})
	item.currentWorkflow().MarkReady = true
	if err := f.saveItemProgress(ctx, f.key, &row, item); err != nil {
		f.t.Fatal(err)
	}
}

func withWorkflow(t *testing.T, result string, workflow *roles.OperatorWorkflow) string {
	t.Helper()
	data, err := json.Marshal(workflow)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Replace(result, `"workflow":null`, `"workflow":`+string(data), 1)
}

// A stored route must survive planning and be distinct from each matched
// proposal, including when the no-plan label sends the task directly to an author.
func TestWorkItemFiledWorkflow(t *testing.T) {
	for _, tc := range []struct {
		name                string
		direct, risk, adopt bool
	}{
		{name: "direct", direct: true},
		{name: "planned", adopt: true},
		{name: "risk outranks direct", direct: true, risk: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, journeyLabels, "\n[risk]\nlabel = \"risky\"\n")
			f.repo.liveLabels = map[string]github.Attribution{"INTERFACE": {}}
			if tc.direct {
				f.repo.liveLabels[strings.ToUpper(issues.NoPlanLabel)] = github.Attribution{}
			}
			if tc.risk {
				f.repo.liveLabels["risky"] = github.Attribution{}
			}
			f.filer = workflowFiling{filing.IssueWorkflows{
				Original: &filing.WorkflowDraft{Source: 3, Key: "task", Workflow: route("fixture parse")},
				Proposals: []filing.WorkflowDraft{
					{Source: 4, Key: "fix", Workflow: route("fixture parse --strict")},
					{Source: 5, Key: "unrelated", Workflow: route("fixture archive")},
				},
			}}
			f.pass()
			f.pass()
			role := planner
			if tc.direct && !tc.risk {
				role = implementer
			}
			first := f.grant(role, 1)
			if first.ResultContext == nil || !first.ResultContext.HasWorkflow || !first.ResultContext.Marked ||
				!strings.Contains(first.Brief, "Revision filing/3/task") ||
				!strings.Contains(first.Brief, "## Matched workflow proposals") ||
				!strings.Contains(first.Brief, "fixture archive") || f.repo.creates != 0 || len(f.repo.writes) != 0 {
				t.Fatalf("filed workflow was not briefed separately from proposals: %+v", first)
			}
			if role == implementer {
				return
			}
			result := planResult
			if tc.adopt {
				result = withWorkflow(t, result, route("fixture parse --strict"))
			}
			f.uploadPlan(first, planText)
			f.sync(controlplane.AttemptReport{ID: first.ID, Generation: 1, Result: harnessResult(t, result)})
			f.pass()
			f.pass()
			f.pass()
			author := f.grant(implementer, 2)
			item := f.journeyItem()
			want := "fixture parse"
			if tc.adopt {
				want += " --strict"
			}
			rev := item.currentWorkflow()
			if rev == nil || rev.Route.Commands != want || item.Plans[0].WorkflowRevision != rev.ID ||
				!strings.Contains(author.Brief, rev.ID) || item.workflowPending() {
				t.Fatalf("workflow = %+v, plan = %+v, author brief = %s", rev, item.Plans, author.Brief)
			}
			if tc.adopt && (rev.ID != "attempt/"+first.ID || rev.Post.ObjectID == 0 || f.repo.creates != 2) {
				t.Fatalf("adopted proposal did not get a single issue record: %+v, %d writes", rev, f.repo.creates)
			}
		})
	}
}

const (
	authorDiscovery = `{"status":"workflow","summary":null,"commit":null,"risks":null,"decisions":null,"follow_ups":null,"need":null,"met":null,"journey":null,"workflow":null}`
	plannerWorkflow = `{"status":"workflow","steps":null,"risk":null,"need":null,"journey":null,"workflow":null}`
)

// Default branch movement leaves the granted base and plan cycle distinct.
func TestWorkItemWorkflowGrantedBase(t *testing.T) {
	for _, name := range []string{"plan", "superseded plan", "direct discovery"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			role, result := planner, planResult
			if name == "direct discovery" {
				f.repo.liveLabels = map[string]github.Attribution{issues.NoPlanLabel: {}}
				role, result = implementer, authorDiscovery
			}
			f.pass()
			grant := f.grant(role, 1)
			if grant.StartHead != defaultHead {
				t.Fatalf("granted base = %q, want %q", grant.StartHead, defaultHead)
			}
			if role == planner {
				f.uploadPlan(grant, planText)
			}
			if err := f.store.RecordTarget([]byte(fixtureTarget), firstGateHead); err != nil {
				t.Fatal(err)
			}
			if name == "superseded plan" {
				if err := RecordPlan(t.Context(), f.store, issueNumber, Plan{Generation: 2, Attempt: "newer", Text: planText}); err != nil {
					t.Fatal(err)
				}
			}
			f.sync(controlplane.AttemptReport{
				ID: grant.ID, Generation: grant.Generation,
				Result: harnessResult(t, withWorkflow(t, result, route("fixture fetch"))),
			})
			f.pass()
			item := f.journeyItem()
			attempt := f.requireAttempts(1)[0]
			if name == "superseded plan" {
				if attempt.State != measures.StateSettled || attempt.Outcome != measures.OutcomeFailed ||
					len(item.Workflows) != 0 || len(item.Plans) != 1 || item.Plans[0].Attempt != "newer" {
					t.Fatalf("superseded attempt = %+v, plans = %+v, workflows = %+v", attempt, item.Plans, item.Workflows)
				}
				return
			}
			rev := item.currentWorkflow()
			if attempt.Settlement != measures.SettlementApplied || attempt.Outcome != measures.OutcomeDone ||
				rev == nil || rev.Head != grant.StartHead || item.WorkflowUse.Head != grant.StartHead {
				t.Fatalf("settlement = %s, revision = %+v, use = %+v", attempt.Settlement, rev, item.WorkflowUse)
			}
			if role == planner {
				if len(item.Plans) != 1 || item.Plans[0].WorkflowBase != grant.StartHead || item.Plans[0].WorkflowRevision != rev.ID {
					t.Fatalf("recorded plan = %+v", item.Plans)
				}
				return
			}
			f.pass()
			f.pass()
			next := f.grant(implementer, 2)
			continued := f.requireAttempts(2)[1]
			if attempt.WorkflowStep == 0 || continued.WorkflowStep != attempt.WorkflowStep || next.StartHead != firstGateHead ||
				next.WorkflowSalvage != "" || !strings.Contains(next.Brief, "fixture fetch") || f.repo.creates != 1 {
				t.Fatalf("discovery continuation = %+v, writes = %v", next, f.repo.writes)
			}
		})
	}
}

// A selected legacy spec makes a closed item complete. A marked head with
// neither a route nor a spec still needs the read-only workflow request.
func TestWorkItemClosedLegacyJourney(t *testing.T) {
	for _, name := range []string{"selected spec", "missing spec"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, journeyLabels)
			f.markedHead(true)
			f.repo.prs[0].Labels = nil
			f.pass()
			row, item := f.phase(Done)
			if name == "selected spec" {
				item.Journey = &journeySelection{Generation: 1, SourceHead: deliveryHead}
				if err := json.Unmarshal([]byte(deliveredJourney), &item.Journey.Spec); err != nil {
					t.Fatal(err)
				}
			}
			want := item.Journey
			// Model a mark recorded before merge, before workflow revisions existed.
			item.JourneyRequired = true
			if err := f.saveItemProgress(t.Context(), f.key, &row, item); err != nil {
				t.Fatal(err)
			}
			f.repo.prs[0].Labels = []string{"workflow"}
			restartPlanController(f)
			freshReads, prReads := f.repo.freshReads, f.repo.prReads
			for range 3 {
				f.pass()
			}
			if want == nil {
				grant := f.grant(planner, 1)
				request := f.requireAttempts(1)[0]
				if grant.ResultContext.RequestKind != "workflow" || request.WritesBranch || request.JourneyRequestGeneration != 0 {
					t.Fatalf("late request = %+v", request)
				}
				f.pass()
				f.noGrant()
				f.requireAttempts(1)
			} else {
				f.noGrant()
				f.requireAttempts(0)
				if f.repo.freshReads != freshReads || f.repo.prReads != prReads {
					t.Fatal("settled legacy item refreshed the issue or PR")
				}
			}
			item = f.journeyItem()
			if !reflect.DeepEqual(item.Journey, want) || len(item.Workflows) != 0 || len(item.Plans) != 0 || f.repo.creates != 0 {
				t.Fatalf("legacy selection = %+v, workflows = %+v, plans = %+v, writes = %v", item.Journey, item.Workflows, item.Plans, f.repo.writes)
			}
		})
	}
}

func TestWorkItemOpenLegacyJourneyDiscovery(t *testing.T) {
	f := setup(t, journeyLabels)
	f.repo.liveLabels = map[string]github.Attribution{"interface": {}, issues.NoPlanLabel: {}}
	ctx := t.Context()
	row, err := f.store.Get(ctx, f.key)
	if err != nil {
		t.Fatal(err)
	}
	item := f.journeyItem()
	item.JourneyRequired = true
	item.Journey = &journeySelection{Generation: 1}
	if err := json.Unmarshal([]byte(plannedJourney), &item.Journey.Spec); err != nil {
		t.Fatal(err)
	}
	want := item.Journey
	if err := f.saveItemProgress(ctx, f.key, &row, item); err != nil {
		t.Fatal(err)
	}
	f.pass()
	for i, command := range []string{"fixture fetch", "fixture fetch --strict"} {
		grant := f.grant(implementer, int64(i+1))
		f.sync(controlplane.AttemptReport{
			ID: grant.ID, Generation: grant.Generation,
			Result: harnessResult(t, withWorkflow(t, authorDiscovery, route(command))),
		})
		f.pass()
		item = f.journeyItem()
		if i == 1 {
			want = nil
		}
		if len(item.Workflows) != i+1 || item.currentWorkflow().Route.Commands != command || !reflect.DeepEqual(item.Journey, want) {
			t.Fatalf("discovery %q selected journey %+v with workflows %+v", command, item.Journey, item.Workflows)
		}
		f.pass()
		f.pass()
	}
}

// Repeating the current route spends a failed attempt and cannot continue a
// discovery step. Consecutive failures still select the debugger.
func TestWorkItemEqualWorkflowDiscovery(t *testing.T) {
	f := setup(t)
	f.seedRecordedWorkflow()
	f.repo.liveLabels = map[string]github.Attribution{issues.NoPlanLabel: {}}
	f.pass()
	for generation := int64(1); generation <= 2; generation++ {
		grant := f.grant(implementer, generation)
		f.sync(controlplane.AttemptReport{
			ID: grant.ID, Generation: grant.Generation,
			Result: harnessResult(t, withWorkflow(t, authorDiscovery, route("fixture parse"))),
		})
		f.pass()
		attempts := f.requireAttempts(int(generation))
		if a := attempts[generation-1]; a.State != measures.StateSettled || a.Outcome != measures.OutcomeFailed {
			t.Fatalf("equal discovery %d settled as %s with outcome %s", generation, a.State, a.Outcome)
		}
		item := f.journeyItem()
		if _, resumes := workflowResume(Facts{Attempts: attempts}, item); resumes || item.WorkflowUse.Generation != 0 ||
			len(item.Workflows) != 1 || f.repo.creates != 0 {
			t.Fatalf("equal discovery changed the workflow or scheduled a continuation: %+v", item)
		}
		f.pass()
	}
	f.grant(debugger, 3)
}

// A discovery may record an unchecked salvage commit, but it must preserve
// the delivery head and resume the unfinished author step.
func TestWorkItemWorkflowDiscovery(t *testing.T) {
	for _, mapping := range []bool{false, true} {
		name := "empty mapping"
		var config []string
		if mapping {
			name, config = "configured mark", []string{journeyLabels}
		}
		t.Run(name, func(t *testing.T) {
			f := setup(t, config...)
			f.repo.liveLabels = map[string]github.Attribution{issues.NoPlanLabel: {}}
			f.pass()
			author := f.grant(implementer, 1)
			f.syncReport(controlplane.SyncReport{Pushes: []controlplane.PushReport{{
				Generation: 1, Push: controlplane.Push{
					AttemptID: author.ID, Number: 1, Kind: controlplane.PushSalvage,
					Commit: deliveryHead, Replaces: author.StartHead,
				},
			}}})
			report := controlplane.AttemptReport{
				ID: author.ID, Generation: 1,
				Result: harnessResult(t, withWorkflow(t, authorDiscovery, route("fixture fetch"))),
			}
			f.sync(report)
			f.pass()
			f.noGrant()
			if item := f.journeyItem(); f.repo.prCreates != 0 || item.currentWorkflow() == nil {
				t.Fatal("discovery published a delivery or failed to persist the decision")
			}
			f.repo.liveLabels[issues.ActionNeededLabel] = github.Attribution{}
			restartPlanController(f)
			f.pass()
			f.noGrant()
			if f.repo.creates != 0 {
				t.Fatal("workflow published while held")
			}
			delete(f.repo.liveLabels, issues.ActionNeededLabel)
			f.material = fakeMaterial(false)
			f.pass()
			f.noGrant()
			if f.repo.creates != 0 {
				t.Fatal("workflow published after admission was withdrawn")
			}
			f.material = fakeMaterial(true)
			f.pass()
			f.pass()
			next := f.grant(implementer, 2)
			f.sync(report)
			f.pass()
			item := f.journeyItem()
			if next.StartHead != defaultHead || next.WorkflowSalvage != deliveryHead || !strings.Contains(next.Brief, "fixture fetch") ||
				item.JourneyRequired != mapping || next.ResultContext.Marked != mapping ||
				f.repo.creates != 1 || len(item.Plans) != 0 || len(item.Workflows) != 1 {
				t.Fatalf("continuation = %+v, item = %+v, writes = %v", next, item, f.repo.writes)
			}
		})
	}
}

// A late mark queues one read-only workflow judgment bound to the delivered
// head. Its answer survives restart and a separate request then supplies the spec.
func TestWorkItemLateWorkflow(t *testing.T) {
	for _, name := range []string{"open", "merged", "stale", "withdrawn", "fenced", "stop"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, journeyLabels)
			f.markedHead(name != "open")
			f.repo.prs[0].Labels = nil
			f.pass()
			f.noGrant()
			f.repo.prs[0].Labels = []string{"interface"}
			f.pass()
			restartPlanController(f)
			f.pass()
			grant := f.grant(planner, 1)
			a, err := f.store.Attempt(t.Context(), grant.ID)
			if err != nil || a.WritesBranch || a.WorkflowRequestGeneration != 1 || a.JourneyRequestGeneration != 0 ||
				grant.StartHead != deliveryHead || grant.ResultContext.RequestKind != "workflow" {
				t.Fatalf("workflow grant = %+v, attempt = %+v, error = %v", grant, a, err)
			}
			report := controlplane.AttemptReport{
				ID: grant.ID, Generation: 1,
				Result: harnessResult(t, withWorkflow(t, plannerWorkflow, route("fixture recover"))),
			}
			switch name {
			case "stale":
				f.repo.prs[0].HeadOID = defaultHead
			case "withdrawn":
				f.material = fakeMaterial(false)
			case "fenced":
				if _, err := f.store.ExpireAttempt(t.Context(), grant.ID); err != nil {
					t.Fatal(err)
				}
			case "stop":
				report = reportStop(t, grant, "design", "")
			}
			f.sync(report)
			f.pass()
			if name == "open" || name == "merged" {
				f.pass()
				restartPlanController(f)
				f.pass()
				f.syncReport(controlplane.SyncReport{Attempts: []controlplane.AttemptReport{report}})
				spec := f.grant(planner, 2)
				item := f.journeyItem()
				if spec.ResultContext.RequestKind != "journey" || len(item.Plans) != 0 ||
					item.WorkflowRequest != nil || item.currentWorkflow().Head != deliveryHead ||
					f.repo.creates != 1 || f.repo.prCreates != 0 || f.repo.closes != 0 {
					t.Fatalf("late decision = %+v, spec grant = %+v, writes = %v", item, spec, f.repo.writes)
				}
				return
			}
			f.pass()
			if item := f.journeyItem(); len(item.Plans) != 0 || item.currentWorkflow() != nil ||
				item.JourneyRequest != nil || f.repo.creates != 0 {
				t.Fatalf("unaccepted answer changed issue: %+v", item)
			}
			switch name {
			case "stop":
				f.grant(triager, 2)
			case "withdrawn":
				f.noGrant()
			default:
				f.grant(planner, 2)
			}
			a, err = f.store.Attempt(t.Context(), grant.ID)
			if err != nil || a.State != measures.StateSettled {
				t.Fatalf("attempt did not settle: %+v, %v", a, err)
			}
		})
	}
}

// Returning to an earlier route is a new judgment. Equal and null answers
// retain the current revision, and replaying an older plan cannot replace it.
func TestWorkItemWorkflowRevisionReplay(t *testing.T) {
	f := setup(t)
	f.seedRecordedWorkflow()
	first := Plan{Generation: 1, Attempt: "first", Workflow: route("fixture parse --strict")}
	for _, plan := range []Plan{
		first,
		{Generation: 2, Attempt: "equal", Workflow: route("fixture parse --strict")},
		{Generation: 3, Attempt: "null"},
		{Generation: 4, Attempt: "restored", Workflow: route("fixture parse")},
		first,
	} {
		if err := RecordPlan(t.Context(), f.store, issueNumber, plan); err != nil {
			t.Fatal(err)
		}
	}
	item := f.journeyItem()
	if len(item.Workflows) != 3 || len(item.Plans) != 4 ||
		item.Plans[0].WorkflowRevision != "attempt/first" ||
		item.Plans[1].WorkflowRevision != "attempt/first" ||
		item.Plans[2].WorkflowRevision != "attempt/first" ||
		item.Plans[3].WorkflowRevision != "attempt/restored" ||
		item.WorkflowUse.Generation != 4 || item.currentWorkflow().Route.Commands != "fixture parse" {
		t.Fatalf("workflow revision history = %+v, bindings = %+v", item.Workflows, item.Plans)
	}
}

// A lost response can leave a label or comment visible before publication
// progresses. Require live membership, and recover the single issue record.
func TestWorkItemWorkflowPublicationReplay(t *testing.T) {
	f := setup(t, journeyLabels)
	f.repo.liveLabels = map[string]github.Attribution{issues.NoPlanLabel: {}}
	f.pass()
	author := f.grant(implementer, 1)
	f.sync(controlplane.AttemptReport{
		ID: author.ID, Generation: 1,
		Result: harnessResult(t, withWorkflow(t, authorDiscovery, route("fixture status"))),
	})
	f.pass()
	lost := &github.StatusError{Status: 503}
	f.repo.labelErr, f.repo.landLabelOnError = lost, true
	if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, lost) {
		t.Fatalf("lost label reply = %v", err)
	}
	f.noGrant()
	if f.journeyItem().JourneyRequired || f.repo.creates != 0 {
		t.Fatal("publication advanced before observing the label")
	}
	f.repo.labelErr = nil
	f.repo.createCommentErr, f.repo.landCommentOnError = lost, true
	if _, err := f.reconcile(t.Context(), f.key); err != nil {
		t.Fatalf("lost comment reply = %v", err)
	}
	f.noGrant()
	if !f.journeyItem().JourneyRequired || f.repo.creates != 1 {
		t.Fatal("observed membership did not allow the issue record")
	}
	f.repo.createCommentErr = nil
	f.now = f.now.Add(interval)
	restartPlanController(f)
	f.pass()
	f.pass()
	f.grant(implementer, 2)
	item := f.journeyItem()
	if f.repo.creates != 1 || len(f.repo.writes) != 1 || item.currentWorkflow().Post.ObjectID == 0 {
		t.Fatalf("recovery duplicated publication: %+v, %v, %d creates", item.currentWorkflow(), f.repo.writes, f.repo.creates)
	}
}

// The discovery was accepted while direct. Risk and mark observations at
// publication still govern the next lease, and an advanced default branch
// cannot strand the held edits on their original attempt ref.
func TestWorkItemWorkflowContinuationAfterPublication(t *testing.T) {
	for _, name := range []string{"risk added", "stale issue cache", "default advanced", "closed historical pull request"} {
		t.Run(name, func(t *testing.T) {
			const riskConfig = "\n[risk]\nlabel = \"risky\"\n"
			f := setup(t, journeyLabels, riskConfig)
			f.repo.liveLabels = map[string]github.Attribution{issues.NoPlanLabel: {}}
			if name == "closed historical pull request" {
				f.repo.prs = []github.PR{{Number: 42, State: "CLOSED", HeadOID: "unadmitted"}}
				f.material = rejectWorkflowHead{fakeMaterial(true)}
			}
			f.pass()
			author := f.grant(implementer, 1)
			f.syncReport(controlplane.SyncReport{Pushes: []controlplane.PushReport{{
				Generation: 1, Push: controlplane.Push{
					AttemptID: author.ID, Number: 1, Kind: controlplane.PushSalvage,
					Commit: deliveryHead, Replaces: author.StartHead,
				},
			}}})
			f.sync(controlplane.AttemptReport{
				ID: author.ID, Generation: 1,
				Result: harnessResult(t, withWorkflow(t, authorDiscovery, route("fixture fetch"))),
			})
			f.pass()
			wantRole := implementer
			switch name {
			case "risk added":
				f.repo.liveLabels["risky"] = github.Attribution{}
				wantRole = planner
			case "stale issue cache":
				f.repo.cachedLabels = map[string]github.Attribution{issues.NoPlanLabel: {}}
			case "default advanced":
				if err := f.store.RecordTarget([]byte(fixtureTarget+journeyLabels+"\n"+riskConfig), firstGateHead); err != nil {
					t.Fatal(err)
				}
			}
			f.pass()
			f.pass()
			next := f.grant(wantRole, 2)
			if !next.ResultContext.Marked || !strings.Contains(next.Brief, "Observed user-facing mark: true") || f.repo.creates != 1 {
				t.Fatalf("continuation did not see the recorded issue mark and route: %+v", next)
			}
			if wantRole == implementer && (next.StartHead != defaultHead || next.WorkflowSalvage != deliveryHead) {
				t.Fatalf("continuation lost the discovery checkout: base %s, salvage %s", next.StartHead, next.WorkflowSalvage)
			}
		})
	}
}

type rejectWorkflowHead struct{ fakeMaterial }

func (rejectWorkflowHead) HeadAdmitted(context.Context, controlplane.Key, string, string) (bool, error) {
	return false, nil
}

func TestWorkItemWorkflowChangeRequiresNewJourneySpec(t *testing.T) {
	f := setup(t, journeyLabels)
	f.seedRecordedWorkflow()
	f.repo.liveLabels = map[string]github.Attribution{"workflow": {}}
	f.pass()
	plan := f.grant(planner, 1)
	f.uploadPlan(plan, planText)
	f.sync(controlplane.AttemptReport{
		ID: plan.ID, Generation: 1, Result: harnessResult(t, withJourney(planResult, plannedJourney)),
	})
	f.pass()
	f.requireJourney(1, plannedJourney)
	f.pass()
	author := f.grant(implementer, 2)
	f.sync(controlplane.AttemptReport{
		ID: author.ID, Generation: 2,
		Result: harnessResult(t, withWorkflow(t, authorDiscovery, route("fixture corrected"))),
	})
	f.pass()
	restartPlanController(f)
	f.pass()
	f.pass()
	continued := f.grant(implementer, 3)
	if !strings.Contains(continued.Brief, "No journey spec is in force.") || f.journeyItem().Journey != nil {
		t.Fatalf("continuation recovered the previous workflow's spec: %s", continued.Brief)
	}
	f.repo.prs = []github.PR{{Number: 42, State: "OPEN", HeadOID: deliveryHead, Author: github.Actor{ID: botAccount}}}
	f.sync(controlplane.AttemptReport{
		ID: continued.ID, Generation: 3, Result: harnessResult(t, implementerResult(deliverySummary, deliveryRisk)),
	})
	f.pass()
	f.pass()
	request := f.grant(planner, 4)
	if request.ResultContext.RequestKind != "journey" || !strings.Contains(request.Brief, "fixture corrected") {
		t.Fatalf("new workflow did not get a separate spec request: %+v", request)
	}
	reportJourney(f, request)
	f.pass()
	f.requireJourney(4, deliveredJourney)
	item := f.journeyItem()
	if item.Journey.WorkflowRevision != item.currentWorkflow().ID {
		t.Fatalf("new spec was recorded against %q, want %q", item.Journey.WorkflowRevision, item.currentWorkflow().ID)
	}
}

func TestWorkItemRetiresLateWorkflowCommentAfterMerge(t *testing.T) {
	f := setup(t, journeyLabels)
	f.markedHead(true)
	f.pass()
	grant := f.grant(planner, 1)
	f.sync(controlplane.AttemptReport{
		ID: grant.ID, Generation: 1,
		Result: harnessResult(t, withWorkflow(t, plannerWorkflow, route("fixture recover"))),
	})
	f.pass()
	f.repo.createCommentErr = &github.StatusError{Status: 503}
	f.repo.landCommentOnError = true
	f.pass()
	delayed := f.repo.comments[0]
	f.repo.comments = nil
	f.repo.createCommentErr = nil
	for range 5 {
		item := f.journeyItem()
		f.now = item.currentWorkflow().Post.NextAt
		f.pass()
	}
	item := f.journeyItem()
	if f.repo.creates != 2 || !item.currentWorkflow().Post.Watching(f.now) {
		t.Fatalf("repeat was not checkpointed for stray retirement: %+v", item.currentWorkflow().Post)
	}
	f.pass()
	spec := f.grant(planner, 2)
	reportJourney(f, spec)
	f.pass()
	f.requireJourney(2, deliveredJourney)

	f.repo.comments = append(f.repo.comments, delayed)
	item = f.journeyItem()
	f.now = item.currentWorkflow().Post.NextAt
	f.pass()
	if f.repo.deletes != 1 || len(f.repo.comments) != 1 || f.repo.comments[0].ID == delayed.ID {
		t.Fatalf("closed merged issue did not retire its stray: %+v", f.repo.comments)
	}
}
