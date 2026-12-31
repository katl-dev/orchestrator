package architecture

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Deliberate duplication: DuplicateInstance in control/decide/decidetest
// builds the same instance. Join them if a package of test fixtures appears.
func duplicateInstance() ledger.Instance {
	return ledger.Instance{
		What:       "resolve the repository name",
		Added:      ledger.Location{Path: "b.go", Line: 3},
		Existing:   []ledger.Location{{Path: "a.go", Line: 3}},
		Relation:   "duplicate",
		Risk:       "present",
		Divergence: "A renamed repository would be displayed under its old name by one caller.",
		Cost:       "Call the existing function.",
		Decision:   ledger.DecisionConsolidate,
		Reason:     "Both callers need the current name.",
	}
}

// A decision requires an existing line from the report and compatible risk.
// Earlier judgments only allow a later review to repeat a consolidation.
func TestValidateInstances(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*instanceCheck, *ledger.Instance)
		want string
	}{
		{"valid", func(*instanceCheck, *ledger.Instance) {}, ""},
		{"outside site", func(_ *instanceCheck, in *ledger.Instance) { in.Existing[0].Line = 4 }, "instances[0].existing[0]"},
		{"no risk", func(_ *instanceCheck, in *ledger.Instance) { in.Risk = "none" }, "requires latent or present risk"},
		{"no revisit", func(_ *instanceCheck, in *ledger.Instance) { in.Decision = ledger.DecisionLeave }, "leave needs a revisit"},
		{
			"reopening settled code",
			func(v *instanceCheck, in *ledger.Instance) {
				v.since = map[string]map[int]bool{"b.go": {4: true}}
				prior := *in
				prior.Decision = ledger.DecisionLeave
				v.earlier = []ledger.Instance{prior}
			},
			"since the earlier judgment",
		},
		{
			"repeated consolidation",
			func(v *instanceCheck, in *ledger.Instance) {
				v.since = map[string]map[int]bool{}
				v.earlier = []ledger.Instance{*in}
				v.sites = nil
			},
			"",
		},
		{
			"unreported location in repeated consolidation",
			func(v *instanceCheck, in *ledger.Instance) {
				v.earlier = []ledger.Instance{{Decision: ledger.DecisionConsolidate, Added: in.Added, Existing: []ledger.Location{{Path: "a.go", Line: 4}}}}
				v.sites = nil
			},
			"instances[0].existing[0]",
		},
		{
			"reopening a decision on the same head",
			func(v *instanceCheck, in *ledger.Instance) {
				prior := *in
				prior.Decision = ledger.DecisionLeave
				v.judgedOnHead = []ledger.Instance{prior}
			},
			"already has an architectural decision",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v := instanceCheck{
				lines: map[string]int{"a.go": 5, "b.go": 5},
				added: map[string]map[int]bool{"b.go": {3: true}},
				sites: []issue.Range{{Path: "a.go", Line: 3, Lines: 1}},
			}
			in := duplicateInstance()
			tt.edit(&v, &in)
			got := validateInstances(v, result{Status: "judged", Instances: []ledger.Instance{in}})
			if tt.want == "" && len(got) != 0 || tt.want != "" && !strings.Contains(strings.Join(got, "\n"), tt.want) {
				t.Fatalf("refusals = %v, want %q", got, tt.want)
			}
		})
	}
	if got := validateInstances(instanceCheck{}, result{Status: ledger.OutcomeMore, More: "Search for the default name"}); len(got) == 0 {
		t.Fatal("accepted more after a wider search")
	}
}
