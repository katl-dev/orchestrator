package agent_test

import (
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/claude"
	"github.com/katl-dev/orchestrator/agent/codex"
)

const weeklyLimit = `{ window = "weekly", length = "168h", anchor = "2026-12-03T08:00:00Z" }`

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

[pools.runtime]
harness = "runtime"
limits = [` + weeklyLimit + `]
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

func TestLoadConfigRejectsInvalidPools(t *testing.T) {
	const window = `window = "weekly",`
	const scoped = window + ` scope = "Scoped",`
	const limits = "[" + weeklyLimit + "]"
	const duplicate = limits + "\n[pools.second]\nharness = \"runtime\"\nlimits = " + limits
	withScopedLimit := func(fields string) string {
		return "[" + weeklyLimit + ", " + strings.Replace(weeklyLimit, window, scoped+fields, 1) + "]"
	}
	for _, tc := range []struct {
		name, from, to string
		want           []string
	}{
		{"fallback harness without pool", "runtime/fallback", "reserve/fallback", []string{"implementer", "reserve", "no pool"}},
		{"duplicate harness", limits, duplicate, []string{"runtime", "second", "both name harness"}},
		{"scope needs models", limits, withScopedLimit(""), []string{"runtime", "Scoped", "no models"}},
		{"scope rejects alias", limits, withScopedLimit(` models = ["runtime/preferred"],`), []string{"runtime", "unknown model ID", "runtime/preferred"}},
		{"scope rejects unknown ID", limits, withScopedLimit(` models = ["missing"],`), []string{"runtime", "unknown model ID", "missing"}},
		{"pool needs whole-account limit", window, scoped + ` models = ["model.v1"],`, []string{"runtime", "no whole-account limit"}},
		{"whole-account limit rejects models", window, window + ` models = ["model.v1"],`, []string{"runtime", "whole-account limit lists models"}},
		{"bad window", window, `window = "monthly",`, []string{"runtime", "window", "monthly"}},
		{"missing length", `length = "168h", `, "", []string{"runtime", "positive duration"}},
		{"zero length", "168h", "0h", []string{"runtime", "positive duration"}},
		{"negative length", "168h", "-5h", []string{"runtime", "positive duration"}},
		{"bad length", "168h", "one week", []string{"runtime", "positive duration"}},
		{"bad anchor", "2026-12-03T08:00:00Z", "2026-12-03", []string{"runtime", "invalid anchor"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := strings.ReplaceAll(agentConfig, tc.from, tc.to)
			config, err := loadAgentConfig(t, source)
			if config != nil || err == nil {
				t.Fatalf("got config %v and error %v, want startup error", config, err)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
		})
	}
}

func TestLoadConfigKeepsExplicitPoolSettings(t *testing.T) {
	source := strings.NewReplacer(
		"[pools.runtime]", "[pools.account]\noff = true",
		`window = "weekly"`, `window = "other", target = 0, paced = false, dollars = 25`,
	).Replace(agentConfig)
	config, err := loadAgentConfig(t, source)
	if err != nil {
		t.Fatal(err)
	}
	name, pool, ok := config.PoolFor("runtime")
	if !ok || name != "account" || !pool.Off || len(pool.Limits) != 1 {
		t.Fatalf("PoolFor(runtime) = %q, %+v, %v, want the disabled account pool with one limit", name, pool, ok)
	}
	limit := pool.Limits[0]
	wantAnchor := time.Date(2026, time.December, 3, 8, 0, 0, 0, time.UTC)
	if limit.Window != "other" || limit.Target != 0 || limit.Paced || limit.Dollars != 25 ||
		limit.Length != 168*time.Hour || !limit.Anchor.Equal(wantAnchor) {
		t.Errorf("limit = %+v, want the explicit other window settings from the file", limit)
	}
}

func TestLoadConfigIndependence(t *testing.T) {
	const source = `
[models]
"one/a" = "id.a"
"two/c" = "id.c"

[prices]
"id.a" = { input = 1 }
"id.c" = { input = 1 }

[families]
"id.a" = "shared"
"id.c" = "shared"

[roles.ROLE]
profiles = ["one/a/low", "two/c/low"]

[pools.one]
harness = "one"
limits = [{ window = "weekly", length = "168h", anchor = "2026-12-03T08:00:00Z" }]

[pools.two]
harness = "two"
limits = [{ window = "weekly", length = "168h", anchor = "2026-12-03T08:00:00Z" }]
`
	load := func(t *testing.T, source string) error {
		path := filepath.Join(t.TempDir(), "agent.toml")
		if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
		caps := agent.Capabilities{Efforts: []string{"low"}}
		_, err := agent.LoadConfig(path, map[string]agent.Capabilities{"one": caps, "two": caps})
		return err
	}
	for _, role := range []string{"reviewer", "risky-change-reviewer", "architecture", "spike-reviewer", "rechecker", "checker"} {
		t.Run(role, func(t *testing.T) {
			if err := load(t, strings.Replace(source, "ROLE", role, 1)); err != nil {
				t.Errorf("one-family binding should load: %v", err)
			}
		})
	}
	t.Run("missing family", func(t *testing.T) {
		text := strings.NewReplacer("ROLE", "reviewer", `"id.c" = "shared"`, "").Replace(source)
		if err := load(t, text); err == nil || !strings.Contains(err.Error(), `model "id.c" has no family`) {
			t.Errorf("error = %v, want missing model family", err)
		}
	})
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
	committed, err := agent.CommittedConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(committed, config) {
		t.Fatal("embedded configuration differs from roles.toml loaded with real capabilities")
	}
	if got := slices.Sorted(maps.Keys(config.Pools)); !slices.Equal(got, []string{"claude", "codex"}) {
		t.Fatalf("pool names = %v, want [claude codex]", got)
	}
	pool := config.Pools["claude"]
	if len(pool.Limits) != 3 {
		t.Fatalf("Claude limits = %v, want weekly, Fable and session limits", pool.Limits)
	}
	fableLimit := pool.Limits[1]
	if fableLimit.Window != "weekly" || fableLimit.Scope != "Fable" || fableLimit.Target != 90 ||
		!fableLimit.Paced || !slices.Equal(fableLimit.Models, []string{"claude-fable-5-2"}) {
		t.Errorf("Fable limit = %+v, want a paced weekly limit with target 90 for claude-fable-5-2", fableLimit)
	}
	if session := pool.Limits[2]; session.Window != "session" || session.Paced {
		t.Errorf("session limit = %+v, want an unpaced session limit", session)
	}

	t.Run("Claude limit tokens", func(t *testing.T) {
		fable := agent.Usage{ModelID: "claude-fable-5-2", Tokens: agent.Tokens{Input: 3, CacheWriteLong: 5}}
		opus := agent.Usage{ModelID: "claude-opus-5-5", Tokens: agent.Tokens{Input: 7, Output: 11}}
		unidentified := agent.Usage{Tokens: agent.Tokens{Input: 13, CacheRead: 17}}
		both := agent.Tokens{Input: 10, Output: 11, CacheWriteLong: 5}
		all := agent.Tokens{Input: 23, Output: 11, CacheRead: 17, CacheWriteLong: 5}
		for _, tc := range []struct {
			usage []agent.Usage
			want  []agent.Tokens
		}{
			{[]agent.Usage{fable, opus}, []agent.Tokens{both, fable.Tokens, both}},
			{[]agent.Usage{opus}, []agent.Tokens{opus.Tokens, {}, opus.Tokens}},
			{[]agent.Usage{fable, opus, unidentified}, []agent.Tokens{all, fable.Tokens, all}},
		} {
			if got := pool.LimitTokens(tc.usage); !slices.Equal(got, tc.want) {
				t.Errorf("LimitTokens(%+v) = %+v, want %+v", tc.usage, got, tc.want)
			}
		}
	})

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
		"checker":                    "claude/sonnet/low codex/sol/low",
		"design-proposer":            "claude/opus/medium codex/astra/medium",
		"designer":                   "claude/fable/medium claude/opus/high codex/astra/high",
		"investigator":               "claude/opus/high codex/sol/high",
		"spike-reviewer":             "claude/opus/medium codex/astra/medium",
		"triager":                    "claude/opus/medium codex/sol/medium",
		"diagnoser":                  "claude/opus/medium codex/sol/medium",
		"decision":                   "claude/opus/medium codex/sol/medium",
		"journey-runner":             "claude/haiku/low codex/luna/low",
		"journey-runner-exploratory": "claude/sonnet/low codex/sol/low",
		"journey-judge":              "claude/sonnet/low codex/sol/low",
		"log-reader":                 "claude/haiku/low codex/luna/low",
		"groomer":                    "claude/sonnet/low codex/sol/low",
		"release-planner":            "claude/opus/medium codex/sol/medium",
		"release-notes-check":        "claude/sonnet/medium codex/sol/medium",
		"washup":                     "claude/opus/medium codex/sol/medium",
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
	if _, err := toml.DecodeFile("../kindling/internal/config/kindling.example.toml", &example); err != nil {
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
		"reserve": {Efforts: []string{"low"}},
	})
}
