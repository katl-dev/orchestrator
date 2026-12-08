package fake_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/conformance"
	"github.com/katl-dev/orchestrator/agent/fake"
)

func TestFakeHarness(t *testing.T) {
	executable := filepath.Join(t.TempDir(), "fake-harness")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", executable, "./cmd/fake-harness")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build fake harness: %v\n%s", err, output)
	}

	for _, test := range []struct {
		name   string
		web    bool
		webArg string
		want   []agent.Event
	}{
		{
			name:   "done",
			web:    true,
			webArg: "-web=true",
			want: []agent.Event{
				{Kind: agent.EventSession, Session: "scripted-session"},
				{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "model-a", Tokens: agent.Tokens{Input: 11, Output: 3, CacheRead: 7, CacheWriteShort: 5}}},
				{Kind: agent.EventLoad, Load: agent.Load{Kind: agent.LoadStart, ModelID: "model-a", Tokens: agent.Tokens{Input: 11, CacheRead: 7, CacheWriteShort: 5}}},
				{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "model-b", Tokens: agent.Tokens{Input: 4, Output: 1, CacheRead: 6, CacheWriteShort: 2}}},
				{Kind: agent.EventCompaction, Compaction: agent.Compaction{Count: 1, Summary: "scripted summary"}},
				{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "model-a", Tokens: agent.Tokens{Input: 13, Output: 11, CacheRead: 10, CacheWriteShort: 14}}},
				{Kind: agent.EventLoad, Load: agent.Load{Kind: agent.LoadCompaction, ModelID: "model-a", Tokens: agent.Tokens{Input: 2, CacheRead: 3, CacheWriteShort: 9}}},
				{Kind: agent.EventResult, Result: json.RawMessage(`{"status":"done"}`)},
				{Kind: agent.EventEnd, End: agent.EndDone},
			},
		},
		{
			name:   "failed",
			webArg: "-web=false",
			want: []agent.Event{
				{Kind: agent.EventSession, Session: "failed-session"},
				{Kind: agent.EventEnd, End: agent.EndFailed},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			script, err := os.ReadFile(filepath.Join("testdata", test.name+".jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			harness := fake.New(executable, script)
			launch, err := harness.Prepare(agent.Spec{LaunchDir: t.TempDir(), Web: test.web})
			if err != nil {
				t.Fatal(err)
			}
			if len(launch.Argv) < 2 || launch.Argv[len(launch.Argv)-1] != test.webArg {
				t.Fatalf("launch arguments = %q, want final argument %q", launch.Argv, test.webArg)
			}

			cmd := exec.CommandContext(t.Context(), launch.Argv[0], launch.Argv[1:]...)
			cmd.Env = launch.Env
			cmd.Stdin = bytes.NewReader(launch.Stdin)
			stream, err := cmd.Output()
			if err != nil {
				t.Fatalf("run fake harness: %v", err)
			}
			if !bytes.Equal(stream, script) {
				t.Fatalf("fake harness replayed %q, want %q", stream, script)
			}

			conformance.Check(t, harness, nil, stream, test.want)
		})
	}
}
