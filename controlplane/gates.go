package controlplane

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/target"
)

// GateRun fixes the gate definition, configuration and comparison base at grant time.
type GateRun struct {
	Name         string      `json:"name"`
	Definition   target.Gate `json:"definition"`
	ConfigCommit string      `json:"config_commit"`
	Base         string      `json:"base,omitempty"`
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
	AttemptID  string
	Head       string
	Generation int64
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
		gate, ok := record.Gate()
		if ok && record.GateResult != nil && record.Settlement != measures.SettlementFenced {
			results = append(results, RecordedGateResult{
				AttemptID:  record.ID,
				Head:       record.StartHead,
				Generation: record.Generation,
				GateRun:    *gate,
				GateResult: *record.GateResult,
			})
		}
	}
	return results, nil
}

const gatePublicationPrefix = "check"

func gateCheckItemPrefix(item Key) string {
	return item.ID + "/"
}

func gateCheckSuffix(head, name string) string {
	return "/" + head + "/" + name
}

// GateCheckKey identifies an item's evidence for a head and gate.
func GateCheckKey(item Key, head, name string) Key {
	return Key{Kind: GateCheck, ID: gateCheckItemPrefix(item) + strings.TrimPrefix(gateCheckSuffix(head, name), "/")}
}

// GatePublicationKey identifies the publication shared by items on a head.
func GatePublicationKey(head, name string) Key {
	return Key{Kind: GateCheck, ID: gatePublicationPrefix + gateCheckSuffix(head, name)}
}

// SplitGateCheckKey parses a per-item evidence key, excluding shared publications.
func SplitGateCheckKey(key Key) (item Key, head, name string, ok bool) {
	if key.Kind != GateCheck {
		return Key{}, "", "", false
	}
	itemID, rest, ok := strings.Cut(key.ID, "/")
	if !ok || itemID == gatePublicationPrefix {
		return Key{}, "", "", false
	}
	head, name, ok = strings.Cut(rest, "/")
	if !ok {
		return Key{}, "", "", false
	}
	return Key{Kind: WorkItem, ID: itemID}, head, name, true
}

// ActiveGateChecks returns an item's unfinished writes and stray watches.
func (s *Store) ActiveGateChecks(ctx context.Context, item Key) ([]Key, error) {
	// "/" sorts immediately before "0", so this range selects the item's prefix.
	rows, err := s.db.QueryContext(ctx, `
		SELECT id FROM gate_checks WHERE id >= ? AND id < ? AND phase != '' ORDER BY id
	`, gateCheckItemPrefix(item), item.ID+"0")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var keys []Key
	for rows.Next() {
		key := Key{Kind: GateCheck}
		if err := rows.Scan(&key.ID); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

// GateChecksOn returns the per-item evidence rows for a head and gate,
// including completed publications.
func (s *Store) GateChecksOn(ctx context.Context, head, name string) ([]Key, error) {
	suffix := gateCheckSuffix(head, name)
	rows, err := s.db.QueryContext(ctx, `
		SELECT id FROM gate_checks WHERE substr(id, -length(?)) = ? AND id != ? ORDER BY id
	`, suffix, suffix, GatePublicationKey(head, name).ID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var keys []Key
	for rows.Next() {
		key := Key{Kind: GateCheck}
		if err := rows.Scan(&key.ID); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}
