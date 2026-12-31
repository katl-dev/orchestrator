package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

const planningTrialSchema = `
	CREATE TABLE IF NOT EXISTS planning_trial (
		id INTEGER PRIMARY KEY CHECK (id = 1), document TEXT NOT NULL
	);
	CREATE TABLE IF NOT EXISTS planning_trial_decisions (
		number INTEGER PRIMARY KEY CHECK (number > 0), document TEXT NOT NULL
	);
`

const (
	trialBlockSize  = 10
	trialBlockLimit = 20
	trialDuration   = 12 * 7 * 24 * time.Hour
)

type TrialArm string

const (
	TrialPlanned TrialArm = "planned"
	TrialDirect  TrialArm = "direct"
)

// TrialDecision preserves the filing record and the original decision even
// when a later observation crosses over to the other route.
type TrialDecision struct {
	Issue     int
	Source    issue.FiledReviewFollowUp
	Position  int // one-based across all blocks, zero for exclusions
	DecidedAt time.Time
	Arm       TrialArm
	Exclusion string
	Crossover string
}

type TrialState struct {
	Activated  time.Time
	Next       int // zero-based position of the next assignment
	Closed     string
	SafetyStop string
}

func (s TrialState) Enrolling() bool { return !s.Activated.IsZero() && s.Closed == "" }

func (s TrialState) expired(now time.Time) bool {
	return s.Enrolling() && !now.Before(s.Activated.Add(trialDuration))
}

type planningTrial struct {
	TrialState
	Blocks [][trialBlockSize]TrialArm
}

type TrialObservation struct {
	State    TrialState
	Decision *TrialDecision
}

// ActivatePlanningTrial reserves the singleton for this repository. Restart
// or retry finds the same row, even after enrollment is permanently closed.
func (s *Store) ActivatePlanningTrial(now time.Time) error {
	if now.IsZero() {
		return fmt.Errorf("planning trial needs an activation time")
	}
	data, err := json.Marshal(planningTrial{TrialState: TrialState{Activated: now.UTC()}})
	if err != nil {
		return err
	}
	return s.transact(func(tx *sql.Tx) error {
		_, err := tx.Exec("INSERT OR IGNORE INTO planning_trial(id, document) VALUES (1, ?)", string(data))
		return err
	})
}

// ObservePlanningTrial reads the decision and stop state together. If the
// window has elapsed, the observation latches the expiry in the store.
func (s *Store) ObservePlanningTrial(n int, now func() time.Time) (TrialObservation, error) {
	s.dbMu.RLock()
	if s.db == nil {
		s.dbMu.RUnlock()
		return TrialObservation{}, fmt.Errorf("kindling store %s is closed", s.path)
	}
	state, decision, err := readPlanningTrial(s.db, n)
	s.dbMu.RUnlock()
	if err != nil {
		return TrialObservation{}, err
	}
	if state.expired(now()) {
		return s.DecidePlanningTrial(n, now, nil, nil)
	}
	return TrialObservation{State: state.TrialState, Decision: decision}, nil
}

func readPlanningTrial(q querier, n int) (planningTrial, *TrialDecision, error) {
	var state planningTrial
	var saved, decided []byte
	err := q.QueryRow(`
		SELECT t.document, d.document FROM planning_trial t
		LEFT JOIN planning_trial_decisions d ON d.number = ?
		WHERE t.id = 1
	`, n).Scan(&saved, &decided)
	if errors.Is(err, sql.ErrNoRows) {
		return state, nil, nil
	}
	if err != nil {
		return state, nil, err
	}
	if err := json.Unmarshal(saved, &state); err != nil {
		return state, nil, err
	}
	if decided == nil {
		return state, nil, nil
	}
	var decision TrialDecision
	err = json.Unmarshal(decided, &decision)
	return state, &decision, err
}

func writePlanningTrial(tx *sql.Tx, state planningTrial) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	_, err = tx.Exec("UPDATE planning_trial SET document = ? WHERE id = 1", string(data))
	return err
}

