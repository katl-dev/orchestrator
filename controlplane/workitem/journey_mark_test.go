package workitem

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
)

const journeyLabels = `user_facing = ["workflow", "interface"]`

// Reject waiting for a pull request to record an issue mark, losing it on
// label removal, or dispatching either authoring role without the stored fact.
func TestJourneyMarkInAuthorBriefs(t *testing.T) {
	for _, marked := range []bool{false, true} {
		name := "unmarked"
		want := "No journey is required."
		if marked {
			name = "marked"
			want = "A journey is required."
		}
		t.Run(name, func(t *testing.T) {
			f := setup(t, journeyLabels)
			f.repo.liveLabels = map[string]github.Attribution{"journey-pass": {}}
			if marked {
				f.repo.liveLabels["INTERFACE"] = github.Attribution{}
			}
			f.pass()
			before, item := f.phase(ToPlan)
			if item.JourneyRequired != marked {
				t.Fatalf("journey requirement = %t, want %t", item.JourneyRequired, marked)
			}
			f.repo.liveLabels = nil
			restartPlanController(f)
			f.pass()
			after, _ := f.phase(ToPlan)
			if after.Revision != before.Revision {
				t.Fatalf("repeat observation advanced revision from %d to %d", before.Revision, after.Revision)
			}
			plan := f.grant(planner, 1)
			if !strings.Contains(plan.Brief, want) {
				t.Fatalf("planner brief = %q, want %q", plan.Brief, want)
			}
			reportPlan(f, plan, planText)
			f.pass()
			f.pass()
			author := f.grant(implementer, 2)
			if !strings.Contains(author.Brief, want) {
				t.Fatalf("implementer brief = %q, want %q", author.Brief, want)
			}
		})
	}
}

// Reject reading only the issue or only the initial delivery, matching only
// the preferred spelling, or clearing the requirement when the PR changes.
func TestJourneyMarkOnPullRequest(t *testing.T) {
	for _, initial := range []bool{false, true} {
		name := "later"
		if initial {
			name = "initial"
		}
		t.Run(name, func(t *testing.T) {
			f := setup(t, journeyLabels)
			pr := github.PR{Number: 42, State: "OPEN", HeadOID: deliveryHead, Labels: []string{"other", "journey-pass"}}
			if initial {
				pr.Labels = append(pr.Labels, "INTERFACE")
			}
			f.repo.prs = []github.PR{pr}
			f.pass()
			_, item := f.phase(WaitChecks)
			if item.JourneyRequired != initial {
				t.Fatalf("journey requirement = %t, want %t", item.JourneyRequired, initial)
			}
			if len(f.repo.writes) != 0 {
				t.Fatalf("unexpected label writes %v", f.repo.writes)
			}
			f.repo.prs[0].Labels = []string{"other", "WORKFLOW"}
			f.repo.beforeEnsureLabel = func(label string) { t.Fatalf("attempted unnecessary label write %q", label) }
			f.pass()
			before, item := f.phase(WaitChecks)
			if !item.JourneyRequired {
				t.Fatal("pull request mark did not record the requirement")
			}
			f.pass()
			after, _ := f.phase(WaitChecks)
			if before.Revision != after.Revision {
				t.Fatal("repeat changed the stored requirement")
			}
			f.repo.beforeEnsureLabel = nil
			f.repo.prs[0].Labels = []string{"other"}
			f.repo.prs[0].HeadOID = defaultHead
			restartPlanController(f)
			f.pass()
			_, item = f.phase(WaitChecks)
			if !item.JourneyRequired || !slices.Equal(f.repo.prs[0].Labels, []string{"other", "workflow"}) {
				t.Fatalf("new head requirement = %t, labels = %v", item.JourneyRequired, f.repo.prs[0].Labels)
			}
			f.repo.prs[0].Labels = nil
			f.repo.prs[0].State = "MERGED"
			f.repo.state = "CLOSED"
			f.pass()
			f.pass()
			_, item = f.phase(Done)
			if !item.JourneyRequired {
				t.Fatal("merge erased the journey requirement")
			}
			if !slices.Equal(f.repo.prs[0].Labels, []string{"workflow"}) {
				t.Fatalf("merged PR labels = %v", f.repo.prs[0].Labels)
			}
		})
	}
}

