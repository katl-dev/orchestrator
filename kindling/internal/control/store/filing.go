package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// A filing reserves known endpoints (empty key) and draft identities before
// issuing writes. A draft's number is bound as soon as the create is observed.
// The origin key also covers a create whose response was lost.
const membershipSchema = `
	CREATE TABLE IF NOT EXISTS filings (
		source INTEGER NOT NULL, home INTEGER NOT NULL, batch TEXT NOT NULL, key TEXT NOT NULL,
		number INTEGER NOT NULL, epic INTEGER NOT NULL, refused INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY(source, home, batch, key, number)
	);
	CREATE TABLE IF NOT EXISTS joined_epics (
		number INTEGER PRIMARY KEY, claimed INTEGER NOT NULL DEFAULT 0
	);
`

// A source can file more than one batch, notably across triage decisions.
// Its draft identities distinguish the reservations of these batches.
type Batch struct {
	Source, Home int
	Key          string
}

// An Endpoint is an issue or a draft that a batch reserves.
type Endpoint struct {
	Key    string
	Number int
	Epic   bool
}

// retireAcceptanceFilings moves interrupted author registrations to the
// surviving batch identity. The origin keys and recorded issue numbers of
// surviving drafts stay intact, even if GitHub's listing lags their creation.
// The format upgrade commits this together with the version change.
func retireAcceptanceFilings(tx *sql.Tx) error {
	rows, err := tx.Query(`
		SELECT DISTINCT f.source, f.home, f.batch, i.document
		FROM filings f JOIN issues i ON i.number = f.home
	`)
	if err != nil {
		return err
	}
	type migration struct {
		batch   Batch
		retired []string
		next    string
		closure bool
	}
	var changes []migration
	for rows.Next() {
		var b Batch
		var document []byte
		if err := rows.Scan(&b.Source, &b.Home, &b.Key, &document); err != nil {
			_ = rows.Close()
			return err
		}
		keys, closureKeys, err := retiredDraftKeys(document)
		if err != nil {
			_ = rows.Close()
			return err
		}
		var m migration
		m.batch = b
		var surviving []string
		for _, key := range strings.Split(b.Key, ",") {
			if keys[key] || closureKeys[key] {
				m.retired = append(m.retired, key)
				m.closure = m.closure || closureKeys[key]
			} else {
				surviving = append(surviving, key)
			}
		}
		if len(m.retired) != 0 {
			m.next = strings.Join(surviving, ",")
			changes = append(changes, m)
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, m := range changes {
		b := m.batch
		for _, key := range m.retired {
			if _, err := tx.Exec("DELETE FROM filings WHERE source = ? AND home = ? AND batch = ? AND key = ?", b.Source, b.Home, b.Key, key); err != nil {
				return err
			}
		}
		if m.closure {
			// The closure account must be reassessed if it assigned a
			// requirement to a retired draft. Release its parent reservations
			// as on any filing refusal.
			if err := refuseBatches(tx, "source = ? AND home = ? AND batch = ?", b.Source, b.Home, b.Key); err != nil {
				return err
			}
		}
		if m.next != "" {
			if _, err := tx.Exec(`INSERT INTO filings(source, home, batch, key, number, epic, refused)
				SELECT source, home, ?, key, number, epic, refused FROM filings WHERE source = ? AND home = ? AND batch = ?
				ON CONFLICT(source, home, batch, key, number) DO UPDATE SET refused = MIN(filings.refused, excluded.refused)`, m.next, b.Source, b.Home, b.Key); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("DELETE FROM filings WHERE source = ? AND home = ? AND batch = ?", b.Source, b.Home, b.Key); err != nil {
			return err
		}
	}
	return nil
}

// RegisterFiling extends a batch atomically, or leaves it untouched if a
// closing issue owns any endpoint. Repeated registration preserves prior
// bindings, including those discovered before an interruption. A new batch
// supersedes earlier batches of the same source and home. A repeat finds
// those registrations already refused, and a retry can register them again.
func (s *Store) RegisterFiling(batch Batch, endpoints []Endpoint) error {
	return s.transact(func(tx *sql.Tx) error {
		return registerFiling(tx, batch, endpoints)
	})
}

// RegisterReplacement saves the decision payload and reserves its destinations
// before a create can begin. A repeat keeps the original payload.
func (s *Store) RegisterReplacement(n int, replacement *issue.ReplacementBatch, endpoints []Endpoint) error {
	defer s.Lock(n)()
	return s.transact(func(tx *sql.Tx) error {
		doc, err := s.readRow(tx, n)
		if err != nil {
			return err
		}
		if doc.ReplacementBatch != nil {
			if !doc.ReplacementBatch.Grant.Equal(replacement.Grant) {
				return fmt.Errorf("issue #%d already has a replacement decision", n)
			}
			return nil
		}
		batch := Batch{Source: n, Home: n, Key: replacement.Key}
		if err := registerFiling(tx, batch, endpoints); err != nil {
			return err
		}
		doc.ReplacementBatch = replacement
		return writeRow(tx, n, &doc)
	})
}

func registerFiling(tx *sql.Tx, batch Batch, endpoints []Endpoint) error {
	if batch.Home > 0 {
		endpoints = append(endpoints, Endpoint{Number: batch.Home})
	}
	for _, e := range endpoints {
		var claimed bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM joined_epics WHERE number = ? AND claimed)", e.Number).Scan(&claimed); err != nil {
			return err
		}
		if claimed {
			return fmt.Errorf("issue #%d is claimed for closure", e.Number)
		}
		if _, err := tx.Exec("INSERT OR IGNORE INTO filings(source, home, batch, key, number, epic) VALUES (?, ?, ?, ?, ?, ?)", batch.Source, batch.Home, batch.Key, e.Key, e.Number, e.Epic); err != nil {
			return err
		}
	}
	if err := refuseBatches(tx, "source = ? AND home = ? AND batch <> ?", batch.Source, batch.Home, batch.Key); err != nil {
		return err
	}
	_, err := tx.Exec("UPDATE filings SET refused = 0 WHERE source = ? AND home = ? AND batch = ?", batch.Source, batch.Home, batch.Key)
	return err
}

// FilingBindings recovers numbers recorded before an interrupted batch.
func (s *Store) FilingBindings(batch Batch) (map[string]int, error) {
	bindings := map[string]int{}
	err := s.transact(func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT key, number FROM filings WHERE source = ? AND home = ? AND batch = ? AND key <> '' AND number > 0", batch.Source, batch.Home, batch.Key)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var key string
			var n int
			if err := rows.Scan(&key, &n); err != nil {
				return err
			}
			bindings[key] = n
		}
		return rows.Err()
	})
	return bindings, err
}

