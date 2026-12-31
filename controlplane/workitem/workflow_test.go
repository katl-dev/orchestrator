package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/roles/rolestest"
)

func workflowRoute(operation string) *roles.OperatorWorkflow {
	return &roles.OperatorWorkflow{
		Start:    "The CLI is installed and the worker is stopped.",
		Commands: "worker " + operation + " example",
		Progress: "The CLI confirms the request.",
		Errors:   "Correct an unknown worker name and retry.",
		End:      "The worker status reflects the request.",
	}
}

func (f *fixture) attachWorkflowFiler() {
	f.t.Helper()
	// Checkpointed drafts are read entirely from the store.
	filer, err := filing.New(f.store, new(github.Client), new(github.Cache), new(admission.Admitter), new(decisions.Decisions), filing.Config{})
	if err != nil {
		f.t.Fatal(err)
	}
	f.filer = filer
}

func (f *fixture) storeWorkflowDraft(source int, key string, matched bool, route *roles.OperatorWorkflow) {
	f.t.Helper()
	ctx := f.t.Context()
	id := controlplane.Key{Kind: controlplane.Filing, ID: strconv.Itoa(source)}
	row, err := f.store.Get(ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	draft := map[string]any{"standing": issueNumber, "workflow": route}
	if matched {
		draft["match"] = issueNumber
	}
	data, err := json.Marshal(map[string]any{"drafts": map[string]any{key: draft}})
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.store.Write(ctx, id, controlplane.Change{
		ExpectedRevision: row.Revision,
		Phase:            string(filing.Filed),
		Data:             data,
		Cause:            "filing checkpointed",
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) wantWorkflows(use workflowUse, revisions ...workflowRevision) {
	f.t.Helper()
	item := f.storedItem()
	if item.WorkflowUse != use || !slices.Equal(item.Workflows, revisions) {
		f.t.Fatalf("workflow revisions = %+v, use = %+v, want %+v, %+v",
			item.Workflows, item.WorkflowUse, revisions, use)
	}
}

func (f *fixture) finishWorkflowAnswer(g controlplane.LeaseGrant, route *roles.OperatorWorkflow) {
	f.t.Helper()
	var body string
	switch g.Role {
	case planner:
		f.uploadPlan(g, planText)
		body = rolestest.Planner(map[string]any{"workflow": route})
	case implementer:
		body = rolestest.Implementer(map[string]any{
			"status":     "workflow",
			"workflow":   route,
			"summary":    nil,
			"commit":     nil,
			"risks":      nil,
			"decisions":  nil,
			"follow_ups": nil,
		})
	case debugger:
		body = rolestest.Debugger(map[string]any{
			"status":    "workflow",
			"workflow":  route,
			"commit":    nil,
			"cause":     nil,
			"ruled_out": nil,
		})
	default:
		f.t.Fatalf("unexpected workflow role %q", g.Role)
	}
	f.sync(controlplane.AttemptReport{ID: g.ID, Generation: g.Generation, Result: harnessResult(f.t, body)})
}

func (f *fixture) wantWorkflowSettlement(g controlplane.LeaseGrant, settlement measures.Settlement, outcome measures.Outcome) {
	f.t.Helper()
	a, err := f.store.Attempt(f.t.Context(), g.ID)
	if err != nil || a.State != measures.StateSettled || a.Settlement != settlement || a.Outcome != outcome {
		f.t.Fatalf("attempt state = %s/%s/%s, want settled/%s/%s (error %v)",
			a.State, a.Settlement, a.Outcome, settlement, outcome, err)
	}
}

// Rejects treating a matched workflow as the original or refreshing the seed
// on a later pass, including an initially empty seed.
func TestWorkItemWorkflowSeedsOriginalOnce(t *testing.T) {
	route := workflowRoute("start")
	for _, tc := range []struct {
		name     string
		original bool
		route    *roles.OperatorWorkflow
	}{
		{name: "original", original: true, route: route},
		{name: "original without a route", original: true},
		{name: "proposals only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			f.attachWorkflowFiler()
			var want []workflowRevision
			if tc.original {
				f.storeWorkflowDraft(21, "original", false, tc.route)
			}
			if tc.route != nil {
				want = []workflowRevision{{ID: "filing/21/original", Route: *tc.route}}
			}
			f.storeWorkflowDraft(22, "matching", true, workflowRoute("restart"))
			f.storeWorkflowDraft(23, "unrelated", true, workflowRoute("status"))
			f.repo.liveLabels = map[string]github.Attribution{issues.ActionNeededLabel: {}}
			f.pass()
			_, item := f.phase(WaitMaintainer)
			if !item.WorkflowSeeded {
				t.Fatal("the hold prevented workflow seeding")
			}
			f.wantWorkflows(workflowUse{}, want...)

			f.storeWorkflowDraft(21, "original", false, workflowRoute("stop"))
			f.restart()
			f.attachWorkflowFiler()
			f.pass()
			f.wantWorkflows(workflowUse{}, want...)
		})
	}
}

// A failed filing read must leave the item unseeded and withdraw even demand
// left by an earlier pass, so no answer can settle against a partial seed.
func TestWorkItemWorkflowRetriesSeedRead(t *testing.T) {
	f := setup(t)
	f.pass()
	f.attachWorkflowFiler()
	route := workflowRoute("start")
	f.storeWorkflowDraft(21, "original", false, route)
	filer := f.filer
	unavailable := errors.New("pending filing is not yet visible")
	f.filer = failedWorkflowRead{draftFiler: filer, err: unavailable}
	if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, unavailable) {
		t.Fatalf("seed pass error = %v, want %v", err, unavailable)
	}
	if f.storedItem().WorkflowSeeded {
		t.Fatal("failed filing read was marked complete")
	}
	f.wantWorkflows(workflowUse{})
	f.noGrant()

	f.filer = filer
	f.pass()
	f.wantWorkflows(workflowUse{}, workflowRevision{ID: "filing/21/original", Route: *route})
	f.grant(planner, 1)
}

type failedWorkflowRead struct {
	draftFiler
	err error
}

func (f failedWorkflowRead) Workflows(context.Context, int) (filing.IssueWorkflows, error) {
	return filing.IssueWorkflows{}, f.err
}

// A Planner may adopt a proposal by returning its route. The proposal key
// itself never becomes a revision, and a null answer keeps the filing source.
func TestWorkItemWorkflowRecordsPlannerJudgment(t *testing.T) {
	original, proposed := workflowRoute("start"), workflowRoute("restart")
	for _, tc := range []struct {
		name   string
		answer *roles.OperatorWorkflow
	}{
		{name: "keeps the original"},
		{name: "adopts the applicable proposal", answer: proposed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			f.attachWorkflowFiler()
			f.storeWorkflowDraft(21, "original", false, original)
			f.storeWorkflowDraft(22, "matching", true, proposed)
			f.storeWorkflowDraft(23, "unrelated", true, workflowRoute("status"))
			f.pass()
			g := f.grant(planner, 1)
			want := []workflowRevision{{ID: "filing/21/original", Route: *original}}
			f.wantWorkflows(workflowUse{}, want...)
			f.finishWorkflowAnswer(g, tc.answer)
			f.pass()
			f.wantWorkflowSettlement(g, measures.SettlementApplied, measures.OutcomeDone)
			use := workflowUse{Generation: 1, PlanGeneration: 1, Head: g.StartHead}
			if tc.answer != nil {
				want = append(want, workflowRevision{
					ID:             "attempt/" + g.ID,
					Route:          *proposed,
					Generation:     1,
					PlanGeneration: 1,
					Head:           g.StartHead,
				})
			}
			f.wantWorkflows(use, want...)
			plans := f.storedItem().Plans
			if len(plans) != 1 || plans[0].WorkflowRevision != want[len(want)-1].ID ||
				plans[0].WorkflowBase != g.StartHead || plans[0].Head != "" || plans[0].Workflow != nil {
				t.Fatalf("stored plan = %+v, want binding to revision %q and granted base %s", plans, want[len(want)-1].ID, g.StartHead)
			}
		})
	}
}

