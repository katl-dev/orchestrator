package target

import (
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseSchemaExample(t *testing.T) {
	data, err := os.ReadFile("testdata/example.toml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if want := [][]string{{"gofumpt", "-w", "."}}; !reflect.DeepEqual(cfg.Commands.Fix, want) {
		t.Errorf("fix = %q, want %q", cfg.Commands.Fix, want)
	}
	if cfg.Commands.Timeout.Duration != 30*time.Minute {
		t.Errorf("timeout = %s, want 30m", cfg.Commands.Timeout.Duration)
	}
	if cfg.Scope.Milestone != "next-release" {
		t.Errorf("scope.milestone = %q, want next-release", cfg.Scope.Milestone)
	}
	if cfg.Journeys.PassedLabel != "journey: passed" {
		t.Errorf("passed_label = %q, want the example's label", cfg.Journeys.PassedLabel)
	}
	intake := cfg.Intake
	if !slices.Equal(intake.Kinds, []string{"kind/bug", "kind/task", "kind/design", "kind/spike"}) ||
		!slices.Equal(intake.BugKinds, []string{"kind/bug"}) || intake.RequiredSection != "Acceptance criteria" ||
		intake.AreaPrefix != "area/" || intake.PriorityPrefix != "priority/" ||
		intake.MatchFloor != 0.20 || intake.StrongFloor != 0.40 {
		t.Errorf("intake = %+v, want the example's values", intake)
	}
}

func TestParseRejectsInvalidConfig(t *testing.T) {
	const validCheck = "check = [\"scripts/check\"]\n"
	const validTimeout = "timeout = \"30m\"\n"
	for _, tt := range []struct {
		name, input, key string
	}{
		{"unknown top-level key", "unexpected = true\n[commands]\n" + validCheck + validTimeout, "unexpected"},
		{"unknown nested key", "[commands]\n" + validCheck + validTimeout + "chek = []\n", "commands.chek"},
		{"unknown queue key", "[commands]\n" + validCheck + validTimeout + "[queue]\nunknown = true\n", "queue.unknown"},
		{"empty check", "[commands]\n" + validTimeout + "check = []\n", "commands.check"},
		{"string check", "[commands]\n" + validTimeout + "check = \"x\"\n", "commands.check"},
		{"non-string argument", "[commands]\n" + validTimeout + "check = [\"x\", 1]\n", "commands.check"},
		{"empty program", "[commands]\n" + validTimeout + "check = [\"\", \"arg\"]\n", "commands.check"},
		{"missing check", "[commands]\n" + validTimeout, "commands.check"},
		{"empty optional command", "[commands]\n" + validCheck + validTimeout + "prepare = []\n", "commands.prepare"},
		{"empty second fix", "[commands]\n" + validCheck + validTimeout + "fix = [[\"a\"], []]\n", "commands.fix[1]"},
		{"bad path class glob", "[commands]\n" + validCheck + validTimeout + "[paths]\ndocumentation = [\"nodes/[\"]\n", "paths.documentation"},
		{"bad risk glob", "[commands]\n" + validCheck + validTimeout + "[risk]\npaths = [\"look*prefix[\"]\n", "risk.paths"},
		{"bad gate glob", "[commands]\n" + validCheck + validTimeout + "[gates.unit]\ncommand = [\"unit\"]\n" + validTimeout + "paths = [\"nodes/[\"]\n", "gates.unit.paths"},
		{"missing gate timeout", "[commands]\n" + validCheck + validTimeout + "[gates.unit]\ncommand = [\"unit\"]\n", "gates.unit.timeout"},
		{"empty journey command", "[commands]\n" + validCheck + validTimeout + "[journeys]\nup = []\n", "journeys.up"},
		{"empty passed label", "[commands]\n" + validCheck + validTimeout + "[journeys]\npassed_label = \"\"\n", "journeys.passed_label"},
		{"empty passed label, mixed-case key", "[commands]\n" + validCheck + validTimeout + "[journeys]\nPASSED_LABEL = \"\"\n", "journeys.passed_label"},
		{"empty passed label, mixed-case table", "[commands]\n" + validCheck + validTimeout + "[Journeys]\nPassed_Label = \"\"\n", "journeys.passed_label"},
		{"invalid timeout", "[commands]\n" + validCheck + "timeout = \"30 minutes\"\n", "commands.timeout"},
		{"integer timeout", "[commands]\n" + validCheck + "timeout = 30\n", "commands.timeout"},
		{"nonpositive timeout", "[commands]\n" + validCheck + "timeout = \"0s\"\n", "commands.timeout"},
		{"empty scope milestone", "[commands]\n" + validCheck + validTimeout + "[scope]\nmilestone = \"\"\n", "scope.milestone"},
		{"empty scope milestone in another case", "[commands]\n" + validCheck + validTimeout + "[scope]\nMilestone = \"\"\n", "scope.milestone"},
		{"empty scope milestone in a table of another case", "[commands]\n" + validCheck + validTimeout + "[Scope]\nmilestone = \"\"\n", "scope.milestone"},
		{"empty and set scope milestone in two cases", "[commands]\n" + validCheck + validTimeout + "[scope]\nmilestone = \"\"\nMilestone = \"next-release\"\n", "scope.milestone"},
		{"set scope milestone in two cases", "[commands]\n" + validCheck + validTimeout + "[scope]\nmilestone = \"a\"\nMilestone = \"b\"\n", "scope.milestone"},
		{"non-string scope milestone", "[commands]\n" + validCheck + validTimeout + "[scope]\nmilestone = 7\n", "scope"},
		{"missing timeout", "[commands]\n" + validCheck, "commands.timeout"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Parse([]byte(tt.input)); err == nil || !strings.Contains(err.Error(), tt.key) {
				t.Fatalf("Parse error = %v, want an error for %s", err, tt.key)
			}
		})
	}
}