// RefuseFiling releases the home and affected epic reservations. The draft
// identities stay excluded from scheduling while the refusal's hold stands.
// Repeating a refusal is safe. A retry registers the batch with refused = 0.
func (s *Store) RefuseFiling(batch Batch) error {
	return s.transact(func(tx *sql.Tx) error {
		return refuseBatches(tx, "source = ? AND home = ? AND batch = ?", batch.Source, batch.Home, batch.Key)
	})
}

// refuseBatches applies the refusal rule to active registrations matching the
// caller's SQL predicate, keeping draft identities until retirement.
func refuseBatches(tx *sql.Tx, where string, args ...any) error {
	// A replacement belongs to its stored decision, including while
	// refused or when the source has closed. Only completion can release it.
	where = "(" + where + `) AND NOT EXISTS (
		SELECT 1 FROM issues WHERE number = filings.home AND filings.source = filings.home
		AND json_extract(document, '$.replacement_batch.key') = filings.batch
		AND json_extract(document, '$.replacement_batch.done') IS NOT TRUE)`
	if _, err := tx.Exec("DELETE FROM filings WHERE NOT refused AND key = '' AND ("+where+")", args...); err != nil {
		return err
	}
	_, err := tx.Exec("UPDATE filings SET refused = 1 WHERE NOT refused AND ("+where+")", args...)
	return err
}

