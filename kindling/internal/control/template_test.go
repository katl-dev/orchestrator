package control

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/roles/rolestest"
)

var implementerTmpl = func() *roles.Template {
	tmpl, err := roles.Load("implementer")
	if err != nil {
		panic(err)
	}
	return tmpl
}()

func implementerTemplate(testing.TB) *roles.Template { return implementerTmpl }

// templated renders an implementer result in the shape of the implementer's
// template, from the result type the rest of kindling reads, so that fixtures
// state what they mean and not the template's nulls.
func templated(t testing.TB, r author.ImplementerResult) string {
	t.Helper()
	s, err := renderTemplated(r)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// mustTemplated is templated for package-level fixtures.
func mustTemplated(r author.ImplementerResult) string {
	s, err := renderTemplated(r)
	if err != nil {
		panic(err)
	}
	return s
}

func renderTemplated(r author.ImplementerResult) (string, error) {
	out := map[string]any{
		"status": r.Status, "summary": nil, "commit": nil, "risks": nil,
		"decisions": nil, "follow_ups": nil, "need": nil, "met": nil, "journey": nil, "workflow": nil,
	}
	switch r.Status {
	case issue.OutcomeDone:
		out["summary"] = r.Summary
		out["commit"] = map[string]any{"subject": r.CommitSubject, "body": r.CommitBody}
		out["risks"] = []string{}
		out["decisions"] = answers.NonNil(r.Decisions)
		out["follow_ups"] = answers.RenderFollowUps(r.Drafts)
	case "stopped":
		out["need"] = templateNeedOf(r.Need)
	case issue.OutcomeMet:
		out["met"] = map[string]any{"account": r.Met.Account, "references": answers.NonNil(r.Met.Refs)}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return "", err
	}
	if err := implementerTmpl.Validate(b, roles.Context{}); err != nil {
		return "", fmt.Errorf("fixture is not in the template's shape: %w\n%s", err, b)
	}
	return string(b), nil
}

func templateNeedOf(n issue.Need) map[string]any {
	out := map[string]any{
		"kind": n.Kind, "missing": n.Summary, "blocks": nil, "why": nil, "issue": nil, "commands": nil,
		"tried": nil, "state": nil, "concluded": nil, "suggest": nil, "category": nil, "scope": nil, "steps": nil,
	}
	if n.Issue != 0 {
		out["issue"] = n.Issue
	}
	switch n.Kind {
	case issue.NeedEnvironment:
		out["commands"] = n.Tools
	case issue.NeedHandover:
		out["tried"], out["state"], out["concluded"], out["suggest"] = n.What, n.State, n.Why, n.Suggest
	case issue.NeedMaintainer:
		out["blocks"], out["why"], out["category"], out["steps"] = n.What, n.Why, n.Category, n.Do
		if n.Scope != "" {
			out["scope"] = n.Scope
		}
	default:
		out["blocks"], out["why"] = n.What, n.Why
	}
	return out
}

func TestDecodeImplementerTranslatesTheTemplateResult(t *testing.T) {
	tmpl := implementerTemplate(t)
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
		Start: "A running cluster", Commands: "seter issue graph --snapshot snapshot.json",
		Progress: "The issue counts appear.", Errors: "Supply a readable snapshot.", End: "The counts are shown.",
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
		Status: issue.OutcomeDone, Summary: "Does the thing.", CommitSubject: "Do the thing", CommitBody: "Because it matters.", Drafts: got.Drafts,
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

func TestDecodeImplementerNeeds(t *testing.T) {
	tmpl := implementerTemplate(t)
	for name, want := range map[string]issue.Need{
		"environment": {Kind: issue.NeedEnvironment, Summary: "jq is missing", Tools: []string{"jq"}},
		"handover":    {Kind: issue.NeedHandover, Summary: "stuck", What: "tried a", Why: "concluded b", State: "works", Suggest: "split"},
		"design":      {Kind: issue.NeedDesign, Summary: "decide", What: "blocks", Why: "why", Issue: 12},
		"maintainer":  {Kind: issue.NeedMaintainer, Summary: "sign in", What: "blocks", Why: "why", Category: "access", Do: "log in"},
	} {
		t.Run(name, func(t *testing.T) {
			got, problems := author.DecodeImplementer(tmpl, json.RawMessage(templated(t, author.ImplementerResult{Status: "stopped", Need: want})), nil)
			if len(problems) != 0 {
				t.Fatalf("problems %q", problems)
			}
			if want.Kind == issue.NeedEnvironment {
				// The template gives an environment need no explanation to carry over.
				want.What, want.Why = "jq is missing", "The development shell lacks jq."
			}
			if got.Status != "stopped" || marshal(t, got.Need) != marshal(t, want) {
				t.Errorf("need %s, want %s", marshal(t, got.Need), marshal(t, want))
			}
			if want.Kind == issue.NeedEnvironment {
				if p := answers.ValidateNeed(config.RoleImplementer, got.Need); len(p) != 0 {
					t.Errorf("translated environment need refused: %q", p)
				}
			}
		})
	}
}

func TestDecodeImplementerRefusesWhatTheTemplateRefuses(t *testing.T) {
	tmpl := implementerTemplate(t)
	_, problems := author.DecodeImplementer(tmpl, json.RawMessage(`{"status":"done"}`), nil)
	if len(problems) == 0 || !strings.Contains(strings.Join(problems, "\n"), "summary: required property is missing") {
		t.Errorf("problems %q, want the path and reason of the first missing property", problems)
	}
}

// Wrong implementations: a key that is zero-based, one that is dropped, and
// one that names a later or unknown follow-up, which would be filed under the
// wrong parent or none.
func TestTranslateFollowUpsRefusesKeysThatNameNoEarlierFollowUp(t *testing.T) {
	task := func(key string) answers.FollowUp {
		return answers.FollowUp{Key: key, Title: key, Body: key, Kind: draftTask, Areas: []string{}}
	}
	withAfter := func(f answers.FollowUp, keys ...string) answers.FollowUp { f.After = keys; return f }
	withParent := func(f answers.FollowUp, key string) answers.FollowUp { f.ParentDraft = &key; return f }
	for _, tt := range []struct {
		name string
		in   []answers.FollowUp
		want string
	}{
		{"a later key in after", []answers.FollowUp{task("a"), withAfter(task("b"), "c"), task("c")}, `follow_ups[1].after[0]: "c" names no earlier follow-up`},
		{"its own key in after", []answers.FollowUp{withAfter(task("a"), "a")}, `follow_ups[0].after[0]: "a" names no earlier follow-up`},
		{"an unknown parent_draft", []answers.FollowUp{task("a"), withParent(task("b"), "x")}, `follow_ups[1].parent_draft: "x" names no earlier follow-up`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			drafts, problems := answers.TranslateFollowUps("follow_ups", tt.in, nil)
			if drafts != nil || len(problems) != 1 || problems[0] != tt.want {
				t.Errorf("drafts %v, problems %q, want %q", drafts, problems, tt.want)
			}
		})
	}
}

// Wrong implementations: the p0 rule reading a field the template lacks, and
// one that marks every follow-up.
func TestFollowUpsNamingKindlingAreMarked(t *testing.T) {
	in := []answers.FollowUp{
		{Key: "a", Title: "Change kindling/internal/control", Body: "b", Kind: draftTask},
		{Key: "b", Title: "t", Body: "Touches kindling/README.md", Kind: draftTask},
		{Key: "c", Title: "Change the roles", Body: "Touches roles/ only", Kind: draftTask},
	}
	drafts, problems := answers.TranslateFollowUps("follow_ups", in, nil)
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	got := []bool{drafts[0].KindlingChange, drafts[1].KindlingChange, drafts[2].KindlingChange}
	if !slices.Equal(got, []bool{true, true, false}) {
		t.Errorf("kindling_change = %v", got)
	}
}

// doneResult is an implementer result that ends its turn with follow-ups.
func doneResult(t testing.TB, followUps ...issue.Draft) string {
	t.Helper()
	return templated(t, author.ImplementerResult{Status: issue.OutcomeDone, Summary: "Did it.", CommitSubject: "Change the leases", Drafts: followUps})
}

// listed gives each list of the drafts the empty form a template result's
// lists have, where a fixture's draft leaves one nil.
func listed(drafts []issue.Draft) []issue.Draft {
	out := slices.Clone(drafts)
	for i := range out {
		out[i].Areas, out[i].After = answers.NonNil(out[i].Areas), answers.NonNil(out[i].After)
		out[i].BlockedBy, out[i].Blocks = answers.NonNil(out[i].BlockedBy), answers.NonNil(out[i].Blocks)
	}
	return out
}

// followUpJSON is one follow_up of an implementer result, as the template
// declares it; the nulls are the template's.
func followUpJSON(key, kind string, extra map[string]any) map[string]any {
	f := map[string]any{
		"key": key, "title": "Do " + key + " in the scheduler", "body": formBody("Work on "+key+" for the scheduler.", key+" is done."),
		"kind": kind, "areas": []string{}, "parent": nil, "parent_draft": nil,
		"after": []string{}, "blocked_by": []int{}, "blocks": []int{}, "workflow": nil,
	}
	maps.Copy(f, extra)
	return f
}

func doneJSON(t *testing.T, followUps ...map[string]any) string {
	t.Helper()
	followUps = append([]map[string]any{}, followUps...)
	return rolestest.Implementer(map[string]any{"follow_ups": followUps})
}

// An implementer result in the template's shape reaches the derived schema's
// reader, is recorded, and is filed under its epic with its explicit links.
// Wrong implementations: positions read as zero-based or dropped, keys that
// name no parent, or extra links from membership.
func TestTemplateFollowUpsAreRecordedAndFiledUnderTheirEpic(t *testing.T) {
	result := doneJSON(t,
		followUpJSON("scheduler", draftEpic, map[string]any{"body": formBody("Rewrite the scheduler.", "every slot is accounted for.")}),
		followUpJSON("first-part", draftTask, map[string]any{"parent_draft": "scheduler"}),
		followUpJSON("second-part", draftTask, map[string]any{"parent_draft": "scheduler", "after": []string{"first-part"}}),
		followUpJSON("third-part", draftTask, map[string]any{"parent_draft": "scheduler", "title": "Show the scheduler rewrite in kindling/ runs"}),
	)
	if err := implementerTemplate(t).Validate([]byte(result), roles.Context{}); err != nil {
		t.Fatalf("the fixture is not in the template's shape: %v", err)
	}
	f, h := newImplementer(t, result)
	f.s.config().Limits.AuthorFollowUps = 5

	if err := f.runAuthor(); err != nil {
		t.Fatal(err)
	}
	wantSchema, err := author.WithConsolidated(implementerTemplate(t).Schema())
	if err != nil {
		t.Fatal(err)
	}
	if got := string(h.schemas[0]); got != string(wantSchema) {
		t.Errorf("the implementer ran on the schema %s, want Kindling's extension of the template", got)
	}

	if a := f.lastAttempt(config.RoleImplementer); a.Outcome != issue.OutcomeDone || a.Head == "" {
		t.Fatalf("ledger %q, want a done implementer attempt that pushed a head", f.outcomes())
	}
	comments := f.draftComments()
	if len(comments) != 1 || len(comments[0].Drafts) != 4 {
		t.Fatalf("drafts comments %+v, want one holding four", comments)
	}
	drafts := comments[0].Drafts
	if drafts[1].ParentDraft != 1 || drafts[2].ParentDraft != 1 || !slices.Equal(drafts[2].After, []int{2}) {
		t.Fatalf("recorded drafts %s", marshal(t, drafts))
	}

	filed := f.mustFile(drafts...)

	epic, first, second, third := filed[0].Issue.Number, filed[1].Issue.Number, filed[2].Issue.Number, filed[3].Issue.Number
	if view := f.state().view(epic); view.Type == nil || view.Type.Name != typeEpic {
		t.Errorf("the epic filed as %+v", view)
	}
	for _, n := range []int{first, second, third} {
		if p := f.parentOf(n); p != epic {
			t.Errorf("#%d has parent %d, want the new epic #%d", n, p, epic)
		}
	}
	edges := f.state().Edges
	if !slices.Equal(edges[second], []int{first}) {
		t.Errorf("#%d blocked by %v, want its after follow-up #%d", second, edges[second], first)
	}
	if len(edges) != 1 {
		t.Errorf("unexpected dependency links: %v", edges)
	}
	// Only the follow-up that names kindling/ gets a priority.
	assertFiledPriority(t, f.state().view(first), "")
	assertFiledPriority(t, f.state().view(third), "p1")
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
		got, problems := author.DecodeImplementer(implementerTemplate(t), json.RawMessage(raw), nil)
		if test.bad {
			if len(problems) != 1 || !strings.HasPrefix(problems[0], "consolidated") {
				t.Errorf("%q produced %v, want a problem naming consolidated", test.field, problems)
			}
		} else if len(problems) != 0 || !slices.Equal(got.Consolidated, test.want) {
			t.Errorf("%q produced %v with problems %v, want %v", test.field, got.Consolidated, problems, test.want)
		}
	}
}

