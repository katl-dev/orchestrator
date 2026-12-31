package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/metadata"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/heads"
	"github.com/katl-dev/orchestrator/internal/apiserver"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/apitransport/apitest"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles/rolestest"
)

const (
	stopMissing        = "The original obstacle"
	redoDecision       = `{"action":"redo","reason":"The scope needs replacing.","guidance":"Plan the remainder.","blocked_by":null,"release_dependants":null,"draft":null,"mode":null,"mode_reason":null,"pr_disposition":null,"evidence":null,"statement":null}`
	replacementText    = "**Done when:** A fresh delivery handles the reduced scope.\n"
	maintainerDecision = `{"action":"maintainer","reason":"The operator owns the fixture.","guidance":null,"blocked_by":null,"release_dependants":null,"draft":null,"mode":null,"mode_reason":null,"pr_disposition":null,"evidence":null,"statement":{"category":"access","missing":"Fixture access","blocks":"The fixture is private.","why":"Access must be granted.","steps":"Grant fixture access."}}`
	triageOpenDecision = "Decide which input the check accepts."
	twoPartSplit       = `{
		"action":"split","reason":"The two deliveries can land in order.",
		"guidance":"Land collection before reporting.","pr_disposition":%s,"release_dependants":[],
		"parts":[
			{"key":"collect","title":"Collect results","body":"**Done when:** Results are captured.","outcome":"Results are available.","design":"docs/design/issues.md","workflow":null,"defect":"none"},
			{"key":"report","title":"Report results","body":"**Done when:** A report cites the results.","outcome":"Results reach readers.","design":"docs/design/issues.md","workflow":null,"defect":"none"}
		]}`
)

func reportStop(t *testing.T, grant controlplane.LeaseGrant, kind, suggest string) controlplane.AttemptReport {
	t.Helper()
	need := map[string]any{
		"kind":      kind,
		"missing":   stopMissing,
		"blocks":    nil,
		"why":       nil,
		"issue":     nil,
		"commands":  nil,
		"tried":     nil,
		"state":     nil,
		"concluded": nil,
		"suggest":   nil,
		"category":  nil,
		"scope":     nil,
		"steps":     nil,
	}
	switch kind {
	case "environment":
		need["commands"] = []string{"fixture"}
	case "handover":
		need["tried"], need["state"], need["concluded"], need["suggest"] =
			"Tried both paths.", "The fixture fails.", "The contract needs work.", suggest
	case "prerequisite":
		need["blocks"], need["why"] = "The fixture cannot run.", "It requires a separate change."
	default:
		need["blocks"], need["why"], need["issue"] = "The fixture cannot run.", "It requires a separate change.", 123
	}
	if kind == "maintainer" {
		need["category"], need["steps"] = "access", "Grant the fixture access."
	}
	doc := map[string]any{"status": "stopped", "need": need, "workflow": nil}
	switch grant.Role {
	case planner:
		doc["steps"], doc["paths"], doc["risk"], doc["journey"] = nil, nil, nil, nil
	case implementer:
		doc["summary"], doc["commit"], doc["risks"], doc["decisions"], doc["follow_ups"], doc["met"], doc["journey"] = nil, nil, nil, nil, nil, nil, nil
	case debugger:
		doc["commit"], doc["cause"], doc["ruled_out"] = nil, nil, nil
	case investigator:
		delete(doc, "workflow")
		doc["answer"], doc["report"], doc["summary"], doc["commit"], doc["followups"] = nil, nil, nil, nil, nil
	}
	body, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	result := harnessResult(t, string(body))
	result.Outcome, result.Need = measures.OutcomeStopped, kind
	return controlplane.AttemptReport{ID: grant.ID, Generation: grant.Generation, Result: result}
}

func (f *fixture) restart() {
	f.reconciler = newReconciler(f.store, f.newLeases(), f.budget, f.repo, f.repo, f.material, f.decisions)
}

func (f *fixture) planFirst() {
	f.t.Helper()
	f.pass()
	g := f.grant(planner, 1)
	f.uploadPlan(g, planText)
	f.sync(controlplane.AttemptReport{ID: g.ID, Generation: g.Generation, Result: harnessResult(f.t, planResult)})
	f.pass()
	f.pass()
}

func (f *fixture) requireAttempts(count int) []controlplane.AttemptRecord {
	f.t.Helper()
	attempts, err := f.store.WorkItemAttempts(f.t.Context(), f.key.ID)
	if err != nil || len(attempts) != count {
		f.t.Fatalf("attempts = %d, want %d (error %v)", len(attempts), count, err)
	}
	return attempts
}

// Reject an author grant after a qualifying stop, especially when a closed
// PR would ordinarily make the item ready. The triager needs the full need.
func TestWorkItemRoutesStopsToTriage(t *testing.T) {
	for _, tc := range []struct{ kind, suggest string }{
		{"prerequisite", ""},
		{"design", ""},
		{"handover", "design"},
		{"handover", "split"},
	} {
		t.Run(tc.kind+tc.suggest, func(t *testing.T) {
			f := setup(t)
			f.planFirst()
			author := f.grant(implementer, 2)
			if tc.kind == "design" {
				f.repo.prs = []github.PR{{Number: 42, State: "CLOSED", HeadOID: "closed-head"}}
			}
			f.sync(reportStop(t, author, tc.kind, tc.suggest))
			f.pass()
			f.noGrant()
			f.restart()
			f.pass()
			f.phase(ToTriage)
			g := f.grant(triager, 3)
			f.requireAttempts(3)
			a, err := f.store.Attempt(t.Context(), g.ID)
			if err != nil || a.WritesBranch || a.Branch != "" || g.StartHead != defaultHead || g.Slots["agent"] != 1 ||
				a.BriefPR != 0 || a.BriefPRHead != "" || a.Triage == nil || a.Triage.Plan != 1 ||
				a.Triage.Stop != author.ID || a.Triage.SourceRevision == "" {
				t.Fatalf("triage grant = %+v, attempt = %+v, error = %v", g, a, err)
			}
			if want := []string{"redo", "split", "change"}; !slices.Equal(a.Triage.ScopeChoices, want) {
				t.Fatalf("saved scope choices = %v, want %v", a.Triage.ScopeChoices, want)
			}
			wants := []string{
				"### Kind\n\n" + tc.kind,
				"### Missing\n\n" + stopMissing,
				planText,
				"The work branch has no open pull request.",
				"Required section: Done when",
				"Scope decisions on offer: `redo`, `split`, `change`\n",
				"Generation 2, role implementer, state settled, outcome stopped, need " + tc.kind,
			}
			if tc.kind == "handover" {
				wants = append(wants, "Handover from attempt 2", "### Tried\n\nTried both paths.",
					"### State\n\nThe fixture fails.", "### Concluded\n\nThe contract needs work.", "### Suggest\n\n"+tc.suggest)
			} else {
				wants = append(wants, "### Blocks\n\nThe fixture cannot run.",
					"### Why\n\nIt requires a separate change.")
				if tc.kind == "design" {
					wants = append(wants, "### Issue\n\n#123")
				}
			}
			for _, want := range wants {
				if !strings.Contains(g.Brief, want) {
					t.Errorf("triage brief missing %q:\n%s", want, g.Brief)
				}
			}
			if strings.Contains(g.Brief, "closed-head") {
				t.Errorf("triage brief includes closed PR: %s", g.Brief)
			}
			f.pass()
			f.noGrant()
		})
	}
}

