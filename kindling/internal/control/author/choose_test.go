package author_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author/authortest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/plan"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

func TestChooseImplementer(t *testing.T) {
	profiles := []string{"claude/sonnet/medium", "claude/opus/medium"}
	always := func(string) bool { return true }
	withSession := func(a ledger.Attempt, s string) ledger.Attempt { a.Session = s; return a }
	review := reviewRow(config.RoleReviewer, ledger.OutcomeChanges, "")

	tests := []struct {
		name        string
		ledger      []ledger.Attempt
		wantProfile string
		wantResume  string
	}{
		{"first attempt", nil, profiles[0], ""},
		{"one failure escalates", []ledger.Attempt{impl(ledger.OutcomeChecksFailed, "", 1)}, profiles[1], ""},
		{"escalation stops at the last profile", []ledger.Attempt{failedImpl("", 1), failedImpl("", 1), failedImpl("", 1)}, profiles[1], ""},
		{
			"a fix after success resumes the session past the review",
			[]ledger.Attempt{impl(ledger.OutcomeChecksFailed, "", 1), withSession(implemented("h1", 1), "s1"), review},
			profiles[0],
			"s1",
		},
		{
			"a stop after success leaves the profile and prevents resume",
			[]ledger.Attempt{withSession(implemented("h1", 1), "s1"), stoppedImpl("", 1)},
			profiles[0],
			"",
		},
		{
			"a stop after abandonment leaves the escalation in force",
			[]ledger.Attempt{impl(ledger.OutcomeAbandoned, "", 0), stoppedImpl("", 1)},
			profiles[1],
			"",
		},
		{
			// A failed session is not worth continuing.
			"a failed session is not resumed",
			[]ledger.Attempt{withSession(implemented("h1", 1), "s1"), withSession(impl(ledger.OutcomeNoProgress, "", 1), "s2")},
			profiles[1],
			"",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, r := author.Choose(ledger.Ledger{Attempts: tt.ledger}, config.RoleImplementer, profiles, always)
			if p != tt.wantProfile || r != tt.wantResume {
				t.Errorf("got (%s, %q), want (%s, %q)", p, r, tt.wantProfile, tt.wantResume)
			}
		})
	}

	_, r := author.Choose(ledger.Ledger{Attempts: []ledger.Attempt{withSession(implemented("h1", 1), "s1")}}, config.RoleImplementer, profiles, func(string) bool { return false })
	if r != "" {
		t.Errorf("resumed %q on a harness without resume", r)
	}
}

// The first timeout grants only one fresh session on a profile. A handover
// asking to retry immediately advances, and timeouts with handovers are not
// harness failures.
func TestChooseAuthorAfterHandover(t *testing.T) {
	profiles := []string{"one/a/low", "two/c/low"}
	timeout := ledger.Attempt{
		Role:    config.RoleImplementer,
		Profile: profiles[0],
		Outcome: ledger.OutcomeTimeout,
		Session: "old",
		Need:    &ledger.Need{Kind: ledger.NeedHandover, Suggest: "retry"},
	}
	retry := stoppedRow(timeout.Role, *timeout.Need)
	retry.Profile = timeout.Profile
	retry.Session = timeout.Session
	failed := timeout
	failed.Outcome = ledger.OutcomeChecksFailed
	for _, tc := range []struct {
		name     string
		attempts []ledger.Attempt
		want     string
	}{
		{"one timeout", []ledger.Attempt{timeout}, profiles[0]},
		{"two timeouts", []ledger.Attempt{timeout, timeout}, profiles[1]},
		{"handover", []ledger.Attempt{retry}, profiles[1]},
		{"checks failed", []ledger.Attempt{failed}, profiles[1]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := ledger.Ledger{Attempts: tc.attempts}
			profile, resume := author.Choose(l, config.RoleImplementer, profiles, func(string) bool { return true })
			if profile != tc.want || resume != "" {
				t.Errorf("profile = %s, resume = %q, want %s fresh", profile, resume, tc.want)
			}
			if n, _ := l.TrailingHarnessFailures(); n != 0 {
				t.Error("a handover was counted as a harness failure")
			}
		})
	}
}

// A design issue's author is its designer: its done attempt wrote the head,
// whichever name the ledger recorded it under, and it resumes that session.
func TestDesignerIsTheAuthor(t *testing.T) {
	profiles := []string{"claude/fable/medium"}
	for _, role := range []string{config.RoleDesigner, config.RoleImplementer} {
		a := impl(ledger.OutcomeDone, "h1", 0)
		a.Role, a.Profile = role, profiles[0]
		a.Session = "s1"
		l := ledger.Ledger{Attempts: []ledger.Attempt{a}}
		if got := l.Author("h1", config.RoleDesigner); got == nil {
			t.Errorf("%s entry is not the designer's authorship", role)
		}
		if _, resume := author.Choose(l, config.RoleDesigner, profiles, func(string) bool { return true }); resume != "s1" {
			t.Errorf("%s entry: resume %q, want s1", role, resume)
		}
	}
	// A design issue's reviewer-side question: an implementer's work on an
	// ordinary issue is never attributed to a designer.
	l := ledger.Ledger{Attempts: []ledger.Attempt{{Role: config.RoleDesigner, Outcome: ledger.OutcomeDone, Head: "h1"}}}
	if l.Author("h1", config.RoleImplementer) != nil {
		t.Error("a designer entry was taken as the implementer's authorship")
	}
}

// The designer and mechanical writers cannot claim the issue is already met.
func TestMetResultSchemas(t *testing.T) {
	for _, tc := range []struct {
		name   string
		schema json.RawMessage
		refs   string
		want   bool
	}{
		{name: "planner", schema: plan.Schema, refs: "refs", want: true},
		{name: "implementer", schema: authortest.Template().Schema(), refs: "references", want: true},
		{name: "designer", schema: author.DraftingSchema},
		{name: "fixer", schema: author.FixerSchema},
		{name: "resolver", schema: author.ResolverSchema},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var schema struct {
				Required   []string
				Properties struct {
					Status struct{ Enum []string }
					Met    *struct {
						Required []string
						// The template's met is null unless its status is met.
						AnyOf []struct{ Required []string }
					}
				}
			}
			if err := json.Unmarshal(tc.schema, &schema); err != nil {
				t.Fatal(err)
			}
			if slices.Contains(schema.Properties.Status.Enum, "met") != tc.want ||
				slices.Contains(schema.Required, "met") != tc.want ||
				(schema.Properties.Met != nil) != tc.want {
				t.Errorf("schema has the wrong met fields: %s", tc.schema)
			}
			if m := schema.Properties.Met; m != nil {
				required := m.Required
				if len(m.AnyOf) > 0 {
					required = m.AnyOf[0].Required
				}
				if !slices.Equal(required, []string{"account", tc.refs}) {
					t.Errorf("met requires %v, want account and %s", required, tc.refs)
				}
			}
		})
	}
}
