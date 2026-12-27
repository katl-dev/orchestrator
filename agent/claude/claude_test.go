package claude_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/claude"
	"github.com/katl-dev/orchestrator/agent/conformance"
)

const executable = "/harness/bin/claude"

func TestCommandWait(t *testing.T) {
	harness := claude.New(executable, "/state/claude")
	if got, want := harness.Capabilities().CommandWait, 2*time.Minute; got != want {
		t.Errorf("CommandWait = %s, want %s", got, want)
	}
}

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
				{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "claude-haiku-5-5", Tokens: agent.Tokens{Input: 2, CacheWriteLong: 32826}}},
				{Kind: agent.EventLoad, Load: agent.Load{Kind: agent.LoadStart, ModelID: "claude-haiku-5-5", Tokens: agent.Tokens{Input: 2, CacheWriteLong: 32826}}},
				{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "claude-haiku-5-5", Tokens: agent.Tokens{Input: 4, CacheRead: 32826, CacheWriteLong: 33147}}},
				{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "claude-haiku-5-5", Tokens: agent.Tokens{Input: 4, Output: 456, CacheRead: 32826, CacheWriteLong: 33147}}},
				{Kind: agent.EventResult, Result: json.RawMessage(`{"answer":"hi"}`)},
				done,
			},
		},
		{
			name:   "resume",
			resume: &id,
			want: []agent.Event{
				session,
				{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "claude-haiku-5-5", Tokens: agent.Tokens{Input: 2, CacheRead: 33147, CacheWriteLong: 232}}},
				{Kind: agent.EventLoad, Load: agent.Load{Kind: agent.LoadResume, ModelID: "claude-haiku-5-5", Tokens: agent.Tokens{Input: 2, CacheRead: 33147, CacheWriteLong: 232}}},
				{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "claude-haiku-5-5", Tokens: agent.Tokens{Input: 2, Output: 52, CacheRead: 33147, CacheWriteLong: 232}}},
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
	want := []agent.Event{
		{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "m", Tokens: agent.Tokens{Input: 2}}},
		{Kind: agent.EventLoad, Load: agent.Load{Kind: agent.LoadStart, ModelID: "m", Tokens: agent.Tokens{Input: 2}}},
	}
	if !reflect.DeepEqual(events, want) {
		t.Errorf("events = %+v, want %+v", events, want)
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
		{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "m", Tokens: agent.Tokens{Input: 12, Output: 8}}},
		{Kind: agent.EventEnd, End: agent.EndLimit},
	})
}

func TestCacheWriteReconciliation(t *testing.T) {
	const assistant = `{"type":"assistant","message":{"id":"a","model":"m","usage":{"input_tokens":2,"cache_creation_input_tokens":120`
	const result = `{"type":"result","subtype":"error_max_turns","model_usage_since_last_result":{"m":{"inputTokens":2,"outputTokens":8,"cacheCreationInputTokens":120`
	const requestSplit = `,"cache_creation":{"ephemeral_5m_input_tokens":20,"ephemeral_1h_input_tokens":100}`
	const resultSplit = `,"cacheCreationEphemeral5mInputTokens":20,"cacheCreationEphemeral1hInputTokens":100`

	for _, test := range []struct {
		name          string
		requestFields string
		resultFields  string
		requestTokens agent.Tokens
	}{
		{"retention stated per request only", requestSplit, "", agent.Tokens{Input: 2, CacheWriteShort: 20, CacheWriteLong: 100}},
		{"retention stated at the end only", "", resultSplit, agent.Tokens{Input: 2, CacheWriteUnstated: 120}},
	} {
		t.Run(test.name, func(t *testing.T) {
			stream := []byte(assistant + test.requestFields + "}}}\n" + result + test.resultFields + "}}}\n")
			conformance.Check(t, claude.New(executable, "/state/claude"), nil, stream, []agent.Event{
				{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "m", Tokens: test.requestTokens}},
				{Kind: agent.EventLoad, Load: agent.Load{Kind: agent.LoadStart, ModelID: "m", Tokens: test.requestTokens}},
				{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "m", Tokens: agent.Tokens{Input: 2, Output: 8, CacheWriteShort: 20, CacheWriteLong: 100}}},
				{Kind: agent.EventEnd, End: agent.EndLimit},
			})
		})
	}
}