// A key that names no earlier follow-up goes back in the turn with its path,
// and nothing is recorded or filed for the refused result. Wrong
// implementations: a refusal without the path, one that ends the attempt, and
// a later or unknown key resolved to a position anyway.
func TestTemplateFollowUpKeysThatNameNoEarlierFollowUpGoBack(t *testing.T) {
	later := doneJSON(t,
		followUpJSON("first", draftTask, map[string]any{"after": []string{"second"}}),
		followUpJSON("second", draftTask, nil),
	)
	unknown := doneJSON(t,
		followUpJSON("scheduler", draftEpic, map[string]any{"body": formBody("Rewrite the scheduler.", "every slot is accounted for.")}),
		followUpJSON("first", draftTask, map[string]any{"parent_draft": "schedular"}),
	)
	fixed := doneJSON(t, followUpJSON("first", draftTask, nil), followUpJSON("second", draftTask, map[string]any{"after": []string{"first"}}))
	for name, tt := range map[string]struct{ bad, path string }{
		"a later key in after":    {later, `follow_ups[0].after[0]: "second" names no earlier follow-up`},
		"an unknown parent_draft": {unknown, `follow_ups[1].parent_draft: "schedular" names no earlier follow-up`},
	} {
		t.Run(name, func(t *testing.T) {
			f, h := newImplementer(t, tt.bad, fixed)

			if err := f.runAuthor(); err != nil {
				t.Fatal(err)
			}

			if brief := h.readBrief(t, 2); !strings.Contains(brief, tt.path) {
				t.Errorf("the second brief does not name %q:\n%s", tt.path, brief)
			}
			if a := f.lastAttempt(config.RoleImplementer); a.Outcome != issue.OutcomeDone || a.Rounds != 2 {
				t.Errorf("attempt %+v, want done in two rounds", a)
			}
			if comments := f.draftComments(); len(comments) != 1 || len(comments[0].Drafts) != 2 || comments[0].Drafts[0].Key != "first" {
				t.Errorf("drafts comments %+v, want only the corrected result's", comments)
			}
			if f.writes("POST issues") != 0 {
				t.Errorf("filed before the merge: %q", f.state().Writes)
			}
		})
	}
}

