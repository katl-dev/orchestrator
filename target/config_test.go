package target

import (
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/review/spread"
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
	wantLabels := Labels{
		Task:       []string{"kind/task"},
		Design:     []string{"kind/design"},
		Spike:      []string{"kind/spike"},
		Epic:       []string{"kind/epic"},
		Bug:        []string{"bug"},
		UserFacing: []string{},
		AreaPrefix: "area/",
		Exclude:    []string{},
	}
	if !reflect.DeepEqual(cfg.Labels, wantLabels) {
		t.Errorf("labels = %+v, want %+v", cfg.Labels, wantLabels)
	}
	wantPriority := issues.Priority{
		Field:             "Priority",
		Options:           []string{"p0", "p1", "p2", "p3"},
		FoundWork:         "p2",
		PullRequestLabels: []string{"priority/p0", "priority/p1", "priority/p2", "priority/p3"},
	}
	if !reflect.DeepEqual(cfg.Priority, wantPriority) {
		t.Errorf("priority = %+v, want %+v", cfg.Priority, wantPriority)
	}
	if !cfg.Gates["vmtest"].Host || cfg.Gates["unit"].Host || !cfg.Journeys.BuildHost {
		t.Errorf("host markers = vmtest %v, unit %v, build_host %v; want true, false, true",
			cfg.Gates["vmtest"].Host, cfg.Gates["unit"].Host, cfg.Journeys.BuildHost)
	}
	intake := cfg.Intake
	if intake.RequiredSection != "Acceptance criteria" || intake.MatchFloor != 0.20 || intake.StrongFloor != 0.40 {
		t.Errorf("intake = %+v, want the example's values", intake)
	}
	minutes := func(n time.Duration) duration { return duration{n * time.Minute} }
	want := Work{
		Concurrent:   4,
		ReviewRounds: 2,
		Triages:      2,
		ReadyLabel:   "approved",
		RescopeAt:    issues.DollarsByRisk{Ordinary: 5, Risky: 10},
		SpendCap:     SpendCap{Ordinary: 12.5, Risky: 30},
		Grace:        ByPriority{Top: minutes(3), Other: minutes(50)},
		SessionWait:  ByPriority{Top: minutes(1), Other: minutes(20)},
	}
	if cfg.Work != want {
		t.Errorf("work = %+v, want %+v", cfg.Work, want)
	}
}

func TestParseJourneysTimeout(t *testing.T) {
	base := labelsTable(validLabels...)
	cfg, err := Parse([]byte(base))
	if err != nil || cfg.Journeys.Timeout.Duration != 0 {
		t.Fatalf("omitted journeys timeout = %s, %v, want zero and no error", cfg.Journeys.Timeout.Duration, err)
	}
	cfg, err = Parse([]byte(base + "[journeys]\ntimeout = \"5m\"\n"))
	if err != nil || cfg.Journeys.Timeout.Duration != 5*time.Minute {
		t.Fatalf("journeys timeout = %s, %v, want 5m", cfg.Journeys.Timeout.Duration, err)
	}

	// Reject validation that checks build alone or leaves sub-millisecond
	// timeouts to be rounded when the lease is encoded.
	for _, tc := range []struct {
		name, input, want string
	}{
		{"build without timeout", "build = [\"build\"]\n", "journeys.timeout is required"},
		{"up without timeout", "up = [\"up\"]\n", "journeys.timeout is required"},
		{"clean without timeout", "clean = [\"clean\"]\n", "journeys.timeout is required"},
		{"sub-millisecond timeout", "build = [\"build\"]\ntimeout = \"500us\"\n", "journeys.timeout must be at least 1ms"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(base + "[journeys]\n" + tc.input))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse error = %v, want %q", err, tc.want)
			}
		})
	}
	cfg, err = Parse([]byte(base + "[journeys]\nbuild = [\"build\"]\ntimeout = \"1ms\"\n"))
	if err != nil || cfg.Journeys.Timeout.Duration != time.Millisecond {
		t.Fatalf("journeys timeout = %s, %v, want 1ms", cfg.Journeys.Timeout.Duration, err)
	}
}

func TestParseCacheVariable(t *testing.T) {
	// The cache path may override a shell variable, but must preserve the
	// runner's fixed paths and the command search path.
	for _, name := range []string{"BUILD_CACHE", "HOME", "PATH", "XDG_RUNTIME_DIR", "SETER_REQUEST_WAIT"} {
		t.Run(name, func(t *testing.T) {
			cfg, err := Parse([]byte(labelsTable(validLabels...) + "[environment]\ncache_variable = \"" + name + "\"\n"))
			if name == "BUILD_CACHE" {
				if err != nil || cfg.Environment.CacheVariable != name {
					t.Fatalf("cache variable = %q, error = %v, want %q", cfg.Environment.CacheVariable, err, name)
				}
			} else if err == nil || !strings.Contains(err.Error(), "environment.cache_variable") {
				t.Fatalf("error for reserved cache variable %q = %v", name, err)
			}
		})
	}
}

