package controlplane

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// ErrUnknownWorkItem means the issue has no WorkItem to reset.
var ErrUnknownWorkItem = errors.New("unknown WorkItem")

// CounterReset marks the WorkItem's event and the last generation before it.
type CounterReset struct {
	Sequence   int64
	Generation int64
	At         time.Time
}

// ResetCounters records a reset once. The row keyed by WorkItem and request
// key detects repeats, including a retry after the response was lost.
func (s *Store) ResetCounters(ctx context.Context, issue int, key string) (CounterReset, error) {
	item := IssueKey(issue)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return CounterReset{}, err
	}
	defer func() { _ = tx.Rollback() }()

	reset, err := readCounterReset(tx.QueryRowContext(ctx, `
		SELECT sequence, generation, recorded_at FROM counter_resets WHERE work_item = ? AND key = ?
	`, item.ID, key))
	if !errors.Is(err, sql.ErrNoRows) {
		return reset, err
	}
	row, err := readResource(ctx, tx, item)
	if err != nil {
		return CounterReset{}, err
	}
	if row.Revision == 0 {
		return CounterReset{}, ErrUnknownWorkItem
	}
	generation, err := maxGeneration(ctx, tx, item.ID, false)
	if err != nil {
		return CounterReset{}, err
	}
	result, at, err := insertPhaseEvent(ctx, tx, item, row.Phase, row.Phase, "counters reset")
	if err != nil {
		return CounterReset{}, err
	}
	sequence, err := result.LastInsertId()
	if err != nil {
		return CounterReset{}, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO counter_resets (work_item, key, sequence, generation, recorded_at) VALUES (?, ?, ?, ?, ?)
	`, item.ID, key, sequence, generation, at.UnixNano()); err != nil {
		return CounterReset{}, err
	}
	if err := tx.Commit(); err != nil {
		return CounterReset{}, err
	}
	s.notify(item)
	return CounterReset{Sequence: sequence, Generation: generation, At: at}, nil
}

func readCounterReset(row interface{ Scan(...any) error }) (CounterReset, error) {
	var reset CounterReset
	var at int64
	if err := row.Scan(&reset.Sequence, &reset.Generation, &at); err != nil {
		return CounterReset{}, err
	}
	reset.At = time.Unix(0, at).UTC()
	return reset, nil
}

// CounterResets returns the item's resets in commit order.
func (s *Store) CounterResets(ctx context.Context, issue int) ([]CounterReset, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT sequence, generation, recorded_at FROM counter_resets WHERE work_item = ? ORDER BY sequence
	`, IssueKey(issue).ID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var resets []CounterReset
	for rows.Next() {
		reset, err := readCounterReset(rows)
		if err != nil {
			return nil, err
		}
		resets = append(resets, reset)
	}
	return resets, rows.Err()
}

// LatestCounterResetSequences returns the latest reset sequence by issue number.
func (s *Store) LatestCounterResetSequences(ctx context.Context) (map[int]int64, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT work_item, MAX(sequence) FROM counter_resets GROUP BY work_item")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	resets := make(map[int]int64)
	for rows.Next() {
		var item int
		var sequence int64
		if err := rows.Scan(&item, &sequence); err != nil {
			return nil, err
		}
		resets[item] = sequence
	}
	return resets, rows.Err()
}

// AttemptGrantSequencesAfter returns grant positions by attempt ID after a
// sequence. Spend views for individual turns use their parent attempt's ID.
func (s *Store) AttemptGrantSequencesAfter(ctx context.Context, sequence int64) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT resource_id, sequence FROM events WHERE sequence > ? AND kind = ? AND from_phase = '' AND cause = ?
	`, sequence, Attempt, attemptGrantedCause)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	grants := make(map[string]int64)
	for rows.Next() {
		var attempt string
		var sequence int64
		if err := rows.Scan(&attempt, &sequence); err != nil {
			return nil, err
		}
		grants[attempt] = sequence
	}
	return grants, rows.Err()
}
