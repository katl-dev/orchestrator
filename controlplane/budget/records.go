package budget

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
)

const itemPrefix = "item/"

type readingRecord struct {
	ObservedAt time.Time
	Used       float64
	ResetsAt   time.Time
	Mark       float64
}

type limitRecord struct {
	Calibration float64
	Reading     *readingRecord
	Anchor      *readingRecord
	Measured    float64
}

type poolRecord map[string]limitRecord

type itemRecord struct {
	Seq      int
	Holding  bool
	Baseline float64
	Reset    int64 `json:",omitempty"`
}

func limitKey(window, scope string) string { return window + "|" + scope }

func poolKey(pool string) controlplane.Key {
	return controlplane.Key{Kind: controlplane.Budget, ID: "pool/" + pool}
}

func decodeRecord(row controlplane.Resource, dst any) error {
	if row.Revision == 0 {
		return nil
	}
	return json.Unmarshal(row.Data, dst)
}

func (b *Budget) readRecord(ctx context.Context, key controlplane.Key, dst any) (controlplane.Resource, error) {
	row, err := b.store.Get(ctx, key)
	if err != nil {
		return row, err
	}
	if err := decodeRecord(row, dst); err != nil {
		return row, fmt.Errorf("decode budget %q: %w", key.ID, err)
	}
	return row, nil
}

func (b *Budget) writeRecord(ctx context.Context, key controlplane.Key, row controlplane.Resource, record any) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	// Store.Write treats identical snapshots as no-ops and rejects a stale revision.
	_, err = b.store.Write(ctx, key, controlplane.Change{ExpectedRevision: row.Revision, Data: data})
	return err
}

// RecordCalibration stores the manual percent-per-dollar fallback for a limit.
func (b *Budget) RecordCalibration(ctx context.Context, name, window, scope string, pctPerDollar float64) error {
	pool, ok := b.agents.Pools[name]
	if !ok {
		return fmt.Errorf("unknown budget pool %q", name)
	}
	if pctPerDollar < 0 || math.IsNaN(pctPerDollar) || math.IsInf(pctPerDollar, 0) {
		return fmt.Errorf("invalid calibration %v for pool %q", pctPerDollar, name)
	}
	for _, limit := range pool.Limits {
		if limit.Window == window && limit.Scope == scope {
			key := poolKey(name)
			records := make(poolRecord)
			row, err := b.readRecord(ctx, key, &records)
			if err != nil {
				return err
			}
			id := limitKey(window, scope)
			record := records[id]
			record.Calibration = pctPerDollar
			records[id] = record
			return b.writeRecord(ctx, key, row, records)
		}
	}
	return fmt.Errorf("pool %q has no limit for %q with scope %q", name, window, scope)
}

// RecordReading stores matching limit rows and their spend marks atomically.
func (b *Budget) RecordReading(ctx context.Context, name string, observedAt time.Time, usage agent.PlanUsage) error {
	if b.cfg.Now().Sub(observedAt).Abs() > 5*time.Minute {
		return nil
	}
	pool, ok := b.agents.Pools[name]
	if !ok {
		return fmt.Errorf("unknown budget pool %q", name)
	}

	// Match scope exactly. The observation time fences replays so the mark
	// cannot move when the same reading arrives after more usage.
	return b.store.UpdateBudgetFromAttempts(ctx, poolKey(name).ID, func(row controlplane.Resource, attempts []controlplane.AttemptRecord) (json.RawMessage, error) {
		records := make(poolRecord)
		if err := decodeRecord(row, &records); err != nil {
			return nil, fmt.Errorf("decode budget pool %q: %w", name, err)
		}
		priced := poolAttempts(pool, attempts)
		changed := false
		for _, limit := range pool.Limits {
			id := limitKey(limit.Window, limit.Scope)
			record := records[id]
			if record.Reading != nil && !observedAt.After(record.Reading.ObservedAt) {
				continue
			}
			for _, value := range usage.Limits {
				if string(value.Window) != limit.Window || value.Scope != limit.Scope {
					continue
				}
				record.Reading = &readingRecord{
					ObservedAt: observedAt,
					Used:       value.Used,
					ResetsAt:   value.ResetsAt,
					Mark:       limitSpend(limit, priced, nil),
				}
				record.Anchor, record.Measured = admit(record.Anchor, record.Measured, *record.Reading)
				records[id] = record
				changed = true
				break
			}
		}
		if !changed {
			return nil, nil
		}
		return json.Marshal(records)
	})
}

const (
	resetTolerance = time.Minute
	minPairPoints  = 10
)

func admit(anchor *readingRecord, measured float64, row readingRecord) (*readingRecord, float64) {
	if row.ResetsAt.IsZero() {
		return anchor, measured
	}
	if anchor == nil || row.ResetsAt.Sub(anchor.ResetsAt).Abs() > resetTolerance ||
		!row.ObservedAt.Before(anchor.ResetsAt) || row.Used < anchor.Used {
		return &row, measured
	}
	points, dollars := row.Used-anchor.Used, row.Mark-anchor.Mark
	if points >= minPairPoints && dollars > 0 {
		return &row, points / dollars
	}
	return anchor, measured
}
