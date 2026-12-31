package codex_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/codex"
	"github.com/katl-dev/orchestrator/agent/conformance"
)

func TestProbeUsage(t *testing.T) {
	h := codex.New("/tools/codex", "/state/codex")
	launch, err := h.ProbeUsage()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/tools/codex", "-c", "cli_auth_credentials_store=file", "-c", "forced_login_method=chatgpt", "app-server"}
	if !slices.Equal(launch.Argv, want) {
		t.Errorf("probe argv = %q, want %q", launch.Argv, want)
	}
	const requests = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"seter","title":"seter","version":"0.0.0"}}}
{"jsonrpc":"2.0","method":"initialized"}
{"jsonrpc":"2.0","id":2,"method":"account/rateLimits/read"}
`
	if string(launch.Stdin) != requests || launch.StdinHold != 15*time.Second {
		t.Errorf("probe stdin = %q with hold %v, want %q with hold 15s", launch.Stdin, launch.StdinHold, requests)
	}
}

func TestPlanUsage(t *testing.T) {
	// A slot-based decoder misclassifies both fixtures. Counting the main
	// limit again as scoped fabricates a second row in the recording.
	h := codex.New("/tools/codex", "/state/codex")
	reset := time.Unix(1796895314, 0).UTC()
	for _, test := range []struct {
		fixture string
		rows    []agent.LimitRow
	}{
		{"usage", []agent.LimitRow{{Window: agent.WindowWeekly, Used: 31, ResetsAt: reset}}},
		{
			"usage-swapped",
			[]agent.LimitRow{
				{Window: agent.WindowWeekly, Used: 41, ResetsAt: reset},
				{Window: agent.WindowSession, Used: 0},
				{Window: agent.WindowWeekly, Scope: "alpha", Used: 11},
				{Window: agent.WindowOther, Scope: "zeta", Used: 19},
			},
		},
	} {
		t.Run(test.fixture, func(t *testing.T) {
			output, err := os.ReadFile(filepath.Join("testdata", test.fixture+".jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			conformance.CheckPlanUsage(t, h, h.Capabilities(), output, agent.PlanUsage{Limits: test.rows})
		})
	}
	conformance.CheckPlanUsage(t, h, h.Capabilities(), []byte(`{"id":2,"result":{"rateLimits":{"limitId":"codex","primary":null}}}`), agent.PlanUsage{})
}

func TestDecodeUsageRejectsInvalidOutput(t *testing.T) {
	h := codex.New("/tools/codex", "/state/codex")
	for _, test := range []struct {
		name   string
		output string
	}{
		{"no matching reply", `{"id":1,"result":{}}`},
		{"request error", `{"id":2,"error":{"code":-32603,"message":"failed"}}`},
		{"truncated JSON", `{"id":2,`},
		{"no main limit", `{"id":2,"result":{}}`},
		{"unreported percent", `{"id":2,"result":{"rateLimits":{"primary":{"windowDurationMins":300}}}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := h.DecodeUsage(strings.NewReader(test.output))
			if err == nil || len(got.Limits) != 0 {
				t.Errorf("DecodeUsage = (%+v, %v), want an error and no rows", got, err)
			}
		})
	}
}
