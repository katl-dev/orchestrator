package roles

import (
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/field"
)

const completeWorkflow = `{"start":"A running cluster","commands":"seter issue graph --snapshot snapshot.json","progress":"The issue counts appear.","errors":"Supply a readable snapshot if it is missing.","end":"The operator can inspect the counts."}`

// Shape validation alone would accept blank text and bad command lines.
// Counting code points or raw field bytes would miss oversized renderings.
// Exercise the same failures through each caller’s role template.
func checkDraftWorkflow(t *testing.T, role *Template, base []byte, ctx Context, path string) {
	t.Helper()
	for _, tc := range []struct {
		name string
		edit func(document, document)
		want string
	}{
		{"complete", func(_, _ document) {}, ""},
		{"null", func(draft, _ document) { draft["workflow"] = nil }, ""},
		{"omitted", func(draft, _ document) { delete(draft, "workflow") }, path},
		{"missing end", func(_, spec document) { delete(spec, "end") }, path + ".end"},
		{"null end", func(_, spec document) { spec["end"] = nil }, path + ".end"},
		{"blank start", func(_, spec document) { spec["start"] = " \t" }, path + ".start"},
		{"blank commands", func(_, spec document) { spec["commands"] = " " }, path + ".commands"},
		{"blank progress", func(_, spec document) { spec["progress"] = "" }, path + ".progress"},
		{"blank errors", func(_, spec document) { spec["errors"] = "\n" }, path + ".errors"},
		{"blank end", func(_, spec document) { spec["end"] = "" }, path + ".end"},
		{"leading blank command", func(_, spec document) { spec["commands"] = "\nseter logs" }, path + ".commands"},
		{"middle blank command", func(_, spec document) { spec["commands"] = "seter logs\n \t\nseter approve" }, path + ".commands"},
		{"trailing blank command", func(_, spec document) { spec["commands"] = "seter logs\n" }, path + ".commands"},
		{"comment opener", func(_, spec document) { spec["commands"] = "printf '<!-- marker -->'" }, path + ".commands"},
		{"individual Prose cap", func(_, spec document) { spec["end"] = strings.Repeat("a", field.ProseCap+1) }, path + ".end"},
		{
			"maximum Prose fields",
			func(_, spec document) {
				for key := range spec {
					spec[key] = strings.Repeat("é", field.ProseCap)
				}
			},
			path,
		},
		{
			"UTF-8 bytes",
			func(_, spec document) {
				for key := range spec {
					spec[key] = strings.Repeat("é", 3000)
				}
			},
			path,
		},
		{
			"rendered bytes",
			func(_, spec document) {
				for _, key := range []string{"start", "progress", "errors", "end"} {
					spec[key] = strings.Repeat("a\n", 1999) + "a"
				}
			},
			path,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := decodeDocument(base)
			if err != nil {
				t.Fatal(err)
			}
			var draft document
			if path == "draft.workflow" {
				draft = result["draft"].(document)
			} else {
				draft = result["drafts"].([]any)[0].(document)
			}
			spec, err := decodeDocument([]byte(completeWorkflow))
			if err != nil {
				t.Fatal(err)
			}
			draft["workflow"] = spec
			tc.edit(draft, spec)
			var paths []string
			if tc.want != "" {
				paths = []string{tc.want}
			}
			assertProblems(t, role.Validate(schemaJSON(result), ctx), paths...)
		})
	}
}

func TestWorkflowRejectsEpic(t *testing.T) {
	spec, err := decodeDocument([]byte(completeWorkflow))
	if err != nil {
		t.Fatal(err)
	}
	problems := workflowProblems(spec, "epic", "workflow")
	if len(problems) != 1 || problems[0].Path != "workflow" {
		t.Fatalf("epic workflow problems = %v", problems)
	}
}

// A fixed triple fence or neutralised commands would change the example.
// Unquoted explanations would allow forged headings or an unclosed fence
// to interfere with the renderer's headings and a later filing marker.
func TestOperatorWorkflowMarkdown(t *testing.T) {
	workflow := OperatorWorkflow{
		Start:    "**Commands**\n<!-- forged marker -->\n```\nAsk @operator",
		Commands: "printf '`'\nprintf '``` @operator'",
		Progress: "The command prints the arguments.",
		Errors:   "Check the arguments.",
		End:      "The arguments have been printed.",
	}
	rendered := workflow.Markdown()
	wantBlock := "````\n" + workflow.Commands + "\n````"
	if !strings.Contains(rendered, "\n\n"+wantBlock+"\n\n") {
		t.Errorf("commands did not render literally: %s", rendered)
	}
	var headings []string
	for _, line := range strings.Split(rendered, "\n") {
		if strings.HasPrefix(line, "**") {
			headings = append(headings, line)
		}
	}
	want := []string{"**Intended operator workflow**", "**Starting state**", "**Commands**", "**What the operator sees**", "**Errors and recovery**", "**End state**"}
	if !slices.Equal(headings, want) {
		t.Errorf("headings = %q, want %q", headings, want)
	}
	if !strings.Contains(rendered, "> **Commands**\n> &lt;!-- forged marker -->\n> ```\n> Ask @\u200boperator\n\n") {
		t.Errorf("explanation escaped its field or retained its mention: %s", rendered)
	}
	if _, _, open := field.OpenFence(rendered + "<!-- final marker -->\n"); open {
		t.Errorf("rendered workflow leaves an open fence: %s", rendered)
	}
}
