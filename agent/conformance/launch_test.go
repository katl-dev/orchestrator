package conformance_test

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/claude"
	"github.com/katl-dev/orchestrator/agent/codex"
	"github.com/katl-dev/orchestrator/agent/fake"
)

type webAdapter struct {
	name    string
	harness agent.Harness
	resume  agent.Session
	check   func(*testing.T, []string, bool)
}

// Reject server declarations that disappear on resume, vary with access, or
// leave other MCP servers enabled.
func TestToolServerLaunch(t *testing.T) {
	const fakeSession agent.Session = "saved"
	adapters := append(webAdapters(), webAdapter{
		name:    "fake",
		harness: fake.New("/tools/fake-harness", nil).WithResume(fakeSession, nil),
		resume:  fakeSession,
	})
	server := &agent.ToolServer{
		Name:           "tracker",
		Command:        []string{"/tools/tracker test", `a"b`, `c\d`},
		Tools:          []string{"search_issues", "read_issue", "read_diff"},
		MaxResultBytes: 1 << 20,
	}
	for _, adapter := range adapters {
		for _, access := range []agent.Access{agent.ReadOnly, agent.Write} {
			for _, attempt := range []struct {
				name   string
				resume *agent.Session
			}{{"fresh", nil}, {"resume", &adapter.resume}} {
				for _, setting := range []struct {
					name   string
					server *agent.ToolServer
				}{{"none", nil}, {"declared", server}} {
					t.Run(adapter.name+"/"+string(access)+"/"+attempt.name+"/"+setting.name, func(t *testing.T) {
						launch, err := adapter.harness.Prepare(agent.Spec{
							Profile:      agent.Profile{Harness: adapter.name, Effort: "medium"},
							ModelID:      "resolved-model",
							LaunchDir:    t.TempDir(),
							Access:       access,
							ResultSchema: json.RawMessage(`{"type":"object"}`),
							Resume:       attempt.resume,
							ToolServer:   setting.server,
						})
						if err != nil {
							t.Fatal(err)
						}
						switch adapter.name {
						case "claude":
							checkClaudeToolServer(t, launch.Argv, setting.server)
						case "codex":
							checkCodexToolServer(t, launch.Argv, setting.server)
						case "fake":
							checkFakeToolServer(t, launch.Argv, setting.server)
						}
					})
				}
			}
		}
	}
}

func checkClaudeToolServer(t *testing.T, argv []string, want *agent.ToolServer) {
	t.Helper()
	if !slices.Contains(argv, "--strict-mcp-config") {
		t.Fatal("Claude launch allows configuration from other MCP sources")
	}
	index := slices.Index(argv, "--mcp-config")
	if want == nil {
		if index >= 0 {
			t.Fatalf("unexpected MCP config: %q", argv[index:])
		}
		return
	}
	if index < 0 || index+2 >= len(argv) || !strings.HasPrefix(argv[index+2], "--") ||
		slices.Contains(argv[index+1:], "--mcp-config") {
		t.Fatalf("want one inline MCP config terminated by a flag, got %q", argv)
	}
	type stdio struct {
		Type    string
		Command string
		Args    []string
	}
	var config struct{ MCPServers map[string]stdio }
	if err := json.Unmarshal([]byte(argv[index+1]), &config); err != nil {
		t.Fatal(err)
	}
	expected := map[string]stdio{want.Name: {Type: "stdio", Command: want.Command[0], Args: want.Command[1:]}}
	if !reflect.DeepEqual(config.MCPServers, expected) {
		t.Errorf("Claude MCP servers = %+v, want %+v", config.MCPServers, expected)
	}
}

func checkCodexToolServer(t *testing.T, argv []string, want *agent.ToolServer) {
	t.Helper()
	if !slices.Contains(argv, "--ignore-user-config") {
		t.Fatal("Codex launch allows user MCP configuration")
	}
	resume := slices.Index(argv, "resume")
	var overrides []string
	for i, arg := range argv {
		if arg != "-c" || i+1 == len(argv) {
			continue
		}
		setting := argv[i+1]
		if strings.HasPrefix(setting, "mcp_servers") || strings.HasPrefix(setting, "features.apps") ||
			strings.HasPrefix(setting, "features.plugins") {
			if resume >= 0 && i > resume {
				t.Fatalf("override %q appears after resume", setting)
			}
			overrides = append(overrides, setting)
		}
	}
	type stdio struct {
		Command  string
		Args     []string
		Approval string `toml:"default_tools_approval_mode"`
		Tools    map[string]struct {
			Limit int `toml:"output_token_limit"`
		}
	}
	var config struct {
		Servers  map[string]stdio `toml:"mcp_servers"`
		Features struct{ Apps, Plugins *bool }
	}
	meta, err := toml.Decode(strings.Join(overrides, "\n"), &config)
	if err != nil {
		t.Fatal(err)
	}
	if unknown := meta.Undecoded(); len(unknown) != 0 {
		t.Errorf("unexpected MCP settings: %v", unknown)
	}
	if config.Features.Apps == nil || *config.Features.Apps || config.Features.Plugins == nil || *config.Features.Plugins {
		t.Error("Codex launch must explicitly disable apps and plugins")
	}
	if want == nil {
		if len(config.Servers) != 0 {
			t.Errorf("unexpected MCP servers: %+v", config.Servers)
		}
		return
	}
	server := config.Servers[want.Name]
	if len(config.Servers) != 1 || server.Command != want.Command[0] ||
		!slices.Equal(server.Args, want.Command[1:]) || server.Approval != "approve" || len(server.Tools) != len(want.Tools) {
		t.Fatalf("unexpected Codex MCP config: %+v", config.Servers)
	}
	for _, tool := range want.Tools {
		if limit := server.Tools[tool].Limit; limit != want.MaxResultBytes/4 {
			t.Errorf("Codex limit for %s = %d, want %d", tool, limit, want.MaxResultBytes/4)
		}
	}
}

func checkFakeToolServer(t *testing.T, argv []string, want *agent.ToolServer) {
	t.Helper()
	index := slices.Index(argv, "-tool-server")
	if want == nil {
		if index >= 0 {
			t.Fatalf("unexpected tool server: %q", argv[index:])
		}
		return
	}
	if index < 0 || index+1 >= len(argv) || slices.Contains(argv[index+1:], "-tool-server") {
		t.Fatalf("want one tool server, got %q", argv)
	}
	var server agent.ToolServer
	if err := json.Unmarshal([]byte(argv[index+1]), &server); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(&server, want) {
		t.Errorf("fake tool server = %+v, want %+v", server, want)
	}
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
