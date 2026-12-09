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

type webAdapter struct {
	name    string
	harness agent.Harness
	resume  agent.Session
	check   func(*testing.T, []string, bool)
}

func webAdapters() []webAdapter {
	const sessionID = "11b70ecf-ae2c-4d2a-aba6-fc4c651a87e3"
	return []webAdapter{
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
	}
}

func TestWebToolsDisabled(t *testing.T) {
	for _, test := range webAdapters() {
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
						argv := prepareWebLaunch(t, test.name, test.harness, access, false, attempt.resume)
						test.check(t, argv, false)
					})
				}
			}
		})
	}
}

func TestWebSetting(t *testing.T) {
	// Neither the default setting nor the access mode decides web access.
	// Resuming a session also leaves web access controlled by Spec.Web.
	for _, adapter := range webAdapters() {
		for _, access := range []agent.Access{agent.ReadOnly, agent.Write} {
			for _, setting := range []struct {
				name string
				web  bool
			}{{"off", false}, {"on", true}} {
				for _, attempt := range []struct {
					name   string
					resume *agent.Session
				}{
					{name: "fresh"},
					{name: "resume", resume: &adapter.resume},
				} {
					t.Run(adapter.name+"/"+string(access)+"/"+setting.name+"/"+attempt.name, func(t *testing.T) {
						argv := prepareWebLaunch(t, adapter.name, adapter.harness, access, setting.web, attempt.resume)
						adapter.check(t, argv, setting.web)
					})
				}
			}
		}
	}
}

func prepareWebLaunch(t *testing.T, name string, harness agent.Harness, access agent.Access, web bool, resume *agent.Session) []string {
	t.Helper()
	launch, err := harness.Prepare(agent.Spec{
		Profile:      agent.Profile{Harness: name, Effort: "medium"},
		ModelID:      "resolved-model",
		LaunchDir:    t.TempDir(),
		Access:       access,
		ResultSchema: json.RawMessage(`{"type":"object"}`),
		Web:          web,
		Resume:       resume,
	})
	if err != nil {
		t.Fatal(err)
	}
	return launch.Argv
}

func checkClaudeTools(t *testing.T, argv []string, web bool) {
	t.Helper()
	index := slices.Index(argv, "--tools")
	if index < 0 || index+1 >= len(argv) || slices.Contains(argv[index+1:], "--tools") {
		t.Fatal("launch requires one explicit built-in tool list")
	}
	tools := strings.Split(argv[index+1], ",")
	slices.Sort(tools)
	want := []string{"Bash", "Edit", "Glob", "Grep", "Read", "Write"}
	if web {
		want = []string{"Bash", "Edit", "Glob", "Grep", "Read", "WebFetch", "WebSearch", "Write"}
	}
	if !slices.Equal(tools, want) {
		t.Errorf("launch tools = %v, want %v", tools, want)
	}
}

func checkCodexWebSearch(t *testing.T, argv []string, web bool) {
	t.Helper()
	if slices.Contains(argv, "--search") {
		t.Fatal("launch uses the --search override")
	}

	var settings, hostedSearchPolicies []string
	for i, arg := range argv {
		if arg != "-c" || i+1 >= len(argv) {
			continue
		}
		value := argv[i+1]
		switch {
		case strings.HasPrefix(value, "web_search="):
			settings = append(settings, value)
		case strings.HasPrefix(value, "features.hosted_search_policy="):
			hostedSearchPolicies = append(hostedSearchPolicies, value)
		}
	}
	want := `web_search="disabled"`
	if web {
		want = `web_search="live"`
	}
	if len(settings) != 1 || settings[0] != want {
		t.Errorf("launch web search settings = %q, want exactly [%q]", settings, want)
	}
	const wantPolicy = "features.hosted_search_policy=false"
	if len(hostedSearchPolicies) != 1 || hostedSearchPolicies[0] != wantPolicy {
		t.Errorf("launch hosted search policies = %q, want exactly [%q]", hostedSearchPolicies, wantPolicy)
	}
}