// Reject ignoring an empty offer, treating a legacy grant as empty, or
// accepting a recorded offer that exceeds its grant's bounds.
func TestTriageChoiceUsesRecordedOffers(t *testing.T) {
	limits := controlplane.TriageLimits{Origin: issues.FilingOrigin{SplitDepth: 2}, OrdinaryLimit: 2}
	for _, tc := range []struct {
		name, action string
		offers       []string
		limits       *controlplane.TriageLimits
		refusal      string
	}{
		{name: "legacy", action: "split"},
		{name: "offered", action: "split", offers: []string{"split"}},
		{name: "empty", action: "split", offers: []string{}, refusal: "Triage choice `split` was not offered in the grant."},
		{name: "omitted redo", action: "redo", offers: []string{"change"}, refusal: "Triage choice `redo` was not offered in the grant."},
		{name: "omitted change", action: "change", offers: []string{"redo"}, refusal: "Triage choice `change` was not offered in the grant."},
		{name: "outside scope policy", action: "replace", offers: []string{}},
		{name: "outside scope policy with bounds", action: "replace", offers: []string{}, limits: &limits, refusal: "split depth 2 does not permit division"},
		{name: "bound before membership", action: "split", offers: []string{}, limits: &limits, refusal: "split depth 2 does not permit division"},
		{name: "bound despite offer", action: "split", offers: []string{"split"}, limits: &limits, refusal: "split depth 2 does not permit division"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := triageDecision{Input: &controlplane.TriageInput{ScopeChoices: tc.offers, Limits: tc.limits}}
			err := d.checkTriageChoice(tc.action)
			if tc.refusal == "" {
				if err != nil {
					t.Fatalf("choice %q refused: %v", tc.action, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.refusal) {
				t.Fatalf("choice %q returned %v, want refusal containing %q", tc.action, err, tc.refusal)
			}
		})
	}
}

// An exhausted shell reload has a report but no known issue to link. The
// controller must accept it and offer triage without granting another author.
func TestWorkItemTriagesExhaustedShellReload(t *testing.T) {
	f := setup(t)
	f.planFirst()
	author := f.grant(implementer, 2)
	report := reportStop(t, author, "prerequisite", "")
	var result map[string]any
	if err := json.Unmarshal(report.Result.Body, &result); err != nil {
		t.Fatal(err)
	}
	need := result["need"].(map[string]any)
	need["issue"] = nil
	need["blocks"] = "## Shell reload 2 of 2\n\n- fixture: missing"
	var err error
	report.Result.Body, err = json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	f.sync(report)
	f.pass()
	f.noGrant()
	f.pass()
	f.phase(ToTriage)
	triage := f.grant(triager, 3)
	f.requireAttempts(3)
	if !strings.Contains(triage.Brief, "fixture: missing") {
		t.Fatalf("triage did not receive the reload report: %s", triage.Brief)
	}
}

// The direct implementer gets one planning stage. Its planner cannot route
// itself to planning with the same handover.
func TestWorkItemPlansFirstHandover(t *testing.T) {
	for _, planStops := range []bool{false, true} {
		name := "plan delivered"
		if planStops {
			name = "planner stops"
		}
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			f.repo.prs = []github.PR{{Number: 42, State: "CLOSED", HeadOID: "closed-head"}}
			f.pass()
			author := f.grant(implementer, 1)
			f.sync(reportStop(t, author, "handover", "split"))
			f.pass()
			f.pass()
			p := f.grant(planner, 2)
			if !strings.Contains(p.Brief, "Handover from attempt 1") {
				t.Fatalf("planner brief = %s", p.Brief)
			}
			if planStops {
				f.sync(reportStop(t, p, "handover", "split"))
				f.pass()
				f.pass()
				triage := f.grant(triager, 3)
				if !strings.Contains(triage.Brief, "Handover from attempt 1") ||
					!strings.Contains(triage.Brief, "Typed need from attempt 2") ||
					strings.Contains(triage.Brief, "`change`") {
					t.Fatalf("triage brief = %s", triage.Brief)
				}
				return
			}
			// An open PR must receive the first author delivery after planning,
			// even when there is no review verdict asking for changes.
			f.repo.prs = []github.PR{{Number: 43, State: "OPEN", HeadOID: "open-head", Author: github.Actor{ID: botAccount}}}
			f.uploadPlan(p, planText)
			f.sync(controlplane.AttemptReport{ID: p.ID, Generation: p.Generation, Result: harnessResult(t, planResult)})
			f.pass()
			f.pass()
			next := f.grant(implementer, 3)
			if next.StartHead != "open-head" || !strings.Contains(next.Brief, planText) {
				t.Fatalf("author brief = %s", next.Brief)
			}
		})
	}
}

// A restarted reconciler must resume from the store at all three crash
// boundaries, including a database commit of the decision before settlement.
func TestWorkItemTriageSurvivesRestart(t *testing.T) {
	f := setup(t)
	f.pass()
	author := f.grant(planner, 1)
	f.sync(reportStop(t, author, "design", ""))
	f.pass()
	f.restart()
	f.pass()
	g := f.grant(triager, 2)

	f.restart()
	f.pass()
	f.phase(AtWork)
	f.noGrant()
	result := harnessResult(t, redoDecision)
	if round, err := f.leases.RecordRoundFiles(t.Context(), "worker", g.ID, g.Generation, 1,
		map[string][]byte{"replacement.md": []byte(replacementText)}); err != nil || round != 1 {
		t.Fatalf("upload round = %d, error = %v", round, err)
	}
	f.sync(controlplane.AttemptReport{ID: g.ID, Generation: g.Generation, Result: result})
	attempts := f.requireAttempts(2)
	if attempts[1].State != measures.StateEnded {
		t.Fatalf("triager state = %s", attempts[1].State)
	}
	decision := triageDecision{Generation: g.Generation, Result: result.Body, Replacement: replacementText}
	if err := recordTriageDecision(t.Context(), f.store, issueNumber, decision); err != nil {
		t.Fatal(err)
	}
	f.restart()
	f.pass()
	f.noGrant()
	f.pass()
	_, item := f.phase(ToTriage)
	if len(item.TriageDecisions) != 1 || item.TriageDecisions[0].Generation != g.Generation ||
		item.TriageDecisions[0].Replacement != replacementText || string(item.TriageDecisions[0].Result) != redoDecision {
		t.Fatalf("decisions = %+v", item.TriageDecisions)
	}
	f.noGrant()
	attempts = f.requireAttempts(2)
	if attempts[0].Need != "design" || attempts[1].Settlement != measures.SettlementApplied {
		t.Fatalf("stop or decision lost across restart: %+v", attempts)
	}
}

type stopHoldGitHub struct {
	comments   []decisions.Comment
	labels     []string
	openErr    error
	labelReads int
	labelsErr  error
}

func (g *stopHoldGitHub) Comments(context.Context, int) ([]decisions.Comment, error) {
	return slices.Clone(g.comments), nil
}

func (g *stopHoldGitHub) CreateComment(_ context.Context, _ int, body string) (int64, error) {
	id := int64(len(g.comments) + 1)
	g.comments = append(g.comments, decisions.Comment{ID: id, Body: body})
	return id, nil
}

func (*stopHoldGitHub) DeleteComment(context.Context, int, int64) error {
	return errors.New("unexpected comment deletion")
}

func (g *stopHoldGitHub) Labels(context.Context, int) ([]string, error) {
	g.labelReads++
	if g.labelsErr != nil {
		return nil, g.labelsErr
	}
	return slices.Clone(g.labels), nil
}

func (*stopHoldGitHub) IssueTimeline(context.Context, int) ([]github.IssueEvent, error) {
	return nil, nil
}

func (g *stopHoldGitHub) EnsureLabel(_ context.Context, _ int, label string) error {
	if !slices.Contains(g.labels, label) {
		g.labels = append(g.labels, label)
	}
	return nil
}

func (g *stopHoldGitHub) OpenPullRequest(context.Context, int) (int, error) {
	return 0, g.openErr
}

func (f *fixture) setupStopHolds() *stopHoldGitHub {
	f.t.Helper()
	gh := &stopHoldGitHub{}
	d, err := decisions.New(f.store, gh, nil, decisions.Config{Prefix: "seter", Now: func() time.Time { return f.now }})
	if err != nil {
		f.t.Fatal(err)
	}
	f.decisions = d
	return gh
}

func (f *fixture) releaseHold(category decisions.HoldCategory) {
	f.t.Helper()
	gh := f.setupStopHolds()
	req := decisions.HoldRequest{Number: issueNumber, Category: category, Cause: "fixture", What: "The fixture needs attention."}
	step := func(want decisions.HoldState) {
		f.t.Helper()
		state, after, err := f.decisions.Hold(f.t.Context(), req)
		if err != nil || state != want {
			f.t.Fatalf("hold state = %q, want %q (error %v)", state, want, err)
		}
		f.now = f.now.Add(after)
	}
	for range 6 {
		step(decisions.Held)
	}
	if len(gh.labels) != 1 {
		f.t.Fatalf("hold labels = %v, want one label", gh.labels)
	}
	f.pass()
	f.phase(WaitMaintainer)
	f.noGrant()
	gh.labels = nil
	step(decisions.Released)
	f.now = f.now.Add(time.Second)
}

