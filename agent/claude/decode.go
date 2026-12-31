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
			Input         int64 `json:"input_tokens"`
			CacheRead     int64 `json:"cache_read_input_tokens"`
			CacheWrite    int64 `json:"cache_creation_input_tokens"`
			CacheCreation *struct {
				Ephemeral5m int64 `json:"ephemeral_5m_input_tokens"`
				Ephemeral1h int64 `json:"ephemeral_1h_input_tokens"`
			} `json:"cache_creation"`
		} `json:"usage"`
	} `json:"message"`
	ModelUsage   map[string]modelUsage `json:"modelUsage"`
	AttemptUsage map[string]modelUsage `json:"model_usage_since_last_result"`
}

type modelUsage struct {
	Input       int64  `json:"inputTokens"`
	Output      int64  `json:"outputTokens"`
	CacheRead   int64  `json:"cacheReadInputTokens"`
	CacheWrite  int64  `json:"cacheCreationInputTokens"`
	Ephemeral5m *int64 `json:"cacheCreationEphemeral5mInputTokens"`
	Ephemeral1h *int64 `json:"cacheCreationEphemeral1hInputTokens"`
}

type requestTotals struct {
	agent.Tokens
	cacheWrite int64
}

// reconcileWrites applies docs/design/budget.md#cache-writes-by-retention.
// It takes the largest count for each stated retention and assigns only
// the remainder of the largest combined count to unstated retention.
func reconcileWrites(tokens agent.Tokens, combined, short, long int64) agent.Tokens {
	tokens.CacheWriteShort = max(tokens.CacheWriteShort, short)
	tokens.CacheWriteLong = max(tokens.CacheWriteLong, long)
	tokens.CacheWriteUnstated = max(combined-tokens.CacheWriteShort-tokens.CacheWriteLong, 0)
	return tokens
}

func (*Harness) Decode(resume *agent.Session, stream io.Reader, emit func(agent.Event) error) error {
	decoder := json.NewDecoder(stream)
	totals := make(map[string]requestTotals)
	seen := make(map[string]bool)
	compactions := 0
	compactionPending := false
	var session agent.Session

	for {
		var record outputRecord
		if err := decoder.Decode(&record); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return fmt.Errorf("decode Claude Code event: %w", err)
		}

		var event agent.Event
		var load agent.Load
		switch {
		case record.Type == "system" && record.Subtype == "init" && record.SessionID != "":
			session = record.SessionID
			if resume != nil && session != *resume {
				return fmt.Errorf("resumed Claude Code session %q, expected %q", session, *resume)
			}
			event = agent.Event{Kind: agent.EventSession, Session: session}
		case record.Type == "system" && record.Subtype == "compact_boundary":
			compactions++
			compactionPending = len(seen) > 0
			event = agent.Event{Kind: agent.EventCompaction, Compaction: agent.Compaction{Count: compactions}}
		case record.Type == "assistant":
			message := record.Message
			if message.ID == "" || message.Model == "" || message.Usage == nil || seen[message.ID] {
				continue
			}

			var kind agent.LoadKind
			switch {
			case len(seen) == 0:
				kind = agent.LoadStart
				if resume != nil {
					kind = agent.LoadResume
				}
			case compactionPending:
				kind = agent.LoadCompaction
				compactionPending = false
			}

			// One API response can produce several assistant records. Its
			// output count is a placeholder until the terminal result.
			seen[message.ID] = true
			request := agent.Tokens{Input: message.Usage.Input, CacheRead: message.Usage.CacheRead}
			if split := message.Usage.CacheCreation; split != nil {
				// Claude's five-minute retention is short and its one-hour retention is long.
				request.CacheWriteShort = split.Ephemeral5m
				request.CacheWriteLong = split.Ephemeral1h
			}
			total := totals[message.Model]
			total.Tokens = total.Add(request)
			total.cacheWrite += message.Usage.CacheWrite
			totals[message.Model] = total
			event = agent.Event{
				Kind: agent.EventUsage,
				Usage: agent.Usage{
					ModelID: message.Model,
					Tokens:  reconcileWrites(total.Tokens, total.cacheWrite, 0, 0),
				},
			}
			if kind != "" {
				load = agent.Load{
					Kind:    kind,
					ModelID: message.Model,
					Tokens:  reconcileWrites(request, message.Usage.CacheWrite, 0, 0),
				}
			}
		case record.Type == "result":
			return record.finish(session, totals, emit)
		default:
			continue
		}

		if err := emit(event); err != nil {
			return err
		}
		if load.Kind != "" {
			if err := emit(agent.Event{Kind: agent.EventLoad, Load: load}); err != nil {
				return err
			}
		}
	}
}

func (r outputRecord) finish(session agent.Session, totals map[string]requestTotals, emit func(agent.Event) error) error {
	// A resumed session's modelUsage can include earlier attempts. The
	// stream cannot establish that session totals belong to this attempt.
	if r.AttemptUsage == nil && len(r.ModelUsage) > 0 {
		return errors.New("result includes session usage without attempt-scoped usage")
	}
	for _, model := range slices.Sorted(maps.Keys(r.AttemptUsage)) {
		snapshot := r.AttemptUsage[model]
		requests, observed := totals[model]
		tokens := requests.Tokens
		// A crash can zero the terminal counts. Preserve tokens already
		// observed, and use the terminal snapshot to fill in the rest.
		tokens.Input = max(tokens.Input, snapshot.Input)
		tokens.Output = snapshot.Output
		tokens.CacheRead = max(tokens.CacheRead, snapshot.CacheRead)
		var short, long int64
		if snapshot.Ephemeral5m != nil {
			short = *snapshot.Ephemeral5m
		}
		if snapshot.Ephemeral1h != nil {
			long = *snapshot.Ephemeral1h
		}
		tokens = reconcileWrites(tokens, max(requests.cacheWrite, snapshot.CacheWrite), short, long)
		if observed && tokens == reconcileWrites(requests.Tokens, requests.cacheWrite, 0, 0) {
			continue
		}
		if err := emit(agent.Event{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: model, Tokens: tokens}}); err != nil {
			return err
		}
	}

	end := agent.EndFailed
	var resume *agent.Session
	switch {
	case r.Subtype == "error_max_turns" || r.Subtype == "error_max_budget_usd":
		end = agent.EndLimit
	case r.Subtype == "success" && !r.IsError:
		end = agent.EndUnavailable
		if len(r.StructuredOutput) == 0 || string(r.StructuredOutput) == "null" {
			break
		}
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
