package controlplane

import (
	"context"
	"encoding/json"

	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/target"
)

// GateRun fixes the gate definition and configuration at grant time.
type GateRun struct {
	Name         string      `json:"name"`
	Definition   target.Gate `json:"definition"`
	ConfigCommit string      `json:"config_commit"`
}

// GateResult holds the gate's observation and the shell it ran in. A shell
// failure on the item's branch has no environment identity.
type GateResult struct {
	Status      string          `json:"status"`
	Environment string          `json:"environment,omitempty"`
	Report      json.RawMessage `json:"report,omitempty"`
	Error       string          `json:"error,omitempty"`
}

// RecordedGateResult is evidence from one lease on a WorkItem's head.
type RecordedGateResult struct {
	AttemptID string
	Head      string
	GateRun
	GateResult
}

// GateResults returns the WorkItem's unfenced gate results in generation order.
func (s *Store) GateResults(ctx context.Context, workItem string) ([]RecordedGateResult, error) {
	records, err := s.WorkItemAttempts(ctx, workItem)
	if err != nil {
		return nil, err
	}
	var results []RecordedGateResult
	for _, record := range records {
		if record.GateRun != nil && record.GateResult != nil && record.Settlement != measures.SettlementFenced {
			results = append(results, RecordedGateResult{
				AttemptID: record.ID, Head: record.StartHead, GateRun: *record.GateRun, GateResult: *record.GateResult,
			})
		}
	}
	return results, nil
}
