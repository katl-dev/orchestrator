package roles

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/field"
)

type schemaNode struct {
	Type                 json.RawMessage
	Properties           json.RawMessage
	Required             []string
	AdditionalProperties *bool
	AnyOf                []json.RawMessage
	Items                json.RawMessage
	MaxItems             *int
	MinItems             *int
	Minimum              *int
	MaxLength            json.RawMessage
	Enum                 []any
	Description          string
}

func readSchema(t *testing.T, data json.RawMessage) schemaNode {
	t.Helper()
	var node schemaNode
	if err := json.Unmarshal(data, &node); err != nil {
		t.Fatal(err)
	}
	return node
}

func orderedProperties(t *testing.T, data json.RawMessage) ([]string, map[string]json.RawMessage) {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader(data))
	open, err := d.Token()
	if err != nil || open != json.Delim('{') {
		t.Fatalf("expected properties object, got %s (%v)", data, err)
	}
	keys := make([]string, 0)
	properties := make(map[string]json.RawMessage)
	for d.More() {
		key, err := d.Token()
		if err != nil {
			t.Fatal(err)
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			t.Fatal(err)
		}
		name := key.(string)
		keys = append(keys, name)
		properties[name] = value
	}
	return keys, properties
}

func TestEveryTemplateLoads(t *testing.T) {
	names := Names()
	if !slices.IsSorted(names) || !slices.Contains(names, "reviewer") ||
		!slices.Contains(names, "implementer") || slices.Contains(names, "common") {
		t.Fatalf("unexpected role names %v", names)
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			schema := loadRole(t, name).Schema()
			if string(readSchema(t, schema).Type) != `"object"` {
				t.Fatal("root schema is not an object")
			}
			checkStrictSchema(t, schema)
		})
	}
}

func TestPlannerPathsSchema(t *testing.T) {
	role := loadRole(t, "planner")
	root := readSchema(t, role.Schema())
	_, properties := orderedProperties(t, root.Properties)
	if !slices.Contains(root.Required, "paths") {
		t.Fatal("the schema must require paths")
	}
	paths := readSchema(t, properties["paths"])
	requireSchemaType(t, paths, "array", true)
	requireSchemaType(t, readSchema(t, paths.Items), "string", false)
	if paths.MinItems == nil || *paths.MinItems != 0 || paths.MaxItems == nil || *paths.MaxItems != 50 {
		t.Errorf("paths must allow 0 to 50 items: %s", properties["paths"])
	}
	if !strings.Contains(paths.Description, "non-null for status plan") {
		t.Errorf("paths description omits the non-null plan requirement: %q", paths.Description)
	}
}

func TestTriagerTemplate(t *testing.T) {
	role := loadRole(t, "triager")
	if role.Access != agent.ReadOnly || role.Web || role.DifferFromAuthor {
		t.Errorf("triager access = %v, web = %t, differ from author = %t", role.Access, role.Web, role.DifferFromAuthor)
	}
	_, properties := orderedProperties(t, readSchema(t, role.Schema()).Properties)
	want := []any{"retry", "existing", "task", "design", "change", "redo", "split", "close_issue", "maintainer"}
	if got := readSchema(t, properties["action"]).Enum; !slices.Equal(got, want) {
		t.Errorf("action enum = %v, want %v", got, want)
	}
	for _, tc := range []struct {
		name   string
		fields []string
	}{
		{"draft", []string{"title", "body", "workflow", "blocked_by", "defect", "defect_pull_request"}},
		{"statement", []string{"category", "missing", "blocks", "why", "steps"}},
	} {
		node := readSchema(t, properties[tc.name])
		if len(node.AnyOf) != 2 {
			t.Fatalf("%s must be nullable: %s", tc.name, properties[tc.name])
		}
		object := readSchema(t, node.AnyOf[0])
		keys, _ := orderedProperties(t, object.Properties)
		if !slices.Equal(keys, tc.fields) || !slices.Equal(object.Required, tc.fields) {
			t.Errorf("%s properties = %v, required = %v, want %v", tc.name, keys, object.Required, tc.fields)
		}
	}
}