// Reject a brief cutoff that considers only released stopped-attempt holds.
func TestWorkItemBriefUsesLastHoldRelease(t *testing.T) {
	f := setup(t)
	f.planFirst()
	first := f.grant(implementer, 2)
	f.sync(reportStop(t, first, "handover", "retry"))
	f.pass()
	f.releaseHold(decisions.HoldSpend)

	f.pass()
	second := f.grant(implementer, 3)
	f.sync(reportStop(t, second, "handover", "retry"))
	f.pass()
	f.pass()
	third := f.grant(implementer, 4)
	f.sync(reportStop(t, third, "prerequisite", ""))
	f.pass()
	f.pass()
	triage := f.grant(triager, 5)
	if strings.Contains(triage.Brief, "Handover from attempt 2") ||
		!strings.Contains(triage.Brief, "Handover from attempt 3") {
		t.Fatalf("triage brief around the hold release = %s", triage.Brief)
	}
}

// Reject inclusive bounds and ignoring the release when counting plans.
func TestPlannedSinceReleaseBounds(t *testing.T) {
	release := time.Unix(100, 0)
	attempts := []controlplane.AttemptRecord{
		{Generation: 1, Granted: release.Add(-time.Second)},
		{Generation: 2, Granted: release},
		{Generation: 3, Granted: release.Add(time.Second)},
		{Generation: 4, Granted: release.Add(2 * time.Second)},
	}
	for _, tc := range []struct {
		name        string
		lastRelease time.Time
		plans       []Plan
		want        bool
	}{
		{name: "no plans", lastRelease: release},
		{name: "before release", lastRelease: release, plans: []Plan{{Generation: 1}}},
		{name: "at release", lastRelease: release, plans: []Plan{{Generation: 2}}},
		{name: "between bounds", lastRelease: release, plans: []Plan{{Generation: 3}}, want: true},
		{name: "at upper bound", lastRelease: release, plans: []Plan{{Generation: 4}}},
		{name: "after upper bound", lastRelease: release, plans: []Plan{{Generation: 5}}},
		{name: "no release", plans: []Plan{{Generation: 1}}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := Facts{lastRelease: tc.lastRelease, Attempts: attempts, Plans: tc.plans}
			if got := f.plannedSinceRelease(4); got != tc.want {
				t.Errorf("plannedSinceRelease(4) = %v, want %v", got, tc.want)
			}
		})
	}
}

// Reject counting a plan recorded before the latest hold release, or
// ignoring an earlier plan when the issue has never been released.
func TestWorkItemPlannerFirstUsesLastHoldRelease(t *testing.T) {
	for _, tc := range []struct {
		name    string
		release bool
		role    string
	}{
		{name: "released", release: true, role: planner},
		{name: "unreleased", role: triager},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			f.planFirst()
			if tc.release {
				f.releaseHold(decisions.HoldQueueRemoval)
				f.pass()
			}
			author := f.grant(implementer, 2)
			f.sync(reportStop(t, author, "handover", "split"))
			f.pass()
			f.pass()
			next := f.grant(tc.role, 3)
			if tc.release {
				f.uploadPlan(next, planText)
				f.sync(controlplane.AttemptReport{ID: next.ID, Generation: next.Generation, Result: harnessResult(t, planResult)})
				f.pass()
				f.pass()
				afterPlan := f.grant(implementer, 4)
				f.sync(reportStop(t, afterPlan, "handover", "split"))
				f.pass()
				f.pass()
				f.grant(triager, 5)
			}
		})
	}
}

// A release may reset the planner-first cutoff, but cannot reroute a stop
// that already has an unapplied decision. A valid change can revise a plan.
func TestWorkItemTriageDecisionSurvivesHoldRelease(t *testing.T) {
	f := setup(t)
	f.planFirst()
	author := f.grant(implementer, 2)
	f.sync(reportStop(t, author, "handover", "split"))
	f.pass()
	f.pass()
	g := f.grant(triager, 3)
	result := harnessResult(t, strings.Replace(redoDecision, `"action":"redo"`, `"action":"change"`, 1))
	if _, err := f.leases.RecordRoundFiles(t.Context(), "worker", g.ID, g.Generation, 1,
		map[string][]byte{"replacement.md": []byte(replacementText)}); err != nil {
		t.Fatal(err)
	}
	f.sync(controlplane.AttemptReport{ID: g.ID, Generation: g.Generation, Result: result})
	f.pass()
	f.pass()
	f.releaseHold(decisions.HoldSpend)
	f.restart()
	for range 3 {
		f.pass()
		f.noGrant()
		_, item := f.phase(ToTriage)
		if len(item.TriageDecisions) != 1 || item.TriageDecisions[0].Generation != g.Generation {
			t.Fatalf("decision lost after release: %+v", item.TriageDecisions)
		}
	}
	f.requireAttempts(3)
}

// Failing, stopping, expiring and returning a decision without usable
// replacement text all hold the original stop. Releasing it resumes the ordinary author
// role and never raises the same hold again.
func TestWorkItemUnusableTriageRequiresAction(t *testing.T) {
	for _, tc := range []string{"failed", "stopped", "expired", "missing replacement", "blank replacement", "replacement without section", "fenced section", "change without plan"} {
		t.Run(tc, func(t *testing.T) {
			f := setup(t)
			gh := f.setupStopHolds()
			f.pass()
			a := f.grant(planner, 1)
			f.sync(reportStop(t, a, "prerequisite", ""))
			f.pass()
			f.pass()
			g := f.grant(triager, 2)
			result := &controlplane.AttemptResult{Outcome: measures.Outcome(tc)}
			switch tc {
			case "expired":
				f.now = f.now.Add(g.TimeLeft + time.Second)
				f.sync(controlplane.AttemptReport{ID: g.ID, Generation: g.Generation})
			case "blank replacement", "missing replacement", "replacement without section", "fenced section", "change without plan":
				if tc != "missing replacement" {
					text := " \n\t"
					switch tc {
					case "replacement without section":
						text = "Replace the implementation.\n"
					case "fenced section":
						text = "```markdown\n" + replacementText + "```\n"
					case "change without plan":
						text = replacementText
					}
					files := map[string][]byte{"replacement.md": []byte(text)}
					if _, err := f.leases.RecordRoundFiles(t.Context(), "worker", g.ID, g.Generation, 1, files); err != nil {
						t.Fatal(err)
					}
				}
				result = harnessResult(t, redoDecision)
				if tc == "change without plan" {
					result = harnessResult(t, strings.Replace(redoDecision, `"action":"redo"`, `"action":"change"`, 1))
				}
				fallthrough
			default:
				f.sync(controlplane.AttemptReport{ID: g.ID, Generation: g.Generation, Result: result})
			}
			for range 7 {
				f.pass()
				f.noGrant()
			}
			_, item := f.phase(WaitMaintainer)
			if len(item.TriageDecisions) != 0 || len(gh.labels) != 1 || len(gh.comments) != 1 ||
				!strings.Contains(gh.comments[0].Body, "## Action needed: "+stopMissing) ||
				!strings.Contains(gh.comments[0].Body, "The fixture cannot run.") ||
				!strings.Contains(gh.comments[0].Body, "triage attempt ended without a usable decision") {
				t.Fatalf("hold = %v, comments = %v, decisions = %v", gh.labels, gh.comments, item.TriageDecisions)
			}
			switch tc {
			case "blank replacement", "replacement without section", "fenced section", "change without plan":
				a := f.requireAttempts(2)[1]
				if a.State != measures.StateSettled || a.Outcome != measures.OutcomeFailed {
					t.Fatalf("%s settled as %s, %s", tc, a.State, a.Outcome)
				}
			}
			gh.labels = nil
			f.restart()
			f.pass()
			f.pass()
			f.grant(planner, 3)
			f.pass()
			f.noGrant()
			if len(gh.comments) != 1 || len(gh.labels) != 0 {
				t.Fatalf("hold re-raised: %v, %v", gh.comments, gh.labels)
			}
		})
	}
}

