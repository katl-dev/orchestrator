// Package codex adapts the Codex CLI to the agent harness contract.
package codex

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/agent"
)

// Harness prepares and decodes non-interactive Codex attempts.
type Harness struct {
	executable string
	home       string
}

var (
	_ agent.Harness      = (*Harness)(nil)
	_ agent.SignInReader = (*Harness)(nil)
)

func (*Harness) SignInSecrets(_ string, contents []byte) ([]string, error) {
	var auth struct {
		APIKey string `json:"OPENAI_API_KEY"`
		Tokens struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
			IDToken      string `json:"id_token"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(contents, &auth); err != nil {
		return nil, err
	}
	values := []string{auth.Tokens.AccessToken, auth.Tokens.RefreshToken, auth.Tokens.IDToken, auth.APIKey}
	return slices.DeleteFunc(values, func(value string) bool { return value == "" }), nil
}

// New takes the sandbox-visible paths to the CLI and its runner-managed home.
func New(executable, home string) *Harness {
	return &Harness{executable: executable, home: home}
}

func (*Harness) Capabilities() agent.Capabilities {
	return agent.Capabilities{
		Efforts:                []string{"low", "medium", "high", "xhigh", "max", "ultra"},
		Resume:                 true,
		NativeStructuredResult: true,
		ReadOnlyAccess:         true,
		SubagentControl:        true,
		PlanUsage:              true,
		CommandWait:            10 * time.Second,
	}
}

func (h *Harness) Prepare(spec agent.Spec) (agent.Launch, error) {
	if !h.absolutePaths() || !filepath.IsAbs(spec.LaunchDir) {
		return agent.Launch{}, errors.New("executable, home and launch directory must be absolute paths for Codex")
	}
	if strings.TrimSpace(spec.ModelID) == "" {
		return agent.Launch{}, errors.New("resolved model ID is required for Codex")
	}
	if !slices.Contains(h.Capabilities().Efforts, spec.Profile.Effort) {
		return agent.Launch{}, fmt.Errorf("unsupported Codex effort %q", spec.Profile.Effort)
	}
	if !json.Valid(spec.ResultSchema) {
		return agent.Launch{}, errors.New("valid JSON result schema is required for Codex")
	}

	// The file is written where the runner sees the folder and named where the process does.
	schemaFile := filepath.Join(spec.LaunchDir, "result-schema.json")
	schema := filepath.Join(spec.LaunchSeen(), "result-schema.json")
	search := "disabled"
	if spec.Web {
		search = "live"
	}
	argv := []string{
		h.executable,
		"exec",
		"--json",
		"--skip-git-repo-check",
		"--ignore-user-config",
		"--ignore-rules",
		"--cd",
		spec.LaunchSeen(),
		"--model=" + spec.ModelID,
		"--output-schema",
		schema,
		"-c",
		"model_reasoning_effort=" + spec.Profile.Effort,
		"-c",
		"approval_policy=never",
		"-c",
		"allow_login_shell=false",
	}
	argv = append(argv, authOverrides()...)
	argv = append(argv,
		"-c", `web_search="`+search+`"`,
		// Keep explicit web_search settings authoritative on harnesses with this feature.
		"-c", "features.hosted_search_policy=false",
		"-c", "features.multi_agent=false",
		"-c", "features.multi_agent_v2=false",
		"-c", "features.goals=false",
		"-c", "features.hooks=false",
		"-c", "features.apps=false",
		"-c", "features.plugins=false",
	)
	switch spec.Access {
	case agent.ReadOnly:
		// The runner mounts the worktree and launch directory read-only.
		// Workspace-write lets commands reach the runner socket and declared writable directories.
		if spec.RunnerCommands || slices.ContainsFunc(spec.Dirs, func(dir agent.Dir) bool {
			return dir.Access == agent.Write
		}) {
			argv = append(argv, "--sandbox", "workspace-write", "-c", "sandbox_workspace_write.writable_roots=[]")
		} else {
			argv = append(argv, "--sandbox", "read-only")
		}
		if spec.RunnerCommands {
			argv = append(argv, "-c", "sandbox_workspace_write.network_access=true")
		}
	case agent.Write:
		argv = append(argv, "--sandbox", "workspace-write", "-c", "sandbox_workspace_write.writable_roots=[]",
			"-c", "sandbox_workspace_write.network_access=true")
	default:
		return agent.Launch{}, fmt.Errorf("unsupported Codex access %q", spec.Access)
	}
	for _, dir := range spec.Dirs {
		if dir.Access == agent.Write {
			argv = append(argv, "--add-dir", dir.Path)
		}
	}

	if server := spec.ToolServer; server != nil {
		if len(server.Command) == 0 {
			return agent.Launch{}, errors.New("tool server command is required")
		}
		prefix := "mcp_servers." + server.Name + "."
		command, err := json.Marshal(server.Command[0])
		if err != nil {
			return agent.Launch{}, fmt.Errorf("encode Codex MCP command: %w", err)
		}
		argv = append(argv, "-c", prefix+"command="+string(command),
			"-c", prefix+`default_tools_approval_mode="approve"`)
		if len(server.Command) > 1 {
			args, err := json.Marshal(server.Command[1:])
			if err != nil {
				return agent.Launch{}, fmt.Errorf("encode Codex MCP arguments: %w", err)
			}
			argv = append(argv, "-c", prefix+"args="+string(args))
		}
		for _, tool := range server.Tools {
			argv = append(argv, "-c", fmt.Sprintf("%stools.%s.output_token_limit=%d", prefix, tool, server.MaxResultBytes/4))
		}
	}

	prompt := spec.Instructions + "\n\n" + spec.Brief
	if spec.Resume != nil {
		previous, err := parseResume(*spec.Resume)
		if err != nil {
			return agent.Launch{}, err
		}
		argv = append(argv, "resume", "--", string(previous.ThreadID))
		prompt = spec.Brief
	}
	argv = append(argv, "-")

	if err := writeSchema(schemaFile, spec.ResultSchema); err != nil {
		return agent.Launch{}, fmt.Errorf("write Codex result schema: %w", err)
	}
	launch := h.baseLaunch()
	launch.Argv = argv
	launch.Stdin = []byte(prompt)
	return launch, nil
}

func (h *Harness) absolutePaths() bool {
	return filepath.IsAbs(h.executable) && filepath.IsAbs(h.home)
}

func authOverrides() []string {
	return []string{"-c", "cli_auth_credentials_store=file", "-c", "forced_login_method=chatgpt"}
}

func (h *Harness) baseLaunch() agent.Launch {
	return agent.Launch{
		Env: []string{"CODEX_HOME=" + h.home},
		Needs: agent.SandboxNeeds{
			CredentialPaths:     []string{filepath.Join(h.home, "auth.json")},
			NetworkDestinations: []string{"chatgpt.com", "auth.openai.com"},
		},
	}
}

func writeSchema(path string, schema json.RawMessage) error {
	// A role shares one schema across attempts. Replace it atomically so a
	// concurrent or repeated preparation cannot expose a partial schema.
	file, err := os.CreateTemp(filepath.Dir(path), ".result-schema-*")
	if err != nil {
		return err
	}
	_, writeErr := file.Write(schema)
	err = errors.Join(writeErr, file.Close())
	if err == nil {
		err = os.Rename(file.Name(), path)
	}
	if err != nil {
		return errors.Join(err, os.Remove(file.Name()))
	}
	return nil
}

type record struct {
	Type     string        `json:"type"`
	ThreadID agent.Session `json:"thread_id"`
	Item     struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"item"`
	Usage *tokenUsage `json:"usage"`
}

type tokenUsage struct {
	Input      int64 `json:"input_tokens"`
	Output     int64 `json:"output_tokens"`
	CacheRead  int64 `json:"cached_input_tokens"`
	CacheWrite int64 `json:"cache_write_input_tokens"`
}

type resumeState struct {
	ThreadID agent.Session `json:"thread_id"`
	Usage    *tokenUsage   `json:"usage"`
}

func parseResume(resume agent.Session) (resumeState, error) {
	var state resumeState
	if err := json.Unmarshal([]byte(resume), &state); err != nil {
		return resumeState{}, fmt.Errorf("decode Codex resume reference: %w", err)
	}
	if state.ThreadID == "" || state.Usage == nil {
		return resumeState{}, errors.New("thread ID and usage baseline are required to resume Codex")
	}
	return state, nil
}

func (*Harness) Decode(resume *agent.Session, stream io.Reader, emit func(agent.Event) error) error {
	var previous resumeState
	var baseline tokenUsage
	if resume != nil {
		var err error
		previous, err = parseResume(*resume)
		if err != nil {
			return err
		}
		baseline = *previous.Usage
	}

	decoder := json.NewDecoder(stream)
	var threadID agent.Session
	var result json.RawMessage
	for {
		var line record
		if err := decoder.Decode(&line); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return fmt.Errorf("decode Codex event: %w", err)
		}

		switch line.Type {
		case "thread.started":
			threadID = line.ThreadID
			if resume != nil && threadID != previous.ThreadID {
				return fmt.Errorf("resumed Codex thread %q, expected %q", threadID, previous.ThreadID)
			}
			if err := emit(agent.Event{Kind: agent.EventSession, Session: threadID}); err != nil {
				return err
			}
		case "item.completed":
			if line.Item.Type == "agent_message" {
				result = json.RawMessage(line.Item.Text)
			}
		case "turn.completed":
			if line.Usage == nil || threadID == "" {
				return errors.New("completed Codex turn is missing usage or thread ID")
			}

			// Subtract the preceding thread totals before pricing cached input separately.
			input := line.Usage.Input - baseline.Input
			writes := line.Usage.CacheWrite - baseline.CacheWrite
			usage := agent.Usage{Tokens: agent.Tokens{
				Output:    line.Usage.Output - baseline.Output,
				CacheRead: line.Usage.CacheRead - baseline.CacheRead,
				// OpenAI charges different write rates for different lifetimes,
				// and exec --json omits the lifetime.
				// https://developers.openai.com/api/docs/guides/prompt-caching
				CacheWriteUnstated: writes,
			}}
			if input < 0 || usage.Output < 0 || usage.CacheRead < 0 || writes < 0 {
				return errors.New("thread usage is below the Codex resume baseline")
			}
			usage.Input = max(input-usage.CacheRead-writes, 0)
			if err := emit(agent.Event{Kind: agent.EventUsage, Usage: usage}); err != nil {
				return err
			}
			if !json.Valid(result) {
				return emit(agent.Event{Kind: agent.EventEnd, End: agent.EndUnavailable})
			}
			// JSON null still occupies a result slot during replay. The
			// runner treats it as an unavailable answer.
			if err := emit(agent.Event{Kind: agent.EventResult, Result: result}); err != nil {
				return err
			}
			state, err := json.Marshal(resumeState{ThreadID: threadID, Usage: line.Usage})
			if err != nil {
				return fmt.Errorf("encode Codex resume reference: %w", err)
			}
			next := agent.Session(state)
			return emit(agent.Event{Kind: agent.EventEnd, End: agent.EndDone, Resume: &next})
		case "turn.failed":
			return emit(agent.Event{Kind: agent.EventEnd, End: agent.EndFailed})
		}
	}
}