// Reject omitting spent from the schema or offering it for any failed run.
func TestJourneyJudgeTemplate(t *testing.T) {
	role := loadRole(t, "journey-judge")
	_, properties := orderedProperties(t, readSchema(t, role.Schema()).Properties)
	judgement := readSchema(t, readSchema(t, properties["judgements"]).Items)
	_, fields := orderedProperties(t, judgement.Properties)
	answer := readSchema(t, fields["answer"])
	want := []any{"real", "flake", "environment", "spent"}
	if !slices.Equal(answer.Enum, want) {
		t.Errorf("answer enum = %v, want %v", answer.Enum, want)
	}
	const limit = "valid only when the brief says the run is a refusal"
	if !strings.Contains(strings.Join(strings.Fields(answer.Description), " "), limit) {
		t.Errorf("answer description omits the refusal requirement: %q", answer.Description)
	}
	body := strings.Join(strings.Fields(role.Body), " ")
	_, workflow, found := strings.Cut(body, "## A failed workflow run")
	workflow, _, _ = strings.Cut(workflow, "## A failed journey")
	if !found || !strings.Contains(workflow, limit) {
		t.Error("workflow-run instructions must limit spent to refusals")
	}
}

func TestInvestigatorTemplate(t *testing.T) {
	role := loadRole(t, "investigator")
	if role.Access != agent.Write || !role.Web || role.DifferFromAuthor ||
		!slices.Equal(role.Paths, []string{"documentation"}) || role.Credentials != nil {
		t.Fatalf("unexpected investigator role settings: %+v", role)
	}
}

func checkStrictSchema(t *testing.T, data json.RawMessage) {
	t.Helper()
	node := readSchema(t, data)
	if node.MaxLength != nil {
		t.Errorf("maxLength is not supported: %s", data)
	}
	if string(node.Type) == `"object"` {
		keys, properties := orderedProperties(t, node.Properties)
		if node.AdditionalProperties == nil || *node.AdditionalProperties || node.Required == nil ||
			!slices.Equal(keys, node.Required) || len(keys) != len(properties) {
			t.Errorf("object does not require exactly its properties: %s", data)
		}
		for _, name := range keys {
			checkStrictSchema(t, properties[name])
		}
	}
	for _, variant := range node.AnyOf {
		checkStrictSchema(t, variant)
	}
	if node.Items != nil {
		checkStrictSchema(t, node.Items)
	}
}

func TestSchemaFollowsDeclaration(t *testing.T) {
	for _, name := range Names() {
		t.Run(name, func(t *testing.T) {
			role := loadRole(t, name)
			checkDeclaredObject(t, role, role.Result, readSchema(t, role.Schema()))
		})
	}
}