func TestParseWorkDefaults(t *testing.T) {
	base := labelsTable(validLabels...)
	minutes := func(n time.Duration) duration { return duration{n * time.Minute} }
	defaults := Work{
		Concurrent:   5,
		ReviewRounds: 3,
		Triages:      2,
		ReadyLabel:   "ready",
		RescopeAt:    issues.DollarsByRisk{Ordinary: 5, Risky: 10},
		SpendCap:     SpendCap{Ordinary: 20, Risky: 40},
		Grace:        ByPriority{Top: minutes(5), Other: minutes(45)},
		SessionWait:  ByPriority{Top: minutes(0), Other: minutes(15)},
	}
	cfg, err := Parse([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Work != defaults {
		t.Errorf("work without a table = %+v, want %+v", cfg.Work, defaults)
	}

	// A key that is present replaces only itself, and an explicit zero is not
	// taken for an absent key.
	cfg, err = Parse([]byte(base + "[work]\ngrace = { top = \"2m\" }\nconcurrent = 0\ntriages = 0\nsession_wait = { other = \"0s\" }\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := defaults
	want.Grace.Top = minutes(2)
	want.Concurrent = 0
	want.Triages = 0
	want.SessionWait.Other = minutes(0)
	if cfg.Work != want {
		t.Errorf("partial work = %+v, want %+v", cfg.Work, want)
	}
}

// Reject decoding that resets an omitted class, treats zero as absent, or
// rejects a cap that stops work before its ceiling.
func TestParseIssueLimits(t *testing.T) {
	for _, tc := range []struct {
		name, work string
		ceiling    issues.DollarsByRisk
		cap        SpendCap
	}{
		{"defaults", "", issues.DollarsByRisk{Ordinary: 5, Risky: 10}, SpendCap{Ordinary: 20, Risky: 40}},
		{
			"ordinary ceiling, risky cap",
			"rescope_at = { ordinary = 6.5 }\nspend_cap = { risky = 8 }\n",
			issues.DollarsByRisk{Ordinary: 6.5, Risky: 10},
			SpendCap{Ordinary: 20, Risky: 8},
		},
		{
			"risky ceiling, zero ordinary cap",
			"rescope_at = { risky = 12 }\nspend_cap = { ordinary = 0 }\n",
			issues.DollarsByRisk{Ordinary: 5, Risky: 12},
			SpendCap{Ordinary: 0, Risky: 40},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Parse([]byte(labelsTable(validLabels...) + "[work]\n" + tc.work))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Work.RescopeAt != tc.ceiling || cfg.Work.SpendCap != tc.cap {
				t.Errorf("limits = %v, %v; want %v, %v", cfg.Work.RescopeAt, cfg.Work.SpendCap, tc.ceiling, tc.cap)
			}
		})
	}
}

const (
	validBase     = "[commands]\ncheck = [\"scripts/check\"]\ntimeout = \"30m\"\n"
	validPriority = "[priority]\nfield = \"Priority\"\noptions = [\"p0\", \"p1\"]\n"
)

func labelsTable(lines ...string) string {
	return validBase + validPriority + "[labels]\n" + strings.Join(lines, "\n") + "\n"
}

var validLabels = []string{
	"design = [\"kind/design\"]",
	"spike = [\"kind/spike\"]",
	"bug = [\"bug\"]",
	"area_prefix = \"area/\"",
}

// withLabels returns the valid label lines with the line for key replaced, or
// removed when line is empty, and extra lines added.
func withLabels(key, line string, extra ...string) string {
	var lines []string
	for _, l := range validLabels {
		if strings.HasPrefix(l, key+" ") {
			if line != "" {
				lines = append(lines, line)
			}
			continue
		}
		lines = append(lines, l)
	}
	return labelsTable(append(lines, extra...)...)
}

func TestParseLabelsOptionalLists(t *testing.T) {
	cfg, err := Parse([]byte(labelsTable(validLabels...)))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Labels.Task) != 0 || len(cfg.Labels.Epic) != 0 || len(cfg.Labels.Exclude) != 0 || len(cfg.Labels.UserFacing) != 0 {
		t.Errorf("labels = %+v, want empty task, epic, exclude and user-facing lists", cfg.Labels)
	}
}

func TestParseExcludedLabelsWithoutAreaPrefix(t *testing.T) {
	input := withLabels("area_prefix", `area_prefix = "s/"`, `exclude = ["hold", "needs/hold"]`)
	if _, err := Parse([]byte(input)); err != nil {
		t.Fatal(err)
	}
}

// Reject a user-facing label sharing any other configured meaning, including
// labels the control loop writes to pull requests.
func TestParseRejectsInvalidUserFacingLabels(t *testing.T) {
	for _, tt := range []struct {
		name, labels, extra, want string
	}{
		{"empty name", `[""]`, "", "empty label"},
		{"repeated name", `["workflow", "WORKFLOW"]`, "", "both labels.user_facing"},
		{"area prefix", `["AREA/workflow"]`, "", "labels.area_prefix"},
		{"tool prefix", `["KINDLING/skip"]`, "", "tool prefix"},
		{"task", `["TASK"]`, `task = ["task"]` + "\n", "labels.task"},
		{"design", `["KIND/DESIGN"]`, "", "labels.design"},
		{"spike", `["KIND/SPIKE"]`, "", "labels.spike"},
		{"epic", `["EPIC"]`, `epic = ["epic"]` + "\n", "labels.epic"},
		{"bug", `["BUG"]`, "", "labels.bug"},
		{"excluded", `["HOLD"]`, `exclude = ["hold"]` + "\n", "labels.exclude"},
		{"pass label", `["JOURNEY: PASSED"]`, "[journeys]\npassed_label = \"journey: passed\"\n", "journeys.passed_label"},
		{"gate label", `["VMTEST"]`, "[gates.ci]\nchecks = [{base = \"*\", name = \"CI\"}]\ntimeout = \"1h\"\nlabel = {name = \"vmtest\", paths = []}\n", "gates.ci.label.name"},
		{"risk label", `["RISK"]`, "[risk]\nlabel = \"risk\"\n", "risk.label"},
		{"ready label", `["APPROVED"]`, "[work]\nready_label = \"approved\"\n", "work.ready_label"},
		{"default ready label", `["READY"]`, "", "work.ready_label"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			input := labelsTable(append(slices.Clone(validLabels), "user_facing = "+tt.labels)...) + tt.extra
			_, err := Parse([]byte(input))
			if err == nil || !strings.Contains(err.Error(), "labels.user_facing") || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Parse error = %v, want labels.user_facing error for %s", err, tt.want)
			}
		})
	}
}

func TestCloneDoesNotShareUserFacingLabels(t *testing.T) {
	cfg, err := Parse([]byte(labelsTable(append(slices.Clone(validLabels), `user_facing = ["workflow", "interface"]`)...)))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"workflow", "interface"}
	if !slices.Equal(cfg.Labels.UserFacing, want) {
		t.Fatalf("user_facing = %v, want %v", cfg.Labels.UserFacing, want)
	}
	clone := cfg.Clone()
	clone.Labels.UserFacing[0] = "changed"
	if !slices.Equal(cfg.Labels.UserFacing, want) {
		t.Fatalf("clone changed original user-facing labels = %v", cfg.Labels.UserFacing)
	}
}

func TestParseRejectsInvalidLabels(t *testing.T) {
	for _, tt := range []struct {
		name, input, want string
	}{
		{"no labels table", validBase, "labels.design"},
		{"empty design", withLabels("design", "design = []"), "labels.design"},
		{"absent spike", withLabels("spike", ""), "labels.spike"},
		{"empty bug", withLabels("bug", "bug = []"), "labels.bug"},
		{"empty area prefix", withLabels("area_prefix", "area_prefix = \"\""), "labels.area_prefix"},
		{"absent area prefix", withLabels("area_prefix", ""), "labels.area_prefix"},
		{"label in two lists", withLabels("bug", "bug = [\"bug\"]", "task = [\"bug\"]"), "labels.bug"},
		{"excluded kind label", withLabels("bug", "bug = [\"bug\"]", "exclude = [\"kind/spike\"]"), "labels.exclude"},
		{"label in two lists by case", withLabels("bug", "bug = [\"bug\"]", "task = [\"Bug\"]"), "labels.bug"},
		{"kind in two lists by Unicode fold", withLabels("design", `design = ["kind/design"]`, `task = ["kind/deſign"]`), "labels.design"},
		{"label with the area prefix by case", withLabels("bug", "bug = [\"bug\", \"AREA/ci\"]"), "labels.bug"},
		{"excluded label with the area prefix by Unicode fold", withLabels("area_prefix", `area_prefix = "s/"`, `exclude = ["ſ/hold"]`), "labels.exclude"},
		{"label with the area prefix", withLabels("bug", "bug = [\"bug\", \"area/ci\"]"), "labels.bug"},
		{"empty label", withLabels("bug", "bug = [\"bug\", \"\"]"), "labels.bug"},
		{"intake kinds", labelsTable(validLabels...) + "[intake]\nkinds = [\"task\"]\n", "intake.kinds"},
		{"intake bug kinds", labelsTable(validLabels...) + "[intake]\nbug_kinds = [\"bug\"]\n", "intake.bug_kinds"},
		{"intake area prefix", labelsTable(validLabels...) + "[intake]\narea_prefix = \"area/\"\n", "intake.area_prefix"},
		{"intake priority prefix", labelsTable(validLabels...) + "[intake]\npriority_prefix = \"p\"\n", "intake.priority_prefix"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.input))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Parse error = %v, want an error for %s", err, tt.want)
			}
		})
	}
}