func TestParseWithoutScopeNamesNoMilestone(t *testing.T) {
	cfg, err := Parse([]byte("[commands]\ncheck = [\"scripts/check\"]\ntimeout = \"30m\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Scope.Milestone != "" {
		t.Errorf("scope.milestone = %q, want none", cfg.Scope.Milestone)
	}
}

func TestParseJourneysPassedLabelIsOptional(t *testing.T) {
	const base = "[commands]\ncheck = [\"scripts/check\"]\ntimeout = \"30m\"\n[journeys]\n"
	cfg, err := Parse([]byte(base))
	if err != nil || cfg.Journeys.PassedLabel != "" {
		t.Fatalf("absent label: cfg = %q, err = %v", cfg.Journeys.PassedLabel, err)
	}
	cfg, err = Parse([]byte(base + "passed_label = \"journey: passed\"\n"))
	if err != nil || cfg.Journeys.PassedLabel != "journey: passed" {
		t.Fatalf("set label: cfg = %q, err = %v", cfg.Journeys.PassedLabel, err)
	}
}

const katlGates = `[commands]
check = ["scripts/check"]
timeout = "30m"

[gates.vm-targeted]
command = ["scripts/orchestrator/gate", "vm-targeted"]
paths = ["boot/**", "install/**", "update/**", "internal/vmtest/**"]
requires = ["kvm", "mkosi"]
timeout = "90m"

[gates.ci]
checks = [
  { base = "release/*", name = "CI (release)" },
  { base = "*", name = "CI" },
]
label = { name = "vmtest", paths = ["nodes/**", "image/**", "internal/vmtest/**"] }
timeout = "6h"

[gates.release-only]
checks = [{ base = "release/*", name = "CI (release)" }]
app = "other-app"
timeout = "1h"
`

func TestGateCheckResolvesFirstMatchingBase(t *testing.T) {
	cfg, err := Parse([]byte(katlGates))
	if err != nil {
		t.Fatal(err)
	}
	ci := cfg.Gates["ci"]
	for base, want := range map[string]string{"release/1.2": "CI (release)", "main": "CI"} {
		if got, ok := ci.Check(base); !ok || got != want {
			t.Errorf("ci.Check(%q) = %q, %v, want %q", base, got, ok, want)
		}
	}
	if got, ok := cfg.Gates["release-only"].Check("main"); ok {
		t.Errorf("release-only.Check(main) = %q, want no check", got)
	}
	if got, ok := cfg.Gates["vm-targeted"].Check("main"); ok {
		t.Errorf("runner gate resolved check %q, want none", got)
	}
	if ci.App != "github-actions" {
		t.Errorf("default app = %q, want github-actions", ci.App)
	}
	if got := cfg.Gates["release-only"].App; got != "other-app" {
		t.Errorf("app = %q, want other-app", got)
	}
	if ci.Label == nil || ci.Label.Name != "vmtest" || len(ci.Label.Paths) != 3 {
		t.Errorf("label = %+v, want vmtest with three paths", ci.Label)
	}
}

func TestParseRejectsInvalidGateForms(t *testing.T) {
	const head = "[commands]\ncheck = [\"scripts/check\"]\ntimeout = \"30m\"\n[gates.g]\ntimeout = \"1h\"\n"
	const checks = "checks = [{ base = \"*\", name = \"CI\" }]\n"
	const command = "command = [\"gate\"]\n"
	for _, tt := range []struct {
		name, gate, key string
	}{
		{"both forms", command + checks, "gates.g"},
		{"neither form", "", "gates.g"},
		{"requires on CI gate", checks + "requires = [\"kvm\"]\n", "gates.g.requires"},
		{"command on CI gate with empty list", "command = []\n" + checks, "gates.g"},
		{"label on runner gate", command + "label = { name = \"x\", paths = [] }\n", "gates.g.label"},
		{"checks on runner gate", command + "checks = []\n", "gates.g"},
		{"app on runner gate", command + "app = \"github-actions\"\n", "gates.g.app"},
		{"empty checks", "checks = []\n", "gates.g.checks"},
		{"empty check name", "checks = [{ base = \"*\", name = \"\" }]\n", "gates.g.checks[0].name"},
		{"missing check name", "checks = [{ base = \"*\" }]\n", "gates.g.checks[0].name"},
		{"empty check base", "checks = [{ base = \"\", name = \"CI\" }]\n", "gates.g.checks[0].base"},
		{"bad base glob", "checks = [{ base = \"release/[\", name = \"CI\" }]\n", "gates.g.checks[0].base"},
		{"unknown check key", "checks = [{ base = \"*\", name = \"CI\", extra = 1 }]\n", "extra"},
		{"label without name", checks + "label = { paths = [\"nodes/**\"] }\n", "gates.g.label.name"},
		{"bad label glob", checks + "label = { name = \"vmtest\", paths = [\"nodes/[\"] }\n", "gates.g.label.paths"},
		{"bad CI paths glob", checks + "paths = [\"nodes/[\"]\n", "gates.g.paths"},
		{"label without paths", checks + "label = { name = \"vmtest\" }\n", "gates.g.label.paths"},
		{"capitalised checks beside command", command + "Checks = []\n", "gates.g"},
		{"capitalised checks beside command list", command + "Checks = [{ base = \"*\", name = \"CI\" }]\n", "gates.g"},
		{"capitalised Command beside checks", "Command = [\"gate\"]\n" + checks, "gates.g"},
		{"capitalised Label on runner gate", command + "Label = { name = \"x\", paths = [] }\n", "gates.g.label"},
		{"capitalised Requires on CI gate", checks + "Requires = [\"kvm\"]\n", "gates.g.requires"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Parse([]byte(head + tt.gate)); err == nil || !strings.Contains(err.Error(), tt.key) {
				t.Fatalf("Parse error = %v, want an error for %s", err, tt.key)
			}
		})
	}
	t.Run("missing CI timeout", func(t *testing.T) {
		const input = "[commands]\ncheck = [\"scripts/check\"]\ntimeout = \"30m\"\n[gates.g]\n" + checks
		if _, err := Parse([]byte(input)); err == nil || !strings.Contains(err.Error(), "gates.g.timeout") {
			t.Fatalf("Parse error = %v, want an error for gates.g.timeout", err)
		}
	})
}