// A template met result reaches kindling's met handling: it is verified against
// the default branch and the issue closes with the evidence. TestMetClosesWithEvidence
// runs the same path end to end; this holds the translation to the claim.
func TestTemplateMetResultBecomesAMetClaim(t *testing.T) {
	raw := mustTemplated(author.ImplementerResult{Status: issue.OutcomeMet, Met: author.MetClaim{Account: "It is met.", Refs: []string{"docs/a.md"}}})
	got, problems := author.DecodeImplementer(implementerTemplate(t), json.RawMessage(raw), nil)
	if len(problems) != 0 || got.Status != issue.OutcomeMet || got.Met.Account != "It is met." || !slices.Equal(got.Met.Refs, []string{"docs/a.md"}) {
		t.Errorf("result %+v, problems %q", got, problems)
	}
}

func refusingRounds(t *testing.T, results ...string) (author.Rounds, *int) {
	t.Helper()
	var turns int
	return author.Rounds{
		Max: 1, Role: config.RoleImplementer, CanResume: func(string) bool { return true }, RefusalRound: true,
		Decode: func(raw json.RawMessage) (author.ImplementerResult, []string) {
			return author.DecodeImplementer(implementerTemplate(t), raw, nil)
		},
		Attempt: func(_ *issue.Attempt, _ jobs.Turn) (jobs.Reply, error) {
			turns++
			return jobs.Reply{Session: "s1", Result: json.RawMessage(results[min(turns, len(results))-1])}, nil
		},
		Check: func() (bool, string, error) { return true, "", nil },
	}, &turns
}