func TestParseWithoutHostKeysKeepsSandbox(t *testing.T) {
	cfg, err := Parse([]byte("[commands]\ncheck = [\"c\"]\ntimeout = \"1m\"\n" +
		"[gates.a]\ncommand = [\"a\"]\ntimeout = \"1m\"\n[gates.b]\ncommand = [\"b\"]\ntimeout = \"1m\"\n" +
		"[journeys]\nbuild = [\"build\"]\ntimeout = \"1m\"\n[labels]\n" + strings.Join(validLabels, "\n") + "\n" + validPriority))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Gates["a"].Host || cfg.Gates["b"].Host || cfg.Journeys.BuildHost {
		t.Fatalf("gates and journeys.build must default to the sandbox: %+v", cfg)
	}
}

func TestParseRejectsInvalidConfig(t *testing.T) {
	const validCheck = "check = [\"scripts/check\"]\n"
	const validTimeout = "timeout = \"30m\"\n"
	const validGate = "command = [\"unit\"]\n" + validTimeout
	base := labelsTable(validLabels...)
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
		{"empty passed label, mixed-case key", "[commands]\n" + validCheck + validTimeout + "[journeys]\nPASSED_LABEL = \"\"\n", "journeys.PASSED_LABEL"},
		{"empty passed label, mixed-case table", "[commands]\n" + validCheck + validTimeout + "[Journeys]\nPassed_Label = \"\"\n", "Journeys"},
		{"host on journeys", "[commands]\n" + validCheck + validTimeout + "[journeys]\nhost = true\n", "journeys.host"},
		{"host on commands", "[commands]\n" + validCheck + validTimeout + "host = true\n", "commands.host"},
		{"non-boolean gate host", "[commands]\n" + validCheck + validTimeout + "[gates.unit]\ncommand = [\"unit\"]\n" + validTimeout + "host = \"yes\"\n", "gates.unit.host"},
		{"capitalized gate host", "[commands]\n" + validCheck + validTimeout + "[gates.unit]\ncommand = [\"unit\"]\n" + validTimeout + "HOST = true\n", "gates.unit.HOST"},
		{"conflicting gate host", "[commands]\n" + validCheck + validTimeout + "[gates.unit]\ncommand = [\"unit\"]\n" + validTimeout + "host = false\nHOST = true\n", "gates.unit.HOST"},
		{"capitalized build host", "[commands]\n" + validCheck + validTimeout + "[journeys]\nBuild_Host = true\n", "journeys.Build_Host"},
		{"conflicting build host", "[commands]\n" + validCheck + validTimeout + "[journeys]\nbuild_host = false\nBUILD_HOST = true\n", "journeys.BUILD_HOST"},
		{"conflicting gate host in capitalized table", "[commands]\n" + validCheck + validTimeout + "[GATES.unit]\ncommand = [\"unit\"]\n" + validTimeout + "host = false\nHOST = true\n", "GATES"},
		{"conflicting build host in capitalized table", "[commands]\n" + validCheck + validTimeout + "[Journeys]\nbuild_host = false\nBUILD_HOST = true\n", "Journeys"},
		{"capitalized gate host in capitalized table", "[commands]\n" + validCheck + validTimeout + "[Gates.unit]\ncommand = [\"unit\"]\n" + validTimeout + "HOST = true\n", "Gates"},
		{"capitalized build host in capitalized table", "[commands]\n" + validCheck + validTimeout + "[JOURNEYS]\nBuild_Host = true\n", "JOURNEYS"},
		{
			"conflicting build host across tables",
			"[commands]\n" + validCheck + validTimeout +
				"[journeys]\nbuild_host = false\n[Journeys]\nbuild_host = true\n",
			"Journeys",
		},
		{
			"conflicting gate host across tables",
			"[commands]\n" + validCheck + validTimeout +
				"[gates.unit]\n" + validGate + "host = false\n[Gates.unit]\n" + validGate + "host = true\n",
			"Gates",
		},
		{
			"gate table without host can overwrite marked gate",
			"[commands]\n" + validCheck + validTimeout +
				"[gates.unit]\n" + validGate + "[Gates.unit]\n" + validGate + "host = true\n",
			"Gates",
		},
		{"invalid timeout", "[commands]\n" + validCheck + "timeout = \"30 minutes\"\n", "commands.timeout"},
		{"integer timeout", "[commands]\n" + validCheck + "timeout = 30\n", "commands.timeout"},
		{"nonpositive timeout", "[commands]\n" + validCheck + "timeout = \"0s\"\n", "commands.timeout"},
		{"empty scope milestone", "[commands]\n" + validCheck + validTimeout + "[scope]\nmilestone = \"\"\n", "scope.milestone"},
		{"empty scope milestone in another case", "[commands]\n" + validCheck + validTimeout + "[scope]\nMilestone = \"\"\n", "scope.Milestone"},
		{"empty scope milestone in a table of another case", "[commands]\n" + validCheck + validTimeout + "[Scope]\nmilestone = \"\"\n", "Scope"},
		{"empty and set scope milestone in two cases", "[commands]\n" + validCheck + validTimeout + "[scope]\nmilestone = \"\"\nMilestone = \"next-release\"\n", "scope.Milestone"},
		{"set scope milestone in two cases", "[commands]\n" + validCheck + validTimeout + "[scope]\nmilestone = \"a\"\nMilestone = \"b\"\n", "scope.Milestone"},
		{"non-string scope milestone", "[commands]\n" + validCheck + validTimeout + "[scope]\nmilestone = 7\n", "scope"},
		{"missing timeout", "[commands]\n" + validCheck, "commands.timeout"},
		{"unknown work key", base + "[work]\nconcurent = 3\n", "work.concurent"},
		{"unknown spend cap key", base + "[work]\nspend_cap = { unknown = 1.0 }\n", "work.spend_cap.unknown"},
		{"unknown ceiling key", base + "[work]\nrescope_at = { unknown = 1.0 }\n", "work.rescope_at.unknown"},
		{"negative concurrent", base + "[work]\nconcurrent = -1\n", "work.concurrent"},
		{"negative review rounds", base + "[work]\nreview_rounds = -1\n", "work.review_rounds"},
		{"negative triages", base + "[work]\ntriages = -1\n", "work.triages"},
		{"negative ordinary spend cap", base + "[work]\nspend_cap = { ordinary = -1.0 }\n", "work.spend_cap.ordinary"},
		{"negative risky spend cap", base + "[work]\nspend_cap = { risky = -1.0 }\n", "work.spend_cap.risky"},
		{"negative ceiling", base + "[work]\nrescope_at = { ordinary = -1.0 }\n", "work.rescope_at.ordinary"},
		{"zero ceiling", base + "[work]\nrescope_at = { risky = 0 }\n", "work.rescope_at.risky"},
		{"unparsable grace", base + "[work]\ngrace = { other = \"45 minutes\" }\n", "work.grace.other"},
		{"negative grace", base + "[work]\ngrace = { top = \"-1m\" }\n", "work.grace.top"},
		{"zero grace", base + "[work]\ngrace = { top = \"0s\" }\n", "work.grace.top"},
		{"negative session wait", base + "[work]\nsession_wait = { other = \"-1s\" }\n", "work.session_wait.other"},
		{"zero journeys timeout", base + "[journeys]\ntimeout = \"0s\"\n", "journeys.timeout"},
		{"capitalized zero journeys timeout", base + "[journeys]\nTimeout = \"0s\"\n", "journeys.Timeout"},
		{"zero journeys timeout beside positive lower-case key", base + "[journeys]\nTimeout = \"0s\"\ntimeout = \"5m\"\n", "journeys.Timeout"},
		{"zero journeys timeout beside positive capitalized key", base + "[journeys]\ntimeout = \"0s\"\nTimeout = \"5m\"\n", "journeys.Timeout"},
		{"capitalized journeys table zero timeout", base + "[Journeys]\ntimeout = \"0s\"\n", "Journeys"},
		{"inline zero journeys timeout", "journeys = { Timeout = \"0s\" }\n" + base, "journeys.Timeout"},
		{"negative journeys timeout", base + "[journeys]\ntimeout = \"-1s\"\n", "journeys.timeout"},
		{"case variant work table", base + "[Work]\nconcurrent = 2\n", "Work"},
		{"case variant work key", base + "[work]\nConcurrent = 2\n", "work.Concurrent"},
		{"case variant beside exact key", base + "[work]\nconcurrent = 5\nConcurrent = 2\n", "work.Concurrent"},
		{"case variant nested key", base + "[work]\ngrace = { Top = \"1m\" }\n", "work.grace.Top"},
		{"nan spend cap", base + "[work]\nspend_cap = { ordinary = nan }\n", "work.spend_cap.ordinary"},
		{"infinite spend cap", base + "[work]\nspend_cap = { risky = +inf }\n", "work.spend_cap.risky"},
		{"nan ceiling", base + "[work]\nrescope_at = { risky = nan }\n", "work.rescope_at.risky"},
		{"infinite ceiling", base + "[work]\nrescope_at = { ordinary = +inf }\n", "work.rescope_at.ordinary"},
		{"empty ready label", base + "[work]\nready_label = \"\"\n", "work.ready_label"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Parse([]byte(tt.input)); err == nil || !strings.Contains(err.Error(), tt.key) {
				t.Fatalf("Parse error = %v, want an error for %s", err, tt.key)
			}
		})
	}
}