// Reject validating a replan against the current PR instead of the PR the
// triager actually saw, including when reconciliation restarts.
func TestWorkItemTriageRequiresDispositionForBriefedPR(t *testing.T) {
	for _, tc := range []struct {
		name        string
		openInBrief bool
		disposition string
		valid       bool
	}{
		{name: "open without disposition", openInBrief: true, disposition: "null"},
		{name: "absent with keep", disposition: `"keep"`},
		{name: "absent with close", disposition: `"close"`},
		{name: "open with keep", openInBrief: true, disposition: `"keep"`, valid: true},
		{name: "open with close", openInBrief: true, disposition: `"close"`, valid: true},
		{name: "absent without disposition", disposition: "null", valid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			gh := f.setupStopHolds()
			f.pass()
			a := f.grant(planner, 1)
			f.sync(reportStop(t, a, "prerequisite", ""))
			f.pass()
			pr := github.PR{Number: 42, State: "OPEN", HeadOID: "head", Author: github.Actor{ID: botAccount}}
			if tc.openInBrief {
				f.repo.prs = []github.PR{pr}
			}
			f.pass()
			g := f.grant(triager, 2)
			if strings.Contains(g.Brief, "## Open pull request #42") != tc.openInBrief {
				t.Fatalf("unexpected PR in triage brief: %s", g.Brief)
			}
			if tc.openInBrief {
				pr.State = "CLOSED"
			}
			f.repo.prs = []github.PR{pr}
			f.restart()
			if _, err := f.leases.RecordRoundFiles(t.Context(), "worker", g.ID, g.Generation, 1,
				map[string][]byte{"replacement.md": []byte(replacementText)}); err != nil {
				t.Fatal(err)
			}
			result := harnessResult(t, strings.Replace(redoDecision, `"pr_disposition":null`, `"pr_disposition":`+tc.disposition, 1))
			f.sync(controlplane.AttemptReport{ID: g.ID, Generation: g.Generation, Result: result})
			for range 6 {
				f.pass()
				f.noGrant()
			}
			attempt := f.requireAttempts(2)[1]
			if tc.valid {
				_, item := f.phase(ToTriage)
				if len(item.TriageDecisions) != 1 || item.TriageDecisions[0].Generation != g.Generation ||
					attempt.Settlement != measures.SettlementApplied || attempt.Outcome != measures.OutcomeDone {
					t.Fatalf("valid decision not applied to the store: %+v, %+v", item.TriageDecisions, attempt)
				}
				return
			}
			_, item := f.phase(WaitMaintainer)
			if len(item.TriageDecisions) != 0 || attempt.Outcome != measures.OutcomeFailed {
				t.Fatalf("invalid decision recorded: %+v, %+v", item.TriageDecisions, attempt)
			}
			f.requireStopHold(gh, "## Action needed: "+stopMissing, "triage attempt ended without a usable decision")
		})
	}
}

// A limit stop has no agent need. Neither old applied records nor new
// settlements should be turned into holds or counted as failed authors.
func TestWorkItemMechanicalStops(t *testing.T) {
	deliveryResult := rolestest.Implementer(map[string]any{
		"summary": "Updated the fixture.",
		"commit":  map[string]string{"subject": "Update the fixture", "body": "Exercise the fix."},
	})
	for _, need := range []string{"", measures.NeedNoProgress, measures.NeedRoundLimit} {
		t.Run("need="+need, func(t *testing.T) {
			f := setup(t)
			gh := f.setupStopHolds()
			f.planFirst()
			for generation := int64(2); generation <= 4; generation++ {
				g := f.grant(implementer, generation)
				result := harnessResult(t, deliveryResult)
				result.Outcome, result.Need = measures.OutcomeStopped, need
				if need == "" {
					result.Body = nil
				}
				f.sync(controlplane.AttemptReport{ID: g.ID, Generation: g.Generation, Result: result})
				if generation == 2 {
					// Simulate an applied result from before stop routing was introduced.
					if ok, err := f.store.SettleApplied(t.Context(), g.ID); err != nil || !ok {
						t.Fatalf("historical settlement = %v, error = %v", ok, err)
					}
				}
				f.pass()
				f.pass()
				a := f.requireAttempts(int(generation))[generation-1]
				if a.Settlement != measures.SettlementApplied || a.Outcome != measures.OutcomeStopped {
					t.Fatalf("mechanical stop settled as %+v", a)
				}
			}
			f.grant(implementer, 5)
			if len(gh.labels) != 0 || len(gh.comments) != 0 {
				t.Fatalf("mechanical stop raised a hold: %+v", gh)
			}
		})
	}
}

// A maintainer need holds immediately, even if publishing the hold fails.
// A malformed stop is settled as failed before it can raise a hold.
func TestWorkItemMaintainerStop(t *testing.T) {
	for _, name := range []string{"valid", "hold error", "malformed", "mismatched need"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			gh := f.setupStopHolds()
			f.pass()
			p := f.grant(planner, 1)
			report := reportStop(t, p, "maintainer", "")
			if name == "mismatched need" {
				report.Result.Need = "prerequisite"
			}
			if name == "malformed" {
				report.Result.Body = []byte(strings.ReplaceAll(string(report.Result.Body),
					`"steps":"Grant the fixture access."`, `"steps":null`))
			}
			f.sync(report)
			f.pass()
			if name == "malformed" || name == "mismatched need" {
				if a := f.requireAttempts(1)[0]; a.Outcome != measures.OutcomeFailed {
					t.Fatalf("malformed need settled with outcome %s", a.Outcome)
				}
				f.pass()
				f.grant(planner, 2)
				if len(gh.comments) != 0 || len(gh.labels) != 0 {
					t.Fatalf("malformed need requested a hold: %+v", gh)
				}
				return
			}
			if name == "hold error" {
				gh.openErr = errors.New("hold cannot read open pull request")
				if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, gh.openErr) {
					t.Fatalf("hold failure = %v", err)
				}
				f.phase(WaitMaintainer)
				f.noGrant()
				f.requireAttempts(1)
				gh.openErr = nil
			}
			for range 6 {
				f.pass()
				f.noGrant()
			}
			f.phase(WaitMaintainer)
			f.requireAttempts(1)
			if len(gh.comments) != 1 || len(gh.labels) != 1 ||
				!strings.Contains(gh.comments[0].Body, "Only the maintainer can provide the required access or credential") ||
				!strings.Contains(gh.comments[0].Body, "Grant the fixture access.") {
				t.Fatalf("hold = %v, comments = %v", gh.labels, gh.comments)
			}
		})
	}
}

// A retry handover still grants an author, and an unplanned review stop
// grants a planner.
func TestWorkItemTriageScope(t *testing.T) {
	t.Run("retry", func(t *testing.T) {
		f := setup(t)
		f.pass()
		p := f.grant(planner, 1)
		f.sync(reportStop(t, p, "handover", "retry"))
		f.pass()
		f.pass()
		f.grant(planner, 2)
	})
	t.Run("review verdict", func(t *testing.T) {
		f := setup(t)
		generation := f.reviewStopFixture(false, review.Design)
		f.pass()
		f.phase(ToPlan)
		f.grant(planner, generation+1)
	})
}

// Record a settled reviewer in the store, as the review controller would.
func (f *fixture) recordReviewVerdict(verdict review.Verdict, risky bool) int64 {
	f.t.Helper()
	ctx := f.t.Context()
	a, err := f.store.GrantAttempt(ctx, controlplane.Grant{WorkItem: f.key.ID, Role: "reviewer"})
	if err != nil {
		f.t.Fatal(err)
	}
	body := `{"summary":"Recorded review evidence","findings":[],"open_decision":null}`
	if verdict == review.Design {
		body = strings.Replace(body, "null", `"`+triageOpenDecision+`"`, 1)
	}
	result := harnessResult(f.t, body)
	if _, ok, err := f.store.EndAttempt(ctx, a.ID, *result); err != nil || !ok {
		f.t.Fatalf("review result accepted = %v, error = %v", ok, err)
	}
	if ok, err := f.store.SettleApplied(ctx, a.ID); err != nil || !ok {
		f.t.Fatalf("review settled = %v, error = %v", ok, err)
	}
	if err := RecordReview(ctx, f.store, issueNumber, Review{
		Generation: a.Generation,
		Head:       "head",
		Reviewer:   a.ID,
		Verdict:    verdict,
		Risky:      risky,
	}); err != nil {
		f.t.Fatal(err)
	}
	return a.Generation
}

// A rejection after an author answers on the unchanged head still counts.
func (f *fixture) reviewStopFixture(planned bool, verdict review.Verdict) int64 {
	f.t.Helper()
	if planned {
		f.planFirst()
		a := f.grant(implementer, 2)
		f.sync(reportStop(f.t, a, "handover", "retry"))
		f.pass()
	} else {
		f.settleHistoricalStop(implementer, "handover", "retry", nil)
	}
	f.repo.prs = []github.PR{{Number: 42, State: "OPEN", HeadOID: "head", Author: github.Actor{ID: botAccount}}}
	generation := f.recordReviewVerdict(verdict, planned)
	if verdict == review.Changes {
		for range 2 {
			f.pass()
			f.phase(ToFix)
			a := f.grant(implementer, generation+1)
			f.sync(reportStop(f.t, a, "handover", "retry"))
			f.pass()
			generation = f.recordReviewVerdict(verdict, planned)
		}
	}
	return generation
}

