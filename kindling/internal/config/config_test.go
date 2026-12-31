package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	shared "github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/review/spread"
	roletemplates "github.com/katl-dev/orchestrator/roles"
)

var caps = map[string]agent.Capabilities{
	"claude": {Efforts: []string{"low", "medium", "high"}},
	"codex":  {Efforts: []string{"low", "medium", "high"}},
}

func TestExampleLoads(t *testing.T) {
	c, err := Load("kindling.example.toml", caps)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.GitHub.Trusted, []string{"<your login>"}) {
		t.Errorf("github.trusted = %q, want the example login", c.GitHub.Trusted)
	}
	if c.Instructions[RoleImplementer] == "" || c.Instructions[RoleReviewer] == "" || c.Instructions[RolePlanner] == "" || c.Instructions[RoleInvestigator] == "" {
		t.Error("role instructions not read")
	}
	if c.Instructions[RoleRiskyReviewer] == "" || c.Risk.Label != "risk" || len(c.Risk.Paths) == 0 {
		t.Errorf("want risky reviewer instructions, risk label and risk paths, got risk = %+v", c.Risk)
	}
	// The example equips authoring roles and leaves web tools off for judges.
	for _, role := range roles {
		switch role {
		case RoleImplementer, RoleDesigner, RoleInvestigator, RolePlanner, RoleResolver, RoleFixer:
			if !c.Roles[role].Web {
				t.Errorf("%s has no web tools", role)
			}
		default:
			if c.Roles[role].Web {
				t.Errorf("%s has web tools", role)
			}
		}
	}
	if len(c.Self.Sources) == 0 || len(c.Self.Rebuild) == 0 {
		t.Errorf("example lacks rebuild settings: %+v", c.Self)
	}
	if c.Architecture.MinAdded != 1 || c.Architecture.RerunLines != 700 || c.Architecture.Marker != "Deliberate duplication:" {
		t.Errorf("architectural review defaults = %+v", c.Architecture)
	}
	if c.Spread != spread.Defaults() {
		t.Errorf("spread example = %+v, want %+v", c.Spread, spread.Defaults())
	}
	if !slices.Equal(c.Architecture.Comments, []string{"//"}) {
		t.Errorf("architecture.comments = %q, want the example prefix", c.Architecture.Comments)
	}
	if c.Instructions[RoleScout] == "" || c.Instructions[RoleArchitecture] == "" {
		t.Error("architectural review instructions not read")
	}
	if c.Limits.FiledDrafts != 20 {
		t.Errorf("filed_drafts = %d", c.Limits.FiledDrafts)
	}
	if got, want := (issues.IssueLimits{RescopeAt: c.Limits.RescopeAt, SpendCap: c.Limits.SpendCap}), issues.DefaultIssueLimits(); got != want {
		t.Errorf("issue limits = %+v, want %+v", got, want)
	}
	if c.Merge.Queue {
		t.Error("the example turns on the merge queue")
	}
	if c.Limits.AuthorFollowUps != 3 {
		t.Errorf("author_followups = %d", c.Limits.AuthorFollowUps)
	}
	if got := c.Roles[RoleChecker].Profiles; !slices.Equal(got, []string{"claude/sonnet/low", "codex/sol/low"}) {
		t.Errorf("checker profiles = %v", got)
	}
	if p, ok := c.Price("claude-sonnet-5-5"); !ok || p.Output != 10 {
		t.Errorf("sonnet price = %+v, %v", p, ok)
	}
	for id, want := range map[string]agent.Price{
		"gpt-6.2-astra": {Input: 8, CacheRead: 0.40, CacheWrite: 8, Output: 40},
		"gpt-6.2-sol":   {Input: 2, CacheRead: 0.10, CacheWrite: 2, Output: 10},
		"gpt-6-luna":    {Input: 0.10, CacheRead: 0.01, CacheWrite: 0.10, Output: 0.50},
	} {
		if got, ok := c.Price(id); !ok || got != want {
			t.Errorf("%s price = %+v, found = %t, want %+v", id, got, ok, want)
		}
	}
	if len(c.Commands.Fix) != 1 || len(c.Commands.Fix[0]) != 2 || len(c.Issues.Exclude) != 1 {
		t.Errorf("fix = %q, exclude = %q", c.Commands.Fix, c.Issues.Exclude)
	}
}

func TestReviewerTemplatesPermitNullCosmeticEdits(t *testing.T) {
	c, err := Load("kindling.example.toml", caps)
	if err != nil {
		t.Fatal(err)
	}
	const result = `{
		"summary": "The review found a misleading comment.",
		"findings": [{
			"question": "defect",
			"at": {"path": "main.go", "line": 2},
			"origin": "change",
			"trigger": "ordinary",
			"consequence": "cosmetic",
			"effect": "The comment misstates the default.",
			"on_main": "The comment describes the default.",
			"elsewhere": [],
			"evidence": "The comment names a different mode.",
			"edit": null,
			"title": "Clarify the default",
			"done_when": "The comment names the default mode.",
			"carries": null
		}],
		"open_decision": null
	}`
	for _, role := range []string{RoleReviewer, RoleRiskyReviewer} {
		template := c.Templates[role]
		if template == nil {
			t.Errorf("no template for %s", role)
			continue
		}
		if err := template.Validate([]byte(result), roletemplates.Context{}); err != nil {
			t.Errorf("%s rejected a null cosmetic edit: %v", role, err)
		}
	}
}

