package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
)

// SpreadRow is the one row the repository's spread review keeps, in the type of
// its owner.
type SpreadRow[T any] struct {
	store    *Store
	defaults func() T
}

// Spread reads a stored row over defaults, so that a field the row predates
// keeps its default. An absent row is T's zero value.
func Spread[T any](s *Store, defaults func() T) SpreadRow[T] {
	return SpreadRow[T]{store: s, defaults: defaults}
}

func (r SpreadRow[T]) read(q querier) (T, error) {
	var zero T
	var data []byte
	err := q.QueryRow("SELECT document FROM spread_review WHERE id = 1").Scan(&data)
	if err == sql.ErrNoRows {
		return zero, nil
	}
	if err != nil {
		return zero, err
	}
	value := r.defaults()
	doc := &value
	if err := json.Unmarshal(data, &doc); err != nil {
		return zero, err
	}
	if doc == nil {
		return zero, fmt.Errorf("expected a repository spread document")
	}
	return *doc, nil
}

// Load returns the row.
func (r SpreadRow[T]) Load() (T, error) {
	var zero T
	s := r.store
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if s.db == nil {
		return zero, fmt.Errorf("kindling store %s is closed", s.path)
	}
	return r.read(s.db)
}

// Edit replaces the row in the same transaction as reading its prior state.
func (r SpreadRow[T]) Edit(edit func(*T)) error {
	return r.store.transact(func(tx *sql.Tx) error {
		doc, err := r.read(tx)
		if err != nil {
			return err
		}
		edit(&doc)
		data, err := json.Marshal(doc)
		if err != nil {
			return err
		}
		_, err = tx.Exec("INSERT INTO spread_review (id, document) VALUES (1, ?) ON CONFLICT(id) DO UPDATE SET document = excluded.document", string(data))
		return err
	})
}