func checkDeclaredObject(t *testing.T, role *Template, entries []Entry, object schemaNode) {
	t.Helper()
	keys, properties := orderedProperties(t, object.Properties)
	var declared []string
	for _, entry := range entries {
		if entry.Type == "File" {
			continue
		}
		declared = append(declared, entry.Name)
		t.Run(entry.Name, func(t *testing.T) {
			node := readSchema(t, properties[entry.Name])
			if !strings.Contains(node.Description, entry.Doc) {
				t.Errorf("description %q omits %q", node.Description, entry.Doc)
			}
			if cap := entry.Cap(); cap != 0 && !strings.Contains(strings.ReplaceAll(node.Description, ",", ""), strconv.Itoa(cap)) {
				t.Errorf("description %q omits cap %d", node.Description, cap)
			}

			wantType := "object"
			switch entry.Type {
			case "Line", "Edit line", "Prose", "Choice":
				wantType = "string"
			case "Issue reference":
				wantType = "integer"
			}
			nullable := entry.Optional || entry.When != nil
			if entry.List > 0 {
				requireSchemaType(t, node, "array", nullable)
				if node.MaxItems == nil || *node.MaxItems != entry.List || node.MinItems == nil || *node.MinItems != entry.Min {
					t.Errorf("array bounds do not match declaration: %s", properties[entry.Name])
				}
				node = readSchema(t, node.Items)
				requireSchemaType(t, node, wantType, false)
			} else if wantType == "object" && nullable {
				if node.Type != nil || len(node.AnyOf) != 2 {
					t.Fatalf("expected object and null alternatives: %s", properties[entry.Name])
				}
				requireSchemaType(t, readSchema(t, node.AnyOf[1]), "null", false)
				node = readSchema(t, node.AnyOf[0])
				requireSchemaType(t, node, "object", false)
			} else {
				requireSchemaType(t, node, wantType, nullable)
			}

			switch entry.Type {
			case "Choice":
				var expected []any
				for _, value := range entry.Values {
					expected = append(expected, value)
				}
				if nullable && entry.List == 0 {
					expected = append(expected, nil)
				}
				if !slices.Equal(node.Enum, expected) {
					t.Errorf("enum = %v, want %v", node.Enum, expected)
				}
			case "Issue reference":
				if node.Minimum == nil || *node.Minimum != 1 {
					t.Error("issue reference has no positive minimum")
				}
			case "Location":
				checkBuiltInObject(t, node, []string{"path", "line"}, []string{"string", "integer"})
			case "Commit message":
				checkBuiltInObject(t, node, []string{"subject", "body"}, []string{"string", "string"})
			}
			if entry.Group != "" && entry.Group != spreadAnswerGroup {
				checkDeclaredObject(t, role, role.groups[entry.Group], node)
			}
		})
	}
	if !slices.Equal(keys, declared) {
		t.Errorf("property order = %v, want %v", keys, declared)
	}
}

func requireSchemaType(t *testing.T, node schemaNode, kind string, nullable bool) {
	t.Helper()
	if nullable {
		var types []string
		if err := json.Unmarshal(node.Type, &types); err != nil || !slices.Equal(types, []string{kind, "null"}) {
			t.Errorf("type = %s, want %q or null", node.Type, kind)
		}
	} else if string(node.Type) != strconv.Quote(kind) || len(node.AnyOf) != 0 {
		t.Errorf("type = %s, want %q", node.Type, kind)
	}
}

func checkBuiltInObject(t *testing.T, node schemaNode, names, kinds []string) {
	t.Helper()
	keys, properties := orderedProperties(t, node.Properties)
	if !slices.Equal(keys, names) {
		t.Errorf("keys = %v, want %v", keys, names)
	}
	for i, name := range names {
		field := readSchema(t, properties[name])
		requireSchemaType(t, field, kinds[i], false)
		if kinds[i] == "integer" && (field.Minimum == nil || *field.Minimum != 1) {
			t.Errorf("%s has no positive minimum", name)
		}
	}
}

func TestDerivedFromTemplateText(t *testing.T) {
	common, err := templates.ReadFile("common.md")
	if err != nil {
		t.Fatal(err)
	}
	original, err := templates.ReadFile("reviewer.md")
	if err != nil {
		t.Fatal(err)
	}
	modified := strings.NewReplacer(
		"list = 30", "list = 2",
		"max = 2000", "max = 100",
	).Replace(string(original))
	modifiedCommon := strings.Replace(string(common), `"cosmetic", "other"]`, `"cosmetic", "other", "aborted"]`, 1)
	role, err := Parse("reviewer", []byte(modifiedCommon), []byte(modified))
	if err != nil {
		t.Fatal(err)
	}
	_, properties := orderedProperties(t, readSchema(t, role.Schema()).Properties)
	findings := readSchema(t, properties["findings"])
	if findings.MaxItems == nil || *findings.MaxItems != 2 {
		t.Errorf("schema ignored the new findings bound: %s", properties["findings"])
	}
	if !strings.Contains(readSchema(t, properties["summary"]).Description, "At most 100 characters") {
		t.Error("schema ignored the new summary cap")
	}

	originalRole := loadRole(t, "reviewer")
	threeFindings := []byte(reviewResult(defectFinding, defectFinding, defectFinding))
	if err := originalRole.Validate(threeFindings, Context{}); err != nil {
		t.Fatalf("unmodified template should accept three findings: %v", err)
	}
	assertProblems(t, role.Validate(threeFindings, Context{}), "findings")
	newConsequence := []byte(reviewResult(strings.Replace(defectFinding, `"wrong_result"`, `"aborted"`, 1)))
	assertProblems(t, originalRole.Validate(newConsequence, Context{}), "findings[0].consequence")
	if err := role.Validate(newConsequence, Context{}); err != nil {
		t.Errorf("modified template rejected the new consequence: %v", err)
	}
}