// A refused result gets one more round than the limit, with the problems and
// not a failed check as the reason. Wrong implementations: ending the attempt on
// the first refusal, telling the agent the checks failed, and running the checks
// on a result that was refused.
func TestRefusedImplementerResultGetsARound(t *testing.T) {
	good := doneJSON(t)
	var asked []string
	r, turns := refusingRounds(t, `{"status":"done"}`, good)
	attempt := r.Attempt
	r.Attempt = func(rec *issue.Attempt, turn jobs.Turn) (jobs.Reply, error) {
		asked = append(asked, turn.Text)
		return attempt(rec, turn)
	}
	r.Check = func() (bool, string, error) {
		if *turns != 2 {
			t.Error("checked a refused result")
		}
		return true, "", nil
	}

	res, err := r.Run(attemptRow(""), "brief", "")

	if err != nil || res.Record.Outcome != issue.OutcomeDone || res.Record.Rounds != 2 || *turns != 2 {
		t.Fatalf("attempt %+v, err %v, turns %d", res.Record, err, *turns)
	}
	if res.Record.FixRounds == nil || *res.Record.FixRounds != 0 {
		t.Fatalf("result repair counted as a fix round: %+v", res.Record)
	}
	if !strings.Contains(asked[1], "summary: required property is missing") || strings.Contains(asked[1], "The checks failed") {
		t.Errorf("the second turn asked %q", asked[1])
	}
}

