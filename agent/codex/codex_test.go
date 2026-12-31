package codex_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/codex"
	"github.com/katl-dev/orchestrator/agent/conformance"
)

const recordedThread = "01a23cc5-a297-79f2-9993-e9211bc07e1d"

const runResume agent.Session = `{"thread_id":"` + recordedThread + `","usage":{"input_tokens":19185,"output_tokens":28,"cached_input_tokens":0,"cache_write_input_tokens":0}}`

func TestCommandWait(t *testing.T) {
	harness := codex.New("/tools/codex", "/state/codex")
	if got, want := harness.Capabilities().CommandWait, 10*time.Second; got != want {
		t.Errorf("CommandWait = %s, want %s", got, want)
	}
}

// These Codex CLI 0.172.0 recordings come from a fresh and a resumed run of
// the same thread. The second attempt must exclude both the first attempt's
// tokens and the cache reads from its uncached input.
func TestConformance(t *testing.T) {
	harness := codex.New("/tools/codex", "/state/codex")
	previous := runResume
	for _, test := range []struct {
		name   string
		resume *agent.Session
		next   agent.Session
		usage  agent.Usage
		result json.RawMessage
	}{
		{
			name:   "run",
			next:   runResume,
			usage:  agent.Usage{Tokens: agent.Tokens{Input: 19185, Output: 28}},
			result: json.RawMessage("{\"answer\":\"I can’t access `a.txt` in this read-only workspace.\"}"),
		},
		{
			name:   "resume",
			resume: &previous,
			next:   `{"thread_id":"` + recordedThread + `","usage":{"input_tokens":57621,"output_tokens":48,"cached_input_tokens":25856,"cache_write_input_tokens":0}}`,
			usage:  agent.Usage{Tokens: agent.Tokens{Input: 12580, Output: 20, CacheRead: 25856}},
			result: json.RawMessage(`{"answer":"three"}`),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			stream, err := os.ReadFile(filepath.Join("testdata", test.name+".jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			conformance.Check(t, harness, test.resume, stream, []agent.Event{
				{Kind: agent.EventSession, Session: recordedThread},
				{Kind: agent.EventUsage, Usage: test.usage},
				{Kind: agent.EventResult, Result: test.result},
				{Kind: agent.EventEnd, End: agent.EndDone, Resume: &test.next},
			})
		})
	}
}

func TestCacheWritesHaveUnstatedRetention(t *testing.T) {
	stream := []byte(`{"type":"thread.started","thread_id":"thread"}
{"type":"item.completed","item":{"type":"agent_message","text":"{}"}}
{"type":"turn.completed","usage":{"input_tokens":1000,"output_tokens":7,"cached_input_tokens":500,"cache_write_input_tokens":300}}
`)
	next := agent.Session(`{"thread_id":"thread","usage":{"input_tokens":1000,"output_tokens":7,"cached_input_tokens":500,"cache_write_input_tokens":300}}`)
	conformance.Check(t, codex.New("/tools/codex", "/state/codex"), nil, stream, []agent.Event{
		{Kind: agent.EventSession, Session: "thread"},
		{Kind: agent.EventUsage, Usage: agent.Usage{Tokens: agent.Tokens{Input: 200, Output: 7, CacheRead: 500, CacheWriteUnstated: 300}}},
		{Kind: agent.EventResult, Result: json.RawMessage(`{}`)},
		{Kind: agent.EventEnd, End: agent.EndDone, Resume: &next},
	})
}

func TestFailedTurnDiscardsEarlierMessage(t *testing.T) {
	stream := []byte(`{"type":"thread.started","thread_id":"thread"}
{"type":"item.completed","item":{"type":"agent_message","text":"{\"status\":\"done\"}"}}
{"type":"error","message":"connection lost"}
{"type":"turn.failed","error":{"message":"connection lost"}}
`)
	conformance.Check(t, codex.New("/tools/codex", "/state/codex"), nil, stream, []agent.Event{
		{Kind: agent.EventSession, Session: "thread"},
		{Kind: agent.EventEnd, End: agent.EndFailed},
	})
}