// Rejects losing historical revisions, minting a revision for equal fields,
// and reusing a historical source when an older route comes back into force.
func TestRecordPlanWorkflowRevisionHistory(t *testing.T) {
	f := setup(t)
	first, changed := workflowRoute("start"), workflowRoute("restart")
	initial := Plan{Attempt: "first", Generation: 1, WorkflowBase: defaultHead, Workflow: first}
	plans := []Plan{
		initial,
		{Attempt: "changed", Generation: 2, WorkflowBase: "base-2", Workflow: changed},
		{Attempt: "equal", Generation: 3, WorkflowBase: "base-3", Workflow: workflowRoute("restart")},
		{Attempt: "null", Generation: 4, WorkflowBase: "base-4"},
		{Attempt: "restored", Generation: 5, WorkflowBase: "base-5", Workflow: first},
	}
	bindings := []string{"attempt/first", "attempt/changed", "attempt/changed", "attempt/changed", "attempt/restored"}
	var revisions []workflowRevision
	for i, plan := range plans {
		if err := RecordPlan(t.Context(), f.store, issueNumber, plan); err != nil {
			t.Fatal(err)
		}
		item := f.storedItem()
		if len(item.Plans) != i+1 || item.Plans[i].WorkflowRevision != bindings[i] ||
			item.Plans[i].WorkflowBase != plan.WorkflowBase || item.Plans[i].Workflow != nil {
			t.Fatalf("plan %d did not keep its revision and base: %+v", plan.Generation, item.Plans)
		}
		if i == 0 || bindings[i] != bindings[i-1] {
			revisions = append(revisions, workflowRevision{
				ID:             bindings[i],
				Route:          *plan.Workflow,
				Generation:     plan.Generation,
				PlanGeneration: plan.Generation,
				Head:           plan.WorkflowBase,
			})
		}
		f.wantWorkflows(workflowUse{
			Generation:     plan.Generation,
			PlanGeneration: plan.Generation,
			Head:           plan.WorkflowBase,
		}, revisions...)
	}

	before := f.storedItem()
	if err := RecordPlan(t.Context(), f.store, issueNumber, initial); err != nil {
		t.Fatal(err)
	}
	if err := RecordPlan(t.Context(), f.store, issueNumber, Plan{Generation: 6, Workflow: changed}); err == nil {
		t.Fatal("accepted a workflow with no source attempt")
	}
	if after := f.storedItem(); !reflect.DeepEqual(before, after) {
		t.Fatalf("replay or invalid replacement changed the item: before %+v, after %+v", before, after)
	}
}