func TestReviewerSchemaReportsFactsAndLineEdits(t *testing.T) {
	schema := loadRole(t, "reviewer").Schema()
	for _, name := range []string{"severity", "ground", "verdict"} {
		if bytes.Contains(schema, []byte(strconv.Quote(name)+":")) {
			t.Errorf("reviewer schema still declares %q", name)
		}
	}
	keys, root := orderedProperties(t, readSchema(t, schema).Properties)
	if !slices.Equal(keys, []string{"summary", "findings", "open_decision"}) {
		t.Errorf("reviewer result fields = %v", keys)
	}
	findingSchema := readSchema(t, readSchema(t, root["findings"]).Items)
	_, finding := orderedProperties(t, findingSchema.Properties)
	edit := readSchema(t, finding["edit"])
	requireSchemaType(t, edit, "array", true)
	if !slices.Contains(findingSchema.Required, "edit") {
		t.Error("the edit property must be present even when null")
	}
	if edit.MinItems == nil || *edit.MinItems != 1 || edit.MaxItems == nil || *edit.MaxItems != 20 {
		t.Errorf("edit must allow 1 to 20 items: %s", finding["edit"])
	}
	if !strings.Contains(edit.Description, "Null unless consequence is cosmetic.") ||
		!strings.Contains(edit.Description, "It may be null when that holds too") {
		t.Errorf("edit description omits the cosmetic null rule: %q", edit.Description)
	}
	_, fields := orderedProperties(t, readSchema(t, edit.Items).Properties)
	quote, replace := readSchema(t, fields["text"]), readSchema(t, fields["replace"])
	requireSchemaType(t, quote, "string", true)
	requireSchemaType(t, replace, "array", false)
	requireSchemaType(t, readSchema(t, replace.Items), "string", false)
	for _, node := range []schemaNode{quote, replace} {
		const rule = "One source line of at most 4000 Unicode code points, including whitespace. Horizontal tab is the only allowed control character."
		if !strings.Contains(node.Description, rule) {
			t.Errorf("edit line description omits its rule: %q", node.Description)
		}
	}
}

// A declaration's lower cap must reach both the description and validation.
func TestEditLineTemplateMaximum(t *testing.T) {
	const template = `+++
role = "example"
access = "read"
[[result]]
name = "text"
type = "Edit line"
max = %d
doc = "The quoted line."
+++
`
	common := []byte("+++\n+++\n")
	role, err := Parse("example", common, []byte(fmt.Sprintf(template, 2)))
	if err != nil {
		t.Fatal(err)
	}
	_, properties := orderedProperties(t, readSchema(t, role.Schema()).Properties)
	if description := readSchema(t, properties["text"]).Description; !strings.Contains(description, "at most 2 Unicode code points") {
		t.Errorf("schema ignored the edit line cap: %q", description)
	}
	assertProblems(t, role.Validate([]byte(`{"text":"\té"}`), Context{}))
	assertProblems(t, role.Validate([]byte(`{"text":"\téé"}`), Context{}), "text")
	if _, err := Parse("example", common, []byte(fmt.Sprintf(template, 4001))); err == nil {
		t.Error("template raised the edit line cap")
	}
}