func TestPrepare(t *testing.T) {
	// A resumed launch must apply its own schema and sandbox, even when the
	// earlier run had wider access. It can write results but not the worktree.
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

	session := runResume
	spec.Resume = &session
	spec.Access = agent.ReadOnly
	spec.Dirs = []agent.Dir{{Path: "/work", Access: agent.ReadOnly}, {Path: "/out", Access: agent.Write}}
	resumed, err := harness.Prepare(spec)
	if err != nil {
		t.Fatal(err)
	}
	addDir := slices.Index(resumed.Argv, "--add-dir")
	if addDir < 0 || addDir+1 >= len(resumed.Argv) || resumed.Argv[addDir+1] != "/out" ||
		slices.Contains(resumed.Argv, "/work") || string(resumed.Stdin) != spec.Brief {
		t.Errorf("resumed launch argv = %q, stdin = %q", resumed.Argv, resumed.Stdin)
	}
	if tail := []string{"resume", "--", recordedThread, "-"}; len(resumed.Argv) < len(tail) || !slices.Equal(resumed.Argv[len(resumed.Argv)-len(tail):], tail) {
		t.Errorf("resumed launch argv = %q, want suffix %q", resumed.Argv, tail)
	}

	for _, test := range []struct {
		launch          agent.Launch
		mode            string
		networkExpected bool
	}{
		{fresh, "workspace-write", true},
		{resumed, "workspace-write", false},
	} {
		argv := test.launch.Argv
		for _, arg := range []string{"--model=resolved-model", "model_reasoning_effort=high", "approval_policy=never", test.mode, "sandbox_workspace_write.writable_roots=[]"} {
			if !slices.Contains(argv, arg) {
				t.Errorf("argv = %q, missing %q", argv, arg)
			}
		}
		if got := slices.Contains(argv, "sandbox_workspace_write.network_access=true"); got != test.networkExpected {
			t.Errorf("network access override = %v, want %v", got, test.networkExpected)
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

func TestPrepareNamesLaunchFilesWhereTheProcessSeesThem(t *testing.T) {
	// The adapter writes through the host folder and names the files by the
	// path the sandbox shows, so a sandboxed process can read what the runner wrote.
	harness := codex.New("/tools/codex", "/home/agent/.codex")
	spec := agent.Spec{
		Profile:      agent.Profile{Harness: "codex", Model: "alias", Effort: "high"},
		ModelID:      "resolved-model",
		LaunchDir:    t.TempDir(),
		LaunchPath:   "/launch",
		Access:       agent.ReadOnly,
		ResultSchema: json.RawMessage(`{"type":"object"}`),
	}
	argValue := func(argv []string, name string) string {
		i := slices.Index(argv, name)
		if i < 0 || i+1 >= len(argv) {
			t.Fatalf("argv = %q, missing %s", argv, name)
		}
		return argv[i+1]
	}
	launch, err := harness.Prepare(spec)
	if err != nil {
		t.Fatal(err)
	}
	if got := argValue(launch.Argv, "--output-schema"); got != "/launch/result-schema.json" {
		t.Errorf("--output-schema = %q", got)
	}
	if got := argValue(launch.Argv, "--cd"); got != "/launch" {
		t.Errorf("--cd = %q", got)
	}
	if _, err := os.Stat(filepath.Join(spec.LaunchDir, "result-schema.json")); err != nil {
		t.Errorf("schema is not under the host folder: %v", err)
	}
	if !slices.Equal(launch.Needs.CredentialPaths, []string{"/home/agent/.codex/auth.json"}) ||
		!slices.Equal(launch.Env, []string{"CODEX_HOME=/home/agent/.codex"}) {
		t.Errorf("sign-in = %q, env = %q", launch.Needs.CredentialPaths, launch.Env)
	}

	// Without a sandbox the process sees the folder itself.
	spec.LaunchPath = ""
	launch, err = harness.Prepare(spec)
	if err != nil {
		t.Fatal(err)
	}
	if got := argValue(launch.Argv, "--cd"); got != spec.LaunchDir {
		t.Errorf("--cd = %q, want %q", got, spec.LaunchDir)
	}
}

func TestSignInSecrets(t *testing.T) {
	h := codex.New("/harness/bin/codex", "/state/codex")
	for _, test := range []struct {
		key  string
		want []string
	}{
		{`"sample-api-key"`, []string{"sample-access-token", "sample-refresh-token", "sample-id-token", "sample-api-key"}},
		{`null`, []string{"sample-access-token", "sample-refresh-token", "sample-id-token"}},
		{`""`, []string{"sample-access-token", "sample-refresh-token", "sample-id-token"}},
	} {
		got, err := h.SignInSecrets("/state/codex/auth.json", []byte(`{
			"OPENAI_API_KEY": `+test.key+`,
			"tokens": {
				"access_token": "sample-access-token", "refresh_token": "sample-refresh-token",
				"id_token": "sample-id-token", "account_id": "sample-account"
			},
			"last_refresh": "2026-12-12T00:00:00Z"
		}`))
		if err != nil || !slices.Equal(got, test.want) {
			t.Fatalf("secrets for key %s = %q, %v, want %q", test.key, got, err, test.want)
		}
	}
	if _, err := h.SignInSecrets("", []byte(`{"tokens":`)); err == nil {
		t.Fatal("accepted malformed credentials")
	}
}

func TestPrepareReadOnlyRunnerCommands(t *testing.T) {
	// Using read-only for these roles prevents access to the runner socket.
	h := codex.New("/tools/codex", "/state/codex")
	spec := agent.Spec{
		ModelID:      "model",
		Profile:      agent.Profile{Effort: "low"},
		LaunchDir:    t.TempDir(),
		Access:       agent.ReadOnly,
		ResultSchema: json.RawMessage(`{}`),
		Dirs:         []agent.Dir{{Path: "/work", Access: agent.ReadOnly}},
	}
	const network = "sandbox_workspace_write.network_access=true"
	for _, withCommands := range []bool{false, true} {
		spec.RunnerCommands = withCommands
		launch, err := h.Prepare(spec)
		if err != nil {
			t.Fatal(err)
		}
		args := launch.Argv
		if slices.Contains(args, network) != withCommands || slices.Contains(args, "workspace-write") != withCommands ||
			slices.Contains(args, "sandbox_workspace_write.writable_roots=[]") != withCommands ||
			slices.Contains(args, "read-only") == withCommands || slices.Contains(args, "--add-dir") {
			t.Errorf("runner commands = %v: argv = %q", withCommands, args)
		}
	}
}

func TestPrepareReadOnlyWritableDirs(t *testing.T) {
	h := codex.New("/tools/codex", "/state/codex")
	spec := agent.Spec{
		ModelID:      "model",
		Profile:      agent.Profile{Effort: "low"},
		LaunchDir:    t.TempDir(),
		Access:       agent.ReadOnly,
		ResultSchema: json.RawMessage(`{}`),
		Dirs:         []agent.Dir{{Path: "/work", Access: agent.ReadOnly}, {Path: "/out", Access: agent.Write}},
	}
	for _, withCommands := range []bool{false, true} {
		spec.RunnerCommands = withCommands
		launch, err := h.Prepare(spec)
		if err != nil {
			t.Fatal(err)
		}
		args := launch.Argv
		addDir := slices.Index(args, "--add-dir")
		if addDir < 0 || addDir+1 >= len(args) || args[addDir+1] != "/out" || slices.Contains(args, "/work") ||
			!slices.Contains(args, "workspace-write") || !slices.Contains(args, "sandbox_workspace_write.writable_roots=[]") ||
			slices.Contains(args, "read-only") || slices.Contains(args, "sandbox_workspace_write.network_access=true") != withCommands {
			t.Errorf("runner commands = %v: argv = %q", withCommands, args)
		}
	}
}

func TestCompletedTurnWithoutStructuredAnswer(t *testing.T) {
	for _, message := range []string{"", `{"type":"item.completed","item":{"type":"agent_message","text":"plain text"}}` + "\n"} {
		stream := []byte(`{"type":"thread.started","thread_id":"thread"}` + "\n" + message +
			`{"type":"turn.completed","usage":{"input_tokens":1}}` + "\n")
		conformance.Check(t, codex.New("/tools/codex", "/state/codex"), nil, stream, []agent.Event{
			{Kind: agent.EventSession, Session: "thread"},
			{Kind: agent.EventUsage, Usage: agent.Usage{Tokens: agent.Tokens{Input: 1}}},
			{Kind: agent.EventEnd, End: agent.EndUnavailable},
		})
	}
}

// An upgrade must replay the same slots, including the result slot for
// JSON null, before the runner's durable turn event.
func TestCompletedTurnWithNullAnswerKeepsReplaySlots(t *testing.T) {
	stream := []byte(`{"type":"thread.started","thread_id":"thread"}
{"type":"item.completed","item":{"type":"agent_message","text":"null"}}
{"type":"turn.completed","usage":{"input_tokens":1}}
`)
	resume := agent.Session(`{"thread_id":"thread","usage":{"input_tokens":1,"output_tokens":0,"cached_input_tokens":0,"cache_write_input_tokens":0}}`)
	conformance.Check(t, codex.New("/tools/codex", "/state/codex"), nil, stream, []agent.Event{
		{Kind: agent.EventSession, Session: "thread"},
		{Kind: agent.EventUsage, Usage: agent.Usage{Tokens: agent.Tokens{Input: 1}}},
		{Kind: agent.EventResult, Result: json.RawMessage("null")},
		{Kind: agent.EventEnd, End: agent.EndDone, Resume: &resume},
	})
}
