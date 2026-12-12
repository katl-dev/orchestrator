package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/katl-dev/orchestrator/machine"
)

// MachineReport carries one digest and its encoded machine record.
type MachineReport struct {
	Digest string
	Record []byte
}

// RecordMachine stores a valid record and reports whether its digest can be
// acknowledged. The original bytes preserve fields added by newer runners.
//
// Deliberate duplication: recordMachine in kindling/internal/control/evidence.go
// also keeps immutable records by digest. Share the storage when both consumers
// use the same record format and evidence store.
func (s *Store) RecordMachine(ctx context.Context, runner, digest string, record []byte) (bool, error) {
	var decoded machine.Record
	if machine.Digest(record) != digest || json.Unmarshal(record, &decoded) != nil || decoded.Runner != runner || runner == "" {
		return false, nil
	}
	// The digest detects repeats. The first bytes and recorded time are kept.
	_, err := s.db.ExecContext(ctx, "INSERT OR IGNORE INTO machine_records VALUES (?, ?, ?, ?)",
		digest, runner, record, time.Now().UnixNano())
	return err == nil, err
}

// MachineRecord reads the machine facts held for a digest.
func (s *Store) MachineRecord(ctx context.Context, digest string) (machine.Record, bool, error) {
	var encoded []byte
	err := s.db.QueryRowContext(ctx, "SELECT record FROM machine_records WHERE digest = ?", digest).Scan(&encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return machine.Record{}, false, nil
	}
	if err != nil {
		return machine.Record{}, false, err
	}
	var record machine.Record
	if err := json.Unmarshal(encoded, &record); err != nil {
		return machine.Record{}, false, err
	}
	return record, true, nil
}
