package agent

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Codex drives `codex exec` with a JSON event stream.
//
// Codex keeps its sign-in and its sessions in one directory, so each attempt
// mounts the user's CODEX_HOME. --ignore-user-config keeps the user's
// config.toml, and with it their MCP servers and model defaults, out of the
// attempt; the global AGENTS.md in that directory still reaches it.
type Codex struct {
	Bin  string // absolute path under /nix/store
	Home string // host CODEX_HOME
}

func (c *Codex) Name() string { return "codex" }

func (c *Codex) versionCommand() []string { return []string{c.Bin, "--version"} }

func (c *Codex) parseVersion(output string) string {
	fields := strings.Fields(output)
	if len(fields) == 2 && fields[0] == "codex-cli" {
		return fields[1]
	}
	return ""
}

func (c *Codex) Capabilities() Capabilities {
	return Capabilities{Efforts: []string{"low", "medium", "high", "xhigh", "max"}, Resume: true}
}

func (c *Codex) Prepare(s Spec) (Launch, error) {
	const schemaName = "result-schema.json"
	if err := os.WriteFile(filepath.Join(s.LaunchHostDir, schemaName), s.ResultSchema, 0o644); err != nil {
		return Launch{}, fmt.Errorf("write result schema: %w", err)
	}

	argv := []string{c.Bin, "exec"}
	prompt := s.Instructions + "\n\n" + s.Brief
	if s.Resume != "" {
		// The session already holds the instructions.
		argv = append(argv, "resume", s.Resume)
		prompt = s.Brief
	}
	search := "disabled"
	if s.Web {
		search = "live"
	}
	argv = append(argv,
		"--json",
		"--skip-git-repo-check",
		"--ignore-user-config",
		"--ignore-rules",
		"-m", s.ModelID,
		"-c", "model_reasoning_effort="+s.Profile.Effort,
		"-c", `web_search="`+search+`"`,
		"-c", "check_for_update_on_startup=false",
		// The resumed run must restate the schema: Codex enforces it per run.
		"--output-schema", path.Join(LaunchDir, schemaName),
		// The sandbox is the boundary. Codex's own sandbox would need to nest
		// bubblewrap inside ours.
		"--dangerously-bypass-approvals-and-sandbox",
		"-", // read the prompt from stdin
	)
	home := path.Join(HomeDir, ".codex")
	env := []string{"CODEX_HOME=" + home}
	if s.MCP != nil {
		// The token travels in the environment so that it is not in the
		// process list.
		prefix := "mcp_servers." + s.MCP.Name
		argv = slices.Insert(argv, len(argv)-1,
			"-c", prefix+`.url="`+s.MCP.URL+`"`,
			"-c", prefix+`.bearer_token_env_var="`+trackerTokenVar+`"`)
		env = append(env, trackerTokenVar+"="+s.MCP.Token)
	}
	return Launch{
		Argv:  argv,
		Env:   env,
		Stdin: []byte(prompt),
		Needs: Needs{
			Mounts:  []Mount{{Host: c.Home, Sandbox: home, Write: true}},
			Network: true,
		},
	}, nil
}

type codexLine struct {
	Type     string `json:"type"`
	ThreadID string `json:"thread_id"`
	Item     struct {
		ID   string `json:"id"`
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"item"`
	Usage struct {
		InputTokens       int64 `json:"input_tokens"`
		CachedInputTokens int64 `json:"cached_input_tokens"`
		CacheWriteTokens  int64 `json:"cache_write_input_tokens"`
		OutputTokens      int64 `json:"output_tokens"`
	} `json:"usage"`
	Error struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (c *Codex) Decode(stream io.Reader, emit func(Event) error) error {
	var lastMessage string
	// The exec stream reports commands and other tool items but has no
	// explicit file-read item. Command text never establishes a read path.
	tools := toolObserver{calls: map[string]struct{}{}}
	return tools.decode(stream, emit, func(raw []byte, emit func(Event) error) error {
		var l codexLine
		if err := json.Unmarshal(raw, &l); err != nil {
			return nil
		}
		switch l.Type {
		case "thread.started":
			return emit(Event{Kind: EventSession, Session: l.ThreadID})
		case "item.started", "item.updated", "item.completed":
			switch l.Item.Type {
			case "command_execution", "file_change", "mcp_tool_call", "collab_tool_call", "web_search":
				tools.call(l.Item.ID)
			}
			if l.Type == "item.completed" && l.Item.Type == "agent_message" {
				lastMessage = l.Item.Text
			}
		case "turn.completed":
			// Usage is cumulative over the thread, including earlier runs of a
			// resumed one. input_tokens includes the cached and cache-write
			// tokens; Codex does not name the model.
			u := l.Usage
			if err := emit(Event{
				Kind: EventUsage,
				Usage: Usage{
					Input:      max(u.InputTokens-u.CachedInputTokens-u.CacheWriteTokens, 0),
					Output:     u.OutputTokens,
					CacheRead:  u.CachedInputTokens,
					CacheWrite: u.CacheWriteTokens,
				},
			}); err != nil {
				return err
			}
			if json.Valid([]byte(lastMessage)) {
				if err := emit(Event{Kind: EventResult, Result: json.RawMessage(lastMessage)}); err != nil {
					return err
				}
			}
			return emit(Event{Kind: EventEnd})
		case "turn.failed":
			return emit(Event{Kind: EventEnd, Failed: true, Message: l.Error.Message})
		}
		return nil
	})
}
