package conformance

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
)

// CheckPlanUsage verifies a probe against independently derived rows and
// replays its output on the same adapter.
func CheckPlanUsage(t *testing.T, probe agent.UsageProbe, caps agent.Capabilities, stdout []byte, want agent.PlanUsage) {
	t.Helper()
	if err := checkPlanUsage(probe, caps, stdout, want); err != nil {
		t.Error(err)
	}
}

func checkPlanUsage(probe agent.UsageProbe, caps agent.Capabilities, stdout []byte, want agent.PlanUsage) error {
	if !caps.PlanUsage {
		return errors.New("usage probe requires plan usage capability")
	}
	got, err := probe.DecodeUsage(bytes.NewReader(stdout))
	if err != nil {
		return fmt.Errorf("decode plan usage: %w", err)
	}
	type limitKey struct {
		window agent.Window
		scope  string
	}
	seen := make(map[limitKey]bool)
	for _, row := range got.Limits {
		switch row.Window {
		case agent.WindowSession, agent.WindowWeekly, agent.WindowOther:
		default:
			return fmt.Errorf("invalid window %q", row.Window)
		}
		if !(row.Used >= 0 && row.Used <= 100) {
			return fmt.Errorf("usage percent out of range: %v", row.Used)
		}
		key := limitKey{window: row.Window, scope: row.Scope}
		if seen[key] {
			return fmt.Errorf("duplicate window %q for scope %q", row.Window, row.Scope)
		}
		seen[key] = true
	}
	equalRow := func(a, b agent.LimitRow) bool {
		return a.Window == b.Window && a.Scope == b.Scope && a.Used == b.Used && a.ResetsAt.Equal(b.ResetsAt)
	}
	if !slices.EqualFunc(got.Limits, want.Limits, equalRow) {
		return fmt.Errorf("decoded usage rows = %+v, want %+v", got.Limits, want.Limits)
	}
	first := slices.Clone(got.Limits)
	replay, err := probe.DecodeUsage(bytes.NewReader(stdout))
	if err != nil {
		return fmt.Errorf("replay plan usage: %w", err)
	}
	if !slices.EqualFunc(replay.Limits, first, equalRow) {
		return fmt.Errorf("replayed usage rows = %+v, first decode = %+v", replay.Limits, first)
	}
	return nil
}
