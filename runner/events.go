package runner

import (
	"encoding/json"
	"fmt"

	"github.com/katl-dev/orchestrator/agent"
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
	screened, _ := r.eventData(a, kind, data)
	if report, ok := payload.(apitransport.TerminalReport); ok {
		// The cause is runner-supplied even when the problems are withheld.
		var omission apitransport.TerminalReport
		if err := json.Unmarshal(screened, &omission); err != nil {
			return err
		}
		if omission.Redacted != "" || omission.Truncated {
			omission.Cause = report.Cause
			screened, err = json.Marshal(omission)
			if err != nil {
				return err
			}
		}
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

func (r *Runner) eventData(a *attempt, kind string, data []byte) ([]byte, bool) {
	data, withheld := r.screenEvent(a, agent.EventKind(kind), data)
	if len(data) > maxEventData {
		return fmt.Appendf(nil, `{"Kind":%q,"Truncated":true}`, kind), false
	}
	return data, withheld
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