func TestFileDeclaration(t *testing.T) {
	role, err := Parse("example", []byte("+++\n+++\n"), []byte(`+++
role = "example"
access = "read"
[[result]]
name = "report"
type = "File"
file = "report.md"
doc = "The report."
[[result]]
name = "details"
group = "details"
[[group.details]]
name = "attachment"
group = "attachment"
[[group.attachment]]
name = "notes"
type = "File"
file = "notes.md"
doc = "The notes."
+++
`))
	if err != nil {
		t.Fatal(err)
	}
	files := role.Files()
	if len(files) != 2 || files[0].File != "report.md" || files[0].Cap() != 30000 ||
		files[1].File != "notes.md" || files[1].Cap() != 30000 {
		t.Errorf("unexpected files: %+v", files)
	}
	keys, _ := orderedProperties(t, readSchema(t, role.Schema()).Properties)
	if !slices.Equal(keys, []string{"details"}) {
		t.Errorf("unexpected result fields: %v", keys)
	}
	if err := role.Validate([]byte(`{"details":{"attachment":{}}}`), Context{}); err != nil {
		t.Errorf("validation requires a file property: %v", err)
	}
}

func TestFollowUpSchema(t *testing.T) {
	_, root := orderedProperties(t, readSchema(t, loadRole(t, "implementer").Schema()).Properties)
	items := readSchema(t, readSchema(t, root["follow_ups"]).Items)
	keys, properties := orderedProperties(t, items.Properties)
	want := []string{"key", "title", "body", "kind", "areas", "parent", "parent_draft", "after", "blocked_by", "blocks", "workflow"}
	if !slices.Equal(keys, want) {
		t.Fatalf("follow-up properties = %v, want %v", keys, want)
	}
	for name, fragment := range map[string]string{
		"parent": "It may be null.",
		"blocks": "Never null: an empty list when there is none.",
		"key":    "64",
	} {
		if description := readSchema(t, properties[name]).Description; !strings.Contains(description, fragment) {
			t.Errorf("%s description %q omits %q", name, description, fragment)
		}
	}
}

// Independently declared journey objects could drift by role, and the Go
// representation must retain every property of the shared declaration.
func TestJourneySchema(t *testing.T) {
	var shared json.RawMessage
	for _, name := range []string{"planner", "implementer"} {
		role := loadRole(t, name)
		_, root := orderedProperties(t, readSchema(t, role.Schema()).Properties)
		journey := readSchema(t, root["journey"])
		if len(journey.AnyOf) != 2 {
			t.Fatalf("%s journey must be nullable: %s", name, root["journey"])
		}
		requireSchemaType(t, readSchema(t, journey.AnyOf[1]), "null", false)
		if name == "planner" {
			if !slices.Equal(readSchema(t, root["status"]).Enum, []any{"plan", "journey", "workflow", "stopped"}) ||
				!strings.Contains(journey.Description, "Required and non-null for status journey.") ||
				!strings.Contains(journey.Description, "Null unless status is plan or journey.") {
				t.Errorf("planner status or journey condition is missing: %s", root["journey"])
			}
			shared = journey.AnyOf[0]
		} else {
			if !bytes.Equal(shared, journey.AnyOf[0]) {
				t.Error("planner and implementer journey objects differ")
			}
			if !strings.Contains(journey.Description, "Null unless status is done.") {
				t.Errorf("implementer journey condition is missing: %s", root["journey"])
			}
		}
	}
	keys, properties := orderedProperties(t, readSchema(t, shared).Properties)
	want := []string{"goal", "nodes", "config", "before", "steps", "expect", "try", "mode"}
	if !slices.Equal(keys, want) {
		t.Fatalf("journey properties = %v, want %v", keys, want)
	}
	for _, name := range []string{"goal", "config", "before", "steps", "expect", "try"} {
		if description := readSchema(t, properties[name]).Description; !strings.Contains(description, "non-whitespace text") {
			t.Errorf("%s description omits nonblank rule: %q", name, description)
		}
	}
	for name, fragments := range map[string][]string{
		"nodes": {"ASCII decimal digits", "1 through 2147483647"},
		"steps": {"At least one for full mode", "may be empty for exploratory mode"},
		"mode":  {"full:", "exploratory:"},
	} {
		for _, fragment := range fragments {
			if !strings.Contains(readSchema(t, properties[name]).Description, fragment) {
				t.Errorf("%s description omits %q", name, fragment)
			}
		}
	}
	for name, bounds := range map[string][2]int{"steps": {0, 30}, "expect": {1, 30}, "try": {2, 3}} {
		node := readSchema(t, properties[name])
		if node.MinItems == nil || node.MaxItems == nil || *node.MinItems != bounds[0] || *node.MaxItems != bounds[1] {
			t.Errorf("%s has wrong bounds: %s", name, properties[name])
		}
	}
	if got := readSchema(t, properties["mode"]).Enum; !slices.Equal(got, []any{"full", "exploratory"}) {
		t.Errorf("mode enum = %v", got)
	}

	typed := reflect.TypeFor[JourneySpec]()
	if typed.NumField() != len(keys) {
		t.Fatalf("JourneySpec has %d fields, want %d", typed.NumField(), len(keys))
	}
	for _, entry := range loadRole(t, "planner").groups["journey"] {
		var fieldType reflect.Type
		for f := range typed.Fields() {
			if f.Tag.Get("json") == entry.Name {
				fieldType = f.Type
				break
			}
		}
		wantType := reflect.TypeFor[string]()
		if entry.List > 0 {
			wantType = reflect.TypeFor[[]string]()
		} else if entry.Optional {
			wantType = reflect.TypeFor[*string]()
		}
		if fieldType != wantType {
			t.Errorf("JourneySpec.%s type = %v, want %v", entry.Name, fieldType, wantType)
		}
	}
}

