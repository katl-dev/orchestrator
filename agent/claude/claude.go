// Package claude adapts the Claude Code CLI to the agent harness contract.
package claude

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/agent"
)

// Harness runs Claude Code with a runner-managed configuration directory.
type Harness struct {
	executable string
	configDir  string
}

var (
	_ agent.Harness      = (*Harness)(nil)
	_ agent.SignInReader = (*Harness)(nil)
)

func (*Harness) SignInSecrets(_ string, contents []byte) ([]string, error) {
	var credentials struct {
		OAuth struct {
			AccessToken  string `json:"accessToken"`
			RefreshToken string `json:"refreshToken"`
		} `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal(contents, &credentials); err != nil {
		return nil, err
	}
	values := []string{credentials.OAuth.AccessToken, credentials.OAuth.RefreshToken}
	return slices.DeleteFunc(values, func(value string) bool { return value == "" }), nil
}

// New takes the absolute sandbox paths to the CLI and its persistent configuration directory.
func New(executable, configDir string) *Harness {
	return &Harness{executable: executable, configDir: configDir}
}

func (*Harness) Capabilities() agent.Capabilities {
	return agent.Capabilities{
		Efforts:                []string{"low", "medium", "high", "xhigh", "max"},
		Resume:                 true,
		CompactionEvents:       true,
		RequestUsage:           true,
		NativeStructuredResult: true,
		SubagentControl:        true,
		PlanUsage:              true,

		// Deliberate duplication: agent/agent.go sets defaultCommandWait to two
		// minutes as fallback policy. This value comes from Claude Code's Bash
		// default. Share a value if the same configuration controls both waits.
		CommandWait: 2 * time.Minute,
	}
}

func (h *Harness) Prepare(spec agent.Spec) (agent.Launch, error) {
	launch, err := h.baseLaunch()
	if err != nil {
		return agent.Launch{}, err
	}
	if strings.TrimSpace(spec.ModelID) == "" {
		return agent.Launch{}, fmt.Errorf("resolved model ID is required for Claude Code")
	}
	if !slices.Contains(h.Capabilities().Efforts, spec.Profile.Effort) {
		return agent.Launch{}, fmt.Errorf("unsupported Claude Code effort %q", spec.Profile.Effort)
	}
	if !json.Valid(spec.ResultSchema) {
		return agent.Launch{}, fmt.Errorf("valid JSON result schema is required for Claude Code")
	}

	if spec.Access != agent.ReadOnly && spec.Access != agent.Write {
		return agent.Launch{}, fmt.Errorf("unsupported Claude Code access %q", spec.Access)
	}

	// Both modes need Bash to invoke repository commands. The runner's
	// mounts enforce filesystem access. Delegation is excluded, and web
	// search and fetch are available only when Spec.Web is set.
	tools := "Glob,Grep,Read,Bash,Edit,Write"
	if spec.Web {
		tools += ",WebSearch,WebFetch"
	}
	argv := []string{
		h.executable,
		"--print",
		"--output-format",
		"stream-json",
		"--verbose",
		"--model",
		spec.ModelID,
		"--effort",
		spec.Profile.Effort,
		"--json-schema",
		string(spec.ResultSchema),
		"--append-system-prompt",
		spec.Instructions,
		"--exclude-dynamic-system-prompt-sections",
		"--permission-mode",
		"bypassPermissions",
		"--tools",
		tools,
	}
	argv = append(argv, isolatedConfigFlags()...)
	if server := spec.ToolServer; server != nil {
		if len(server.Command) == 0 {
			return agent.Launch{}, fmt.Errorf("tool server command is required")
		}
		type stdioServer struct {
			Type    string   `json:"type"`
			Command string   `json:"command"`
			Args    []string `json:"args,omitempty"`
		}
		config, err := json.Marshal(map[string]map[string]stdioServer{
			"mcpServers": {server.Name: {Type: "stdio", Command: server.Command[0], Args: server.Command[1:]}},
		})
		if err != nil {
			return agent.Launch{}, fmt.Errorf("encode Claude Code MCP config: %w", err)
		}
		argv = append(argv, "--mcp-config", string(config))
	}
	argv = append(argv, "--no-chrome")
	if spec.Resume != nil {
		if *spec.Resume == "" {
			return agent.Launch{}, fmt.Errorf("session ID is required to resume Claude Code")
		}
		argv = append(argv, "--resume", string(*spec.Resume))
	}
	for _, dir := range spec.Dirs {
		argv = append(argv, "--add-dir", dir.Path)
	}

	launch.Argv = argv
	launch.Stdin = []byte(spec.Brief)
	return launch, nil
}

func isolatedConfigFlags() []string {
	return []string{"--setting-sources", "", "--strict-mcp-config"}
}

func (h *Harness) baseLaunch() (agent.Launch, error) {
	if !filepath.IsAbs(h.executable) {
		return agent.Launch{}, fmt.Errorf("executable for Claude Code must be an absolute sandbox path")
	}
	if !filepath.IsAbs(h.configDir) {
		return agent.Launch{}, fmt.Errorf("configuration directory for Claude Code must be an absolute sandbox path")
	}
	return agent.Launch{
		Env: []string{
			"CLAUDE_CONFIG_DIR=" + h.configDir,
			"CLAUDE_CODE_DISABLE_GIT_INSTRUCTIONS=1",
			"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
			"ENABLE_CLAUDEAI_MCP_SERVERS=false",
		},
		Needs: agent.SandboxNeeds{
			CredentialPaths:     []string{filepath.Join(h.configDir, ".credentials.json")},
			NetworkDestinations: []string{"api.anthropic.com", "platform.claude.com"},
		},
	}, nil
}