func TestCloneDoesNotShareGateChecks(t *testing.T) {
	cfg, err := Parse([]byte(katlGates))
	if err != nil {
		t.Fatal(err)
	}
	clone := cfg.Clone()
	gate := clone.Gates["ci"]
	gate.Checks[0].Name = "changed"
	gate.Label.Paths[0] = "changed"
	gate.Label.Name = "changed"
	original := cfg.Gates["ci"]
	if original.Checks[0].Name != "CI (release)" || original.Label.Paths[0] != "nodes/**" || original.Label.Name != "vmtest" {
		t.Errorf("clone shares state with the original: %+v", original)
	}
}

func TestGateCheckPrefersFirstOverlappingEntry(t *testing.T) {
	cfg, err := Parse([]byte(`[commands]
check = ["scripts/check"]
timeout = "30m"
[gates.ci]
checks = [
  { base = "release/*", name = "first" },
  { base = "release/1.*", name = "second" },
  { base = "*/*", name = "third" },
]
timeout = "1h"
`))
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := cfg.Gates["ci"].Check("release/1.2"); !ok || got != "first" {
		t.Errorf("Check(release/1.2) = %q, %v, want first", got, ok)
	}
}

func TestParseAcceptsCapitalisedGateKeys(t *testing.T) {
	cfg, err := Parse([]byte("[commands]\ncheck = [\"scripts/check\"]\ntimeout = \"30m\"\n[gates.g]\nCommand = [\"gate\"]\ntimeout = \"1h\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Gates["g"].Command; !slices.Equal(got, []string{"gate"}) {
		t.Errorf("command = %q, want [gate]", got)
	}
}

func TestParseAcceptsCapitalisedGatesTable(t *testing.T) {
	cfg, err := Parse([]byte("[commands]\ncheck = [\"scripts/check\"]\ntimeout = \"30m\"\n[Gates.g]\ncommand = [\"gate\"]\ntimeout = \"1h\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Gates["g"].Command; !slices.Equal(got, []string{"gate"}) {
		t.Errorf("command = %q, want [gate]", got)
	}
}

func TestParseRejectsMixedGateKeysInAnySpelling(t *testing.T) {
	const head = "[commands]\ncheck = [\"scripts/check\"]\ntimeout = \"30m\"\n"
	for name, input := range map[string]struct{ text, key string }{
		"dotted label on runner gate": {head + "[gates.g]\ncommand = [\"gate\"]\ntimeout = \"1h\"\nlabel.name = \"vmtest\"\nlabel.paths = [\"nodes/**\"]\n", "gates.g.label"},
		"label table on runner gate":  {head + "[gates.g]\ncommand = [\"gate\"]\ntimeout = \"1h\"\n[gates.g.label]\nname = \"vmtest\"\npaths = []\n", "gates.g.label"},
		"capitalised table with both": {head + "[Gates.g]\ncommand = [\"gate\"]\nchecks = [{ base = \"*\", name = \"CI\" }]\ntimeout = \"1h\"\n", "gates.g"},
		"dotted label without paths":  {head + "[gates.g]\nchecks = [{ base = \"*\", name = \"CI\" }]\ntimeout = \"1h\"\nlabel.name = \"vmtest\"\n", "gates.g.label.paths"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(input.text)); err == nil || !strings.Contains(err.Error(), input.key) {
				t.Fatalf("Parse error = %v, want an error for %s", err, input.key)
			}
		})
	}
}
