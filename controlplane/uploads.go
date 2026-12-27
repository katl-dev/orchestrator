package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
)

var (
	ErrNotHolder         = errors.New("runner does not hold the attempt generation")
	ErrUploadGap         = errors.New("upload is not contiguous")
	ErrResultPushPending = errors.New("the attempt has a passing push waiting for its outcome")
)

// AttemptEvent is a numbered event from an attempt's decoded stream.
type AttemptEvent struct {
	Sequence int64
	Kind     agent.EventKind
	Data     []byte
}

// CommandResult identifies a target command execution and the machine facts in force.
type CommandResult struct {
	Number        int64
	Name          string
	Outcome       string
	ExitStatus    int32
	MachineDigest string
	Host          bool
}

// UsageSnapshot is cumulative usage observed while an attempt runs.
type UsageSnapshot struct {
	Sequence            int64                                      `json:"usage_sequence"`
	Usage               map[string]agent.Tokens                    `json:"usage"`
	Compactions         int                                        `json:"compactions"`
	CompactionsObserved bool                                       `json:"compactions_observed"`
	Loads               map[agent.LoadKind]map[string]agent.Tokens `json:"loads"`
	LoadsObserved       bool                                       `json:"loads_observed"`
}

// TurnUsage reports a cumulative snapshot for a role granted on a rebase lease.
type TurnUsage struct {
	Role  string
	Usage UsageSnapshot
	Final bool
}

func (l *Leases) recordUpload(ctx context.Context, runner, id string, generation int64, recordUpload func(*sql.Tx, AttemptRecord) (int64, error)) (int64, error) {
	tx, err := l.store.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	record, err := readAttempt(ctx, tx, id)
	if err != nil {
		return 0, err
	}
	if record.Runner != runner || record.Generation != generation {
		return 0, ErrNotHolder
	}
	end, err := recordUpload(tx, record)
	if err != nil {
		return 0, err
	}
	return end, tx.Commit()
}

// RecordEvents appends the unseen suffix of a contiguous batch.
func (l *Leases) RecordEvents(ctx context.Context, runner, id string, generation int64, events []AttemptEvent) (int64, error) {
	return l.recordUpload(ctx, runner, id, generation, func(tx *sql.Tx, _ AttemptRecord) (int64, error) {
		var end int64
		err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(sequence), 0) FROM attempt_events WHERE attempt_id = ?", id).Scan(&end)
		if err != nil {
			return 0, err
		}
		for i, event := range events {
			if event.Sequence < 1 || event.Sequence-1 > end || (i > 0 && event.Sequence-1 != events[i-1].Sequence) {
				return 0, ErrUploadGap
			}
			// The attempt and sequence key detects repeats even across different batch boundaries.
			_, err := tx.ExecContext(ctx, "INSERT INTO attempt_events VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING",
				id, event.Sequence, event.Kind, event.Data)
			if err != nil {
				return 0, err
			}
			end = max(end, event.Sequence)
		}
		return end, nil
	})
}

// RecordLog appends bytes past the end already held for the attempt.
//
// Deliberate duplication: RecordWorldCall uses the same byte-overlap replay
// rule with a separate size and end per call. Share the append logic when
// another byte stream needs that rule.
func (l *Leases) RecordLog(ctx context.Context, runner, id string, generation, offset int64, data []byte) (int64, error) {
	return l.recordUpload(ctx, runner, id, generation, func(tx *sql.Tx, _ AttemptRecord) (int64, error) {
		var end int64
		err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(offset + length(data)), 0) FROM attempt_logs WHERE attempt_id = ?", id).Scan(&end)
		if err != nil {
			return 0, err
		}
		if offset < 0 || offset > end {
			return 0, ErrUploadGap
		}
		// The stored end detects repeats, including chunks that overlap it.
		if skip := end - offset; skip < int64(len(data)) {
			unseen := data[skip:]
			if _, err := tx.ExecContext(ctx, "INSERT INTO attempt_logs VALUES (?, ?, ?)", id, end, unseen); err != nil {
				return 0, err
			}
			end += int64(len(unseen))
		}
		return end, nil
	})
}

