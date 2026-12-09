package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake/replaytest"
	"github.com/katl-dev/orchestrator/agent/standalone"
	"github.com/katl-dev/orchestrator/roles"
)

// Exercise the public command with real adapter decoders and recorded vendor
// output. This rejects using an alias for the model ID or dropping usage.
func TestAttemptCommand(t *testing.T) {
	bin := replaytest.Build(t, "../../agent/fake/cmd/replay-harness")
	tmpl, err := roles.Load("reviewer")
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		harness, model string
		usage          agent.Tokens
	}{
		{"claude", "claude-haiku-5-5", agent.Tokens{Input: 4, Output: 456, CacheRead: 32826, CacheWriteLong: 33147}},
		{"codex", "codex-model", agent.Tokens{Input: 19185, Output: 28}},
	} {
		t.Run(tc.harness, func(t *testing.T) {
			dir := replaytest.Install(t, bin, tc.harness)
			t.Setenv("XDG_STATE_HOME", dir)
			replaytest.Turn(t, dir, tc.harness, "run", 1, "")
			replaytest.Turn(t, dir, tc.harness, "run", 2, "")
			config := filepath.Join(dir, "agent.toml")
			brief := filepath.Join(dir, "brief")
			replaytest.Write(t, config, fmt.Appendf(nil, "[models]\n%q = %q\n[prices.%q]\noutput = 1000000\n", tc.harness+"/review", tc.model, tc.model), 0o600)
			replaytest.Write(t, brief, []byte("Review the change."), 0o600)
			var stdout, stderr bytes.Buffer
			args := []string{
				"attempt", "-profile", tc.harness + "/review/medium", "-role", "reviewer",
				"-brief", brief, "-dir", dir, "-config", config, "-runtime", "5s",
			}
			code := run(t.Context(), args, nil, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("exit %d: %s\n%s", code, &stderr, &stdout)
			}
			var report standalone.Report
			if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
				t.Fatal(err)
			}
			if report.End != agent.EndDone || report.Turns != 1 || len(report.Problems) != 0 {
				t.Fatalf("unexpected report: %+v", report)
			}
			if err := tmpl.Validate(report.Result, roles.Context{}); err != nil {
				t.Errorf("invalid result: %v", err)
			}
			if !maps.Equal(report.Usage, map[string]agent.Tokens{tc.model: tc.usage}) || report.Cost != float64(tc.usage.Output) {
				t.Errorf("cost and usage = %v and %+v, want recorded totals %+v", report.Cost, report.Usage, tc.usage)
			}

			// An attempt failure still prints its report. Invalid flags use exit 2.
			stdout.Reset()
			stderr.Reset()
			if code := run(t.Context(), append(args, "-spend", "1"), nil, &stdout, &stderr); code != 1 {
				t.Fatalf("spend override exit %d: %s\n%s", code, &stderr, &stdout)
			}
			report = standalone.Report{}
			if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
				t.Fatal(err)
			}
			if report.End != agent.EndLimit || string(report.Result) != "null" || report.Cost <= 1 {
				t.Errorf("unexpected spend report: %+v", report)
			}
			stdout.Reset()
			stderr.Reset()
			if code := run(t.Context(), append(args, "-runtime", "-1s"), nil, &stdout, &stderr); code != 2 || stdout.Len() != 0 {
				t.Errorf("invalid runtime exit %d with stdout %q and stderr %q", code, &stdout, &stderr)
			}
		})
	}
}
