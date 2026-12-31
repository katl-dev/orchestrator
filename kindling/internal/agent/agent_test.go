package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The fixtures are real streams recorded from Claude Code 2.1.332 and Codex
// 0.172.0: a first run that reads a file and a resumed run of the same session.
// They were trimmed of account details only.
func TestConformance(t *testing.T) {
	tests := []struct {
		name    string
		harness Harness
		fixture string
		want    []Event
	}{
		{
			name:    "claude first run",
			harness: &Claude{},
			fixture: "claude-run.jsonl",
			want: []Event{
				{Kind: EventSession, Session: "11b70ecf-ae2c-4d2a-aba6-fc4c651a87e3"},
				{Kind: EventUsage, Usage: Usage{Model: "claude-haiku-5-5", Input: 4, Output: 456, CacheRead: 32826, CacheWrite: 33147}},
				{Kind: EventResult, Result: json.RawMessage(`{"answer":"hi"}`)},
				{Kind: EventTools, Tools: &ToolObservations{Calls: 2, ReadPaths: []string{"a.txt"}}},
				{Kind: EventEnd},
			},
		},
		{
			// A resumed session reports usage cumulative over both runs, not
			// the 2 input tokens of this run alone.
			name:    "claude resumed run",
			harness: &Claude{},
			fixture: "claude-resume.jsonl",
			want: []Event{
				{Kind: EventSession, Session: "11b70ecf-ae2c-4d2a-aba6-fc4c651a87e3"},
				{Kind: EventUsage, Usage: Usage{Model: "claude-haiku-5-5", Input: 6, Output: 508, CacheRead: 65973, CacheWrite: 33379}},
				{Kind: EventResult, Result: json.RawMessage(`{"answer":"again"}`)},
				{Kind: EventTools, Tools: &ToolObservations{Calls: 1, ReadPaths: []string{}}},
				{Kind: EventEnd},
			},
		},
		{
			name:    "codex first run",
			harness: &Codex{},
			fixture: "codex-run.jsonl",
			want: []Event{
				{Kind: EventSession, Session: "01a23cc5-a297-79f2-9993-e9211bc07e1d"},
				{Kind: EventUsage, Usage: Usage{Input: 19185, Output: 28}},
				{Kind: EventResult, Result: json.RawMessage(`{"answer":"I can’t access ` + "`a.txt`" + ` in this read-only workspace."}`)},
				{Kind: EventTools, Tools: &ToolObservations{}},
				{Kind: EventEnd},
			},
		},
		{
			// Codex counts cached tokens inside input_tokens; they must not be
			// priced twice.
			name:    "codex resumed run",
			harness: &Codex{},
			fixture: "codex-resume.jsonl",
			want: []Event{
				{Kind: EventSession, Session: "01a23cc5-a297-79f2-9993-e9211bc07e1d"},
				{Kind: EventUsage, Usage: Usage{Input: 57621 - 25856, Output: 48, CacheRead: 25856}},
				{Kind: EventResult, Result: json.RawMessage(`{"answer":"three"}`)},
				{Kind: EventTools, Tools: &ToolObservations{}},
				{Kind: EventEnd},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			first := decodeFixture(t, tt.harness, tt.fixture)
			if !reflect.DeepEqual(first, tt.want) {
				t.Errorf("events:\n got %+v\nwant %+v", first, tt.want)
			}
			// A restarted runner decodes the same file again from the start.
			if again := decodeFixture(t, tt.harness, tt.fixture); !reflect.DeepEqual(again, first) {
				t.Errorf("decoding twice differs:\n%+v\n%+v", first, again)
			}
		})
	}
}