func TestParsePreservesMapKeyCase(t *testing.T) {
	cfg, err := Parse([]byte(labelsTable(validLabels...) +
		"[gates.unit]\ncommand = [\"unit\"]\ntimeout = \"1m\"\nhost = true\n" +
		"[gates.Unit]\ncommand = [\"Unit\"]\ntimeout = \"1m\"\nhost = false\n" +
		"[journeys]\nbuild_host = true\n[paths]\nDocs = [\"docs/**\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	upper, ok := cfg.Gates["Unit"]
	if len(cfg.Gates) != 2 || !ok || !cfg.Gates["unit"].Host || upper.Host || !cfg.Journeys.BuildHost {
		t.Fatalf("unexpected host markers: gates = %+v, journeys.build_host = %v", cfg.Gates, cfg.Journeys.BuildHost)
	}
	if got := cfg.Paths["Docs"]; !slices.Equal(got, []string{"docs/**"}) {
		t.Errorf("paths.Docs = %q, want [docs/**]", got)
	}
}

func TestParseWithoutScopeNamesNoMilestone(t *testing.T) {
	cfg, err := Parse([]byte(labelsTable(validLabels...)))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Scope.Milestone != "" {
		t.Errorf("scope.milestone = %q, want none", cfg.Scope.Milestone)
	}
}

func TestParseJourneysPassedLabelIsOptional(t *testing.T) {
	base := labelsTable(validLabels...) + "[journeys]\n"
	cfg, err := Parse([]byte(base))
	if err != nil || cfg.Journeys.PassedLabel != "" {
		t.Fatalf("absent label: cfg = %q, err = %v", cfg.Journeys.PassedLabel, err)
	}
	cfg, err = Parse([]byte(base + "passed_label = \"journey: passed\"\n"))
	if err != nil || cfg.Journeys.PassedLabel != "journey: passed" {
		t.Fatalf("set label: cfg = %q, err = %v", cfg.Journeys.PassedLabel, err)
	}
}

var katlGates = labelsTable(validLabels...) + `
[gates.vm-targeted]
command = ["scripts/orchestrator/gate", "vm-targeted"]
paths = ["boot/**", "install/**", "update/**", "internal/vmtest/**"]
requires = ["kvm", "mkosi"]
timeout = "90m"
request = { select = "^Test", max = 5 }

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

// Reject treating ** as a single-segment wildcard or accepting a prefix match.
func TestMatchPath(t *testing.T) {
	for _, test := range []struct {
		glob, name string
		want       bool
	}{
		{"**/file", "a/b/file", true},
		{"**/file", "file", true},
		{"nodes/**/disk", "nodes/a/b/disk", true},
		{"nodes/**/disk", "nodes/disk", true},
		{"nodes/**", "nodes/a/b", true},
		{"nodes/**", "nodes", true},
		{"nodes/**", "nodes-x/a", false},
		{"nodes/**", "other/nodes/a", false},
		{"nodes/*", "nodes/a/b", false},
		{"nodes/[ab]?", "nodes/a1", true},
		{"nodes/*/disk", "nodes/a/disk/extra", false},
		{"nodes/**x", "nodes/a/bx", false},
		{"**/**/disk", "nodes/a/disk", true},
	} {
		if got := MatchPath([]string{"never-matches", test.glob}, test.name); got != test.want {
			t.Errorf("MatchPath(%q, %q) = %t, want %t", test.glob, test.name, got, test.want)
		}
	}
	if MatchPath(nil, "nodes/a") {
		t.Fatal("an empty list matched a path")
	}
}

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

func TestParseGateRequest(t *testing.T) {
	input := labelsTable(validLabels...) + "[gates.g]\ncommand = [\"gate\"]\ntimeout = \"1h\"\n"
	for _, tt := range []struct {
		name, request string
		want          *GateRequest
	}{
		{"explicit", "request = { select = \"^Test\", max = 5 }\n", &GateRequest{Select: "^Test", Max: 5}},
		{"default max with select", "request = { select = \"^Test\" }\n", &GateRequest{Select: "^Test", Max: 20}},
		{"empty request", "request = {}\n", &GateRequest{Max: 20}},
		{"absent request", "", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Parse([]byte(input + tt.request))
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Gates["g"].Request; !reflect.DeepEqual(got, tt.want) {
				t.Errorf("gate request = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// Reject both a colliding runner gate and overbroad reservations that match
// partial names or prevent CI gates from using the same name.
func TestParseReservedReviewCheckName(t *testing.T) {
	const command = "command = [\"gate\"]\n"
	const checks = "checks = [{ base = \"*\", name = \"CI\" }]\n"
	reviewName := issues.ReviewCheckName(issues.ToolPrefix)
	for _, tt := range []struct {
		name, gateName, gate, wantErr string
	}{
		{"reserved runner gate", reviewName, command, "gates." + reviewName + " name is reserved for the review check"},
		{"unprefixed runner gate", "review", command, ""},
		{"longer runner gate name", reviewName + "-vm", command, ""},
		{"other prefix runner gate", "other/review", command, ""},
		{"CI gate", reviewName, checks, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			input := labelsTable(validLabels...) + "[gates.\"" + tt.gateName + "\"]\ntimeout = \"1h\"\n" + tt.gate
			_, err := Parse([]byte(input))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Parse error = %v, want an error containing %q", err, tt.wantErr)
			}
		})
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
		{"request on CI gate", checks + "request = {}\n", "gates.g.request belongs to a runner gate"},
		{"invalid request select", command + "request = { select = \"(\" }\n", "gates.g.request.select"},
		{"empty request select", command + "request = { select = \"\" }\n", "gates.g.request.select must not be empty"},
		{"zero request max", command + "request = { max = 0 }\n", "gates.g.request.max must be positive"},
		{"negative request max", command + "request = { max = -1 }\n", "gates.g.request.max must be positive"},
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
		{"capitalised checks beside command", command + "Checks = []\n", "gates.g.Checks"},
		{"capitalised checks beside command list", command + "Checks = [{ base = \"*\", name = \"CI\" }]\n", "gates.g.Checks"},
		{"capitalised Command beside checks", "Command = [\"gate\"]\n" + checks, "gates.g.Command"},
		{"capitalised Label on runner gate", command + "Label = { name = \"x\", paths = [] }\n", "gates.g.Label"},
		{"capitalised Requires on CI gate", checks + "Requires = [\"kvm\"]\n", "gates.g.Requires"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Parse([]byte(head + tt.gate)); err == nil || !strings.Contains(err.Error(), tt.key) {
				t.Fatalf("Parse error = %v, want an error for %s", err, tt.key)
			}
		})
	}
	for _, tt := range []struct {
		name, gate string
	}{
		{"host on CI gate", checks + "host = true\n"},
		{"host false on CI gate", checks + "host = false\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const want = "gates.g.host belongs to a runner gate"
			input := head + tt.gate + "[labels]\n" + strings.Join(validLabels, "\n") + "\n" + validPriority
			if _, err := Parse([]byte(input)); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("Parse error = %v, want an error containing %q", err, want)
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

func TestParseRejectsEmptyRunnerGateName(t *testing.T) {
	input := labelsTable(validLabels...) + "[gates.\"\"]\ncommand = [\"gate\"]\ntimeout = \"1h\"\n"
	if _, err := Parse([]byte(input)); err == nil || !strings.Contains(err.Error(), `gates.""`) || !strings.Contains(err.Error(), "empty name") {
		t.Fatalf("Parse error = %v, want an error identifying gates.\"\" with an empty name", err)
	}
	if _, err := Parse([]byte(strings.Replace(input, `[gates.""]`, "[gates.vm]", 1))); err != nil {
		t.Fatalf("Parse with named runner gate: %v", err)
	}
}

func TestCloneDoesNotShareGateConfiguration(t *testing.T) {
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
	clone.Gates["vm-targeted"].Request.Max = 1
	if got := cfg.Gates["vm-targeted"].Request.Max; got != 5 {
		t.Errorf("original request max = %d after changing the clone, want 5", got)
	}
}

func TestGateCheckPrefersFirstOverlappingEntry(t *testing.T) {
	cfg, err := Parse([]byte(labelsTable(validLabels...) + `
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

func TestParseRejectsCaseVariants(t *testing.T) {
	base := labelsTable(validLabels...)
	for _, tt := range []struct{ input, key string }{
		{base + "[Environment]\nshell = \"default\"\n", "Environment"},
		{base + "[environment]\nShell = \"default\"\n", "environment.Shell"},
		{strings.Replace(base, "[commands]", "[Commands]", 1), "Commands"},
		{strings.Replace(base, "timeout =", "Timeout =", 1), "commands.Timeout"},
		{base + "[Check]\nflakes = \"dev/flakes.txt\"\n", "Check"},
		{base + "[check]\nFlakes = \"dev/flakes.txt\"\n", "check.Flakes"},
		{base + "[Gates.g]\ncommand = [\"gate\"]\ntimeout = \"1h\"\n", "Gates"},
		{base + "[gates.g]\nCommand = [\"gate\"]\ntimeout = \"1h\"\n", "gates.g.Command"},
		{base + "[gates.g]\nchecks = [{ Base = \"*\", name = \"CI\" }]\ntimeout = \"1h\"\n", "gates.g.checks[0].Base"},
		{base + "[Journeys]\ntimeout = \"5m\"\n", "Journeys"},
		{base + "[journeys]\nTimeout = \"5m\"\n", "journeys.Timeout"},
		{base + "[Agents]\nguidance = \"AGENTS.md\"\n", "Agents"},
		{base + "[agents]\nGuidance = \"AGENTS.md\"\n", "agents.Guidance"},
		{base + "[Risk]\nlabel = \"risk\"\n", "Risk"},
		{base + "[risk]\nLabel = \"risk\"\n", "risk.Label"},
		{base + "[Intake]\nmatch_floor = 0.2\n", "Intake"},
		{base + "[intake]\nMatch_Floor = 0.2\n", "intake.Match_Floor"},
		{base + "[Work]\nconcurrent = 2\n", "Work"},
		{base + "[work]\nConcurrent = 2\n", "work.Concurrent"},
		{base + "[Paths]\nDocs = [\"docs/**\"]\n", "Paths"},
		{strings.Replace(base, "[labels]", "[Labels]", 1), "Labels"},
		{strings.Replace(base, "design =", "Design =", 1), "labels.Design"},
		{base + "[Scope]\nmilestone = \"next-release\"\n", "Scope"},
		{base + "[scope]\nMilestone = \"next-release\"\n", "scope.Milestone"},
		{base + strings.Replace(validReleaseTable, "[release]", "[Release]", 1), "Release"},
		{base + strings.Replace(validReleaseTable, "scheme =", "Scheme =", 1), "release.Scheme"},
		{base + validReleaseTable + "[[release.credential]]\nWorkflow = \".github/workflows/a.yml\"\n", "release.credential[0].Workflow"},
	} {
		t.Run(tt.key, func(t *testing.T) {
			want := "unknown target configuration key " + tt.key
			if _, err := Parse([]byte(tt.input)); err == nil || err.Error() != want {
				t.Fatalf("Parse error = %v, want %q", err, want)
			}
		})
	}
}

func TestParseConsistentlyRejectsTimeoutCaseVariants(t *testing.T) {
	base := labelsTable(validLabels...)
	for _, tt := range []struct{ input, key string }{
		{strings.Replace(base, "timeout = \"30m\"", "timeout = \"30m\"\nTimeout = \"1h\"", 1), "commands.Timeout"},
		{base + "[gates.g]\ncommand = [\"gate\"]\ntimeout = \"30m\"\nTimeout = \"1h\"\n", "gates.g.Timeout"},
	} {
		t.Run(tt.key, func(t *testing.T) {
			input := []byte(tt.input)
			want := "unknown target configuration key " + tt.key
			for range 50 {
				if _, err := Parse(input); err == nil || err.Error() != want {
					t.Fatalf("Parse error = %v, want %q", err, want)
				}
			}
		})
	}
}

func TestParseRejectsMixedGateKeys(t *testing.T) {
	const head = "[commands]\ncheck = [\"scripts/check\"]\ntimeout = \"30m\"\n"
	for name, input := range map[string]struct{ text, key string }{
		"dotted label on runner gate": {head + "[gates.g]\ncommand = [\"gate\"]\ntimeout = \"1h\"\nlabel.name = \"vmtest\"\nlabel.paths = [\"nodes/**\"]\n", "gates.g.label"},
		"label table on runner gate":  {head + "[gates.g]\ncommand = [\"gate\"]\ntimeout = \"1h\"\n[gates.g.label]\nname = \"vmtest\"\npaths = []\n", "gates.g.label"},
		"table with both forms":       {head + "[gates.g]\ncommand = [\"gate\"]\nchecks = [{ base = \"*\", name = \"CI\" }]\ntimeout = \"1h\"\n", "gates.g"},
		"dotted label without paths":  {head + "[gates.g]\nchecks = [{ base = \"*\", name = \"CI\" }]\ntimeout = \"1h\"\nlabel.name = \"vmtest\"\n", "gates.g.label.paths"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(input.text)); err == nil || !strings.Contains(err.Error(), input.key) {
				t.Fatalf("Parse error = %v, want an error for %s", err, input.key)
			}
		})
	}
}

