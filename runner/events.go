package runner

import (
	"encoding/json"
	"fmt"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
)

const runnerEventsTable = `CREATE TABLE IF NOT EXISTS runner_events (
	attempt_id TEXT NOT NULL,
	sequence INTEGER NOT NULL,
	kind TEXT NOT NULL,
	data BLOB NOT NULL,
	PRIMARY KEY (attempt_id, sequence)
)`

type turnEvent struct {
	RuntimeMillis int64 `json:"runtime_millis"`
	RequestMillis int64 `json:"request_time_millis"`
	LimitReached  bool  `json:"limit_reached"`
}

// runnerEvent runs under mu. A durable sequence identifies each event on
// restart so replay inserts it between the same harness events.
func (r *Runner) runnerEvent(a *attempt, kind string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	event := &apiv1.AttemptEvent{Kind: kind, Data: r.eventData(a, kind, data)}
	if a.replayingEvents {
		a.deferredEvents = append(a.deferredEvents, event)
		return nil
	}
	return r.persistRunnerEvent(a, event)
}

func (r *Runner) persistRunnerEvent(a *attempt, event *apiv1.AttemptEvent) error {
	event.Sequence = a.eventSequence + 1
	if _, err := r.db.Exec("INSERT INTO runner_events VALUES (?, ?, ?, ?)",
		a.lease.GetAttemptId(), event.Sequence, event.Kind, event.Data); err != nil {
		return err
	}
	a.appendEvent(event)
	return nil
}

func (a *attempt) appendEvent(event *apiv1.AttemptEvent) {
	a.eventSequence = event.Sequence
	if event.Sequence > a.eventsAcked {
		a.pending = append(a.pending, event)
	}
}

func (r *Runner) eventData(a *attempt, kind string, data []byte) []byte {
	data = r.screenEvent(a, agent.EventKind(kind), data)
	if len(data) > maxEventData {
		return fmt.Appendf(nil, `{"Kind":%q,"Truncated":true}`, kind)
	}
	return data
}

func (r *Runner) storedRunnerEvents(id string, base int64) ([]*apiv1.AttemptEvent, error) {
	rows, err := r.db.Query(`SELECT sequence, kind, data FROM runner_events
		WHERE attempt_id = ? AND sequence > ? ORDER BY sequence`, id, base)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var events []*apiv1.AttemptEvent
	for rows.Next() {
		event := &apiv1.AttemptEvent{}
		if err := rows.Scan(&event.Sequence, &event.Kind, &event.Data); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

func (a *attempt) replayRunnerEvents(stored []*apiv1.AttemptEvent) []*apiv1.AttemptEvent {
	for len(stored) > 0 && stored[0].Sequence == a.eventSequence+1 {
		a.appendEvent(stored[0])
		stored = stored[1:]
	}
	return stored
}

func (r *Runner) finishEventReplay(a *attempt, remaining []*apiv1.AttemptEvent) error {
	if !a.replayingEvents || len(remaining) > 0 || a.eventSequence < max(a.eventsAcked, a.eventsTotal) {
		return nil
	}
	a.replayingEvents = false
	for _, event := range a.deferredEvents {
		if err := r.persistRunnerEvent(a, event); err != nil {
			return err
		}
	}
	a.deferredEvents = nil
	return nil
}