// Older files and partially specified tables inherit every omitted setting.
// Explicit invalid values must not be replaced with defaults.
func TestSpreadConfiguration(t *testing.T) {
	start := strings.Index(example, "[spread]")
	end := strings.Index(example, "[limits]")
	for _, tt := range []struct {
		name, table string
		repeat      int
		wantError   string
	}{
		{"old file", "", 4, ""},
		{"partial", "[spread]\nrepeat_files = 7\n\n", 7, ""},
		{"explicit zero", "[spread]\nrepeat_files = 0\n\n", 0, "spread.repeat_files"},
		{"window too small", "[spread]\nwindow = 1\n\n", 0, "spread.window"},
		{"stride too large", "[spread]\nstride = 301\n\n", 0, "spread.stride"},
		{"support too large", "[spread]\ntogether_count = 301\n\n", 0, "spread.together_count"},
		{"share too large", "[spread]\nhot_percent = 101\n\n", 0, "spread.hot_percent"},
		{"decision files too few", "[spread]\ndecision_files = 2\n\n", 0, "spread.decision_files"},
		{"gain count too large", "[spread]\ngain_count = 301\n\n", 0, "spread.gain_count"},
		{"unit share too large", "[spread]\nunit_percent = 101\n\n", 0, "spread.unit_percent"},
		{"zero unit growth", "[spread]\nunit_growth = 0\n\n", 0, "spread.unit_growth"},
		{"group count too low", "[spread]\ngroup_count = 1\n\n", 0, "spread.group_count"},
		{"zero overlap", "[spread]\ngroup_overlap_percent = 0\n\n", 0, "spread.group_overlap_percent"},
		{"fractional", "[spread]\nrepeat_files = 4.5\n\n", 0, "repeat_files"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "kindling.toml")
			if err := os.WriteFile(path, []byte(example[:start]+tt.table+example[end:]), 0o600); err != nil {
				t.Fatal(err)
			}
			c, err := Load(path, caps)
			if tt.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantError) {
					t.Fatalf("load error = %v, want %s", err, tt.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := spread.Defaults()
			want.RepeatFiles = tt.repeat
			if c.Spread != want || len(c.Warnings) != 0 {
				t.Fatalf("spread = %+v, warnings %q, want %+v", c.Spread, c.Warnings, want)
			}
			for path, class := range map[string]spread.Class{
				"x.go":           spread.Code,
				"docs/x.go":      spread.Docs,
				"docs/x_test.go": spread.Tests,
				"README.md":      spread.Docs,
				"x.toml":         spread.Other,
			} {
				if got := c.Architecture.Classify(path); got != class {
					t.Errorf("class of %q = %s, want %s", path, got, class)
				}
			}
		})
	}
}

// A file written before issue limits existed, and a partial risk override,
// both retain the shared defaults for omitted amounts.
func TestIssueSpendConfiguration(t *testing.T) {
	defaults := issues.DefaultIssueLimits()
	for _, partial := range []bool{false, true} {
		text := strings.Replace(example, "rescope_at = { ordinary = 5, risky = 10 }", "", 1)
		text = strings.Replace(text, "spend_cap = { ordinary = 20, risky = 40 }", "", 1)
		want := defaults
		if partial {
			text = strings.Replace(text, "[limits]", "[limits]\nrescope_at = { risky = 12 }\nspend_cap = { ordinary = 0 }", 1)
			want.RescopeAt.Risky, want.SpendCap.Ordinary = 12, 0
		}
		path := filepath.Join(t.TempDir(), "kindling.toml")
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Load(path, caps)
		if err != nil {
			t.Fatal(err)
		}
		if got := (issues.IssueLimits{RescopeAt: c.Limits.RescopeAt, SpendCap: c.Limits.SpendCap}); got != want {
			t.Fatalf("partial %t: issue limits = %+v, want %+v", partial, got, want)
		}
	}
}