// Rejects sending an author discovery through push publication or rejecting
// it for an old round-one report. Equal answers advance the use only.
func TestWorkItemWorkflowRecordsAuthorAnswers(t *testing.T) {
	for _, role := range []string{implementer, debugger} {
		t.Run(role, func(t *testing.T) {
			f := setup(t)
			f.planFirst()
			route := workflowRoute("start")
			var revision workflowRevision
			generation := int64(2)
			for range 2 {
				if role == debugger {
					for range 2 {
						g := f.grant(implementer, generation)
						f.sync(controlplane.AttemptReport{
							ID:         g.ID,
							Generation: g.Generation,
							Result:     &controlplane.AttemptResult{Outcome: measures.OutcomeFailed},
						})
						f.pass()
						f.pass()
						generation++
					}
				}
				g := f.grant(role, generation)
				if round, err := f.leases.RecordRoundFiles(t.Context(), "worker", g.ID, g.Generation, 1,
					map[string][]byte{"report.md": []byte("Earlier failed check.")}); err != nil || round != 1 {
					t.Fatalf("report upload through round %d, error %v", round, err)
				}
				// A hold stops grants but does not put an ended answer aside.
				f.repo.liveLabels = map[string]github.Attribution{issues.ActionNeededLabel: {}}
				f.finishWorkflowAnswer(g, route)
				f.pass()
				f.wantWorkflowSettlement(g, measures.SettlementApplied, measures.OutcomeDone)
				if revision.ID == "" {
					revision = workflowRevision{ID: "attempt/" + g.ID, Route: *route, Generation: generation, PlanGeneration: 1, Head: g.StartHead}
				}
				f.wantWorkflows(workflowUse{Generation: generation, PlanGeneration: 1, Head: g.StartHead}, revision)
				f.repo.liveLabels = nil
				f.pass()
				generation++
			}
			if f.repo.prCreates != 0 || len(f.repo.comments) != 1 {
				t.Fatalf("discoveries published a PR or added comments: %d PRs, %d comments", f.repo.prCreates, len(f.repo.comments))
			}
		})
	}
}