// A shared-template workflow-only answer must get a continuation with its
// route intact, even if the original session is unavailable. It cannot end
// the attempt or trigger checks on the unfinished work.
func TestKindlingContinuesWorkflowDiscovery(t *testing.T) {
	const discovery = `{"status":"workflow","summary":null,"commit":null,"risks":null,"decisions":null,"follow_ups":null,"need":null,"met":null,"journey":null,"workflow":{"start":"A running system","commands":"tool status","progress":"Status appears","errors":"Retry the connection","end":"Status is visible"}}`
	r, turns := refusingRounds(t, discovery, doneJSON(t))
	r.CanResume = func(string) bool { return false }
	attempt := r.Attempt
	r.Attempt = func(rec *issue.Attempt, turn jobs.Turn) (jobs.Reply, error) {
		if *turns == 1 {
			for _, expected := range []string{"complete delivery", "tool status", "Retry the connection", "Status is visible", "null for the top-level workflow"} {
				if !strings.Contains(turn.Text, expected) {
					t.Errorf("continuation brief missing %q: %s", expected, turn.Text)
				}
			}
		}
		return attempt(rec, turn)
	}
	r.Check = func() (bool, string, error) {
		if *turns != 2 {
			t.Error("checked the unfinished workflow discovery")
		}
		return true, "", nil
	}
	res, err := r.Run(attemptRow(""), "brief", "")
	if err != nil || res.Record.Outcome != issue.OutcomeDone || *turns != 2 || res.Record.FixRounds == nil || *res.Record.FixRounds != 0 {
		t.Fatalf("attempt %+v, err %v, turns %d", res.Record, err, *turns)
	}
}

