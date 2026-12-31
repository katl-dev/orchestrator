package diagnose

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Rejects a ceiling diagnosis launched with the ordinary schema, and one that
// cites an attempt the issue never had.
func TestCeilingDiagnosisResults(t *testing.T) {
	cfg := &config.Config{Roles: map[string]config.RoleSpec{config.RoleDiagnoser: {Profiles: []string{"two/c/low"}}}}
	j := &Job{
		cfg:    func() *config.Config { return cfg },
		base:   func() string { return "origin/main" },
		family: func(string) string { return "c" },
		dirs:   fakeDirs(t.TempDir()),
		facts:  fakeFacts{},
		builds: fakeFacts{},
	}
	for _, tc := range []struct {
		name, result string
		scope        bool
	}{
		{"scope", `{"action":"scope","reason":"The work has two independent outcomes","affected_attempts":[]}`, true},
		{"unrelated attempt", `{"action":"existing","reason":"Fix a bug","blocked_by":[41],"affected_attempts":["2001-01-01T00:00:00Z","2000-01-01T00:00:00Z"]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The second reply answers a repair turn.
			c := &jobstest.Context{Answer: jobstest.Replies(tc.result, tc.result)}
			stop := ledger.Statement{Cause: ledger.CauseCeiling}
			// The interrupted step is the one attempt the issue has.
			at := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
			o := issue.Snapshot{
				Issue:  github.Issue{Number: 7, State: "open"},
				Ledger: ledger.Ledger{Attempts: []ledger.Attempt{{Role: config.RoleImplementer, Started: at}}},
			}

			update, err := j.With(Order{Stop: stop, AtCeiling: true, Diagnosis: &ledger.CeilingDiagnosis{Role: config.RoleImplementer, Stop: at}}).Run(t.Context(), c, o)
			if err != nil {
				t.Fatal(err)
			}
			var d issue.Document
			if err := update.Apply(7, &d); err != nil {
				t.Fatal(err)
			}

			if (d.Ledger.ScopeDiagnosis() != nil) != tc.scope {
				t.Fatalf("ledger %+v, want a scope diagnosis %t", d.Ledger.Attempts, tc.scope)
			}
			if got := d.Ledger.Last(); (got.Outcome == ledger.OutcomeDone) != tc.scope {
				t.Fatalf("attempt %+v, want it to stand %t", got, tc.scope)
			}
			var schema struct {
				Required   []string
				Properties map[string]struct {
					Type  string
					Items struct{ Type string }
					Enum  []string
				}
			}
			if err := json.Unmarshal(c.Turns[0].Schema, &schema); err != nil {
				t.Fatal(err)
			}
			affected, ok := schema.Properties["affected_attempts"]
			if !ok || affected.Type != "array" || affected.Items.Type != "string" {
				t.Errorf("affected_attempts property = %+v (present: %t), want an array of strings", affected, ok)
			}
			if len(schema.Required) != len(schema.Properties) || !slices.Contains(schema.Required, "affected_attempts") {
				t.Errorf("required = %q for %d properties, want one entry per property including affected_attempts", schema.Required, len(schema.Properties))
			}
			want := []string{"scope", "existing", "task", "design", "maintainer"}
			if got := schema.Properties["action"].Enum; !slices.Equal(got, want) {
				t.Errorf("action enum = %q, want %q", got, want)
			}
		})
	}
}
