package conformance_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/claude"
	"github.com/katl-dev/orchestrator/agent/codex"
)

func TestWebToolsDisabled(t *testing.T) {
	const sessionID = "11b70ecf-ae2c-4d2a-aba6-fc4c651a87e3"
	for _, test := range []struct {
		name    string
		harness agent.Harness
		resume  agent.Session
		check   func(*testing.T, []string)
	}{
		{
			name:    "claude",
			harness: claude.New("/tools/claude", "/state/claude"),
			resume:  sessionID,
			check:   checkClaudeTools,
		},
		{
			name:    "codex",
			harness: codex.New("/tools/codex", "/state/codex"),
			resume:  `{"thread_id":"` + sessionID + `","usage":{}}`,
			check:   checkCodexWebSearch,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Either access mode could accidentally fall back to the harness's
			// defaults on a fresh launch or when resuming a session.
			for _, access := range []agent.Access{agent.ReadOnly, agent.Write} {
				for _, attempt := range []struct {
					name   string
					resume *agent.Session
				}{
					{name: "fresh"},
					{name: "resume", resume: &test.resume},
				} {
					t.Run(string(access)+"/"+attempt.name, func(t *testing.T) {
						launch, err := test.harness.Prepare(agent.Spec{
							Profile:      agent.Profile{Harness: test.name, Effort: "medium"},
							ModelID:      "resolved-model",
							LaunchDir:    t.TempDir(),
							Access:       access,
							Resume:       attempt.resume,
							ResultSchema: json.RawMessage(`{"type":"object"}`),
						})
						if err != nil {
							t.Fatal(err)
						}

						test.check(t, launch.Argv)
					})
				}
			}
		})
	}
}

func checkClaudeTools(t *testing.T, argv []string) {
	t.Helper()
	index := slices.Index(argv, "--tools")
	if index < 0 || index+1 >= len(argv) || slices.Contains(argv[index+2:], "--tools") {
		t.Fatal("launch requires one explicit built-in tool list")
	}
	tools := strings.Split(argv[index+1], ",")
	slices.Sort(tools)
	want := []string{"Bash", "Edit", "Glob", "Grep", "Read", "Write"}
	if !slices.Equal(tools, want) {
		t.Errorf("launch tools = %v, want %v", tools, want)
	}
}

func checkCodexWebSearch(t *testing.T, argv []string) {
	t.Helper()
	if slices.Contains(argv, "--search") {
		t.Fatal("launch enables live web search")
	}

	disabled := false
	for i, arg := range argv {
		if arg != "-c" || i+1 == len(argv) || !strings.HasPrefix(argv[i+1], "web_search=") {
			continue
		}
		if argv[i+1] != `web_search="disabled"` {
			t.Fatalf("launch sets %q, want web search disabled", argv[i+1])
		}
		disabled = true
	}
	if !disabled {
		t.Error("launch lacks an explicit disabled web search setting")
	}
}
