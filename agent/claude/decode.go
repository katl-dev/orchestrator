package claude

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/katl-dev/orchestrator/agent"
)

type outputRecord struct {
	Type             string          `json:"type"`
	Subtype          string          `json:"subtype"`
	SessionID        agent.Session   `json:"session_id"`
	IsError          bool            `json:"is_error"`
	StructuredOutput json.RawMessage `json:"structured_output"`
	Message          struct {
		ID    string `json:"id"`
		Model string `json:"model"`
		Usage *struct {
			Input      int64 `json:"input_tokens"`
			CacheRead  int64 `json:"cache_read_input_tokens"`
			CacheWrite int64 `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
	ModelUsage   map[string]modelUsage `json:"modelUsage"`
	AttemptUsage map[string]modelUsage `json:"model_usage_since_last_result"`
}

type modelUsage struct {
	Input      int64 `json:"inputTokens"`
	Output     int64 `json:"outputTokens"`
	CacheRead  int64 `json:"cacheReadInputTokens"`
	CacheWrite int64 `json:"cacheCreationInputTokens"`
}

func (*Harness) Decode(resume *agent.Session, stream io.Reader, emit func(agent.Event) error) error {
	decoder := json.NewDecoder(stream)
	totals := make(map[string]agent.Usage)
	seen := make(map[string]bool)
	compactions := 0
	var session agent.Session

	for {
		var record outputRecord
		if err := decoder.Decode(&record); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return fmt.Errorf("decode Claude Code event: %w", err)
		}

		var event agent.Event
		switch {
		case record.Type == "system" && record.Subtype == "init" && record.SessionID != "":
			session = record.SessionID
			if resume != nil && session != *resume {
				return fmt.Errorf("resumed Claude Code session %q, expected %q", session, *resume)
			}
			event = agent.Event{Kind: agent.EventSession, Session: session}
		case record.Type == "system" && record.Subtype == "compact_boundary":
			compactions++
			event = agent.Event{Kind: agent.EventCompaction, Compaction: agent.Compaction{Count: compactions}}
		case record.Type == "assistant":
			message := record.Message
			if message.ID == "" || message.Model == "" || message.Usage == nil || seen[message.ID] {
				continue
			}

			// One API response can produce several assistant records. Its
			// output count is a placeholder until the terminal result.
			seen[message.ID] = true
			total := totals[message.Model]
			total.ModelID = message.Model
			total.Input += message.Usage.Input
			total.CacheRead += message.Usage.CacheRead
			total.CacheWrite += message.Usage.CacheWrite
			totals[message.Model] = total
			event = agent.Event{Kind: agent.EventUsage, Usage: total}
		case record.Type == "result":
			return record.finish(session, totals, emit)
		default:
			continue
		}

		if err := emit(event); err != nil {
			return err
		}
	}
}

func (r outputRecord) finish(session agent.Session, totals map[string]agent.Usage, emit func(agent.Event) error) error {
	// A resumed session's modelUsage can include earlier attempts. The
	// stream cannot establish that session totals belong to this attempt.
	if r.AttemptUsage == nil && len(r.ModelUsage) > 0 {
		return errors.New("result includes session usage without attempt-scoped usage")
	}
	for _, model := range slices.Sorted(maps.Keys(r.AttemptUsage)) {
		snapshot := r.AttemptUsage[model]
		previous := totals[model]
		// A crash can zero the terminal counts. Preserve tokens already
		// observed, and use the terminal snapshot to fill in the rest.
		total := agent.Usage{
			ModelID:    model,
			Input:      max(previous.Input, snapshot.Input),
			Output:     snapshot.Output,
			CacheRead:  max(previous.CacheRead, snapshot.CacheRead),
			CacheWrite: max(previous.CacheWrite, snapshot.CacheWrite),
		}
		if total == previous {
			continue
		}
		if err := emit(agent.Event{Kind: agent.EventUsage, Usage: total}); err != nil {
			return err
		}
	}

	end := agent.EndFailed
	var resume *agent.Session
	switch {
	case r.Subtype == "error_max_turns" || r.Subtype == "error_max_budget_usd":
		end = agent.EndLimit
	case r.Subtype == "success" && !r.IsError && len(r.StructuredOutput) > 0 && string(r.StructuredOutput) != "null":
		if err := emit(agent.Event{Kind: agent.EventResult, Result: r.StructuredOutput}); err != nil {
			return err
		}
		end = agent.EndDone
		if session != "" {
			resume = &session
		}
	}
	return emit(agent.Event{Kind: agent.EventEnd, End: end, Resume: resume})
}
