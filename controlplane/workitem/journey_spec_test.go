package workitem

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/roles/rolestest"
)

const (
	plannedJourney   = `{"goal":"Use the parser","nodes":"1","config":"One node","before":"A file exists","steps":["Parse input"],"expect":["Input is accepted"],"try":["Repeat parsing","Parse empty input"],"mode":"full"}`
	deliveredJourney = `{"goal":"Recover a parser","nodes":"2","config":"Two nodes","before":null,"steps":[],"expect":["Both nodes recover"],"try":["Restart both nodes","Repeat recovery"],"mode":"exploratory"}`
)

func withJourney(result, spec string) string {
	return strings.Replace(result, `"journey":null`, `"journey":`+spec, 1)
}

func (f *fixture) storedItem() itemRecord {
	f.t.Helper()
	row, err := f.store.Get(f.t.Context(), f.key)
	if err != nil {
		f.t.Fatal(err)
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		f.t.Fatal(err)
	}
	return item
}

func (f *fixture) requireJourney(generation int64, spec string) {
	f.t.Helper()
	var expected roles.JourneySpec
	if err := json.Unmarshal([]byte(spec), &expected); err != nil {
		f.t.Fatal(err)
	}
	got := f.storedItem().Journey
	if got == nil || got.Generation != generation || !reflect.DeepEqual(got.Spec, expected) {
		f.t.Fatalf("journey selection = %+v, want generation %d and %+v", got, generation, expected)
	}
}