func TestParseReleaseExample(t *testing.T) {
	data, err := os.ReadFile("testdata/example.toml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.ReleaseCycle() {
		t.Fatal("ReleaseCycle() = false, want true with a [release] table")
	}
	tpl := func(s string) *Template { v := Template(s); return &v }
	want := Release{
		Scheme:         "calendar",
		Branch:         "release/{version}",
		Environment:    "release",
		NotesAsset:     "RELEASE_NOTES.md",
		ChecksumsAsset: "SHA256SUMS",
		Cadence:        duration{168 * time.Hour},
		Size:           20,
		Soak:           duration{24 * time.Hour},
		ApprovalWindow: duration{24 * time.Hour},
		// Absent: the starting values of releases.md.
		Replans:         3,
		AdmitPriority:   2,
		FoundAdmitted:   10,
		FoundFiled:      30,
		PostCutAdmitted: 3,
		Cut: ReleaseCut{
			Workflow: ".github/workflows/cut-release.yml",
			Ref:      "main",
			Inputs:   map[string]Template{"version": "{version}", "revision": "{revision}"},
		},
		Publish:    ReleasePublish{Workflow: ".github/workflows/release.yml", RetryInput: "retry", DecideJob: "Decide"},
		Credential: []ReleaseWorkflow{{Workflow: ".github/workflows/release-credential.yml"}},
		AfterFinal: []AfterFinal{
			{Write: tpl("scripts/production-upgrade-baseline.txt"), Content: tpl("v{version}\n")},
			{Move: tpl("docs/releases/next.md"), To: tpl("docs/releases/{version}.md")},
		},
		Admission: []Admission{{Name: "data-loss", Text: "Shipped code causes data loss."}},
	}
	if !reflect.DeepEqual(*cfg.Release, want) {
		t.Errorf("release = %+v, want %+v", *cfg.Release, want)
	}
	clone := cfg.Clone()
	*clone.Release.AfterFinal[0].Content = "changed"
	clone.Release.Cut.Inputs["version"] = "changed"
	clone.Release.Credential[0].Workflow = "changed"
	if !reflect.DeepEqual(*cfg.Release, want) {
		t.Errorf("changing a clone changed the original: %+v", *cfg.Release)
	}
}

