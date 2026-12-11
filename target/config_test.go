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
