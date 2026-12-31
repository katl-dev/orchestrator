package claude_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/claude"
	"github.com/katl-dev/orchestrator/agent/conformance"
)

func TestProbeUsage(t *testing.T) {
	h := claude.New(executable, "/state/claude")
	launch, err := h.ProbeUsage()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{executable, "-p", "--output-format", "stream-json", "--verbose", "/usage", "--setting-sources", "", "--strict-mcp-config"}
	if !slices.Equal(launch.Argv, want) || len(launch.Stdin) != 0 || launch.StdinHold != 0 {
		t.Errorf("probe launch = %+v, want argv %q and immediate stdin close", launch, want)
	}
}

func TestPlanUsage(t *testing.T) {
	// The recorded report has no session row. The synthetic session has an
	// explicit zero and a misleading group, so dropping zeros or looking at
	// group instead of kind would lose or misclassify it.
	h := claude.New(executable, "/state/claude")
	for _, test := range []struct {
		fixture string
		rows    []agent.LimitRow
	}{
		{
			"usage",
			[]agent.LimitRow{
				{Window: agent.WindowWeekly, Used: 23, ResetsAt: time.Date(2026, 12, 12, 14, 0, 0, 370476000, time.UTC)},
				{Window: agent.WindowWeekly, Scope: "Fable", Used: 16, ResetsAt: time.Date(2026, 12, 12, 14, 0, 0, 370641000, time.UTC)},
			},
		},
		{
			"usage-session",
			[]agent.LimitRow{
				{Window: agent.WindowSession, Used: 0},
				{Window: agent.WindowOther, Scope: "Fable", Used: 42.5},
			},
		},
		{"usage-null", nil},
	} {
		t.Run(test.fixture, func(t *testing.T) {
			output, err := os.ReadFile(filepath.Join("testdata", test.fixture+".jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			conformance.CheckPlanUsage(t, h, h.Capabilities(), output, agent.PlanUsage{Limits: test.rows})
		})
	}
	conformance.CheckPlanUsage(t, h, h.Capabilities(), []byte(`{"type":"system","subtype":"init","claude_code_version":"2.2.0"}
{"type":"assistant"}
`), agent.PlanUsage{})
}

func TestDecodeUsageRejectsInvalidOutput(t *testing.T) {
	h := claude.New(executable, "/state/claude")
	old, err := os.ReadFile("testdata/usage-old.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		output string
	}{
		{"old CLI", string(old)},
		{"missing version", `{"type":"system","subtype":"init"}`},
		{"invalid version", `{"type":"system","subtype":"init","claude_code_version":"3.1.bad"}`},
		{"truncated JSON", `{"type":"system","subtype":"init","claude_code_version":"2.1.332"} {`},
		{
			"unreported percent",
			`{"type":"system","subtype":"init","claude_code_version":"2.1.332"}
{"type":"assistant","usage_report":{"rate_limits":{"limits":[{"kind":"session"}]}}}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := h.DecodeUsage(strings.NewReader(test.output))
			if err == nil || len(got.Limits) != 0 {
				t.Errorf("DecodeUsage = (%+v, %v), want an error and no rows", got, err)
			}
		})
	}
}
