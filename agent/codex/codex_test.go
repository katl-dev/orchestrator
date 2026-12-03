package codex_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/codex"
	"github.com/katl-dev/orchestrator/agent/conformance"
)

// These Codex CLI 0.172.0 recordings come from a fresh and a resumed run of
// the same thread. The resumed totals catch counting cache reads as paid input.
func TestConformance(t *testing.T) {
	harness := codex.New("/tools/codex", "/state/codex")
	for _, test := range []struct {
		name   string
		usage  agent.Usage
		result json.RawMessage
	}{
		{
			name:   "run",
			usage:  agent.Usage{Input: 19185, Output: 28},
			result: json.RawMessage("{\"answer\":\"I can’t access `a.txt` in this read-only workspace.\"}"),
		},
		{
			name:   "resume",
			usage:  agent.Usage{Input: 31765, Output: 48, CacheRead: 25856},
			result: json.RawMessage(`{"answer":"three"}`),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			stream, err := os.ReadFile(filepath.Join("testdata", test.name+".jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			conformance.Check(t, harness, stream, []agent.Event{
				{Kind: agent.EventSession, Session: "01a23cc5-a297-79f2-9993-e9211bc07e1d"},
				{Kind: agent.EventUsage, Usage: test.usage},
				{Kind: agent.EventResult, Result: test.result},
				{Kind: agent.EventEnd, End: agent.EndDone},
			})
		})
	}
}

func TestFailedTurnDiscardsEarlierMessage(t *testing.T) {
	stream := []byte(`{"type":"thread.started","thread_id":"thread"}
{"type":"item.completed","item":{"type":"agent_message","text":"{\"status\":\"done\"}"}}
{"type":"error","message":"connection lost"}
{"type":"turn.failed","error":{"message":"connection lost"}}
`)
	conformance.Check(t, codex.New("/tools/codex", "/state/codex"), stream, []agent.Event{
		{Kind: agent.EventSession, Session: "thread"},
		{Kind: agent.EventEnd, End: agent.EndFailed},
	})
}

func TestPrepare(t *testing.T) {
	// A resumed launch must apply its own schema and sandbox, even when the
	// earlier run had wider access. Read-only directories never get --add-dir.
	harness := codex.New("/tools/codex", "/state/codex")
	spec := agent.Spec{
		Profile:      agent.Profile{Harness: "codex", Model: "alias", Effort: "high"},
		ModelID:      "resolved-model",
		Instructions: "Role instructions",
		Brief:        "Job brief",
		LaunchDir:    t.TempDir(),
		Dirs:         []agent.Dir{{Path: "/work", Access: agent.Write}, {Path: "/reference", Access: agent.ReadOnly}},
		Access:       agent.Write,
		ResultSchema: json.RawMessage(`{"type":"object"}`),
	}
	fresh, err := harness.Prepare(spec)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(fresh.Argv, "/work") || slices.Contains(fresh.Argv, "/reference") || string(fresh.Stdin) != "Role instructions\n\nJob brief" {
		t.Errorf("fresh launch argv = %q, stdin = %q", fresh.Argv, fresh.Stdin)
	}

	session := agent.Session("01a23cc5-a297-79f2-9993-e9211bc07e1d")
	spec.Resume = &session
	spec.Access = agent.ReadOnly
	resumed, err := harness.Prepare(spec)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(resumed.Argv, "--add-dir") || string(resumed.Stdin) != spec.Brief {
		t.Errorf("resumed launch argv = %q, stdin = %q", resumed.Argv, resumed.Stdin)
	}
	if tail := []string{"resume", "--", string(session), "-"}; len(resumed.Argv) < len(tail) || !slices.Equal(resumed.Argv[len(resumed.Argv)-len(tail):], tail) {
		t.Errorf("resumed launch argv = %q, want suffix %q", resumed.Argv, tail)
	}

	for _, test := range []struct {
		launch agent.Launch
		mode   string
	}{
		{fresh, "workspace-write"},
		{resumed, "read-only"},
	} {
		argv := test.launch.Argv
		for _, arg := range []string{"--model=resolved-model", "model_reasoning_effort=high", "approval_policy=never", test.mode} {
			if !slices.Contains(argv, arg) {
				t.Errorf("argv = %q, missing %q", argv, arg)
			}
		}
		schemaArg := slices.Index(argv, "--output-schema")
		if schemaArg < 0 || schemaArg+1 >= len(argv) || argv[schemaArg+1] != filepath.Join(spec.LaunchDir, "result-schema.json") {
			t.Fatalf("argv = %q, missing launch directory schema", argv)
		}
		if !slices.Equal(test.launch.Env, []string{"CODEX_HOME=/state/codex"}) ||
			!slices.Equal(test.launch.Needs.CredentialPaths, []string{"/state/codex/auth.json"}) ||
			!slices.Equal(test.launch.Needs.NetworkDestinations, []string{"chatgpt.com", "auth.openai.com"}) {
			t.Errorf("unexpected launch environment or sandbox needs: %q, %+v", test.launch.Env, test.launch.Needs)
		}
	}
	schema, err := os.ReadFile(filepath.Join(spec.LaunchDir, "result-schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(schema) != string(spec.ResultSchema) {
		t.Errorf("schema = %q, want %q", schema, spec.ResultSchema)
	}
}