// The draft schemas must require the same nullable workflow. The Go type
// must retain every field, with the Prose bounds declared once.
func TestOperatorWorkflowSchema(t *testing.T) {
	var shared json.RawMessage
	for _, tc := range []struct {
		role, property string
	}{
		{"triager", "draft"},
		{"triager", "parts"},
		{"washup", "drafts"},
		{"release-planner", "drafts"},
		{"designer", "drafts"},
		{"designer-closure", "drafts"},
		{"investigator", "followups"},
	} {
		role := loadRole(t, tc.role)
		_, root := orderedProperties(t, readSchema(t, role.Schema()).Properties)
		node := readSchema(t, root[tc.property])
		var draft schemaNode
		if tc.property == "draft" {
			if len(node.AnyOf) != 2 {
				t.Fatalf("triager draft must be nullable: %s", root["draft"])
			}
			draft = readSchema(t, node.AnyOf[0])
		} else {
			draft = readSchema(t, node.Items)
		}
		keys, properties := orderedProperties(t, draft.Properties)
		if tc.role == "washup" {
			want := []string{"key", "kind", "title", "body", "workflow", "priority", "evidence", "mode", "reason"}
			if !slices.Equal(keys, want) || !slices.Equal(draft.Required, want) {
				t.Errorf("Washup draft properties = %v, required = %v, want %v", keys, draft.Required, want)
			}
		}
		workflow := readSchema(t, properties["workflow"])
		if !slices.Contains(draft.Required, "workflow") || len(workflow.AnyOf) != 2 {
			t.Fatalf("%s %s workflow must be required and nullable: %s", tc.role, tc.property, properties["workflow"])
		}
		requireSchemaType(t, readSchema(t, workflow.AnyOf[1]), "null", false)
		if !strings.Contains(workflow.Description, "null") && !strings.Contains(workflow.Description, "Null") {
			t.Errorf("%s %s workflow description omits when to use null", tc.role, tc.property)
		}
		if !strings.Contains(workflow.Description, "16,384 UTF-8 bytes") {
			t.Errorf("%s %s workflow description omits the rendered byte limit", tc.role, tc.property)
		}
		if tc.property == "draft" || tc.role == "washup" {
			for _, fragment := range []string{"task that changes an operator workflow", "defect task", "direct task", "every design, spike or epic", "on its own"} {
				if !strings.Contains(workflow.Description, fragment) {
					t.Errorf("%s workflow description omits %q", tc.role, fragment)
				}
			}
		}
		if shared == nil {
			shared = workflow.AnyOf[0]
		} else if !bytes.Equal(shared, workflow.AnyOf[0]) {
			t.Errorf("%s %s workflow differs from the common workflow object", tc.role, tc.property)
		}
	}
	object := readSchema(t, shared)
	requireSchemaType(t, object, "object", false)
	keys, properties := orderedProperties(t, object.Properties)
	want := []string{"start", "commands", "progress", "errors", "end"}
	if !slices.Equal(keys, want) || !slices.Equal(object.Required, want) {
		t.Fatalf("workflow properties = %v, required = %v, want %v", keys, object.Required, want)
	}
	for _, name := range keys {
		node := readSchema(t, properties[name])
		requireSchemaType(t, node, "string", false)
		if !strings.Contains(node.Description, "non-whitespace text") ||
			!strings.Contains(node.Description, strconv.Itoa(field.ProseCap)) {
			t.Errorf("%s omits Prose bounds or nonblank rule: %q", name, node.Description)
		}
	}
	for _, fragment := range []string{"one per line", "no blank lines", "leading and trailing newlines", "<!--"} {
		if !strings.Contains(readSchema(t, properties["commands"]).Description, fragment) {
			t.Errorf("commands description omits %q", fragment)
		}
	}

	typed := reflect.TypeFor[OperatorWorkflow]()
	entries := loadRole(t, "triager").groups["workflow"]
	if typed.NumField() != len(entries) {
		t.Fatalf("OperatorWorkflow has %d fields, want %d", typed.NumField(), len(entries))
	}
	for _, entry := range entries {
		var fieldType reflect.Type
		for f := range typed.Fields() {
			if f.Tag.Get("json") == entry.Name {
				fieldType = f.Type
				break
			}
		}
		if entry.Type != proseType || entry.Optional || entry.Cap() != field.ProseCap || fieldType != reflect.TypeFor[string]() {
			t.Errorf("OperatorWorkflow.%s must be required Prose with string representation, got %+v and %v", entry.Name, entry, fieldType)
		}
	}
}

