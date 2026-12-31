package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	_ "modernc.org/sqlite"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// InterruptedIssues lists issues with a suspended job, pending completion
// or a replacement decision still awaiting its effects.
func (s *Store) InterruptedIssues(ctx context.Context) ([]int, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if s.db == nil {
		return nil, errors.New("kindling store is closed")
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT number, json_extract(document, '$.ledger'),
			json_type(document, '$.suspended') = 'object' OR json_type(document, '$.completing') = 'object'
		FROM issues WHERE json_type(document, '$.suspended') = 'object' OR json_type(document, '$.completing') = 'object'
			OR EXISTS (SELECT 1 FROM json_each(document, '$.ledger.attempts') a WHERE json_extract(a.value, '$.triage.action') = ?)`,
		ledger.TriageReplace)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var issues []int
	for rows.Next() {
		var n int
		var active sql.NullBool
		var raw []byte
		if err := rows.Scan(&n, &raw, &active); err != nil {
			return nil, err
		}
		if !active.Bool {
			var l ledger.Ledger
			if err := json.Unmarshal(raw, &l); err != nil {
				return nil, err
			}
			if l.PendingReviewedReplacement() == nil {
				continue
			}
		}
		issues = append(issues, n)
	}
	return issues, rows.Err()
}

// EpicSplits returns the splits in progress, by their home issue.
func (s *Store) EpicSplits() (map[int]*issue.EpicSplit, error) {
	splits := map[int]*issue.EpicSplit{}
	err := s.transact(func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT number, json_extract(document, '$.epic_split') FROM issues WHERE json_type(document, '$.epic_split') = 'object'")
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var n int
			var raw []byte
			if err := rows.Scan(&n, &raw); err != nil {
				return err
			}
			var split issue.EpicSplit
			if err := json.Unmarshal(raw, &split); err != nil {
				return err
			}
			splits[n] = &split
		}
		return rows.Err()
	})
	return splits, err
}

// RecordMachine keeps a record beside the database, once per distinct content,
// and returns the digest that names it.
func (s *Store) RecordMachine(record any) (string, error) {
	data, err := json.Marshal(record)
	if err != nil {
		return "", err
	}
	data = append(data, '\n')
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	dir := filepath.Join(filepath.Dir(s.path), "machines")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	s.machineMu.Lock()
	defer s.machineMu.Unlock()
	path := filepath.Join(dir, digest+".json")
	// Concurrent launches with the same observations share an immutable record.
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		return digest, err
	}
	f, err := os.CreateTemp(dir, ".machine-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return "", err
	}
	// A digest becomes visible only after its complete record has been written.
	return digest, os.Link(f.Name(), path)
}

// FiledMerges is what one issue's document holds of merged heads and the issues
// filed for their findings, both by pull request.
type FiledMerges struct {
	Merges map[int]issue.SpreadMerge
	Filed  map[int]map[string]int
}

// FiledMerges reads only the documents that hold both.
func (s *Store) FiledMerges() ([]FiledMerges, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	rows, err := s.db.Query(`
		SELECT json_extract(document, '$.spread_merges'), json_extract(document, '$.filed')
		FROM issues WHERE json_type(document, '$.spread_merges') = 'object'
			AND json_type(document, '$.filed') = 'object'`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var found []FiledMerges
	for rows.Next() {
		var mergesJSON, filedJSON string
		if err := rows.Scan(&mergesJSON, &filedJSON); err != nil {
			return nil, err
		}
		var f FiledMerges
		if err := json.Unmarshal([]byte(mergesJSON), &f.Merges); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(filedJSON), &f.Filed); err != nil {
			return nil, err
		}
		found = append(found, f)
	}
	return found, rows.Err()
}

// RecordedDependants returns the reverse side of waits the ledger retains,
// including an ordinary prerequisite whose link is absent from GitHub's read.
func (s *Store) RecordedDependants(ctx context.Context, blocker int) ([]int, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if s.db == nil {
		return nil, errors.New("kindling store is closed")
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT number, json_extract(document, '$.ledger') FROM issues
		WHERE number != ? AND (EXISTS (
			SELECT 1 FROM json_each(document, '$.ledger.delivery_waits') w
			WHERE json_extract(w.value, '$.blocker') = ?
		) OR EXISTS (
			SELECT 1 FROM json_each(document, '$.ledger.attempts') a
			WHERE json_extract(a.value, '$.blocker') = ? OR ? IN (
				SELECT value FROM json_each(a.value, '$.blockers')
			) OR json_extract(a.value, '$.replan.blocker') = ? OR ? IN (
				SELECT value FROM json_each(a.value, '$.replan.blockers')
			)
		)) ORDER BY number`, blocker, blocker, blocker, blocker, blocker, blocker)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var numbers []int
	for rows.Next() {
		var n int
		var raw []byte
		if err := rows.Scan(&n, &raw); err != nil {
			return nil, err
		}
		var l ledger.Ledger
		if err := json.Unmarshal(raw, &l); err != nil {
			return nil, err
		}
		if slices.Contains(l.HeldBlockers(), blocker) || slices.ContainsFunc(l.DeliveryWaits, func(w ledger.DeliveryWait) bool {
			return w.Blocker == blocker
		}) {
			numbers = append(numbers, n)
		}
	}
	return numbers, rows.Err()
}