func TestRefusedImplementerResultsNameResultValidation(t *testing.T) {
	t.Run("the same refusal twice", func(t *testing.T) {
		r, _ := refusingRounds(t, `{"status":"done"}`)
		res, err := r.Run(attemptRow(""), "brief", "")
		if err != nil || res.Record.Outcome != issue.OutcomeNoProgress || !strings.Contains(res.Record.Detail, "the same result validation failure twice in a row") {
			t.Errorf("attempt %+v, err %v", res.Record, err)
		}
	})
	// A repaired result that is refused again ends the attempt, whatever rounds
	// the limit leaves. Wrong implementation: the limit alone ends it, so the
	// refusal that differs from the last starts a third turn.
	t.Run("a second refusal that differs ends the attempt", func(t *testing.T) {
		r, turns := refusingRounds(t, `{"status":"done","x":1}`, `{"status":"stopped","y":1}`, doneJSON(t))
		r.Max = 3

		res, err := r.Run(attemptRow(""), "brief", "")
		if err != nil || res.Record.Outcome != issue.OutcomeChecksFailed || *turns != 2 || !res.Record.Refused ||
			!strings.HasPrefix(res.Record.Detail, "result validation refused the result after 2 rounds: ") {
			t.Errorf("attempt %+v, err %v, turns %d", res.Record, err, *turns)
		}
	})
	t.Run("a check failure at the round limit is not a refusal", func(t *testing.T) {
		r, turns := refusingRounds(t, doneJSON(t))
		r.Max = 1
		r.Check = func() (bool, string, error) { return false, "fail A", nil }

		res, err := r.Run(attemptRow(""), "brief", "")
		if err != nil || res.Record.Outcome != issue.OutcomeChecksFailed || *turns != 1 || res.Record.Refused ||
			res.Record.FixRounds == nil || *res.Record.FixRounds != 0 {
			t.Errorf("attempt %+v, err %v, turns %d", res.Record, err, *turns)
		}
	})
	t.Run("a failed check is still a check failure", func(t *testing.T) {
		r, _ := refusingRounds(t, doneJSON(t))
		r.Max = 3
		r.Check = func() (bool, string, error) { return false, "fail A", nil }

		res, err := r.Run(attemptRow(""), "brief", "")
		if err != nil || res.Record.Outcome != issue.OutcomeNoProgress || res.Record.Detail != "the same check failure twice in a row" {
			t.Errorf("attempt %+v, err %v", res.Record, err)
		}
	})
}

// A reload between two identical check failures is not progress. Wrong
// implementation: a reload that resets the report the next failure is compared
// with.
func TestReloadBetweenIdenticalCheckFailuresIsNoProgress(t *testing.T) {
	need := issue.Need{Kind: issue.NeedEnvironment, Summary: "jq is missing", What: "jq is missing", Why: "needed", Tools: []string{"jq"}}
	results := []string{doneJSON(t), mustTemplated(author.ImplementerResult{Status: "stopped", Need: need}), doneJSON(t)}
	r, turns := refusingRounds(t, results...)
	r.Max, r.Reloads = 3, 1
	r.Reload = func([]string) (string, error) { return "reloaded", nil }
	r.Check = func() (bool, string, error) { return false, "fail X", nil }

	res, err := r.Run(attemptRow(""), "brief", "")

	if err != nil || res.Record.Outcome != issue.OutcomeNoProgress || *turns != 3 {
		t.Errorf("attempt %+v, err %v, turns %d", res.Record, err, *turns)
	}
}

// A follow-up a fixer marked as touching kindling/ keeps the mark when the
// implementer returns it unchanged, though its text does not name the path.
// Wrong implementation: recomputing the flag from the text alone, which drops
// the issue's p0 priority at filing.
func TestCarriedFollowUpKeepsItsKindlingMark(t *testing.T) {
	kept := leaseDraft()
	kept.KindlingChange = true
	other := tableDraft()
	raw := doneJSON(t, followUpJSON(kept.Key, draftTask, map[string]any{"title": kept.Title, "body": kept.Body}),
		followUpJSON(other.Key, draftTask, map[string]any{"title": other.Title, "body": other.Body}))

	got, problems := author.DecodeImplementer(implementerTemplate(t), json.RawMessage(raw), []issue.Draft{kept, other})

	if len(problems) != 0 || len(got.Drafts) != 2 || !got.Drafts[0].KindlingChange || got.Drafts[1].KindlingChange {
		t.Errorf("drafts %s, problems %q", marshal(t, got.Drafts), problems)
	}
	if again, _ := author.DecodeImplementer(implementerTemplate(t), json.RawMessage(raw), nil); again.Drafts[0].KindlingChange {
		t.Error("a follow-up with no recorded mark was marked")
	}
}

