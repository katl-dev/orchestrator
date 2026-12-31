package roles

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/field"
)

const defectFinding = `{"question":"defect","at":{"path":"main.go","line":2},"origin":"change","trigger":"ordinary","consequence":"wrong_result","effect":"The input fails.","on_main":"The input succeeds.","elsewhere":[],"evidence":"The changed parser rejects empty input.","edit":null,"title":"Handle empty input","done_when":"Empty input succeeds.","carries":null}`

// followUp is a complete, valid follow-up that is not a task.
const followUp = `{"key":"parse-empty-input","title":"Follow up","body":"The work.","kind":"design","areas":[],"parent":null,"parent_draft":null,"after":[],"blocked_by":[],"blocks":[],"workflow":null}`

// Shape checks alone would allow a follow-up to depend on itself, release
// work outside the grant snapshot, or raise an unbounded chain of spikes.
func TestValidateInvestigator(t *testing.T) {
	template := loadRole(t, "investigator")
	const result = `{"status":"done","answer":%q,"report":"docs/spikes/23-parser.md","summary":"The report.","commit":{"subject":"Report parser capability","body":"Record the evidence."},"followups":[%s],"need":null}`
	const first = `{"key":"update-parser","kind":"task","title":"Update parser","body":"**Done when:** Empty input parses.","workflow":null,"blocks":[12],"after":[]}`
	const second = `{"key":"choose-policy","kind":"design","title":"Choose policy","body":"**Done when:** The policy is decided.","workflow":null,"blocks":[14],"after":[]}`
	const third = `{"key":"document-policy","kind":"task","title":"Document policy","body":"**Done when:** The policy is documented.","workflow":null,"blocks":[12],"after":["1","2"]}`
	context := Context{SpikeDependants: []int{12, 14}, RequiredSection: "Done when"}
	withWorkflow := func(draft string) string {
		return strings.Replace(draft, `"workflow":null`, `"workflow":`+completeWorkflow, 1)
	}
	spike := strings.Replace(second, `"design"`, `"spike"`, 1)
	answer := strings.Join([]string{first, second, third}, ",")
	for _, tc := range []struct {
		name, answer, followups, problem string
		filedByLoop                      bool
	}{
		{name: "answered", answer: "answered", followups: answer},
		{name: "task workflow", followups: withWorkflow(first) + "," + second},
		{name: "design cannot take a workflow", followups: first + "," + withWorkflow(second), problem: "followups[1].workflow"},
		{name: "inconclusive", answer: "inconclusive", followups: second},
		{name: "no followups", answer: "answered"},
		{
			name: "six followups",
			followups: strings.Join([]string{
				first,
				second,
				third,
				strings.Replace(first, "update-parser", "fourth", 1),
				strings.Replace(first, "update-parser", "fifth", 1),
				strings.Replace(first, "update-parser", "sixth", 1),
			}, ","),
			problem: "followups",
		},
		{name: "blank key", followups: strings.Replace(first, "update-parser", "  ", 1), problem: "followups[0].key"},
		{name: "duplicate key", followups: first + "," + strings.Replace(second, "choose-policy", "update-parser", 1), problem: "followups[1].key"},
		{name: "own position", followups: strings.Replace(first, `"after":[]`, `"after":["1"]`, 1), problem: "followups[0].after[0]"},
		{name: "later position", followups: first + "," + strings.Replace(second, `"after":[]`, `"after":["3"]`, 1) + "," + third, problem: "followups[1].after[0]"},
		{name: "zero position", followups: first + "," + strings.Replace(second, `"after":[]`, `"after":["0"]`, 1), problem: "followups[1].after[0]"},
		{name: "non-digit position", followups: first + "," + strings.Replace(second, `"after":[]`, `"after":["x"]`, 1), problem: "followups[1].after[0]"},
		{name: "open issue outside snapshot", followups: strings.Replace(first, `[12]`, `[13]`, 1), problem: "followups[0].blocks[0]"},
		{name: "spike filed by maintainer", followups: spike},
		{name: "spike filed by loop", followups: spike, filedByLoop: true, problem: "followups[0].kind"},
		{name: "missing section", followups: strings.Replace(first, "**Done when:** ", "", 1), problem: "followups[0].body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := context
			c.SpikeFiledByLoop = tc.filedByLoop
			answer := tc.answer
			if answer == "" {
				answer = "answered"
			}
			err := template.Validate(fmt.Appendf(nil, result, answer, tc.followups), c)
			if tc.problem == "" {
				assertProblems(t, err)
			} else {
				assertProblems(t, err, tc.problem)
			}
		})
	}

	t.Run("configured section", func(t *testing.T) {
		c := context
		c.RequiredSection = "Acceptance"
		assertProblems(t, template.Validate(fmt.Appendf(nil, result, "answered", first), c), "followups[0].body")
		followup := strings.Replace(first, "**Done when:**", "**Acceptance:**", 1)
		assertProblems(t, template.Validate(fmt.Appendf(nil, result, "answered", followup), c))
	})
	t.Run("stored result uses the grant snapshot", func(t *testing.T) {
		historical := strings.Replace(result, `,"need":null`, "", 1)
		body := fmt.Appendf(nil, historical, "answered", strings.Replace(first, `,"workflow":null`, "", 1))
		assertProblems(t, template.ValidateStoredUnder(body, context))
		c := context
		c.SpikeDependants = []int{14}
		assertProblems(t, template.ValidateStoredUnder(body, c), "followups[0].blocks[0]")
	})
}

func reviewResult(findings ...string) string {
	return `{"summary":"The review.","findings":[` + strings.Join(findings, ",") +
		`],"open_decision":null}`
}

// The Line constructor accepts an empty string. A risk must explain its mark.
func TestValidatePlannerRisk(t *testing.T) {
	template := loadRole(t, "planner")
	const result = `{"status":"plan","steps":[{"title":"Fix the parser","kind":"planned"}],"paths":[],"risk":[%s],"need":null,"workflow":null,"journey":null}`
	for _, tc := range []struct{ name, mark, problem string }{
		{"unmarked", "", ""},
		{"valid mark", `{"category":"security","reason":"Parses registry input"}`, ""},
		{"unknown category", `{"category":"other","reason":"Parses registry input"}`, "risk[0].category"},
		{"null reason", `{"category":"security","reason":null}`, "risk[0].reason"},
		{"empty reason", `{"category":"security","reason":""}`, "risk[0].reason"},
		{"blank reason", `{"category":"security","reason":"  "}`, "risk[0].reason"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := template.Validate(fmt.Appendf(nil, result, tc.mark), Context{})
			if tc.problem == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			assertProblems(t, err, tc.problem)
		})
	}
}

// Line validation alone would allow dirty names and duplicates. A tree lookup
// would reject planned additions, and treating missing as null would break stored plans.
func TestValidatePlannerPaths(t *testing.T) {
	role := loadRole(t, "planner")
	const historical = `{"status":"plan","steps":[{"title":"Fix","kind":"planned"}],"risk":[],"need":null,"workflow":null,"journey":null}`
	assertProblems(t, role.Validate([]byte(historical), Context{}), "paths")
	assertProblems(t, role.ValidateStored([]byte(historical)))

	pathsAtCap := make([]string, 50)
	for i := range pathsAtCap {
		pathsAtCap[i] = fmt.Sprintf("tests/test-%d.go", i)
	}
	for _, tc := range []struct {
		name    string
		paths   any
		problem string
	}{
		{"empty", []string{}, ""},
		{"ordered literals including additions", []string{"tests/planned addition.go", "roles/planner.md", "roles/Planner.md"}, ""},
		{"at cap", pathsAtCap, ""},
		{"too many", append(slices.Clone(pathsAtCap), "tests/extra.go"), "paths"},
		{"null", nil, "paths"},
		{"wrong type", "roles/planner.md", "paths"},
		{"null item", []any{nil}, "paths[0]"},
		{"control character", []string{"control\tfile.go"}, "paths[0]"},
		{"newline", []string{"two\nlines.go"}, "paths[0]"},
		{"long Line", []string{strings.Repeat("x", field.LineCap+1)}, "paths[0]"},
		{"empty name", []string{""}, "paths[0]"},
		{"blank name", []string{" \u2003 "}, "paths[0]"},
		{"root", []string{"."}, "paths[0]"},
		{"absolute", []string{"/test.go"}, "paths[0]"},
		{"empty component", []string{"tests//test.go"}, "paths[0]"},
		{"trailing slash", []string{"tests/"}, "paths[0]"},
		{"dot component", []string{"tests/./test.go"}, "paths[0]"},
		{"parent component", []string{"tests/../test.go"}, "paths[0]"},
		{"backslash", []string{`tests\test.go`}, "paths[0]"},
		{"star", []string{"tests/*.go"}, "paths[0]"},
		{"question mark", []string{"tests/test?.go"}, "paths[0]"},
		{"opening bracket", []string{"tests/test[.go"}, "paths[0]"},
		{"closing bracket", []string{"tests/test].go"}, "paths[0]"},
		{"duplicate", []string{"tests/test.go", "tests/added.go", "tests/test.go"}, "paths[2]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Appendf(nil, `%s,"paths":%s}`, strings.TrimSuffix(historical, "}"), schemaJSON(tc.paths))
			var problems []string
			if tc.problem != "" {
				problems = []string{tc.problem}
			}
			assertProblems(t, role.Validate(body, Context{}), problems...)
			assertProblems(t, role.ValidateStored(body), problems...)
		})
	}
}

const fullJourney = `{"goal":"Recover a worker","nodes":"2","config":"A running cluster","before":"A worker is ready","steps":["Power off a worker","Start it again"],"expect":["The worker returns to Ready"],"try":["Repeat the status check","Reboot the worker"],"mode":"full"}`

const (
	plannerJourneyResult     = `{"status":"plan","steps":[{"title":"Recover worker","kind":"planned"}],"paths":[],"risk":[],"need":null,"workflow":null,"journey":%s}`
	implementerJourneyResult = `{"status":"done","summary":"The change.","commit":{"subject":"Recover worker","body":"Restore the worker."},"risks":[],"decisions":[],"follow_ups":[],"need":null,"met":null,"workflow":null,"journey":%s}`
)

