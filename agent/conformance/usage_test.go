package conformance

import (
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/claude"
	"github.com/katl-dev/orchestrator/agent/codex"
	"github.com/katl-dev/orchestrator/agent/fake"
)

func TestUsageProbeCapability(t *testing.T) {
	// A declaration without a probe cannot be used by the runner. A probe
	// with different needs would run with the wrong sandbox requirements.
	for _, test := range []struct {
		name string
		h    agent.Harness
	}{
		{"claude", claude.New("/tools/claude", "/state/claude")},
		{"codex", codex.New("/tools/codex", "/state/codex")},
		{"fake", fake.New("/tools/fake", nil)},
		{
			"fake-with-probe",
			fake.New("/tools/fake", nil).WithPlanUsage(agent.PlanUsage{
				Limits: []agent.LimitRow{{Window: agent.WindowWeekly, Used: 25}},
			}),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			probe, implements := test.h.(agent.UsageProbe)
			caps := test.h.Capabilities()
			if caps.PlanUsage != implements {
				t.Fatalf("PlanUsage = %t, implements UsageProbe = %t", caps.PlanUsage, implements)
			}
			if !implements {
				return
			}
			attempt, err := test.h.Prepare(agent.Spec{
				Profile:      agent.Profile{Harness: test.name, Effort: "medium"},
				ModelID:      "resolved-model",
				LaunchDir:    t.TempDir(),
				Access:       agent.ReadOnly,
				ResultSchema: []byte(`{"type":"object"}`),
			})
			if err != nil {
				t.Fatal(err)
			}
			launch, err := probe.ProbeUsage()
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(launch.Needs, attempt.Needs) {
				t.Errorf("probe needs = %+v, want attempt needs %+v", launch.Needs, attempt.Needs)
			}
			if !slices.Equal(launch.Env, attempt.Env) {
				t.Errorf("probe env = %q, want attempt env %q", launch.Env, attempt.Env)
			}
			if attempt.StdinHold != 0 {
				t.Errorf("attempt stdin hold = %v, want immediate close", attempt.StdinHold)
			}
		})
	}
}

func TestCheckRejectsInvalidPlanUsage(t *testing.T) {
	h := codex.New("/tools/codex", "/state/codex")
	reset := time.Unix(1796895314, 0).UTC()
	recorded := []agent.LimitRow{{Window: agent.WindowWeekly, Used: 31, ResetsAt: reset}}
	swapped := []agent.LimitRow{
		{Window: agent.WindowWeekly, Used: 41, ResetsAt: reset},
		{Window: agent.WindowSession, Used: 0},
		{Window: agent.WindowWeekly, Scope: "alpha", Used: 11},
		{Window: agent.WindowOther, Scope: "zeta", Used: 19},
	}
	for _, test := range []struct {
		name    string
		fixture string
		want    []agent.LimitRow
		mutate  func([]agent.LimitRow) []agent.LimitRow
		problem string
	}{
		{
			"missing session reported as zero",
			"usage",
			recorded,
			func(rows []agent.LimitRow) []agent.LimitRow {
				return append(rows, agent.LimitRow{Window: agent.WindowSession})
			},
			"decoded usage rows",
		},
		{"weekly primary reported as session", "usage", recorded, windowsBySlot, "decoded usage rows"},
		{"weekly and session reported in swapped slots", "usage-swapped", swapped, windowsBySlot, "decoded usage rows"},
		{
			"main limit reported again as a scoped row",
			"usage",
			recorded,
			func(rows []agent.LimitRow) []agent.LimitRow {
				repeated := rows[0]
				repeated.Scope = "codex"
				return append(rows, repeated)
			},
			"decoded usage rows",
		},
		{
			"duplicate window and scope",
			"usage",
			append(slices.Clone(recorded), recorded[0]),
			func(rows []agent.LimitRow) []agent.LimitRow {
				return append(rows, rows[0])
			},
			"duplicate window",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			stdout, err := os.ReadFile("../codex/testdata/" + test.fixture + ".jsonl")
			if err != nil {
				t.Fatal(err)
			}
			probe := modifiedProbe{UsageProbe: h, mutate: test.mutate}
			err = checkPlanUsage(probe, h.Capabilities(), stdout, agent.PlanUsage{Limits: test.want})
			if err == nil || !strings.Contains(err.Error(), test.problem) {
				t.Fatalf("check returned %v, want an error containing %q", err, test.problem)
			}
		})
	}
}

type modifiedProbe struct {
	agent.UsageProbe
	mutate func([]agent.LimitRow) []agent.LimitRow
}

func (probe modifiedProbe) DecodeUsage(stdout io.Reader) (agent.PlanUsage, error) {
	usage, err := probe.UsageProbe.DecodeUsage(stdout)
	if err == nil {
		usage.Limits = probe.mutate(usage.Limits)
	}
	return usage, err
}

// These fixtures list the account-wide primary first, followed by its
// secondary when present, then any scoped rows.
func windowsBySlot(rows []agent.LimitRow) []agent.LimitRow {
	rows[0].Window = agent.WindowSession
	if len(rows) > 1 && rows[1].Scope == "" {
		rows[1].Window = agent.WindowWeekly
	}
	return rows
}