const releaseScope = "\n[scope]\nmilestone = \"next-release\"\n"

const validReleaseTable = releaseScope + `
[release]
scheme = "calendar"
branch = "release/{version}"
environment = "release"
[release.cut]
workflow = ".github/workflows/cut.yml"
ref = "main"
inputs = { version = "{version}" }
[release.publish]
workflow = ".github/workflows/release.yml"
retry_input = "retry"
decide_job = "Decide"
`

func TestParseReleaseDefaultsAndOff(t *testing.T) {
	base := labelsTable(validLabels...)
	cfg, err := Parse([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ReleaseCycle() || cfg.Release != nil {
		t.Errorf("release = %+v, want the cycle off without a [release] table", cfg.Release)
	}
	cfg, err = Parse([]byte(base + validReleaseTable))
	if err != nil {
		t.Fatal(err)
	}
	r := cfg.Release
	if !cfg.ReleaseCycle() || r.Cadence.Duration != 7*24*time.Hour || r.Size != 20 || r.Soak.Duration != 24*time.Hour ||
		r.ApprovalWindow.Duration != 24*time.Hour || r.Replans != 3 || r.AdmitPriority != 2 ||
		r.FoundAdmitted != 10 || r.FoundFiled != 30 || r.PostCutAdmitted != 3 {
		t.Errorf("release = %+v, want the starting limits", r)
	}
	cfg, err = Parse([]byte(base + validReleaseTable + "[release.limits]\n"))
	if err == nil {
		t.Errorf("unknown release table accepted: %+v", cfg.Release)
	}
}

func TestParseRejectsInvalidRelease(t *testing.T) {
	const base = "[commands]\ncheck = [\"scripts/check\"]\ntimeout = \"30m\"\n"
	replace := func(old, new string) string {
		if !strings.Contains(validReleaseTable, old) {
			t.Fatalf("fixture lacks %q", old)
		}
		return base + strings.Replace(validReleaseTable, old, new, 1)
	}
	for _, tt := range []struct{ name, input, key string }{
		{"empty release table", base + "[release]\n", "release.scheme"},
		{"release without scope milestone", base + strings.TrimPrefix(validReleaseTable, releaseScope), "scope.milestone"},
		{"semver scheme", replace(`"calendar"`, `"semver"`), "release.scheme"},
		{"branch without version", replace(`release/{version}`, `release/{revision}`), "release.branch"},
		{"branch without placeholder", replace(`release/{version}`, `release/next`), "release.branch"},
		{"workflow outside directory", replace(`.github/workflows/cut.yml`, `scripts/cut.yml`), "release.cut.workflow"},
		{"workflow escaping directory", replace(`.github/workflows/cut.yml`, `.github/workflows/../../evil.yml`), "release.cut.workflow"},
		{"workflow in subdirectory", replace(`.github/workflows/release.yml`, `.github/workflows/sub/x.yml`), "release.publish.workflow"},
		{"credential workflow outside directory", replace(`decide_job = "Decide"`, "decide_job = \"Decide\"\n[[release.credential]]\nworkflow = \"cred.yml\""), "release.credential[0].workflow"},
		{"unknown release key", replace(`environment = "release"`, "environment = \"release\"\nfoo = 1"), "release.foo"},
		{"unknown cut key", replace(`ref = "main"`, "ref = \"main\"\nbar = 1"), "release.cut.bar"},
		{"unknown placeholder in input", replace(`{ version = "{version}" }`, `{ version = "{Version}" }`), "release.cut.inputs"},
		{"unknown placeholder in branch", replace(`release/{version}`, `release/{version}/{branch}`), "release.branch"},
		{"unclosed placeholder", replace(`{ version = "{version}" }`, `{ version = "{version" }`), "release.cut.inputs"},
		{"unmatched closing brace", replace(`{ version = "{version}" }`, `{ version = "version}" }`), "release.cut.inputs"},
		{"zero size", replace(`environment = "release"`, "environment = \"release\"\nsize = 0"), "release.size"},
		{"bad cadence", replace(`environment = "release"`, "environment = \"release\"\ncadence = \"1.5d\""), "release.cadence"},
		{"duplicate admission", replace(`decide_job = "Decide"`, "decide_job = \"Decide\"\n[[release.admission]]\nname = \"a\"\ntext = \"t\"\n[[release.admission]]\nname = \"a\"\ntext = \"u\""), "release.admission[1]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Parse([]byte(tt.input)); err == nil || !strings.Contains(err.Error(), tt.key) {
				t.Fatalf("Parse error = %v, want an error for %s", err, tt.key)
			}
		})
	}
}

