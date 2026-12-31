package workitem

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/roles"
)

func draftWorkflowJSON(t *testing.T, operation string) string {
	t.Helper()
	data, err := json.Marshal(workflowRoute(operation))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (g *groomFixture) checkFiledWorkflow(number int, key, command string) {
	g.t.Helper()
	workflows, err := g.filer.Workflows(g.t.Context(), number)
	if err != nil {
		g.t.Fatal(err)
	}
	if key == "" {
		if (workflows.Original != nil && workflows.Original.Workflow != nil) || len(workflows.Proposals) != 0 {
			g.t.Fatalf("#%d received an unrelated workflow: %+v", number, workflows)
		}
		return
	}
	draft := workflows.Original
	if draft == nil || draft.Key != key || draft.Workflow == nil || draft.Workflow.Commands != command {
		g.t.Fatalf("#%d original draft = %+v, want %s with %q", number, draft, key, command)
	}
}

// Reject retaining an old workflow on replacement, dropping it in the preview
// or at filing, and copying it to the design sibling or a move destination.
func TestDesignerDraftWorkflows(t *testing.T) {
	const task = `{"key":"recover-worker","kind":"task","title":"Recover worker","body":"**Done when:** A stopped worker starts again.","areas":[],"parent":null,"parent_draft":null,"after":[],"blocked_by":[],"blocks":[],"workflow":%s}`
	const design = `{"key":"retention-policy","kind":"design","title":"Choose snapshot retention","body":"**Done when:** Retention tiers are decided.","areas":[],"parent":null,"parent_draft":null,"after":[],"blocked_by":[],"blocks":[],"workflow":null}`
	for _, tc := range []struct {
		role, result string
	}{
		{"designer", `{"status":"done","commit":{"subject":"Design worker recovery","body":"Settle the recovery route."},"drafts":[%s]}`},
		{"designer-closure", `{"status":"close","reason":"The new task accounts for recovery. Retention transfers to #12.","moves":[{"issue":12,"revision":"revision","body":"**Done when:** Retention protects snapshots."}],"drafts":[%s]}`},
	} {
		t.Run(tc.role, func(t *testing.T) {
			g := setupGroom(t, "", 0)
			g.seed(8, "Operate workers reliably", "**Done when:** Operators can administer their workers.")
			g.api.Issues[len(g.api.Issues)-1].IssueType = issues.EpicType
			g.api.Parents[issueNumber] = github.IssueRef{Number: 8, Repository: "o/r"}
			read := func(drafts string) designerDrafts {
				t.Helper()
				result := harnessResult(t, fmt.Sprintf(tc.result, drafts))
				got, err := readDesignerDrafts(tc.role, result.Body, roles.Context{RequiredSection: "Done when"})
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			old := read(fmt.Sprintf(task, draftWorkflowJSON(t, "start")))
			oldPreview, err := old.preview()
			if err != nil || !strings.Contains(oldPreview, "worker start example") {
				t.Fatalf("initial preview = %q, %v", oldPreview, err)
			}
			cleared := read(fmt.Sprintf(task, "null"))
			clearedPreview, err := cleared.preview()
			if err != nil || strings.Contains(clearedPreview, "Intended operator workflow") {
				t.Fatalf("cleared preview = %q, %v", clearedPreview, err)
			}
			current := read(design + "," + fmt.Sprintf(task, draftWorkflowJSON(t, "restart")))
			preview, err := current.preview()
			before, marked, found := strings.Cut(preview, "### `recover-worker`")
			if err != nil || !found || strings.Contains(before, "Intended operator workflow") ||
				!strings.Contains(marked, "worker restart example") || strings.Contains(preview, "worker start example") {
				t.Fatalf("replacement preview = %q, %v", preview, err)
			}
			if _, err := readDesignerDrafts(tc.role, json.RawMessage(fmt.Sprintf(tc.result,
				strings.Replace(design, `"workflow":null`, `"workflow":`+draftWorkflowJSON(t, "stop"), 1))), roles.Context{}); err == nil {
				t.Fatal("accepted a workflow on a design draft")
			}
			file := func(drafts designerDrafts) {
				t.Helper()
				result, _, err := g.fileDesignerDrafts(t.Context(), issueNumber, drafts)
				if err != nil || result.State != filing.Filed {
					t.Fatalf("filed design drafts = %+v, %v", result, err)
				}
			}
			file(current)
			g.reopen()
			file(old) // A retry must retain the workflow that was checkpointed.
			if len(g.api.Created) != 2 || !slices.Contains(g.api.Created[1].Labels, issues.NoPlanLabel) ||
				!slices.Contains(g.api.Created[1].Labels, "workflow") || !strings.Contains(g.api.Created[1].Body, "worker restart example") ||
				slices.Contains(g.api.Created[0].Labels, "workflow") || slices.Contains(g.api.Created[0].Labels, issues.NoPlanLabel) {
				t.Fatalf("created drafts = %+v", g.api.Created)
			}
			if g.api.Parents[101].Number != 8 {
				t.Fatalf("task parent = %+v", g.api.Parents[101])
			}
			g.checkFiledWorkflow(101, "recover-worker", "worker restart example")
			cfg, _, _ := g.store.Target()
			facts, err := g.observe(t.Context(), controlplane.IssueKey(101), itemRecord{Issue: 101}, cfg, true)
			if err != nil {
				t.Fatal(err)
			}
			phase, _ := Compute(facts)
			if phase != Ready || nextRole(phase, facts) != implementer {
				t.Fatalf("Designer task starts in phase %s with role %s", phase, nextRole(phase, facts))
			}
			for _, number := range []int{issueNumber, 8, 12, 100} {
				g.checkFiledWorkflow(number, "", "")
			}
		})
	}
}

// Reject recording the prerequisite without its route or copying the route
// from an independent split part onto the source.
func TestTriageDraftWorkflows(t *testing.T) {
	const draft = `{"title":"Recover worker","body":"**Done when:** A stopped worker starts again.","workflow":%s,"blocked_by":[],"defect":"none","defect_pull_request":null}`
	const part = `{"key":%q,"title":"Recover worker","body":"**Done when:** A stopped worker starts again.","outcome":"The worker can recover.","design":"docs/design/issues.md","workflow":%s,"defect":"none","defect_pull_request":null}`
	g := setupGroom(t, "", 0)
	read := func(generation int64, body string) triageDecision {
		t.Helper()
		result := harnessResult(t, body)
		attempt := controlplane.AttemptRecord{ID: fmt.Sprintf("triage-%d", generation), Generation: generation, Result: result.Body}
		attempt.Role = triager
		attempt.Triage = &controlplane.TriageInput{Limits: &controlplane.TriageLimits{
			Origin:        issues.FilingOrigin{Generation: 1, SplitDepth: 2},
			OrdinaryLimit: 2,
		}}
		decision, err := g.readTriageDecision(t.Context(), attempt, Facts{})
		if err != nil {
			t.Fatal(err)
		}
		if err := recordTriageDecision(t.Context(), g.store, issueNumber, decision); err != nil {
			t.Fatal(err)
		}
		return decision
	}
	route := draftWorkflowJSON(t, "restart")
	read(1, fmt.Sprintf(`{"action":"task","reason":"Recovery must land first.","guidance":"Retry after recovery lands.","draft":%s,"mode":"direct","mode_reason":"The scope is local and settled."}`, fmt.Sprintf(draft, route)))
	read(2, fmt.Sprintf(`{"action":"split","reason":"Two deliveries account for the scope.","guidance":"Land the first before the second.","release_dependants":[],"parts":[%s,%s]}`,
		fmt.Sprintf(part, "first", "null"), fmt.Sprintf(part, "second", route)))
	g.reopen()
	row, err := g.store.Get(t.Context(), g.key)
	if err != nil {
		t.Fatal(err)
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		t.Fatal(err)
	}
	split := item.TriageDecisions[1]
	if len(split.SplitParts) != 2 || split.SplitParts[0].Workflow != nil ||
		split.SplitParts[1].Workflow == nil || split.SplitParts[1].Workflow.Commands != "worker restart example" ||
		len(split.Progress.Parts) != 0 || len(item.Workflows) != 0 {
		t.Fatalf("recorded split = %+v, workflow revisions = %+v", split, item.Workflows)
	}
	file := func() {
		t.Helper()
		cfg, _, _ := g.store.Target()
		result, _, err := g.fileTriagePrerequisite(t.Context(), issueNumber, item.TriageDecisions[0], cfg.Priority)
		if err != nil || result.State != filing.Filed {
			t.Fatalf("filed prerequisite = %+v, %v", result, err)
		}
	}
	file()
	g.reopen()
	file()
	if len(g.api.Created) != 1 || !slices.Contains(g.api.Created[0].Labels, "workflow") ||
		!slices.Contains(g.api.Created[0].Labels, issues.NoPlanLabel) {
		t.Fatalf("created prerequisite = %+v", g.api.Created)
	}
	g.checkFiledWorkflow(100, "triage-1-prerequisite", "worker restart example")
	created, err := g.issues.RefreshIssue(t.Context(), 100)
	if err != nil {
		t.Fatal(err)
	}
	app, err := g.client.AppAccountID(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := filing.IssueOrigin{
		Key:          fmt.Sprintf("%d/triage-1-prerequisite", issueNumber),
		FilingOrigin: issues.FilingOrigin{Generation: 2},
	}
	if origin, ok := filing.ReadLoopOrigin(created, app); !ok || origin != want {
		t.Fatalf("prerequisite origin = %+v, %t, want %+v", origin, ok, want)
	}
	g.checkFiledWorkflow(issueNumber, "", "")
}

// Reject deferring a missing acceptance section to settlement or overlooking
// one split part when the other has the target's required section.
func TestTriageDraftsUseRequiredSectionFromTarget(t *testing.T) {
	const heading = "Acceptance criteria"
	f := setup(t)
	cfg := strings.Replace(fixtureTarget, "Done when", heading, 1)
	if err := f.store.RecordTarget([]byte(cfg), defaultHead); err != nil {
		t.Fatal(err)
	}
	f.planFirst()
	author := f.grant(implementer, 2)
	f.sync(reportStop(t, author, "prerequisite", ""))
	f.pass()
	f.pass()
	grant := f.grant(triager, 3)
	if grant.ResultContext == nil || grant.ResultContext.RequiredSection != heading {
		t.Fatalf("triager lease context = %+v, want required section %q", grant.ResultContext, heading)
	}
	attempt, err := f.store.Attempt(t.Context(), grant.ID)
	if err != nil {
		t.Fatal(err)
	}
	template, err := roles.Load(triager)
	if err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, err error, path string) {
		t.Helper()
		var invalid *roles.Invalid
		if !errors.As(err, &invalid) || len(invalid.Problems) != 1 || invalid.Problems[0].Path != path ||
			!strings.Contains(invalid.Problems[0].Message, heading) {
			t.Fatalf("validation = %v, want %s to require %q", err, path, heading)
		}
	}
	const prerequisite = `{"action":"task","reason":"Recovery must land first.","guidance":"Retry after recovery lands.","blocked_by":null,"release_dependants":null,"draft":{"title":"Recover worker","body":%q,"workflow":null,"blocked_by":[],"defect":"none","defect_pull_request":null},"parts":null,"mode":"plan","mode_reason":null,"pr_disposition":null,"evidence":null,"statement":null}`
	const split = `{"action":"split","reason":"Two deliveries account for the scope.","guidance":"Land the first before the second.","blocked_by":null,"release_dependants":[],"draft":null,"parts":[%s,%s],"mode":null,"mode_reason":null,"pr_disposition":null,"evidence":null,"statement":null}`
	const part = `{"key":%q,"title":"Recover worker","body":%q,"outcome":"The worker can recover.","design":"docs/design/issues.md","workflow":null,"defect":"none","defect_pull_request":null}`
	old := "**Done when:** A stopped worker starts again."
	accepted := strings.Replace(old, "Done when", heading, 1)
	for _, tc := range []struct{ path, result string }{
		{"draft.body", fmt.Sprintf(prerequisite, old)},
		{"parts[0].body", fmt.Sprintf(split, fmt.Sprintf(part, "first", old), fmt.Sprintf(part, "second", accepted))},
		{"parts[1].body", fmt.Sprintf(split, fmt.Sprintf(part, "first", accepted), fmt.Sprintf(part, "second", old))},
	} {
		t.Run(tc.path, func(t *testing.T) {
			attempt := attempt
			attempt.Result = json.RawMessage(tc.result)
			c := roles.Context{RequiredSection: grant.ResultContext.RequiredSection}
			check(t, template.Validate(attempt.Result, c), tc.path)
			_, err := f.readTriageDecision(t.Context(), attempt, Facts{})
			check(t, err, tc.path)

			attempt.Result = json.RawMessage(strings.ReplaceAll(tc.result, old, accepted))
			if err := template.Validate(attempt.Result, c); err != nil {
				t.Fatal(err)
			}
			if _, err := f.readTriageDecision(t.Context(), attempt, Facts{}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
