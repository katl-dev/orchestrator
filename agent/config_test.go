package agent_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
)

const agentConfig = `
[models]
"runtime/preferred" = "model.v1"
"runtime/fallback" = "model.v2"

[prices]
"model.v1" = { input = 2, output = 8, cache_read = 0.5, cache_write = 3, cache_write_long = 4 }
"model.v2" = { input = 0 }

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
