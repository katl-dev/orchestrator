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
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/spend"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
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
	if err := f.s.store.Close(); err != nil {
		f.t.Fatal(err)
	}
	lock, _, err := f.s.openStore()
	if err != nil {
		f.t.Fatal(err)
	}
	releaseFixtureStoreLock(f.t, lock)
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

func requireNext(t *testing.T, f *fixture, want decide.ActionKind) {
	t.Helper()
	if got := f.next(); got.Kind != want {
		t.Fatalf("next = %v (%s), want %v", got.Kind, got.Reason, want)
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
		o, err := f.s.reader.Read(ctx, 7)
		if err != nil {
			t.Fatal(err)
		}
		if err := runPlan(f.s, ctx, jobOf(o), o); err != nil {
			t.Fatal(err)
		}
		requireNext(t, f, decide.ActImplement)
		f.edit(func(st *githubtest.State) {
			st.Comments[7] = nil
			st.AddComment(7, "me", legacyMarker("plan", `{"text":"Replacement."}`))
		})
		f.reopenStore()

		requireNext(t, f, decide.ActImplement)
		o, err = f.s.reader.Read(ctx, 7)
		if err != nil || o.Plan == nil || o.Plan.Text != "Keep the saved plan." || h.calls != 1 {
			t.Fatalf("plan after reopening = %+v, harness calls = %d, error = %v", o.Plan, h.calls, err)
		}
		if err := f.s.appendAttempt(ctx, nil, 7, decidetest.FailedImpl("", 1)); err != nil {
			t.Fatal(err)
		}
		if got := f.commentsOn(7, "<!-- kindling:ledger "); len(got) != 0 {
			t.Fatalf("deleted ledger display was recreated: %q", got)
		}
	})

	t.Run("drafts on a merged design", func(t *testing.T) {
		f := newFiling(t, "kind/design")
		f.initStore()
		a := decidetest.DesignDone("h1")
		a.Started = decidetest.PlanStarted
		mergedDesign(f, a)
		d := filingtest.LeaseDraft()
		if err := f.s.publisher.Record(ctx, 7, func(doc *issue.Document) { doc.AddAttemptDrafts(7, a, []issue.Draft{d}) }); err != nil {
			t.Fatal(err)
		}
		if got := f.commentsOn(7, "<!-- kindling:drafts key:"); len(got) != 1 || !strings.Contains(got[0], d.Body) {
			t.Fatalf("draft display does not contain the filing text: %q", got)
		}
		requireNext(t, f, decide.ActFileDrafts)
		f.edit(func(st *githubtest.State) { st.Comments[7] = nil })
		f.reopenStore()
		requireNext(t, f, decide.ActFileDrafts)
		f.must()
		if created := f.created(); len(created) != 1 || created[0].Title != d.Title {
			t.Fatalf("created issues = %+v, want %q", created, d.Title)
		}
	})

	t.Run("review and merge request", func(t *testing.T) {
		f := newFixture(t)
		f.initStore()
		head := f.approvedPR(write(t, "kindling/main.go"))
		requireNext(t, f, decide.ActAskMerge)
		f.must()
		rec := decidetest.ReviewRow(config.RoleReviewer, ledger.OutcomeApprove, head, decidetest.WithStarted(time.Now()))
		if err := f.s.storeUpdate(ctx, &attempt.Job{Issue: 7}, publishedReview{pr: 70, review: issue.Review{Head: head, Verdict: ledger.OutcomeApprove}, rec: rec}); err != nil {
			t.Fatal(err)
		}
		requireNext(t, f, decide.ActWait)
		f.edit(func(st *githubtest.State) {
			st.Comments[70] = slices.DeleteFunc(st.Comments[70], func(c github.Comment) bool {
				return strings.Contains(c.Body, "<!-- kindling:ready ")
			})
			st.Comments[70][len(st.Comments[70])-1].Body = "Please change this edited display."
		})
		f.reopenStore()
		requireNext(t, f, decide.ActWait)
		f.edit(func(st *githubtest.State) { st.AddComment(70, "me", "Please rename it.") })
		requireNext(t, f, decide.ActImplement)
		o, err := f.s.reader.Read(ctx, 7)
		if err != nil {
			t.Fatal(err)
		}
		brief, err := f.s.briefs.ImplementBrief(ctx, o.Snapshot, decidetest.FixOf(f.next().Job))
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
		f.edit(func(st *githubtest.State) {
			st.AddComment(7, "me", legacyMarker("ledger", `{"attempts":[{"role":"architect","outcome":"planned"}]}`))
			st.AddComment(7, "me", legacyMarker("plan", `{"text":"Do not import this."}`))
			st.AddComment(7, "me", "<!-- kindling:ledger key:ledger -->")
		})
		f.initStore()
		requireNext(t, f, decide.ActPlan)
		if data, found := f.rawDocument(7); found {
			t.Fatalf("key-only ledger has a stored document: %s", data)
		}
	})
}