func TestFirstRequestAndCompactionLoads(t *testing.T) {
	const boundary = `{"type":"system","subtype":"compact_boundary"}` + "\n"
	const a = `{"type":"assistant","message":{"id":"a","model":"m","usage":{"input_tokens":2}}}` + "\n"
	const b = `{"type":"assistant","message":{"id":"b","model":"m","usage":{"input_tokens":3}}}` + "\n"
	const c = `{"type":"assistant","message":{"id":"c","model":"m","usage":{"input_tokens":7,"cache_read_input_tokens":5}}}` + "\n"
	const d = `{"type":"assistant","message":{"id":"d","model":"m","usage":{"input_tokens":11}}}` + "\n"
	const result = `{"type":"result","subtype":"error_max_turns","model_usage_since_last_result":{"m":{"inputTokens":23,"outputTokens":13,"cacheReadInputTokens":5}}}`
	stream := []byte(boundary + a + a + b + boundary + b + boundary + c + c + d + result)
	resume := agent.Session("thread")

	for _, test := range []struct {
		kind   agent.LoadKind
		resume *agent.Session
	}{
		{agent.LoadStart, nil},
		{agent.LoadResume, &resume},
	} {
		t.Run(string(test.kind), func(t *testing.T) {
			conformance.Check(t, claude.New(executable, "/state/claude"), test.resume, stream, []agent.Event{
				{Kind: agent.EventCompaction, Compaction: agent.Compaction{Count: 1}},
				{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "m", Tokens: agent.Tokens{Input: 2}}},
				{Kind: agent.EventLoad, Load: agent.Load{Kind: test.kind, ModelID: "m", Tokens: agent.Tokens{Input: 2}}},
				{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "m", Tokens: agent.Tokens{Input: 5}}},
				{Kind: agent.EventCompaction, Compaction: agent.Compaction{Count: 2}},
				{Kind: agent.EventCompaction, Compaction: agent.Compaction{Count: 3}},
				{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "m", Tokens: agent.Tokens{Input: 12, CacheRead: 5}}},
				{Kind: agent.EventLoad, Load: agent.Load{Kind: agent.LoadCompaction, ModelID: "m", Tokens: agent.Tokens{Input: 7, CacheRead: 5}}},
				{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "m", Tokens: agent.Tokens{Input: 23, CacheRead: 5}}},
				{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "m", Tokens: agent.Tokens{Input: 23, Output: 13, CacheRead: 5}}},
				{Kind: agent.EventEnd, End: agent.EndLimit},
			})
		})
	}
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

func TestSignInSecrets(t *testing.T) {
	h := claude.New(executable, "/state/claude")
	got, err := h.SignInSecrets("/state/claude/.credentials.json", []byte(`{
		"claudeAiOauth": {
			"accessToken": "sample-access-token", "refreshToken": "sample-refresh-token",
			"subscriptionType": "sample-subscription", "expiresAt": 12345
		},
		"other": "ignored"
	}`))
	if want := []string{"sample-access-token", "sample-refresh-token"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("secrets = %q, %v, want %q", got, err, want)
	}
	if got, err := h.SignInSecrets("", []byte(`{"claudeAiOauth": {"accessToken": ""}}`)); err != nil || len(got) != 0 {
		t.Fatalf("empty credentials = %q, %v", got, err)
	}
	if _, err := h.SignInSecrets("", []byte(`{"claudeAiOauth":`)); err == nil {
		t.Fatal("accepted malformed credentials")
	}
}

func TestSuccessfulTurnWithoutStructuredAnswer(t *testing.T) {
	conformance.Check(t, claude.New(executable, "/state/claude"), nil,
		[]byte(`{"type":"result","subtype":"success","structured_output":null}`),
		[]agent.Event{{Kind: agent.EventEnd, End: agent.EndUnavailable}})
}
