package control

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

func legacyMarker(kind, payload string) string {
	return "<!-- kindling:" + kind + " " + base64.StdEncoding.EncodeToString([]byte(payload)) + " -->"
}

func (f *fixture) initStore() {
	f.t.Helper()
	f.reopenStore()
}

func (f *fixture) reopenStore() {
	f.t.Helper()
	if err := f.s.store.close(); err != nil {
		f.t.Fatal(err)
	}
	// In place, so that whatever holds the store sees it reopened.
	f.s.store.forget()
	lock, _, err := f.s.openStore()
	if err != nil {
		f.t.Fatal(err)
	}
	releaseFixtureStoreLock(f.t, lock)
}

// forget drops what a closed store still holds in memory, so that it reopens
// as a new process's would.
func (s *issueStore) forget() {
	s.published.Clear()
	s.locks.Clear()
}

func releaseFixtureStoreLock(t *testing.T, lock *os.File) {
	t.Helper()
	defer func() { _ = lock.Close() }()
	// A child forked by a parallel fixture can inherit the descriptor until
	// exec. Release this fixture's lock before another open can race that exec.
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
}

func requireNext(t *testing.T, f *fixture, want actionKind) {
	t.Helper()
	if got := f.next(); got.kind != want {
		t.Fatalf("next = %v (%s), want %v", got.kind, got.reason, want)
	}
}

// A comment-backed fallback would replan, lose drafts, or treat a Kindling
// display whose marker was removed as a fix request.
func TestEditedDisplaysDoNotChangeWork(t *testing.T) {
	ctx := context.Background()
	t.Run("plan", func(t *testing.T) {
		f, h := newDesign(t, `{"status":"plan","plan":"Keep the saved plan.","need":{},"risk":[]}`)
		f.s.config().Roles[config.RolePlanner] = f.s.config().Roles[config.RoleDesigner]
		f.removeLabel("kind/design")
		f.initStore()
		o, err := f.s.observe(ctx, 7)
		if err != nil {
			t.Fatal(err)
		}
		if err := runPlan(f.s, ctx, jobOf(o), o); err != nil {
			t.Fatal(err)
		}
		requireNext(t, f, actImplement)
		f.edit(func(st *ghState) {
			st.Comments[7] = nil
			st.comment(7, "me", legacyMarker("plan", `{"text":"Replacement."}`))
		})
		f.reopenStore()

		requireNext(t, f, actImplement)
		o, err = f.s.observe(ctx, 7)
		if err != nil || o.plan == nil || o.plan.Text != "Keep the saved plan." || h.calls != 1 {
			t.Fatalf("plan after reopening = %+v, harness calls = %d, error = %v", o.plan, h.calls, err)
		}
		if err := f.s.appendAttempt(ctx, nil, 7, failedImpl("", 1)); err != nil {
			t.Fatal(err)
		}
		if got := f.commentsOn(7, "<!-- kindling:ledger "); len(got) != 0 {
			t.Fatalf("deleted ledger display was recreated: %q", got)
		}
	})

	t.Run("drafts on a merged design", func(t *testing.T) {
		f := newFiling(t, "kind/design")
		f.initStore()
		a := designDone("h1")
		a.Started = planStarted
		mergedDesign(f, a)
		d := leaseDraft()
		if err := f.s.recordDisplay(ctx, 7, func(doc *issue.Document) { doc.AddAttemptDrafts(7, a, []issue.Draft{d}) }); err != nil {
			t.Fatal(err)
		}
		if got := f.commentsOn(7, "<!-- kindling:drafts key:"); len(got) != 1 || !strings.Contains(got[0], d.Body) {
			t.Fatalf("draft display does not contain the filing text: %q", got)
		}
		requireNext(t, f, actFileDrafts)
		f.edit(func(st *ghState) { st.Comments[7] = nil })
		f.reopenStore()
		requireNext(t, f, actFileDrafts)
		f.must()
		if created := f.created(); len(created) != 1 || created[0].Title != d.Title {
			t.Fatalf("created issues = %+v, want %q", created, d.Title)
		}
	})

	t.Run("review and merge request", func(t *testing.T) {
		f := newFixture(t)
		f.initStore()
		head := f.approvedPR(write(t, "kindling/main.go"))
		requireNext(t, f, actAskMerge)
		f.must()
		rec := reviewRow(config.RoleReviewer, issue.OutcomeApprove, head, withStarted(time.Now()))
		if err := f.s.storeUpdate(ctx, &job{issue: 7}, recordedReview{pr: 70, review: issue.Review{Head: head, Verdict: issue.OutcomeApprove}, rec: rec}); err != nil {
			t.Fatal(err)
		}
		requireNext(t, f, actWait)
		f.edit(func(st *ghState) {
			st.Comments[70] = slices.DeleteFunc(st.Comments[70], func(c github.Comment) bool {
				return strings.Contains(c.Body, "<!-- kindling:ready ")
			})
			st.Comments[70][len(st.Comments[70])-1].Body = "Please change this edited display."
		})
		f.reopenStore()
		requireNext(t, f, actWait)
		f.edit(func(st *ghState) { st.comment(70, "me", "Please rename it.") })
		requireNext(t, f, actImplement)
		o, err := f.s.observe(ctx, 7)
		if err != nil {
			t.Fatal(err)
		}
		brief, err := f.s.implementBrief(ctx, o, fixOf(f.next()))
		if err != nil || !strings.Contains(brief, "Please rename it.") || strings.Contains(brief, "edited display") {
			t.Errorf("brief = %q, err = %v", brief, err)
		}
	})
}

// Init imports no legacy comments: a ledger comment that is only a key leaves
// the issue without a document.
func TestInitIgnoresLegacyDecisions(t *testing.T) {
	t.Run("latest ledger is a key", func(t *testing.T) {
		f := newFixture(t)
		f.edit(func(st *ghState) {
			st.comment(7, "me", legacyMarker("ledger", `{"attempts":[{"role":"architect","outcome":"planned"}]}`))
			st.comment(7, "me", legacyMarker("plan", `{"text":"Do not import this."}`))
			st.comment(7, "me", "<!-- kindling:ledger key:ledger -->")
		})
		f.initStore()
		requireNext(t, f, actPlan)
		if data, found := f.rawDocument(7); found {
			t.Fatalf("key-only ledger has a stored document: %s", data)
		}
	})
}

func (f *fixture) rawDocument(n int) ([]byte, bool) {
	f.t.Helper()
	var data []byte
	switch err := f.s.store.db.QueryRow("SELECT document FROM issues WHERE number = ?", n).Scan(&data); err {
	case nil:
		return data, true
	case sql.ErrNoRows:
		return nil, false
	default:
		f.t.Fatal(err)
		return nil, false
	}
}

func (f *fixture) writeRawDocument(n int, data string) {
	f.t.Helper()
	if _, err := f.s.store.db.Exec(`
		INSERT INTO issues (number, document) VALUES (?, ?)
		ON CONFLICT(number) DO UPDATE SET document = excluded.document
	`, n, data); err != nil {
		f.t.Fatal(err)
	}
}