// Shape checks alone accept decimal Lines outside the lease's range, blank
// text and a full spec with no actions. Both roles must reject those results.
func TestValidateSharedJourney(t *testing.T) {
	for _, role := range []struct{ name, result string }{
		{"planner", plannerJourneyResult},
		{"implementer", implementerJourneyResult},
	} {
		t.Run(role.name, func(t *testing.T) {
			template := loadRole(t, role.name)
			result := func(journey string) []byte {
				return fmt.Appendf(nil, role.result, journey)
			}
			assertProblems(t, template.Validate(result(fullJourney), Context{}))
			assertProblems(t, template.Validate(result("null"), Context{}))
			assertProblems(t, template.Validate([]byte(strings.Replace(string(result("null")), `,"journey":null`, "", 1)), Context{}), "journey")

			assertProblems(t, template.Validate(result(strings.NewReplacer(
				`"full"`, `"exploratory"`, `["Power off a worker","Start it again"]`, "[]",
				`"A worker is ready"`, "null",
			).Replace(fullJourney)), Context{}))

			for _, tc := range []struct {
				name, field string
				value       any
				paths       []string
			}{
				{name: "zero", field: "nodes", value: "0", paths: []string{"journey.nodes"}},
				{name: "plus sign", field: "nodes", value: "+2", paths: []string{"journey.nodes"}},
				{name: "minus sign", field: "nodes", value: "-2", paths: []string{"journey.nodes"}},
				{name: "fraction", field: "nodes", value: "2.0", paths: []string{"journey.nodes"}},
				{name: "overflow", field: "nodes", value: "2147483648", paths: []string{"journey.nodes"}},
				{name: "huge integer", field: "nodes", value: "999999999999999999999999", paths: []string{"journey.nodes"}},
				{name: "non-ASCII digits", field: "nodes", value: "٢", paths: []string{"journey.nodes"}},
				{name: "number rather than line", field: "nodes", value: 2, paths: []string{"journey.nodes"}},
				{name: "maximum", field: "nodes", value: "2147483647"},
				{name: "leading zero", field: "nodes", value: "01"},
				{name: "blank nodes", field: "nodes", value: " ", paths: []string{"journey.nodes"}},
				{name: "blank goal", field: "goal", value: " \n", paths: []string{"journey.goal"}},
				{name: "blank config", field: "config", value: "", paths: []string{"journey.config"}},
				{name: "blank before", field: "before", value: " ", paths: []string{"journey.before"}},
				{name: "null before", field: "before", value: nil},
				{name: "blank step", field: "steps", value: []string{" "}, paths: []string{"journey.steps[0]"}},
				{name: "blank expectation", field: "expect", value: []string{""}, paths: []string{"journey.expect[0]"}},
				{name: "blank try", field: "try", value: []string{"Reboot", " "}, paths: []string{"journey.try[1]"}},
				{name: "unknown mode", field: "mode", value: "other", paths: []string{"journey.mode"}},
				{name: "full without steps", field: "steps", value: []string{}, paths: []string{"journey.steps"}},
				{name: "no expectations", field: "expect", value: []string{}, paths: []string{"journey.expect"}},
				{name: "too many expectations", field: "expect", value: slices.Repeat([]string{"Ready"}, 31), paths: []string{"journey.expect"}},
				{name: "too many steps", field: "steps", value: slices.Repeat([]string{"Reboot"}, 31), paths: []string{"journey.steps"}},
				{name: "one try", field: "try", value: []string{"Reboot"}, paths: []string{"journey.try"}},
				{name: "four tries", field: "try", value: slices.Repeat([]string{"Reboot"}, 4), paths: []string{"journey.try"}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					spec, err := decodeDocument([]byte(fullJourney))
					if err != nil {
						t.Fatal(err)
					}
					spec[tc.field] = tc.value
					assertProblems(t, template.Validate(result(string(schemaJSON(spec))), Context{}), tc.paths...)
				})
			}
			spec, err := decodeDocument([]byte(fullJourney))
			if err != nil {
				t.Fatal(err)
			}
			for name := range spec {
				incomplete := maps.Clone(spec)
				delete(incomplete, name)
				assertProblems(t, template.Validate(result(string(schemaJSON(incomplete))), Context{}), "journey."+name)
			}
		})
	}
}

// A projection with the wrong JSON key silently drops a validated journey.
func TestJourneyResultDecodesValidatedResults(t *testing.T) {
	for _, tc := range []struct{ name, role, result, journey string }{
		{"planner", "planner", plannerJourneyResult, fullJourney},
		{"implementer", "implementer", implementerJourneyResult, fullJourney},
		{"null journey", "planner", plannerJourneyResult, "null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Appendf(nil, tc.result, tc.journey)
			if err := loadRole(t, tc.role).Validate(body, Context{}); err != nil {
				t.Fatal(err)
			}
			var result JourneyResult
			if err := json.Unmarshal(body, &result); err != nil {
				t.Fatal(err)
			}
			var want *JourneySpec
			if err := json.Unmarshal([]byte(tc.journey), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(result.Journey, want) {
				t.Errorf("decoded journey = %+v, want %+v", result.Journey, want)
			}
		})
	}
}

func TestPlannerJourneyOnly(t *testing.T) {
	template := loadRole(t, "planner")
	const result = `{"status":"journey","steps":null,"paths":null,"risk":null,"need":null,"workflow":null,"journey":` + fullJourney + `}`
	assertProblems(t, template.Validate([]byte(result), Context{}))
	assertProblems(t, template.Validate([]byte(strings.Replace(result, `"paths":null`, `"paths":[]`, 1)), Context{}), "paths")
	assertProblems(t, template.ValidateFiles([]byte(result), nil))
	assertProblems(t, template.ValidateFiles([]byte(result), map[string][]byte{"plan.md": []byte("A plan.")}), "plan.md")
	assertProblems(t, template.Validate([]byte(strings.Replace(result, fullJourney, "null", 1)), Context{}), "journey")
	assertProblems(t, template.Validate([]byte(strings.Replace(result, `"risk":null`, `"risk":[]`, 1)), Context{}), "risk")
	assertProblems(t, template.Validate([]byte(strings.Replace(result, `"steps":null`, `"steps":[{"title":"Fix","kind":"planned"}]`, 1)), Context{}), "steps")
	const stopped = `{"status":"stopped","steps":null,"paths":null,"risk":null,"need":{"kind":"environment","missing":"A tool","blocks":null,"why":null,"issue":null,"commands":["tool"],"tried":null,"state":null,"concluded":null,"suggest":null,"category":null,"scope":null,"steps":null},"workflow":null,"journey":null}`
	assertProblems(t, template.Validate([]byte(stopped), Context{}))
	assertProblems(t, template.Validate([]byte(strings.Replace(stopped, `"paths":null`, `"paths":[]`, 1)), Context{}), "paths")
	assertProblems(t, template.Validate([]byte(strings.Replace(stopped, `"journey":null`, `"journey":`+fullJourney, 1)), Context{}), "journey")
}

// Stored validation permits missing inactive and optional fields, while
// preserving the non-null requirements of each status.
func TestValidateMissingInactive(t *testing.T) {
	template := loadRole(t, "planner")
	const stopped = `{"status":"stopped","steps":null,"risk":null,"workflow":null,"need":{"kind":"prerequisite","missing":"A dependency","blocks":"The fixture cannot run.","why":"It requires a separate change.","issue":123,"commands":null,"tried":null,"state":null,"concluded":null,"suggest":null,"category":null,"scope":null,"steps":null}}`
	const missingWorkflow = `{"status":"plan","steps":[{"title":"Fix","kind":"planned"}],"risk":[],"need":null,"journey":null}`
	assertProblems(t, template.Validate([]byte(stopped), Context{}), "journey", "paths")
	assertProblems(t, template.Validate([]byte(missingWorkflow), Context{}), "paths", "workflow")
	assertProblems(t, template.ValidateStored([]byte(stopped)))
	for _, tc := range []struct {
		name, request, body string
		path, message       string
	}{
		{"historical stop", "plan", stopped, "", ""},
		{"missing need", "plan", `{"status":"stopped","steps":null,"risk":null,"workflow":null,"journey":null}`, "need", "required property is missing"},
		{"missing steps", "plan", `{"status":"plan","risk":[],"need":null,"workflow":null,"journey":null}`, "steps", "required property is missing"},
		{"plan without journey", "plan", `{"status":"plan","steps":[{"title":"Fix","kind":"planned"}],"risk":[],"need":null,"workflow":null}`, "", ""},
		{"plan without workflow", "plan", missingWorkflow, "", ""},
		{"workflow response without workflow", "workflow", `{"status":"workflow","steps":null,"risk":null,"need":null,"journey":null}`, "workflow", "must be non-null for status workflow"},
		{"journey response without journey", "journey", `{"status":"journey","steps":null,"risk":null,"need":null,"workflow":null}`, "journey", "must be non-null for status journey"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := template.ValidateStoredUnder([]byte(tc.body), Context{RequestKind: tc.request})
			if tc.path == "" {
				assertProblems(t, err)
				return
			}
			assertProblems(t, err, tc.path)
			if err.Error() != tc.path+": "+tc.message {
				t.Errorf("unexpected missing property error: %v", err)
			}
		})
	}
}

// A fixed list of need fields would miss newly declared required text, and
// requiring all text to be nonblank would reject optional text.
func TestValidateNeedDeclaration(t *testing.T) {
	common, err := templates.ReadFile("common.md")
	if err != nil {
		t.Fatal(err)
	}
	body, err := templates.ReadFile("planner.md")
	if err != nil {
		t.Fatal(err)
	}
	const extraFields = `
[[group.need]]
name = "evidence"
type = "Prose"
when = { kind = ["handover"] }

[[group.need]]
name = "detail"
type = "Prose"
optional = true
`
	common = []byte(strings.Replace(string(common), "\n+++\n", extraFields+"\n+++\n", 1))
	template, err := Parse("planner", common, body)
	if err != nil {
		t.Fatal(err)
	}
	const handover = `{"status":"stopped","steps":null,"paths":null,"risk":null,"journey":null,"workflow":null,"need":{"kind":"handover","missing":"A fix","blocks":null,"why":null,"issue":null,"commands":null,"tried":"Tried the focused check.","state":"The check still fails.","concluded":"The input is empty.","suggest":"retry","category":null,"scope":null,"steps":null,"evidence":"The input is empty.","detail":" \n\t"}}`
	assertProblems(t, template.Validate([]byte(handover), Context{}))
	blank := strings.Replace(handover, `"evidence":"The input is empty."`, `"evidence":" \n\t"`, 1)
	err = template.Validate([]byte(blank), Context{})
	assertProblems(t, err, "need.evidence")
	if err == nil || err.Error() != "need.evidence: must not be blank" {
		t.Errorf("unexpected blank evidence error: %v", err)
	}
}

func TestJourneySpecNodeCount(t *testing.T) {
	var spec JourneySpec
	if err := json.Unmarshal([]byte(fullJourney), &spec); err != nil {
		t.Fatal(err)
	}
	if count, ok := spec.NodeCount(); count != 2 || !ok {
		t.Fatalf("NodeCount = %d, %t", count, ok)
	}
	if got := string(schemaJSON(spec)); got != fullJourney {
		t.Errorf("typed spec changed the result: %s", got)
	}
	spec.Nodes = "2147483647"
	if count, ok := spec.NodeCount(); count != 2147483647 || !ok {
		t.Errorf("maximum NodeCount = %d, %t", count, ok)
	}
	spec.Nodes = "2147483648"
	if _, ok := spec.NodeCount(); ok {
		t.Error("NodeCount accepted overflow")
	}
}

// A free-text verdict or an optional reason would let an ambiguous judgment pass.
func TestValidateRechecker(t *testing.T) {
	template := loadRole(t, "rechecker")
	if template.Access != agent.ReadOnly || template.Web || !template.DifferFromAuthor || template.Limits != loadRole(t, "checker").Limits {
		t.Fatalf("unexpected rechecker role settings: %+v", template)
	}
	for _, tc := range []struct{ name, body, problem string }{
		{"holds", `{"verdict":"holds","reason":"The change is identical."}`, ""},
		{"stale", `{"verdict":"stale","reason":"The condition changed."}`, ""},
		{"unknown", `{"verdict":"yes","reason":"The change is identical."}`, "verdict"},
		{"null reason", `{"verdict":"holds","reason":null}`, "reason"},
		{"absent reason", `{"verdict":"holds"}`, "reason"},
		{"blank reason", `{"verdict":"holds","reason":"  "}`, "reason"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := template.Validate([]byte(tc.body), Context{})
			if tc.problem == "" {
				assertProblems(t, err)
			} else {
				assertProblems(t, err, tc.problem)
			}
		})
	}
}

