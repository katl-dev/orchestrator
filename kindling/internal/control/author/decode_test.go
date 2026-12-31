package author_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author/authortest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/roles/rolestest"
)

func TestDecodeImplementerNeeds(t *testing.T) {
	tmpl := authortest.Template()
	for name, want := range map[string]ledger.Need{
		"environment": {Kind: ledger.NeedEnvironment, Summary: "jq is missing", Tools: []string{"jq"}},
		"handover":    {Kind: ledger.NeedHandover, Summary: "stuck", What: "tried a", Why: "concluded b", State: "works", Suggest: "split"},
		"design":      {Kind: ledger.NeedDesign, Summary: "decide", What: "blocks", Why: "why", Issue: 12},
		"maintainer":  {Kind: ledger.NeedMaintainer, Summary: "sign in", What: "blocks", Why: "why", Category: "access", Do: "log in"},
	} {
		t.Run(name, func(t *testing.T) {
			got, problems := author.DecodeImplementer(tmpl, json.RawMessage(templated(t, author.ImplementerResult{Status: "stopped", Need: want})), nil)
			if len(problems) != 0 {
				t.Fatalf("problems %q", problems)
			}
			if want.Kind == ledger.NeedEnvironment {
				// The template gives an environment need no explanation to carry over.
				want.What, want.Why = "jq is missing", "The development shell lacks jq."
			}
			if got.Status != "stopped" || marshal(t, got.Need) != marshal(t, want) {
				t.Errorf("need %s, want %s", marshal(t, got.Need), marshal(t, want))
			}
			if want.Kind == ledger.NeedEnvironment {
				if p := answers.ValidateNeed(config.RoleImplementer, got.Need); len(p) != 0 {
					t.Errorf("translated environment need refused: %q", p)
				}
			}
		})
	}
}

func TestDecodeImplementerRefusesWhatTheTemplateRefuses(t *testing.T) {
	tmpl := authortest.Template()
	_, problems := author.DecodeImplementer(tmpl, json.RawMessage(`{"status":"done"}`), nil)
	if len(problems) == 0 || !strings.Contains(strings.Join(problems, "\n"), "summary: required property is missing") {
		t.Errorf("problems %q, want the path and reason of the first missing property", problems)
	}
}

// Reject reading malformed reports as empty or sending an older result back
// for a repair because it predates the field.
func TestDecodeImplementerConsolidated(t *testing.T) {
	for _, test := range []struct {
		field string
		want  []string
		bad   bool
	}{
		{field: ""},
		{field: `"consolidated":null,`},
		{field: `"consolidated":[],`},
		{field: `"consolidated":["architecture-1a2b3c4d5e6f"],`, want: []string{"architecture-1a2b3c4d5e6f"}},
		{field: `"consolidated":"architecture-1a2b3c4d5e6f",`, bad: true},
		{field: `"consolidated":[null],`, bad: true},
	} {
		raw := strings.Replace(doneJSON(t), "{", "{"+test.field, 1)
		got, problems := author.DecodeImplementer(authortest.Template(), json.RawMessage(raw), nil)
		if test.bad {
			if len(problems) != 1 || !strings.HasPrefix(problems[0], "consolidated") {
				t.Errorf("%q produced %v, want a problem naming consolidated", test.field, problems)
			}
		} else if len(problems) != 0 || !slices.Equal(got.Consolidated, test.want) {
			t.Errorf("%q produced %v with problems %v, want %v", test.field, got.Consolidated, problems, test.want)
		}
	}
}

