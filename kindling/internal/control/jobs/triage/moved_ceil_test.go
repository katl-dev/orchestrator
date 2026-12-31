package triage

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Rejects a restricted triage told of the ordinary choices, or not how to move
// an outcome.
func TestCeilingRestrictedBrief(t *testing.T) {
	c := &jobstest.Context{Answer: func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) {
		raw, err := json.Marshal(ledger.Triage{Action: ledger.TriageMaintainer})
		return jobs.Reply{Result: raw}, err
	}}
	cfg := &config.Config{Roles: map[string]config.RoleSpec{config.RoleTriager: {Profiles: []string{"two/c/low"}}}}
	j := New(func() *config.Config { return cfg }, func() string { return "main" }, fakeText{}, fakeText{})
	o := issue.Snapshot{Issue: github.Issue{Number: 7, State: "open"}, Author: config.RoleImplementer}

	if _, err := j.With(Order{Restricted: true, AllowFiling: true}).Run(t.Context(), c, o); err != nil {
		t.Fatal(err)
	}

	if len(c.Turns) == 0 {
		t.Fatal("the triager was not asked")
	}
	text := c.Turns[0].Text
	for _, want := range []string{"One ceiling decision", "close_issue or maintainer", "moved_outcome"} {
		if !strings.Contains(text, want) {
			t.Errorf("brief omits %q:\n%s", want, text)
		}
	}
	for _, unwanted := range []string{"Choose from retry", "choose redo"} {
		if strings.Contains(text, unwanted) {
			t.Errorf("brief offers %q:\n%s", unwanted, text)
		}
	}
}

// Rejects comparing a moved outcome with the part before both take their
// published form, which escapes it.
func TestCeilingSplitAcceptsEscapedOutcome(t *testing.T) {
	const moved = "The parser recognizes `<!--` and `@lease`."
	body := func(scope, done string) string {
		return scope + "\n\n**Done when:** " + done + "\n\n**Design:** docs/design/issues.md\n"
	}
	raw, err := json.Marshal(ledger.Triage{
		Action:          ledger.TriageSplit,
		Reason:          "Two outcomes",
		Guidance:        "The scope changed.",
		Defect:          issue.DefectNone,
		MovedOutcome:    "The parser recognizes\n  `<!--` and `@lease`.",
		Title:           "Extract the parser",
		Body:            body("Read lease files.", moved),
		ReplacementBody: body("The queue.", "the queue expires leases."),
	})
	if err != nil {
		t.Fatal(err)
	}
	c := &jobstest.Context{Answer: func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) { return jobs.Reply{Result: raw}, nil }}
	cfg := &config.Config{Roles: map[string]config.RoleSpec{config.RoleTriager: {Profiles: []string{"two/c/low"}}}}
	j := New(func() *config.Config { return cfg }, func() string { return "main" }, fakeText{}, fakeText{})
	o := issue.Snapshot{
		Issue:  github.Issue{Number: 7, State: "open", Body: body("Read and expire.", moved+" the queue expires leases.")},
		Author: config.RoleImplementer,
	}

	update, err := j.With(Order{Restricted: true, AllowFiling: true}).Run(t.Context(), c, o)
	if err != nil {
		t.Fatal(err)
	}
	var doc issue.Document
	if err := update.Apply(7, &doc); err != nil {
		t.Fatal(err)
	}

	if got := doc.Ledger.Last(); got.Outcome != ledger.OutcomeDone || got.TriageTarget == nil || got.TriageTarget.ReplacementScope == "" {
		t.Errorf("attempt = %+v, want the split with its replacement scope", got)
	}
}