// DecidePlanningTrial returns the same decision on repeat, including an
// exclusion, and consumes a place only for a new eligible issue. The clock,
// prior decision, current document and allocation are checked in one write
// transaction. evaluate is a pure edit-style callback; a false result leaves
// the issue undecided. A nil evaluator only settles expiry.
func (s *Store) DecidePlanningTrial(n int, now func() time.Time, random rand.Source, evaluate func(issue.Document) (issue.FiledReviewFollowUp, string, bool)) (TrialObservation, error) {
	var o TrialObservation
	err := s.transact(func(tx *sql.Tx) error {
		state, decision, err := readPlanningTrial(tx, n)
		if err != nil {
			return err
		}
		at := now().UTC()
		if state.expired(at) {
			state.Closed = "time-limit"
			if err := writePlanningTrial(tx, state); err != nil {
				return err
			}
		}
		o = TrialObservation{State: state.TrialState, Decision: decision}
		if decision != nil || evaluate == nil || !state.Enrolling() {
			return nil
		}
		doc, err := s.readRow(tx, n)
		if err != nil {
			return err
		}
		source, exclusion, ok := evaluate(doc)
		if !ok {
			return nil
		}
		d := TrialDecision{Issue: n, Source: source, DecidedAt: at, Exclusion: exclusion}
		if exclusion == "" {
			state.assign(&d, random)
			if err := writePlanningTrial(tx, state); err != nil {
				return err
			}
		}
		data, err := json.Marshal(d)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO planning_trial_decisions(number, document) VALUES (?, ?)", n, string(data)); err != nil {
			return err
		}
		o = TrialObservation{State: state.TrialState, Decision: &d}
		return nil
	})
	if err != nil {
		return TrialObservation{}, err
	}
	return o, nil
}

func (t *planningTrial) assign(d *TrialDecision, random rand.Source) {
	block, offset := t.Next/trialBlockSize, t.Next%trialBlockSize
	if offset == 0 {
		var arms [trialBlockSize]TrialArm
		for i := range arms {
			arms[i] = TrialPlanned
			if i >= trialBlockSize/2 {
				arms[i] = TrialDirect
			}
		}
		shuffle := rand.Shuffle
		if random != nil {
			shuffle = rand.New(random).Shuffle
		}
		shuffle(len(arms), func(i, j int) { arms[i], arms[j] = arms[j], arms[i] })
		t.Blocks = append(t.Blocks, arms)
	}
	d.Arm = t.Blocks[block][offset]
	t.Next++
	d.Position = t.Next
	if t.Next == trialBlockLimit*trialBlockSize {
		t.Closed = "place-limit"
	}
}

// StopPlanningTrial latches the first safety reason even after ordinary
// enrollment has closed. A repeat finds that reason already recorded.
func (s *Store) StopPlanningTrial(reason string) error {
	if reason == "" {
		return fmt.Errorf("planning trial safety stop needs a reason")
	}
	return s.transact(func(tx *sql.Tx) error {
		state, _, err := readPlanningTrial(tx, 0)
		if err != nil || state.Activated.IsZero() || state.SafetyStop != "" {
			return err
		}
		state.SafetyStop = reason
		if state.Enrolling() {
			state.Closed = "safety-stop"
		}
		return writePlanningTrial(tx, state)
	})
}

// RecordTrialCrossover preserves the first trigger on an assigned issue. A
// repeat or a later trigger leaves both the original assignment and reason.
func (s *Store) RecordTrialCrossover(n int, reason string) error {
	if reason == "" {
		return fmt.Errorf("planning trial crossover needs a reason")
	}
	return s.transact(func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			UPDATE planning_trial_decisions SET document = json_set(document, '$.Crossover', ?)
			WHERE number = ? AND json_extract(document, '$.Arm') <> '' AND json_extract(document, '$.Crossover') = ''
		`, reason, n)
		return err
	})
}

// TrialExclusions counts durable decisions, one per issue.
func (s *Store) TrialExclusions() (map[string]int, error) {
	counts := make(map[string]int)
	err := s.transact(func(tx *sql.Tx) error {
		rows, err := tx.Query(`
			SELECT json_extract(document, '$.Exclusion') AS reason, COUNT(*)
			FROM planning_trial_decisions WHERE reason <> '' GROUP BY reason
		`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var reason string
			var count int
			if err := rows.Scan(&reason, &count); err != nil {
				return err
			}
			counts[reason] = count
		}
		return rows.Err()
	})
	return counts, err
}