// Reject merging fields from two specs, clearing the spec on a null
// delivery result, and retaining a spec from a superseded plan cycle.
func TestJourneySpecSelection(t *testing.T) {
	f := setup(t, journeyLabels)
	f.repo.liveLabels = map[string]github.Attribution{"workflow": {}}
	f.pass()
	plan := f.grant(planner, 1)
	f.uploadPlan(plan, planText)
	f.sync(controlplane.AttemptReport{ID: plan.ID, Generation: 1, Result: harnessResult(t, withJourney(planResult, plannedJourney))})
	f.pass()
	f.requireJourney(1, plannedJourney)
	f.pass()
	author := f.grant(implementer, 2)
	if !strings.Contains(author.Brief, "A file exists") {
		t.Fatalf("author brief lacks the plan's spec: %s", author.Brief)
	}
	// The fixture's delivery helper provides an accepted passing push.
	if _, err := f.store.ExpireAttempt(t.Context(), author.ID); err != nil {
		t.Fatal(err)
	}
	result := implementerResult(deliverySummary, deliveryRisk)
	f.endDelivery(implementer, withJourney(result, deliveredJourney), controlplane.PushMoved)
	f.pass()
	f.requireJourney(3, deliveredJourney)
	f.endDelivery(implementer, result, controlplane.PushMoved)
	f.pass()
	f.requireJourney(3, deliveredJourney)

	// A new null plan clears the cycle, even if the delivery still has a head.
	replan, err := f.store.GrantAttempt(t.Context(), controlplane.Grant{
		Runner:   "worker",
		Grace:    time.Hour,
		WorkItem: f.key.ID,
		Role:     planner,
	})
	if err != nil {
		t.Fatal(err)
	}
	reportPlan(f, controlplane.LeaseGrant{ID: replan.ID, Generation: replan.Generation}, planText)
	f.pass()
	if got := f.storedItem().Journey; got != nil {
		t.Fatalf("new plan retained old spec: %+v", got)
	}
	// A replay of a previous accepted delivery cannot undo that reset.
	if err := recordItemResult(t.Context(), f.store, issueNumber, "stale-delivery", func(item *itemRecord) error {
		var spec roles.JourneySpec
		if err := json.Unmarshal([]byte(deliveredJourney), &spec); err != nil {
			t.Fatal(err)
		}
		item.selectJourney(3, deliveryHead, &spec)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := f.storedItem().Journey; got != nil {
		t.Fatalf("stale delivery restored old spec: %+v", got)
	}
}

// A delivery can supply a spec without a plan. A fenced writer that already
// pushed cannot replace it.
func TestJourneySpecWithoutPlan(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	result := implementerResult(deliverySummary, deliveryRisk)
	f.endDelivery(implementer, withJourney(result, plannedJourney), controlplane.PushMoved)
	f.pass()
	f.requireJourney(1, plannedJourney)
	id := f.pushDelivery(controlplane.Grant{Role: implementer}, controlplane.PushMoved)
	if expired, err := f.store.ExpireAttempt(ctx, id); !expired || err != nil {
		t.Fatalf("expire attempt = %t, %v", expired, err)
	}
	attempt, err := f.store.Attempt(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	f.sync(controlplane.AttemptReport{ID: id, Generation: attempt.Generation, Result: harnessResult(t, withJourney(result, deliveredJourney))})
	f.pass()
	attempt, err = f.store.Attempt(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if attempt.State != measures.StateSettled || attempt.Settlement != measures.SettlementFenced {
		t.Fatalf("attempt state and settlement = %s/%s, want settled/fenced", attempt.State, attempt.Settlement)
	}
	pushes, err := f.store.Pushes(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(pushes) != 1 || pushes[0].Kind != controlplane.PushPassing || pushes[0].Outcome != controlplane.PushMoved || pushes[0].Commit != deliveryHead {
		t.Fatalf("pushes = %+v, want one moved passing push at %s", pushes, deliveryHead)
	}
	f.requireJourney(1, plannedJourney)
}

func (f *fixture) markedHead(merged bool) {
	state := "OPEN"
	if merged {
		state, f.repo.state = "MERGED", "CLOSED"
	}
	f.repo.prs = []github.PR{{Number: 42, State: state, HeadOID: deliveryHead, Labels: []string{"workflow"}, Author: github.Actor{ID: botAccount}}}
}

func reportJourney(f *fixture, grant controlplane.LeaseGrant) {
	f.sync(controlplane.AttemptReport{
		ID:         grant.ID,
		Generation: grant.Generation,
		Result: harnessResult(f.t, rolestest.Planner(map[string]any{
			"status":  "journey",
			"steps":   nil,
			"risk":    nil,
			"journey": json.RawMessage(deliveredJourney),
		})),
	})
}

// A stored plan from before journey selection was recorded still carries a
// valid result. The next author must receive its spec without another plan.
func TestJourneySpecRecoversAcceptedPlan(t *testing.T) {
	f := setup(t, journeyLabels)
	f.repo.liveLabels = map[string]github.Attribution{"workflow": {}}
	f.pass()
	grant := f.grant(planner, 1)
	f.uploadPlan(grant, planText)
	f.sync(controlplane.AttemptReport{
		ID:         grant.ID,
		Generation: grant.Generation,
		Result:     harnessResult(t, withJourney(planResult, plannedJourney)),
	})
	// Persist the plan and accepted attempt as the older controller did.
	if err := RecordPlan(t.Context(), f.store, issueNumber, Plan{
		Generation: grant.Generation,
		Attempt:    grant.ID,
		Text:       planText,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SettleApplied(t.Context(), grant.ID); err != nil {
		t.Fatal(err)
	}
	if f.storedItem().Journey != nil {
		t.Fatal("fixture already has a selected journey")
	}
	restartPlanController(f)
	f.pass()
	f.requireJourney(1, plannedJourney)
	author := f.grant(implementer, 2)
	if !strings.Contains(author.Brief, "A file exists") {
		t.Fatalf("author brief lacks the recovered spec: %s", author.Brief)
	}
}

// Reject revalidating an accepted delivery against a newer result schema,
// recovering failed or unaccepted deliveries, clearing on null, or selecting
// from a superseded plan cycle.
func TestJourneySpecRecoversAcceptedDeliveries(t *testing.T) {
	// Accepted before decisions became a required implementer result field.
	const result = `{"status":"done","commit":{"subject":"Fix the parser","body":"Explain the parser fix."},"summary":"Reuse the registry parser.","risks":["Registry inputs may differ."],"follow_ups":[],"need":null,"met":null,"workflow":null,"journey":null}`
	for _, replan := range []bool{false, true} {
		name := "current-cycle"
		if replan {
			name = "superseded-cycle"
		}
		t.Run(name, func(t *testing.T) {
			f := setup(t, journeyLabels)
			accepted := func(document string, push controlplane.PushOutcome) string {
				t.Helper()
				id := f.endDelivery(implementer, document, push)
				if _, err := f.store.SettleApplied(t.Context(), id); err != nil {
					t.Fatal(err)
				}
				return id
			}
			accepted(withJourney(result, plannedJourney), controlplane.PushMoved)
			accepted(withJourney(result, deliveredJourney), controlplane.PushMoved)
			accepted(result, controlplane.PushMoved)
			noPush, err := f.store.GrantAttempt(t.Context(), controlplane.Grant{
				Runner:       "worker",
				Grace:        time.Hour,
				WorkItem:     f.key.ID,
				Role:         implementer,
				WritesBranch: true,
				Branch:       Branch(issueNumber),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, apply, err := f.store.EndAttempt(t.Context(), noPush.ID, *harnessResult(t, withJourney(result, plannedJourney))); err != nil || !apply {
				t.Fatalf("end no-push attempt = %t, %v", apply, err)
			}
			if _, err := f.store.SettleApplied(t.Context(), noPush.ID); err != nil {
				t.Fatal(err)
			}
			failed := f.endDelivery(implementer, withJourney(result, plannedJourney), controlplane.PushMoved)
			if _, err := f.store.SettleFailed(t.Context(), failed); err != nil {
				t.Fatal(err)
			}
			if replan {
				grant, err := f.store.GrantAttempt(t.Context(), controlplane.Grant{
					Runner:   "worker",
					Grace:    time.Hour,
					WorkItem: f.key.ID,
					Role:     planner,
				})
				if err != nil {
					t.Fatal(err)
				}
				reportPlan(f, controlplane.LeaseGrant{ID: grant.ID, Generation: grant.Generation}, planText)
				f.pass()
			}
			f.markedHead(true)
			restartPlanController(f)
			f.pass()
			f.phase(Done)
			if replan {
				if f.storedItem().Journey != nil {
					t.Fatal("recovered a superseded spec")
				}
				f.grant(planner, 7)
				return
			}
			f.requireJourney(2, deliveredJourney)
			item := f.storedItem()
			if item.Journey.SourceHead != deliveryHead || item.JourneyRequest != nil {
				t.Fatalf("recovered selection = %+v, request = %+v", item.Journey, item.JourneyRequest)
			}
			restartPlanController(f)
			f.pass()
			f.noGrant()
			f.requireAttempts(5)
		})
	}
}

// Reject repeated PR reads after closure without a merge, including when an
// older closed record needs one live pass to record that no merge exists.
func TestClosedMarkedItemStopsPollingWithoutMerge(t *testing.T) {
	for _, tc := range []struct {
		name    string
		missing bool
		legacy  bool
	}{
		{name: "closed PR"},
		{name: "missing PR", missing: true},
		{name: "legacy without configured labels", legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, journeyLabels)
			f.markedHead(false)
			f.repo.prs[0].State = "CLOSED"
			f.repo.state = "CLOSED"
			f.repo.liveLabels = map[string]github.Attribution{"workflow": {}}
			f.repo.hideBranchPRs = tc.missing
			f.pass()
			row, item := f.phase(Done)
			if !item.ClosedObserved || !item.JourneyRequired || item.Journey != nil {
				t.Fatalf("expected a closed marked item without a spec, got %+v", item)
			}
			wantReads := 0
			if tc.legacy {
				item.ClosedMergedPR = nil
				if err := f.saveItemProgress(t.Context(), f.key, &row, item); err != nil {
					t.Fatal(err)
				}
				// The recorded mark survives removing the label configuration.
				if err := f.store.RecordTarget([]byte(fixtureTarget), deliveryHead); err != nil {
					t.Fatal(err)
				}
				f.repo.hideBranchPRs = true
				wantReads = 1
			}
			f.repo.prReads = 0
			f.pass()
			f.pass()
			if f.repo.prReads != wantReads {
				t.Fatalf("live PR reads after closure = %d, want %d", f.repo.prReads, wantReads)
			}
			f.noGrant()
		})
	}
}

// A PR can establish a new requirement after closure has already been
// checkpointed, even if the closed issue's cached snapshot was evicted.
func TestJourneySpecRequestAfterLateMergedPRMark(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "recorded-merge"
		if legacy {
			name = "older-closed-record"
		}
		t.Run(name, func(t *testing.T) {
			f := setup(t, journeyLabels)
			f.markedHead(true)
			f.repo.prs[0].Labels = nil
			f.pass()
			f.pass()
			row, item := f.phase(Done)
			if !item.ClosedObserved || item.JourneyRequired {
				t.Fatalf("unmarked merged change = %+v", item)
			}
			f.noGrant()
			if legacy {
				item.ClosedMergedPR = nil
				if err := f.saveItemProgress(t.Context(), f.key, &row, item); err != nil {
					t.Fatal(err)
				}
			}
			f.repo.cacheMissing = true
			restartPlanController(f)
			f.repo.prs[0].Labels = []string{"workflow"}
			f.pass()
			f.phase(Done)
			grant := f.grant(planner, 1)
			if grant.StartHead != deliveryHead {
				t.Fatalf("late mark request head = %q", grant.StartHead)
			}
			prReads := f.repo.prReads
			reportJourney(f, grant)
			f.pass()
			if f.repo.prReads <= prReads {
				t.Fatal("stopped reading the merged PR while its spec was outstanding")
			}
			f.requireJourney(1, deliveredJourney)
			if f.repo.state != "CLOSED" || f.repo.closes != 0 {
				t.Fatalf("late mark changed issue closure: %s, %d closes", f.repo.state, f.repo.closes)
			}
			f.pass()
			f.noGrant()
			f.requireAttempts(1)
		})
	}
}

// Reject invalidating on every merged pass, or only on the first close
// observation when the merge becomes visible after that observation.
func TestMergedJourneySpecWaitDoesNotRepeatIssueInvalidation(t *testing.T) {
	f := setup(t, journeyLabels)
	f.repo.liveLabels = map[string]github.Attribution{"workflow": {}}
	f.repo.state = "CLOSED"
	f.pass()
	_, item := f.phase(Done)
	if !item.ClosedObserved || f.repo.invalidations == 0 {
		t.Fatalf("first close observation = %v with %d invalidations", item.ClosedObserved, f.repo.invalidations)
	}

	// Discover the merge after observing the close, with a stale OPEN in
	// the cache. Recording the merge's close checkpoint must clear it.
	f.markedHead(true)
	f.repo.cachedState = "OPEN"
	f.pass()
	_, item = f.phase(Done)
	if !item.ClosedObserved || !item.JourneyRequired || item.Journey != nil || item.JourneyRequest == nil {
		t.Fatalf("expected a closed item awaiting a journey spec, got %+v", item)
	}
	if f.repo.cachedState != "" {
		t.Fatalf("close checkpoint left cached issue state %q", f.repo.cachedState)
	}

	invalidations := f.repo.invalidations
	for range 2 {
		f.pass()
	}
	f.grant(planner, 1)
	for range 2 {
		f.pass()
	}
	if f.repo.invalidations != invalidations {
		t.Fatalf("issue invalidations increased from %d to %d while awaiting a spec", invalidations, f.repo.invalidations)
	}
}

// Reject requesting another implementation plan or losing the outstanding
// request at closure or restart. A read-only request cannot change PR text.
func TestJourneySpecRequest(t *testing.T) {
	for _, merged := range []bool{false, true} {
		name, phase := "open", WaitChecks
		if merged {
			name, phase = "merged", Done
		}
		t.Run(name, func(t *testing.T) {
			f := setup(t, journeyLabels)
			f.markedHead(merged)
			f.pass()
			before, item := f.phase(phase)
			if item.JourneyRequest == nil || item.JourneyRequest.Head != deliveryHead {
				t.Fatalf("missing request: %+v", item.JourneyRequest)
			}
			restartPlanController(f)
			prReads := f.repo.prReads
			f.pass()
			if merged && f.repo.prReads <= prReads {
				t.Fatal("stopped reading the merged PR while its spec was outstanding")
			}
			after, _ := f.phase(phase)
			if before.Revision != after.Revision {
				t.Fatal("repeat created a new request")
			}
			grant := f.grant(planner, 1)
			a, err := f.store.Attempt(t.Context(), grant.ID)
			if err != nil || a.WritesBranch || a.JourneyRequestGeneration == 0 || grant.StartHead != deliveryHead ||
				len(grant.Slots) != 1 || grant.Slots["agent"] != 1 || !strings.Contains(grant.Brief, "Return status journey") {
				t.Fatalf("spec request grant = %+v, attempt = %+v, error = %v", grant, a, err)
			}
			restartPlanController(f)
			f.pass()
			f.phase(phase)
			f.noGrant()
			// Merge and close while a spec request is in flight.
			f.repo.prs[0].State, f.repo.state = "MERGED", "CLOSED"
			f.pass()
			f.phase(Done)
			reportJourney(f, grant)
			f.pass()
			f.requireJourney(1, deliveredJourney)
			if item := f.storedItem(); item.Journey.SourceHead != deliveryHead || item.JourneyRequest != nil {
				t.Fatalf("completed spec request lacks its source head or remains pending: %+v", item)
			}
			restartPlanController(f)
			f.pass()
			f.phase(Done)
			f.noGrant()
			f.requireAttempts(1)
			if item := f.storedItem(); len(item.Plans) != 0 || len(f.repo.comments) != 0 || len(f.repo.writes) != 0 {
				t.Fatalf("spec request changed delivery: %+v, %v", item.Plans, f.repo.writes)
			}
		})
	}
}

// Reject accepting an ordinary plan from a spec-only lease, a result for
// a previous head, or bypassing the normal typed-need triage.
func TestJourneySpecRequestRejectsOtherResults(t *testing.T) {
	for _, name := range []string{"plan", "stale", "fenced", "stop"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, journeyLabels)
			f.markedHead(true)
			f.pass()
			grant := f.grant(planner, 1)
			switch name {
			case "plan":
				f.uploadPlan(grant, planText)
				f.sync(controlplane.AttemptReport{ID: grant.ID, Generation: 1, Result: harnessResult(t, withJourney(planResult, plannedJourney))})
			case "stale":
				f.repo.prs[0].HeadOID = defaultHead
				reportJourney(f, grant)
			case "fenced":
				if _, err := f.store.ExpireAttempt(t.Context(), grant.ID); err != nil {
					t.Fatal(err)
				}
				reportJourney(f, grant)
			case "stop":
				f.sync(reportStop(t, grant, "design", ""))
			}
			f.pass()
			if item := f.storedItem(); item.Journey != nil || len(item.Plans) != 0 {
				t.Fatalf("invalid result supplied plan or spec: %+v", item)
			}
			if name != "fenced" {
				f.noGrant()
			}
			restartPlanController(f)
			f.pass()
			f.phase(Done)
			if name == "stop" {
				triage := f.grant(triager, 2)
				if !strings.Contains(triage.Brief, stopMissing) {
					t.Fatalf("triage brief misses the need: %s", triage.Brief)
				}
				f.pass()
				f.noGrant()
			} else {
				retry := f.grant(planner, 2)
				reportJourney(f, retry)
				f.pass()
				f.requireJourney(2, deliveredJourney)
			}
		})
	}
}

// Reject leaving an outstanding journey spec waiting on a split that its
// recorded grant forbids. Releasing the refusal must let the planner resume.
func TestJourneySpecRequestRefusesUnofferedSplit(t *testing.T) {
	f := setup(t, journeyLabels)
	gh := f.setupStopHolds()
	f.markedHead(true)
	origin := filing.IssueOrigin{Key: "90/part", FilingOrigin: issues.FilingOrigin{Generation: 1, SplitDepth: 2}}
	f.repo.issueAuthor = github.Actor{ID: botAccount}
	f.repo.issueBody = "Deliver the terminal part.\n\n" + origin.Marker()
	f.pass()
	plan := f.grant(planner, 1)
	f.sync(reportStop(t, plan, "design", ""))
	f.pass()
	f.pass()
	triage := f.grant(triager, 2)
	if strings.Contains(triage.Brief, "`split`") {
		t.Fatalf("terminal origin received a split offer: %s", triage.Brief)
	}
	f.reportTriage(triage, fmt.Sprintf(twoPartSplit, "null"))
	f.restart()
	for range 6 {
		f.pass()
		f.phase(Done)
		f.noGrant()
	}
	f.requireStopHold(gh, "split depth 2 does not permit division", "ordinary slots used 1/2")
	if item := f.storedItem(); item.JourneyRequest == nil || item.Journey != nil {
		t.Fatalf("unexpected journey state after refusal: %+v", item)
	}

	gh.labels = nil
	f.now = f.now.Add(time.Second)
	f.pass()
	f.pass()
	reportJourney(f, f.grant(planner, 3))
	f.pass()
	f.requireJourney(3, deliveredJourney)
}

// A late-mark request must leave the existing plan, risks, and merge
// readiness alone, including while its agent turn is outstanding.
func TestJourneySpecRequestPreservesDelivery(t *testing.T) {
	f := setup(t, journeyLabels)
	f.pass()
	plan := f.grant(planner, 1)
	reportPlan(f, plan, planText)
	f.pass()
	f.markedHead(false)
	f.pass()
	before := f.storedItem().Plans
	grant := f.grant(planner, 2)
	f.pass()
	item := f.storedItem()
	cfg, _, _ := f.store.Target()
	facts, err := f.observe(t.Context(), f.key, item, cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	facts.ChecksPassed = true
	facts.Reviews = []Review{{Generation: 1, Head: deliveryHead, Verdict: review.Approve, Risky: true}}
	if pr, head := readyHead(facts); pr != 42 || head != deliveryHead {
		t.Fatalf("spec request blocked merge readiness: %d %q", pr, head)
	}
	reportJourney(f, grant)
	f.pass()
	f.deliveryState(grant.ID, measures.StateSettled, measures.OutcomeDone)
	f.requireJourney(2, deliveredJourney)
	if got := f.storedItem().Plans; !reflect.DeepEqual(got, before) {
		t.Fatalf("spec-only planner changed plan or risk: %+v -> %+v", before, got)
	}
}

// A stored answer survives a crash before its attempt's settlement, even
// when normal observation of the now-closed change has stopped.
func TestJourneySpecRequestReplaysSelection(t *testing.T) {
	f := setup(t, journeyLabels)
	f.markedHead(true)
	f.pass()
	grant := f.grant(planner, 1)
	reportJourney(f, grant)
	attempt, err := f.store.Attempt(t.Context(), grant.ID)
	if err != nil {
		t.Fatal(err)
	}
	pr := &PRFact{Number: 42, Head: deliveryHead, Merged: true}
	if err := f.settleJourneySpec(t.Context(), f.key, pr, attempt); err != nil {
		t.Fatal(err)
	}
	f.requireJourney(1, deliveredJourney)
	restartPlanController(f)
	f.pass()
	f.deliveryState(grant.ID, measures.StateSettled, measures.OutcomeDone)
	f.requireJourney(1, deliveredJourney)
	f.noGrant()
}

func TestJourneySpecRequestMaintainerStop(t *testing.T) {
	f := setup(t, journeyLabels)
	gh := f.setupStopHolds()
	f.markedHead(true)
	f.pass()
	grant := f.grant(planner, 1)
	f.sync(reportStop(t, grant, "maintainer", ""))
	f.pass()
	for range 6 {
		f.pass()
		f.phase(Done)
		f.noGrant()
	}
	f.requireStopHold(gh, stopMissing, "Grant the fixture access.")
	f.requireAttempts(1)
	if f.storedItem().Journey != nil {
		t.Fatal("maintainer stop supplied a journey")
	}
}

// Reject waiting on ordinary application when a journey triager picked an
// action its grant omitted. Journey routing must send the original stop to a hold.
func TestJourneySpecTriageRefusesUnofferedSplit(t *testing.T) {
	stop := workStop{attempt: controlplane.AttemptRecord{ID: "planner", Generation: 1}, phase: ToTriage}
	input := &controlplane.TriageInput{Stop: "planner", ScopeChoices: []string{}}
	f := Facts{
		journeyRequestGeneration: 1,
		Attempts: []controlplane.AttemptRecord{{
			Grant:      controlplane.Grant{Role: triager, JourneyRequestGeneration: 1, Triage: input},
			Generation: 2,
		}},
		triageDecisions: []triageDecision{{
			Generation:               2,
			JourneyRequestGeneration: 1,
			Input:                    input,
			Result:                   json.RawMessage(`{"action":"split"}`),
		}},
	}
	got := f.resolveStop(stop, 1)
	if got.phase != WaitMaintainer || got.cause() != "planner" || got.holdReason != "Triage choice `split` was not offered in the grant." {
		t.Fatalf("journey stop = %+v, want a hold on the planner stop for the unoffered split", got)
	}
}

func TestJourneySpecRequestMaintainerStopRelease(t *testing.T) {
	for _, tc := range []struct {
		name      string
		labelsErr error
	}{
		{name: "Released"},
		{name: "LabelReadError", labelsErr: errors.New("cannot read hold labels")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, journeyLabels)
			gh := f.setupStopHolds()
			f.markedHead(true)
			f.pass()
			grant := f.grant(planner, 1)
			f.sync(reportStop(t, grant, "maintainer", ""))
			for range 7 {
				f.pass()
			}
			f.requireStopHold(gh, stopMissing, "Grant the fixture access.")

			item := f.storedItem()
			cfg, _, _ := f.store.Target()
			before := f.repo.invalidations
			gh.labels = nil
			gh.labelsErr = tc.labelsErr
			f.now = f.now.Add(2 * time.Minute)
			facts, err := f.observe(t.Context(), f.key, item, cfg, false)
			if err != nil {
				t.Fatal(err)
			}
			// Ordinary reconciliation also polls recorded stop holds. Step the
			// journey request alone to verify its own release handling.
			_, err = f.requestJourneySpec(t.Context(), f.key, item, facts, cfg.Work.ReadyLabel)
			if !errors.Is(err, tc.labelsErr) {
				t.Fatalf("hold poll error = %v, want %v", err, tc.labelsErr)
			}
			if tc.labelsErr == nil {
				if f.repo.invalidations <= before {
					t.Fatalf("issue invalidations = %d, want more than %d after release", f.repo.invalidations, before)
				}
				return
			}
			if f.repo.invalidations != before {
				t.Fatalf("issue invalidations = %d, want %d after a label read error", f.repo.invalidations, before)
			}
		})
	}
}

func TestJourneySpecRequestRequiresMark(t *testing.T) {
	f := setup(t, journeyLabels)
	f.markedHead(false)
	f.repo.prs[0].Labels = nil
	f.pass()
	f.noGrant()
	if f.storedItem().JourneyRequest != nil {
		t.Fatal("unmarked head received a spec request")
	}
}