// A planned issue must grant exactly one triager for rule 14, including
// across restarts and after the decision is durable.
func TestWorkItemReviewStopTriagesOnce(t *testing.T) {
	for _, verdict := range []review.Verdict{review.Changes, review.Design} {
		t.Run(string(verdict), func(t *testing.T) {
			f := setup(t, "[work]\nreview_rounds = 3\n")
			generation := f.reviewStopFixture(true, verdict)
			f.pass()
			f.phase(ToTriage)
			g := f.grant(triager, generation+1)
			a, err := f.store.Attempt(t.Context(), g.ID)
			if err != nil || a.BriefPR != 42 || a.BriefPRHead != "head" || g.StartHead != defaultHead ||
				a.Triage == nil || a.Triage.Plan != 1 || !strings.HasPrefix(a.Triage.Stop, "review-") || a.Triage.SourceRevision == "" {
				t.Fatalf("triage grant = %+v, attempt = %+v, error = %v", g, a, err)
			}
			why := "returned `design`"
			if verdict == review.Changes {
				why = "reached 3 rejecting reviews"
			}
			for _, want := range []string{"## Review stop", why, "Open pull request #42", "Head `head`", "Recorded review evidence"} {
				if !strings.Contains(g.Brief, want) {
					t.Errorf("triage brief missing %q: %s", want, g.Brief)
				}
			}
			if strings.Contains(g.Brief, "## Typed need") {
				t.Fatalf("review stop has a typed need: %s", g.Brief)
			}
			f.restart()
			f.pass()
			f.phase(AtWork)
			f.noGrant()
			if _, err := f.leases.RecordRoundFiles(t.Context(), "worker", g.ID, g.Generation, 1,
				map[string][]byte{"replacement.md": []byte(replacementText)}); err != nil {
				t.Fatal(err)
			}
			result := harnessResult(t, strings.Replace(redoDecision, `"pr_disposition":null`, `"pr_disposition":"keep"`, 1))
			f.sync(controlplane.AttemptReport{ID: g.ID, Generation: g.Generation, Result: result})
			f.pass()
			f.noGrant()
			f.pass()
			f.restart()
			for range 3 {
				f.pass()
				f.noGrant()
				_, item := f.phase(ToTriage)
				if len(item.TriageDecisions) != 1 {
					t.Fatalf("review stop decision = %+v", item.TriageDecisions)
				}
				d := item.TriageDecisions[0]
				if d.Generation != g.Generation || d.PR != a.BriefPR || d.Head != a.BriefPRHead ||
					d.Input == nil || d.Input.SourceRevision != a.Triage.SourceRevision || d.Input.Stop != a.Triage.Stop {
					t.Fatalf("review stop decision lost the grant's target: %+v", d)
				}
			}
			f.requireAttempts(int(g.Generation))
		})
	}
}

// An uncounted rejection after a durable triage decision must not grant
// another triager for the same review stop.
func TestWorkItemReviewStopIgnoresUncountedReview(t *testing.T) {
	f := setup(t, "[work]\nreview_rounds = 3\n")
	generation := f.reviewStopFixture(true, review.Changes)
	f.pass()
	f.phase(ToTriage)
	g := f.grant(triager, generation+1)
	if _, err := f.leases.RecordRoundFiles(t.Context(), "worker", g.ID, g.Generation, 1,
		map[string][]byte{"replacement.md": []byte(replacementText)}); err != nil {
		t.Fatal(err)
	}
	result := harnessResult(t, strings.Replace(redoDecision, `"pr_disposition":null`, `"pr_disposition":"keep"`, 1))
	f.sync(controlplane.AttemptReport{ID: g.ID, Generation: g.Generation, Result: result})
	f.pass()
	f.noGrant()
	f.pass()
	_, item := f.phase(ToTriage)
	if len(item.TriageDecisions) != 1 || item.TriageDecisions[0].Generation != g.Generation {
		t.Fatalf("review stop decision = %+v", item.TriageDecisions)
	}
	f.requireAttempts(int(g.Generation))

	f.recordReviewVerdict(review.Changes, true)
	for i := range 3 {
		if i == 1 {
			f.restart()
		}
		f.pass()
		f.noGrant()
		_, item := f.phase(ToTriage)
		if len(item.TriageDecisions) != 1 || item.TriageDecisions[0].Generation != g.Generation {
			t.Fatalf("review stop decision = %+v", item.TriageDecisions)
		}
		f.requireAttempts(int(g.Generation) + 1)
	}
}

// Reject replanning twice and skipping the first author on the kept PR,
// including when the new plan makes the unchanged head risky after an ordinary design verdict.
func TestWorkItemUnplannedReviewStopPlansFirst(t *testing.T) {
	for _, verdict := range []review.Verdict{review.Changes, review.Design} {
		t.Run(string(verdict), func(t *testing.T) {
			f := setup(t, "[work]\nreview_rounds = 3\n")
			generation := f.reviewStopFixture(false, verdict)
			f.pass()
			f.phase(ToPlan)
			p := f.grant(planner, generation+1)
			if p.StartHead != defaultHead || !strings.Contains(p.Brief, "Pull request #42") ||
				!strings.Contains(p.Brief, "Recorded review evidence") {
				t.Fatalf("planner grant = %+v", p)
			}
			f.uploadPlan(p, planText)
			f.sync(controlplane.AttemptReport{ID: p.ID, Generation: p.Generation, Result: harnessResult(t, planResult)})
			f.pass()
			f.restart()
			f.pass()
			_, item := f.phase(ToImplement)
			facts := f.ciFacts(item)
			if phase, rule := Compute(facts); !facts.risky() || phase != ToImplement || rule != 10 {
				t.Fatalf("risky = %t, phase = %s at rule %d, want a risky head at %s by rule 10", facts.risky(), phase, rule, ToImplement)
			}
			a := f.grant(implementer, p.Generation+1)
			if a.StartHead != "head" || !strings.Contains(a.Brief, planText) {
				t.Fatalf("first author grant = %+v", a)
			}
			f.pass()
			f.noGrant()
			f.sync(reportStop(t, a, "handover", "retry"))
			f.pass()
			generation = f.recordReviewVerdict(review.Design, true)
			f.pass()
			f.phase(ToTriage)
			f.grant(triager, generation+1)
		})
	}
}

// A plan from before the last release does not count for planner-first.
func TestWorkItemReviewStopPlansAfterRelease(t *testing.T) {
	f := setup(t)
	f.planFirst()
	f.releaseHold(decisions.HoldSpend)
	f.pass()
	a := f.grant(implementer, 2)
	f.sync(reportStop(t, a, "handover", "retry"))
	f.pass()
	f.repo.prs = []github.PR{{Number: 42, State: "OPEN", HeadOID: "head", Author: github.Actor{ID: botAccount}}}
	generation := f.recordReviewVerdict(review.Design, true)
	f.pass()
	f.phase(ToPlan)
	f.grant(planner, generation+1)
}

// Reject limiting the qualifying plans to those preceding the review stop.
func TestWorkItemReviewStopCountsLaterPlan(t *testing.T) {
	release := time.Unix(100, 0)
	f := Facts{
		PR:          &PRFact{Head: "head"},
		lastRelease: release,
		triageLimit: 2,
		Attempts: []controlplane.AttemptRecord{
			{Generation: 1, Granted: release},
			{Generation: 2, Granted: release.Add(time.Second)},
			{Generation: 3, Granted: release.Add(2 * time.Second)},
		},
		Reviews: []Review{{Generation: 2, Head: "head", Verdict: review.Design}},
		Plans:   []Plan{{Generation: 3}},
	}
	if stop := f.reviewStop(); stop.phase != ToTriage {
		t.Errorf("review stop phase = %s, want %s", stop.phase, ToTriage)
	}
}