// A manual close while the attempt is out invalidates its answer even if the
// issue is still admitted and the cache has not observed the closure.
func TestWorkItemWorkflowRejectsClosedIssue(t *testing.T) {
	for _, role := range []string{planner, implementer} {
		for _, cached := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/cached-open=%t", role, cached), func(t *testing.T) {
				f := setup(t)
				f.attachWorkflowFiler()
				f.storeWorkflowDraft(21, "original", false, workflowRoute("start"))
				generation := int64(1)
				if role == implementer {
					f.planFirst()
					generation++
				} else {
					f.pass()
				}
				g := f.grant(role, generation)
				before := f.storedItem()
				comments := len(f.repo.comments)
				f.repo.state = "CLOSED"
				if cached {
					f.repo.cachedState = "OPEN"
				}
				f.finishWorkflowAnswer(g, workflowRoute("restart"))
				f.pass()
				f.wantWorkflowSettlement(g, measures.SettlementApplied, measures.OutcomeFailed)
				f.repo.state, f.repo.cachedState = "OPEN", ""
				f.pass()
				f.wantWorkflows(before.WorkflowUse, before.Workflows...)
				if plans := f.storedItem().Plans; !reflect.DeepEqual(plans, before.Plans) || len(f.repo.comments) != comments {
					t.Fatalf("closed issue accepted a plan: %+v, comments = %d, want %d", plans, len(f.repo.comments), comments)
				}
			})
		}
	}
}

// Withdrawal supersedes the plan even when it keeps the current route. A
// check gated on a non-null workflow would also publish a stale plan comment.
func TestWorkItemWorkflowRejectsNullPlanAfterWithdrawal(t *testing.T) {
	f := setup(t)
	f.attachWorkflowFiler()
	route := workflowRoute("start")
	f.storeWorkflowDraft(21, "original", false, route)
	f.pass()
	g := f.grant(planner, 1)
	f.material = fakeMaterial(false)
	f.finishWorkflowAnswer(g, nil)
	f.pass()
	f.wantWorkflowSettlement(g, measures.SettlementApplied, measures.OutcomeFailed)
	f.wantWorkflows(workflowUse{}, workflowRevision{ID: "filing/21/original", Route: *route})
	if plans := f.storedItem().Plans; len(plans) != 0 || len(f.repo.comments) != 0 {
		t.Fatalf("withdrawn plan recorded or published: %+v, %d comments", plans, len(f.repo.comments))
	}
}

// A newer plan supersedes the outstanding Planner even if the newer plan
// has no route. Comparing only workflow generations would accept the stale plan.
func TestWorkItemWorkflowRejectsSupersededPlan(t *testing.T) {
	f := setup(t)
	f.pass()
	g := f.grant(planner, 1)
	if err := RecordPlan(t.Context(), f.store, issueNumber, Plan{Generation: 2, Text: planText}); err != nil {
		t.Fatal(err)
	}
	f.finishWorkflowAnswer(g, workflowRoute("start"))
	f.pass()
	f.wantWorkflowSettlement(g, measures.SettlementApplied, measures.OutcomeFailed)
	f.wantWorkflows(workflowUse{})
	if plans := f.storedItem().Plans; len(plans) != 1 || plans[0].Generation != 2 {
		t.Fatalf("superseded result recorded a plan: %+v", plans)
	}
}

type workflowAdmission struct {
	materialSource
	read func() error
}

