package control

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author/authortest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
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
	s, err := authortest.Render(r)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// mustTemplated is templated for package-level fixtures.
func mustTemplated(r author.ImplementerResult) string {
	s, err := authortest.Render(r)
	if err != nil {
		panic(err)
	}
	return s
}

// doneResult is an implementer result that ends its turn with follow-ups.
func doneResult(t testing.TB, followUps ...issue.Draft) string {
	t.Helper()
	return templated(t, author.ImplementerResult{Status: ledger.OutcomeDone, Summary: "Did it.", CommitSubject: "Change the leases", Drafts: followUps})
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
		"key":          key,
		"title":        "Do " + key + " in the scheduler",
		"body":         filingtest.FormBody("Work on "+key+" for the scheduler.", key+" is done."),
		"kind":         kind,
		"areas":        []string{},
		"parent":       nil,
		"parent_draft": nil,
		"after":        []string{},
		"blocked_by":   []int{},
		"blocks":       []int{},
		"workflow":     nil,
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
		followUpJSON("scheduler", issue.DraftEpic, map[string]any{"body": filingtest.FormBody("Rewrite the scheduler.", "every slot is accounted for.")}),
		followUpJSON("first-part", issue.DraftTask, map[string]any{"parent_draft": "scheduler"}),
		followUpJSON("second-part", issue.DraftTask, map[string]any{"parent_draft": "scheduler", "after": []string{"first-part"}}),
		followUpJSON("third-part", issue.DraftTask, map[string]any{"parent_draft": "scheduler", "title": "Show the scheduler rewrite in kindling/ runs"}),
	)
	if err := implementerTemplate(t).Validate([]byte(result), roles.Context{}); err != nil {
		t.Fatalf("the fixture is not in the template's shape: %v", err)
	}
	f, h := newImplementer(t, result)
	f.s.config().Limits.AuthorFollowUps = 5

	if err := f.runAuthor(); err != nil {
		t.Fatal(err)
	}
	wantSchema, err := author.ImplementerSchema(implementerTemplate(t).Schema())
	if err != nil {
		t.Fatal(err)
	}
	if got := string(h.schemas[0]); got != string(wantSchema) {
		t.Errorf("the implementer ran on the schema %s, want Kindling's extension of the template", got)
	}

	if a := f.lastAttempt(config.RoleImplementer); a.Outcome != ledger.OutcomeDone || a.Head == "" {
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
	if view := f.state().View(epic); view.Type == nil || view.Type.Name != issue.TypeEpic {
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
	githubtest.AssertPriority(t, f.state().View(first), "")
	githubtest.AssertPriority(t, f.state().View(third), "p1")
}

// A key that names no earlier follow-up goes back in the turn with its path,
// and nothing is recorded or filed for the refused result. Wrong
// implementations: a refusal without the path, one that ends the attempt, and
// a later or unknown key resolved to a position anyway.
func TestTemplateFollowUpKeysThatNameNoEarlierFollowUpGoBack(t *testing.T) {
	later := doneJSON(t,
		followUpJSON("first", issue.DraftTask, map[string]any{"after": []string{"second"}}),
		followUpJSON("second", issue.DraftTask, nil),
	)
	unknown := doneJSON(t,
		followUpJSON("scheduler", issue.DraftEpic, map[string]any{"body": filingtest.FormBody("Rewrite the scheduler.", "every slot is accounted for.")}),
		followUpJSON("first", issue.DraftTask, map[string]any{"parent_draft": "schedular"}),
	)
	fixed := doneJSON(t, followUpJSON("first", issue.DraftTask, nil), followUpJSON("second", issue.DraftTask, map[string]any{"after": []string{"first"}}))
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
			if a := f.lastAttempt(config.RoleImplementer); a.Outcome != ledger.OutcomeDone || a.Rounds != 2 {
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
