package agent_test

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/claude"
	"github.com/katl-dev/orchestrator/agent/codex"
)

const agentConfig = `
[models]
"runtime/preferred" = "model.v1"
"runtime/fallback" = "model.v2"

[prices]
"model.v1" = { input = 2, output = 8, cache_read = 0.5, cache_write = 3, cache_write_long = 4 }
"model.v2" = { input = 0 }

[families]
"model.v1" = "first"
"model.v2" = "first"

[roles.implementer]
profiles = ["runtime/preferred/high", "runtime/fallback/low"]
`

func TestLoadConfig(t *testing.T) {
	config, err := loadAgentConfig(t, agentConfig)
	if err != nil {
		t.Fatal(err)
	}

	want := []agent.Profile{
		{Harness: "runtime", Model: "preferred", Effort: "high"},
		{Harness: "runtime", Model: "fallback", Effort: "low"},
	}
	if got := config.Roles["implementer"]; !slices.Equal(got, want) {
		t.Errorf("implementer profiles = %v, want %v", got, want)
	}
	if got := config.Models["runtime/preferred"]; got != "model.v1" {
		t.Errorf("preferred model ID = %q, want model.v1", got)
	}
	wantPrice := agent.Price{Input: 2, Output: 8, CacheRead: 0.5, CacheWrite: 3, CacheWriteLong: 4}
	if got := config.Prices["model.v1"]; got != wantPrice {
		t.Errorf("model.v1 price = %+v, want %+v", got, wantPrice)
	}
}

func TestLoadConfigRejectsInvalidFallback(t *testing.T) {
	const fallback = "runtime/fallback/low"
	for _, tc := range []struct {
		name, from, to, profile, reason string
	}{
		{"unknown harness", fallback, "unregistered/fallback/low", "unregistered/fallback/low", "unknown harness"},
		{"unknown alias", fallback, "runtime/missing/low", "runtime/missing/low", "no ID"},
		{"empty ID", `"runtime/fallback" = "model.v2"`, `"runtime/fallback" = ""`, fallback, "no ID"},
		{"missing price", `"model.v2" = { input = 0 }`, "", fallback, "no price"},
		{"empty price", `"model.v2" = { input = 0 }`, `"model.v2" = {}`, fallback, "no price"},
		{"unsupported effort", fallback, "runtime/fallback/medium", "runtime/fallback/medium", "unsupported effort"},
		{"missing family", `"model.v2" = "first"`, "", fallback, "no family"},
		{"blank family", `"model.v2" = "first"`, `"model.v2" = " "`, fallback, "no family"},
		{"malformed profile", fallback, "runtime/fallback", "runtime/fallback", "want harness/model/effort"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := strings.Replace(agentConfig, tc.from, tc.to, 1)
			config, err := loadAgentConfig(t, source)
			if config != nil || err == nil {
				t.Fatalf("got config %v and error %v, want startup error", config, err)
			}
			for _, want := range []string{"implementer", tc.profile, tc.reason} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
		})
	}
}

func TestLoadConfigRequiresLongCacheWriteRate(t *testing.T) {
	for _, tc := range []struct{ name, source, model string }{
		{"referenced", strings.Replace(agentConfig, ", cache_write_long = 4", "", 1), "model.v1"},
		{"unreferenced", strings.Replace(agentConfig, "[prices]", "[prices]\n\"model.spare\" = { cache_write = 0 }", 1), "model.spare"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config, err := loadAgentConfig(t, tc.source)
			if config != nil || err == nil {
				t.Fatalf("got config %v and error %v, want startup error", config, err)
			}
			for _, want := range []string{tc.model, "cache_write_long"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
		})
	}
}