// A result that translates but cannot be filed goes back with the filing
// problem and not as a failed check.
func TestRefusedDraftsAreNotReportedAsFailedChecks(t *testing.T) {
	var asked []string
	r, turns := refusingRounds(t, doneJSON(t), doneJSON(t))
	attempt := r.Attempt
	r.Attempt = func(rec *issue.Attempt, turn jobs.Turn) (jobs.Reply, error) {
		asked = append(asked, turn.Text)
		return attempt(rec, turn)
	}
	r.Max = 3
	r.Validate = func(author.ImplementerResult, json.RawMessage) (string, error) {
		if *turns == 1 {
			return "Your result's drafts cannot be filed: too many.", nil
		}
		return "", nil
	}

	res, err := r.Run(attemptRow(""), "brief", "")

	if err != nil || res.Record.Outcome != issue.OutcomeDone || len(asked) != 2 ||
		!strings.Contains(asked[1], "too many") || strings.Contains(asked[1], "The checks failed") {
		t.Errorf("attempt %+v, err %v, asked %q", res.Record, err, asked)
	}
}

// Reject forwarding nit handovers, losing ordinary handovers before a nit,
// and writing a heading when every handover is excluded.
func TestWriteHandoversSkipsNits(t *testing.T) {
	delivery := doneRow(config.RoleImplementer)
	ordinary := stoppedRow(config.RoleFixer, issue.Need{Kind: issue.NeedHandover, What: "ordinary handover"})
	nit := stoppedRow(config.RoleImplementer, issue.Need{Kind: issue.NeedHandover, What: "nit handover"})
	nit.Nit = true

	t.Run("ordinary and nit", func(t *testing.T) {
		var brief strings.Builder
		writeHandovers(&brief, issue.Ledger{Attempts: []issue.Attempt{delivery, ordinary, nit}}, config.RoleImplementer)
		if got := brief.String(); !strings.Contains(got, "ordinary handover") || strings.Contains(got, "nit handover") {
			t.Errorf("want only the ordinary handover, got %q", got)
		}
	})
	t.Run("nit only", func(t *testing.T) {
		var brief strings.Builder
		writeHandovers(&brief, issue.Ledger{Attempts: []issue.Attempt{delivery, nit}}, config.RoleImplementer)
		if got := brief.String(); strings.Contains(got, "## Handovers") {
			t.Errorf("want no handovers heading, got %q", got)
		}
	})
}

// Only the author handles an escalated conflict with the follow-ups in force
// to replace; the resolver's result has no field for them.
func TestConflictBriefShowsFollowUpsOnlyToTheAuthor(t *testing.T) {
	f := newFiling(t)
	o := observed{Snapshot: issue.Snapshot{Issue: openIssue(), PR: openPR("h1", false), FollowUps: []issue.Draft{leaseDraft()}}}
	for _, author := range []bool{true, false} {
		brief, err := f.s.conflictBrief(context.Background(), o.Snapshot, []string{"a.txt"}, author)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(brief, "Follow-ups in force"); got != author {
			t.Errorf("author %v: brief shows follow-ups in force: %v", author, got)
		}
	}
}

// A follow-up returned unchanged keeps the recorded classification in both
// directions, and one whose text changed is classified from its current text.
// Wrong implementations: ORing the stored mark with the text, which promotes a
// draft a fixer cleared and keeps a mark whose scope is gone.
func TestCarriedKindlingMarkFollowsTheRecordedBooleanOnlyWhenUnchanged(t *testing.T) {
	decode := func(t *testing.T, stored issue.Draft, title, body string) bool {
		t.Helper()
		raw := doneJSON(t, followUpJSON(stored.Key, draftTask, map[string]any{"title": title, "body": body}))
		got, problems := author.DecodeImplementer(implementerTemplate(t), json.RawMessage(raw), []issue.Draft{stored})
		if len(problems) != 0 || len(got.Drafts) != 1 {
			t.Fatalf("drafts %s, problems %q", marshal(t, got.Drafts), problems)
		}
		return got.Drafts[0].KindlingChange
	}
	t.Run("a stored false stays false though the body names the path", func(t *testing.T) {
		d := leaseDraft()
		d.Body += " Follow the pattern in kindling/internal/control."
		d.KindlingChange = false
		if decode(t, d, d.Title, d.Body) {
			t.Error("promoted a draft the fixer cleared")
		}
	})
	t.Run("a stored true stays true though the text does not name the path", func(t *testing.T) {
		d := leaseDraft()
		d.KindlingChange = true
		if !decode(t, d, d.Title, d.Body) {
			t.Error("dropped a recorded mark")
		}
	})
	t.Run("a revised body is classified from its text", func(t *testing.T) {
		d := leaseDraft()
		d.Body += " Touches kindling/README.md."
		d.KindlingChange = true
		if decode(t, d, d.Title, "A body that no longer names the path.") {
			t.Error("kept a stored mark for revised work")
		}
	})
}

