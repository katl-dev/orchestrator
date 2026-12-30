package store

import "testing"

// Reject upgrading a store without marking the window review's path keys, which
// were recorded without the tree they named.
func TestUpgradeMarksLegacySpreadPaths(t *testing.T) {
	s := New(t.TempDir())
	t.Cleanup(func() { _ = s.Close() })
	if _, _, err := s.Create("o/r"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO spread_review (id, document) VALUES (1, '{"Cursor":"c"}'); PRAGMA user_version = 8`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	if _, _, err := s.Create("o/r"); err != nil {
		t.Fatal(err)
	}

	var cursor string
	var marked bool
	err := s.db.QueryRow(`SELECT json_extract(document, '$.Cursor'), json_extract(document, '$.CheckLegacyPaths') FROM spread_review`).Scan(&cursor, &marked)
	if err != nil || cursor != "c" || !marked {
		t.Fatalf("after upgrade: cursor %q, marked %t, error %v", cursor, marked, err)
	}
}