// The review stop retains its own evidence when its planner fails twice,
// its triager returns no decision, or its brief cannot fit in a lease.
func TestWorkItemReviewStopRequiresAction(t *testing.T) {
	for _, name := range []string{"planner failures", "triager failure", "oversized brief"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			gh := f.setupStopHolds()
			if name == "oversized brief" {
				// Record the plan first so that history goes to the triager.
				f.planFirst()
				a := f.grant(implementer, 2)
				f.sync(reportStop(t, a, "handover", "retry"))
				f.pass()
				f.oversizedHandovers("retry")
				f.repo.prs = []github.PR{{Number: 42, State: "OPEN", HeadOID: "head", Author: github.Actor{ID: botAccount}}}
			}
			var generation int64
			if name == "oversized brief" {
				generation = f.recordReviewVerdict(review.Design, true)
			} else {
				generation = f.reviewStopFixture(name == "triager failure", review.Design)
			}
			want := oversizedTriageReason
			if name != "oversized brief" {
				role, count := triager, 1
				want = "triage attempt ended without a usable decision"
				if name == "planner failures" {
					role, count = planner, 2
					want = "The planner attempts ended without a plan."
				}
				for range count {
					f.pass()
					g := f.grant(role, generation+1)
					f.sync(controlplane.AttemptReport{
						ID:         g.ID,
						Generation: g.Generation,
						Result:     &controlplane.AttemptResult{Outcome: measures.OutcomeFailed},
					})
					f.pass()
					generation = g.Generation
				}
			}
			f.restart()
			for range 7 {
				f.pass()
				f.noGrant()
			}
			f.phase(WaitMaintainer)
			f.requireAttempts(int(generation))
			f.requireStopHold(gh, "## Action needed: A review stopped the work", "returned `design`", want)
			gh.labels = nil
			f.restart()
			for range 3 {
				f.pass()
				f.noGrant()
			}
			f.phase(WaitChecks)
			if len(gh.comments) != 1 || len(gh.labels) != 0 {
				t.Fatalf("review hold re-raised: %v, %v", gh.comments, gh.labels)
			}
		})
	}
}

func TestWorkItemStepsReviewStopHoldOncePerPass(t *testing.T) {
	f := setup(t)
	gh := f.setupStopHolds()
	generation := f.reviewStopFixture(true, review.Design)
	f.pass()
	g := f.grant(triager, generation+1)
	f.sync(controlplane.AttemptReport{
		ID:         g.ID,
		Generation: g.Generation,
		Result:     &controlplane.AttemptResult{Outcome: measures.OutcomeFailed},
	})
	for range 7 {
		f.pass()
	}
	f.phase(WaitMaintainer)
	f.requireStopHold(gh, "## Action needed: A review stopped the work", "triage attempt ended without a usable decision")

	gh.labelReads = 0
	f.pass()
	if gh.labelReads != 1 {
		t.Errorf("label reads in one pass = %d, want 1", gh.labelReads)
	}

	gh.labelsErr = errors.New("cannot read hold labels")
	gh.labelReads = 0
	if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, gh.labelsErr) {
		t.Fatalf("hold poll error = %v, want %v", err, gh.labelsErr)
	}
	if gh.labelReads != 1 {
		t.Errorf("label reads in one failing pass = %d, want 1", gh.labelReads)
	}
	f.phase(WaitMaintainer)
}

// The triager sees review evidence and the open PR's identity with the
// admitted issue material. The controller applies the recorded decision
// before granting another author.
func TestWorkItemTriageEvidenceAndDecision(t *testing.T) {
	f := setup(t)
	gh := f.setupStopHolds()
	f.planFirst()
	author := f.grant(implementer, 2)
	f.sync(reportStop(t, author, "handover", "retry"))
	f.pass()

	f.recordReviewVerdict(review.Changes, true)
	f.repo.prs = []github.PR{{Number: 42, State: "OPEN", HeadOID: "head", Author: github.Actor{ID: botAccount}}}
	f.pass()
	g := f.grant(implementer, 4)
	f.sync(reportStop(t, g, "prerequisite", ""))
	f.pass()

	client := materialClient(t)
	f.material = admission.New(github.NewCache(client, nil, nil), client, heads.New(f.store, client), []int64{7})
	f.pass()
	triage := f.grant(triager, 5)
	for _, want := range []string{
		"Issue title",
		"Issue body",
		"trusted issue note",
		"Open pull request #42",
		"Head `head`",
		"Verdict `changes` on head `head`",
		"Recorded review evidence",
		"Handover from attempt 2",
	} {
		if !strings.Contains(triage.Brief, want) {
			t.Errorf("triage brief missing %q:\n%s", want, triage.Brief)
		}
	}
	if strings.Contains(triage.Brief, "outsider note") {
		t.Error("triage brief includes a withheld issue comment")
	}
	f.sync(controlplane.AttemptReport{ID: triage.ID, Generation: triage.Generation, Result: harnessResult(t, maintainerDecision)})
	for range 6 {
		f.pass()
		f.noGrant()
	}
	_, item := f.phase(WaitMaintainer)
	if len(item.TriageDecisions) != 1 || item.TriageDecisions[0].Generation != triage.Generation ||
		string(item.TriageDecisions[0].Result) != maintainerDecision || !item.TriageDecisions[0].Progress.Completed ||
		len(gh.labels) != 1 || len(gh.comments) != 1 {
		t.Fatalf("recorded decisions = %+v, labels = %v, comments = %v", item.TriageDecisions, gh.labels, gh.comments)
	}
}

// A debugger's handover goes to triage even before there is a plan. An
// environment failure before the triager ran leaves that route available.
func TestWorkItemTriageAfterDebuggerStop(t *testing.T) {
	f := setup(t)
	for generation := int64(1); generation <= 2; generation++ {
		f.pass()
		a := f.grant(planner, generation)
		f.sync(controlplane.AttemptReport{
			ID:         a.ID,
			Generation: generation,
			Result:     &controlplane.AttemptResult{Outcome: measures.OutcomeFailed},
		})
		f.pass()
	}
	f.pass()
	d := f.grant(debugger, 3)
	f.sync(reportStop(t, d, "handover", "design"))
	f.pass()
	f.pass()
	g := f.grant(triager, 4)
	f.sync(controlplane.AttemptReport{
		ID:         g.ID,
		Generation: g.Generation,
		Result: &controlplane.AttemptResult{
			Outcome:          measures.OutcomeStopped,
			EnvironmentError: "shell did not realise",
		},
	})
	f.pass()
	f.restart()
	f.pass()
	next := f.grant(triager, 5)
	if !strings.Contains(next.Brief, "Typed need from attempt 3") {
		t.Fatalf("triage brief lost the debugger's stop: %s", next.Brief)
	}
}

// Inject a historical settlement that bypasses the current controller.
func (f *fixture) settleHistoricalStop(role, kind, suggest string, edit func(string) string) {
	f.t.Helper()
	ctx := f.t.Context()
	a, err := f.store.GrantAttempt(ctx, controlplane.Grant{WorkItem: f.key.ID, Role: role})
	if err != nil {
		f.t.Fatal(err)
	}
	stop := reportStop(f.t, controlplane.LeaseGrant{Role: role}, kind, suggest).Result
	if edit != nil {
		stop.Body = []byte(edit(string(stop.Body)))
	}
	if _, ok, err := f.store.EndAttempt(ctx, a.ID, *stop); err != nil || !ok {
		f.t.Fatalf("historical stop accepted = %v, error = %v", ok, err)
	}
	if ok, err := f.store.SettleApplied(ctx, a.ID); err != nil || !ok {
		f.t.Fatalf("historical stop applied = %v, error = %v", ok, err)
	}
}

func (f *fixture) requireStopHold(gh *stopHoldGitHub, want ...string) {
	f.t.Helper()
	holds, err := decisions.ListHolds(f.t.Context(), f.store)
	if err != nil || len(holds) != 1 || holds[0].Category != decisions.HoldStop || !holds[0].Active() {
		f.t.Fatalf("holds = %+v, error = %v", holds, err)
	}
	if len(gh.comments) != 1 || len(gh.labels) != 1 {
		f.t.Fatalf("hold = %v, comments = %v", gh.labels, gh.comments)
	}
	for _, part := range want {
		if !strings.Contains(gh.comments[0].Body, part) {
			f.t.Errorf("hold missing %q in %s", part, gh.comments[0].Body)
		}
	}
}