// Reject copying the mark before the create's CI labels are settled, or
// retrying a label write without first observing the result of the last one.
func TestJourneyMarkCopiedAfterGateLabels(t *testing.T) {
	f := setup(t)
	config := strings.ReplaceAll(gateTargetWithPaths, "release/*", "trunk")
	config = strings.Replace(config, "[gates.vm]", journeyLabels+"\n[gates.vm]", 1)
	if err := f.store.RecordTarget([]byte(config), defaultHead); err != nil {
		t.Fatal(err)
	}
	f.repo.liveLabels = map[string]github.Attribution{"interface": {}}
	f.repo.changedPaths = github.ChangedPaths{Paths: []string{"nodes/disk.nix"}}
	f.repo.afterCreatePullRequest = func() { f.repo.prs[0].Labels = []string{"other"} }
	id := f.endDelivery(implementer, implementerResult(deliverySummary, deliveryRisk), controlplane.PushMoved)
	failure := errors.New("lost response")
	f.repo.labelErr = failure
	if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, failure) {
		t.Fatalf("initial gate error = %v", err)
	}
	_, item := f.phase(AtWork)
	if !item.JourneyRequired || !slices.Equal(f.repo.writes, []string{"create"}) {
		t.Fatalf("requirement = %t, writes = %v", item.JourneyRequired, f.repo.writes)
	}
	f.repo.labelErr = nil
	restartPlanController(f)
	f.pass()
	f.deliveryState(id, measures.StateSettled, measures.OutcomeDone)
	f.repo.beforeEnsureLabel = func(label string) {
		_, item := f.phase(AtWork)
		if label != "workflow" || !item.JourneyRequired {
			t.Fatalf("label %q sent with requirement %t", label, item.JourneyRequired)
		}
	}
	f.repo.labelErr, f.repo.landLabelOnError = failure, true
	if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, failure) {
		t.Fatalf("journey label error = %v", err)
	}
	f.repo.beforeEnsureLabel = func(label string) { t.Fatalf("attempted repeated label write %q", label) }
	f.repo.labelErr = nil
	restartPlanController(f)
	f.pass()
	if !slices.Equal(f.repo.writes, []string{"create", "label:vmtest", "label:workflow"}) ||
		!slices.Equal(f.repo.prs[0].Labels, []string{"other", "vmtest", "workflow"}) {
		t.Fatalf("writes = %v, labels = %v", f.repo.writes, f.repo.prs[0].Labels)
	}
}

// A hold must prevent copying, but the observation must survive removing the
// issue mark before the hold is released.
func TestJourneyMarkObservesWhileHeld(t *testing.T) {
	f := setup(t, journeyLabels)
	f.repo.liveLabels = map[string]github.Attribution{"workflow": {}}
	f.repo.prs = []github.PR{{Number: 42, State: "OPEN", HeadOID: deliveryHead, Labels: []string{issues.ActionNeededLabel}}}
	f.pass()
	_, item := f.phase(WaitMaintainer)
	if !item.JourneyRequired || len(f.repo.writes) != 0 {
		t.Fatalf("held mark = %t, writes = %v", item.JourneyRequired, f.repo.writes)
	}
	f.repo.liveLabels = nil
	f.repo.prs[0].Labels = nil
	f.pass()
	if !slices.Equal(f.repo.writes, []string{"label:workflow"}) {
		t.Fatalf("writes after release = %v", f.repo.writes)
	}
}

// Reject persisting the requirement only after the first successful label write.
func TestJourneyMarkPersistsBeforeLabelWrite(t *testing.T) {
	f := setup(t, journeyLabels)
	f.repo.liveLabels = map[string]github.Attribution{"interface": {}}
	f.repo.prs = []github.PR{{Number: 42, State: "OPEN", HeadOID: deliveryHead}}
	f.repo.beforeEnsureLabel = func(label string) {
		_, item := f.phase("admitted")
		if label != "workflow" || !item.JourneyRequired {
			t.Fatalf("label %q sent with requirement %t", label, item.JourneyRequired)
		}
	}
	failure := errors.New("label write failed")
	f.repo.labelErr = failure
	if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, failure) {
		t.Fatalf("label write error = %v", err)
	}
	f.repo.liveLabels = nil
	f.repo.labelErr = nil
	restartPlanController(f)
	f.pass()
	_, item := f.phase(WaitChecks)
	if !item.JourneyRequired || !slices.Equal(f.repo.writes, []string{"label:workflow"}) {
		t.Fatalf("requirement = %t, writes = %v", item.JourneyRequired, f.repo.writes)
	}
}

func TestJourneyMarkRequiresConfiguration(t *testing.T) {
	f := setup(t)
	f.repo.liveLabels = map[string]github.Attribution{"workflow": {}}
	f.repo.prs = []github.PR{{Number: 42, State: "OPEN", HeadOID: deliveryHead, Labels: []string{"interface"}}}
	f.pass()
	_, item := f.phase(WaitChecks)
	if item.JourneyRequired || len(f.repo.writes) != 0 {
		t.Fatalf("unconfigured mark = %t, writes = %v", item.JourneyRequired, f.repo.writes)
	}
}

// A valid journey spec in a delivery result does not establish a requirement.
func TestJourneyMarkIgnoresRoleResult(t *testing.T) {
	f := setup(t, journeyLabels)
	result := strings.Replace(implementerResult(deliverySummary, deliveryRisk), `"journey":null`,
		`"journey":{"goal":"Use the parser","nodes":"1","config":"One node","before":null,"steps":["Parse input"],"expect":["Input is accepted"],"try":["Repeat parsing","Parse empty input"],"mode":"full"}`, 1)
	id := f.endDelivery(implementer, result, controlplane.PushMoved)
	f.pass()
	f.deliveryState(id, measures.StateSettled, measures.OutcomeDone)
	f.pass()
	_, item := f.phase(WaitChecks)
	if item.JourneyRequired || !slices.Equal(f.repo.writes, []string{"create"}) {
		t.Fatalf("role result mark = %t, writes = %v", item.JourneyRequired, f.repo.writes)
	}
}