// Two consecutive refusals end the attempt even when different stages refuse
// them and the example configuration's round limit remains. Wrong
// implementation: counting only decode refusals, so a repair that decodes and
// is refused by validate starts a third turn.
func TestRefusalsAcrossStagesEndTheAttempt(t *testing.T) {
	unknown := doneJSON(t, followUpJSON("t", draftTask, map[string]any{"parent_draft": "nowhere"}))
	task := followUpJSON("a", draftTask, nil)
	epicParent := doneJSON(t, task, followUpJSON("b", draftTask, map[string]any{"parent_draft": "a"}))
	r, turns := refusingRounds(t, unknown, epicParent, doneJSON(t))
	r.Max = 3
	r.Validate = func(res author.ImplementerResult, _ json.RawMessage) (string, error) {
		if len(res.Drafts) > 1 && res.Drafts[1].ParentDraft != 0 {
			return jobs.RepairBrief([]string{"follow_ups[1].parent_draft: the parent must be an epic"}, "result"), nil
		}
		return "", nil
	}

	res, err := r.Run(attemptRow(""), "brief", "")

	if err != nil || *turns != 2 || res.Record.Outcome != issue.OutcomeChecksFailed ||
		!strings.HasPrefix(res.Record.Detail, "result validation refused the result after 2 rounds: ") {
		t.Errorf("attempt %+v, err %v, turns %d", res.Record, err, *turns)
	}
}

// An invalid need shares the implementer's one repair with template validation.
// A separate retry for the need lets the resumable session start a third turn.
func TestNeedRefusalsShareTheImplementerRepair(t *testing.T) {
	need := issue.Need{Kind: issue.NeedEnvironment, Summary: "Tool is missing", Tools: []string{"go test"}}
	invalidName := templated(t, author.ImplementerResult{Status: "stopped", Need: need})
	emptyCommands := strings.Replace(invalidName, `"commands":["go test"]`, `"commands":[]`, 1)
	for _, tc := range []struct {
		name, first, second, firstProblem, secondProblem string
	}{
		{"template then need", emptyCommands, invalidName, "need.commands:", `"go test" is not a command name`},
		{"need then template", invalidName, emptyCommands, `"go test" is not a command name`, "need.commands:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, turns := refusingRounds(t, tc.first, tc.second, doneJSON(t))
			r.Max, r.Reloads = 3, 1
			r.Reload = func([]string) (string, error) {
				t.Fatal("reloaded the shell for an invalid need")
				return "", nil
			}
			attempt := r.Attempt
			r.Attempt = func(rec *issue.Attempt, turn jobs.Turn) (jobs.Reply, error) {
				if *turns == 1 && (turn.Session != "s1" || !strings.Contains(turn.Text, tc.firstProblem)) {
					t.Fatalf("repair turn = %+v", turn)
				}
				return attempt(rec, turn)
			}

			res, err := r.Run(attemptRow(""), "brief", "")

			if err != nil || *turns != 2 || res.Record.Outcome != issue.OutcomeChecksFailed ||
				!strings.HasPrefix(res.Record.Detail, "result validation refused the result after 2 rounds: ") ||
				!strings.Contains(res.Record.Detail, tc.secondProblem) {
				t.Errorf("attempt %+v, err %v, turns %d", res.Record, err, *turns)
			}
		})
	}
}

// The finder may report facts only. Accepting severity would let it decide its own finding.
func TestDecodeReviewerRefusesSeverity(t *testing.T) {
	raw := reviewResultJSON(issue.OutcomeChanges, blockingAt("a.go", 1, issue.GroundRegression, 0))
	raw = strings.Replace(raw, `"question":`, `"severity":"blocking","question":`, 1)
	_, problems := decodeReviewer(reviewerTemplate, []byte(raw), reviewContext(nil))
	if !slices.ContainsFunc(problems, func(problem string) bool {
		return strings.Contains(problem, "findings[0].severity") && strings.Contains(problem, "unknown property")
	}) {
		t.Fatalf("severity refusal = %v", problems)
	}
}