func TestImplementerMetSchema(t *testing.T) {
	_, root := orderedProperties(t, readSchema(t, loadRole(t, "implementer").Schema()).Properties)

	enum := readSchema(t, root["status"]).Enum
	if !slices.Equal(enum, []any{"done", "workflow", "stopped", "met"}) {
		t.Errorf("status enum = %v", enum)
	}

	met := readSchema(t, root["met"])
	if len(met.AnyOf) != 2 {
		t.Fatalf("met is not nullable: %s", root["met"])
	}
	_, metFields := orderedProperties(t, readSchema(t, met.AnyOf[0]).Properties)
	if references := readSchema(t, metFields["references"]); references.MinItems == nil || *references.MinItems != 1 {
		t.Errorf("met.references has no minimum of one: %s", metFields["references"])
	}

	need := readSchema(t, readSchema(t, root["need"]).AnyOf[0])
	keys, needFields := orderedProperties(t, need.Properties)
	want := []string{"kind", "missing", "blocks", "why", "issue", "commands", "tried", "state", "concluded", "suggest", "category", "scope", "steps"}
	if !slices.Equal(keys, want) || !slices.Equal(need.Required, want) {
		t.Errorf("need properties = %v, required = %v, want %v", keys, need.Required, want)
	}
	commands := readSchema(t, needFields["commands"]).Description
	if !strings.Contains(commands, "Null unless kind is environment. When it holds, it is a list") ||
		strings.Contains(commands, "empty when there is none") {
		t.Errorf("need.commands description lacks its null rule: %q", commands)
	}
}