func (m workflowAdmission) IssueMaterial(ctx context.Context, issue int, readyLabel string) (admission.Material, error) {
	if err := m.read(); err != nil {
		return admission.Material{}, err
	}
	return m.materialSource.IssueMaterial(ctx, issue, readyLabel)
}

// A plan committed during the live reads must survive the older answer's
// write. The retry then judges the old answer against the stored new cycle.
func TestWorkItemWorkflowFencesConcurrentPlanWrite(t *testing.T) {
	f := setup(t)
	f.pass()
	g := f.grant(planner, 1)
	f.finishWorkflowAnswer(g, workflowRoute("start"))
	material := f.material
	newer := Plan{Generation: 2, Attempt: "newer", Text: planText, Workflow: workflowRoute("restart"), WorkflowBase: "newer-base"}
	f.material = workflowAdmission{
		materialSource: material,
		read: func() error {
			return RecordPlan(t.Context(), f.store, issueNumber, newer)
		},
	}
	f.pass()
	f.deliveryState(g.ID, measures.StateEnded, measures.OutcomeDone)
	f.material = material
	f.pass()
	f.wantWorkflowSettlement(g, measures.SettlementApplied, measures.OutcomeFailed)
	f.wantWorkflows(workflowUse{Generation: 2, PlanGeneration: 2, Head: newer.WorkflowBase},
		workflowRevision{ID: "attempt/newer", Route: *newer.Workflow, Generation: 2, PlanGeneration: 2, Head: newer.WorkflowBase})
	if plans := f.storedItem().Plans; len(plans) != 1 || plans[0].Attempt != newer.Attempt {
		t.Fatalf("older answer overwrote the concurrently recorded plan: %+v", plans)
	}
}

// A failed admission read is retryable and cannot be taken as either
// permission to record the result or a decision to discard it.
func TestWorkItemWorkflowRetriesSettlementRead(t *testing.T) {
	f := setup(t)
	f.pass()
	g := f.grant(planner, 1)
	route := workflowRoute("start")
	f.finishWorkflowAnswer(g, route)
	material := f.material
	unavailable := errors.New("issue material is unavailable")
	f.material = workflowAdmission{materialSource: material, read: func() error { return unavailable }}
	if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, unavailable) {
		t.Fatalf("settlement error = %v, want %v", err, unavailable)
	}
	f.deliveryState(g.ID, measures.StateEnded, measures.OutcomeDone)
	f.wantWorkflows(workflowUse{})
	if plans := f.storedItem().Plans; len(plans) != 0 {
		t.Fatalf("failed admission read recorded a plan: %+v", plans)
	}
	f.material = material
	f.pass()
	f.wantWorkflowSettlement(g, measures.SettlementApplied, measures.OutcomeDone)
	f.wantWorkflows(workflowUse{Generation: 1, PlanGeneration: 1, Head: g.StartHead},
		workflowRevision{ID: "attempt/" + g.ID, Route: *route, Generation: 1, PlanGeneration: 1, Head: g.StartHead})
}

// An author given a PR head cannot cover a different head or fall back to
// a default-based grant when that PR closes.
func TestWorkItemWorkflowRejectsStaleAuthorHead(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(fmt.Sprintf("pr-closed=%t", closed), func(t *testing.T) {
			f := setup(t)
			f.planFirst()
			f.repo.prs = []github.PR{{Number: 42, HeadOID: deliveryHead, State: "OPEN", Author: github.Actor{ID: botAccount}}}
			if err := RecordReview(t.Context(), f.store, issueNumber, Review{Generation: 1, Head: deliveryHead, Verdict: review.Changes, Risky: true}); err != nil {
				t.Fatal(err)
			}
			f.pass()
			g := f.grant(implementer, 2)
			if g.StartHead != deliveryHead {
				t.Fatalf("author granted %q, want PR head %q", g.StartHead, deliveryHead)
			}
			before := f.storedItem()
			if closed {
				f.repo.prs[0].State = "CLOSED"
			} else {
				f.repo.prs[0].HeadOID = "moved-pr-head"
			}
			f.finishWorkflowAnswer(g, workflowRoute("start"))
			f.pass()
			f.wantWorkflowSettlement(g, measures.SettlementApplied, measures.OutcomeFailed)
			f.wantWorkflows(before.WorkflowUse, before.Workflows...)
			if plans := f.storedItem().Plans; !reflect.DeepEqual(plans, before.Plans) {
				t.Fatalf("stale author changed plans: %+v", plans)
			}
		})
	}
}