// ReleaseFilings refuses batches and settles split reservations whose homes
// have closed without recovery work. Unsettled splits remain candidates even
// if the filing rows were already refused.
func (s *Store) ReleaseFilings(live map[int]bool) error {
	var closed []int
	if err := s.transact(func(tx *sql.Tx) error {
		homes, err := activeFilingHomes(tx)
		if err != nil {
			return err
		}
		for home := range homes {
			if !live[home] {
				if err := refuseBatches(tx, "home = ?", home); err != nil {
					return err
				}
				closed = append(closed, home)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for _, home := range closed {
		// After the transaction, take the issue lock to update its document.
		// A repeat skips a split that was archived or marked refused.
		if _, err := s.Update(home, func(d *issue.Document) bool {
			p := d.EpicSplit
			if p == nil || p.Refused || d.ReplacementBatch.Pending() {
				return false
			}
			if p.Applying {
				p.Refused = true
				p.LastRefusal = fmt.Sprintf("Its home #%d closed before the split finished.", home)
			} else {
				d.ArchiveEpicSplit(true)
			}
			return true
		}); err != nil {
			return err
		}
	}
	return nil
}

func activeFilingHomes(tx *sql.Tx) (map[int]bool, error) {
	rows, err := tx.Query(`
		SELECT home FROM filings WHERE home > 0 AND NOT refused
		UNION
		SELECT number FROM issues WHERE json_type(document, '$.epic_split') = 'object'
			AND json_extract(document, '$.epic_split.refused') IS NOT TRUE`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	homes := map[int]bool{}
	for rows.Next() {
		var home int
		if err := rows.Scan(&home); err != nil {
			return nil, err
		}
		homes[home] = true
	}
	return homes, rows.Err()
}

// RetireRefusedFilings makes drafts from final refusals eligible for ordinary
// scheduling. A repeat finds no retired rows, and active filings are untouched.
// Listed holds keep drafts excluded. For protected homes the ledger also
// preserves raised or escalated holds until release is recorded, even when
// the label is absent from the listing. A closed home is protected while
// its merged pull request's closing is pending. Other closed homes have no
// release left to wait for. Resync between refusal and recording the hold
// can still retire the batch.
// If resync observes a released hold before its batch retries, a draft may be
// scheduled just before filing retries its links.
func (s *Store) RetireRefusedFilings(held, protected map[int]bool) error {
	return s.transact(func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT DISTINCT home FROM filings WHERE refused")
		if err != nil {
			return err
		}
		var unlabelled []int
		for rows.Next() {
			var home int
			if err := rows.Scan(&home); err != nil {
				_ = rows.Close()
				return err
			}
			if !held[home] {
				unlabelled = append(unlabelled, home)
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return err
		}
		for _, home := range unlabelled {
			if protected[home] {
				doc, err := s.readRow(tx, home)
				if err != nil {
					return err
				}
				if doc.Ledger.Raised() || doc.Ledger.Escalated() {
					continue
				}
			}
			if _, err := tx.Exec("DELETE FROM filings WHERE refused AND home = ?", home); err != nil {
				return err
			}
		}
		return nil
	})
}

// FinishFiling publishes the verified membership and releases its registration
// in the same transaction. Repeating it after success has no effect.
func (s *Store) FinishFiling(batch Batch, verified ...int) ([]int, error) {
	var epics []int
	err := s.transact(func(tx *sql.Tx) error {
		if batch.Home > 0 {
			doc, err := s.readRow(tx, batch.Home)
			if err != nil {
				return err
			}
			r := doc.ReplacementBatch
			if r.Pending() && r.Key == batch.Key && batch.Source == batch.Home {
				if len(r.Verified) == 0 || !slices.Equal(r.Verified, verified) {
					return fmt.Errorf("replacement batch of #%d has not been verified", batch.Home)
				}
				r.Done = true
				if err := writeRow(tx, batch.Home, &doc); err != nil {
					return err
				}
			}
		}
		rows, err := tx.Query("SELECT DISTINCT number FROM filings WHERE source = ? AND home = ? AND batch = ? AND epic AND number > 0", batch.Source, batch.Home, batch.Key)
		if err != nil {
			return err
		}
		for rows.Next() {
			var n int
			if err := rows.Scan(&n); err != nil {
				_ = rows.Close()
				return err
			}
			epics = append(epics, n)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO joined_epics(number)
			SELECT DISTINCT number FROM filings WHERE source = ? AND home = ? AND batch = ? AND epic AND number > 0 AND key <> ''`, batch.Source, batch.Home, batch.Key); err != nil {
			return err
		}
		// A later successful filing can adopt a draft left unscheduled by a
		// refused batch. Clear its identity (including the unbound create
		// row), without releasing any other draft or active registration.
		for _, n := range verified {
			if _, err := tx.Exec("INSERT OR IGNORE INTO joined_epics(number) SELECT number FROM filings WHERE refused AND epic AND number = ?", n); err != nil {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM filings WHERE refused AND (source, home, batch, key) IN
				(SELECT source, home, batch, key FROM filings WHERE refused AND number = ?)`, n); err != nil {
				return err
			}
		}
		_, err = tx.Exec("DELETE FROM filings WHERE source = ? AND home = ? AND batch = ?", batch.Source, batch.Home, batch.Key)
		return err
	})
	return epics, err
}

func pendingFiling(q querier, n, source int, key string) (bool, error) {
	var pending bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM filings WHERE number = ? OR (source = ? AND key = ? AND key <> ''))
		OR EXISTS(SELECT 1 FROM issues WHERE json_extract(document, '$.epic_split.applying')
			AND (json_extract(document, '$.epic_split.epic') = ?
				OR EXISTS(SELECT 1 FROM json_each(document, '$.epic_split.numbers') WHERE value = ?)))`, n, source, key, n, n).Scan(&pending)
	return pending, err
}

// PendingFiling reports whether an unfinished filing or split involves the issue.
func (s *Store) PendingFiling(n int) (bool, error) {
	var pending bool
	err := s.transact(func(tx *sql.Tx) error {
		var err error
		pending, err = pendingFiling(tx, n, 0, "")
		return err
	})
	return pending, err
}

// ClaimEpic excludes concurrent registration and resumes a persisted claim.
// The caller must refresh GitHub membership before acting on it.
func (s *Store) ClaimEpic(n, source int, key string) (bool, error) {
	var pending bool
	err := s.transact(func(tx *sql.Tx) error {
		var err error
		if pending, err = pendingFiling(tx, n, source, key); err != nil || pending {
			return err
		}
		_, err = tx.Exec("INSERT INTO joined_epics(number, claimed) VALUES (?, 1) ON CONFLICT(number) DO UPDATE SET claimed = 1", n)
		return err
	})
	return !pending && err == nil, err
}

// ReleaseEpic drops the close claim, and the membership of a closed epic.
func (s *Store) ReleaseEpic(n int, closed bool) error {
	defer s.Lock(n)()
	return s.transact(func(tx *sql.Tx) error {
		if closed {
			_, err := tx.Exec("DELETE FROM joined_epics WHERE number = ?", n)
			return err
		}
		// A pending closing display from an abandoned claim must not be
		// published on an ordinary reconcile. A later close recovers the
		// same marker if the previous attempt reached GitHub.
		doc, err := s.readRow(tx, n)
		if err != nil {
			return err
		}
		if doc.Closing != nil && doc.Closing.Pending {
			doc.Closing = nil
			if err := writeRow(tx, n, &doc); err != nil {
				return err
			}
		}
		_, err = tx.Exec("UPDATE joined_epics SET claimed = 0 WHERE number = ?", n)
		return err
	})
}

// JoinEpics records epics that filings have put issues under.
func (s *Store) JoinEpics(numbers []int) error {
	return s.transact(func(tx *sql.Tx) error {
		for _, n := range numbers {
			if _, err := tx.Exec("INSERT OR IGNORE INTO joined_epics(number) VALUES (?)", n); err != nil {
				return err
			}
		}
		return nil
	})
}

// Membership is what the filing registrations say of issues.
type Membership struct {
	Joined       map[int]bool            // value is the close claim
	Pending      map[int]bool            // bound draft numbers
	Origins      map[int]map[string]bool // source and draft key, including unbound creates
	Homes        map[int]bool            // home issues with unfinished filings
	RefusedHomes map[int]bool            // homes with retained refused draft identities
}

// Membership reads the registrations in one transaction.
func (s *Store) Membership() (Membership, error) {
	m := Membership{
		Joined:       map[int]bool{},
		Pending:      map[int]bool{},
		Origins:      map[int]map[string]bool{},
		RefusedHomes: map[int]bool{},
	}
	err := s.transact(func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT number, claimed FROM joined_epics")
		if err != nil {
			return err
		}
		for rows.Next() {
			var n int
			var claim bool
			if err := rows.Scan(&n, &claim); err != nil {
				_ = rows.Close()
				return err
			}
			m.Joined[n] = claim
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return err
		}
		m.Homes, err = activeFilingHomes(tx)
		if err != nil {
			return err
		}
		rows, err = tx.Query("SELECT source, key, number, home, refused FROM filings WHERE key <> ''")
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var source, n, home int
			var key string
			var refused bool
			if err := rows.Scan(&source, &key, &n, &home, &refused); err != nil {
				return err
			}
			if refused && home > 0 {
				m.RefusedHomes[home] = true
			}
			if m.Origins[source] == nil {
				m.Origins[source] = map[string]bool{}
			}
			m.Origins[source][key] = true
			if n > 0 {
				m.Pending[n] = true
			}
		}
		return rows.Err()
	})
	return m, err
}

// retiredDraftKeys reads the old identities for the filing-registration
// migration. Closure filings qualify their keys with the triage attempt.
func retiredDraftKeys(data []byte) (map[string]bool, map[string]bool, error) {
	type storedSet struct {
		Drafts []issue.StoredDraft `json:"drafts"`
	}
	var doc struct {
		Ledger             ledger.Ledger                    `json:"ledger"`
		Drafts             []issue.DisplayRecord[storedSet] `json:"drafts"`
		ClosureAssessments []issue.DisplayRecord[storedSet] `json:"closure_assessments"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, nil, err
	}
	keys, closureKeys := map[string]bool{}, map[string]bool{}
	for _, rec := range doc.Drafts {
		for _, d := range rec.Value.Drafts {
			if d.Retired {
				keys[d.Key] = true
			}
		}
	}
	for _, rec := range doc.ClosureAssessments {
		for _, a := range doc.Ledger.Attempts {
			if rec.Display.Marker != issue.KeyMarker(issue.KindClosure, ledger.TimeKey(a.Started)) {
				continue
			}
			for _, d := range rec.Value.Drafts {
				if d.Retired {
					closureKeys[issue.ClosureDraftKey(a.Started, d.Key)] = true
				}
			}
		}
	}
	return keys, closureKeys, nil
}

// CancelUnstartedReplacement retires a reservation that has no outside
// effects. Disposal intent is the fence after which the same batch must resume.
func (s *Store) CancelUnstartedReplacement(n int, grant time.Time, reason string) error {
	defer s.Lock(n)()
	return s.transact(func(tx *sql.Tx) error {
		doc, err := s.readRow(tx, n)
		if err != nil {
			return err
		}
		b := doc.ReplacementBatch
		if b == nil {
			return nil
		}
		if !b.Grant.Equal(grant) || b.DisposalStarted || b.Done || len(b.Creates)+len(b.Verified) != 0 {
			return fmt.Errorf("issue #%d has a replacement that cannot be cancelled", n)
		}
		if _, err := tx.Exec("DELETE FROM filings WHERE source = ? AND home = ? AND batch = ?", n, n, b.Key); err != nil {
			return err
		}
		doc.ReplacementBatch = nil
		doc.CompleteAttempt(n, issue.RefusedDecision(reason))
		return writeRow(tx, n, &doc)
	})
}