// A map decode alone accepts repeated properties and retains the last value.
func TestValidatePlannerResultDuplicateProperties(t *testing.T) {
	template := loadRole(t, "planner")
	const result = `{"status":"plan","steps":[{"title":"Fix the parser","kind":"planned"}],"paths":[],%s,"need":null,"workflow":null,"journey":null}`
	cases := []struct {
		name       string
		properties string
		paths      []string
		message    string
	}{
		{name: "different types", properties: `"risk":true,"risk":[]`, paths: []string{"$"}, message: "risk"},
		{name: "same values", properties: `"risk":[],"risk":[]`, paths: []string{"$"}},
		{name: "nested duplicate", properties: `"risk":[{"category":"security","reason":"Parses input","reason":"Checks input"}]`, paths: []string{"$"}},
		{name: "escaped name", properties: `"risk":[],"ris\u006b":[]`, paths: []string{"$"}},
		{name: "same names in different objects", properties: `"risk":[{"category":"security","reason":"Parses input"},{"category":"trust","reason":"Verifies signatures"}]`},
		{name: "lone surrogate in value", properties: `"risk":[{"category":"security","reason":"Parses \ud800"}]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := template.Validate(fmt.Appendf(nil, result, tc.properties), Context{})
			assertProblems(t, err, tc.paths...)
			if tc.message != "" && !strings.Contains(err.Error(), tc.message) {
				t.Errorf("repair message should name %q, got %v", tc.message, err)
			}
		})
	}
}

func TestPlannerAndDebuggerTemplateAccess(t *testing.T) {
	for _, tc := range []struct {
		role   string
		access agent.Access
	}{
		{"planner", agent.ReadOnly},
		{"debugger", agent.Write},
	} {
		template := loadRole(t, tc.role)
		if template.Access != tc.access || !template.Web {
			t.Errorf("%s template has access %s and web %t, want %s and web", tc.role, template.Access, template.Web, tc.access)
		}
	}
}

// An unexpected name may include arbitrary model text. Keep it in the
// validation error for repair and omit it from the logged path.
func TestUnknownResultNamesStayOutOfLogPaths(t *testing.T) {
	template := loadRole(t, "planner")
	const result = `{"status":"plan","steps":[{"title":"Fix","kind":"planned"}],"paths":[],"risk":[],"need":null,"workflow":null,"journey":null}`
	for _, err := range []error{
		template.Validate([]byte(strings.TrimSuffix(result, "}")+`,"unknown":1}`), Context{}),
		template.ValidateFiles([]byte(result), map[string][]byte{"plan.md": []byte("Fix"), "unknown": nil}),
	} {
		var invalid *Invalid
		if !errors.As(err, &invalid) || len(invalid.Problems) != 1 ||
			invalid.Problems[0].Path != "unknown" || invalid.Problems[0].LogPath() != "$" {
			t.Fatalf("unexpected-name validation = %v", err)
		}
	}
}

// A nested file is active if any present instance of its group activates it.
// Treating null groups or only the first list item as active would change that.
func TestValidateFiles(t *testing.T) {
	const front = `+++
role = "example"
access = "read"

[[result]]
name = "outer"
group = "outer"
optional = true

[[result]]
name = "optional"
type = "File"
file = "optional.md"
optional = true
max = 2

[[group.outer]]
name = "items"
group = "item"
list = 3

[[group.item]]
name = "status"
type = "Choice"
values = ["done", "stopped"]

[[group.item]]
name = "report"
type = "File"
file = "report.md"
when = {status = ["done"]}

[[group.item]]
name = "extra"
type = "File"
file = "extra.md"
optional = true
when = {status = ["done"]}
+++`
	template, err := Parse("example", []byte("+++\n+++\nShared."), []byte(front+"\nRole."))
	if err != nil {
		t.Fatal(err)
	}
	instructions := template.SandboxInstructions()
	if !strings.Contains(instructions, "at least one object is present at outer.items[] where status is done") ||
		!strings.Contains(instructions, "It may be absent when that holds too.") {
		t.Fatal("instructions omit the grouped file's condition or optionality")
	}
	const active = `{"outer":{"items":[{"status":"stopped"},{"status":"done"}]}}`
	const inactive = `{"outer":{"items":[{"status":"stopped"}]}}`
	const null = `{"outer":null}`
	for _, tc := range []struct {
		name   string
		body   string
		files  map[string][]byte
		reject string
	}{
		{"empty file", active, map[string][]byte{"report.md": nil}, "report.md"},
		{"whitespace-only file", active, map[string][]byte{"report.md": []byte(" \n\t")}, "report.md"},
		{"conditional optional file is allowed", active, map[string][]byte{"report.md": []byte("Report"), "extra.md": []byte("Extra")}, ""},
		{"later item activates required file", active, nil, "report.md"},
		{"no active item", inactive, nil, ""},
		{"inactive with empty file", inactive, map[string][]byte{"report.md": nil}, "report.md"},
		{"inactive optional file is forbidden", inactive, map[string][]byte{"extra.md": nil}, "extra.md"},
		{"null group", null, nil, ""},
		{"absent group forbids file", `{}`, map[string][]byte{"report.md": nil}, "report.md"},
		{"null group forbids file", null, map[string][]byte{"report.md": nil}, "report.md"},
		{"empty list forbids file", `{"outer":{"items":[]}}`, map[string][]byte{"report.md": nil}, "report.md"},
		{"optional present at cap", null, map[string][]byte{"optional.md": []byte("é\n")}, ""},
		{"optional over cap", null, map[string][]byte{"optional.md": []byte("é\n\t")}, "optional.md"},
		{"control character", null, map[string][]byte{"optional.md": []byte("\r")}, "optional.md"},
		{"undeclared file", null, map[string][]byte{"other.md": nil}, "other.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := template.ValidateFiles([]byte(tc.body), tc.files)
			if tc.reject == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var invalid *Invalid
			if !errors.As(err, &invalid) || len(invalid.Problems) != 1 || invalid.Problems[0].Path != tc.reject {
				t.Fatalf("ValidateFiles = %v, want one problem for %s", err, tc.reject)
			}
		})
	}
}

func TestValidateReviewer(t *testing.T) {
	later := Context{LaterRound: true, EarlierFindings: 2}
	result := reviewResult(defectFinding)
	const lineEdit = `[{"at":{"path":"main.go","line":2},"text":"return n","replace":["return count"]}]`
	withEdit := func(finding, edit string) string {
		return strings.Replace(finding, `"edit":null`, `"edit":`+edit, 1)
	}
	cosmetic := strings.Replace(defectFinding, `"wrong_result"`, `"cosmetic"`, 1)
	// The head comparison must ignore surrounding whitespace, check the named
	// line's existence even for insertions, and allow callers without head data.
	files := map[string][]string{"main.go": {"package main", "\treturn n  "}}
	withHead := Context{HeadLine: func(path string, line int) (string, bool) {
		lines := files[path]
		if line < 1 || line > len(lines) {
			return "", false
		}
		return lines[line-1], true
	}}
	wrongText := strings.Replace(lineEdit, `"return n"`, `"return m"`, 1)
	invalidLine := strings.Replace(lineEdit, `"return count"`, `"return\ncount"`, 1)
	insertion := strings.Replace(lineEdit, `"return n"`, `null`, 1)
	carry := func(number string) string {
		return strings.Replace(result, `"carries":null`, `"carries":"`+number+`"`, 1)
	}
	cases := []struct {
		name   string
		result string
		ctx    Context
		paths  []string
	}{
		{name: "defect with no edit", result: result},
		{name: "missing finding file", result: strings.Replace(result, "main.go", "missing.go", 1), ctx: withHead, paths: []string{"findings[0].at"}},
		{name: "line past end", result: strings.Replace(result, `"line":2`, `"line":3`, 1), ctx: withHead, paths: []string{"findings[0].at"}},
		{name: "location overflow", result: strings.Replace(result, `"line":2`, `"line":99999999999999999999`, 1), ctx: withHead, paths: []string{"findings[0].at"}},
		{name: "elsewhere absent from head", result: strings.Replace(result, `"elsewhere":[]`, `"elsewhere":[{"path":"gone.go","line":5}]`, 1), ctx: withHead},
		{name: "no head data", result: strings.Replace(result, "main.go", "missing.go", 1)},
		{name: "blank title", result: strings.Replace(result, "Handle empty input", " ", 1), paths: []string{"findings[0].title"}},
		{name: "blank Done when", result: strings.Replace(result, "Empty input succeeds.", "", 1), paths: []string{"findings[0].done_when"}},
		{name: "tab in a title", result: strings.Replace(result, "Handle empty input", `Handle\tempty input`, 1), paths: []string{"findings[0].title"}},
		{name: "121-character criterion", result: strings.Replace(result, "Empty input succeeds.", strings.Repeat("é", 121), 1), paths: []string{"findings[0].done_when"}},
		{name: "cosmetic with an edit", result: reviewResult(withEdit(cosmetic, lineEdit))},
		{name: "cosmetic with null edit without head data", result: reviewResult(cosmetic)},
		{name: "cosmetic with null edit on reviewed head", result: reviewResult(cosmetic), ctx: withHead},
		{name: "cosmetic with empty edit", result: reviewResult(withEdit(cosmetic, "[]")), ctx: withHead, paths: []string{"findings[0].edit"}},
		{name: "cosmetic text matches trimmed head", result: reviewResult(withEdit(cosmetic, lineEdit)), ctx: withHead},
		{name: "cosmetic text differs from head", result: reviewResult(withEdit(cosmetic, wrongText)), ctx: withHead, paths: []string{"findings[0].edit[0].text"}},
		{name: "cosmetic with invalid replacement line", result: reviewResult(withEdit(cosmetic, invalidLine)), ctx: withHead, paths: []string{"findings[0].edit[0].replace[0]"}},
		{name: "cosmetic text without head data", result: reviewResult(withEdit(cosmetic, wrongText))},
		{name: "cosmetic line past end of file", result: reviewResult(withEdit(cosmetic, strings.Replace(lineEdit, `"line":2`, `"line":3`, 1))), ctx: withHead, paths: []string{"findings[0].edit[0].at"}},
		{name: "cosmetic insertion after existing line", result: reviewResult(withEdit(cosmetic, insertion)), ctx: withHead},
		{name: "cosmetic insertion past end of file", result: reviewResult(withEdit(cosmetic, strings.Replace(insertion, `"line":2`, `"line":3`, 1))), ctx: withHead, paths: []string{"findings[0].edit[0].at"}},
		{name: "defect with an edit", result: reviewResult(withEdit(defectFinding, lineEdit)), paths: []string{"findings[0].edit"}},
		{name: "first review with carries", result: carry("1"), paths: []string{"findings[0].carries"}},
		{name: "carries earlier nonblocking finding by number", result: carry("1"), ctx: later},
		{name: "carries number past earlier findings", result: carry("3"), ctx: later, paths: []string{"findings[0].carries"}},
		{name: "carries nondecimal number", result: carry("2.0"), ctx: later, paths: []string{"findings[0].carries"}},
		{name: "unknown property", result: strings.Replace(result, `"summary"`, `"unknown"`, 1), paths: []string{"summary", "unknown"}},
		{name: "missing property", result: strings.Replace(result, `"summary":"The review.",`, "", 1), paths: []string{"summary"}},
		{name: "noninteger location", result: strings.Replace(result, `"line":2`, `"line":2.0`, 1), paths: []string{"findings[0].at.line"}},
		{name: "multiple problems in one refusal", result: withEdit(carry("1"), lineEdit), paths: []string{"findings[0].edit", "findings[0].carries"}},
		{name: "multiple documents", result: result + " {}", paths: []string{"$"}},
		{name: "malformed UTF-8", result: strings.Replace(result, "The review.", "\xff", 1), paths: []string{"$"}},
	}
	for _, name := range []string{"reviewer", "risky-change-reviewer", "spike-reviewer"} {
		t.Run(name, func(t *testing.T) {
			role := loadRole(t, name)
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					assertProblems(t, role.Validate([]byte(tc.result), tc.ctx), tc.paths...)
				})
			}
			missingEdit := reviewResult(strings.Replace(cosmetic, `"edit":null,`, "", 1))
			assertProblems(t, role.Validate([]byte(missingEdit), withHead), "findings[0].edit")
			assertProblems(t, role.ValidateStoredUnder([]byte(missingEdit), withHead))
		})
	}
}

// Validate both the quote and each replacement through the type, even if no
// head is available for comparison. Count indentation and multibyte runes.
func TestValidateReviewerEditLines(t *testing.T) {
	role := loadRole(t, "reviewer")
	finding := strings.Replace(defectFinding, `"wrong_result"`, `"cosmetic"`, 1)
	long := "\t" + strings.Repeat("é", 3999)
	for _, tc := range []struct {
		name, quote  string
		replacements []string
		paths        []string
	}{
		{name: "different indentation and blank replacement", quote: "\treturn n", replacements: []string{"\tif ok {", "\t\treturn n", "", "\t}"}},
		{name: "blank quote and deletion", quote: "", replacements: []string{}},
		{name: "4000 code points", quote: long, replacements: []string{long}},
		{name: "4001 code points", quote: long + "é", replacements: []string{"\tkeep()", long + "é"}, paths: []string{"findings[0].edit[0].text", "findings[0].edit[0].replace[1]"}},
		{name: "CR in quote", quote: "a\rb", replacements: []string{"b"}, paths: []string{"findings[0].edit[0].text"}},
		{name: "CR in replacement", quote: "a", replacements: []string{"a\rb"}, paths: []string{"findings[0].edit[0].replace[0]"}},
		{name: "LF in quote", quote: "a\nb", replacements: []string{"b"}, paths: []string{"findings[0].edit[0].text"}},
		{name: "LF in replacement", quote: "a", replacements: []string{"a\nb"}, paths: []string{"findings[0].edit[0].replace[0]"}},
		{name: "other controls", quote: "a\x00b", replacements: []string{"a\u0085b"}, paths: []string{"findings[0].edit[0].text", "findings[0].edit[0].replace[0]"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quote, err := json.Marshal(tc.quote)
			if err != nil {
				t.Fatal(err)
			}
			replacements, err := json.Marshal(tc.replacements)
			if err != nil {
				t.Fatal(err)
			}
			edit := fmt.Sprintf(`[{"at":{"path":"main.go","line":2},"text":%s,"replace":%s}]`, quote, replacements)
			result := []byte(reviewResult(strings.Replace(finding, `"edit":null`, `"edit":`+edit, 1)))
			assertProblems(t, role.Validate(result, Context{}), tc.paths...)
			withHead := Context{HeadLine: func(path string, line int) (string, bool) {
				return tc.quote, path == "main.go" && (line == 1 || line == 2)
			}}
			assertProblems(t, role.Validate(result, withHead), tc.paths...)
		})
	}
}

// Invalid path syntax must never reach the head reader, even for cosmetic
// edits whose text is checked separately from their locations.
func TestValidateReviewerLocationPaths(t *testing.T) {
	role := loadRole(t, "reviewer")
	cosmetic := strings.Replace(defectFinding, `"wrong_result"`, `"cosmetic"`, 1)
	for _, path := range []string{"../x", "/etc/passwd"} {
		t.Run(path, func(t *testing.T) {
			var calls []string
			ctx := Context{HeadLine: func(path string, _ int) (string, bool) {
				calls = append(calls, path)
				return "return n", true
			}}
			result := reviewResult(strings.Replace(defectFinding, "main.go", path, 1))
			assertProblems(t, role.Validate([]byte(result), ctx), "findings[0].at")
			edit := fmt.Sprintf(`[{"at":{"path":%q,"line":2},"text":"return n","replace":[]}]`, path)
			result = reviewResult(strings.Replace(cosmetic, `"edit":null`, `"edit":`+edit, 1))
			assertProblems(t, role.Validate([]byte(result), ctx), "findings[0].edit[0].at")
			if slices.Contains(calls, path) {
				t.Errorf("HeadLine called with invalid path %q", path)
			}
		})
	}
}

// Sites on main must pass Location syntax and range checks without consulting
// the head, even when a head reader is available for the finding's at field.
func TestValidateReviewerElsewhereSyntax(t *testing.T) {
	role := loadRole(t, "reviewer")
	for _, site := range []string{
		`{"path":"../x","line":1}`,
		`{"path":"gone.go","line":99999999999999999999}`,
	} {
		t.Run(site, func(t *testing.T) {
			result := reviewResult(strings.Replace(defectFinding, `"elsewhere":[]`, `"elsewhere":[`+site+`]`, 1))
			var calls []string
			ctx := Context{HeadLine: func(path string, _ int) (string, bool) {
				calls = append(calls, path)
				return "return n", path == "main.go"
			}}
			assertProblems(t, role.Validate([]byte(result), ctx), "findings[0].elsewhere[0]")
			for _, path := range calls {
				if path != "main.go" {
					t.Errorf("HeadLine called for elsewhere site %q", path)
				}
			}
			assertProblems(t, role.Validate([]byte(result), Context{}), "findings[0].elsewhere[0]")
		})
	}
}

func TestValidateChecker(t *testing.T) {
	role := loadRole(t, "checker")
	site, err := field.NewLocation("main.go", 2, func(string) (int, bool) { return 10, true })
	if err != nil {
		t.Fatal(err)
	}
	ctx := Context{
		Elsewhere:    [][]field.Location{{site}, nil, nil},
		OpenIssues:   [][]int{nil, {123}},
		FollowUpKeys: []string{"fix-parser", "123"},
	}
	check := func(number, confirmed, duplicate string) string {
		return fmt.Sprintf(`{"finding":%q,"holds":"yes","reason":"I verified the code.","origin":"change","trigger":"ordinary","consequence":"wrong_result","confirmed":%s,"duplicate":%s,"group":null}`, number, confirmed, duplicate)
	}
	result := func(checks ...string) []byte {
		return []byte(`{"checks":[` + strings.Join(checks, ",") + `]}`)
	}
	first := check("1", `[{"path":"main.go","line":2}]`, "null")
	second := check("2", "[]", "null")
	const third = `{"finding":"3","holds":"no","reason":"The described path is unreachable.","origin":null,"trigger":null,"consequence":null,"confirmed":null,"duplicate":null,"group":null}`
	cases := []struct {
		name   string
		result []byte
		paths  []string
	}{
		{name: "all findings checked", result: result(first, second, third)},
		{name: "missing finding", result: result(first, third), paths: []string{"checks"}},
		{name: "unknown finding", result: result(first, second, third, check("4", "[]", "null")), paths: []string{"checks[3].finding"}},
		{name: "repeated finding", result: result(first, second, third, second), paths: []string{"checks[3].finding"}},
		{name: "confirmed path with wrong line", result: result(check("1", `[{"path":"main.go","line":3}]`, "null"), second, third), paths: []string{"checks[0].confirmed[0]"}},
		{name: "confirmed site for a different finding", result: result(first, check("2", `[{"path":"main.go","line":2}]`, "null"), third), paths: []string{"checks[1].confirmed[0]"}},
		{name: "duplicates itself", result: result(first, check("2", "[]", `"2"`), third), paths: []string{"checks[1].duplicate"}},
		{name: "duplicates a later finding", result: result(first, check("2", "[]", `"3"`), third), paths: []string{"checks[1].duplicate"}},
		{name: "duplicates an unknown key", result: result(first, check("2", "[]", `"unknown"`), third), paths: []string{"checks[1].duplicate"}},
		{name: "duplicates an earlier numbered finding", result: result(check("2", "[]", `"1"`), first, third)},
		{name: "duplicates a listed issue", result: result(first, check("2", "[]", `"#123"`), third)},
		{name: "issue listed for another finding", result: result(check("1", "[]", `"#123"`), second, third), paths: []string{"checks[0].duplicate"}},
		{name: "a bare decimal never names an issue or key", result: result(first, check("2", "[]", `"123"`), third), paths: []string{"checks[1].duplicate"}},
		{name: "duplicates an author follow-up", result: result(first, check("2", "[]", `"fix-parser"`), third)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertProblems(t, role.Validate(tc.result, ctx), tc.paths...)
		})
	}
	// Confirmed sites cite main, and must keep their syntax checks without
	// looking them up in the head.
	ctx.HeadLine = func(path string, _ int) (string, bool) {
		t.Errorf("HeadLine called for confirmed site %q", path)
		return "", false
	}
	assertProblems(t, role.Validate(result(first, second, third), ctx))
	badPath := check("1", `[{"path":"/etc/passwd","line":2}]`, "null")
	assertProblems(t, role.Validate(result(badPath, second, third), ctx), "checks[0].confirmed[0]")
}

func TestValidateImplementer(t *testing.T) {
	role := loadRole(t, "implementer")
	const done = `{"status":"done","summary":"The change.","commit":{"subject":"Fix the input","body":"The old input fails."},"risks":[],"decisions":[],"follow_ups":[],"need":null,"met":null,"workflow":null,"journey":null}`
	const stopped = `{"status":"stopped","summary":null,"commit":null,"risks":null,"decisions":null,"follow_ups":null,"need":null,"met":null,"workflow":null,"journey":null}`
	const metResult = `{"status":"met","summary":null,"commit":null,"risks":null,"decisions":null,"follow_ups":null,"need":null,"met":{"account":"Already done.","references":["roles/common.md"]},"workflow":null,"journey":null}`
	const epic = `{"key":"input-epic","title":"Epic","body":"The work.","kind":"epic","areas":["area/roles"],"parent":12,"parent_draft":null,"after":[],"blocked_by":[3],"blocks":[4],"workflow":null}`
	const child = `{"key":"input-child","title":"Build","body":"The work.","kind":"task","areas":[],"parent":null,"parent_draft":"input-epic","after":["input-epic"],"blocked_by":[],"blocks":[],"workflow":null}`
	withFollowUps := func(followUps ...string) string {
		return strings.Replace(done, `"follow_ups":[]`, `"follow_ups":[`+strings.Join(followUps, ",")+`]`, 1)
	}
	task := strings.Replace(followUp, `"kind":"design"`, `"kind":"task"`, 1)
	taskWithWorkflow := strings.Replace(task, `"workflow":null`, `"workflow":`+completeWorkflow, 1)
	designWithWorkflow := strings.Replace(followUp, `"workflow":null`, `"workflow":`+completeWorkflow, 1)
	const environment = `{"kind":"environment","missing":"A tool","blocks":null,"why":null,"issue":null,"commands":["tool"],"tried":null,"state":null,"concluded":null,"suggest":null,"category":null,"scope":null,"steps":null}`
	const handover = `{"kind":"handover","missing":"A fix","blocks":null,"why":null,"issue":null,"commands":null,"tried":"Tried the focused check.","state":"The check still fails.","concluded":"The input is empty.","suggest":"retry","category":null,"scope":null,"steps":null}`
	const prerequisite = `{"kind":"prerequisite","missing":"A dependency","blocks":"The fixture cannot run.","why":"It requires a separate change.","issue":null,"commands":null,"tried":null,"state":null,"concluded":null,"suggest":null,"category":null,"scope":null,"steps":null}`
	const decision = `{"decision":"Accept empty input","sites":[{"path":"parse.go","line":2},{"path":"validate.go","line":5},{"path":"parse_test.go","line":12}]}`
	withDecisions := func(groups ...string) string {
		return strings.Replace(done, `"decisions":[]`, `"decisions":[`+strings.Join(groups, ",")+`]`, 1)
	}
	var extraSites strings.Builder
	for line := 1; line <= 8; line++ {
		fmt.Fprintf(&extraSites, `{"path":"extra.go","line":%d},`, line)
	}
	withNeed := func(result, need string) string {
		return strings.Replace(result, `"need":null`, `"need":`+need, 1)
	}
	cases := []struct {
		name   string
		result string
		paths  []string
	}{
		{name: "complete done result", result: done},
		// Reject accepting a missing account, invalid sites, or an account on
		// an outcome that supplies no change.
		{name: "decision at three locations", result: withDecisions(decision)},
		{name: "three decisions", result: withDecisions(decision, decision, decision)},
		{name: "four decisions", result: withDecisions(decision, decision, decision, decision), paths: []string{"decisions"}},
		{name: "missing decisions", result: strings.Replace(done, `"decisions":[],`, "", 1), paths: []string{"decisions"}},
		{name: "null decisions on done", result: strings.Replace(done, `"decisions":[]`, `"decisions":null`, 1), paths: []string{"decisions"}},
		{name: "met with decisions", result: strings.Replace(metResult, `"decisions":null`, `"decisions":[]`, 1), paths: []string{"decisions"}},
		{name: "stopped with decisions", result: strings.Replace(withNeed(stopped, environment), `"decisions":null`, `"decisions":[]`, 1), paths: []string{"decisions"}},
		{name: "blank decision", result: withDecisions(strings.Replace(decision, "Accept empty input", "  ", 1)), paths: []string{"decisions[0].decision"}},
		{name: "decision too long", result: withDecisions(strings.Replace(decision, "Accept empty input", strings.Repeat("a", 121), 1)), paths: []string{"decisions[0].decision"}},
		{name: "decision with newline", result: withDecisions(strings.Replace(decision, "Accept empty input", `Accept\ninput`, 1)), paths: []string{"decisions[0].decision"}},
		{name: "two sites", result: withDecisions(strings.Replace(decision, `,{"path":"parse_test.go","line":12}`, "", 1)), paths: []string{"decisions[0].sites"}},
		{name: "eleven sites", result: withDecisions(strings.Replace(decision, `{"path":"parse_test.go","line":12}`, extraSites.String()+`{"path":"parse_test.go","line":12}`, 1)), paths: []string{"decisions[0].sites"}},
		{name: "repeated site", result: withDecisions(strings.Replace(decision, `"path":"validate.go","line":5`, `"path":"parse.go","line":2`, 1)), paths: []string{"decisions[0].sites[1]"}},
		{name: "distinct sites in one file", result: withDecisions(strings.Replace(decision, "validate.go", "parse.go", 1))},
		{name: "unclean path", result: withDecisions(strings.Replace(decision, "validate.go", "../validate.go", 1)), paths: []string{"decisions[0].sites[1]"}},
		{name: "zero line", result: withDecisions(strings.Replace(decision, `"line":5`, `"line":0`, 1)), paths: []string{"decisions[0].sites[1].line"}},
		{name: "fractional line", result: withDecisions(strings.Replace(decision, `"line":5`, `"line":1.5`, 1)), paths: []string{"decisions[0].sites[1].line"}},
		{name: "prose exceeds declared cap", result: strings.Replace(done, "The change.", strings.Repeat("é", 2001), 1), paths: []string{"summary"}},
		{name: "line contains a tab", result: strings.Replace(done, `"risks":[]`, `"risks":["has\ta tab"]`, 1), paths: []string{"risks[0]"}},
		{name: "commit contains a directive", result: strings.Replace(done, "The old input fails.", "The old input fails. [skip ci]", 1), paths: []string{"commit"}},
		{name: "commit missing subject", result: strings.Replace(done, `"subject":"Fix the input",`, "", 1), paths: []string{"commit.subject"}},
		{name: "blank PR title", result: strings.Replace(done, "Fix the input", "   ", 1), paths: []string{"commit.subject"}},
		{name: "summary ends in a trailer", result: strings.Replace(done, "The change.", "Summary: reuse the parser.", 1), paths: []string{"summary"}},
		{name: "summary has a mention", result: strings.Replace(done, "The change.", "Ask @user.", 1), paths: []string{"summary"}},
		{name: "risk has a comment opener", result: strings.Replace(done, `"risks":[]`, `"risks":["Input contains <!--."]`, 1), paths: []string{"summary/risks"}},
		{name: "risk has a cross-repository reference", result: strings.Replace(done, `"risks":[]`, `"risks":["See owner/repo#7."]`, 1), paths: []string{"summary/risks"}},
		{name: "risk has a CI skip directive", result: strings.Replace(done, `"risks":[]`, `"risks":["[skip ci]"]`, 1), paths: []string{"summary/risks"}},
		{name: "done with need", result: withNeed(done, environment), paths: []string{"need"}},
		{name: "stopped without need", result: stopped, paths: []string{"need"}},
		{name: "environment with commands", result: withNeed(stopped, environment)},
		{name: "environment with blank missing", result: withNeed(stopped, strings.Replace(environment, "A tool", " ", 1)), paths: []string{"need.missing"}},
		{name: "handover with evidence", result: withNeed(stopped, handover)},
		{name: "handover with blank tried", result: withNeed(stopped, strings.Replace(handover, "Tried the focused check.", ` \n\t`, 1)), paths: []string{"need.tried"}},
		{name: "prerequisite without issue", result: withNeed(stopped, prerequisite)},
		{name: "stopped with journey", result: strings.Replace(withNeed(stopped, environment), `"journey":null`, `"journey":`+fullJourney, 1), paths: []string{"journey"}},
		{name: "environment with empty commands", result: withNeed(stopped, strings.Replace(environment, `["tool"]`, "[]", 1)), paths: []string{"need.commands"}},
		{name: "environment with null commands", result: withNeed(stopped, strings.Replace(environment, `["tool"]`, "null", 1)), paths: []string{"need.commands"}},
		{name: "done with every follow-up field", result: withFollowUps(epic, child)},
		{name: "retired accepts field", result: withFollowUps(strings.Replace(task, `"workflow":null`, `"workflow":null,"accepts":"yes"`, 1)), paths: []string{"follow_ups[0].accepts"}},
		{name: "task follow-up without workflow", result: withFollowUps(task)},
		{name: "task follow-up with workflow", result: withFollowUps(taskWithWorkflow)},
		{name: "design follow-up without workflow", result: withFollowUps(followUp)},
		{name: "follow-up omits workflow", result: withFollowUps(strings.Replace(followUp, `,"workflow":null`, "", 1)), paths: []string{"follow_ups[0].workflow"}},
		{name: "design follow-up with workflow", result: withFollowUps(designWithWorkflow), paths: []string{"follow_ups[0].workflow"}},
		{name: "mixed follow-ups classified each on its own", result: withFollowUps(taskWithWorkflow, designWithWorkflow, task), paths: []string{"follow_ups[1].workflow"}},
		{name: "follow-up workflow with blank command line", result: withFollowUps(strings.Replace(taskWithWorkflow, "snapshot.json", `snapshot.json\n\nseter issue graph`, 1)), paths: []string{"follow_ups[0].workflow.commands"}},
		{name: "met with references", result: metResult},
		{name: "met with journey", result: strings.Replace(metResult, `"journey":null`, `"journey":`+fullJourney, 1), paths: []string{"journey"}},
		{name: "met without a reference", result: strings.Replace(metResult, `["roles/common.md"]`, `[]`, 1), paths: []string{"met.references"}},
		{name: "met without met", result: strings.Replace(metResult, `"met":{"account":"Already done.","references":["roles/common.md"]}`, `"met":null`, 1), paths: []string{"met"}},
		{name: "done with met", result: strings.Replace(done, `"met":null`, `"met":{"account":"Already done.","references":["roles/common.md"]}`, 1), paths: []string{"met"}},
		{name: "handover with blocks", result: withNeed(stopped, strings.Replace(handover, `"blocks":null`, `"blocks":"The work."`, 1)), paths: []string{"need.blocks"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertProblems(t, role.Validate([]byte(tc.result), Context{}), tc.paths...)
		})
	}
}

func TestPullRequestMessageUsesValidatedRendering(t *testing.T) {
	const implementer = `{"status":"done","summary":"Summary: reuse the parser.","commit":{"subject":"Fix the input","body":"The old input fails."},"risks":["First risk.","Second risk."],"decisions":[],"follow_ups":[],"need":null,"met":null,"workflow":null,"journey":null}`
	const debugger = `{"status":"done","commit":{"subject":"Fix the input","body":"The old input fails."},"cause":"Missing value","workflow":null,"ruled_out":"The input was readable","need":null}`
	const investigator = `{"status":"done","answer":"answered","report":"docs/spikes/7-input.md","summary":"Report the input question.","commit":{"subject":"Fix the input","body":"The question needs an answer."},"followups":[{"key":"fix-input","kind":"task","title":"Fix input","body":"Fix it.\n\n**Done when:** it works.","workflow":null,"blocks":[12],"after":[]}],"need":null}`
	for _, tc := range []struct {
		role, result, body string
	}{
		{"implementer", implementer, "Summary: reuse the parser.\n\nRisks:\n\n- First risk.\n- Second risk."},
		{"debugger", debugger, "The old input fails."},
		{"investigator", investigator, "Report the input question."},
	} {
		t.Run(tc.role, func(t *testing.T) {
			role := loadRole(t, tc.role)
			c := Context{SpikeDependants: []int{12}, RequiredSection: "Done when"}
			message, err := role.PullRequestMessage([]byte(tc.result), c)
			if err != nil || message.Subject() != "Fix the input" || message.Body() != tc.body {
				t.Fatalf("publication message = %q / %q, error %v", message.Subject(), message.Body(), err)
			}
			for _, title := range []string{" Fix the input", "Fix the input ", "Fix the input "} {
				result := strings.Replace(tc.result, "Fix the input", title, 1)
				assertProblems(t, role.Validate([]byte(result), c), "commit.subject")
			}
		})
	}
	// The rendering applies the caller's context, so a dependant outside it
	// is refused rather than published.
	_, err := loadRole(t, "investigator").PullRequestMessage([]byte(investigator), Context{SpikeDependants: []int{13}})
	assertProblems(t, err, "followups[0].blocks[0]")
}

func TestValidateCommitReportsConstructorRefusal(t *testing.T) {
	role := loadRole(t, "implementer")
	result := document{
		"status":     "done",
		"summary":    "The change.",
		"commit":     document{"subject": "Fix the input", "body": "Some prose.\nCo-authored-by: Name <n@example.com>"},
		"risks":      []any{},
		"decisions":  []any{},
		"follow_ups": []any{},
		"need":       nil,
		"met":        nil,
		"workflow":   nil,
		"journey":    nil,
	}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	err = role.Validate(data, Context{})
	assertProblems(t, err, "commit")
	if err == nil || !strings.Contains(err.Error(), "co-author directive") {
		t.Errorf("repair should explain the commit refusal, got %v", err)
	}
}

func assertProblems(t *testing.T, err error, want ...string) {
	t.Helper()
	if len(want) == 0 {
		if err != nil {
			t.Errorf("wanted a valid result, got %v", err)
		}
		return
	}
	var invalid *Invalid
	if !errors.As(err, &invalid) {
		t.Fatalf("wanted problems at %v, got %v", want, err)
	}
	var got []string
	for _, problem := range invalid.Problems {
		got = append(got, problem.Path)
		if !strings.Contains(invalid.Error(), problem.Path+": "+problem.Message) {
			t.Errorf("repair message omits %+v", problem)
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("wanted problems at %v, got %v\n%v", want, got, invalid)
	}
}

func journeyResult(outcomes, surprises []string, failedState string) string {
	return `{"outcomes":[` + strings.Join(outcomes, ",") + `],"surprises":[` + strings.Join(surprises, ",") + `],"failed_state":` + failedState + `}`
}

func journeyOutcome(status, calls string) string {
	return `{"expected":"The node joins.","status":"` + status + `","calls":[` + calls + `],"observed":"The user saw it."}`
}

// journeySurprise builds a surprise; call, explains and reproduced are JSON.
func journeySurprise(call, severity, explains, repeated, reproduced string) string {
	return `{"call":` + call + `,"observed":"A.","expected":"B.","severity":"` + severity + `","explains":[` + explains + `],"repeated":"` + repeated + `","reproduced":` + reproduced + `}`
}

func TestValidateJourneyRunner(t *testing.T) {
	role := loadRole(t, "journey-runner")
	ctx := Context{CallKinds: map[int]string{1: "user", 2: "setup", 3: "world"}}
	const state = `"Read the status at call 2."`
	one := func(outcome string, surprises ...string) string {
		return journeyResult([]string{outcome}, surprises, state)
	}
	pass := journeyOutcome("pass", `"1"`)
	fail := journeyOutcome("fail", `"1"`)
	unreached := journeyOutcome("unreached", `"2"`)
	gap := journeySurprise(`"1"`, "blocking", `"1"`, "yes", `"yes"`)
	// An unattemptable step: no call exists and nothing was repeated.
	noCall := journeySurprise(`null`, "blocking", `"1"`, "no", `null`)
	warning := journeySurprise(`"1"`, "nonblocking", ``, "yes", `"yes"`)
	cases := []struct {
		name   string
		result string
		paths  []string
	}{
		{name: "pass citing a user call", result: journeyResult([]string{pass}, nil, "null")},
		{name: "pass citing only a setup call", result: journeyResult([]string{journeyOutcome("pass", `"2"`)}, nil, "null"), paths: []string{"outcomes[0].calls", "outcomes[0].calls[0]"}},
		{name: "pass citing only a world call", result: journeyResult([]string{journeyOutcome("pass", `"3"`)}, nil, "null"), paths: []string{"outcomes[0].calls", "outcomes[0].calls[0]"}},
		{name: "pass citing a user and a world call", result: journeyResult([]string{journeyOutcome("pass", `"1","3"`)}, nil, "null"), paths: []string{"outcomes[0].calls[1]"}},
		{name: "fail citing a user and a setup call", result: one(journeyOutcome("fail", `"1","2"`), gap), paths: []string{"outcomes[0].calls[1]"}},
		{name: "pass without calls", result: journeyResult([]string{journeyOutcome("pass", ``)}, nil, "null"), paths: []string{"outcomes[0].calls"}},
		{name: "unreached citing a setup call", result: one(unreached, gap)},
		{name: "unreached without calls and a null call", result: one(journeyOutcome("unreached", ``), noCall)},
		{name: "unreached without a surprise", result: one(unreached), paths: []string{"outcomes[0]"}},
		{name: "fail with only a nonblocking surprise", result: one(fail, warning), paths: []string{"outcomes[0]"}},
		{name: "pass with a nonblocking surprise", result: one(pass, warning)},
		{name: "blocking surprise without an affected outcome", result: one(pass, journeySurprise(`"1"`, "blocking", ``, "no", `null`)), paths: []string{"surprises[0].explains"}},
		{name: "citation absent from the record", result: one(journeyOutcome("unreached", `"9"`), gap), paths: []string{"outcomes[0].calls[0]"}},
		{name: "citation not decimal", result: journeyResult([]string{journeyOutcome("pass", `"1","1.0"`)}, nil, "null"), paths: []string{"outcomes[0].calls[1]"}},
		{name: "fail without failed state", result: journeyResult([]string{fail}, []string{gap}, "null"), paths: []string{"failed_state"}},
		{name: "unreached without failed state", result: journeyResult([]string{unreached}, []string{gap}, "null"), paths: []string{"failed_state"}},
		{name: "surprise without failed state", result: journeyResult([]string{pass}, []string{warning}, "null"), paths: []string{"failed_state"}},
		{name: "surprise with failed state", result: one(pass, warning)},
		{name: "surprise at a call absent from the record", result: one(pass, journeySurprise(`"7"`, "nonblocking", ``, "no", `null`)), paths: []string{"surprises[0].call"}},
		{name: "unrepeated surprise", result: one(pass, journeySurprise(`"1"`, "nonblocking", ``, "no", `null`))},
		{name: "reproduced without a repeat", result: one(pass, journeySurprise(`"1"`, "nonblocking", ``, "no", `"yes"`)), paths: []string{"surprises[0].reproduced"}},
		{name: "repeat without reproduced", result: one(pass, journeySurprise(`"1"`, "nonblocking", ``, "yes", `null`)), paths: []string{"surprises[0].reproduced"}},
		{
			name:   "a second independent gap needs its own surprise",
			result: journeyResult([]string{journeyOutcome("fail", `"1"`), unreached}, []string{gap}, state),
			paths:  []string{"outcomes[1]"},
		},
		{
			name: "two independent gaps each explained",
			result: journeyResult([]string{journeyOutcome("fail", `"1"`), unreached},
				[]string{gap, journeySurprise(`null`, "blocking", `"2"`, "no", `null`)}, state),
		},
		{
			name: "one surprise explains outcomes that share a cause",
			result: journeyResult([]string{journeyOutcome("fail", `"1"`), unreached},
				[]string{journeySurprise(`"1"`, "blocking", `"1","2"`, "yes", `"yes"`)}, state),
		},
		{name: "explains a passing outcome", result: journeyResult([]string{pass, fail}, []string{journeySurprise(`"1"`, "blocking", `"1","2"`, "no", `null`)}, state), paths: []string{"surprises[0].explains[0]"}},
		{name: "explains an outcome past the list", result: one(fail, journeySurprise(`"1"`, "blocking", `"1","2"`, "no", `null`)), paths: []string{"surprises[0].explains[1]"}},
		{name: "explains with a nondecimal position", result: one(fail, journeySurprise(`"1"`, "blocking", `"1","1.0"`, "no", `null`)), paths: []string{"surprises[0].explains[1]"}},
		{name: "nonblocking surprise explains an outcome", result: one(fail, journeySurprise(`"1"`, "nonblocking", `"1"`, "no", `null`)), paths: []string{"surprises[0].explains[0]", "outcomes[0]"}},
		{name: "null call on a nonblocking surprise", result: one(pass, journeySurprise(`null`, "nonblocking", ``, "no", `null`)), paths: []string{"surprises[0].call"}},
		{name: "null call that was reproduced", result: one(unreached, journeySurprise(`null`, "blocking", `"1"`, "yes", `"yes"`)), paths: []string{"surprises[0].call"}},
		{name: "null call that explains a failed outcome", result: one(fail, noCall), paths: []string{"surprises[0].call"}},
		{name: "null call that explains nothing", result: one(pass, journeySurprise(`null`, "blocking", ``, "no", `null`)), paths: []string{"surprises[0].call", "surprises[0].explains"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertProblems(t, role.Validate([]byte(tc.result), ctx), tc.paths...)
		})
	}
}

// Reject granting spent without a refusal and checking only the first answer.
func TestValidateJourneyJudge(t *testing.T) {
	role := loadRole(t, "journey-judge")
	for _, tc := range []struct {
		name, answer string
		refusal      bool
		problems     []string
	}{
		{name: "real", answer: "real"},
		{name: "flake", answer: "flake"},
		{name: "environment", answer: "environment"},
		{name: "real on refusal", answer: "real", refusal: true},
		{name: "flake on refusal", answer: "flake", refusal: true},
		{name: "environment on refusal", answer: "environment", refusal: true},
		{name: "spent on refusal", answer: "spent", refusal: true},
		{name: "spent without refusal", answer: "spent", problems: []string{"judgements[1].answer"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := fmt.Sprintf(`{"judgements":[
				{"surprise":"1","answer":"real","reason":"The source caused the failure.","calls":[]},
				{"surprise":"2","answer":%q,"reason":"The log identifies the cause.","calls":[]}
			],"cause":null}`, tc.answer)
			assertProblems(t, role.Validate([]byte(result), Context{Refusal: tc.refusal}), tc.problems...)
		})
	}
}

// Shape checks alone would accept issues outside the candidate list or below
// the template limit but above capacity. Checking blocks against the candidates
// would let a draft name an issue the plan leaves out.
func TestValidateReleasePlanner(t *testing.T) {
	role := loadRole(t, "release-planner")
	const task = `{"key":"fix-ci-wait","kind":"task","title":"Fix the CI wait","body":"**Acceptance criteria:** CI resumes after a retry.","workflow":null,"blocks":[12],"mode":"direct","reason":"The affected check is known."}`
	const design = `{"key":"settle-ci-ownership","kind":"design","title":"Settle CI ownership","body":"**Acceptance criteria:** The retry owner is decided.","workflow":null,"blocks":[12],"mode":null,"reason":null}`
	const stopped = `{"status":"stopped","issues":null,"drafts":null,"summary":null,"need":{"kind":"environment","missing":"Test command","blocks":null,"why":null,"issue":null,"commands":["test"],"tried":null,"state":null,"concluded":null,"suggest":null,"category":null,"scope":null,"steps":null}}`
	plan := func(entries []string, drafts ...string) string {
		return fmt.Sprintf(`{"status":"plan","issues":[%s],"drafts":[%s],"summary":"Restore reliable CI.","need":null}`,
			strings.Join(entries, ","), strings.Join(drafts, ","))
	}
	entry := func(number int) string {
		return fmt.Sprintf(`{"number":%d,"reason":"Unblocks a release check."}`, number)
	}
	var manyCandidates []int
	var manyEntries []string
	for i := 1; i <= 101; i++ {
		manyCandidates = append(manyCandidates, i)
		manyEntries = append(manyEntries, entry(i))
	}
	single := []string{entry(12)}
	candidates := []int{12, 13, 14}
	for _, tc := range []struct {
		name, result, path string
		capacity           int
		candidates         []int
	}{
		{name: "task and design", result: plan(single, task, design), capacity: 1, candidates: candidates},
		{name: "no drafts", result: plan(single), capacity: 1, candidates: candidates},
		{name: "empty plan", result: plan(nil), capacity: 2, candidates: candidates},
		{name: "stopped", result: stopped},
		{name: "non-candidate", result: plan([]string{entry(15)}), capacity: 2, candidates: candidates, path: "issues[0].number"},
		{name: "issue number overflows int", result: plan([]string{`{"number":99999999999999999999,"reason":"Too large."}`}), capacity: 2, candidates: candidates, path: "issues[0].number"},
		{name: "repeat", result: plan([]string{entry(12), entry(12)}), capacity: 2, candidates: candidates, path: "issues[1].number"},
		{name: "over capacity", result: plan([]string{entry(12), entry(13), entry(14)}), capacity: 2, candidates: candidates, path: "issues"},
		{name: "at template limit", result: plan(manyEntries[:100]), capacity: 200, candidates: manyCandidates},
		{name: "over template limit", result: plan(manyEntries), capacity: 200, candidates: manyCandidates, path: "issues"},
		{name: "lost capacity", result: plan(single), candidates: candidates, path: "issues"},
		{name: "empty plan with lost capacity", result: plan(nil), candidates: candidates},
		{name: "blocks an unplanned candidate", result: plan(single, strings.Replace(task, "[12]", "[13]", 1)), capacity: 2, candidates: candidates, path: "drafts[0].blocks[0]"},
		{name: "blocks issue number overflows int", result: plan(single, strings.Replace(task, "[12]", "[99999999999999999999]", 1)), capacity: 2, candidates: candidates, path: "drafts[0].blocks[0]"},
		{name: "blocks nothing", result: plan(single, strings.Replace(task, "[12]", "[]", 1)), capacity: 2, candidates: candidates, path: "drafts[0].blocks"},
		{name: "direct without reason", result: plan(single, strings.Replace(task, `"The affected check is known."`, "null", 1)), capacity: 1, candidates: candidates, path: "drafts[0].reason"},
		{name: "design with mode", result: plan(single, strings.Replace(design, `"mode":null`, `"mode":"plan"`, 1)), capacity: 1, candidates: candidates, path: "drafts[0].mode"},
		{name: "design with workflow", result: plan(single, strings.Replace(design, `"workflow":null`, `"workflow":`+completeWorkflow, 1)), capacity: 1, candidates: candidates, path: "drafts[0].workflow"},
		{name: "wrong acceptance section", result: plan(single, strings.Replace(task, "**Acceptance criteria:**", "**Done when:**", 1)), capacity: 1, candidates: candidates, path: "drafts[0].body"},
		{name: "malformed key", result: plan(single, strings.Replace(task, "fix-ci-wait", "fix--ci-wait", 1)), capacity: 1, candidates: candidates, path: "drafts[0].key"},
		{name: "duplicate key", result: plan(single, task, task), capacity: 1, candidates: candidates, path: "drafts[1].key"},
		{
			name: "four drafts",
			result: plan(single, task, design, strings.Replace(task, "fix-ci-wait", "third", 1),
				strings.Replace(task, "fix-ci-wait", "fourth", 1)),
			capacity:   1,
			candidates: candidates,
			path:       "drafts",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := Context{ReleaseCandidates: tc.candidates, ReleaseCapacity: tc.capacity, RequiredSection: "Acceptance criteria"}
			var paths []string
			if tc.path != "" {
				paths = []string{tc.path}
			}
			assertProblems(t, role.Validate([]byte(tc.result), ctx), paths...)
		})
	}
	t.Run("task workflow", func(t *testing.T) {
		checkDraftWorkflow(t, role, []byte(plan(single, task)), Context{
			ReleaseCandidates: candidates,
			ReleaseCapacity:   1,
			RequiredSection:   "Acceptance criteria",
		}, "drafts[0].workflow")
	})
}

func TestValidateWashup(t *testing.T) {
	role := loadRole(t, "washup")
	const task = `{"key":"fix-ci-wait","kind":"task","title":"Fix the CI wait","body":"The same check stalled across changes.","workflow":null,"priority":"priority/p1","evidence":[12,13],"mode":"direct","reason":"The affected check is known."}`
	const design = `{"key":"settle-ci-ownership","kind":"design","title":"Settle CI ownership","body":"Two controllers retry the same check.","workflow":null,"priority":"priority/p1","evidence":[12,13],"mode":null,"reason":null}`
	result := func(drafts ...string) string {
		return `{"status":"done","need":null,"drafts":[` + strings.Join(drafts, ",") + `]}`
	}
	taskWithWorkflow := strings.Replace(task, `"workflow":null`, `"workflow":`+completeWorkflow, 1)
	designWithWorkflow := strings.Replace(design, `"workflow":null`, `"workflow":`+completeWorkflow, 1)
	spike := strings.Replace(design, `"kind":"design"`, `"kind":"spike"`, 1)
	spikeWithWorkflow := strings.Replace(spike, `"workflow":null`, `"workflow":`+completeWorkflow, 1)

	for _, tc := range []struct {
		name, result string
		cap          int
		onlyTop      bool
		paths        []string
	}{
		{name: "valid task and design", result: result(task, design), cap: 2},
		{name: "mixed workflow classification", result: result(taskWithWorkflow, strings.Replace(task, "fix-ci-wait", "fix-review-wait", 1), design)},
		{name: "ineligible workflow classified per draft", result: result(designWithWorkflow, taskWithWorkflow), paths: []string{"drafts[0].workflow"}},
		{name: "spike without workflow", result: result(spike)},
		{name: "spike with workflow", result: result(spikeWithWorkflow), paths: []string{"drafts[0].workflow"}},
		{name: "no findings", result: result()},
		{name: "one cited item", result: result(strings.Replace(task, "[12,13]", "[12]", 1)), paths: []string{"drafts[0].evidence"}},
		{name: "repeated citation", result: result(strings.Replace(task, "[12,13]", "[12,12]", 1)), paths: []string{"drafts[0].evidence"}},
		{name: "outside the record", result: result(strings.Replace(task, "[12,13]", "[12,14]", 1)), paths: []string{"drafts[0].evidence[1]"}},
		{name: "highest priority", result: result(strings.Replace(task, "priority/p1", "priority/p0", 1)), paths: []string{"drafts[0].priority"}},
		{name: "unconfigured priority", result: result(strings.Replace(task, "priority/p1", "priority/p2", 1)), paths: []string{"drafts[0].priority"}},
		{name: "missing priority when a lower one exists", result: result(strings.Replace(task, `"priority/p1"`, "null", 1)), paths: []string{"drafts[0].priority"}},
		{name: "null priority when only the top exists", result: result(strings.Replace(task, `"priority/p1"`, "null", 1)), onlyTop: true},
		{name: "above the default cap", result: result(task, task, task, task, task, task), paths: []string{"drafts"}},
		{name: "above the configured cap", result: result(task, design, task), cap: 2, paths: []string{"drafts"}},
		{name: "above the template cap even with a higher configured cap", result: result(task, task, task, task, task, task), cap: 6, paths: []string{"drafts"}},
		{name: "mode on a design", result: result(strings.Replace(design, `"mode":null`, `"mode":"plan"`, 1)), paths: []string{"drafts[0].mode"}},
		{name: "direct task without a reason", result: result(strings.Replace(task, `"The affected check is known."`, "null", 1)), paths: []string{"drafts[0].reason"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := Context{Record: []int{12, 13}, Priorities: []string{"priority/p0", "priority/p1"}, DraftCap: tc.cap}
			if tc.onlyTop {
				ctx.Priorities = ctx.Priorities[:1]
			}
			assertProblems(t, role.Validate([]byte(tc.result), ctx), tc.paths...)
		})
	}

	t.Run("task workflow", func(t *testing.T) {
		checkDraftWorkflow(t, role, []byte(result(task)), Context{
			Record:     []int{12, 13},
			Priorities: []string{"priority/p0", "priority/p1"},
		}, "drafts[0].workflow")
	})
}

// Each action must enforce its own fields. An all-optional result would accept
// missing and foreign fields, and the text constructors alone accept blanks.
func TestValidateTriager(t *testing.T) {
	role := loadRole(t, "triager")
	draft := func(defect string, pullRequest any) document {
		return document{
			"title":               "Resolve the prerequisite",
			"body":                "**Done when:** The prerequisite check passes.",
			"blocked_by":          []int{},
			"defect":              defect,
			"defect_pull_request": pullRequest,
			"workflow":            nil,
		}
	}
	statement := document{
		"category": "access",
		"missing":  "Access to the fixture repository",
		"blocks":   "The fixture cannot be read.",
		"why":      "Only the maintainer can grant access.",
		"steps":    "Grant the repository read access.",
	}
	fields := document{
		"guidance":           "Run the check on the new input.",
		"blocked_by":         []int{12},
		"release_dependants": []int{},
		"draft":              draft("none", nil),
		"mode":               "plan",
		"mode_reason":        "The approach is decided.",
		"pr_disposition":     "keep",
		"evidence":           "The default branch already handles the input.",
		"statement":          statement,
	}
	spec, err := decodeDocument([]byte(completeWorkflow))
	if err != nil {
		t.Fatal(err)
	}
	part := func(key string, workflow any) document {
		p := draft("none", nil)
		delete(p, "blocked_by")
		p["key"], p["workflow"] = key, workflow
		p["design"] = "docs/design/issues.md"
		p["outcome"] = "The prerequisite check passes."
		return p
	}
	fields["parts"] = []document{part("first", spec), part("second", nil)}
	base := document{"action": nil, "reason": "The check report identifies the obstacle."}
	for name := range fields {
		base[name] = nil
	}
	encode := func(t *testing.T, doc document) []byte {
		t.Helper()
		data, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	withField := func(doc document, path string, value any) document {
		changed := maps.Clone(doc)
		if parent, name, nested := strings.Cut(path, "."); nested {
			group := maps.Clone(doc[parent].(document))
			group[name] = value
			changed[parent] = group
		} else {
			changed[path] = value
		}
		return changed
	}
	replacement := map[string][]byte{
		"replacement.md": []byte(strings.Repeat("The source issue still needs this work.\n", 120) +
			"\n**Done when:** The remaining check passes.\n"),
	}
	textPaths := []string{
		"reason",
		"guidance",
		"mode_reason",
		"evidence",
		"draft.title",
		"draft.body",
		"statement.missing",
		"statement.blocks",
		"statement.why",
		"statement.steps",
	}
	for _, tc := range []struct {
		action      string
		values      document
		replacement bool
	}{
		{action: "retry", values: document{"guidance": fields["guidance"]}},
		{action: "existing", values: document{"blocked_by": fields["blocked_by"], "release_dependants": fields["release_dependants"]}},
		{action: "task", values: document{"draft": draft("merged", nil), "mode": "plan", "guidance": fields["guidance"]}},
		{action: "design", values: document{"draft": fields["draft"]}},
		{action: "change", values: document{"guidance": fields["guidance"]}, replacement: true},
		{action: "redo", values: document{"guidance": fields["guidance"], "pr_disposition": "keep"}, replacement: true},
		{
			action: "split",
			values: document{
				"parts":              fields["parts"],
				"guidance":           fields["guidance"],
				"release_dependants": []int{14},
				"pr_disposition":     "close",
			},
		},
		{action: "close_issue", values: document{"evidence": fields["evidence"]}},
		{action: "maintainer", values: document{"statement": statement}},
	} {
		t.Run(tc.action, func(t *testing.T) {
			valid := withField(base, "action", tc.action)
			maps.Copy(valid, tc.values)
			assertProblems(t, role.Validate(encode(t, valid), Context{}))
			if valid["draft"] != nil {
				spec, err := decodeDocument([]byte(completeWorkflow))
				if err != nil {
					t.Fatal(err)
				}
				withWorkflow := withField(valid, "draft.workflow", spec)
				var paths []string
				if tc.action == "design" {
					paths = []string{"draft.workflow"}
				}
				assertProblems(t, role.Validate(encode(t, withWorkflow), Context{}), paths...)
				if tc.action == "task" {
					t.Run("task workflow", func(t *testing.T) {
						checkDraftWorkflow(t, role, encode(t, valid), Context{}, "draft.workflow")
					})
					t.Run("direct task workflow", func(t *testing.T) {
						direct := withField(valid, "mode", "direct")
						direct["mode_reason"] = fields["mode_reason"]
						checkDraftWorkflow(t, role, encode(t, direct), Context{}, "draft.workflow")
					})
				}
			}
			if tc.replacement {
				assertProblems(t, role.ValidateFiles(encode(t, valid), replacement))
				assertProblems(t, role.ValidateFiles(encode(t, valid), nil), "replacement.md")
			} else {
				assertProblems(t, role.ValidateFiles(encode(t, valid), nil))
				assertProblems(t, role.ValidateFiles(encode(t, valid), replacement), "replacement.md")
			}

			required := []string{"reason"}
			for _, name := range slices.Sorted(maps.Keys(fields)) {
				if name == "pr_disposition" && (tc.replacement || tc.action == "split") {
					continue
				}
				if valid[name] != nil {
					required = append(required, name)
					continue
				}
				t.Run("foreign "+name, func(t *testing.T) {
					changed := withField(valid, name, fields[name])
					assertProblems(t, role.Validate(encode(t, changed), Context{}), name)
				})
			}
			if valid["draft"] != nil {
				required = append(required, "draft.title", "draft.body", "draft.blocked_by", "draft.defect")
			}
			if valid["statement"] != nil {
				required = append(required, "statement.category", "statement.missing", "statement.blocks", "statement.why", "statement.steps")
			}
			for _, path := range required {
				t.Run("null "+path, func(t *testing.T) {
					changed := withField(valid, path, nil)
					// Isolate the missing field from its dependent field.
					switch path {
					case "mode":
						changed["mode_reason"] = nil
					case "draft.defect":
						changed["draft"].(document)["defect_pull_request"] = nil
					}
					assertProblems(t, role.Validate(encode(t, changed), Context{}), path)
				})
				if slices.Contains(textPaths, path) {
					t.Run("invalid text "+path, func(t *testing.T) {
						for _, value := range []any{"", "  ", 1} {
							changed := withField(valid, path, value)
							assertProblems(t, role.Validate(encode(t, changed), Context{}), path)
						}
					})
				}
			}
			switch tc.action {
			case "existing":
				changed := withField(valid, "blocked_by", []int{})
				assertProblems(t, role.Validate(encode(t, changed), Context{}), "blocked_by")
			case "design":
				changed := withField(valid, "draft.defect_pull_request", 13)
				assertProblems(t, role.Validate(encode(t, changed), Context{}), "draft.defect_pull_request")
			case "maintainer":
				withoutSteps := maps.Clone(statement)
				delete(withoutSteps, "steps")
				changed := withField(valid, "statement", withoutSteps)
				assertProblems(t, role.Validate(encode(t, changed), Context{}), "statement.steps")
			}
		})
	}
	for _, action := range []any{nil, "spike"} {
		changed := withField(base, "action", action)
		assertProblems(t, role.Validate(encode(t, changed), Context{}), "action")
	}
}

// Reject conflating a workflow discovery with either successful planning or a
// journey-only request, and accepting a marked plan without its public route.
func TestPlannerWorkflowRequests(t *testing.T) {
	role := loadRole(t, "planner")
	plan := `{"status":"plan","steps":[{"title":"Fix","kind":"planned"}],"paths":[],"risk":[],"need":null,"journey":null,"workflow":null}`
	workflow := `{"status":"workflow","steps":null,"paths":null,"risk":null,"need":null,"journey":null,"workflow":` + completeWorkflow + `}`
	journey := `{"status":"journey","steps":null,"paths":null,"risk":null,"need":null,"journey":` + fullJourney + `,"workflow":null}`
	discovery := strings.Replace(plan, `"workflow":null`, `"workflow":`+completeWorkflow, 1)
	marked := Context{RequestKind: "plan", MarkConfigured: true, Marked: true}
	assertProblems(t, role.Validate([]byte(plan), marked), "workflow")
	marked.HasWorkflow = true
	assertProblems(t, role.Validate([]byte(plan), marked))
	assertProblems(t, role.Validate([]byte(discovery), Context{RequestKind: "plan"}))
	assertProblems(t, role.Validate([]byte(discovery), Context{RequestKind: "plan", MarkConfigured: true}), "journey")
	assertProblems(t, role.Validate([]byte(strings.Replace(discovery, `"journey":null`, `"journey":`+fullJourney, 1)), Context{RequestKind: "plan", MarkConfigured: true}))
	assertProblems(t, role.Validate([]byte(workflow), Context{RequestKind: "workflow"}))
	assertProblems(t, role.Validate([]byte(strings.Replace(workflow, `"paths":null`, `"paths":[]`, 1)), Context{RequestKind: "workflow"}), "paths")
	assertProblems(t, role.Validate([]byte(workflow), Context{RequestKind: "plan"}), "status")
	assertProblems(t, role.Validate([]byte(plan), Context{RequestKind: "workflow"}), "status")
	assertProblems(t, role.Validate([]byte(journey), Context{RequestKind: "workflow"}), "status")
	assertProblems(t, role.Validate([]byte(journey), Context{RequestKind: "journey"}))
	assertProblems(t, role.Validate([]byte(workflow), Context{RequestKind: "journey"}), "status")
	assertProblems(t, role.Validate([]byte(strings.Replace(workflow, completeWorkflow, "null", 1)), Context{RequestKind: "workflow"}), "workflow")
	assertProblems(t, role.Validate([]byte(strings.Replace(workflow, `"journey":null`, `"journey":`+fullJourney, 1)), Context{RequestKind: "workflow"}), "journey")
	assertProblems(t, role.ValidateFiles([]byte(workflow), map[string][]byte{"plan.md": []byte("A plan.")}), "plan.md")
	assertProblems(t, role.ValidateFiles([]byte(discovery), nil), "plan.md")
}

// A workflow answer cannot deliver a commit, and all authors must refuse
// ordinary delivery of marked work until the route is in force.
func TestAuthorWorkflowResponses(t *testing.T) {
	implementer := `{"status":"workflow","summary":null,"commit":null,"risks":null,"decisions":null,"follow_ups":null,"need":null,"met":null,"journey":null,"workflow":` + completeWorkflow + `}`
	debugger := `{"status":"workflow","commit":null,"cause":null,"ruled_out":null,"need":null,"workflow":` + completeWorkflow + `}`
	done := `{"status":"done","summary":"The change.","commit":{"subject":"Fix the input","body":"The old input fails."},"risks":[],"decisions":[],"follow_ups":[],"need":null,"met":null,"journey":null,"workflow":null}`
	debuggerDone := `{"status":"done","commit":{"subject":"Fix the input","body":"The old input fails."},"cause":"Missing value","ruled_out":"The input was readable","need":null,"workflow":null}`
	for _, tc := range []struct{ role, workflow, done string }{
		{"implementer", implementer, done},
		{"mechanical-implementer", implementer, done},
		{"debugger", debugger, debuggerDone},
	} {
		t.Run(tc.role, func(t *testing.T) {
			role := loadRole(t, tc.role)
			marked := Context{Marked: true, MarkConfigured: true}
			assertProblems(t, role.Validate([]byte(tc.workflow), marked))
			assertProblems(t, role.Validate([]byte(tc.workflow), Context{}))
			assertProblems(t, role.Validate([]byte(tc.done), marked), "workflow")
			marked.HasWorkflow = true
			assertProblems(t, role.Validate([]byte(tc.done), marked))
			assertProblems(t, role.Validate([]byte(strings.Replace(tc.done, `"workflow":null`, `"workflow":`+completeWorkflow, 1)), marked), "workflow")
			assertProblems(t, role.Validate([]byte(strings.Replace(tc.workflow, completeWorkflow, "null", 1)), marked), "workflow")
			assertProblems(t, role.Validate([]byte(strings.Replace(tc.workflow, `"commit":null`, `"commit":{"subject":"Fix input","body":"Fix it."}`, 1)), marked), "commit")
			if _, err := role.PullRequestMessage([]byte(tc.workflow), marked); err == nil {
				t.Fatal("workflow produced a pull request message")
			}
		})
	}
	assertProblems(t, loadRole(t, "debugger").ValidateFiles([]byte(debugger), map[string][]byte{"hand-back.md": []byte("Hand back.")}), "hand-back.md")
}

// Reject delegated authority without a scope, including from stored results
// written before the scope field was available.
func TestRequirementNeedScope(t *testing.T) {
	template := loadRole(t, "planner")
	const need = `{"status":"stopped","steps":null,"paths":null,"risk":null,"journey":null,"workflow":null,"need":{"kind":"maintainer","missing":"A decision","blocks":"The stated requirements conflict.","why":"The choice changes a requirement.","issue":null,"commands":null,"tried":null,"state":null,"concluded":null,"suggest":null,"category":"requirement","scope":"local","steps":"Choose between the two cited clauses."}}`
	for _, tc := range []struct {
		name, result string
		valid        bool
	}{
		{"local", need, true},
		{"reserved", strings.Replace(need, "\"local\"", "\"reserved\"", 1), true},
		{"null", strings.Replace(need, "\"local\"", "null", 1), false},
		{"omitted", strings.Replace(need, "\"scope\":\"local\",", "", 1), false},
		{"unrecognised", strings.Replace(need, "\"local\"", "\"ask\"", 1), false},
		{"access with scope", strings.Replace(need, "\"requirement\"", "\"access\"", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := template.ValidateStored([]byte(tc.result))
			if tc.valid && err != nil || !tc.valid && (err == nil || !strings.Contains(err.Error(), "need.scope")) {
				t.Fatalf("valid = %t, validation error = %v", tc.valid, err)
			}
		})
	}
}