// Independence is judged by declared family, not by harness or model ID, and
// only for the roles the rule covers.
func TestLoadConfigIndependence(t *testing.T) {
	const source = `
[models]
"one/a" = "id.a"
"one/b" = "id.b"
"two/c" = "id.c"

[prices]
"id.a" = { input = 1 }
"id.b" = { input = 1 }
"id.c" = { input = 1 }

[families]
"id.a" = "shared"
"id.b" = "other"
"id.c" = "shared"

[roles.ROLE]
profiles = [PROFILES]
`
	load := func(t *testing.T, role, profiles string) error {
		path := filepath.Join(t.TempDir(), "agent.toml")
		text := strings.NewReplacer("ROLE", role, "PROFILES", profiles).Replace(source)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		caps := agent.Capabilities{Efforts: []string{"low"}}
		_, err := agent.LoadConfig(path, map[string]agent.Capabilities{"one": caps, "two": caps})
		return err
	}
	for _, role := range []string{"reviewer", "risky-change-reviewer", "architecture", "spike-reviewer", "rechecker"} {
		t.Run(role, func(t *testing.T) {
			err := load(t, role, `"one/a/low", "two/c/low"`)
			if err == nil || !strings.Contains(err.Error(), role) || !strings.Contains(err.Error(), `"shared"`) {
				t.Errorf("two harnesses of one family: err = %v, want the role and family named", err)
			}
			if err := load(t, role, `"one/a/low", "one/b/low"`); err != nil {
				t.Errorf("one harness with two families: %v", err)
			}
			if err := load(t, role, ""); err == nil || !strings.Contains(err.Error(), role) || !strings.Contains(err.Error(), "no families") {
				t.Errorf("empty binding: err = %v", err)
			}
		})
	}
	if err := load(t, "implementer", `"one/a/low", "two/c/low"`); err != nil {
		t.Errorf("uncovered role of one family: %v", err)
	}
}

// The committed bindings are the table of docs/design/roles.md, and the
// kindling example agrees with them on every model both configure.
func TestCommittedRoles(t *testing.T) {
	config, err := agent.LoadConfig("roles.toml", map[string]agent.Capabilities{
		"claude": claude.New("", "").Capabilities(),
		"codex":  codex.New("", "").Capabilities(),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"planner":                    "claude/opus/medium claude/opus/high codex/sol/high",
		"implementer":                "claude/sonnet/medium claude/opus/medium codex/sol/medium",
		"mechanical-implementer":     "claude/haiku/low codex/luna/low",
		"debugger":                   "claude/sonnet/high claude/opus/medium codex/astra/high",
		"reviewer":                   "claude/opus/medium codex/astra/medium",
		"risky-change-reviewer":      "claude/fable/medium codex/astra/high",
		"architecture":               "claude/opus/medium codex/sol/medium",
		"scout":                      "claude/haiku/low codex/luna/low",
		"resolver":                   "claude/haiku/low codex/luna/low",
		"fixer":                      "claude/sonnet/low codex/sol/low",
		"rechecker":                  "claude/sonnet/low codex/sol/low",
		"design-proposer":            "claude/opus/medium codex/astra/medium",
		"designer":                   "claude/fable/medium claude/opus/high codex/astra/high",
		"investigator":               "claude/opus/high codex/sol/high",
		"spike-reviewer":             "claude/opus/medium codex/astra/medium",
		"triager":                    "claude/opus/medium codex/sol/medium",
		"decision":                   "claude/opus/medium codex/sol/medium",
		"journey-runner":             "claude/haiku/low codex/luna/low",
		"journey-runner-exploratory": "claude/sonnet/low codex/sol/low",
		"journey-judge":              "claude/sonnet/low codex/sol/low",
		"log-reader":                 "claude/haiku/low codex/luna/low",
		"groomer":                    "claude/sonnet/low codex/sol/low",
		"release-notes-check":        "claude/sonnet/medium codex/sol/medium",
	}
	got := map[string]string{}
	for role, profiles := range config.Roles {
		texts := make([]string, len(profiles))
		for i, p := range profiles {
			texts[i] = p.String()
		}
		got[role] = strings.Join(texts, " ")
	}
	if !maps.Equal(got, want) {
		t.Errorf("roles = %v, want %v", got, want)
	}

	var example struct {
		Models map[string]struct {
			ID     string      `toml:"id"`
			Family string      `toml:"family"`
			Price  agent.Price `toml:"price"`
		} `toml:"models"`
	}
	if _, err := toml.DecodeFile("../kindling/kindling.example.toml", &example); err != nil {
		t.Fatal(err)
	}
	if len(example.Models) != len(config.Models) {
		t.Errorf("example has %d models, want %d", len(example.Models), len(config.Models))
	}
	for alias, m := range example.Models {
		price := config.Prices[m.ID]
		// The example states no extended rate: kindling does not read one.
		price.CacheWriteLong = 0
		if config.Models[alias] != m.ID || config.Families[m.ID] != m.Family || price != m.Price {
			t.Errorf("%s: example %+v differs from roles.toml", alias, m)
		}
	}
}

func loadAgentConfig(t *testing.T, source string) (*agent.Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent.toml")
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	return agent.LoadConfig(path, map[string]agent.Capabilities{
		"runtime": {Efforts: []string{"low", "high"}},
	})
}
