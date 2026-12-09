package control

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/roles"
)

const kindlingExample = "../../kindling.example.toml"

func loadKindlingExample(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load(kindlingExample, map[string]agent.Capabilities{
		"claude": {Efforts: []string{"low", "medium", "high"}},
		"codex":  {Efforts: []string{"low", "medium", "high"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func implementerDone(subject string, followUps []templateFollowUp) implementerTemplateResult {
	r := implementerTemplateResult{
		Status: "done", Summary: new("Update the change."),
		Risks: []string{}, FollowUps: append([]templateFollowUp{}, followUps...),
	}
	r.Commit = &struct {
		Subject string `json:"subject"`
		Body    string `json:"body"`
	}{Subject: subject}
	return r
}

// Convert existing test fixtures to the template shape. Tests of translation
// construct their own inputs and expected drafts independently.
func templateDraftsForTest(drafts []draft) []templateFollowUp {
	out := make([]templateFollowUp, 0, len(drafts))
	for _, d := range drafts {
		up := templateFollowUp{
			Key: d.Key, Title: d.Title, Body: d.Body, Kind: d.Kind,
			Areas: append([]string{}, d.Areas...), After: []string{},
			BlockedBy: append([]int{}, d.BlockedBy...), Blocks: append([]int{}, d.Blocks...),
		}
		if d.Parent != 0 {
			up.Parent = new(d.Parent)
		}
		if d.ParentDraft != 0 {
			up.ParentDraft = new(drafts[d.ParentDraft-1].Key)
		}
		if d.Kind == draftTask {
			up.Accepts = new("no")
			if d.Accepts {
				up.Accepts = new("yes")
			}
		}
		for _, n := range d.After {
			up.After = append(up.After, drafts[n-1].Key)
		}
		out = append(out, up)
	}
	return out
}

func linkedTemplateFollowUps() []templateFollowUp {
	return []templateFollowUp{
		{
			Key: "parent-epic", Title: "Improve scheduling guarantees", Kind: "epic",
			Body:  formBody("Group the scheduler's reliability work.", "scheduling tolerates interrupted workers."),
			Areas: []string{}, After: []string{}, BlockedBy: []int{}, Blocks: []int{},
		},
		{
			Key: "accept-it", Title: "Verify interrupted workers recover", Kind: "task",
			Body:  formBody("Exercise recovery of interrupted workers.", "a replacement worker completes the job."),
			Areas: []string{"area/x"}, ParentDraft: new("parent-epic"), Accepts: new("yes"),
			After: []string{"parent-epic"}, BlockedBy: []int{7}, Blocks: []int{8},
		},
		{
			Key: "under-issue", Title: "Measure image storage usage", Kind: "spike",
			Body:   formBody("Measure how much storage image layers take.", "layer sizes are recorded."),
			Parent: new(9), Areas: []string{}, After: []string{}, BlockedBy: []int{}, Blocks: []int{},
		},
	}
}

// An omitted or misnamed property, dropped acceptance flag or incorrect
// position must fail even when the JSON values survive encoding and decoding.
func TestFollowUpRoundTripsThroughTheTemplateSchema(t *testing.T) {
	f := newFiling(t)
	f.add(github.Issue{Number: 8})
	f.addEpic(9)
	cfg := loadKindlingExample(t)
	ups := linkedTemplateFollowUps()
	want := []draft{
		{Key: "parent-epic", Title: ups[0].Title, Body: ups[0].Body, Kind: draftEpic, Areas: []string{}, BlockedBy: []int{}, Blocks: []int{}},
		{
			Key: "accept-it", Title: ups[1].Title, Body: ups[1].Body, Kind: draftTask,
			Areas: []string{"area/x"}, ParentDraft: 1, Accepts: true,
			After: []int{1}, BlockedBy: []int{7}, Blocks: []int{8},
		},
		{Key: "under-issue", Title: ups[2].Title, Body: ups[2].Body, Kind: draftSpike, Parent: 9, Areas: []string{}, BlockedBy: []int{}, Blocks: []int{}},
	}
	check := func(t *testing.T, drafts []draft, problems []string) {
		t.Helper()
		if len(problems) != 0 || !reflect.DeepEqual(drafts, want) {
			t.Fatalf("translated drafts = %+v, problems = %v, want %+v", drafts, problems, want)
		}
		if _, err := f.s.checkDrafts(context.Background(), 7, drafts); err != nil {
			t.Fatalf("filing refused the translated drafts: %v", err)
		}
	}

	t.Run("implementer", func(t *testing.T) {
		input := implementerDone("Record follow-ups", ups)
		var decoded implementerTemplateResult
		assertTemplateRoundTrip(t, cfg.Templates[config.RoleImplementer], input, &decoded)
		result, problems := decoded.kindling()
		check(t, result.Drafts, problems)
	})
	t.Run("reviewer", func(t *testing.T) {
		input := reviewerTemplateResult{Verdict: "approve", Summary: "The change passes review.", Findings: []templateFinding{}, FollowUps: ups}
		var decoded reviewerTemplateResult
		assertTemplateRoundTrip(t, cfg.Templates[config.RoleReviewer], input, &decoded)
		result, problems := decoded.kindling()
		check(t, followUpDrafts(result.Findings), problems)
	})
}

func assertTemplateRoundTrip[T any](t *testing.T, tmpl *roles.Template, input T, decoded *T) {
	t.Helper()
	raw := json.RawMessage(mustJSON(input))
	var schema jsonschema.Schema
	if err := json.Unmarshal(tmpl.Schema(), &schema); err != nil {
		t.Fatal(err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	var document any
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	if err := resolved.Validate(document); err != nil {
		t.Fatalf("derived schema refused the result: %v", err)
	}
	if problems := decodeTemplate(tmpl, raw, roles.Context{}, decoded); len(problems) != 0 {
		t.Fatalf("cannot decode template result: %v", problems)
	}
	if !reflect.DeepEqual(*decoded, input) {
		t.Fatalf("decoded %+v, want %+v", *decoded, input)
	}
}

// A template property without a corresponding JSON tag would be dropped on
// unmarshalling. Check every object, including nullable and list entries.
func TestTemplateTypesMatchTheirSchemas(t *testing.T) {
	cfg := loadKindlingExample(t)
	for role, result := range map[string]any{
		config.RoleImplementer: implementerTemplateResult{},
		config.RoleReviewer:    reviewerTemplateResult{},
	} {
		t.Run(role, func(t *testing.T) {
			var schema jsonschema.Schema
			if err := json.Unmarshal(cfg.Templates[role].Schema(), &schema); err != nil {
				t.Fatal(err)
			}
			checkTemplateTags(t, role, reflect.TypeOf(result), &schema)
		})
	}
}

func checkTemplateTags(t *testing.T, path string, typ reflect.Type, schema *jsonschema.Schema) {
	t.Helper()
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if typ.Kind() == reflect.Slice {
		typ, schema = typ.Elem(), schema.Items
		if schema == nil {
			t.Fatalf("%s: expected an array schema", path)
		}
	}
	if len(schema.AnyOf) != 0 {
		for _, option := range schema.AnyOf {
			if option.Properties != nil {
				schema = option
				break
			}
		}
	}
	if typ.Kind() != reflect.Struct {
		if len(schema.Properties) != 0 {
			t.Errorf("%s: Go type %v does not carry the schema's properties", path, typ)
		}
		return
	}
	if typ.NumField() != len(schema.Properties) {
		t.Errorf("%s: %v has %d fields, schema has %d properties", path, typ, typ.NumField(), len(schema.Properties))
	}
	tags := map[string]bool{}
	for i := range typ.NumField() {
		field := typ.Field(i)
		tag := field.Tag.Get("json")
		property := schema.Properties[tag]
		if property == nil || tags[tag] {
			t.Errorf("%s: field %s has unmatched or duplicate tag %q", path, field.Name, tag)
			continue
		}
		tags[tag] = true
		checkTemplateTags(t, path+"."+tag, field.Type, property)
	}
}

// A forward reference must be refused before checks run. The corrected result
// must finish the same attempt and be the one recorded.
func TestAuthorRepairsAnUnknownFollowUpKey(t *testing.T) {
	ups := linkedTemplateFollowUps()
	ups[0].After = []string{"accept-it"}
	f, h := newImplementer(t,
		mustJSON(implementerDone("Record invalid follow-ups", ups)),
		mustJSON(implementerDone("Keep a valid follow-up", templateDraftsForTest([]draft{leaseDraft()}))),
	)
	f.s.config().Commands.Check = []string{"bash", "-ec", `test ! -e .checked && touch .checked`}

	if err := f.runAuthor(); err != nil {
		t.Fatal(err)
	}

	brief := h.readBrief(t, 2)
	if !strings.Contains(brief, "Your result was refused") || !strings.Contains(brief, `follow_ups[0].after[0]: "accept-it" is not the key of an earlier follow-up`) {
		t.Errorf("second round did not name the refused key:\n%s", brief)
	}
	if a := f.lastAttempt(config.RoleImplementer); a.Outcome != outcomeDone || a.Rounds != 2 {
		t.Errorf("attempt = %+v, want done in two rounds", a)
	}
	if comments := f.draftComments(); len(comments) != 1 || len(comments[0].Drafts) != 1 || comments[0].Drafts[0].Key != "lease-parser" {
		t.Errorf("recorded drafts = %+v, want only the repaired follow-up", comments)
	}
}

// Exercise the launch path with example configuration. This catches a
// hand-written schema or instruction file being sent in place of a template.
func TestTemplateRolesLaunchWithTheirSchemaAndInstructions(t *testing.T) {
	for _, tc := range []struct {
		role, template string
		web            bool
	}{
		{config.RoleImplementer, "implementer", true},
		{config.RoleReviewer, "reviewer", false},
		{config.RoleRiskyReviewer, "reviewer", false},
	} {
		t.Run(tc.role, func(t *testing.T) {
			h := &scriptedReviewer{results: []string{reviewResultJSON(outcomeApprove)}}
			if tc.role == config.RoleImplementer {
				f, _ := newImplementer(t)
				f.s.harnesses[h.Name()] = h
				r := implementerDone("Update the scheduler", nil)
				r.Risks = []string{"Recovery can take an extra polling interval."}
				h.results[0] = mustJSON(r)
				h.scripts = []string{"printf updated > scheduler.txt"}
				if err := f.runAuthor(); err != nil {
					t.Fatal(err)
				}
				if body := f.state().PRBody; !strings.Contains(body, "**Open risks**\n- Recovery can take an extra polling interval.") {
					t.Errorf("pull request is missing the open risk:\n%s", body)
				}
			} else {
				f, _ := reviewFixture(t, h, false, "")
				if tc.role == config.RoleRiskyReviewer {
					f.s.config().Risk.Label = "risk"
					f.edit(func(st *ghState) {
						st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: "risk"})
					})
				}
				if err := f.runReview(); err != nil {
					t.Fatal(err)
				}
				if a := f.lastAttempt(tc.role); a.Outcome != outcomeApprove {
					t.Errorf("attempt = %+v, want approval", a)
				}
			}
			if len(h.specs) != 1 {
				t.Fatalf("got %d launches, want one", len(h.specs))
			}
			spec := h.specs[0]
			tmpl, err := roles.Load(tc.template)
			if err != nil {
				t.Fatal(err)
			}
			supplement, err := os.ReadFile(filepath.Join(filepath.Dir(kindlingExample), "roles", tc.template+".md"))
			if err != nil {
				t.Fatal(err)
			}
			if spec.Web != tc.web || !bytes.Equal(spec.ResultSchema, tmpl.Schema()) {
				t.Errorf("launch web = %t, want %t and the schema from %s", spec.Web, tc.web, tc.template)
			}
			if spec.Instructions != tmpl.CommonBody+"\n"+tmpl.Body+"\n"+string(supplement) {
				t.Error("launch instructions do not match the template and supplement")
			}
			if tc.web && (strings.Contains(spec.Instructions, "katl-check") || !strings.Contains(spec.Brief, "The focused check here is `go test`")) {
				t.Error("the implementer did not get the focused check from its brief")
			}
		})
	}
}

// Each environment need reloads in the same attempt. Identical reload
// reports must allow a third turn without consuming the single check round.
func TestAuthorResumesAfterConsecutiveEnvironmentNeeds(t *testing.T) {
	need := templateNeed{Kind: needEnvironment, Missing: "The worker tool", Commands: []string{"bash"}}
	stopped := mustJSON(implementerTemplateResult{Status: outcomeStopped, Need: &need})
	f, _ := newImplementer(t)
	h := &scriptedReviewer{
		results: []string{stopped, stopped, mustJSON(implementerDone("Use the new tool", nil))},
		scripts: []string{"", "", "printf implemented > result.txt"},
	}
	f.s.harnesses[h.Name()] = h
	f.s.config().Limits.Rounds = 1
	f.s.config().Limits.Reloads = 2

	if err := f.runAuthor(); err != nil {
		t.Fatal(err)
	}

	if len(h.specs) != 3 {
		t.Fatalf("got %d launches, want three", len(h.specs))
	}
	for _, spec := range h.specs[1:] {
		if spec.Resume != "s1" || !strings.Contains(spec.Brief, "Development shell reload report:\n- bash: provided") {
			t.Errorf("launch = %+v, want the resumed session with the reload report", spec)
		}
	}
	if ledger := f.ledger(); len(ledger) != 1 || ledger[0].Outcome != outcomeDone || ledger[0].Rounds != 1 {
		t.Errorf("ledger = %+v, want one completed attempt of one round", ledger)
	}
	if content := f.repo.run(f.repo.origin, "show", branchName(7)+":result.txt"); content != "implemented" {
		t.Errorf("pushed file = %q", content)
	}
}

func TestAuthorDesignNeedStopsWithItsDetails(t *testing.T) {
	need := templateNeed{
		Kind: "design", Missing: "A retention policy", Blocks: new("Deleting old results"),
		Why: new("The design does not specify a retention period."),
	}
	f, h := newImplementer(t, mustJSON(implementerTemplateResult{Status: "stopped", Need: &need}))
	f.s.config().Commands.Check = []string{"false"}

	if err := f.runAuthor(); err != nil {
		t.Fatal(err)
	}
	a := f.lastAttempt(config.RoleImplementer)
	if h.calls != 1 || a.Outcome != outcomeStopped || a.Need == nil ||
		a.Need.Kind != needDesign || a.Need.Summary != need.Missing || a.Need.What != *need.Blocks || a.Need.Why != *need.Why {
		t.Errorf("attempt = %+v in %d turns, want one stopped turn that records the design need", a, h.calls)
	}
}

// A handover requested after a failed check uses the same contract as the
// author turn, with a read-only worktree. A legacy decoder would lose it.
func TestAuthorRecordsRequestedTemplateHandover(t *testing.T) {
	need := templateNeed{
		Kind: needHandover, Missing: "The check needs a new fixture", Tried: new("Reworked the fixture twice."),
		Concluded: new("The second worker still exits early."), State: new("The check reproduces the early exit."),
		Suggest: new("retry"),
	}
	f, _ := newImplementer(t)
	h := &scriptedReviewer{
		results: []string{
			mustJSON(implementerDone("Update the worker", nil)),
			mustJSON(implementerTemplateResult{Status: outcomeStopped, Need: &need}),
		},
		scripts: []string{"", `test "$KINDLING_TEST_WORK_MOUNT" = --ro-bind`},
	}
	f.s.harnesses[h.Name()] = h
	f.s.config().Limits.Rounds = 1
	f.s.config().Commands.Check = []string{"false"}

	if err := f.runAuthor(); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 2 || h.specs[1].Resume != "s1" || !bytes.Equal(h.specs[0].ResultSchema, h.specs[1].ResultSchema) {
		t.Fatalf("launches = %+v, want a handover turn with the implementer schema", h.specs)
	}
	a := f.lastAttempt(config.RoleImplementer)
	if a.Outcome != outcomeChecksFailed || a.Need == nil || a.Need.Built || a.Need.Kind != needHandover ||
		a.Need.What != *need.Tried || a.Need.Why != *need.Concluded || a.Need.State != *need.State || a.Need.Suggest != *need.Suggest {
		t.Errorf("attempt = %+v, need = %+v, want the requested handover", a, a.Need)
	}
}
