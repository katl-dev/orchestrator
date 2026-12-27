package runner

import (
	"encoding/json"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
)

const runnerEventsTable = `CREATE TABLE IF NOT EXISTS runner_events (
	attempt_id TEXT NOT NULL,
	sequence INTEGER NOT NULL,
	kind TEXT NOT NULL,
	data BLOB NOT NULL,
	PRIMARY KEY (attempt_id, sequence)
)`

type turnEvent struct {
	RuntimeMillis int64                      `json:"runtime_millis"`
	RequestMillis int64                      `json:"request_time_millis"`
	LimitReached  bool                       `json:"limit_reached"`
	Cause         apitransport.TerminalCause `json:"cause,omitempty"`
}

// runnerEvent runs under mu. A durable sequence identifies each event on
// restart so replay inserts it between the same harness events.
func (r *Runner) runnerEvent(db stateWriter, a *attempt, kind string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	report, _ := payload.(apitransport.TerminalReport)
	screened, _, err := r.eventData(a, kind, data, report.Cause)
	if err != nil {
		return err
	}
	event := &apiv1.AttemptEvent{Kind: kind, Data: screened}
	if a.replayingEvents {
		a.deferredEvents = append(a.deferredEvents, event)
		return nil
	}
	return r.persistRunnerEvent(db, a, event)
}

func (r *Runner) persistRunnerEvent(db stateWriter, a *attempt, event *apiv1.AttemptEvent) error {
	event.Sequence = a.eventSequence + 1
	if _, err := db.Exec("INSERT INTO runner_events VALUES (?, ?, ?, ?)",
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

// eventData preserves the event slot when the payload cannot be uploaded.
// Its boolean reports credential withholding, which must survive replay.
func (r *Runner) eventData(a *attempt, kind string, data []byte, cause apitransport.TerminalCause) ([]byte, bool, error) {
	var omission apitransport.EventOmission
	switch {
	case !r.screenEvent(a, kind, data):
		omission.Redacted = apitransport.RedactedCredential
	case len(data) > maxEventData:
		omission.Truncated = true
	default:
		return data, false, nil
	}
	marker := struct {
		Kind  string                     `json:"Kind,omitempty"`
		Cause apitransport.TerminalCause `json:"cause,omitempty"`
		apitransport.EventOmission
	}{Kind: kind, Cause: cause, EventOmission: omission}
	if cause != "" {
		// A terminal report keeps its trusted cause even when details are omitted.
		marker.Kind = ""
	}
	encoded, err := json.Marshal(marker)
	return encoded, omission.Redacted != "", err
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
		switch stored[0].Kind {
		case apitransport.EventRequest, apitransport.EventTurn, apitransport.EventTerminal:
			a.appendEvent(stored[0])
			stored = stored[1:]
		default:
			// A withheld harness event occupies its original decoded slot.
			return stored
		}
	}
	return stored
}

func (r *Runner) finishEventReplay(a *attempt, remaining []*apiv1.AttemptEvent) error {
	if !a.replayingEvents || len(remaining) > 0 || a.eventSequence < max(a.eventsAcked, a.eventsTotal) {
		return nil
	}
	a.replayingEvents = false
	for _, event := range a.deferredEvents {
		if err := r.persistRunnerEvent(r.db, a, event); err != nil {
			return err
		}
	}
	a.deferredEvents = nil
	return nil
}
