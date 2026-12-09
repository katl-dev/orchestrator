package codex

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/agent"
)

var _ agent.UsageProbe = (*Harness)(nil)

const usageRequestID = "2"

func (h *Harness) ProbeUsage() (agent.Launch, error) {
	if !h.absolutePaths() {
		return agent.Launch{}, errors.New("executable and home must be absolute paths for Codex")
	}
	launch := h.baseLaunch()
	launch.Argv = append([]string{h.executable}, authOverrides()...)
	launch.Argv = append(launch.Argv, "app-server")
	launch.Stdin = []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"seter","title":"seter","version":"0.0.0"}}}
{"jsonrpc":"2.0","method":"initialized"}
{"jsonrpc":"2.0","id":` + usageRequestID + `,"method":"account/rateLimits/read"}
`)
	launch.StdinHold = 15 * time.Second
	return launch, nil
}

type usageResponse struct {
	RateLimits        *limitSnapshot            `json:"rateLimits"`
	RateLimitsByLimit map[string]*limitSnapshot `json:"rateLimitsByLimitId"`
}

type limitSnapshot struct {
	LimitID   string       `json:"limitId"`
	Primary   *limitWindow `json:"primary"`
	Secondary *limitWindow `json:"secondary"`
}

type limitWindow struct {
	UsedPercent *float64 `json:"usedPercent"`
	Duration    int      `json:"windowDurationMins"`
	ResetsAt    *int64   `json:"resetsAt"`
}

func (*Harness) DecodeUsage(stdout io.Reader) (agent.PlanUsage, error) {
	decoder := json.NewDecoder(stdout)
	for {
		var reply *struct {
			ID     json.RawMessage `json:"id"`
			Error  json.RawMessage `json:"error"`
			Result json.RawMessage `json:"result"`
		}
		if err := decoder.Decode(&reply); errors.Is(err, io.EOF) {
			return agent.PlanUsage{}, errors.New("missing Codex rate limits response")
		} else if err != nil {
			return agent.PlanUsage{}, fmt.Errorf("decode Codex usage: %w", err)
		}
		if reply == nil {
			return agent.PlanUsage{}, errors.New("null Codex usage record")
		}
		if string(reply.ID) != usageRequestID {
			continue
		}
		if reply.Error != nil {
			return agent.PlanUsage{}, errors.New("failed to read Codex rate limits")
		}

		var result usageResponse
		if err := json.Unmarshal(reply.Result, &result); err != nil {
			return agent.PlanUsage{}, fmt.Errorf("decode Codex rate limits response: %w", err)
		}
		return result.reading()
	}
}

func (result usageResponse) reading() (agent.PlanUsage, error) {
	if result.RateLimits == nil {
		return agent.PlanUsage{}, errors.New("missing main limit in Codex rate limits response")
	}
	rows, err := result.RateLimits.appendRows(nil, "")
	if err != nil {
		return agent.PlanUsage{}, err
	}
	scoped := make([]*limitSnapshot, 0, len(result.RateLimitsByLimit))
	for _, limit := range result.RateLimitsByLimit {
		if limit != nil && limit.LimitID != result.RateLimits.LimitID {
			scoped = append(scoped, limit)
		}
	}
	slices.SortFunc(scoped, func(a, b *limitSnapshot) int {
		return cmp.Compare(a.LimitID, b.LimitID)
	})
	for _, limit := range scoped {
		rows, err = limit.appendRows(rows, limit.LimitID)
		if err != nil {
			return agent.PlanUsage{}, err
		}
	}
	return agent.PlanUsage{Limits: rows}, nil
}

func (limit limitSnapshot) appendRows(rows []agent.LimitRow, scope string) ([]agent.LimitRow, error) {
	for _, window := range []*limitWindow{limit.Primary, limit.Secondary} {
		if window == nil {
			continue
		}
		if window.UsedPercent == nil {
			return nil, errors.New("missing usedPercent in Codex usage window")
		}
		row := agent.LimitRow{Scope: scope, Used: *window.UsedPercent}
		switch window.Duration {
		case 300:
			row.Window = agent.WindowSession
		case 10080:
			row.Window = agent.WindowWeekly
		default:
			row.Window = agent.WindowOther
		}
		if window.ResetsAt != nil {
			row.ResetsAt = time.Unix(*window.ResetsAt, 0).UTC()
		}
		rows = append(rows, row)
	}
	return rows, nil
}