// RecordWorldCall appends the unseen suffix of one call's JSON file.
//
// Deliberate duplication: RecordLog uses the same byte-overlap replay rule
// for an open-ended attempt log. Share the append logic when another byte
// stream needs that rule.
func (l *Leases) RecordWorldCall(ctx context.Context, runner, id string, generation, number, size, offset int64, data []byte) (int64, error) {
	return l.recordUpload(ctx, runner, id, generation, func(tx *sql.Tx, _ AttemptRecord) (int64, error) {
		var end, heldSize int64
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(offset + length(data)), 0), COALESCE(MAX(size), 0)
			FROM attempt_world_calls WHERE attempt_id = ? AND number = ?`, id, number).Scan(&end, &heldSize)
		if err != nil {
			return 0, err
		}
		if number < 1 || size < 1 || offset < 0 || offset > end ||
			offset > size || int64(len(data)) > size-offset || (heldSize != 0 && size != heldSize) {
			return 0, ErrUploadGap
		}
		// The stored end per call detects repeats, including chunks that overlap it.
		if skip := end - offset; skip < int64(len(data)) {
			unseen := data[skip:]
			if _, err := tx.ExecContext(ctx, "INSERT INTO attempt_world_calls VALUES (?, ?, ?, ?, ?)", id, number, end, size, unseen); err != nil {
				return 0, err
			}
			end += int64(len(unseen))
		}
		return end, nil
	})
}

// RecordUsage replaces an older snapshot while final usage is still pending.
func (l *Leases) RecordUsage(ctx context.Context, runner, id string, generation int64, s UsageSnapshot) (int64, error) {
	changed := false
	sequence, err := l.recordUpload(ctx, runner, id, generation, func(tx *sql.Tx, record AttemptRecord) (int64, error) {
		// The held sequence detects repeats and out-of-order snapshots.
		if s.Sequence <= record.UsageSequence || (record.State != measures.StateOpen && record.State != measures.StateExpired) {
			return record.UsageSequence, nil
		}
		record.UsageSequence = s.Sequence
		recordUsageRates(&record, s.Usage, l.cfg.Rate)
		record.Usage = s.Usage
		record.Compactions, record.CompactionsObserved = s.Compactions, s.CompactionsObserved
		record.Loads, record.LoadsObserved = s.Loads, s.LoadsObserved
		changed = true
		return s.Sequence, updateAttempt(ctx, tx, record)
	})
	if err == nil && changed {
		// Budget pacing, spend holds and measures read committed usage.
		l.store.notify(Key{Kind: Attempt, ID: id})
	}
	return sequence, err
}

// RecordTurnUsage records spend even if the rebase lease has already settled.
func (l *Leases) RecordTurnUsage(ctx context.Context, runner, id string, generation int64, report TurnUsage) error {
	changed := false
	_, err := l.recordUpload(ctx, runner, id, generation, func(tx *sql.Tx, record AttemptRecord) (int64, error) {
		rebase, _ := record.Rebase()
		grantIndex := slices.IndexFunc(rebase.Turns, func(turn TurnGrant) bool { return turn.Role == report.Role })
		if grantIndex < 0 {
			slog.Warn("drop usage for an ungranted rebase turn", "attempt", id, "role", report.Role)
			return 0, nil
		}
		index := slices.IndexFunc(record.Turns, func(turn TurnRecord) bool { return turn.Role == report.Role })
		var turn TurnRecord
		if index >= 0 {
			turn = record.Turns[index]
		}
		// The sequence held for this role detects repeats and out-of-order snapshots.
		if report.Usage.Sequence <= turn.Sequence {
			return turn.Sequence, nil
		}
		if index < 0 {
			turn.TurnGrant = rebase.Turns[grantIndex]
			turn.Rates = maps.Clone(turn.Rates)
			index = len(record.Turns)
			record.Turns = append(record.Turns, TurnRecord{})
		}
		view := turn.spendRecord(record)
		recordUsageRates(&view, report.Usage.Usage, l.cfg.Rate)
		turn.Rates = view.Rates
		turn.UsageSnapshot, turn.Final = report.Usage, report.Final
		record.Turns[index] = turn
		changed = true
		return turn.Sequence, updateAttempt(ctx, tx, record)
	})
	if err == nil && changed {
		l.store.notify(Key{Kind: Attempt, ID: id})
	}
	return err
}

// AttemptEvents reads the stored events in stream order.
func (s *Store) AttemptEvents(ctx context.Context, id string) ([]AttemptEvent, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT sequence, kind, data FROM attempt_events WHERE attempt_id = ? ORDER BY sequence", id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var events []AttemptEvent
	for rows.Next() {
		var event AttemptEvent
		if err := rows.Scan(&event.Sequence, &event.Kind, &event.Data); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

// AttemptEvidenceLimit bounds the decoded evidence held for one attempt.
const AttemptEvidenceLimit = 16 << 10

// Keep the evidence metadata in the index so a read never visits the
// attempt row containing the original answer and session.
const attemptEvidenceColumns = `phase,
	COALESCE(json_extract(data, '$.settlement'), ''),
	COALESCE(json_extract(data, '$.outcome'), ''),
	COALESCE(json_extract(data, '$.environment_error'), '') <> '',
	COALESCE(json_extract(data, '$.need'), '') = '` + measures.NeedRoundLimit + `',
	COALESCE(json_extract(data, '$.need'), '') <> ''`

const attemptEvidenceMetadata = `SELECT ` + attemptEvidenceColumns + `
	FROM attempts INDEXED BY attempts_evidence WHERE id = ?`

const (
	evidenceEventKinds          = `kind IN ('` + string(agent.EventResult) + `', '` + string(agent.EventEnd) + `', '` + apitransport.EventTerminal + `')`
	endEventWithoutContinuation = `CAST(json_remove(data, '$.Session', '$.Resume') AS BLOB)`
	terminalEventCause          = `CASE WHEN kind = '` + apitransport.EventTerminal + `' AND json_valid(data)
	THEN substr(json_extract(data, '$.cause'), 1, 64) END`
)

// Compute the JSON projections when indexing events, so reading the end
// reason or terminal cause never loads the original continuation or complaint.
var endEventEvidence = fmt.Sprintf(`CASE WHEN kind = '%s' AND json_valid(data)
	AND length(%s) <= %d THEN %s END`,
	agent.EventEnd, endEventWithoutContinuation, AttemptEvidenceLimit, endEventWithoutContinuation)

// AttemptEvidence identifies a suffix of relevant events, in sequence order.
// Sequence gaps identify excluded event kinds. Truncated marks evidence
// omitted at the byte bound; Unavailable marks a missing event report.
type AttemptEvidence struct {
	AttemptID    string
	Cause        apitransport.TerminalCause
	Events       []AttemptEvent
	LastSequence int64
	Truncated    bool
	Unavailable  bool
}

// AttemptEvidence reads just the screened result, end and terminal reports.
// Select backwards by the attempt/sequence key and never transfer an oversized
// payload from SQLite. Preserve whole JSON events or an omission marker.
func (s *Store) AttemptEvidence(ctx context.Context, id string) (AttemptEvidence, error) {
	evidence := AttemptEvidence{AttemptID: id}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return evidence, err
	}
	defer func() { _ = tx.Rollback() }()
	var state measures.State
	var settlement measures.Settlement
	var outcome measures.Outcome
	var hasEnvironmentError, roundLimit, hasNeed bool
	err = tx.QueryRowContext(ctx, attemptEvidenceMetadata, id).
		Scan(&state, &settlement, &outcome, &hasEnvironmentError, &roundLimit, &hasNeed)
	if errors.Is(err, sql.ErrNoRows) {
		return evidence, ErrUnknownAttempt
	}
	if err != nil {
		return evidence, err
	}
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(sequence), 0) FROM attempt_events WHERE attempt_id = ?", id).Scan(&evidence.LastSequence); err != nil {
		return evidence, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT sequence, kind,
		CASE
			WHEN kind = ? THEN `+endEventEvidence+`
			WHEN length(data) <= ? THEN data
		END, `+terminalEventCause+`
		FROM attempt_events INDEXED BY attempt_events_evidence
		WHERE attempt_id = ? AND `+evidenceEventKinds+`
		ORDER BY sequence DESC`, agent.EventEnd, AttemptEvidenceLimit, id)
	if err != nil {
		return evidence, err
	}
	defer func() { _ = rows.Close() }()
	remaining := AttemptEvidenceLimit
	for rows.Next() {
		var event AttemptEvent
		var cause sql.NullString
		if err := rows.Scan(&event.Sequence, &event.Kind, &event.Data, &cause); err != nil {
			return evidence, err
		}
		if terminal := apitransport.TerminalCause(cause.String); evidence.Cause == "" && cause.Valid && terminal.Valid() {
			evidence.Cause = terminal
		}
		// Only the payload of the relevant decoded kind is evidence. In
		// particular, the End event's continuation is private.
		var fields map[string]json.RawMessage
		if len(event.Data) != 0 {
			if err := json.Unmarshal(event.Data, &fields); err != nil {
				return evidence, err
			}
		}
		public := make(map[string]json.RawMessage)
		for _, key := range []string{"Kind", "Redacted", "Truncated"} {
			if value, ok := fields[key]; ok {
				public[key] = value
			}
		}
		switch event.Kind {
		case agent.EventResult:
			if value, ok := fields["Result"]; ok {
				public["Result"] = value
			}
		case agent.EventEnd:
			if value, ok := fields["End"]; ok {
				public["End"] = value
			}
		case apitransport.EventTerminal:
			for _, key := range []string{"cause", "problems"} {
				if value, ok := fields[key]; ok {
					public[key] = value
				}
			}
		}
		data, err := json.Marshal(public)
		if err != nil {
			return evidence, err
		}
		// Charge space for sequence, kind and framing as well as the JSON.
		const overhead = 64
		oversized := event.Data == nil || len(data)+overhead > AttemptEvidenceLimit
		boundary := !oversized && len(data)+overhead > remaining
		if oversized || boundary {
			evidence.Truncated = true
			event.Data = []byte(`{"Truncated":true}`)
		} else {
			event.Data = data
		}
		size := len(event.Data) + overhead
		if size > remaining {
			break
		}
		evidence.Events = append(evidence.Events, event)
		remaining -= size
		// A single event larger than the entire budget can only have a
		// marker. Keep surrounding evidence if it fits. Otherwise this is
		// the boundary of the suffix, so older events are omitted.
		if boundary {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return evidence, err
	}
	slices.Reverse(evidence.Events)
	evidence.Unavailable = len(evidence.Events) == 0
	switch {
	case state == measures.StateExpired || settlement == measures.SettlementFenced:
		evidence.Cause = apitransport.CauseLease
	case hasEnvironmentError:
		evidence.Cause = apitransport.CauseEnvironment
	case roundLimit:
		evidence.Cause = apitransport.CauseLimit
	case evidence.Cause == "" && (outcome == measures.OutcomeFailed || outcome == measures.OutcomeStopped && !hasNeed):
		evidence.Cause = apitransport.CauseUnavailable
	}
	return evidence, nil
}

// AttemptLog reads the stored stderr bytes in stream order.
func (s *Store) AttemptLog(ctx context.Context, id string) ([]byte, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT data FROM attempt_logs WHERE attempt_id = ? ORDER BY offset", id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var log []byte
	for rows.Next() {
		var chunk []byte
		if err := rows.Scan(&chunk); err != nil {
			return nil, err
		}
		log = append(log, chunk...)
	}
	return log, rows.Err()
}

// AttemptWorldCalls reads complete world calls in number order.
func (s *Store) AttemptWorldCalls(ctx context.Context, id string) ([]apitransport.WorldCall, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT number, size, data FROM attempt_world_calls
		WHERE attempt_id = ? ORDER BY number, offset`, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var calls []apitransport.WorldCall
	var current int64
	var data []byte
	for rows.Next() {
		var number, size int64
		var chunk []byte
		if err := rows.Scan(&number, &size, &chunk); err != nil {
			return nil, err
		}
		if current != number {
			current = number
			data = nil
		}
		data = append(data, chunk...)
		if int64(len(data)) == size {
			var call apitransport.WorldCall
			if err := json.Unmarshal(data, &call); err != nil {
				return nil, fmt.Errorf("parse world call %d: %w", number, err)
			}
			calls = append(calls, call)
		}
	}
	return calls, rows.Err()
}

// RecordRoundFiles stores one round's files. Rounds are contiguous from 1 and a
// round already held is left as it was.
//
// Deliberate duplication: RecordCommandResult applies the same contiguous
// sequence and replay rules to command results. Share the sequencing logic
// when another upload stream needs those rules for individual payloads.
func (l *Leases) RecordRoundFiles(ctx context.Context, runner, id string, generation, round int64, files map[string][]byte) (int64, error) {
	return l.recordUpload(ctx, runner, id, generation, func(tx *sql.Tx, _ AttemptRecord) (int64, error) {
		var end int64
		err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(round), 0) FROM attempt_round_files WHERE attempt_id = ?", id).Scan(&end)
		if err != nil {
			return 0, err
		}
		if len(files) == 0 {
			return 0, errors.New("round files are required")
		}
		if round < 1 || round > end+1 {
			return 0, ErrUploadGap
		}
		if round <= end {
			// The attempt and round key detects a repeat. A repeat keeps the
			// first bytes even when the files differ.
			return end, nil
		}
		for name, data := range files {
			// An empty file can arrive as a nil slice, which SQLite binds as NULL.
			if _, err := tx.ExecContext(ctx, "INSERT INTO attempt_round_files VALUES (?, ?, ?, ?)", id, round, name, nonNil(data)); err != nil {
				return 0, err
			}
		}
		return round, nil
	})
}

// RecordCommandResult appends the next result for an attempt, or acknowledges
// a result whose number is already held.
//
// Deliberate duplication: RecordRoundFiles applies the same contiguous
// sequence and replay rules to round files. Share the sequencing logic
// when another upload stream needs those rules for individual payloads.
func (l *Leases) RecordCommandResult(ctx context.Context, runner, id string, generation int64, result CommandResult) (int64, error) {
	return l.recordUpload(ctx, runner, id, generation, func(tx *sql.Tx, _ AttemptRecord) (int64, error) {
		var end int64
		err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(number), 0) FROM attempt_command_results WHERE attempt_id = ?", id).Scan(&end)
		if err != nil {
			return 0, err
		}
		if result.Number < 1 || result.Number-1 > end {
			return 0, ErrUploadGap
		}
		if result.Number <= end {
			// The attempt and number detect repeats and keep the first result.
			return end, nil
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO attempt_command_results VALUES (?, ?, ?, ?, ?, ?, ?)",
			id, result.Number, result.Name, result.Outcome, result.ExitStatus, result.MachineDigest, l.cfg.Now().UnixNano())
		if err != nil {
			return 0, err
		}
		if result.Host {
			_, err = tx.ExecContext(ctx, "INSERT INTO attempt_host_command_results VALUES (?, ?)", id, result.Number)
		}
		return result.Number, err
	})
}

// CommandResults reads the target command results in execution order.
func (s *Store) CommandResults(ctx context.Context, attemptID string) ([]CommandResult, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT result.number, result.name, result.outcome, result.exit_status, result.machine_digest,
		EXISTS (SELECT 1 FROM attempt_host_command_results AS host
			WHERE host.attempt_id = result.attempt_id AND host.number = result.number)
		FROM attempt_command_results AS result WHERE result.attempt_id = ? ORDER BY result.number`, attemptID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var results []CommandResult
	for rows.Next() {
		var result CommandResult
		if err := rows.Scan(&result.Number, &result.Name, &result.Outcome, &result.ExitStatus, &result.MachineDigest, &result.Host); err != nil {
			return nil, err
		}
		results = append(results, result)
	}
	return results, rows.Err()
}

// RecordResult ends the attempt with a result the runner uploaded instead of
// carrying it in a sync. It takes the same path as a result in a sync report.
func (l *Leases) RecordResult(ctx context.Context, runner, id string, generation int64, result AttemptResult) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	record, err := l.store.Attempt(ctx, id)
	if err != nil {
		return err
	}
	if record.Runner != runner || record.Generation != generation {
		return ErrNotHolder
	}
	_, err = l.endAttempt(ctx, record, result, l.cfg.Now())
	return err
}

// AttemptRoundFiles reads the stored files by round.
func (s *Store) AttemptRoundFiles(ctx context.Context, id string) (map[int64]map[string][]byte, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT round, name, data FROM attempt_round_files WHERE attempt_id = ?", id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	rounds := make(map[int64]map[string][]byte)
	for rows.Next() {
		var round int64
		var name string
		var data []byte
		if err := rows.Scan(&round, &name, &data); err != nil {
			return nil, err
		}
		if rounds[round] == nil {
			rounds[round] = make(map[string][]byte)
		}
		rounds[round][name] = data
	}
	return rounds, rows.Err()
}

// nonNil makes an empty file a zero-length BLOB rather than NULL.
func nonNil(data []byte) []byte {
	if data == nil {
		return []byte{}
	}
	return data
}