func templated(t testing.TB, r author.ImplementerResult) string {
	t.Helper()
	s, err := authortest.Render(r)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func marshal(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func doneJSON(t *testing.T, followUps ...map[string]any) string {
	t.Helper()
	return rolestest.Implementer(map[string]any{"follow_ups": append([]map[string]any{}, followUps...)})
}

func TestDecodeImplementerTranslatesTheTemplateResult(t *testing.T) {
	tmpl := authortest.Template()
	raw := `{
	  "status": "done", "summary": "Does the thing.",
	  "commit": {"subject": "Do the thing", "body": "Because it matters."},
	  "risks": ["The cache may go stale."],
	  "decisions": [],
	  "follow_ups": [
	    {"key": "group", "title": "Group the work", "body": "Group.\n\n**Done when:** grouped.", "kind": "epic", "areas": ["area/x"],
	     "parent": null, "parent_draft": null, "after": [], "blocked_by": [], "blocks": [], "workflow": null},
	    {"key": "first", "title": "First part", "body": "First.", "kind": "task", "areas": [],
	     "parent": null, "parent_draft": "group", "after": [], "blocked_by": [9], "blocks": [],
	     "workflow": {"start": "A running cluster", "commands": "seter issue graph --snapshot snapshot.json",
	      "progress": "The issue counts appear.", "errors": "Supply a readable snapshot.", "end": "The counts are shown."}},
	    {"key": "second", "title": "Second part", "body": "Second.", "kind": "task", "areas": [],
	     "parent": null, "parent_draft": "group", "after": ["first"], "blocked_by": [], "blocks": [4], "workflow": null}
	  ],
	  "need": null, "met": null, "journey": null, "workflow": null}`
	got, problems := author.DecodeImplementer(tmpl, json.RawMessage(raw), nil)
	if len(problems) != 0 {
		t.Fatalf("problems %q", problems)
	}
	if got.CommitSubject != "Do the thing" || got.CommitBody != "Because it matters." ||
		!strings.HasPrefix(got.Summary, "Does the thing.") || !strings.Contains(got.Summary, "Risks:\n- The cache may go stale.") {
		t.Errorf("commit and summary = %q, %q, %q", got.CommitSubject, got.CommitBody, got.Summary)
	}
	if len(got.Drafts) != 3 {
		t.Fatalf("%d drafts, want 3", len(got.Drafts))
	}
	// A one-based position and not a zero-based one, and the key's position
	// rather than its own.
	if d := got.Drafts[1]; d.ParentDraft != 1 || !slices.Equal(d.BlockedBy, []int{9}) {
		t.Errorf("first = %+v", d)
	}
	if d := got.Drafts[2]; d.ParentDraft != 1 || !slices.Equal(d.After, []int{2}) || !slices.Equal(d.Blocks, []int{4}) {
		t.Errorf("second = %+v", d)
	}
	if d := got.Drafts[0]; d.ParentDraft != 0 || d.Parent != 0 || len(d.After) != 0 {
		t.Errorf("group = %+v", d)
	}
	// Each follow-up keeps its own workflow, and a null one stays nil.
	workflow := roles.OperatorWorkflow{
		Start:    "A running cluster",
		Commands: "seter issue graph --snapshot snapshot.json",
		Progress: "The issue counts appear.",
		Errors:   "Supply a readable snapshot.",
		End:      "The counts are shown.",
	}
	if w := got.Drafts[1].Workflow; w == nil || *w != workflow {
		t.Errorf("first workflow = %+v, want %+v", w, workflow)
	}
	if got.Drafts[0].Workflow != nil || got.Drafts[2].Workflow != nil {
		t.Errorf("workflows = %+v, %+v, want nil", got.Drafts[0].Workflow, got.Drafts[2].Workflow)
	}
	// A brief shows the drafts in the template's shape, and a result that
	// returns them unchanged decodes to the same workflows.
	again, problems := author.DecodeImplementer(tmpl, json.RawMessage(templated(t, author.ImplementerResult{
		Status:        ledger.OutcomeDone,
		Summary:       "Does the thing.",
		CommitSubject: "Do the thing",
		CommitBody:    "Because it matters.",
		Drafts:        got.Drafts,
	})), got.Drafts)
	if len(problems) != 0 {
		t.Fatalf("round trip problems %q", problems)
	}
	for i, d := range again.Drafts {
		if marshal(t, d.Workflow) != marshal(t, got.Drafts[i].Workflow) {
			t.Errorf("round trip draft %d workflow = %+v, want %+v", i, d.Workflow, got.Drafts[i].Workflow)
		}
	}
}
