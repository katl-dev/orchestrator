package standalone_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	"github.com/katl-dev/orchestrator/agent/fake/replaytest"
	"github.com/katl-dev/orchestrator/agent/standalone"
	"github.com/katl-dev/orchestrator/roles"
)

const validReview = `{"summary":"Ready to merge.","findings":[],"open_decision":null,"follow_ups":[]}`

func reviewer(t *testing.T) *roles.Template {
	t.Helper()
	tmpl, err := roles.Load("reviewer")
	if err != nil {
		t.Fatal(err)
	}
	return tmpl
}

// A post-exit spend check hangs against the paused fake. A decoder that accepts
// a result without validation incorrectly succeeds on a fake whose end gives no continuation.
func TestRunFake(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "fake-harness")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../fake/cmd/fake-harness")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake harness: %v\n%s", err, output)
	}

	for _, tc := range []struct {
		name    string
		result  string
		pause   int
		spend   float64
		runtime time.Duration
		end     agent.EndReason
	}{
		{name: "valid", result: validReview, end: agent.EndDone},
		{name: "invalid without resume", result: `{}`, end: agent.EndFailed},
		{name: "spend during stream", result: validReview, pause: 1, spend: 1, end: agent.EndLimit},
		{name: "runtime with blocked stream", result: validReview, pause: 1, runtime: 250 * time.Millisecond, end: agent.EndTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			script := fmt.Appendf(nil, "{\"Kind\":\"usage\",\"UsageDelta\":{\"Input\":2000000}}\n{\"Kind\":\"result\",\"Result\":%s}\n{\"Kind\":\"end\",\"End\":\"done\"}\n", tc.result)
			h := fake.New(bin, script)
			if tc.pause > 0 {
				h = h.WithPause(tc.pause, filepath.Join(dir, "unreleased"))
			}

			tmpl := reviewer(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			report, err := standalone.Run(ctx, standalone.Attempt{
				Harness: h, ModelID: "model", Template: tmpl, Dir: dir, LaunchDir: dir,
				Prices: map[string]agent.Price{"model": {Input: 1}},
				Spend:  tc.spend, Runtime: tc.runtime,
			})
			if err != nil {
				t.Fatal(err)
			}
			if report.End != tc.end || report.Turns != 1 {
				t.Fatalf("report = %+v, want %s in one turn", report, tc.end)
			}
			if tc.end != agent.EndTimeout && (report.Cost != 2 || report.Usage["model"] != (agent.Tokens{Input: 2e6})) {
				t.Errorf("cost and usage = %v and %+v", report.Cost, report.Usage)
			}
			if tc.end == agent.EndDone {
				if err := tmpl.Validate(report.Result, roles.Context{}); err != nil {
					t.Error(err)
				}
			} else if report.Result != nil {
				t.Error("unsuccessful attempt returned a result")
			}
			if tc.end == agent.EndFailed && len(report.Problems) == 0 {
				t.Error("invalid result has no problems")
			}
		})
	}
}

// An oversized Prose value has the schema's JSON type. The constructor must
// reject it even when the adapter advertises native structured output.
func TestRunRepairsTypedResult(t *testing.T) {
	bin := replaytest.Build(t, "../fake/cmd/replay-harness")
	for _, h := range []struct {
		name, session, model string
		usage                agent.Tokens
		cap                  float64
	}{
		{
			"claude", "11b70ecf-ae2c-4d2a-aba6-fc4c651a87e3", "claude-haiku-5-5",
			agent.Tokens{Input: 6, Output: 508, CacheRead: 65973, CacheWriteLong: 33379},
			470,
		},
		{
			"codex", "01a23cc5-a297-79f2-9993-e9211bc07e1d", "codex-model",
			agent.Tokens{Input: 31765, Output: 48, CacheRead: 25856},
			40,
		},
	} {
		for _, tc := range []struct {
			name, repairSummary string
			end                 agent.EndReason
		}{
			{name: "valid repair", end: agent.EndDone},
			{name: "invalid repair", repairSummary: strings.Repeat("y", 2001), end: agent.EndFailed},
			{name: "cumulative spend", end: agent.EndLimit},
		} {
			t.Run(h.name+"/"+tc.name, func(t *testing.T) {
				dir := replaytest.Install(t, bin, h.name)
				replaytest.Turn(t, dir, h.name, "run", 1, strings.Repeat("x", 2001))
				replaytest.Turn(t, dir, h.name, "resume", 2, tc.repairSummary)
				harnesses, err := standalone.Harnesses(os.Getenv)
				if err != nil {
					t.Fatal(err)
				}
				tmpl := reviewer(t)
				a := standalone.Attempt{
					Harness: harnesses[h.name], Profile: agent.Profile{Harness: h.name, Effort: "medium"},
					ModelID: h.model, Template: tmpl, Dir: dir, LaunchDir: dir, Runtime: 5 * time.Second,
					Prices: map[string]agent.Price{h.model: {Output: 1e6}},
				}
				if tc.end == agent.EndLimit {
					a.Spend = h.cap
				}
				report, err := standalone.Run(t.Context(), a)
				if err != nil {
					t.Fatal(err)
				}
				if report.End != tc.end || report.Turns != 2 {
					t.Fatalf("report = %+v, want %s in two turns", report, tc.end)
				}
				if tc.end == agent.EndLimit {
					if report.Cost <= a.Spend {
						t.Errorf("cost %v should exceed cap %v", report.Cost, a.Spend)
					}
				} else if !maps.Equal(report.Usage, map[string]agent.Tokens{h.model: h.usage}) ||
					report.Cost != float64(h.usage.Output) {
					t.Errorf("cost and usage = %v and %+v, want recorded totals %+v", report.Cost, report.Usage, h.usage)
				}

				if tc.end == agent.EndDone {
					if err := tmpl.Validate(report.Result, roles.Context{}); err != nil {
						t.Error(err)
					}
				} else if report.Result != nil || len(report.Problems) != 1 || !strings.HasPrefix(report.Problems[0], "summary:") {
					t.Errorf("rejected result report = %+v", report)
				}

				var argv []string
				if err := json.Unmarshal(read(t, dir, "2.argv.json"), &argv); err != nil {
					t.Fatal(err)
				}
				if !slices.Contains(argv, h.session) {
					t.Errorf("repair did not resume session %q", h.session)
				}
				if got := string(read(t, dir, "2.stdin")); !strings.Contains(got, "summary:") ||
					!strings.Contains(got, "whole result") {
					t.Errorf("repair brief = %q", got)
				}
				if _, err := os.Stat(filepath.Join(dir, "3.argv.json")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("third launch record stat = %v, want nonexistent", err)
				}
			})
		}
	}
}

func read(t *testing.T, dir, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}