// Two unsuccessful planners on a planner-first route must hold the original
// stop instead of triggering the ordinary debugger fallback.
func TestWorkItemHoldsAfterPlannerFailuresOnStop(t *testing.T) {
	f := setup(t)
	gh := f.setupStopHolds()
	f.repo.prs = []github.PR{{Number: 42, State: "CLOSED", HeadOID: "closed-head"}}
	f.pass()
	author := f.grant(implementer, 1)
	f.sync(reportStop(t, author, "handover", "split"))
	f.pass()
	f.pass()

	first := f.grant(planner, 2)
	f.sync(controlplane.AttemptReport{
		ID:         first.ID,
		Generation: first.Generation,
		Result:     &controlplane.AttemptResult{Outcome: measures.OutcomeFailed},
	})
	f.pass()
	f.pass()
	second := f.grant(planner, 3)
	f.now = f.now.Add(second.TimeLeft + time.Second)
	f.sync(controlplane.AttemptReport{ID: second.ID, Generation: second.Generation})
	f.restart()
	for range 6 {
		f.pass()
		f.noGrant()
	}
	f.phase(WaitMaintainer)
	f.requireAttempts(3)
	f.requireStopHold(gh, "## Action needed: "+stopMissing, "The fixture fails.", "ended without a plan")
}

// A retry handover or mechanical stop by a fallback planner must keep
// planning exclusive, even when a closed PR would normally make work ready.
func TestWorkItemPlannerFirstRetries(t *testing.T) {
	for _, complete := range []bool{true, false} {
		name := "fail after retries"
		if complete {
			name = "complete after retries"
		}
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			gh := f.setupStopHolds()
			f.repo.prs = []github.PR{{Number: 42, State: "CLOSED", HeadOID: "closed-head"}}
			f.pass()
			author := f.grant(implementer, 1)
			f.sync(reportStop(t, author, "handover", "split"))
			f.pass()
			f.pass()
			for generation := int64(2); generation <= 3; generation++ {
				p := f.grant(planner, generation)
				f.sync(reportStop(t, p, "handover", "retry"))
				f.pass()
				f.restart()
				f.pass()
			}
			p := f.grant(planner, 4)
			f.sync(controlplane.AttemptReport{
				ID:         p.ID,
				Generation: p.Generation,
				Result:     &controlplane.AttemptResult{Outcome: measures.OutcomeStopped},
			})
			f.pass()
			f.pass()
			p = f.grant(planner, 5)
			if complete {
				f.repo.prs = []github.PR{{Number: 43, State: "OPEN", HeadOID: "open-head", Author: github.Actor{ID: botAccount}}}
				f.uploadPlan(p, planText)
				f.sync(controlplane.AttemptReport{ID: p.ID, Generation: p.Generation, Result: harnessResult(t, planResult)})
				f.pass()
				f.pass()
				f.grant(implementer, 6)
				return
			}
			for generation := int64(5); generation <= 6; generation++ {
				if generation == 6 {
					p = f.grant(planner, generation)
				}
				f.sync(controlplane.AttemptReport{
					ID:         p.ID,
					Generation: p.Generation,
					Result:     &controlplane.AttemptResult{Outcome: measures.OutcomeFailed},
				})
				f.pass()
				f.pass()
			}
			for range 6 {
				f.pass()
				f.noGrant()
			}
			f.phase(WaitMaintainer)
			f.requireAttempts(6)
			f.requireStopHold(gh, "## Action needed: "+stopMissing, "ended without a plan")
		})
	}
}

// An old stop must not win over a later successful planner or an author
// delivery on the App's pull request after upgrading.
func TestWorkItemIgnoresSupersededStop(t *testing.T) {
	f := setup(t)
	gh := f.setupStopHolds()
	f.settleHistoricalStop(planner, "prerequisite", "", nil)

	plan, err := f.store.GrantAttempt(t.Context(), controlplane.Grant{
		WorkItem: f.key.ID,
		Role:     planner,
		Runner:   "worker",
	})
	if err != nil {
		t.Fatal(err)
	}
	p := controlplane.LeaseGrant{ID: plan.ID, Generation: plan.Generation, Role: planner}
	f.uploadPlan(p, planText)
	f.sync(controlplane.AttemptReport{ID: p.ID, Generation: p.Generation, Result: harnessResult(t, planResult)})
	f.pass()
	f.pass()
	a := f.grant(implementer, 3)
	f.sync(controlplane.AttemptReport{ID: a.ID, Generation: a.Generation, Result: harnessResult(t, `{"status":"done"}`)})
	f.repo.prs = []github.PR{{Number: 42, HeadOID: "delivered", State: "OPEN", Author: github.Actor{ID: botAccount}}}
	f.pass()
	f.restart()
	f.pass()
	f.phase(WaitChecks)
	f.noGrant()
	f.requireAttempts(3)
	holds, err := decisions.ListHolds(t.Context(), f.store)
	if err != nil || len(holds) != 0 || len(gh.comments) != 0 {
		t.Fatalf("superseded stop raised a hold: %v, %v, %v", holds, gh.comments, err)
	}
}

// A later applied retry or environment stop supersedes older triage work.
func TestWorkItemIgnoresStopSupersededByNonqualifyingStop(t *testing.T) {
	for _, tc := range []struct{ kind, suggest string }{{"handover", "retry"}, {"environment", ""}} {
		t.Run(tc.kind, func(t *testing.T) {
			f := setup(t)
			gh := f.setupStopHolds()
			f.settleHistoricalStop(planner, "prerequisite", "", nil)
			f.settleHistoricalStop(planner, tc.kind, tc.suggest, nil)
			f.pass()
			f.phase(ToPlan)
			f.grant(planner, 3)
			if len(gh.comments) != 0 || len(gh.labels) != 0 {
				t.Fatalf("superseded stop requested a hold: %+v", gh)
			}
		})
	}
}

// Reject holding a valid stored stop solely because a later template adds
// an inactive field.
func TestWorkItemRoutesHistoricalStopWithoutJourney(t *testing.T) {
	for _, role := range []string{planner, implementer} {
		t.Run(role, func(t *testing.T) {
			f := setup(t)
			gh := f.setupStopHolds()
			f.settleHistoricalStop(role, "prerequisite", "", func(body string) string {
				// Journey is the first property of the planner's marshaled object.
				withoutJourney := strings.NewReplacer(`,"journey":null`, "", `"journey":null,`, "").Replace(body)
				if !strings.Contains(body, `"journey":null`) || strings.Contains(withoutJourney, `"journey"`) {
					t.Fatalf("could not remove journey from fixture: %s", withoutJourney)
				}
				return withoutJourney
			})
			f.pass()
			f.phase(ToTriage)
			f.grant(triager, 2)
			holds, err := decisions.ListHolds(t.Context(), f.store)
			if err != nil || len(holds) != 0 || len(gh.comments) != 0 || len(gh.labels) != 0 {
				t.Fatalf("historical stop raised a hold: %v, %v, %v, %v", holds, gh.comments, gh.labels, err)
			}
		})
	}
}

// A corrupt applied result must neither escape routing nor supply hold text.
func TestWorkItemHoldsInvalidStoredStop(t *testing.T) {
	f := setup(t)
	gh := f.setupStopHolds()
	f.settleHistoricalStop(planner, "maintainer", "", func(body string) string {
		return strings.Replace(body, stopMissing, "   ", 1)
	})
	for range 3 {
		f.pass()
		f.noGrant()
	}
	f.phase(WaitMaintainer)
	f.requireAttempts(1)
	f.requireStopHold(gh, "## Action needed: "+invalidStopHeading)
	if strings.Contains(gh.comments[0].Body, "Grant the fixture access.") {
		t.Fatalf("hold exposed fields from the invalid need: %s", gh.comments[0].Body)
	}
}

// An empty reported kind must not hide an invalid stored agent stop.
func TestWorkItemHoldsStoredStopWithoutReportedKind(t *testing.T) {
	f := setup(t)
	gh := f.setupStopHolds()
	f.settleHistoricalStop(planner, "", "", nil)
	for range 6 {
		f.pass()
		f.noGrant()
	}
	f.restart()
	f.pass()
	f.noGrant()
	f.phase(WaitMaintainer)
	f.requireAttempts(1)
	f.requireStopHold(gh, "## Action needed: "+invalidStopHeading)
}