// database opens the store's file beside the store, as another process would.
func (f *fixture) database() *sql.DB {
	f.t.Helper()
	db := openTestDatabase(f.t, f.s.store.Path())
	f.t.Cleanup(func() { _ = db.Close() })
	return db
}

func (f *fixture) rawDocument(n int) ([]byte, bool) {
	f.t.Helper()
	var data []byte
	switch err := f.database().QueryRow("SELECT document FROM issues WHERE number = ?", n).Scan(&data); err {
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
	if _, err := f.database().Exec(`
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
	path := f.s.store.Path()
	if err := f.s.store.Close(); err != nil {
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

	if _, err := f.database().Exec("UPDATE store SET repository = 'other/repo'"); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "other/repo") || !strings.Contains(err.Error(), path) {
		t.Fatalf("run with wrong repository = %v", err)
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
	runs := map[time.Time]*issue.StoredRun{start: {Result: json.RawMessage(replanDelivery)}}
	if err := suspendAttempts(s, 7, []time.Time{start}, issue.SuspendedJob{Kind: "implement"}, runs); err != nil {
		t.Fatal(err)
	}
	d, err := s.Load(7)
	if err != nil || d.Suspended == nil || len(d.Suspended.Attempts) != 1 || d.Suspended.Attempts[0].Attempt.Cost != 3 {
		t.Fatalf("suspended document = %+v, error = %v", d, err)
	}
	var version int
	// Pre-suspension binaries accept only version 1.
	if err := openTestDatabase(t, s.Path()).QueryRow("PRAGMA user_version").Scan(&version); err != nil || version <= 1 {
		t.Fatalf("suspended store format = %d, want one that version-1 binaries refuse, error = %v", version, err)
	}
}

// A per-issue commit would leave issue 7 settled when decoding issue 8 fails.
func TestStartupSettlementIsAllOrNothing(t *testing.T) {
	// The failed openStore releases the lock only by Close, so keep the reopen clear of forks that can hold the descriptor until exec.
	f := newSerialFixture(t)
	f.seed(func(d *issue.Document) {
		d.Running = []ledger.Attempt{decidetest.AttemptRow(config.RoleImplementer, decidetest.WithStarted(decidetest.PlanStarted))}
	})
	f.writeRawDocument(8, `{"running":[{}],"ledger":{"attempts":{}}}`)
	path := f.s.store.Path()
	if err := f.s.store.Close(); err != nil {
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

	if _, _, err := f.s.store.Create("o/r"); err != nil {
		t.Fatal(err)
	}
	f.writeRawDocument(8, `{"running":[{"role":"implementer","started":"2026-01-02T03:04:00Z"}]}`)
	f.reopenStore()
	for _, n := range []int{7, 8} {
		d := readDocumentAt(t, path, n)
		if len(d.Running) != 0 || len(d.Ledger.Attempts) != 1 || d.Ledger.Attempts[0].Outcome != ledger.OutcomeAbandoned {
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
	legacy := filepath.Join(f.s.config().StateDir, "store")
	documents := map[int][]byte{
		7: []byte(`{"ledger":{"attempts":[{"cost":7}]}}`),
		8: []byte("{"),
	}
	writeLegacyStore(t, legacy, documents)

	invalid := filepath.Join(legacy, "issues", "8.json")
	if err := f.s.Run(context.Background()); err == nil || !strings.Contains(err.Error(), invalid) {
		t.Fatalf("run = %v, want error naming %s", err, invalid)
	}
	db := openTestDatabase(t, s.Path())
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
	archive := legacy + ".imported"
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("stat legacy store after import = %v", err)
	}
	for _, n := range []int{7, 8} {
		if d := readDocumentAt(t, s.Path(), n); len(d.Ledger.Attempts) != 1 || d.Ledger.Attempts[0].Cost != float64(n) {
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
	if d := readDocumentAt(t, s.Path(), 7); len(d.Ledger.Attempts) != 1 || d.Ledger.Attempts[0].Cost != 7 {
		t.Fatalf("restart changed imported issue 7: %+v", d)
	}
}

func TestRunHoldsStateLock(t *testing.T) {
	f := newFixture(t)
	stateDir := f.s.config().StateDir
	lock, err := store.LockState(stateDir)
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
	f.edit(func(st *githubtest.State) { st.FailAt, st.Lost = 1, true })
	attempts := make([]ledger.Attempt, 1200)
	for i := range attempts {
		attempts[i] = decidetest.DoneRow(config.RoleImplementer, decidetest.WithCost(1))
	}
	attempts[0].Profile = "oldest"
	attempts[len(attempts)-1].Profile = "newest"
	err := f.s.editLedger(context.Background(), 7, func(l *ledger.Ledger) { l.Attempts = attempts })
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
	f := newFixture(t, issue.LabelActionNeeded)
	f.initStore()
	st := ledger.Statement{Cause: ledger.CauseStopped, Raised: decidetest.PlanStarted, Summary: "An answer."}
	var posted github.Comment
	f.edit(func(state *githubtest.State) {
		posted = state.AddComment(7, "me", legacyMarker("statement", `{"cause":"need","raised":"2026-12-03T20:00:00Z","summary":"An answer."}`))
	})
	d := issue.Display{Destination: 7, Marker: issue.KeyMarker(issue.KindStatement, ledger.TimeKey(st.Raised)), Body: st.Summary}
	d.SetAddress(posted)
	f.seed(func(doc *issue.Document) {
		doc.Ledger.Attempts = []ledger.Attempt{decidetest.StoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "An answer."}, decidetest.WithDetail(""), decidetest.WithStarted(st.Raised))}
		doc.Statements = []issue.DisplayRecord[ledger.Statement]{{Value: st, Display: d}}
	})
	f.reopenStore()

	f.must()
	attempts := f.ledger()
	if len(attempts) != 2 || attempts[1].Outcome != ledger.OutcomeEscalated ||
		attempts[1].Statement == nil || attempts[1].Statement.Summary != st.Summary ||
		attempts[1].Statement.URL != posted.HTMLURL || len(f.statements()) != 1 {
		t.Fatalf("stored statement did not complete hold: %+v, writes %q", attempts, f.state().Writes)
	}
}

// Rejects replacing a corrupt database, opening without an integrity check,
// and losing the durability settings when the database reconnects.
func TestRunRefusesCorruptStore(t *testing.T) {
	t.Run("garbage", func(t *testing.T) {
		f := newFixture(t)
		if err := f.s.store.Close(); err != nil {
			t.Fatal(err)
		}
		path := f.s.store.Path()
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
			if err := f.s.Run(context.Background()); err == nil || !strings.Contains(err.Error(), s.Path()) || !strings.Contains(err.Error(), message) {
				t.Fatalf("run with damaged store = %v, want %q and %s", err, message, s.Path())
			}
			if after, err := os.ReadFile(s.Path()); err != nil || !bytes.Equal(after, before) {
				t.Fatalf("run changed the damaged file, read error = %v", err)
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
