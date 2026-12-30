package store_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/spend"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
)

// movedRawStore is a store of repository o/r that a test can read and write
// beside, as another process would.
type movedRawStore struct {
	t     *testing.T
	state string
	s     *store.Store
}

func newMovedRawStore(t *testing.T) *movedRawStore {
	t.Helper()
	state := t.TempDir()
	m := &movedRawStore{t: t, state: state, s: store.New(state)}
	t.Cleanup(func() { _ = m.s.Close() })
	return m
}

// start opens the store as kindling does at startup.
func (m *movedRawStore) start() error {
	m.t.Helper()
	if err := m.s.Close(); err != nil {
		m.t.Fatal(err)
	}
	lock, _, err := m.s.Start("o/r", slog.New(slog.DiscardHandler))
	if lock != nil {
		controltest.ReleaseStoreLock(m.t, lock)
	}
	return err
}

func (m *movedRawStore) mustStart() {
	m.t.Helper()
	if err := m.start(); err != nil {
		m.t.Fatal(err)
	}
}

func (m *movedRawStore) database() *sql.DB {
	m.t.Helper()
	dsn := url.URL{Scheme: "file", Path: m.s.Path(), RawQuery: "mode=rw"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(func() { _ = db.Close() })
	return db
}

func (m *movedRawStore) write(n int, data string) {
	m.t.Helper()
	if _, err := m.database().Exec(`
		INSERT INTO issues (number, document) VALUES (?, ?)
		ON CONFLICT(number) DO UPDATE SET document = excluded.document
	`, n, data); err != nil {
		m.t.Fatal(err)
	}
}

func (m *movedRawStore) raw(n int) []byte {
	m.t.Helper()
	var data []byte
	if err := m.database().QueryRow("SELECT document FROM issues WHERE number = ?", n).Scan(&data); err != nil {
		m.t.Fatalf("issue %d: %v", n, err)
	}
	return data
}

func (m *movedRawStore) document(n int) issue.Document {
	m.t.Helper()
	var d issue.Document
	if err := json.Unmarshal(m.raw(n), &d); err != nil {
		m.t.Fatalf("issue %d: %v", n, err)
	}
	return d
}

// A legacy row has a baseline and a charge, but no attempt token or rate
// snapshot. Rewriting it must preserve that distinction.
func TestLegacyLedgerKeepsChargeAndBaseline(t *testing.T) {
	m := newMovedRawStore(t)
	m.mustStart()
	m.write(7, `{"ledger":{"attempts":[{
		"role":"implementer","profile":"one/a/low","session":"s1","outcome":"done",
		"cost":12.5,"started":"2026-12-06T00:00:00Z",
		"session_usage":[{"model":"m","input":90,"output":4,"cache_read":5,"cache_write":6}]
	}]}}`)
	m.mustStart()

	doc := controltest.Load(t, m.s, 7)
	l := doc.Ledger
	wantBaseline := []agent.Usage{{Model: "m", Input: 90, Output: 4, CacheRead: 5, CacheWrite: 6}}
	if got := l.SessionBaseline("s1"); !slices.Equal(got, wantBaseline) {
		t.Fatalf("baseline = %+v, want %+v", got, wantBaseline)
	}

	body := issue.RenderLedger(l)
	if !strings.Contains(body, "| No recorded rates | $12.50 |") || !strings.Contains(body, "Total recorded spend: $12.50") {
		t.Errorf("rewritten ledger missing legacy charge or rates indication:\n%s", body)
	}
	controltest.Edit(t, m.s, 7, func(d *issue.Document) { d.Ledger = l })

	var raw struct {
		Ledger struct {
			Attempts []map[string]json.RawMessage
		}
	}
	data := m.raw(7)
	if err := json.Unmarshal(data, &raw); err != nil || len(raw.Ledger.Attempts) != 1 {
		t.Fatalf("rewritten ledger = %+v, err = %v", raw, err)
	}
	if _, present := raw.Ledger.Attempts[0]["usage"]; present {
		t.Errorf("legacy row acquired a usage field: %s", raw.Ledger.Attempts[0]["usage"])
	}
	if string(raw.Ledger.Attempts[0]["cost_unverified"]) != "true" {
		t.Errorf("legacy row lost its cost uncertainty: %s", data)
	}
	rewritten := controltest.Load(t, m.s, 7).Ledger
	if !slices.Equal(rewritten.SessionBaseline("s1"), wantBaseline) || rewritten.TotalSpend() != 12.5 {
		t.Errorf("rewritten ledger = %+v", rewritten)
	}
}

// A store left at version 1 lets a pre-suspension binary accept it and drop
// the suspended result and spend on its next write.
func TestStoreWithSuspendedRoundRequiresNewFormat(t *testing.T) {
	dir := t.TempDir()
	s := store.New(dir)
	t.Cleanup(func() { _ = s.Close() })
	if _, _, err := s.Create("o/r"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Open("o/r"); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	if err := spend.For(s, 7).Save(decidetest.AttemptRow(config.RoleImplementer, decidetest.WithStarted(start), decidetest.WithCost(3)), nil); err != nil {
		t.Fatal(err)
	}
	runs := map[time.Time]*issue.StoredRun{start: {Result: json.RawMessage(`{}`)}}
	if _, err := s.Update(7, func(d *issue.Document) bool {
		return d.Suspend([]time.Time{start}, issue.SuspendedJob{Kind: "implement"}, runs)
	}); err != nil {
		t.Fatal(err)
	}
	d, err := s.Load(7)
	if err != nil || d.Suspended == nil || len(d.Suspended.Attempts) != 1 || d.Suspended.Attempts[0].Attempt.Cost != 3 {
		t.Fatalf("suspended document = %+v, error = %v", d, err)
	}
	var version int
	// Pre-suspension binaries accept only version 1.
	if err := (&movedRawStore{t: t, s: s}).database().QueryRow("PRAGMA user_version").Scan(&version); err != nil || version <= 1 {
		t.Fatalf("suspended store format = %d, want one that version-1 binaries refuse, error = %v", version, err)
	}
}

// A per-issue commit would leave issue 7 settled when decoding issue 8 fails.
func TestStartupSettlementIsAllOrNothing(t *testing.T) {
	m := newMovedRawStore(t)
	m.mustStart()
	controltest.Edit(t, m.s, 7, func(d *issue.Document) {
		d.Running = []ledger.Attempt{decidetest.AttemptRow(config.RoleImplementer, decidetest.WithStarted(decidetest.PlanStarted))}
	})
	m.write(8, `{"running":[{}],"ledger":{"attempts":{}}}`)

	if err := m.start(); err == nil || !strings.Contains(err.Error(), "issue 8") {
		t.Fatalf("open = %v, want error for issue 8", err)
	}
	if d := m.document(7); len(d.Running) != 1 || len(d.Ledger.Attempts) != 0 {
		t.Fatalf("issue 7 changed after issue 8 failed: %+v", d)
	}

	if _, _, err := m.s.Create("o/r"); err != nil {
		t.Fatal(err)
	}
	m.write(8, `{"running":[{"role":"implementer","started":"2026-01-02T03:04:00Z"}]}`)
	m.mustStart()
	for _, n := range []int{7, 8} {
		d := m.document(n)
		if len(d.Running) != 0 || len(d.Ledger.Attempts) != 1 || d.Ledger.Attempts[0].Outcome != ledger.OutcomeAbandoned {
			t.Errorf("issue %d after settlement: %+v", n, d)
		}
	}
}

func writeMovedLegacyStore(t *testing.T, dir string, documents map[int][]byte) {
	t.Helper()
	issues := filepath.Join(dir, "issues")
	if err := os.MkdirAll(issues, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "store.json"), []byte(`{"repository":"o/r","version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for n, data := range documents {
		if err := os.WriteFile(filepath.Join(issues, fmt.Sprintf("%d.json", n)), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// A per-file commit would leave issue 7 imported when issue 8 fails. Reimporting
// the archive would later replace issue 7 with a different ledger.
func TestImportIsAllOrNothing(t *testing.T) {
	m := newMovedRawStore(t)
	legacy := filepath.Join(m.state, "store")
	documents := map[int][]byte{
		7: []byte(`{"ledger":{"attempts":[{"cost":7}]}}`),
		8: []byte("{"),
	}
	writeMovedLegacyStore(t, legacy, documents)

	invalid := filepath.Join(legacy, "issues", "8.json")
	if err := m.start(); err == nil || !strings.Contains(err.Error(), invalid) {
		t.Fatalf("start = %v, want error naming %s", err, invalid)
	}
	db := m.database()
	var version, tables int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 0 {
		t.Fatalf("format after failed import = %d, error = %v", version, err)
	}
	if err := db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name = 'issues'").Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("issue tables after failed import = %d, error = %v", tables, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(invalid); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(invalid, []byte(`{"ledger":{"attempts":[{"cost":8}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	m.mustStart()
	archive := legacy + ".imported"
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("stat legacy store after import = %v", err)
	}
	for _, n := range []int{7, 8} {
		if d := m.document(n); len(d.Ledger.Attempts) != 1 || d.Ledger.Attempts[0].Cost != float64(n) {
			t.Fatalf("imported issue %d = %+v", n, d)
		}
		if _, err := os.Stat(filepath.Join(archive, "issues", fmt.Sprintf("%d.json", n))); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(archive, "issues", "7.json"), []byte(`{"ledger":{"attempts":[{"cost":99}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	m.mustStart()
	if d := m.document(7); len(d.Ledger.Attempts) != 1 || d.Ledger.Attempts[0].Cost != 7 {
		t.Fatalf("restart changed imported issue 7: %+v", d)
	}
}

// Rejects replacing a corrupt database, opening without an integrity check,
// and losing the durability settings when the database reconnects.
func TestStartRefusesCorruptStore(t *testing.T) {
	t.Run("garbage", func(t *testing.T) {
		m := newMovedRawStore(t)
		m.mustStart()
		if err := m.s.Close(); err != nil {
			t.Fatal(err)
		}
		path := m.s.Path()
		garbage := bytes.Repeat([]byte{'x'}, 4096)
		if err := os.WriteFile(path, garbage, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := m.start(); err == nil || !strings.Contains(err.Error(), path) {
			t.Fatalf("start with garbage store = %v, want error naming %s", err, path)
		}
		if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, garbage) {
			t.Fatalf("start changed the garbage file, read error = %v", err)
		}
	})

	t.Run("truncated", func(t *testing.T) {
		m := newMovedRawStore(t)
		m.mustStart()
		s := m.s
		body := strings.Repeat("x", 2000)
		for n := 1; n <= 300; n++ {
			if err := s.Edit(n, func(d *issue.Document) { d.Blocked = &issue.Display{Body: body} }); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(s.Path())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(s.Path(), info.Size()/2); err != nil {
			t.Fatal(err)
		}
		checkRefusal := func(message string) {
			t.Helper()
			before, err := os.ReadFile(s.Path())
			if err != nil {
				t.Fatal(err)
			}
			if err := m.start(); err == nil || !strings.Contains(err.Error(), s.Path()) || !strings.Contains(err.Error(), message) {
				t.Fatalf("start with damaged store = %v, want %q and %s", err, message, s.Path())
			}
			if after, err := os.ReadFile(s.Path()); err != nil || !bytes.Equal(after, before) {
				t.Fatalf("start changed the damaged file, read error = %v", err)
			}
		}
		checkRefusal("integrity check")

		// A short file can be rejected by SQLite before quick_check runs.
		// Restore its length with zeroes so metadata opens but pages remain damaged.
		if err := os.Truncate(s.Path(), info.Size()); err != nil {
			t.Fatal(err)
		}
		checkRefusal("failed its integrity check")
	})
}
