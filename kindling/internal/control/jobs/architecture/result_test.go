package architecture

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/review/pathclass"
	"github.com/katl-dev/orchestrator/roles"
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
		Repair: &roles.OwnershipRepair{
			Question:      "Which repository name is current?",
			OwnerPath:     "a.go",
			Definition:    "func repoName(",
			Retire:        []roles.RepairRetirement{{Path: "b.go", Literal: "func projectName("}},
			Callers:       []roles.RepairCaller{{Path: "b.go", Name: "display"}},
			Preserve:      "Display the current name after a rename.",
			Compatibility: "none",
		},
	}
}

// A decision requires an existing line from the report and checked evidence.
// Earlier judgments only allow a later review to repeat a consolidation.
func TestValidateInstances(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*instanceCheck, *ledger.Instance)
		want string
	}{
		{"valid", func(*instanceCheck, *ledger.Instance) {}, ""},
		{"outside site", func(_ *instanceCheck, in *ledger.Instance) { in.Existing[0].Line = 4 }, "instances[0].existing[0]"},
		{"competing answers can need repair without divergence", func(_ *instanceCheck, in *ledger.Instance) { in.Risk = "none" }, ""},
		{"missing retirement", func(_ *instanceCheck, in *ledger.Instance) { in.Repair.Retire[0].Literal = "func oldName(" }, "does not hold"},
		{"missing caller", func(_ *instanceCheck, in *ledger.Instance) { in.Repair.Callers[0].Path = "missing.go" }, "does not exist at the judged head"},
		{"small issue", func(_ *instanceCheck, in *ledger.Instance) { in.Decision = ledger.DecisionIssue }, "production path count requires consolidate"},
		{
			"large consolidation",
			func(_ *instanceCheck, in *ledger.Instance) {
				in.Repair.Callers = append(in.Repair.Callers, roles.RepairCaller{Path: "c.go", Name: "retry"}, roles.RepairCaller{Path: "d.go", Name: "recover"})
			},
			"production path count requires issue",
		},
		{
			"four production paths",
			func(_ *instanceCheck, in *ledger.Instance) {
				in.Repair.Callers = append(in.Repair.Callers, roles.RepairCaller{Path: "c.go", Name: "retry"}, roles.RepairCaller{Path: "d.go", Name: "recover"})
				in.Decision = ledger.DecisionIssue
			},
			"",
		},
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
				lines:    map[string]int{"a.go": 5, "b.go": 5},
				added:    map[string]map[int]bool{"b.go": {3: true}},
				sites:    []issue.Range{{Path: "a.go", Line: 3, Lines: 1}},
				classify: func(string) pathclass.Class { return pathclass.Code },
				contents: map[string][]string{"b.go": {"func projectName() string {"}, "c.go": {"func retry() {"}, "d.go": {"func recover() {"}},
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

// Reject leaving a duplicate on the strength of a marker or a citation
// that does not name a test line in the judged tree.
func TestAgreementCitations(t *testing.T) {
	v := instanceCheck{
		lines:    map[string]int{"a.go": 1, "contract_test.go": 2},
		contents: map[string][]string{"a.go": {"func bind() {"}, "contract_test.go": {"func TestBindAgreement(t *testing.T) {", ""}},
		classify: func(path string) pathclass.Class {
			if strings.HasSuffix(path, "_test.go") {
				return pathclass.Tests
			}
			return pathclass.Code
		},
	}
	for _, tt := range []struct {
		name, relation, risk string
		at                   *ledger.Location
		want                 string
	}{
		{"real shared test", "duplicate", "latent", &ledger.Location{Path: "contract_test.go", Line: 1}, ""},
		{"missing citation", "duplicate", "latent", nil, "must cite the shared contract test"},
		{"production line", "duplicate", "latent", &ledger.Location{Path: "a.go", Line: 1}, "configured test path"},
		{"missing test file", "duplicate", "latent", &ledger.Location{Path: "missing_test.go", Line: 1}, "configured test path"},
		{"past the end", "duplicate", "latent", &ledger.Location{Path: "contract_test.go", Line: 3}, "configured test path"},
		{"blank line", "duplicate", "latent", &ledger.Location{Path: "contract_test.go", Line: 2}, "configured test path"},
		{"same contract disagrees", "duplicate", "present", &ledger.Location{Path: "contract_test.go", Line: 1}, "present disagreement"},
		{"independent behaviour", "similar", "present", nil, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := ledger.Instance{Relation: tt.relation, Risk: tt.risk, Decision: ledger.DecisionLeave, Agreement: tt.at}
			got := strings.Join(v.ownershipProblems("instances[0]", in), "\n")
			if tt.want == "" && got != "" || tt.want != "" && !strings.Contains(got, tt.want) {
				t.Fatalf("refusal = %q, want %q", got, tt.want)
			}
		})
	}
}