func TestParseRejectsInvalidAfterFinal(t *testing.T) {
	base := labelsTable(validLabels...)
	for _, tt := range []struct{ name, entry string }{
		{"neither form", ""},
		{"write without content", `write = "a.txt"`},
		{"content without write", `content = "x"`},
		{"move without to", `move = "a.md"`},
		{"write with to", "write = \"a.txt\"\nto = \"b.txt\""},
		{"move with content", "move = \"a.md\"\ncontent = \"x\""},
		{"both forms", "write = \"a.txt\"\ncontent = \"x\"\nmove = \"a.md\"\nto = \"b.md\""},
		{"absolute write", "write = \"/etc/passwd\"\ncontent = \"x\""},
		{"write leaving the repository", "write = \"../x\"\ncontent = \"x\""},
		{"write leaving through a subdirectory", "write = \"a/../../x\"\ncontent = \"x\""},
		{"move leaving the repository", "move = \"a.md\"\nto = \"../{version}.md\""},
		{"move from outside", "move = \"..\"\nto = \"a.md\""},
		{"empty path", "write = \"\"\ncontent = \"x\""},
		{"unknown placeholder in content", "write = \"a.txt\"\ncontent = \"{tag}\""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			input := base + validReleaseTable + "[[release.after_final]]\n" + tt.entry + "\n"
			if _, err := Parse([]byte(input)); err == nil || !strings.Contains(err.Error(), "release.after_final") && !strings.Contains(err.Error(), "placeholder") {
				t.Fatalf("Parse error = %v, want an after_final error", err)
			}
		})
	}
	input := base + validReleaseTable + "[[release.after_final]]\nwrite = \"a/b.txt\"\ncontent = \"\"\n"
	if _, err := Parse([]byte(input)); err != nil {
		t.Errorf("a write of empty content: %v", err)
	}
}

func TestTemplateFill(t *testing.T) {
	got := Template("v{version}/{revision}/{version}-{revision}\n").Fill("2026.12.1", "abc")
	if want := "v2026.12.1/abc/2026.12.1-abc\n"; got != want {
		t.Errorf("Fill = %q, want %q", got, want)
	}
	// A filled value that looks like a placeholder is not filled again.
	if got, want := Template("{version}").Fill("{revision}", "x"), "{revision}"; got != want {
		t.Errorf("Fill = %q, want %q", got, want)
	}
}

func TestTemplateRefPattern(t *testing.T) {
	template := Template("rel.+/{revision}/v{version}-$")
	prefix, pattern := template.RefPattern(`2026\.12\.(1|2)`)
	if prefix != "rel.+/" {
		t.Fatalf("literal prefix = %q, want rel.+/", prefix)
	}
	match, err := regexp.Compile(pattern)
	if err != nil {
		t.Fatal(err)
	}
	if got := match.FindStringSubmatch("rel.+/aF09/v2026.12.2-$"); !slices.Equal(got, []string{"rel.+/aF09/v2026.12.2-$", "2"}) {
		t.Errorf("regexp match = %q, want the full branch name and patch 2", got)
	}
	for _, name := range []string{
		"relx/aF09/v2026.12.2-$",
		"rel.+/gx/v2026.12.2-$",
		"rel.+//v2026.12.2-$",
		"rel.+/aF09/v2026.12.3-$",
		"rel.+/aF09/v2026.12.2-",
		"x/rel.+/aF09/v2026.12.2-$",
		"rel.+/aF09/v2026.12.2-$/extra",
	} {
		if match.MatchString(name) {
			t.Errorf("regexp matched %q", name)
		}
	}
}

func TestParseRejectsReleaseKeysDifferingInCase(t *testing.T) {
	base := labelsTable(validLabels...)
	for _, tt := range []struct{ name, old, new, key string }{
		{"scheme", `scheme = "calendar"`, "scheme = \"semver\"\nScheme = \"calendar\"", "release.Scheme"},
		{"cut workflow", `workflow = ".github/workflows/cut.yml"`, "workflow = \"scripts/cut.yml\"\nWorkflow = \".github/workflows/cut.yml\"", "release.cut.Workflow"},
		{"table", `[release.cut]`, "[release.Cut]\nworkflow = \"x\"\n[release.cut]", "release.Cut"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if !strings.Contains(validReleaseTable, tt.old) {
				t.Fatalf("fixture lacks %q", tt.old)
			}
			input := base + strings.Replace(validReleaseTable, tt.old, tt.new, 1)
			for range 50 {
				if _, err := Parse([]byte(input)); err == nil || !strings.Contains(err.Error(), tt.key) {
					t.Fatalf("Parse error = %v, want an error for %s", err, tt.key)
				}
			}
		})
	}
	// Cut inputs are map keys, so names that differ in case are distinct inputs.
	input := base + strings.Replace(validReleaseTable, `{ version = "{version}" }`, `{ version = "{version}", Version = "{revision}" }`, 1)
	cfg, err := Parse([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Release.Cut.Inputs; !reflect.DeepEqual(got, map[string]Template{"version": "{version}", "Version": "{revision}"}) {
		t.Errorf("release.cut.inputs = %v, want both spellings with their respective templates", got)
	}
}

func TestParseReleaseLimitsKeepTheirKeys(t *testing.T) {
	base := labelsTable(validLabels...)
	limits := "cadence = \"3d\"\nsize = 11\nsoak = \"5h\"\napproval_window = \"7h\"\nreplans = 12\n" +
		"admit_priority = 13\nfound_admitted = 14\nfound_filed = 15\npost_cut_admitted = 16\n"
	cfg, err := Parse([]byte(base + strings.Replace(validReleaseTable, "[release.cut]", limits+"[release.cut]", 1)))
	if err != nil {
		t.Fatal(err)
	}
	r := cfg.Release
	if r.Cadence.Duration != 72*time.Hour || r.Size != 11 || r.Soak.Duration != 5*time.Hour ||
		r.ApprovalWindow.Duration != 7*time.Hour || r.Replans != 12 || r.AdmitPriority != 13 ||
		r.FoundAdmitted != 14 || r.FoundFiled != 15 || r.PostCutAdmitted != 16 {
		t.Errorf("release limits = %+v, want each key in its own field", r)
	}
}

func TestParseRejectsReleaseKeyVariants(t *testing.T) {
	base := labelsTable(validLabels...)
	const credential = "\n[[release.credential]]\nworkflow = \".github/workflows/a.yml\"\n"
	reject := []struct{ name, old, new string }{
		// U+017F folds to s under strings.EqualFold, which the decoder uses.
		{"long s spelling", `scheme = "calendar"`, "scheme = \"semver\"\n\"ſcheme\" = \"calendar\""},
		{"dotted inputs in two cases", `inputs = { version = "{version}" }`, "inputs.version = \"{version}\"\nInputs.version = \"{revision}\""},
		{"inputs inline and dotted", `inputs = { version = "{version}" }`, "inputs = { version = \"{version}\" }\nInputs.other = \"{revision}\""},
		{"two keys in one credential", `decide_job = "Decide"`, "decide_job = \"Decide\"" + credential + "Workflow = \"cred.yml\""},
		{"two release tables", `[release.cut]`, "[Release]\n[release.cut]"},
	}
	for _, tt := range reject {
		t.Run(tt.name, func(t *testing.T) {
			if !strings.Contains(validReleaseTable, tt.old) {
				t.Fatalf("fixture lacks %q", tt.old)
			}
			input := base + strings.Replace(validReleaseTable, tt.old, tt.new, 1)
			for range 50 {
				if _, err := Parse([]byte(input)); err == nil {
					t.Fatal("Parse accepted keys the decoder resolves to one field")
				}
			}
		})
	}
	input := base + validReleaseTable + credential + "\n[[release.credential]]\nWorkflow = \".github/workflows/b.yml\"\n"
	const want = "unknown target configuration key release.credential[1].Workflow"
	if _, err := Parse([]byte(input)); err == nil || err.Error() != want {
		t.Fatalf("Parse error = %v, want %q", err, want)
	}
}

func TestParseEnvironmentDevicePaths(t *testing.T) {
	data, err := os.ReadFile("testdata/example.toml")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/etc", "/run/x.sock", "/dev/../etc/passwd", "/dev/seter-absent"} {
		source := strings.Replace(string(data), `"/dev/kvm"`, `"`+path+`"`, 1)
		_, err := Parse([]byte(source))
		if path == "/dev/seter-absent" {
			if err != nil {
				t.Errorf("parse missing device: %v", err)
			}
		} else if err == nil || !strings.Contains(err.Error(), "environment.paths") {
			t.Errorf("parse %q = %v, want configuration error", path, err)
		}
	}
}

