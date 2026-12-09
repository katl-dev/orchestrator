package claude

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/agent"
)

var _ agent.UsageProbe = (*Harness)(nil)

func (h *Harness) ProbeUsage() (agent.Launch, error) {
	launch, err := h.baseLaunch()
	if err != nil {
		return agent.Launch{}, err
	}
	launch.Argv = append([]string{h.executable, "-p", "--output-format", "stream-json", "--verbose", "/usage"}, isolatedConfigFlags()...)
	return launch, nil
}

type usageRecord struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	Version string `json:"claude_code_version"`
	Report  struct {
		RateLimits struct {
			Limits []*usageLimit `json:"limits"`
		} `json:"rate_limits"`
	} `json:"usage_report"`
}

type usageLimit struct {
	Kind     string    `json:"kind"`
	Percent  *float64  `json:"percent"`
	ResetsAt time.Time `json:"resets_at"`
	Scope    struct {
		Model struct {
			DisplayName string `json:"display_name"`
		} `json:"model"`
	} `json:"scope"`
}

func (*Harness) DecodeUsage(stdout io.Reader) (agent.PlanUsage, error) {
	decoder := json.NewDecoder(stdout)
	var version string
	var usage agent.PlanUsage
	for {
		var record *usageRecord
		if err := decoder.Decode(&record); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return agent.PlanUsage{}, fmt.Errorf("decode Claude Code usage: %w", err)
		}
		if record == nil {
			return agent.PlanUsage{}, errors.New("null Claude Code usage record")
		}

		switch {
		case record.Type == "system" && record.Subtype == "init":
			version = record.Version
		case record.Type == "assistant":
			for _, limit := range record.Report.RateLimits.Limits {
				if limit == nil {
					continue
				}
				if limit.Percent == nil {
					return agent.PlanUsage{}, errors.New("missing percent in Claude Code usage limit")
				}
				row := agent.LimitRow{Used: *limit.Percent, ResetsAt: limit.ResetsAt.UTC()}
				switch limit.Kind {
				case "session":
					row.Window = agent.WindowSession
				case "weekly_all":
					row.Window = agent.WindowWeekly
				case "weekly_scoped":
					row.Window = agent.WindowWeekly
					row.Scope = limit.Scope.Model.DisplayName
				default:
					row.Window = agent.WindowOther
					row.Scope = limit.Scope.Model.DisplayName
				}
				usage.Limits = append(usage.Limits, row)
			}
		}
	}
	if !supportsUsageVersion(version) {
		return agent.PlanUsage{}, fmt.Errorf("unsupported Claude Code version %q for plan usage, need 2.1.277 or later", version)
	}
	return usage, nil
}

func supportsUsageVersion(version string) bool {
	minimum := [...]uint64{2, 1, 277}
	parts := strings.Split(version, ".")
	if len(parts) != len(minimum) {
		return false
	}
	var numbers [len(minimum)]uint64
	for i, part := range parts {
		number, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return false
		}
		numbers[i] = number
	}
	return slices.Compare(numbers[:], minimum[:]) >= 0
}