// Reject counting event lines instead of call IDs, counting one path for each
// read, or retaining arguments, result text, and non-worktree paths.
func TestRecordedToolObservations(t *testing.T) {
	for _, tt := range []struct {
		harness Harness
		want    string
	}{
		{&Claude{}, `{"calls":8,"read_paths":["a.txt","z.txt"]}`},
		{&Codex{}, `{"calls":5,"read_paths":null}`},
	} {
		t.Run(tt.harness.Name(), func(t *testing.T) {
			var got []string
			for _, e := range decodeFixture(t, tt.harness, tt.harness.Name()+"-tools.jsonl") {
				if e.Kind != EventTools {
					continue
				}
				data, err := json.Marshal(e.Tools)
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, string(data))
			}
			if !slices.Equal(got, []string{tt.want}) {
				t.Errorf("tool observations = %v, want %s", got, tt.want)
			}
			if got := decodeString(t, tt.harness, "unavailable stream\n"); len(got) != 0 {
				t.Errorf("unavailable stream produced events: %+v", got)
			}
		})
	}
}

func TestDecodeFailures(t *testing.T) {
	claudeErr := `{"type":"system","subtype":"init","session_id":"s"}
{"type":"result","subtype":"error_max_turns","is_error":true,"result":"stopped","structured_output":{"x":1},"modelUsage":{}}
`
	got := decodeString(t, &Claude{}, claudeErr)
	want := []Event{
		{Kind: EventSession, Session: "s"},
		{Kind: EventTools, Tools: &ToolObservations{ReadPaths: []string{}}},
		{Kind: EventEnd, Failed: true, Message: "error_max_turns: stopped"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("claude error: got %+v, want %+v", got, want)
	}

	codexErr := `{"type":"thread.started","thread_id":"t"}
not json from a diagnostic
{"type":"turn.failed","error":{"message":"usage limit"}}
`
	got = decodeString(t, &Codex{}, codexErr)
	want = []Event{
		{Kind: EventSession, Session: "t"},
		{Kind: EventTools, Tools: &ToolObservations{}},
		{Kind: EventEnd, Failed: true, Message: "usage limit"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("codex error: got %+v, want %+v", got, want)
	}
}

// A truncated stream, as left by a killed process, has no End event; the
// runner relies on that to tell a finished attempt from a stopped one.
func TestTruncatedStreamHasNoEnd(t *testing.T) {
	for _, h := range []Harness{&Claude{}, &Codex{}} {
		data, err := os.ReadFile(filepath.Join("testdata", h.Name()+"-run.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.SplitAfter(string(data), "\n")
		for _, e := range decodeString(t, h, strings.Join(lines[:len(lines)-2], "")) {
			if e.Kind == EventEnd || e.Kind == EventResult {
				t.Errorf("%s: truncated stream produced %+v", h.Name(), e)
			}
		}
	}
}

func TestCodexPrepareRestatesSchemaOnResume(t *testing.T) {
	dir := t.TempDir()
	spec := Spec{
		Profile:       Profile{"codex", "luna", "low"},
		ModelID:       "m",
		Instructions:  "INSTR",
		Brief:         "BRIEF",
		ResultSchema:  json.RawMessage(`{}`),
		Resume:        "thread-1",
		LaunchHostDir: dir,
	}
	l, err := (&Codex{Bin: "/nix/store/x/bin/codex", Home: "/h"}).Prepare(spec)
	if err != nil {
		t.Fatal(err)
	}
	argv := strings.Join(l.Argv, " ")
	if !strings.Contains(argv, "exec resume thread-1") || !strings.Contains(argv, "--output-schema /launch/result-schema.json") {
		t.Errorf("argv = %s", argv)
	}
	if string(l.Stdin) != "BRIEF" {
		t.Errorf("resumed prompt = %q, want the brief alone", l.Stdin)
	}
	if _, err := os.Stat(filepath.Join(dir, "result-schema.json")); err != nil {
		t.Error(err)
	}
}

func TestParseProfile(t *testing.T) {
	p, err := ParseProfile("claude/opus/medium")
	if err != nil || p != (Profile{"claude", "opus", "medium"}) || p.String() != "claude/opus/medium" {
		t.Errorf("got %v, %v", p, err)
	}
	for _, bad := range []string{"claude/opus", "claude//low", "a/b/c/d"} {
		if _, err := ParseProfile(bad); err == nil {
			t.Errorf("ParseProfile(%q) succeeded", bad)
		}
	}
}

func decodeFixture(t *testing.T, h Harness, name string) []Event {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return decodeString(t, h, string(data))
}

func decodeString(t *testing.T, h Harness, s string) []Event {
	t.Helper()
	var events []Event
	if err := h.Decode(strings.NewReader(s), func(e Event) error {
		events = append(events, e)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return events
}

// A judging role must not read the web pages its author may have read, and an
// authoring role must be able to.
func TestWebToolsFollowSpec(t *testing.T) {
	for _, web := range []bool{false, true} {
		for _, resume := range []string{"", "session"} {
			s := Spec{Web: web, Resume: resume, LaunchHostDir: t.TempDir()}

			claude, err := (&Claude{}).Prepare(s)
			if err != nil {
				t.Fatal(err)
			}
			args := strings.Join(claude.Argv, " ")
			if strings.Contains(args, "WebSearch") != web || strings.Contains(args, "WebFetch") != web {
				t.Errorf("claude web=%v resume=%q: %s", web, resume, args)
			}

			codex, err := (&Codex{}).Prepare(s)
			if err != nil {
				t.Fatal(err)
			}
			want := `web_search="disabled"`
			if web {
				want = `web_search="live"`
			}
			search := slices.Index(codex.Argv, want)
			if search < 1 || codex.Argv[search-1] != "-c" {
				t.Errorf("codex web=%v resume=%q: %q", web, resume, codex.Argv)
			}
		}
	}
}

// An attempt reaches the tracker only if every harness is told about it, on a
// fresh launch and a resumed one. Rejects an adapter that declares the server
// only when it starts a session, or that declares it when none is set.
func TestMCPServerFollowsSpec(t *testing.T) {
	server := &MCPServer{Name: "tracker", URL: "http://127.0.0.1:9/mcp", Token: "secret"}
	for _, set := range []bool{false, true} {
		for _, resume := range []string{"", "session"} {
			s := Spec{Resume: resume, LaunchHostDir: t.TempDir()}
			if set {
				s.MCP = server
			}

			claude, err := (&Claude{}).Prepare(s)
			if err != nil {
				t.Fatal(err)
			}
			i := slices.Index(claude.Argv, "--mcp-config")
			if (i >= 0) != set {
				t.Errorf("claude set=%v resume=%q: %q", set, resume, claude.Argv)
			} else if set {
				// The tracker token must reach Claude without appearing in argv.
				want := `{"mcpServers":{"tracker":{"headers":{"Authorization":"Bearer ${KINDLING_TRACKER_TOKEN}"},"type":"http","url":"http://127.0.0.1:9/mcp"}}}`
				config := claude.Argv[i+1]
				file, ok := strings.CutPrefix(config, LaunchDir+"/")
				if !ok {
					t.Fatalf("claude MCP configuration path = %q, want a file in %s", config, LaunchDir)
				}
				data, err := os.ReadFile(filepath.Join(s.LaunchHostDir, file))
				if err != nil {
					t.Fatal(err)
				}
				if string(data) != want || !slices.Contains(claude.Env, "KINDLING_TRACKER_TOKEN=secret") ||
					strings.Contains(strings.Join(claude.Argv, " "), "secret") {
					t.Errorf("claude tracker configuration did not pass the token through the environment")
				}
			}

			codex, err := (&Codex{}).Prepare(s)
			if err != nil {
				t.Fatal(err)
			}
			url := slices.Contains(codex.Argv, `mcp_servers.tracker.url="http://127.0.0.1:9/mcp"`)
			tokenVar := slices.Contains(codex.Argv, `mcp_servers.tracker.bearer_token_env_var="KINDLING_TRACKER_TOKEN"`)
			env := slices.Contains(codex.Env, "KINDLING_TRACKER_TOKEN=secret")
			if url != set || tokenVar != set || env != set {
				t.Errorf("codex set=%v resume=%q: url=%v var=%v env=%v argv=%q", set, resume, url, tokenVar, env, codex.Argv)
			}
			if strings.Contains(strings.Join(codex.Argv, " "), "secret") {
				t.Errorf("codex argv carries the token: %q", codex.Argv)
			}
			if codex.Argv[len(codex.Argv)-1] != "-" {
				t.Errorf("codex prompt marker not last: %q", codex.Argv)
			}
		}
	}
}