func openTestDatabase(t *testing.T, path string) *sql.DB {
	t.Helper()
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "mode=rw"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func readDocumentAt(t *testing.T, dbPath string, n int) issue.Document {
	t.Helper()
	db := openTestDatabase(t, dbPath)
	defer func() { _ = db.Close() }()
	var data []byte
	if err := db.QueryRow("SELECT document FROM issues WHERE number = ?", n).Scan(&data); err != nil {
		t.Fatalf("%s issue %d: %v", dbPath, n, err)
	}
	var d issue.Document
	if err := json.Unmarshal(data, &d); err != nil {
		t.Fatalf("%s issue %d: %v", dbPath, n, err)
	}
	return d
}

func (f *fixture) runToRepositoryRequest() {
	f.t.Helper()
	// The fixture supplies no repository, so this request stops a healthy run.
	if err := f.s.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "GET repos/o/r") {
		f.t.Fatalf("run = %v, want GET repos/o/r", err)
	}
}

// Rejects a run that refuses a missing store, drops existing rows, or accepts
// a store for another repository.
func TestRunCreatesMissingStore(t *testing.T) {
	// Exercise Run's close and reopen without concurrent forks holding the
	// old lock descriptor until exec.
	f := newSerialFixture(t)
	path := f.s.store.path
	if err := f.s.store.close(); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}

	f.runToRepositoryRequest()
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	f.reopenStore()
	const document = `{"ledger":{"attempts":[{"cost":1}]}}`
	f.writeRawDocument(7, document)

	f.runToRepositoryRequest()
	f.reopenStore()
	if after, found := f.rawDocument(7); !found || string(after) != document {
		t.Fatalf("run changed issue 7 to %s", after)
	}

	if _, err := f.s.store.db.Exec("UPDATE store SET repository = 'other/repo'"); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "other/repo") || !strings.Contains(err.Error(), path) {
		t.Fatalf("run with wrong repository = %v", err)
	}
}

// Rejects a format bump that strands older stores or rewrites their documents.
func TestStoreUpgradesOlderFormats(t *testing.T) {
	for old := 1; old < storeVersion; old++ {
		t.Run(fmt.Sprint(old), func(t *testing.T) {
			testStoreUpgrade(t, old)
		})
	}
}

