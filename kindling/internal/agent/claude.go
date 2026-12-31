package agent

import (
	"encoding/json"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

const trackerTokenVar = "KINDLING_TRACKER_TOKEN"

// Claude drives Claude Code in print mode with a JSON event stream.
//
// Each attempt sees a configuration directory owned by kindling, not the
// user's, so the user's hooks, plugins, MCP servers and instructions never
// reach an attempt. Sessions accumulate there, which is what makes resume
// work. The sign-in is the user's credentials file, mounted into it.
type Claude struct {
	Bin         string // absolute path under /nix/store
	ConfigDir   string // host directory owned by kindling
	Credentials string // host path of the user's .credentials.json
}

func (c *Claude) Name() string { return "claude" }

func (c *Claude) versionCommand() []string { return []string{c.Bin, "--version"} }

func (c *Claude) parseVersion(output string) string {
	version, ok := strings.CutSuffix(strings.TrimSpace(output), " (Claude Code)")
	if ok && len(strings.Fields(version)) == 1 {
		return version
	}
	return ""
}

func (c *Claude) Capabilities() Capabilities {
	return Capabilities{Efforts: []string{"low", "medium", "high", "xhigh", "max"}, Resume: true}
}

func (c *Claude) Prepare(s Spec) (Launch, error) {
	configDir := path.Join(HomeDir, ".claude")
	tools := "Bash,Edit,Glob,Grep,Read,Write"
	if s.Web {
		tools += ",WebFetch,WebSearch"
	}
	argv := []string{
		c.Bin,
		"-p",
		"--output-format",
		"stream-json",
		"--verbose",
		"--model",
		s.ModelID,
		"--effort",
		s.Profile.Effort,
		"--json-schema",
		string(s.ResultSchema),
		// The sandbox is the boundary; permission prompts would only stall a
		// headless attempt.
		"--permission-mode",
		"bypassPermissions",
		"--strict-mcp-config",
		// Every tool's definition is part of the prompt each turn pays for,
		// so an attempt gets only the tools a role uses. The sandbox, not
		// this list, decides what an attempt may change.
		"--tools",
		tools,
		// Keeps the system prompt identical across attempts, so one
		// attempt's cached prefix serves the next while it is warm.
		"--exclude-dynamic-system-prompt-sections",
		"--append-system-prompt",
		s.Instructions,
	}
	var trackerEnv []string
	if s.MCP != nil {
		const configName = "tracker.mcp.json"
		cfg, err := json.Marshal(map[string]any{"mcpServers": map[string]any{s.MCP.Name: map[string]any{
			"type":    "http",
			"url":     s.MCP.URL,
			"headers": map[string]string{"Authorization": "Bearer ${" + trackerTokenVar + "}"},
		}}})
		if err != nil {
			return Launch{}, err
		}
		if err := os.WriteFile(filepath.Join(s.LaunchHostDir, configName), cfg, 0o600); err != nil {
			return Launch{}, err
		}
		argv = append(argv, "--mcp-config", path.Join(LaunchDir, configName))
		trackerEnv = []string{trackerTokenVar + "=" + s.MCP.Token}
	}
	if s.Resume != "" {
		argv = append(argv, "--resume", s.Resume)
	}
	return Launch{
		Argv: argv,
		Env: append([]string{
			"CLAUDE_CONFIG_DIR=" + configDir,
			"CLAUDE_CODE_DISABLE_GIT_INSTRUCTIONS=1",
			"DISABLE_AUTOUPDATER=1",
			// A subscription defaults to a one-hour cache, whose writes cost
			// twice the input rate against 1.25 times for five minutes. An
			// attempt's turns and check rounds come minutes apart; the hour
			// pays off only for a fix resumed after CI, which most changes
			// never need.
			"CLAUDE_CODE_PROMPT_CACHE_TTL=5m",
		}, trackerEnv...),
		Stdin: []byte(s.Brief),
		Needs: Needs{
			Mounts: []Mount{
				{Host: c.ConfigDir, Sandbox: configDir, Write: true},
				{Host: c.Credentials, Sandbox: path.Join(configDir, ".credentials.json"), Write: true},
			},
			Network: true,
		},
	}, nil
}

type claudeLine struct {
	Type             string          `json:"type"`
	Subtype          string          `json:"subtype"`
	SessionID        string          `json:"session_id"`
	IsError          bool            `json:"is_error"`
	Result           string          `json:"result"`
	StructuredOutput json.RawMessage `json:"structured_output"`
	Message          json.RawMessage `json:"message"`
	ModelUsage       map[string]struct {
		InputTokens              int64 `json:"inputTokens"`
		OutputTokens             int64 `json:"outputTokens"`
		CacheReadInputTokens     int64 `json:"cacheReadInputTokens"`
		CacheCreationInputTokens int64 `json:"cacheCreationInputTokens"`
	} `json:"modelUsage"`
}

func (c *Claude) Decode(stream io.Reader, emit func(Event) error) error {
	tools := toolObserver{calls: map[string]struct{}{}, readPaths: map[string]struct{}{}}
	reads := map[string]string{}
	return tools.decode(stream, emit, func(raw []byte, emit func(Event) error) error {
		var l claudeLine
		if err := json.Unmarshal(raw, &l); err != nil {
			return nil
		}
		switch {
		case l.Type == "system" && l.Subtype == "init":
			return emit(Event{Kind: EventSession, Session: l.SessionID})
		case l.Type == "system" && l.Subtype == "compact_boundary":
			return emit(Event{Kind: EventCompaction})
		case l.Type == "assistant" || l.Type == "user":
			observeClaudeTools(l, &tools, reads)
		case l.Type == "result":
			return c.decodeResult(l, emit)
		}
		return nil
	})
}

func observeClaudeTools(l claudeLine, tools *toolObserver, reads map[string]string) {
	var message struct {
		Content []struct {
			Type      string          `json:"type"`
			ID        string          `json:"id"`
			Name      string          `json:"name"`
			Input     json.RawMessage `json:"input"`
			ToolUseID string          `json:"tool_use_id"`
			IsError   bool            `json:"is_error"`
		} `json:"content"`
	}
	if err := json.Unmarshal(l.Message, &message); err != nil {
		return
	}
	for _, block := range message.Content {
		switch {
		case l.Type == "assistant" && (block.Type == "tool_use" || block.Type == "server_tool_use"):
			tools.call(block.ID)
			if block.Name == "Read" && block.ID != "" {
				var input struct {
					FilePath string `json:"file_path"`
				}
				if json.Unmarshal(block.Input, &input) == nil {
					if name := worktreeReadPath(input.FilePath); name != "" {
						reads[block.ID] = name
					}
				}
			}
		case l.Type == "user" && block.Type == "tool_result" && !block.IsError:
			// A reported Read counts as a call even if it failed. Only a
			// successful result is evidence that the file was opened.
			if name := reads[block.ToolUseID]; name != "" {
				tools.readPaths[name] = struct{}{}
			}
		}
	}
}

// decodeResult handles the final line. modelUsage is cumulative over the
// session, including earlier runs of a resumed one.
func (c *Claude) decodeResult(l claudeLine, emit func(Event) error) error {
	models := make([]string, 0, len(l.ModelUsage))
	for m := range l.ModelUsage {
		models = append(models, m)
	}
	sort.Strings(models)
	for _, m := range models {
		u := l.ModelUsage[m]
		if err := emit(Event{
			Kind: EventUsage,
			Usage: Usage{
				Model:      m,
				Input:      u.InputTokens,
				Output:     u.OutputTokens,
				CacheRead:  u.CacheReadInputTokens,
				CacheWrite: u.CacheCreationInputTokens,
			},
		}); err != nil {
			return err
		}
	}
	if !l.IsError && len(l.StructuredOutput) > 0 && string(l.StructuredOutput) != "null" {
		if err := emit(Event{Kind: EventResult, Result: l.StructuredOutput}); err != nil {
			return err
		}
	}
	end := Event{Kind: EventEnd, Failed: l.IsError}
	if l.IsError {
		end.Message = l.Subtype + ": " + l.Result
	}
	return emit(end)
}