// A file written for another build must still start this one. Reject refusing
// it, hiding what is ignored, filling in a role without its web access and
// paths, turning on a role that is off when left out, and replacing a role or a
// model the operator did configure.
func TestLoadsFileOfAnotherBuild(t *testing.T) {
	const reviewer = "[roles.reviewer]\nprofiles = [\"claude/mine/low\"]\n"
	file := strings.NewReplacer(
		"[limits]\n", "[limits]\nretired_limit = 3\n",
		"[roles.risky-change-reviewer]\n", "[roles.retired]\nprofiles = [\"claude/gone/low\"]\n",
	).Replace(example[:strings.Index(example, "[models.")]) +
		"[models.\"claude/mine\"]\nid = \"mine\"\nfamily = \"anthropic\"\nprice = { input = 1 }\n" +
		"[models.\"claude/sonnet\"]\nid = \"my-sonnet\"\nfamily = \"anthropic\"\nprice = { input = 1 }\n" +
		"[roles.retired]\nprofiles = [\"claude/gone/low\"]\n" + reviewer
	load := func(t *testing.T, file string) *Config {
		t.Helper()
		path := filepath.Join(t.TempDir(), "kindling.toml")
		if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Load(path, caps)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	want, err := Load("kindling.example.toml", caps)
	if err != nil {
		t.Fatal(err)
	}

	c := load(t, file)

	for _, role := range roles {
		got, ok := c.Roles[role]
		switch {
		case slices.Contains(optionalRoles, role):
			if ok {
				t.Errorf("%s runs without being configured", role)
			}
		case role == RoleReviewer:
			if !slices.Equal(got.Profiles, []string{"claude/mine/low"}) {
				t.Errorf("reviewer profiles = %q, want the file's", got.Profiles)
			}
		case !reflect.DeepEqual(got, want.Roles[role]):
			t.Errorf("%s = %+v, want the example's %+v", role, got, want.Roles[role])
		case c.Instructions[role] == "":
			t.Errorf("%s has no instructions", role)
		}
	}
	if got := c.Models["claude/sonnet"].ID; got != "my-sonnet" {
		t.Errorf("claude/sonnet = %q, want the file's model", got)
	}
	if _, ok := c.Roles["retired"]; ok {
		t.Error("a role this build lacks is still configured")
	}
	if got := strings.Join(c.Warnings, "\n"); len(c.Warnings) != 2 || !strings.Contains(got, "limits.retired_limit") || !strings.Contains(got, "role retired") {
		t.Errorf("warnings = %q, want one for the setting and one for the role", c.Warnings)
	}
	if len(want.Warnings) != 0 {
		t.Errorf("the example warns: %q", want.Warnings)
	}

	// A harness without a sign-in cannot run a default, but another can.
	t.Run("one harness", func(t *testing.T) {
		file := strings.Replace(file, "[harnesses.codex]\nauth = \"~/.codex\"\n", "", 1)
		file += "[roles.architecture]\nprofiles = [\"claude/mine/low\", \"claude/other/low\"]\n" +
			"[models.\"claude/other\"]\nid = \"other\"\nfamily = \"other\"\nprice = { input = 1 }\n"
		if got := load(t, file).Roles[RoleChecker].Profiles; !slices.Equal(got, []string{"claude/sonnet/low"}) {
			t.Errorf("checker profiles = %q, want only the configured harness's", got)
		}
	})
}

// Reject refusing a configuration that still uses the former priority key.
func TestLegacyPriorityLabelsWarnButLoad(t *testing.T) {
	file := strings.Replace(example, "[issues]\n", "[issues]\npriority_labels = [\"priority/p0\"]\n", 1)
	path := filepath.Join(t.TempDir(), "kindling.toml")
	if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path, caps)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Warnings) != 1 || !strings.Contains(c.Warnings[0], "issues.priority_labels") {
		t.Errorf("warnings = %q, want one for issues.priority_labels", c.Warnings)
	}
}