func olderTestStore(t *testing.T, old int) (*issueStore, string) {
	t.Helper()
	s := newIssueStore(t.TempDir())
	t.Cleanup(func() { _ = s.close() })
	if _, _, err := s.create("o/r"); err != nil {
		t.Fatal(err)
	}
	const document = `{"ledger": {"attempts": [{"cost": 7}]}}`
	if _, err := s.db.Exec("INSERT INTO issues (number, document) VALUES (7, ?)", document); err != nil {
		t.Fatal(err)
	}
	if old < 6 {
		if _, err := s.db.Exec("DROP TABLE filings; DROP TABLE joined_epics"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(fmt.Sprintf("PRAGMA user_version = %d", old)); err != nil {
		t.Fatal(err)
	}
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
	return s, document
}

func testStoreUpgrade(t *testing.T, old int) {
	t.Helper()
	s, document := olderTestStore(t, old)
	if created, imported, err := s.create("o/r"); err != nil || created || imported != 0 {
		t.Fatalf("upgrade = %t, %d documents, %v", created, imported, err)
	}
	if _, err := s.open("o/r"); err != nil {
		t.Fatal(err)
	}
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != storeVersion {
		t.Fatalf("format after upgrade = %d, error = %v", version, err)
	}
	var got string
	if err := s.db.QueryRow("SELECT document FROM issues WHERE number = 7").Scan(&got); err != nil || got != document {
		t.Fatalf("document after upgrade = %s, error = %v", got, err)
	}
	d, err := s.load(7)
	if err != nil || len(d.Ledger.Attempts) != 1 || d.Ledger.Attempts[0].Cost != 7 {
		t.Fatalf("loaded document after upgrade = %+v, error = %v", d, err)
	}
}

// Checking ownership only after committing the upgrade strands the old store.
func TestStoreRefusesOlderFormatForOtherRepository(t *testing.T) {
	for old := 1; old < storeVersion; old++ {
		t.Run(fmt.Sprint(old), func(t *testing.T) {
			s, document := olderTestStore(t, old)
			want := fmt.Sprintf(`%s: repository "o/r" and format %d, expected "x/y" and %d`, s.path, old, old)
			if _, _, err := s.create("x/y"); err == nil || err.Error() != want {
				t.Errorf("create with wrong repository = %v, want %s", err, want)
			}
			var version int
			if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != old {
				t.Fatalf("format after refusal = %d, want %d, error = %v", version, old, err)
			}
			var got string
			if err := s.db.QueryRow("SELECT document FROM issues WHERE number = 7").Scan(&got); err != nil || got != document {
				t.Fatalf("document after refusal = %s, error = %v", got, err)
			}

			if err := s.close(); err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.create("o/r"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.open("o/r"); err != nil {
				t.Fatal(err)
			}
			if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != storeVersion {
				t.Fatalf("format after corrected upgrade = %d, error = %v", version, err)
			}
		})
	}
}

// A store left at version 1 lets a pre-suspension binary accept it and drop
// the suspended result and spend on its next write.
func TestStoreWithSuspendedRoundRequiresNewFormat(t *testing.T) {
	s := newIssueStore(t.TempDir())
	t.Cleanup(func() { _ = s.close() })
	if _, _, err := s.create("o/r"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.open("o/r"); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	if err := s.saveRunning(7, attemptRow(config.RoleImplementer, withStarted(start), withCost(3))); err != nil {
		t.Fatal(err)
	}
	runs := map[time.Time]*issue.StoredRun{start: {Result: json.RawMessage(replanDelivery)}}
	if err := s.suspend(7, []time.Time{start}, issue.SuspendedJob{Kind: "implement"}, runs); err != nil {
		t.Fatal(err)
	}
	d, err := s.load(7)
	if err != nil || d.Suspended == nil || len(d.Suspended.Attempts) != 1 || d.Suspended.Attempts[0].Attempt.Cost != 3 {
		t.Fatalf("suspended document = %+v, error = %v", d, err)
	}
	var version int
	// Pre-suspension binaries accept only version 1.
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != storeVersion {
		t.Fatalf("suspended store format = %d, want current (refused by version-1 binaries), error = %v", version, err)
	}
}

// Rejects upgrading a store whose format belongs to a newer binary.
func TestStoreRefusesNewerFormat(t *testing.T) {
	s := newIssueStore(t.TempDir())
	t.Cleanup(func() { _ = s.close() })
	if _, _, err := s.create("o/r"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(fmt.Sprintf("PRAGMA user_version = %d", storeVersion+1)); err != nil {
		t.Fatal(err)
	}
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
	if created, imported, err := s.create("o/r"); err != nil || created || imported != 0 {
		t.Fatalf("create newer store = %t, %d documents, %v", created, imported, err)
	}
	if _, err := s.open("o/r"); err == nil || !strings.Contains(err.Error(), s.path) || !strings.Contains(err.Error(), fmt.Sprintf("format %d", storeVersion+1)) {
		t.Fatalf("open newer store = %v, want error naming path and newer format", err)
	}
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != storeVersion+1 {
		t.Fatalf("format after refusal = %d, error = %v", version, err)
	}
}

// A per-issue commit would leave issue 7 settled when decoding issue 8 fails.
func TestStartupSettlementIsAllOrNothing(t *testing.T) {
	// The failed openStore releases the lock only by Close, so keep the reopen clear of forks that can hold the descriptor until exec.
	f := newSerialFixture(t)
	f.seed(func(d *issue.Document) {
		d.Running = []issue.Attempt{attemptRow(config.RoleImplementer, withStarted(planStarted))}
	})
	f.writeRawDocument(8, `{"running":[{}],"ledger":{"attempts":{}}}`)
	path := f.s.store.path
	if err := f.s.store.close(); err != nil {
		t.Fatal(err)
	}

	lock, _, err := f.s.openStore()
	if lock != nil {
		_ = lock.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "issue 8") {
		t.Fatalf("open = %v, want error for issue 8", err)
	}
	d := readDocumentAt(t, path, 7)
	if len(d.Running) != 1 || len(d.Ledger.Attempts) != 0 {
		t.Fatalf("issue 7 changed after issue 8 failed: %+v", d)
	}

	if _, _, err := f.s.store.create("o/r"); err != nil {
		t.Fatal(err)
	}
	f.writeRawDocument(8, `{"running":[{"role":"implementer","started":"2026-01-02T03:04:00Z"}]}`)
	f.reopenStore()
	for _, n := range []int{7, 8} {
		d := readDocumentAt(t, path, n)
		if len(d.Running) != 0 || len(d.Ledger.Attempts) != 1 || d.Ledger.Attempts[0].Outcome != issue.OutcomeAbandoned {
			t.Errorf("issue %d after settlement: %+v", n, d)
		}
	}
}

func writeLegacyStore(t *testing.T, dir string, documents map[int][]byte) {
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
	f := newSerialFixture(t)
	f.s.config().StateDir = t.TempDir()
	f.restart()
	s := f.s.store
	documents := map[int][]byte{
		7: []byte(`{"ledger":{"attempts":[{"cost":7}]}}`),
		8: []byte("{"),
	}
	writeLegacyStore(t, s.legacy, documents)

	invalid := filepath.Join(s.legacy, "issues", "8.json")
	if err := f.s.Run(context.Background()); err == nil || !strings.Contains(err.Error(), invalid) {
		t.Fatalf("run = %v, want error naming %s", err, invalid)
	}
	db := openTestDatabase(t, s.path)
	defer func() { _ = db.Close() }()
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
	f.runToRepositoryRequest()
	archive := s.legacy + ".imported"
	if _, err := os.Stat(s.legacy); !os.IsNotExist(err) {
		t.Fatalf("stat legacy store after import = %v", err)
	}
	for _, n := range []int{7, 8} {
		if d := readDocumentAt(t, s.path, n); len(d.Ledger.Attempts) != 1 || d.Ledger.Attempts[0].Cost != float64(n) {
			t.Fatalf("imported issue %d = %+v", n, d)
		}
		if _, err := os.Stat(filepath.Join(archive, "issues", fmt.Sprintf("%d.json", n))); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(archive, "issues", "7.json"), []byte(`{"ledger":{"attempts":[{"cost":99}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f.runToRepositoryRequest()
	if d := readDocumentAt(t, s.path, 7); len(d.Ledger.Attempts) != 1 || d.Ledger.Attempts[0].Cost != 7 {
		t.Fatalf("restart changed imported issue 7: %+v", d)
	}
}

func TestRunHoldsStateLock(t *testing.T) {
	f := newFixture(t)
	stateDir := f.s.config().StateDir
	lock, err := lockState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()

	want := "another kindling holds " + filepath.Join(stateDir, "kindling.lock")
	if err := f.s.Run(context.Background()); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("run with the lock held = %v, want lock refusal", err)
	}
}

func TestRunStateLockOpenFailure(t *testing.T) {
	// Reject reporting a failure to open the lock file as contention.
	f := newFixture(t)
	path := filepath.Join(f.s.config().StateDir, "kindling.lock")
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "lock kindling state") ||
		!strings.Contains(err.Error(), path) || strings.Contains(err.Error(), "another kindling") {
		t.Fatalf("run with a directory at the lock path = %v, want lock failure at %s", err, path)
	}
}

// A publisher that always creates when the address is absent duplicates the
// landed POST. A ledger that drops old records to fit the display loses spend.
func TestPendingDisplayRecoversLostPostAndKeepsFullLedger(t *testing.T) {
	f := newFixture(t)
	// The synthetic ledger exceeds the ordinary fixture's spend allowance.
	// Keep it below both lines so reconciliation only exercises display recovery.
	f.s.config().Limits.RescopeAt.Ordinary = 1500
	f.s.config().Limits.SpendCap.Ordinary = 2000
	f.initStore()
	f.edit(func(st *ghState) { st.FailAt, st.Lost = 1, true })
	attempts := make([]issue.Attempt, 1200)
	for i := range attempts {
		attempts[i] = doneRow(config.RoleImplementer, withCost(1))
	}
	attempts[0].Profile = "oldest"
	attempts[len(attempts)-1].Profile = "newest"
	err := f.s.editLedger(context.Background(), 7, func(l *issue.Ledger) { l.Attempts = attempts })
	if err == nil {
		t.Fatal("lost POST response was not reported")
	}
	st := f.state()
	if len(st.Comments[7]) != 1 {
		t.Fatalf("comments after lost response = %+v", st.Comments[7])
	}
	posted := st.Comments[7][0]
	// Recover an existing display written by the second trusted login.
	f.s.self, f.s.trusted = "kindling-bot", []string{"a", posted.User.Login}
	f.s.authors = admittedAuthors(f.s.self, f.s.trusted)
	f.reopenStore()
	f.must()
	f.reopenStore()
	d := f.document()
	if f.writes("POST issues/7/comments") != 1 || d.LedgerDisplay.ID != posted.ID ||
		d.LedgerDisplay.URL != posted.HTMLURL || !d.LedgerDisplay.CreatedAt.Equal(posted.CreatedAt) {
		t.Fatalf("ledger display = %+v, writes %q, original ID %d", d.LedgerDisplay, f.state().Writes, posted.ID)
	}
	if len(d.Ledger.Attempts) != len(attempts) || d.Ledger.Attempts[0].Profile != "oldest" {
		t.Fatalf("reopened ledger lost old rows, count = %d", len(d.Ledger.Attempts))
	}
	if len(posted.Body) > 65536 || !utf8.ValidString(posted.Body) || strings.Contains(posted.Body, "oldest") ||
		!strings.Contains(posted.Body, "newest") || !strings.Contains(posted.Body, "Older rows omitted.") ||
		!strings.Contains(posted.Body, "Total recorded spend: $1200.00") || !strings.Contains(posted.Body, "<!-- kindling:ledger key:ledger -->") {
		t.Errorf("ledger display of %d bytes did not preserve the latest rows, total and key", len(posted.Body))
	}
}

func TestStoredStatementCompletesHold(t *testing.T) {
	f := newFixture(t, labelActionNeeded)
	f.initStore()
	st := issue.Statement{Cause: issue.CauseStopped, Raised: planStarted, Summary: "An answer."}
	var posted github.Comment
	f.edit(func(state *ghState) {
		posted = state.comment(7, "me", legacyMarker("statement", `{"cause":"need","raised":"2026-12-03T20:00:00Z","summary":"An answer."}`))
	})
	d := issue.Display{Destination: 7, Marker: issue.KeyMarker(issue.KindStatement, issue.TimeKey(st.Raised)), Body: st.Summary}
	d.SetAddress(posted)
	f.seed(func(doc *issue.Document) {
		doc.Ledger.Attempts = []issue.Attempt{stoppedRow(config.RoleImplementer, issue.Need{Kind: issue.NeedPrerequisite, Summary: "An answer."}, withDetail(""), withStarted(st.Raised))}
		doc.Statements = []issue.DisplayRecord[issue.Statement]{{Value: st, Display: d}}
	})
	f.reopenStore()

	f.must()
	attempts := f.ledger()
	if len(attempts) != 2 || attempts[1].Outcome != issue.OutcomeEscalated ||
		attempts[1].Statement == nil || attempts[1].Statement.Summary != st.Summary ||
		attempts[1].Statement.URL != posted.HTMLURL || len(f.statements()) != 1 {
		t.Fatalf("stored statement did not complete hold: %+v, writes %q", attempts, f.state().Writes)
	}
}

// Rejects dropping fields or legacy usage, and rebuilding the cache without
// the addresses of displays on issues that have no startup work.
func TestImportPreservesEveryDocumentState(t *testing.T) {
	s := newIssueStore(t.TempDir())
	t.Cleanup(func() { _ = s.close() })
	start := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	pending := issue.Display{Destination: 7, Marker: "pending-key", Body: "Pending ledger", Pending: true}
	published := func(id int64) issue.Display {
		return issue.Display{
			ID: id, Destination: 7, Marker: fmt.Sprintf("key-%d", id), Body: "Published record",
			URL: fmt.Sprintf("https://example.invalid/comments/%d", id), CreatedAt: start,
		}
	}
	ledgerDisplay := published(101)
	statement := issue.Statement{
		Summary: "Need a decision", Blocks: "Delivery", Why: "Requirement changed", Do: "Confirm scope",
		Category: "requirement", Cause: issue.CauseNeed, Raised: start, URL: "https://example.invalid/statement",
	}
	followUp := issue.Draft{
		Key: "verify-restart", Title: "Verify restart", Body: "Restart after import.", Kind: "task",
		Areas: []string{"area/control-plane"}, Parent: 41, ParentDraft: 1,
		After: []int{1}, BlockedBy: []int{45}, Blocks: []int{46}, KindlingChange: true,
	}
	tokens := agent.Usage{Model: "model", Input: 20, Output: 8, CacheRead: 6, CacheWrite: 4}
	summary := "Implement the change"
	attempt := issue.Attempt{
		Role: config.RoleImplementer, Profile: "one/a/low", Session: "s1", Outcome: issue.OutcomePushing,
		Detail: "Checked", Rounds: 2, Plan: true, Nit: true, Head: "new", From: "old", EnvID: "flake", Cost: 3, Started: start,
		Usage: []issue.ModelUsage{{
			Tokens: tokens, Price: agent.Price{Input: 1, Output: 2, CacheRead: 3, CacheWrite: 4}, FallbackModel: "fallback",
		}},
		SessionUsage: []agent.Usage{tokens}, OtherModels: []string{"fallback"},
		Triage: &issue.Triage{
			Evidence: "Observed failure", Action: issue.TriageChange, Reason: "Scope changed", Issue: 41,
			Title: "Follow-up", Body: "Track the work.", Defect: defectMerged, Guidance: "Preserve the plan.",
			ReplacementBody: "Updated requirement", PRDisposition: "keep", KindlingChange: true,
		},
		Unchanged: true, KeptPRSummary: &summary, KeptPRTitle: "Extend the queue", PlanStarted: start,
		TriageTarget: &issue.TriageTarget{SourceScope: "scope", Stop: "hold", PlanStarted: start, PR: 70, Head: "old"},
		ClosureFor:   start, Replan: &issue.ReplanCompletion{TriageStarted: start, Blocker: 41},
		Final: true, Statement: &statement, PR: 70,
	}
	pointer := published(114)
	pointer.Destination = 70
	requirementLink := published(117)
	requirementLink.Destination = 70
	nitLine := issue.Location{Path: "kindling/main.go", Line: 6}
	reviewDraft := issue.Draft{Key: "review-finding-1", Title: "Verify restart", Body: "**Done when:** The runner resumes after import.", Kind: draftTask}
	reviewOrigin := issue.ReviewFollowUpOrigin{
		Head: "old", Round: 1, Finding: 1, At: issue.Location{Path: "kindling/main.go", Line: 4}, Exclusion: "capped-blocker",
	}
	filedRevision := reviewIssueRevision(reviewDraft.Title, reviewDraft.Body)
	quote := "\t// Check it."
	pr := issue.PullRequestRecords{
		Labels:                []string{"kind/task", "area/control-plane"},
		LegacyClosingRecorded: true,
		Scouts: []issue.DisplayRecord[issue.ScoutReport]{{
			Value: issue.ScoutReport{
				Started: start, Head: "new", Searched: []string{"lease parser"},
				Candidates: []issue.Candidate{{
					Added: issue.Range{Path: "kindling/new.go", Line: 12, Lines: 3}, Does: "Parse a lease",
					Sites: []issue.Site{{
						At: issue.Range{Path: "kindling/lease.go", Line: 4, Lines: 5}, Does: "Parse a lease",
						Used: "Read stored leases", Differs: "Reports malformed fields",
					}},
				}},
			},
			Display: published(112),
		}},
		Architectures: []issue.DisplayRecord[time.Time]{{Value: start.Add(time.Minute), Display: published(113)}},
		Reviews: []issue.DisplayRecord[issue.Review]{{
			Value: issue.Review{
				PlanStarted: start, Head: "old", Verdict: issue.OutcomeApprove, Summary: "Reviewed", Profile: "two/b/low",
				Nits: issue.ReviewNits{Status: issue.NitPending}, ReviewerRole: config.RoleReviewer,
				Findings: []issue.Finding{{
					Location: reviewOrigin.At, Severity: issue.SeverityFollowUp, Body: "Verify restart.",
					Ground: "Restart changed", Carries: 1, Capped: true, Draft: &reviewDraft,
					DraftEvidence: &issue.ReviewDraftEvidence{Members: 1},
				}, {
					Location: nitLine, Severity: issue.SeverityNit, Disposition: "nit", Body: "Name the check.",
					Edits: []issue.TemplateLineEdit{{At: nitLine, Text: &quote, Replace: []string{"\t// Check the lease."}}},
				}},
			},
			Display: published(102),
		}},
		MergeRequests:    []issue.DisplayRecord[issue.Ready]{{Value: issue.Ready{PlanStarted: start, Author: start}, Display: published(103)}},
		ReplanClosures:   []issue.DisplayRecord[time.Time]{{Value: start, Display: published(104)}},
		HoldPointers:     []issue.DisplayRecord[time.Time]{{Value: start, Display: pointer}},
		RequirementLinks: []issue.DisplayRecord[time.Time]{{Value: start, Display: requirementLink}},
		Interruptions:    []issue.MergeInterruption{{Head: "new", Added: start.Add(time.Minute), Group: "group", Cause: 42}},
	}
	carried := pr.Reviews[0].Value
	carried.Nits.Status = issue.NitMade
	push := donePush(2, 3, 2)
	push.Expected, push.Error = "old", "remote rejected"
	push.Carry = &issue.PushReview{PR: 70, Source: carried, Note: "The re-checker confirmed the listed edit."}
	push.Open = &issue.PullRequestText{Title: "Extend the queue", Summary: summary}
	epic := issues.IssueRef{Repository: "o/r", Number: 30}
	first := issues.IssueRef{Repository: "o/r", Number: 31}
	second := issues.IssueRef{Repository: "o/r", Number: 32}
	split := issue.EpicSplit{
		Source: 70, Batch: followUp.Key, Key: followUp.Key, Epic: epic.Number,
		Placements: []issue.EpicPlacement{{Key: followUp.Key, Child: 41, Parent: epic.Number}},
		Snapshot: issues.SplitSnapshot{
			EpicPath: []issues.IssueRef{epic}, Home: 7,
			PendingChild:    issues.IssueRef{Repository: "o/r", Number: 41},
			RequiredSection: doneWhenName, BatchCap: 20,
			Members: []issues.SplitMember{
				{Issue: first, Parent: epic, Closed: true, Movable: true},
				{Issue: second, Parent: epic, Movable: true},
			},
		},
		Brief: "Group related children to make room.",
		Groups: []issues.SplitGroup{{
			Key: "related", Title: "Related work", Body: "**Done when:** Both children are complete.",
			Members: []int{31, 32},
		}},
		Plan: issues.SplitPlan{
			Moves: []issues.SplitMove{
				{Child: first, OldParent: epic, GroupKey: "related"},
				{Child: second, OldParent: epic, GroupKey: "related"},
			},
			FreedPlaces: 1,
		},
		Applying: true, Numbers: map[string]int{"related": 43}, Moved: []int{31},
		Refused: true, Refusals: 1, LastRefusal: "The second move was refused.",
	}
	completedSplit := split
	completedSplit.Moved, completedSplit.Attached = []int{31, 32}, []int{43}
	completedSplit.Refused = false
	docs := []issue.Document{
		{
			EpicSplit:           &split,
			CompletedEpicSplits: []issue.EpicSplit{completedSplit},
			Ingest:              &issue.Ingestion{Asked: new(published(115)), Matched: 41, Done: true},
			Push:                push,
			Ledger: issue.Ledger{
				Attempts: []issue.Attempt{
					{Role: issue.RoleKindling, Outcome: issue.OutcomeCompleted, Completion: &issue.Completion{PR: 69}, Started: start.Add(-time.Minute)},
					doneRow("", withStarted(start)), attempt,
				},
				Writers: map[string]string{"old": "one/a/low"},
			},
			LedgerDisplay:     &ledgerDisplay,
			Plans:             []issue.DisplayRecord[issue.Plan]{{Value: issue.Plan{Started: start, Profile: "one/a/low", Text: "Keep the work."}, Display: published(105)}},
			Drafts:            []issue.DisplayRecord[issue.AttemptDrafts]{{Value: issue.AttemptDrafts{Started: start, Drafts: []issue.Draft{followUp}}, Display: published(106)}},
			Statements:        []issue.DisplayRecord[issue.Statement]{{Value: statement, Display: published(107)}},
			Requirements:      []issue.DisplayRecord[time.Time]{{Value: start, Display: published(116)}},
			PullRequests:      map[int]issue.PullRequestRecords{70: pr},
			Blocked:           new(published(108)),
			Closing:           new(published(109)),
			Completing:        &issue.PendingCompletion{Completion: issue.Completion{Decision: start}, Reopened: 1},
			MovedRequirements: &issue.Closing{Moved: []int{41}},
			ClosureAssessments: []issue.DisplayRecord[issue.ClosureResult]{{
				Value: issue.ClosureResult{
					Verdict: "close", Reason: "Moved", Drafts: []issue.Draft{followUp},
					Account: []issue.RequirementDisposition{{
						Quote: "Verify restart", Disposition: "moved", Evidence: "Tracked in 41", Issue: 41, Draft: followUp.Key,
					}},
					Replacements: []issue.ClosureReplacement{{Issue: 41, Revision: "rev", Body: "Move the requirement."}},
				},
				Display: published(110),
			}},
			Duplicates:  []issue.Display{published(111)},
			Filed:       map[int]map[string]int{70: {followUp.Key: 41, "spread-lease": 42, reviewDraft.Key: 8}},
			SpreadPaths: map[int]map[string][]string{70: {"spread-lease": {"kindling/lease.go", "kindling/new.go", "kindling/store.go", "kindling/main.go"}}},
			SpreadMerges: map[int]issue.SpreadMerge{70: {
				Revision: "squash",
				Decisions: []spread.CheckedDecision{
					{Decision: "Register the lease", Sites: []spread.CheckedSite{
						{DecisionSite: roles.DecisionSite{Path: "kindling/lease.go", Line: 5}, Digest: "digest"},
					}},
				},
				Cohorts: map[string][]spread.HeadIdentity{"spread-lease": {{ID: "lease", Kind: spread.RepeatedEdit}}},
			}},
			ReviewFilings: map[int]map[string]issue.ReviewFiling{70: {
				reviewDraft.Key: {Origin: reviewOrigin, Revision: filedRevision},
			}},
		},
		{
			Running:       []issue.Attempt{attemptRow(config.RoleDesigner, withProfile("one/a/low"), withStarted(start.Add(time.Minute)))},
			LedgerDisplay: &pending,
			FiledReviewFollowUps: []issue.FiledReviewFollowUp{{
				SourcePR: 70, Key: reviewDraft.Key, Origin: reviewOrigin, Revision: filedRevision, Exclusion: reviewOrigin.Exclusion,
			}},
		},
		{
			Suspended: &issue.SuspendedJob{
				State: map[string]json.RawMessage{"brief": json.RawMessage(`"Apply the plan."`)},
				Kind:  "implement", Work: "/state/work/issue-9/src", Head: "base", Expected: "old",
				Brief: "Apply the plan.",
				Attempts: []issue.SuspendedAttempt{{
					Attempt: issue.Attempt{
						Role: config.RoleImplementer, Profile: "one/a/low", Started: start.Add(2 * time.Minute),
						Session: "s2", Rounds: 1, Cost: 3, SessionUsage: []agent.Usage{tokens},
					},
					Run: &issue.StoredRun{
						Session: "s2", Result: json.RawMessage(replanDelivery), SessionUsage: []agent.Usage{tokens},
					},
				}},
			},
		},
	}
	requirePopulatedFields(t, docs...)
	requirePopulatedFields(t, *docs[0].Ingest)
	requirePopulatedFields(t, docs[0].PullRequests[70])
	requirePopulatedFields(t, *docs[0].LedgerDisplay, *docs[1].LedgerDisplay)
	requirePopulatedFields(t, *docs[0].Push)
	requirePopulatedFields(t, *docs[0].Push.Carry)

	files := map[int][]byte{10: []byte(legacyLedgerDocument)}
	for i, doc := range docs {
		data, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		files[7+i] = data
	}
	writeLegacyStore(t, s.legacy, files)

	if created, count, err := s.create("o/r"); err != nil || !created || count != len(files) {
		t.Fatalf("create = %t, %d documents, %v", created, count, err)
	}
	for n, original := range files {
		var source issue.Document
		if err := json.Unmarshal(original, &source); err != nil {
			t.Fatal(err)
		}
		want, err := json.Marshal(source)
		if err != nil {
			t.Fatal(err)
		}
		doc, err := s.load(n)
		if err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("issue %d imported as %s, want %s", n, got, want)
		}
	}
	if _, err := s.open("o/r"); err != nil {
		t.Fatal(err)
	}
	for id := int64(101); id <= 117; id++ {
		if _, found := s.published.Load(id); !found {
			t.Errorf("published index is missing comment %d", id)
		}
	}
	if _, found := s.published.Load(int64(0)); found {
		t.Error("published index includes a pending comment without an ID")
	}
}

func requirePopulatedFields[T any](t *testing.T, values ...T) {
	t.Helper()
	typ := reflect.TypeOf(values[0])
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if field.IsExported() && !slices.ContainsFunc(values, func(v T) bool {
			return !reflect.ValueOf(v).Field(i).IsZero()
		}) {
			t.Errorf("import fixture leaves %s.%s zero", typ.Name(), field.Name)
		}
	}
}

// Rejects replacing a corrupt database, opening without an integrity check,
// and losing the durability settings when the database reconnects.
func TestRunRefusesCorruptStore(t *testing.T) {
	t.Run("garbage", func(t *testing.T) {
		f := newFixture(t)
		if err := f.s.store.close(); err != nil {
			t.Fatal(err)
		}
		path := f.s.store.path
		garbage := bytes.Repeat([]byte{'x'}, 4096)
		if err := os.WriteFile(path, garbage, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := f.s.Run(context.Background()); err == nil || !strings.Contains(err.Error(), path) {
			t.Fatalf("run with garbage store = %v, want error naming %s", err, path)
		}
		if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, garbage) {
			t.Fatalf("run changed the garbage file, read error = %v", err)
		}
	})

	t.Run("truncated", func(t *testing.T) {
		f := newFixture(t)
		s := f.s.store
		s.db.SetMaxIdleConns(0)
		var mode string
		if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
			t.Fatalf("journal mode = %q, error = %v", mode, err)
		}
		var synchronous int
		if err := s.db.QueryRow("PRAGMA synchronous").Scan(&synchronous); err != nil || synchronous != 2 {
			t.Fatalf("synchronous = %d, error = %v", synchronous, err)
		}
		s.db.SetMaxIdleConns(1)

		body := strings.Repeat("x", 2000)
		for n := 1; n <= 300; n++ {
			if err := s.edit(n, func(d *issue.Document) { d.Blocked = &issue.Display{Body: body} }); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.close(); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(s.path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(s.path, info.Size()/2); err != nil {
			t.Fatal(err)
		}
		checkRefusal := func(message string) {
			t.Helper()
			before, err := os.ReadFile(s.path)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.s.Run(context.Background()); err == nil || !strings.Contains(err.Error(), s.path) || !strings.Contains(err.Error(), message) {
				t.Fatalf("run with damaged store = %v, want %q and %s", err, message, s.path)
			}
			if after, err := os.ReadFile(s.path); err != nil || !bytes.Equal(after, before) {
				t.Fatalf("run changed the damaged file, read error = %v", err)
			}
		}
		checkRefusal("integrity check")

		// A short file can be rejected by SQLite before quick_check runs.
		// Restore its length with zeroes so metadata opens but pages remain damaged.
		if err := os.Truncate(s.path, info.Size()); err != nil {
			t.Fatal(err)
		}
		checkRefusal("failed its integrity check")
	})
}

// A replay must preserve the first revision and exclusion for the same
// source and key. A different source can match the same issue and key.
func TestStoreKeepsOriginalFiledReviewFollowUp(t *testing.T) {
	f := newFixture(t)
	const number = 100
	first := issue.FiledReviewFollowUp{
		SourcePR: 70, Key: "review-finding-1",
		Origin:   issue.ReviewFollowUpOrigin{Head: "merged-head", Round: 1, Finding: 1, At: issue.Location{Path: "lease.go", Line: 7}},
		Revision: reviewIssueRevision("Refresh the lease", "The runner polls again."),
	}
	if err := f.s.store.recordReviewFollowUp(number, first); err != nil {
		t.Fatal(err)
	}
	f.reopenStore()
	replay := first
	replay.Exclusion, replay.Revision = "changed-revision", reviewIssueRevision("Edited", "Edited body.")
	if err := f.s.store.recordReviewFollowUp(number, replay); err != nil {
		t.Fatal(err)
	}
	match := replay
	match.SourcePR, match.Exclusion = 71, "matched-issue"
	if err := f.s.store.recordReviewFollowUp(number, match); err != nil {
		t.Fatal(err)
	}
	doc, err := f.s.store.load(number)
	if err != nil || !reflect.DeepEqual(doc.FiledReviewFollowUps, []issue.FiledReviewFollowUp{first, match}) {
		t.Fatalf("stored review follow-ups = %+v, %v", doc.FiledReviewFollowUps, err)
	}
}

// The exclusion is transactional and belongs to a batch, so one filing's
// completion never releases another's reservation of the same epic.
func TestStoreOrdersFilingAndEpicClaims(t *testing.T) {
	f := newFixture(t)
	s := f.s.store
	if err := s.registerFiling(filingBatch{source: 7, home: 7}, []filingEndpoint{{number: 20, epic: true}, {key: "new-epic", epic: true}}); err != nil {
		t.Fatal(err)
	}
	if err := s.registerFiling(filingBatch{source: 8, home: 8}, []filingEndpoint{{number: 20, epic: true}}); err != nil {
		t.Fatal(err)
	}
	f.reopenStore()
	s = f.s.store
	if claimed, err := s.claimEpic(100, &origin{For: 7, Key: "new-epic"}); err != nil || claimed {
		t.Fatalf("unbound epic claim = %t, %v", claimed, err)
	}
	if err := s.registerFiling(filingBatch{source: 7, home: 7}, []filingEndpoint{{key: "new-epic", number: 100, epic: true}}); err != nil {
		t.Fatal(err)
	}
	if claimed, err := s.claimEpic(100, nil); err != nil || claimed {
		t.Fatalf("bound epic claim = %t, %v", claimed, err)
	}
	if _, err := s.finishFiling(filingBatch{source: 7, home: 7}); err != nil {
		t.Fatal(err)
	}
	if claimed, err := s.claimEpic(20, nil); err != nil || claimed {
		t.Fatalf("claim during second filing = %t, %v", claimed, err)
	}
	if _, err := s.finishFiling(filingBatch{source: 8, home: 8}); err != nil {
		t.Fatal(err)
	}
	if claimed, err := s.claimEpic(20, nil); err != nil || !claimed {
		t.Fatalf("claim after both filings = %t, %v", claimed, err)
	}
	if err := s.registerFiling(filingBatch{source: 9, home: 9}, []filingEndpoint{{number: 30}, {number: 20}}); err == nil {
		t.Fatal("registered a claimed epic")
	}
	if claimed, err := s.claimEpic(30, nil); err != nil || !claimed {
		t.Fatalf("failed registration left a partial reservation: %t, %v", claimed, err)
	}
	m, err := s.membership()
	if _, joined := m.joined[100]; err != nil || !joined {
		t.Fatalf("verified created epic not joined: %v, %v", m.joined, err)
	}
}

// Reject leaving reservations for a wholly retired filing, or keeping a
// closure's parent reserved when its old account needs reassessment.
func TestStoreRetiresAcceptanceFilingReservations(t *testing.T) {
	s := newIssueStore(t.TempDir())
	t.Cleanup(func() { _ = s.close() })
	if _, _, err := s.create("o/r"); err != nil {
		t.Fatal(err)
	}
	started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	const retired = `{"key":"old-acceptance","kind":"task","parent":20,"accepts":true}`
	const survivor = `{"key":"other-work","kind":"task","body":"Work.\n\n**Done when:** Done."}`
	doc := map[string]any{
		"ledger": issue.Ledger{Attempts: []issue.Attempt{{Started: started}}},
		"drafts": []map[string]any{{"value": map[string]any{
			"started": started, "drafts": json.RawMessage("[" + retired + "]"),
		}}},
		"closure_assessments": []map[string]any{{
			"display": issue.Display{Marker: issue.KeyMarker(issue.KindClosure, issue.TimeKey(started))},
			"value": map[string]any{
				"verdict": closureClose, "reason": "Transfer work",
				"account": []issue.RequirementDisposition{
					{Quote: "First requirement", Disposition: "draft", Draft: "old-acceptance"},
					{Quote: "Second requirement", Disposition: "draft", Draft: "other-work"},
				},
				"drafts": json.RawMessage("[" + retired + "," + survivor + "]"),
			},
		}},
	}
	if _, err := s.db.Exec("INSERT INTO issues(number, document) VALUES(7, ?)", marshal(t, doc)); err != nil {
		t.Fatal(err)
	}
	oldAuthor := filingBatch{source: 70, home: 7, key: "old-acceptance"}
	oldKey, keptKey := closureDraftKey(started, "old-acceptance"), closureDraftKey(started, "other-work")
	oldClosure := filingBatch{source: 7, home: 7, key: oldKey + "," + keptKey}
	if err := s.registerFiling(oldAuthor, []filingEndpoint{{number: 20, epic: true}, {key: "old-acceptance"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.registerFiling(oldClosure, []filingEndpoint{{number: 21, epic: true}, {key: oldKey}, {key: keptKey, number: 100}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("PRAGMA user_version = 6"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.create("o/r"); err != nil {
		t.Fatal(err)
	}
	loaded, err := s.load(7)
	if err != nil {
		t.Fatal(err)
	}
	if d := loaded.DraftsFor(started); d == nil || len(d.Drafts) != 0 {
		t.Fatalf("retired-only draft set = %+v", d)
	}
	assessment := loaded.ClosureAssessments[0].Value
	if len(assessment.Drafts) != 1 || !isRefusal(validateClosure(assessment, github.Issue{Body: "First requirement. Second requirement."})) {
		t.Fatalf("obsolete closure account could still be applied: %+v", assessment)
	}
	for _, n := range []int{7, 20, 21} {
		if pending, err := s.pendingFiling(n); err != nil || pending {
			t.Errorf("#%d remains reserved: %t, %v", n, pending, err)
		}
	}
	current := filingBatch{source: 7, home: 7, key: keptKey}
	if bindings, err := s.filingBindings(current); err != nil || bindings[keptKey] != 100 {
		t.Errorf("surviving closure binding = %v, %v", bindings, err)
	}
}

// Adopting a refused draft releases only its old draft identity. Other
// refused drafts and another filing's active reservations remain pending.
func TestStoreAdoptsOnlyVerifiedRefusedDrafts(t *testing.T) {
	f := newFixture(t)
	s := f.s.store
	refused := filingBatch{source: 7, home: 7, key: "first"}
	active := filingBatch{source: 8, home: 8, key: "active"}
	adopting := filingBatch{source: 9, home: 9, key: "adopting"}
	if err := s.registerFiling(refused, []filingEndpoint{
		{key: "one"},
		{key: "one", number: 100},
		{key: "two"},
		{key: "two", number: 101},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.refuseFiling(refused); err != nil {
		t.Fatal(err)
	}
	if err := s.registerFiling(active, []filingEndpoint{{key: "other", number: 100}}); err != nil {
		t.Fatal(err)
	}
	if err := s.registerFiling(adopting, nil); err != nil {
		t.Fatal(err)
	}
	f.reopenStore()
	s = f.s.store
	if _, err := s.finishFiling(adopting, 100); err != nil {
		t.Fatal(err)
	}
	m, err := s.membership()
	if err != nil || m.origins[7]["one"] || !m.origins[7]["two"] || !m.pending[100] || !m.pending[101] || m.homes[7] || !m.homes[8] || m.homes[9] {
		t.Fatalf("adoption did not preserve unrelated reservations: %+v, %v", m, err)
	}
}

// Retirement must preserve active filings (even from the same home) and
// both identities of a held draft, including the lost-create-response key.
func TestStoreRetiresOnlyUnheldRefusedFilings(t *testing.T) {
	f := newFixture(t)
	s := f.s.store
	held := filingBatch{source: 70, home: 7, key: "held"}
	unheld := filingBatch{source: 80, home: 8, key: "unheld"}
	spread := filingBatch{key: "spread"}
	active := filingBatch{source: 80, home: 8, key: "active"}
	escalated := filingBatch{source: 90, home: 9, key: "escalated"}
	for k, batch := range []filingBatch{held, unheld, spread, active, escalated} {
		n := 100 + k
		if err := s.registerFiling(batch, []filingEndpoint{
			{key: batch.key, epic: true},
			{key: batch.key, number: n, epic: true},
			{number: 20, epic: true},
		}); err != nil {
			t.Fatal(err)
		}
		if batch != active {
			if err := s.refuseFiling(batch); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := s.edit(9, func(d *issue.Document) {
		d.Ledger.Attempts = append(d.Ledger.Attempts, issue.Attempt{Role: issue.RoleKindling, Outcome: issue.OutcomeEscalated})
	}); err != nil {
		t.Fatal(err)
	}
	f.reopenStore()
	s = f.s.store
	protected := map[int]bool{7: true, 8: true, 9: true}
	if err := s.retireRefusedFilings(map[int]bool{7: true}, protected); err != nil {
		t.Fatal(err)
	}
	m, err := s.membership()
	if err != nil || !m.pending[100] || m.pending[101] || m.pending[102] || !m.pending[103] ||
		!m.origins[70]["held"] || m.origins[80]["unheld"] || m.origins[0]["spread"] || !m.origins[80]["active"] ||
		!m.pending[104] || !m.origins[90]["escalated"] || m.homes[7] || !m.homes[8] || m.homes[9] {
		t.Fatalf("membership after retirement = %+v, %v", m, err)
	}
	if claimed, err := s.claimEpic(101, &origin{For: 80, Key: "unheld"}); err != nil || !claimed {
		t.Fatalf("claim after unheld refusal = %t, %v", claimed, err)
	}
	delete(protected, 9)
	if err := s.retireRefusedFilings(map[int]bool{7: true}, protected); err != nil {
		t.Fatal(err)
	}
	if claimed, err := s.claimEpic(104, &origin{For: 90, Key: "escalated"}); err != nil || !claimed {
		t.Fatalf("claim after escalated home closed = %t, %v", claimed, err)
	}
	// Retrying a refused batch reactivates its identities before it writes.
	if err := s.registerFiling(held, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.retireRefusedFilings(nil, protected); err != nil {
		t.Fatal(err)
	}
	if pending, err := s.pendingFiling(100); err != nil || !pending {
		t.Fatalf("retry reservation = %t, %v", pending, err)
	}
	if err := s.refuseFiling(held); err != nil {
		t.Fatal(err)
	}
	if err := s.retireRefusedFilings(nil, protected); err != nil {
		t.Fatal(err)
	}
	if claimed, err := s.claimEpic(100, &origin{For: 70, Key: "held"}); err != nil || !claimed {
		t.Fatalf("claim after final refusal = %t, %v", claimed, err)
	}
}

// Reject leaving superseded reservations active, superseding another source's
// batch, or retiring draft identities before the refusal retirement pass.
func TestStoreReleasesAbandonedFilings(t *testing.T) {
	s := newFixture(t).s.store
	a := filingBatch{source: 7, home: 7, key: "first"}
	b := filingBatch{source: 7, home: 7, key: "next"}
	other := filingBatch{source: 9, home: 7, key: "other"}
	spread := filingBatch{key: "spread"}
	endpoints := []filingEndpoint{{number: 100, epic: true}, {key: "first"}, {key: "first", number: 101}}
	register := func(batch filingBatch, endpoints ...filingEndpoint) {
		t.Helper()
		if err := s.registerFiling(batch, endpoints); err != nil {
			t.Fatal(err)
		}
	}
	pending := func(n int, want bool) {
		t.Helper()
		if got, err := s.pendingFiling(n); err != nil || got != want {
			t.Fatalf("pending #%d = %t, %v; want %t", n, got, err, want)
		}
	}
	register(a, endpoints...)
	register(other, filingEndpoint{number: 102, epic: true})
	register(spread, filingEndpoint{number: 103, epic: true})
	pending(100, true)
	register(b)
	if claimed, err := s.claimEpic(100, nil); err != nil || !claimed {
		t.Fatalf("claim after supersession = %t, %v", claimed, err)
	}
	if err := s.releaseEpic(100, false); err != nil {
		t.Fatal(err)
	}
	pending(101, true)
	pending(102, true)
	if err := s.retireRefusedFilings(nil, map[int]bool{7: true}); err != nil {
		t.Fatal(err)
	}
	pending(101, false)
	register(a, endpoints...)
	pending(100, true)
	if err := s.releaseFilings(map[int]bool{7: true}); err != nil {
		t.Fatal(err)
	}
	pending(100, true)
	for range 2 {
		if err := s.releaseFilings(nil); err != nil {
			t.Fatal(err)
		}
		pending(100, false)
		pending(101, true)
		pending(102, false)
		pending(103, true)
	}
	register(a, endpoints...)
	if err := s.retireRefusedFilings(nil, map[int]bool{7: true}); err != nil {
		t.Fatal(err)
	}
	pending(100, true)
	pending(101, true)
}

// A release interrupted after refusing the filing rows must still find the
// unrefused split, and repeated release must archive it only once.
func TestStoreReleasesAbandonedSplitAfterFilingRefusal(t *testing.T) {
	s := newFixture(t).s.store
	batch := filingBatch{source: 7, home: 7, key: "split"}
	if err := s.registerFiling(batch, []filingEndpoint{{number: 30, epic: true}}); err != nil {
		t.Fatal(err)
	}
	if err := s.edit(7, func(d *issue.Document) {
		d.EpicSplit = &issue.EpicSplit{Source: 7, Batch: batch.key, Epic: 30}
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.refuseFiling(batch); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.releaseFilings(nil); err != nil {
			t.Fatal(err)
		}
		doc, err := s.load(7)
		if err != nil {
			t.Fatal(err)
		}
		if doc.EpicSplit != nil || len(doc.CompletedEpicSplits) != 1 || !doc.CompletedEpicSplits[0].Refused {
			t.Fatalf("expected exactly one archived refusal: %+v, %+v", doc.EpicSplit, doc.CompletedEpicSplits)
		}
	}
}

// A stale label listing must preserve refused draft identities throughout
// a recorded hold, including before the label write, until ledger release.
func TestStoreRetainsRefusedFilingsDuringRecordedHold(t *testing.T) {
	f := newFixture(t)
	s := f.s.store
	batch := filingBatch{source: 70, home: 7, key: "held"}
	if err := s.registerFiling(batch, []filingEndpoint{
		{key: "held", epic: true},
		{key: "held", number: 100, epic: true},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.refuseFiling(batch); err != nil {
		t.Fatal(err)
	}
	for _, outcome := range []string{issue.OutcomeRaised, issue.OutcomeEscalated} {
		if err := s.edit(7, func(d *issue.Document) {
			if last := d.Ledger.Last(); last != nil {
				last.Outcome = outcome
			} else {
				d.Ledger.Attempts = append(d.Ledger.Attempts, issue.Attempt{Role: issue.RoleKindling, Outcome: outcome})
			}
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.retireRefusedFilings(nil, map[int]bool{7: true}); err != nil {
			t.Fatal(err)
		}
		m, err := s.membership()
		if err != nil || !m.pending[100] || !m.origins[70]["held"] || m.homes[7] {
			t.Fatalf("membership during %s hold = %+v, %v", outcome, m, err)
		}
	}
	if err := s.edit(7, func(d *issue.Document) {
		d.Ledger.Attempts = append(d.Ledger.Attempts, issue.Attempt{Role: issue.RoleKindling, Outcome: issue.OutcomeReleased})
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.retireRefusedFilings(nil, map[int]bool{7: true}); err != nil {
		t.Fatal(err)
	}
	m, err := s.membership()
	if err != nil || m.pending[100] || m.origins[70]["held"] || m.homes[7] {
		t.Fatalf("membership after release = %+v, %v", m, err)
	}
	if claimed, err := s.claimEpic(100, &origin{For: 70, Key: "held"}); err != nil || !claimed {
		t.Fatalf("claim after release = %t, %v", claimed, err)
	}
}
