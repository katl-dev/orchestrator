package store

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// testStore is an open store of repository o/r.
func testStore(t *testing.T) *Store {
	t.Helper()
	s := New(t.TempDir())
	t.Cleanup(func() { _ = s.Close() })
	reopen(t, s)
	return s
}

// reopen closes the store and opens it again, as a new process would.
func reopen(t *testing.T, s *Store) {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Create("o/r"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Open("o/r"); err != nil {
		t.Fatal(err)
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

func olderTestStore(t *testing.T, old int) (*Store, string) {
	t.Helper()
	s := New(t.TempDir())
	t.Cleanup(func() { _ = s.Close() })
	if _, _, err := s.Create("o/r"); err != nil {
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
	if old < 12 {
		if _, err := s.db.Exec("DROP TABLE planning_trial; DROP TABLE planning_trial_decisions"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(fmt.Sprintf("PRAGMA user_version = %d", old)); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return s, document
}

func testStoreUpgrade(t *testing.T, old int) {
	t.Helper()
	s, document := olderTestStore(t, old)
	if created, imported, err := s.Create("o/r"); err != nil || created || imported != 0 {
		t.Fatalf("upgrade = %t, %d documents, %v", created, imported, err)
	}
	if _, err := s.Open("o/r"); err != nil {
		t.Fatal(err)
	}
	if trial, err := s.ObservePlanningTrial(7, time.Now); err != nil || !trial.State.Activated.IsZero() || trial.Decision != nil {
		t.Fatalf("trial after upgrade = %+v, error = %v", trial, err)
	}
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != storeVersion {
		t.Fatalf("format after upgrade = %d, error = %v", version, err)
	}
	var got string
	if err := s.db.QueryRow("SELECT document FROM issues WHERE number = 7").Scan(&got); err != nil || got != document {
		t.Fatalf("document after upgrade = %s, error = %v", got, err)
	}
	d, err := s.Load(7)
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
			if _, _, err := s.Create("x/y"); err == nil || err.Error() != want {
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

			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.Create("o/r"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Open("o/r"); err != nil {
				t.Fatal(err)
			}
			if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != storeVersion {
				t.Fatalf("format after corrected upgrade = %d, error = %v", version, err)
			}
		})
	}
}

// Rejects upgrading a store whose format belongs to a newer binary.
func TestStoreRefusesNewerFormat(t *testing.T) {
	s := New(t.TempDir())
	t.Cleanup(func() { _ = s.Close() })
	if _, _, err := s.Create("o/r"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(fmt.Sprintf("PRAGMA user_version = %d", storeVersion+1)); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if created, imported, err := s.Create("o/r"); err != nil || created || imported != 0 {
		t.Fatalf("create newer store = %t, %d documents, %v", created, imported, err)
	}
	if _, err := s.Open("o/r"); err == nil || !strings.Contains(err.Error(), s.path) || !strings.Contains(err.Error(), fmt.Sprintf("format %d", storeVersion+1)) {
		t.Fatalf("open newer store = %v, want error naming path and newer format", err)
	}
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != storeVersion+1 {
		t.Fatalf("format after refusal = %d, error = %v", version, err)
	}
}

// The exclusion is transactional and belongs to a batch, so one filing's
// completion never releases another's reservation of the same epic.
func TestStoreOrdersFilingAndEpicClaims(t *testing.T) {
	s := testStore(t)
	if err := s.RegisterFiling(Batch{Source: 7, Home: 7}, []Endpoint{{Number: 20, Epic: true}, {Key: "new-epic", Epic: true}}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterFiling(Batch{Source: 8, Home: 8}, []Endpoint{{Number: 20, Epic: true}}); err != nil {
		t.Fatal(err)
	}
	reopen(t, s)
	if claimed, err := s.ClaimEpic(100, 7, "new-epic"); err != nil || claimed {
		t.Fatalf("unbound epic claim = %t, %v", claimed, err)
	}
	if err := s.RegisterFiling(Batch{Source: 7, Home: 7}, []Endpoint{{Key: "new-epic", Number: 100, Epic: true}}); err != nil {
		t.Fatal(err)
	}
	if claimed, err := s.ClaimEpic(100, 0, ""); err != nil || claimed {
		t.Fatalf("bound epic claim = %t, %v", claimed, err)
	}
	if _, err := s.FinishFiling(Batch{Source: 7, Home: 7}); err != nil {
		t.Fatal(err)
	}
	if claimed, err := s.ClaimEpic(20, 0, ""); err != nil || claimed {
		t.Fatalf("claim during second filing = %t, %v", claimed, err)
	}
	if _, err := s.FinishFiling(Batch{Source: 8, Home: 8}); err != nil {
		t.Fatal(err)
	}
	if claimed, err := s.ClaimEpic(20, 0, ""); err != nil || !claimed {
		t.Fatalf("claim after both filings = %t, %v", claimed, err)
	}
	if err := s.RegisterFiling(Batch{Source: 9, Home: 9}, []Endpoint{{Number: 30}, {Number: 20}}); err == nil {
		t.Fatal("registered a claimed epic")
	}
	if claimed, err := s.ClaimEpic(30, 0, ""); err != nil || !claimed {
		t.Fatalf("failed registration left a partial reservation: %t, %v", claimed, err)
	}
	m, err := s.Membership()
	if _, joined := m.Joined[100]; err != nil || !joined {
		t.Fatalf("verified created epic not joined: %v, %v", m.Joined, err)
	}
}

// Adopting a refused draft releases only its old draft identity. Other
// refused drafts and another filing's active reservations remain pending.
func TestStoreAdoptsOnlyVerifiedRefusedDrafts(t *testing.T) {
	s := testStore(t)
	refused := Batch{Source: 7, Home: 7, Key: "first"}
	active := Batch{Source: 8, Home: 8, Key: "active"}
	adopting := Batch{Source: 9, Home: 9, Key: "adopting"}
	if err := s.RegisterFiling(refused, []Endpoint{
		{Key: "one"},
		{Key: "one", Number: 100},
		{Key: "two"},
		{Key: "two", Number: 101},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RefuseFiling(refused); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterFiling(active, []Endpoint{{Key: "other", Number: 100}}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterFiling(adopting, nil); err != nil {
		t.Fatal(err)
	}
	reopen(t, s)
	if _, err := s.FinishFiling(adopting, 100); err != nil {
		t.Fatal(err)
	}
	m, err := s.Membership()
	if err != nil || m.Origins[7]["one"] || !m.Origins[7]["two"] || !m.Pending[100] || !m.Pending[101] || m.Homes[7] || !m.Homes[8] || m.Homes[9] {
		t.Fatalf("adoption did not preserve unrelated reservations: %+v, %v", m, err)
	}
}

// Retirement must preserve active filings (even from the same home) and
// both identities of a held draft, including the lost-create-response key.
func TestStoreRetiresOnlyUnheldRefusedFilings(t *testing.T) {
	s := testStore(t)
	held := Batch{Source: 70, Home: 7, Key: "held"}
	unheld := Batch{Source: 80, Home: 8, Key: "unheld"}
	spread := Batch{Key: "spread"}
	active := Batch{Source: 80, Home: 8, Key: "active"}
	escalated := Batch{Source: 90, Home: 9, Key: "escalated"}
	for k, batch := range []Batch{held, unheld, spread, active, escalated} {
		n := 100 + k
		if err := s.RegisterFiling(batch, []Endpoint{
			{Key: batch.Key, Epic: true},
			{Key: batch.Key, Number: n, Epic: true},
			{Number: 20, Epic: true},
		}); err != nil {
			t.Fatal(err)
		}
		if batch != active {
			if err := s.RefuseFiling(batch); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := s.Edit(9, func(d *issue.Document) {
		d.Ledger.Attempts = append(d.Ledger.Attempts, ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeEscalated})
	}); err != nil {
		t.Fatal(err)
	}
	reopen(t, s)
	protected := map[int]bool{7: true, 8: true, 9: true}
	if err := s.RetireRefusedFilings(map[int]bool{7: true}, protected); err != nil {
		t.Fatal(err)
	}
	m, err := s.Membership()
	if err != nil || !m.Pending[100] || m.Pending[101] || m.Pending[102] || !m.Pending[103] ||
		!m.Origins[70]["held"] || m.Origins[80]["unheld"] || m.Origins[0]["spread"] || !m.Origins[80]["active"] ||
		!m.Pending[104] || !m.Origins[90]["escalated"] || m.Homes[7] || !m.Homes[8] || m.Homes[9] {
		t.Fatalf("membership after retirement = %+v, %v", m, err)
	}
	if claimed, err := s.ClaimEpic(101, 80, "unheld"); err != nil || !claimed {
		t.Fatalf("claim after unheld refusal = %t, %v", claimed, err)
	}
	delete(protected, 9)
	if err := s.RetireRefusedFilings(map[int]bool{7: true}, protected); err != nil {
		t.Fatal(err)
	}
	if claimed, err := s.ClaimEpic(104, 90, "escalated"); err != nil || !claimed {
		t.Fatalf("claim after escalated home closed = %t, %v", claimed, err)
	}
	// Retrying a refused batch reactivates its identities before it writes.
	if err := s.RegisterFiling(held, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.RetireRefusedFilings(nil, protected); err != nil {
		t.Fatal(err)
	}
	if pending, err := s.PendingFiling(100); err != nil || !pending {
		t.Fatalf("retry reservation = %t, %v", pending, err)
	}
	if err := s.RefuseFiling(held); err != nil {
		t.Fatal(err)
	}
	if err := s.RetireRefusedFilings(nil, protected); err != nil {
		t.Fatal(err)
	}
	if claimed, err := s.ClaimEpic(100, 70, "held"); err != nil || !claimed {
		t.Fatalf("claim after final refusal = %t, %v", claimed, err)
	}
}

// Reject leaving superseded reservations active, superseding another source's
// batch, or retiring draft identities before the refusal retirement pass.
func TestStoreReleasesAbandonedFilings(t *testing.T) {
	s := testStore(t)
	a := Batch{Source: 7, Home: 7, Key: "first"}
	b := Batch{Source: 7, Home: 7, Key: "next"}
	other := Batch{Source: 9, Home: 7, Key: "other"}
	spread := Batch{Key: "spread"}
	endpoints := []Endpoint{{Number: 100, Epic: true}, {Key: "first"}, {Key: "first", Number: 101}}
	register := func(batch Batch, endpoints ...Endpoint) {
		t.Helper()
		if err := s.RegisterFiling(batch, endpoints); err != nil {
			t.Fatal(err)
		}
	}
	pending := func(n int, want bool) {
		t.Helper()
		if got, err := s.PendingFiling(n); err != nil || got != want {
			t.Fatalf("pending #%d = %t, %v; want %t", n, got, err, want)
		}
	}
	register(a, endpoints...)
	register(other, Endpoint{Number: 102, Epic: true})
	register(spread, Endpoint{Number: 103, Epic: true})
	pending(100, true)
	register(b)
	if claimed, err := s.ClaimEpic(100, 0, ""); err != nil || !claimed {
		t.Fatalf("claim after supersession = %t, %v", claimed, err)
	}
	if err := s.ReleaseEpic(100, false); err != nil {
		t.Fatal(err)
	}
	pending(101, true)
	pending(102, true)
	if err := s.RetireRefusedFilings(nil, map[int]bool{7: true}); err != nil {
		t.Fatal(err)
	}
	pending(101, false)
	register(a, endpoints...)
	pending(100, true)
	if err := s.ReleaseFilings(map[int]bool{7: true}); err != nil {
		t.Fatal(err)
	}
	pending(100, true)
	for range 2 {
		if err := s.ReleaseFilings(nil); err != nil {
			t.Fatal(err)
		}
		pending(100, false)
		pending(101, true)
		pending(102, false)
		pending(103, true)
	}
	register(a, endpoints...)
	if err := s.RetireRefusedFilings(nil, map[int]bool{7: true}); err != nil {
		t.Fatal(err)
	}
	pending(100, true)
	pending(101, true)
}

// A release interrupted after refusing the filing rows must still find the
// unrefused split, and repeated release must archive it only once.
func TestStoreReleasesAbandonedSplitAfterFilingRefusal(t *testing.T) {
	s := testStore(t)
	batch := Batch{Source: 7, Home: 7, Key: "split"}
	if err := s.RegisterFiling(batch, []Endpoint{{Number: 30, Epic: true}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Edit(7, func(d *issue.Document) {
		d.EpicSplit = &issue.EpicSplit{Source: 7, Batch: batch.Key, Epic: 30}
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RefuseFiling(batch); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.ReleaseFilings(nil); err != nil {
			t.Fatal(err)
		}
		doc, err := s.Load(7)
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
	s := testStore(t)
	batch := Batch{Source: 70, Home: 7, Key: "held"}
	if err := s.RegisterFiling(batch, []Endpoint{
		{Key: "held", Epic: true},
		{Key: "held", Number: 100, Epic: true},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RefuseFiling(batch); err != nil {
		t.Fatal(err)
	}
	for _, outcome := range []string{ledger.OutcomeRaised, ledger.OutcomeEscalated} {
		if err := s.Edit(7, func(d *issue.Document) {
			if last := d.Ledger.Last(); last != nil {
				last.Outcome = outcome
			} else {
				d.Ledger.Attempts = append(d.Ledger.Attempts, ledger.Attempt{Role: ledger.RoleKindling, Outcome: outcome})
			}
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.RetireRefusedFilings(nil, map[int]bool{7: true}); err != nil {
			t.Fatal(err)
		}
		m, err := s.Membership()
		if err != nil || !m.Pending[100] || !m.Origins[70]["held"] || m.Homes[7] {
			t.Fatalf("membership during %s hold = %+v, %v", outcome, m, err)
		}
	}
	if err := s.Edit(7, func(d *issue.Document) {
		d.Ledger.Attempts = append(d.Ledger.Attempts, ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeReleased})
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RetireRefusedFilings(nil, map[int]bool{7: true}); err != nil {
		t.Fatal(err)
	}
	m, err := s.Membership()
	if err != nil || m.Pending[100] || m.Origins[70]["held"] || m.Homes[7] {
		t.Fatalf("membership after release = %+v, %v", m, err)
	}
	if claimed, err := s.ClaimEpic(100, 70, "held"); err != nil || !claimed {
		t.Fatalf("claim after release = %t, %v", claimed, err)
	}
}

// A reconnect that drops the DSN's pragmas would write without the log or
// without syncing it.
func TestStoreKeepsDurabilityOnReconnect(t *testing.T) {
	s := testStore(t)
	s.db.SetMaxIdleConns(0)

	var mode string
	if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal mode = %q, error = %v", mode, err)
	}
	var synchronous int
	if err := s.db.QueryRow("PRAGMA synchronous").Scan(&synchronous); err != nil || synchronous != 2 {
		t.Fatalf("synchronous = %d, error = %v", synchronous, err)
	}
}

// A competing batch or a closed home cannot retire a replacement's binding
// and make its part schedulable before the decision records completion.
func TestStoreReplacementRegistrationSurvivesCleanup(t *testing.T) {
	s := testStore(t)
	batch := Batch{Source: 7, Home: 7, Key: "replacement"}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.RegisterReplacement(7, &issue.ReplacementBatch{Key: batch.Key}, []Endpoint{
		{Number: 30, Epic: true},
		{Key: "part", Number: 100},
	}))
	must(s.RefuseFiling(batch))
	must(s.RegisterFiling(Batch{Source: 7, Home: 7, Key: "other"}, nil))
	must(s.ReleaseFilings(nil))
	must(s.RetireRefusedFilings(nil, nil))
	reopen(t, s)
	m, err := s.Membership()
	must(err)
	if !m.Homes[7] || !m.Pending[100] || !m.Origins[7]["part"] {
		t.Fatalf("lost replacement fence: %+v", m)
	}
	if claimed, err := s.ClaimEpic(30, 0, ""); err != nil || claimed {
		t.Fatalf("reserved epic was claimed: %t, %v", claimed, err)
	}
	if _, err := s.FinishFiling(batch, 100); err == nil {
		t.Fatal("finished a replacement with no verification checkpoint")
	}
	must(s.Edit(7, func(d *issue.Document) { d.ReplacementBatch.Verified = []int{100} }))
	_, err = s.FinishFiling(batch, 100)
	must(err)
	reopen(t, s)
	m, err = s.Membership()
	must(err)
	d, err := s.Load(7)
	must(err)
	if m.Homes[7] || m.Pending[100] || m.Origins[7]["part"] || !d.ReplacementBatch.Done {
		t.Fatalf("completion and fence did not settle together: membership %+v, batch %+v", m, d.ReplacementBatch)
	}
}