// An expired writer can report a valid discovery but its lease cannot
// authorize a workflow mutation.
func TestWorkItemWorkflowIgnoresFencedAuthor(t *testing.T) {
	f := setup(t)
	f.planFirst()
	g := f.grant(implementer, 2)
	before := f.storedItem()
	f.now = f.now.Add(g.TimeLeft + time.Second)
	f.finishWorkflowAnswer(g, workflowRoute("start"))
	f.pass()
	f.wantWorkflowSettlement(g, measures.SettlementFenced, measures.OutcomeDone)
	f.wantWorkflows(before.WorkflowUse, before.Workflows...)
	if plans := f.storedItem().Plans; !reflect.DeepEqual(plans, before.Plans) {
		t.Fatalf("fenced author changed plans: %+v", plans)
	}
}

// Advancing the default branch preserves the granted base of a valid answer.
func TestWorkItemWorkflowKeepsGrantedDefaultHead(t *testing.T) {
	for _, role := range []string{planner, implementer} {
		t.Run(role, func(t *testing.T) {
			f := setup(t)
			generation := int64(1)
			if role == implementer {
				f.planFirst()
				generation++
			} else {
				f.pass()
			}
			g := f.grant(role, generation)
			if err := f.store.RecordTarget([]byte(fixtureTarget), "moved-default-head"); err != nil {
				t.Fatal(err)
			}
			route := workflowRoute("start")
			f.finishWorkflowAnswer(g, route)
			f.pass()
			f.wantWorkflowSettlement(g, measures.SettlementApplied, measures.OutcomeDone)
			f.wantWorkflows(workflowUse{Generation: generation, PlanGeneration: 1, Head: g.StartHead},
				workflowRevision{ID: "attempt/" + g.ID, Route: *route, Generation: generation, PlanGeneration: 1, Head: g.StartHead})
		})
	}
}

// A crash between the WorkItem write and attempt settlement must preserve
// the accepted decision even if a live or cached read now sees a closed issue.
func TestWorkItemWorkflowReplaysAcceptedAnswerAfterClosure(t *testing.T) {
	for _, role := range []string{planner, implementer} {
		t.Run(role, func(t *testing.T) {
			f := setup(t)
			generation := int64(1)
			if role == implementer {
				f.planFirst()
				generation++
			} else {
				f.pass()
			}
			g := f.grant(role, generation)
			route := workflowRoute("start")
			f.finishWorkflowAnswer(g, route)
			f.deliveryState(g.ID, measures.StateEnded, measures.OutcomeDone)
			a, err := f.store.Attempt(t.Context(), g.ID)
			if err != nil {
				t.Fatal(err)
			}
			if role == planner {
				plan, err := f.readPlan(t.Context(), a)
				if err != nil {
					t.Fatal(err)
				}
				if err := RecordPlan(t.Context(), f.store, issueNumber, plan); err != nil {
					t.Fatal(err)
				}
			} else if err := f.recordWorkflowAnswer(t.Context(), issueNumber, Facts{}, a); err != nil {
				t.Fatal(err)
			}
			f.restart()
			f.repo.state = "CLOSED"
			f.pass()
			f.wantWorkflowSettlement(g, measures.SettlementApplied, measures.OutcomeDone)
			f.wantWorkflows(workflowUse{Generation: generation, PlanGeneration: 1, Head: g.StartHead},
				workflowRevision{ID: "attempt/" + g.ID, Route: *route, Generation: generation, PlanGeneration: 1, Head: g.StartHead})
			if plans := f.storedItem().Plans; len(plans) != 1 {
				t.Fatalf("recorded plan replay advanced history: %+v", plans)
			}
		})
	}
}
