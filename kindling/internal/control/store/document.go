package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sync"

	_ "modernc.org/sqlite"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// Load returns an issue's document, empty when none is stored.
func (s *Store) Load(n int) (issue.Document, error) {
	defer s.Lock(n)()
	return s.Read(n)
}

// Lock takes the lock of one issue's document and returns its release.
func (s *Store) Lock(n int) func() {
	value, _ := s.locks.LoadOrStore(n, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// Read returns the last committed document without waiting for the issue
// lock. A caller that reads and then saves must hold the issue lock across
// both operations.
func (s *Store) Read(n int) (issue.Document, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if s.db == nil {
		return issue.Document{}, fmt.Errorf("kindling store %s is closed", s.path)
	}
	return s.readRow(s.db, n)
}

type querier interface {
	QueryRow(query string, args ...any) *sql.Row
}

func (s *Store) readRow(q querier, n int) (issue.Document, error) {
	var data []byte
	err := q.QueryRow("SELECT document FROM issues WHERE number = ?", n).Scan(&data)
	if err == sql.ErrNoRows {
		return issue.Document{}, nil
	}
	if err != nil {
		return issue.Document{}, fmt.Errorf("%s: issue %d: %w", s.path, n, err)
	}
	d, err := decodeDocument(data)
	if err != nil {
		return issue.Document{}, fmt.Errorf("%s: issue %d: %w", s.path, n, err)
	}
	return d, nil
}

func decodeDocument(data []byte) (issue.Document, error) {
	var d *issue.Document
	if err := json.Unmarshal(data, &d); err != nil {
		return issue.Document{}, err
	}
	if d == nil {
		return issue.Document{}, fmt.Errorf("expected an issue document")
	}
	return *d, nil
}

// Edit is Update for an edit that always changes the document.
func (s *Store) Edit(n int, edit func(*issue.Document)) error {
	_, err := s.Update(n, func(d *issue.Document) bool {
		edit(d)
		return true
	})
	return err
}

// Update holds the issue lock and writes the document and its index in one
// transaction. The edit callback only mutates the document.
func (s *Store) Update(n int, edit func(*issue.Document) bool) (bool, error) {
	defer s.Lock(n)()
	var d issue.Document
	var changed bool
	err := s.transact(func(tx *sql.Tx) error {
		var err error
		d, err = s.readRow(tx, n)
		if err != nil {
			return err
		}
		changed = edit(&d)
		if !changed {
			return nil
		}
		return writeRow(tx, n, &d)
	})
	if err == nil && changed {
		d.Displays(s.index)
	}
	return changed, err
}

// Save is called with the issue lock held. Repeating it replaces the same
// issue row and adds only published IDs absent from the index.
func (s *Store) Save(n int, d *issue.Document) error {
	if err := s.transact(func(tx *sql.Tx) error { return writeRow(tx, n, d) }); err != nil {
		return err
	}
	d.Displays(s.index)
	return nil
}

func writeRow(tx *sql.Tx, n int, d *issue.Document) error {
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`
		INSERT INTO issues (number, document) VALUES (?, ?)
		ON CONFLICT(number) DO UPDATE SET document = excluded.document
	`, n, string(data)); err != nil {
		return err
	}
	d.Displays(func(d *issue.Display) {
		if err == nil && d.ID != 0 {
			_, err = tx.Exec("INSERT OR IGNORE INTO published (id) VALUES (?)", d.ID)
		}
	})
	return err
}

func (s *Store) index(d *issue.Display) {
	if d.ID != 0 {
		s.published.Store(d.ID, true)
	}
}

// Published reports whether the comment is one a stored display records.
func (s *Store) Published(id int64) bool {
	_, ok := s.published.Load(id)
	return ok
}