// Reject treating a relative key path as relative to the working directory,
// or checking only the spelling of a symlink that points into state_dir.
func TestAppKeyLocation(t *testing.T) {
	example, err := os.ReadFile("kindling.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "inside.pem"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(state, "inside.pem"), filepath.Join(dir, "alias.pem")); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(filepath.Join(dir, "roles"), os.DirFS("../../roles")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "kindling.toml")
	for _, key := range []string{"app.pem", "alias.pem"} {
		content := strings.NewReplacer(
			`state_dir = "~/.local/share/kindling"`, `state_dir = "`+state+`"`,
			`private_key = "~/.config/kindling/app.pem"`, `private_key = "`+key+`"`,
		).Replace(string(example))
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path, caps)
		if key == "alias.pem" {
			if err == nil || !strings.Contains(err.Error(), "github.private_key must be outside state_dir") {
				t.Fatalf("Load with symlink into state_dir = %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if want := filepath.Join(dir, key); cfg.GitHub.PrivateKey != want {
			t.Errorf("resolved key = %q, want %q", cfg.GitHub.PrivateKey, want)
		}
	}
}

// A config without the key must preserve direct merges. An explicit true
// must reach the controller through the same loader used for reloads.
func TestMergeQueueSetting(t *testing.T) {
	example, err := os.ReadFile("kindling.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.CopyFS(filepath.Join(dir, "roles"), os.DirFS("../../roles")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "kindling.toml")
	for _, tt := range []struct {
		name, setting string
		want          bool
	}{
		{"omitted", "", false},
		{"enabled", "queue = true", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			contents := strings.Replace(string(example), "queue = false", tt.setting, 1)
			if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
				t.Fatal(err)
			}
			c, err := Load(path, caps)
			if err != nil {
				t.Fatal(err)
			}
			if c.Merge.Queue != tt.want {
				t.Errorf("merge.queue = %t, want %t", c.Merge.Queue, tt.want)
			}
		})
	}
}

func TestReferenceCheckouts(t *testing.T) {
	example, err := os.ReadFile("kindling.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	root, home := t.TempDir(), t.TempDir()
	dir := filepath.Join(root, "config")
	if err := os.CopyFS(filepath.Join(dir, "roles"), os.DirFS("../../roles")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Chdir(root)

	load := func(entries string) (*Config, error) {
		t.Helper()
		path := filepath.Join("config", "kindling.toml")
		if err := os.WriteFile(path, []byte(string(example)+"\n[references]\n"+entries), 0o644); err != nil {
			t.Fatal(err)
		}
		return Load(path, caps)
	}

	// Both sources must be absolute for the sandbox, even when kindling
	// starts with a relative config filename.
	c, err := load("relative = \"roles\"\nhome = \"~/\"\n")
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"relative": filepath.Join(dir, "roles"), "home": home} {
		if got := c.References[name]; got != want {
			t.Errorf("references.%s = %q, want %q", name, got, want)
		}
	}

	// Reject sources that would fail only at bind time and names that do
	// not identify a single child of /references.
	for _, tt := range []struct {
		name, entry, setting string
	}{
		{"missing directory", `katl = "missing"`, `references."katl"`},
		{"regular file", `katl = "kindling.toml"`, `references."katl"`},
		{"empty path", `katl = ""`, `references."katl"`},
		{"empty name", `"" = "roles"`, `references.""`},
		{"dot name", `"." = "roles"`, `references."."`},
		{"parent name", `".." = "roles"`, `references.".."`},
		{"nested name", `"a/b" = "roles"`, `references."a/b"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := load(tt.entry); err == nil || !strings.Contains(err.Error(), tt.setting) {
				t.Errorf("Load error = %v, want an error naming %s", err, tt.setting)
			}
		})
	}
}

// A deliberately free model has a configured price and must load as such.
func TestExplicitZeroPriceLoads(t *testing.T) {
	example, err := os.ReadFile("kindling.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.CopyFS(filepath.Join(dir, "roles"), os.DirFS("../../roles")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "kindling.toml")
	example = append(example, []byte("\n[models.\"codex/free\"]\nid = \"free\"\nfamily = \"openai\"\nprice = { input = 0 }\n")...)
	if err := os.WriteFile(path, example, 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path, caps)
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := c.Price("free"); !ok || p != (agent.Price{}) {
		t.Errorf("free price = %+v, found = %t, want a configured zero price", p, ok)
	}
}

func TestInvalidModelPrice(t *testing.T) {
	example, err := os.ReadFile("kindling.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.CopyFS(filepath.Join(dir, "roles"), os.DirFS("../../roles")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "kindling.toml")
	for _, tt := range []struct {
		name, price, field string
	}{
		{"negative input", "input = -1", "input"},
		{"negative output", "output = -1", "output"},
		{"negative cache read", "cache_read = -1", "cache_read"},
		{"negative cache write", "cache_write = -1", "cache_write"},
		{"nan input", "input = nan", "input"},
		{"mixed rates", "input = 1, output = -1", "output"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			contents := string(example) + "\n[models.\"codex/neg\"]\nid = \"neg\"\nfamily = \"openai\"\nprice = { " + tt.price + " }\n"
			if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
				t.Fatal(err)
			}
			want := "model codex/neg: price." + tt.field
			if _, err := Load(path, caps); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("Load error = %v, want an error naming %s", err, want)
			}
		})
	}
}

// Reject treating an omitted threshold as zero or replacing an explicit zero
// with the default.
func TestArchitectureRerunLines(t *testing.T) {
	example, err := os.ReadFile("kindling.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name    string
		setting string
		want    int
	}{
		{"omitted", "", 700},
		{"zero", "rerun_lines = 0", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.CopyFS(filepath.Join(dir, "roles"), os.DirFS("../../roles")); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "kindling.toml")
			if err := os.WriteFile(path, []byte(strings.Replace(string(example), "rerun_lines = 700", tt.setting, 1)), 0o644); err != nil {
				t.Fatal(err)
			}
			c, err := Load(path, caps)
			if err != nil {
				t.Fatal(err)
			}
			if got := c.Architecture.RerunLines; got != tt.want {
				t.Errorf("rerun_lines = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestValidateSettings(t *testing.T) {
	example, err := os.ReadFile("kindling.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, old, new, want string
	}{
		{"zero ordinary ceiling", "rescope_at = { ordinary = 5, risky = 10 }", "rescope_at = { ordinary = 0 }", "limits.rescope_at.ordinary"},
		{"negative risky cap", "spend_cap = { ordinary = 20, risky = 40 }", "spend_cap = { risky = -1 }", "limits.spend_cap.risky"},
		{"nan risky ceiling", "rescope_at = { ordinary = 5, risky = 10 }", "rescope_at = { risky = nan }", "limits.rescope_at.risky"},
		{"omitted trusted logins", `trusted = ["<your login>"]`, "", "github.trusted"},
		{"empty trusted logins", `trusted = ["<your login>"]`, `trusted = []`, "github.trusted"},
		{"blank trusted login", `trusted = ["<your login>"]`, `trusted = ["a", " "]`, "github.trusted"},
		{"legacy maintainer", "[github]", "[github]\nmaintainer = \"a\"", "github.maintainer and issues.authors were replaced by github.trusted"},
		{"legacy authors", "[issues]", "[issues]\nauthors = [\"b\"]", "github.maintainer and issues.authors were replaced by github.trusted"},
		{"omitted App ID", "app_id = 123456", "", "github.app_id"},
		{"missing issue status", "[issues]", "[issue_status]\nwaiting = \"Todo\"\nin_progress = \"Doing\"\n[issues]", "issue_status.in_review"},
		{"omitted App key", `private_key = "~/.config/kindling/app.pem"`, "", "github.private_key is required"},
		{"key under state dir", `private_key = "~/.config/kindling/app.pem"`, `private_key = "~/.local/share/kindling/app.pem"`, "github.private_key must be outside state_dir"},
		{"reviewer web", "[roles.reviewer]", "[roles.reviewer]\nweb = true", "roles.reviewer.web: a role that judges a change has no web tools"},
		{"checker web", "[roles.checker]", "[roles.checker]\nweb = true", "roles.checker.web: a role that judges a change has no web tools"},
		{"rechecker web", "[roles.rechecker]", "[roles.rechecker]\nweb = true", "roles.rechecker.web: a role that judges a change has no web tools"},
		{"triager web", "[roles.triager]", "[roles.triager]\nweb = true", "roles.triager.web: a role that judges a change has no web tools"},
		{"diagnoser web", "[roles.diagnoser]", "[roles.diagnoser]\nweb = true", "roles.diagnoser.web: a role that judges a change has no web tools"},
		{"update without sources", "\nsources = [", "\n# sources = [", "self.update needs self.sources"},
		{"update with a pinned harness", "[harnesses.claude]\n", "[harnesses.claude]\nversion = \"1.0.0\"\n", "[harnesses.claude] leave out version"},
		{"update with instructions of its own", "[roles.planner]\n", "[roles.planner]\ninstructions = \"roles/planner.md\"\n", "[roles.planner] leave out instructions"},
		{"one diagnoser family", "[roles.diagnoser]\nprofiles = [\"claude/opus/high\", \"codex/sol/high\"]", "[roles.diagnoser]\nprofiles = [\"claude/opus/high\"]", `role "diagnoser"`},
		{"scout web", "[roles.scout]", "[roles.scout]\nweb = true", "roles.scout.web: a role that judges a change has no web tools"},
		{"architecture web", "[roles.architecture]", "[roles.architecture]\nweb = true", "roles.architecture.web: a role that judges a change has no web tools"},
		{"one architecture family", "independently of the author.\nprofiles = [\"claude/opus/medium\", \"codex/sol/medium\"]", "independently of the author.\nprofiles = [\"claude/opus/medium\"]", `role "architecture"`},
		{"no code paths", `code = ["**/*.go"]`, "code = []", "architecture requires code patterns"},
		{"negative rerun size", "rerun_lines = 700", "rerun_lines = -1", "architecture.rerun_lines"},
		{"malformed docs glob", `docs = ["docs/**", "**/*.md"]`, `docs = ["docs/["]`, "architecture.docs"},
		{"omitted comment prefixes", `comments = ["//"]`, "", ""},
		{"blank comment prefix", `comments = ["//"]`, `comments = ["//", " \t"]`, "architecture requires nonblank comment prefixes"},
		{"negative reloads", "reloads = 2", "reloads = -1", "limits.reloads must not be negative"},
		{"zero handover timeout", "handover_timeout = \"5m\"", "handover_timeout = \"0s\"", "limits.handover_timeout must be positive"},
		{"no drafts allowed", "filed_drafts = 20", "filed_drafts = 0", "every count in limits must be positive"},
		{"negative follow-ups", "author_followups = 3", "author_followups = -1", "author_followups must not be negative"},
		{"negative open pull request cap", "open_prs = 0", "open_prs = -1", "open_prs must not be negative"},
		{"negative planning limit", "planned_ahead = 0", "planned_ahead = -1", "planned_ahead must not be negative"},
		{"unknown effort", `"claude/opus/medium", "codex/sol/medium"]`, `"claude/sonnet/turbo"]`, `does not support effort "turbo"`},
		{"unknown model alias", `"claude/opus/medium", "codex/sol/medium"]`, `"claude/sonata/low"]`, `no model "claude/sonata"`},
		{"unknown harness", `"claude/opus/medium", "codex/sol/medium"]`, `"gemini/pro/low"]`, `unknown harness "gemini"`},
		{"one reviewer family", `["claude/opus/medium", "codex/astra/medium"]`, `["claude/opus/medium", "claude/sonnet/low"]`, ""},
		{"empty reviewer list", `["claude/opus/medium", "codex/astra/medium"]`, "[]", "role reviewer needs at least one profile"},
		{
			"one risky reviewer family",
			`["claude/fable/medium", "codex/astra/high"]`,
			`["claude/fable/medium", "claude/opus/medium"]`,
			"",
		},
		{"risk path excludes files", "[risk]\npaths = [", "[risk]\npaths = [\":(exclude)x\", ", "risk.paths"},
		{"source path excludes files", `sources = ["kindling/",`, `sources = [":(exclude)x",`, "self.sources"},
		{"one id with two families", `id = "gpt-6.2-astra"`, `id = "claude-opus-5-5"`, "share the id"},
		{
			"blank family",
			"id = \"gpt-6.2-astra\"\nfamily = \"openai\"",
			"id = \"gpt-6.2-astra\"\nfamily = \" \"",
			`role design-reviewer: profile codex/astra/medium: model "gpt-6.2-astra" has no family`,
		},
		{
			"empty rechecker list",
			"profiles = [\"claude/sonnet/low\", \"codex/sol/low\"]\n\n[roles.designer]",
			"profiles = []\n\n[roles.designer]",
			"role rechecker needs at least one profile",
		},
		// The fixer binds the same list, so the match starts at the rechecker's
		// list and includes the next role header.
		{
			"one rechecker family",
			"profiles = [\"claude/sonnet/low\", \"codex/sol/low\"]\n\n[roles.designer]",
			"profiles = [\"claude/sonnet/low\", \"claude/haiku/low\"]\n\n[roles.designer]",
			"",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !strings.Contains(string(example), tt.old) {
				t.Fatalf("example no longer contains %q", tt.old)
			}
			dir := t.TempDir()
			if err := os.CopyFS(filepath.Join(dir, "roles"), os.DirFS("../../roles")); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "kindling.toml")
			if err := os.WriteFile(path, []byte(strings.Replace(string(example), tt.old, tt.new, 1)), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := Load(path, caps)
			if tt.want == "" {
				if err != nil {
					t.Errorf("configuration should load: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want one mentioning %q", err, tt.want)
			}
		})
	}
}

// The example binds each role kindling runs as the committed role
// configuration does.
func TestExampleMatchesCommittedRoles(t *testing.T) {
	c, err := Load("kindling.example.toml", caps)
	if err != nil {
		t.Fatal(err)
	}
	committed, err := shared.LoadConfig("../../../agent/roles.toml", map[string]shared.Capabilities{
		"claude": {Efforts: caps["claude"].Efforts},
		"codex":  {Efforts: caps["codex"].Efforts},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range roles {
		// agent/roles.toml holds the roles of docs/design/roles.md, which has no
		// diagnoser and no risk judge.
		// Kindling supplies the design reviewer and Requirement judge profiles.
		if role == RoleDesignReviewer || role == RoleRequirementJudge || slices.Contains(optionalRoles, role) {
			continue
		}
		var want []string
		for _, p := range committed.Roles[role] {
			want = append(want, p.String())
		}
		if got := c.Roles[role].Profiles; !slices.Equal(got, want) {
			t.Errorf("%s = %q, want %q", role, got, want)
		}
	}
}

// The design reviewer must not receive the code review criteria.
func TestDesignReviewerInstructions(t *testing.T) {
	c, err := Load("kindling.example.toml", caps)
	if err != nil {
		t.Fatal(err)
	}
	instructions := c.Instructions[RoleDesignReviewer]
	for _, want := range []string{"## Design criteria", "every question and Done-when", "the north star", "each point it\n   leaves undecided", "## Later rounds", "## Follow-ups"} {
		if !strings.Contains(instructions, want) {
			t.Errorf("design reviewer instructions missing %q", want)
		}
	}
	for _, unwanted := range []string{"## What to look for", "## Scope"} {
		if strings.Contains(instructions, unwanted) {
			t.Errorf("design reviewer instructions contain %q", unwanted)
		}
	}
}

// While the maintainer merges kindling's changes, kindling's own paths and the
// role templates' cannot be configured away; when they do not, no path is
// kindling's.

func TestSelfPaths(t *testing.T) {
	example, err := os.ReadFile("kindling.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	load := func(self string) (*Config, error) {
		dir := t.TempDir()
		if err := os.CopyFS(filepath.Join(dir, "roles"), os.DirFS("../../roles")); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "kindling.toml")
		const configured = "maintainer_merges = true\npaths = [\"kindling/\", \"roles/\"]\n"
		if !strings.Contains(string(example), configured) {
			t.Fatalf("example lacks %q", configured)
		}
		if err := os.WriteFile(path, []byte(strings.Replace(string(example), configured, self, 1)), 0o644); err != nil {
			t.Fatal(err)
		}
		return Load(path, caps)
	}

	for _, self := range []string{"", "paths = []", `paths = ["issues/"]`, "maintainer_merges = true"} {
		c, err := load(self)
		if err != nil {
			t.Fatal(err)
		}
		if !c.Self.MaintainerMerges || !slices.Contains(c.Self.Paths, "kindling/") || !slices.Contains(c.Self.Paths, "roles/") {
			t.Errorf("%q: self = %+v", self, c.Self)
		}
	}

	c, err := load("maintainer_merges = false")
	if err != nil {
		t.Fatal(err)
	}
	if c.Self.MaintainerMerges || len(c.Self.Paths) != 0 {
		t.Errorf("maintainer_merges = false: self = %+v", c.Self)
	}

	// A misspelling must not turn the maintainer's approval off, nor go unseen.
	c, err = load("maintainer_merge = false")
	if err != nil {
		t.Fatal(err)
	}
	if !c.Self.MaintainerMerges || len(c.Warnings) != 1 || !strings.Contains(c.Warnings[0], "self.maintainer_merge") {
		t.Errorf("misspelt key: maintainer_merges = %v, warnings = %q", c.Self.MaintainerMerges, c.Warnings)
	}

	for _, self := range []string{`paths = [":(exclude)kindling"]`, `paths = [""]`, "maintainer_merges = false\npaths = [\"kindling/\"]"} {
		if _, err := load(self); err == nil {
			t.Errorf("%q accepted", self)
		}
	}
}

// Reject scratch configuration that cannot provide the named, scoped token.
func TestScratchConfiguration(t *testing.T) {
	example, err := os.ReadFile("kindling.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.CopyFS(filepath.Join(dir, "roles"), os.DirFS("../../roles")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "alice.token"), []byte("test"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, settings, problem string
	}{
		{"no repository", "tokens = { alice = \"alice.token\" }", "scratch.repo is required"},
		{"invalid name", "repo = \"owner/scratch\"\ntokens = { \"A b\" = \"alice.token\" }", "invalid account name"},
		{"missing file", "repo = \"owner/scratch\"\ntokens = { alice = \"missing.token\" }", "missing.token"},
		{"valid", "repo = \"owner/scratch\"\ntokens = { alice = \"alice.token\" }", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(dir, "kindling.toml")
			if err := os.WriteFile(file, []byte(string(example)+"\n[scratch]\n"+tc.settings+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(file, caps)
			if tc.problem != "" {
				if err == nil || !strings.Contains(err.Error(), tc.problem) {
					t.Fatalf("Load error = %v, want %q", err, tc.problem)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Scratch.Tokens["alice"]; got != filepath.Join(dir, "alice.token") {
				t.Errorf("token path = %q, want it resolved relative to the configuration", got)
			}
		})
	}
}

// A templated role sends the schema its template derives and instructions that
// begin with the template's text, then kindling's supplement. Wrong
// implementations: supplement first, the sandbox rendering that names /out,
// and a role left on a schema of its own.
func TestTemplatedRolesRunOnTheirTemplates(t *testing.T) {
	c, err := Load("kindling.example.toml", caps)
	if err != nil {
		t.Fatal(err)
	}
	for role, name := range map[string]string{
		RoleImplementer:      "implementer",
		RoleReviewer:         "reviewer",
		RoleDesignReviewer:   "reviewer",
		RoleRiskyReviewer:    "reviewer",
		RoleChecker:          "checker",
		RoleRequirementJudge: "requirement-judge",
	} {
		tmpl := c.Templates[role]
		if tmpl == nil || tmpl.Role != name || len(tmpl.Schema()) == 0 {
			t.Fatalf("%s did not load the %s template with a schema", role, name)
		}
		prefix := tmpl.CommonBody + "\n\n" + tmpl.Body + "\n\n"
		got := c.Instructions[role]
		if !strings.HasPrefix(got, prefix) || len(got) == len(prefix) {
			t.Errorf("%s instructions do not begin with the template and continue with a supplement", role)
		}
		if strings.Contains(got, "/out") {
			t.Errorf("%s instructions name a folder kindling does not mount", role)
		}
		if role == RoleImplementer && !strings.Contains(got, "Always return null for the top-level workflow property and never return status workflow") {
			t.Error("implementer instructions must explain Kindling's workflow response contract")
		}
	}
}

// Reject mounting a sign-in or the configuration as a file, which hides a
// replacement by rename, and giving write access to what is only read.
func TestHostPaths(t *testing.T) {
	dir := t.TempDir()
	for _, sub := range []string{"claude", "codex", "etc"} {
		if err := os.Mkdir(filepath.Join(dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	signIn := filepath.Join(dir, "claude", "credentials.json")
	if err := os.WriteFile(signIn, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Config{
		Path:       filepath.Join(dir, "etc", "kindling.toml"),
		StateDir:   filepath.Join(dir, "state"),
		GitHub:     GitHub{PrivateKey: filepath.Join(dir, "app.pem")},
		References: map[string]string{"katl": filepath.Join(dir, "katl")},
		Scratch:    Scratch{Tokens: map[string]string{"one": filepath.Join(dir, "one.token")}},
		Harnesses: map[string]Harness{
			"claude": {Auth: signIn},
			"codex":  {Auth: filepath.Join(dir, "codex")},
			"unused": {Auth: filepath.Join(dir, "missing")},
		},
		Roles: map[string]RoleSpec{RolePlanner: {Profiles: []string{"claude/opus/medium", "codex/sol/medium"}}},
	}

	write, read, err := c.HostPaths()
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{filepath.Join(dir, "claude"), filepath.Join(dir, "codex"), filepath.Join(dir, "state")}; !slices.Equal(write, want) {
		t.Errorf("write = %q, want %q", write, want)
	}
	if want := []string{filepath.Join(dir, "app.pem"), filepath.Join(dir, "etc"), filepath.Join(dir, "katl"), filepath.Join(dir, "one.token")}; !slices.Equal(read, want) {
		t.Errorf("read = %q, want %q", read, want)
	}
}

// Reject preservation instructions present only in a source file or only in
// the ordinary reviewer's resolved instructions.
func TestMovePreservationInstructions(t *testing.T) {
	c, err := Load("kindling.example.toml", caps)
	if err != nil {
		t.Fatal(err)
	}
	for role, phrases := range map[string][]string{
		RoleDesigner:      {"separate behaviour-preserving implementation", "affected callers", "observable contracts", "regression cases"},
		RoleReviewer:      {"old and new callers", "regression tests", "gate evidence", "done_when"},
		RoleRiskyReviewer: {"old and new callers", "regression tests", "gate evidence", "done_when"},
	} {
		for _, phrase := range phrases {
			if !strings.Contains(c.Instructions[role], phrase) {
				t.Errorf("%s misses %q", role, phrase)
			}
		}
	}
}

// Reject a split rule missing from either set of instructions, a size prompt
// without its limit, or a designer rule that still requires a dependant.
func TestExpectedSizeSplitInstructions(t *testing.T) {
	c, err := Load("kindling.example.toml", caps)
	if err != nil {
		t.Fatal(err)
	}
	const prompt = "An estimate of about 600 changed lines or more, counting additions and deletions across code, tests and documentation, prompts the split test."
	const limit = "Size alone never decides a split."
	for _, role := range []string{RolePlanner, RoleDesigner} {
		template, err := roletemplates.Load(role)
		if err != nil {
			t.Fatal(err)
		}
		for source, instructions := range map[string]string{
			"kindling": c.Instructions[role],
			"shared":   template.Body,
		} {
			t.Run(source+"/"+role, func(t *testing.T) {
				body := strings.Join(strings.Fields(instructions), " ")
				for _, sentence := range []string{prompt, limit} {
					if !strings.Contains(body, sentence) {
						t.Errorf("missing rule sentence %q", sentence)
					}
				}
				if role == RoleDesigner && !strings.Contains(body, "draft ordered tasks linked with `after`, even if nothing else waits on it") {
					t.Error("missing the instruction to separate an independent part without a dependant")
				}
				if source == "kindling" && role == RoleDesigner && strings.Contains(body, "if nothing waits on it or") {
					t.Error("still requires a dependant to separate an independent part")
				}
			})
		}
	}
}

// Reject a default judge profile order that drifts from the configured Designer.
func TestRequirementJudgeInheritsDesignerProfiles(t *testing.T) {
	c, err := Load("kindling.example.toml", caps)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.Roles[RoleRequirementJudge].Profiles, c.Roles[RoleDesigner].Profiles) {
		t.Fatal("example judge profiles differ from the Designer's")
	}
	delete(c.Roles, RoleRequirementJudge)
	designer := c.Roles[RoleDesigner]
	designer.Profiles = slices.Clone(designer.Profiles)
	slices.Reverse(designer.Profiles)
	c.Roles[RoleDesigner] = designer
	if err := c.addMissingRoles(); err != nil {
		t.Fatal(err)
	}
	judge := c.Roles[RoleRequirementJudge]
	if !slices.Equal(judge.Profiles, designer.Profiles) || judge.Web {
		t.Fatalf("default judge configuration = %+v", judge)
	}
}
