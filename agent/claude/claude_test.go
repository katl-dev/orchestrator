package claude_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/claude"
	"github.com/katl-dev/orchestrator/agent/conformance"
)

const executable = "/harness/bin/claude"

func TestRecordedStreams(t *testing.T) {
	// The run and resume fixtures retain the fields relevant to decoding
	// from the same recorded headless session.
	id := agent.Session("11b70ecf-ae2c-4d2a-aba6-fc4c651a87e3")
	session := agent.Event{Kind: agent.EventSession, Session: id}
	done := agent.Event{Kind: agent.EventEnd, End: agent.EndDone, Resume: &id}

	for _, test := range []struct {
		name   string
		resume *agent.Session
		want   []agent.Event
	}{
		{
			name: "run",
			want: []agent.Event{
				session,
				{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "claude-haiku-5-5", Input: 2, CacheWrite: 32826}},
				{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "claude-haiku-5-5", Input: 4, CacheRead: 32826, CacheWrite: 33147}},
				{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "claude-haiku-5-5", Input: 4, Output: 456, CacheRead: 32826, CacheWrite: 33147}},
				{Kind: agent.EventResult, Result: json.RawMessage(`{"answer":"hi"}`)},
				done,
			},
		},
		{
			name:   "resume",
			resume: &id,
			want: []agent.Event{
				session,
				{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "claude-haiku-5-5", Input: 2, CacheRead: 33147, CacheWrite: 232}},
				{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "claude-haiku-5-5", Input: 2, Output: 52, CacheRead: 33147, CacheWrite: 232}},
				{Kind: agent.EventResult, Result: json.RawMessage(`{"answer":"again"}`)},
				done,
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			stream, err := os.ReadFile(filepath.Join("testdata", test.name+".jsonl"))
			if err != nil {
				t.Fatal(err)
			}

			conformance.Check(t, claude.New(executable, "/state/claude"), test.resume, stream, test.want)
		})
	}
}

func TestDecodeRejectsSessionTotalsWithoutAttemptUsage(t *testing.T) {
	// A resumed attempt can report two input tokens in the stream and six
	// across the session. Only the two observed tokens belong to this attempt.
	stream := strings.NewReader(`{"type":"assistant","message":{"id":"msg_1","model":"m","usage":{"input_tokens":2}}}
{"type":"result","subtype":"success","structured_output":{"answer":"again"},"modelUsage":{"m":{"inputTokens":6,"outputTokens":508}}}
`)
	var events []agent.Event
	err := claude.New(executable, "/state/claude").Decode(nil, stream, func(event agent.Event) error {
		events = append(events, event)
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "without attempt-scoped usage") {
		t.Errorf("decode error = %v, want missing attempt-scoped usage error", err)
	}
	if len(events) != 1 || events[0].Kind != agent.EventUsage || events[0].Usage != (agent.Usage{ModelID: "m", Input: 2}) {
		t.Errorf("events = %+v, want only the usage observed during the attempt", events)
	}
}

func TestCompactionAndLimit(t *testing.T) {
	// Model the documented boundaries and a terminal budget limit after
	// multiple compactions. A failed turn can still have billable tokens.
	stream := []byte(`{"type":"system","subtype":"compact_boundary","compact_metadata":{"trigger":"auto","pre_tokens":1000}}
{"type":"system","subtype":"compact_boundary","compact_metadata":{"trigger":"auto","pre_tokens":1200}}
{"type":"result","subtype":"error_max_budget_usd","is_error":true,"model_usage_since_last_result":{"m":{"inputTokens":12,"outputTokens":8}}}
`)
	conformance.Check(t, claude.New(executable, "/state/claude"), nil, stream, []agent.Event{
		{Kind: agent.EventCompaction, Compaction: agent.Compaction{Count: 1}},
		{Kind: agent.EventCompaction, Compaction: agent.Compaction{Count: 2}},
		{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "m", Input: 12, Output: 8}},
		{Kind: agent.EventEnd, End: agent.EndLimit},
	})
}

func TestPrepareReadOnlyResume(t *testing.T) {
	session := agent.Session("11b70ecf-ae2c-4d2a-aba6-fc4c651a87e3")
	harness := claude.New(executable, "/state/claude")
	launch, err := harness.Prepare(agent.Spec{
		Profile:      agent.Profile{Harness: "claude", Model: "review", Effort: "medium"},
		ModelID:      "claude-haiku-5-5",
		Instructions: "Review the worktree.",
		Brief:        "Focus on error handling.",
		Access:       agent.ReadOnly,
		Dirs:         []agent.Dir{{Path: "/work", Access: agent.ReadOnly}},
		Resume:       &session,
		ResultSchema: json.RawMessage(`{"type":"object"}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(launch.Argv) == 0 || launch.Argv[0] != executable {
		t.Fatalf("launch argv = %q, want executable %q", launch.Argv, executable)
	}
	for _, option := range [][2]string{
		{"--model", "claude-haiku-5-5"},
		{"--effort", "medium"},
		{"--resume", string(session)},
		{"--add-dir", "/work"},
		{"--json-schema", `{"type":"object"}`},
		{"--append-system-prompt", "Review the worktree."},
	} {
		index := slices.Index(launch.Argv, option[0])
		if index < 0 || index+1 >= len(launch.Argv) || launch.Argv[index+1] != option[1] {
			t.Errorf("launch lacks option %q with value %q", option[0], option[1])
		}
	}
	if string(launch.Stdin) != "Focus on error handling." {
		t.Errorf("launch stdin = %q", launch.Stdin)
	}
	if !slices.Equal(launch.Needs.CredentialPaths, []string{"/state/claude/.credentials.json"}) {
		t.Errorf("credential paths = %q", launch.Needs.CredentialPaths)
	}
	if !slices.Equal(launch.Needs.NetworkDestinations, []string{"api.anthropic.com", "platform.claude.com"}) {
		t.Errorf("network destinations = %q", launch.Needs.NetworkDestinations)
	}
}

func TestPrepareTools(t *testing.T) {
	harness := claude.New(executable, "/state/claude")
	for _, access := range []agent.Access{agent.ReadOnly, agent.Write} {
		t.Run(string(access), func(t *testing.T) {
			launch, err := harness.Prepare(agent.Spec{
				Profile:      agent.Profile{Effort: "medium"},
				ModelID:      "claude-haiku-5-5",
				Access:       access,
				ResultSchema: json.RawMessage(`{"type":"object"}`),
			})
			if err != nil {
				t.Fatal(err)
			}

			index := slices.Index(launch.Argv, "--tools")
			if index < 0 || index+1 >= len(launch.Argv) {
				t.Fatal("launch requires an explicit tool list")
			}
			tools := strings.Split(launch.Argv[index+1], ",")
			slices.Sort(tools)
			want := []string{"Bash", "Edit", "Glob", "Grep", "Read", "Write"}
			if !slices.Equal(tools, want) {
				t.Errorf("launch tools = %v, want %v", tools, want)
			}
		})
	}
}