// A valid heading alone does not make an applied stop's required prose
// usable. Reject whitespace in every required explanation field.
func TestWorkItemHoldsBlankStoredNeedEvidence(t *testing.T) {
	for _, tc := range []struct{ kind, suggest, field, value string }{
		{"prerequisite", "", "blocks", "The fixture cannot run."},
		{"prerequisite", "", "why", "It requires a separate change."},
		{"design", "", "blocks", "The fixture cannot run."},
		{"design", "", "why", "It requires a separate change."},
		{"handover", "split", "tried", "Tried both paths."},
		{"handover", "split", "state", "The fixture fails."},
		{"handover", "split", "concluded", "The contract needs work."},
	} {
		t.Run(tc.kind+"/"+tc.field, func(t *testing.T) {
			f := setup(t)
			gh := f.setupStopHolds()
			f.settleHistoricalStop(planner, tc.kind, tc.suggest, func(body string) string {
				return strings.Replace(body, tc.value, "   ", 1)
			})
			for range 6 {
				f.pass()
				f.noGrant()
			}
			f.phase(WaitMaintainer)
			f.requireAttempts(1)
			f.requireStopHold(gh, "## Action needed: "+invalidStopHeading)
			if strings.Contains(gh.comments[0].Body, stopMissing) {
				t.Fatalf("hold exposed fields from invalid need: %s", gh.comments[0].Body)
			}
		})
	}
}

const largeHandoverBytes = 3 * 4000 * len("🧪")

func (f *fixture) largeHandovers(handovers int, suggest string) {
	f.t.Helper()
	rewrite := strings.NewReplacer(
		"Tried both paths.", strings.Repeat("🧪", 4000),
		"The fixture fails.", strings.Repeat("🧪", 4000),
		"The contract needs work.", strings.Repeat("🧪", 4000),
	)
	for range handovers {
		f.settleHistoricalStop(implementer, "handover", suggest, rewrite.Replace)
	}
}

// Individually valid handovers can exceed the transport's aggregate limit.
// A repeatedly unsendable lease would leave the WorkItem stalled in triage.
func (f *fixture) oversizedHandovers(suggest string) int {
	f.t.Helper()
	const handovers = apitransport.MaxMessageSize/largeHandoverBytes + 1
	f.largeHandovers(handovers, suggest)
	return handovers
}

func TestWorkItemHoldsOversizedTriageBrief(t *testing.T) {
	f := setup(t)
	gh := f.setupStopHolds()
	handovers := f.oversizedHandovers("retry")
	f.settleHistoricalStop(implementer, "prerequisite", "", nil)
	for range 3 {
		f.pass()
		f.noGrant()
	}
	f.restart()
	for range 3 {
		f.pass()
		f.noGrant()
	}
	f.phase(WaitMaintainer)
	f.requireAttempts(handovers + 1)
	f.requireStopHold(gh, "## Action needed: "+stopMissing, "The fixture cannot run.", oversizedTriageReason)
	gh.labelReads = 0
	f.pass()
	if gh.labelReads != 1 {
		t.Fatalf("attempt-stop label reads in one pass = %d, want 1", gh.labelReads)
	}
}

// Reject a preflight that counts the brief but misses the configured commands
// carried by the lease, leaving API admission to defer it on every sync.
func TestWorkItemHoldsTriageLeaseOversizedByTarget(t *testing.T) {
	const configBytes = apitransport.MaxMessageSize * 3 / 4
	const syncAnswerReserve = 64 << 10
	// Leave ample space for headings, attempt history and the reserve in the
	// brief-only check, while exceeding the transport limit with the config.
	const handovers = (apitransport.MaxMessageSize - syncAnswerReserve - configBytes/2) / largeHandoverBytes
	f := setup(t, `[gates.large]
command = ["check"`+strings.Repeat(`, "`+strings.Repeat("x", 4096)+`"`, configBytes/4096)+`]
timeout = "1m"
`)
	gh := f.setupStopHolds()
	f.largeHandovers(handovers, "retry")
	f.settleHistoricalStop(implementer, "prerequisite", "", nil)

	// Keep this a configuration-size regression even if the reply reserve
	// changes. The brief without the target fields must still fit.
	grant := controlplane.Grant{WorkItem: f.key.ID, Role: triager, Profile: "fixture/plan/high", StartHead: defaultHead}
	facts := Facts{Attempts: f.requireAttempts(handovers + 1)}
	brief, admitted, err := f.brief(t.Context(), itemRecord{Issue: issueNumber}, facts, &grant, nil, int64(handovers+2), "ready", "Done when")
	if err != nil || !admitted {
		t.Fatalf("brief admitted = %v, error = %v", admitted, err)
	}
	if !apiserver.LeaseFits(controlplane.LeaseGrant{
		Role:      grant.Role,
		Profile:   grant.Profile,
		Brief:     brief,
		Slots:     map[string]int{"agent": 1},
		StartHead: grant.StartHead,
	}) || len(brief)+configBytes <= apitransport.MaxMessageSize {
		t.Fatalf("brief of %d bytes must fit alone and exceed the API limit with %d configuration bytes", len(brief), configBytes)
	}

	server, err := apiserver.NewServer("maintainer-token", map[string]string{"worker": "runner-token"},
		func() (*controlplane.Store, error) { return f.store, nil }, func() *controlplane.Leases { return f.leases })
	if err != nil {
		t.Fatal(err)
	}
	api := apiv1.NewAPIClient(apitest.Connect(t, server))
	ctx := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer runner-token")
	for range 6 {
		f.pass()
		reply, err := api.Sync(ctx, &apiv1.SyncRequest{
			Labels:    []string{"fixture"},
			FreeSlots: map[string]int32{"agent": 1},
		})
		if err != nil || len(reply.GetGranted()) != 0 {
			t.Fatalf("sync granted %d leases, error = %v", len(reply.GetGranted()), err)
		}
	}
	f.phase(WaitMaintainer)
	f.requireAttempts(handovers + 1)
	f.requireStopHold(gh, "## Action needed: "+stopMissing, oversizedTriageReason)
}

// Reject polling only the current stop when a spend release changes its
// route from an oversized triage to planning.
func TestWorkItemReleasesOverlappingHolds(t *testing.T) {
	for _, first := range []decisions.HoldCategory{decisions.HoldSpend, decisions.HoldStop} {
		name := "SpendReleasedFirst"
		if first == decisions.HoldStop {
			name = "StopReleasedFirst"
		}
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			gh := f.setupStopHolds()
			f.planFirst()
			handovers := f.oversizedHandovers("split")
			// The historical attempts use the store's wall clock.
			f.now = time.Now().Add(time.Second)
			for range 6 {
				f.pass()
				f.noGrant()
			}
			f.phase(WaitMaintainer)
			f.requireStopHold(gh, oversizedTriageReason)

			req := decisions.HoldRequest{Number: issueNumber, Category: decisions.HoldSpend, Cause: "fixture", What: "Spend cap reached."}
			stepSpend := func(want decisions.HoldState) {
				t.Helper()
				state, after, err := f.decisions.Hold(t.Context(), req)
				if err != nil || state != want {
					t.Fatalf("spend hold = %q, want %q (error %v)", state, want, err)
				}
				f.now = f.now.Add(after)
			}
			for range 6 {
				stepSpend(decisions.Held)
			}
			checkHolds := func(stop, spend string) {
				t.Helper()
				holds, err := decisions.ListHolds(t.Context(), f.store)
				if err != nil || len(holds) != 2 ||
					!slices.ContainsFunc(holds, func(h decisions.HoldView) bool { return h.Category == decisions.HoldStop && h.Phase == stop }) ||
					!slices.ContainsFunc(holds, func(h decisions.HoldView) bool { return h.Category == decisions.HoldSpend && h.Phase == spend }) {
					t.Fatalf("holds = %+v, want stop %q and spend %q (error %v)", holds, stop, spend, err)
				}
			}
			checkHolds("open", "open")
			if len(gh.labels) != 1 {
				t.Fatalf("labels = %v, want an action-needed label", gh.labels)
			}
			gh.labels = nil
			if first == decisions.HoldSpend {
				stepSpend(decisions.Released)
			} else {
				f.pass()
				checkHolds("released", "open")
				f.pass()
				f.phase(WaitMaintainer)
				f.noGrant()
				stepSpend(decisions.Released)
			}
			for range 6 {
				f.pass()
			}
			checkHolds("released", "released")
			f.phase(ToImplement)
			// A released stop is resolved. The next split handover requires
			// planning because the release reset the earlier plan's cutoff.
			author := f.grant(implementer, int64(handovers+2))
			f.sync(reportStop(t, author, "handover", "split"))
			f.pass()
			f.pass()
			f.phase(ToPlan)
			f.grant(planner, author.Generation+1)
		})
	}
}