// Reject accepting the former label key or an incomplete or ambiguous priority
// configuration, including ambiguous display labels.
func TestParseRejectsInvalidPriority(t *testing.T) {
	base := validBase + "[labels]\n" + strings.Join(validLabels, "\n") + "\n"
	for _, tt := range []struct {
		name, input, want string
	}{
		{"legacy key", "priorities = [\"p0\"]\n" + validPriority, "labels.priorities"},
		{"missing table", "", "priority.field"},
		{"missing field", "[priority]\noptions = [\"p0\"]\n", "priority.field"},
		{"missing options", "[priority]\nfield = \"Priority\"\n", "priority.options"},
		{"empty options", "[priority]\nfield = \"Priority\"\noptions = []\n", "priority.options"},
		{"empty option", "[priority]\nfield = \"Priority\"\noptions = [\"p0\", \"\"]\n", "priority.options"},
		{"repeated option", "[priority]\nfield = \"Priority\"\noptions = [\"p0\", \"P0\"]\n", "priority.options"},
		{"top found work", validPriority + "found_work = \"P0\"\n", "priority.found_work"},
		{"unknown found work", validPriority + "found_work = \"p2\"\n", "priority.found_work"},
		{"empty found work", validPriority + "found_work = \"\"\n", "priority.found_work"},
		{"too few display labels", validPriority + "pull_request_labels = [\"p0\"]\n", "priority.pull_request_labels"},
		{"empty display list", validPriority + "pull_request_labels = []\n", "priority.pull_request_labels"},
		{"too many display labels", validPriority + "pull_request_labels = [\"p0\", \"p1\", \"p2\"]\n", "priority.pull_request_labels"},
		{"overlapping labels", validPriority + "pull_request_labels = [\"BUG\", \"p1\"]\n", "priority.pull_request_labels"},
		{"overlapping user-facing label", "user_facing = [\"P0\"]\n" + validPriority + "pull_request_labels = [\"p0\", \"p1\"]\n", "labels.user_facing"},
		{"hold label", validPriority + "pull_request_labels = [\"" + strings.ToUpper(issues.ActionNeededLabel) + "\", \"p1\"]\n", "priority.pull_request_labels"},
		{
			"gate label",
			validPriority + "pull_request_labels = [\"VMTEST\", \"p1\"]\n" +
				"[gates.ci]\nchecks = [{base = \"*\", name = \"CI\"}]\ntimeout = \"1h\"\nlabel = {name = \"vmtest\", paths = []}\n",
			"gates.ci.label.name",
		},
		{"area label", validPriority + "pull_request_labels = [\"AREA/p0\", \"p1\"]\n", "priority.pull_request_labels"},
		{"repeated display label", validPriority + "pull_request_labels = [\"p0\", \"P0\"]\n", "priority.pull_request_labels"},
		{"empty display label", validPriority + "pull_request_labels = [\"\", \"p1\"]\n", "priority.pull_request_labels"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Parse([]byte(base + tt.input)); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Parse error = %v, want %s", err, tt.want)
			}
		})
	}
}

func TestCloneDoesNotSharePriorityConfiguration(t *testing.T) {
	cfg, err := Parse([]byte(labelsTable(validLabels...)))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Priority.PullRequestLabels = []string{"p0", "p1"}
	clone := cfg.Clone()
	clone.Priority.Options[0] = "changed"
	clone.Priority.PullRequestLabels[0] = "changed"
	if cfg.Priority.Options[0] != "p0" || cfg.Priority.PullRequestLabels[0] != "p0" {
		t.Fatalf("clone changed original priority = %+v", cfg.Priority)
	}
}

func TestSpreadConfig(t *testing.T) {
	base := labelsTable(validLabels...)
	cfg, err := Parse([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Spread != spread.Defaults() || cfg.SpreadPaths().Enabled() {
		t.Fatalf("omitted spread config = %+v, paths = %+v", cfg.Spread, cfg.SpreadPaths())
	}
	for _, fields := range []string{
		"stride = 0",
		"stride = 301",
		"together_percent = 101",
		"repeat_fiels = 4",
		"decision_files = 2",
		"decision_files = 11",
		"gain_count = 1",
		"gain_count = 301",
		"unit_percent = 0",
		"unit_percent = 101",
		"unit_growth = 0",
		"group_count = 1",
		"group_count = 301",
		"group_overlap_percent = 0",
		"group_overlap_percent = 101",
	} {
		if _, err := Parse([]byte(base + "[spread]\n" + fields)); err == nil {
			t.Errorf("accepted invalid spread setting %q", fields)
		}
	}
	cfg, err = Parse([]byte(base + `
[spread]
stride = 3
decision_files = 10
gain_count = 300
unit_percent = 100
unit_growth = 1
group_count = 300
group_overlap_percent = 1
[paths]
code = ["**/*.go"]
tests = ["**/*_test.go"]
documentation = ["docs/**"]
`))
	if err != nil {
		t.Fatal(err)
	}
	want := spread.Defaults()
	want.Stride = 3
	want.DecisionFiles, want.GainCount = 10, 300
	want.UnitPercent, want.UnitGrowth = 100, 1
	want.GroupCount, want.GroupOverlapPercent = 300, 1
	if cfg.Spread != want {
		t.Fatalf("spread settings = %+v, want %+v", cfg.Spread, want)
	}
	paths := cfg.SpreadPaths()
	cfg.Paths["code"][0] = "changed"
	for name, want := range map[string]spread.Class{
		"docs/main_test.go": spread.Tests,
		"docs/main.go":      spread.Docs,
		"main.go":           spread.Code,
		"scripts/check":     spread.Other,
	} {
		if got := paths.Classify(name); got != want {
			t.Errorf("%s classified as %s, want %s", name, got, want)
		}
	}
}
