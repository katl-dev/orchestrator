package control

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/katl-dev/orchestrator/internal/filelock"
	"github.com/katl-dev/orchestrator/review/spread"
	_ "modernc.org/sqlite"
)

const (
	// Bump the format whenever an older binary would drop a field on write.
	// Version 4 protects the repository's spread review checkpoints.
	// Version 5 protects the bound issue ceiling and grant purpose.
	// Version 6 protects membership registrations and close claims.
	// Version 7 retires acceptance drafts from interrupted filing registrations.
	// Version 8 protects the squash's checked decisions and correction cohorts.
	// Version 9 protects retired spread names, their successors and unit levels.
	// Version 10 protects issue completions and pending closes.
	storeVersion          = 10
	legacyManifestVersion = 1
	legacyArchiveSuffix   = ".imported"
)

type storeManifest struct {
	Repository string `json:"repository"`
	Version    int    `json:"version"`
}

type issueStore struct {
	path      string
	legacy    string
	dbMu      sync.RWMutex // keeps shutdown from closing the database during an operation
	db        *sql.DB
	machineMu sync.Mutex
	locks     sync.Map // issue number to mutex
	published sync.Map // published GitHub comment IDs, including displays owned by another issue
}

type issueDocument struct {
	EpicSplit            *epicSplit                      `json:"epic_split,omitempty"`
	CompletedEpicSplits  []epicSplit                     `json:"completed_epic_splits,omitempty"`
	Ingest               *ingestion                      `json:"ingest,omitempty"`
	Push                 *pendingPush                    `json:"push,omitempty"`
	Running              []Attempt                       `json:"running,omitempty"`
	Suspended            *suspendedJob                   `json:"suspended,omitempty"`
	Ledger               Ledger                          `json:"ledger"`
	LedgerDisplay        *display                        `json:"ledger_display,omitempty"`
	Plans                []displayRecord[Plan]           `json:"plans,omitempty"`
	Drafts               []displayRecord[attemptDrafts]  `json:"drafts,omitempty"`
	Requirements         []displayRecord[time.Time]      `json:"requirements,omitempty"`
	Statements           []displayRecord[Statement]      `json:"statements,omitempty"`
	PullRequests         map[int]pullRequestRecords      `json:"pull_requests,omitempty"`
	Blocked              *display                        `json:"blocked,omitempty"`
	Closing              *display                        `json:"closing,omitempty"`
	Completing           *pendingCompletion              `json:"completing,omitempty"`
	MovedRequirements    *Closing                        `json:"moved_requirements,omitempty"`
	ClosureAssessments   []displayRecord[closureResult]  `json:"closure_assessments,omitempty"`
	Duplicates           []display                       `json:"duplicates,omitempty"`
	Filed                map[int]map[string]int          `json:"filed,omitempty"`
	ReviewFilings        map[int]map[string]reviewFiling `json:"review_filings,omitempty"`
	FiledReviewFollowUps []filedReviewFollowUp           `json:"filed_review_follow_ups,omitempty"`
	// SpreadPaths records the original cohort of surviving candidates for
	// each spread correction, indexed by the same source and key as Filed.
	SpreadPaths  map[int]map[string][]string `json:"spread_paths,omitempty"`
	SpreadMerges map[int]spreadMerge         `json:"spread_merges,omitempty"`
}

// The ledger is append-only. The pending push owns this half-open span and
// identifies the row that carries the head sent to GitHub.
type pendingPush struct {
	Start    int         `json:"start"`
	End      int         `json:"end"`
	Attempt  int         `json:"attempt"`
	Outcome  string      `json:"outcome"`
	Expected string      `json:"expected,omitempty"`
	Error    string      `json:"error,omitempty"`
	Carry    *pushReview `json:"carry,omitempty"`
	// Open is the pull request's text, which settling a landed push moves to
	// the delivered row. Absent on pushes that open no pull request.
	Open *pullRequestText `json:"open,omitempty"`
}

type pullRequestText struct {
	Title   string `json:"title,omitempty"`
	Summary string `json:"summary,omitempty"`
}

type pushReview struct {
	PR     int    `json:"pr"`
	Source Review `json:"source"`
	Note   string `json:"note"`
}

type pullRequestRecords struct {
	Labels                []string                     `json:"labels,omitempty"` // copy intents, recorded before adding
	LegacyClosingRecorded bool                         `json:"legacy_closing_recorded,omitempty"`
	Scouts                []displayRecord[scoutReport] `json:"scouts,omitempty"`
	Architectures         []displayRecord[time.Time]   `json:"architectures,omitempty"`
	Reviews               []displayRecord[Review]      `json:"reviews,omitempty"`
	MergeRequests         []displayRecord[ready]       `json:"merge_requests,omitempty"`
	ReplanClosures        []displayRecord[time.Time]   `json:"replan_closures,omitempty"`
	RequirementLinks      []displayRecord[time.Time]   `json:"requirement_links,omitempty"`
	HoldPointers          []displayRecord[time.Time]   `json:"hold_pointers,omitempty"`
	Interruptions         []mergeInterruption          `json:"interruptions,omitempty"`
}

type mergeInterruption struct {
	Head  string    `json:"head"`
	Added time.Time `json:"added"`
	Group string    `json:"group"`
	Cause int       `json:"cause"`
}

func (r mergeInterruption) matches(head string, added time.Time) bool {
	return r.Head == head && r.Added.Equal(added)
}

// latestPlan finds the most recent plan, or the plan written by a particular
// attempt when a replacement or revision names one.
func (d issueDocument) latestPlan(identity ...time.Time) *Plan {
	for i := len(d.Plans) - 1; i >= 0; i-- {
		p := &d.Plans[i].Value
		if len(identity) == 0 || p.Started.Equal(identity[0]) {
			return p
		}
	}
	return nil
}

// pendingHead returns the commit the pending push sent to the branch. The
// linked ledger row owns that head and can precede the last row of the push's
// span or the ledger.
func (d issueDocument) pendingHead() (head string, pending bool) {
	if d.Push == nil {
		return "", false
	}
	return d.Ledger.Attempts[d.Push.Attempt].Head, true
}

func (p pullRequestRecords) latestReview() *Review {
	if len(p.Reviews) == 0 {
		return nil
	}
	return &p.Reviews[len(p.Reviews)-1].Value
}

type displayRecord[T any] struct {
	Value   T       `json:"value"`
	Display display `json:"display"`
}

type display struct {
	Destination int       `json:"destination"`
	Marker      string    `json:"marker"`
	Body        string    `json:"body"`
	Pending     bool      `json:"pending,omitempty"`
	ID          int64     `json:"id,omitempty"`
	URL         string    `json:"url,omitempty"`
	CreatedAt   time.Time `json:"created_at,omitzero"`
}

func eachDisplay[T any](records []displayRecord[T], visit func(*display)) {
	for i := range records {
		visit(&records[i].Display)
	}
}

func (d *issueDocument) displays(visit func(*display)) {
	if d.Ingest != nil && d.Ingest.Asked != nil {
		visit(d.Ingest.Asked)
	}
	for _, single := range []*display{d.LedgerDisplay, d.Blocked, d.Closing} {
		if single != nil {
			visit(single)
		}
	}
	eachDisplay(d.Plans, visit)
	eachDisplay(d.Drafts, visit)
	eachDisplay(d.Statements, visit)
	eachDisplay(d.Requirements, visit)
	eachDisplay(d.ClosureAssessments, visit)
	for _, pr := range d.PullRequests {
		eachDisplay(pr.Reviews, visit)
		eachDisplay(pr.Scouts, visit)
		eachDisplay(pr.Architectures, visit)
		eachDisplay(pr.MergeRequests, visit)
		eachDisplay(pr.ReplanClosures, visit)
		eachDisplay(pr.HoldPointers, visit)
		eachDisplay(pr.RequirementLinks, visit)
	}
	for i := range d.Duplicates {
		visit(&d.Duplicates[i])
	}
}

func newIssueStore(stateDir string) *issueStore {
	return &issueStore{
		path:   filepath.Join(stateDir, "kindling.db"),
		legacy: filepath.Join(stateDir, "store"),
	}
}

func (s *issueStore) close() error {
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	return err
}

// Deliberate duplication: controlplane.Open and initialize also check SQLite
// integrity and open in WAL mode. Joining is worthwhile if kindling adopts that store.
func (s *issueStore) connect() (err error) {
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	if s.db != nil {
		return nil
	}

	defer func() {
		if err != nil {
			err = fmt.Errorf("kindling store %s: %w", s.path, err)
		}
	}()
	path, err := filepath.Abs(s.path)
	if err != nil {
		return err
	}
	// SQLite gives its sidecars the database's permissions. Create the file
	// privately and leave the permissions and contents of existing files intact.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		if err := f.Close(); err != nil {
			return err
		}
	} else if !os.IsExist(err) {
		return err
	}

	dsn := url.URL{
		Scheme: "file", Path: path,
		RawQuery: "_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=busy_timeout(5000)&_txlock=immediate",
	}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = db.Close()
		}
	}()
	db.SetMaxOpenConns(1)
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		return fmt.Errorf("cannot open for integrity check: %w", err)
	}
	if mode != "wal" {
		return fmt.Errorf("expected WAL journal mode, got %q", mode)
	}

	if err := checkIntegrity(db); err != nil {
		return fmt.Errorf("failed its integrity check: %w; restore it from a backup", err)
	}
	s.db = db
	return nil
}

func checkIntegrity(db *sql.DB) error {
	rows, err := db.Query("PRAGMA quick_check")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var results []string
	for rows.Next() {
		var result string
		if err := rows.Scan(&result); err != nil {
			return err
		}
		results = append(results, result)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(results) != 1 || results[0] != "ok" {
		return fmt.Errorf("expected a single ok, got %q", results)
	}
	return nil
}

// create initialises, imports or upgrades the store in one transaction under kindling.lock.
func (s *issueStore) create(repo string) (created bool, imported int, err error) {
	if err := s.connect(); err != nil {
		return false, 0, err
	}
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return false, 0, fmt.Errorf("%s: read format: %w", s.path, err)
	}
	switch {
	case version == 0:
		err := s.transact(func(tx *sql.Tx) error {
			if _, err := tx.Exec(`
				CREATE TABLE store (id INTEGER PRIMARY KEY CHECK (id = 1), repository TEXT NOT NULL);
				CREATE TABLE issues (number INTEGER PRIMARY KEY CHECK (number > 0), document TEXT NOT NULL);
				CREATE TABLE published (id INTEGER PRIMARY KEY);
				CREATE TABLE spread_review (id INTEGER PRIMARY KEY CHECK (id = 1), document TEXT NOT NULL);
			`); err != nil {
				return err
			}
			if _, err := tx.Exec("INSERT INTO store (id, repository) VALUES (1, ?)", repo); err != nil {
				return err
			}
			if _, err := tx.Exec(membershipSchema); err != nil {
				return err
			}
			count, err := s.importLegacy(tx, repo)
			if err != nil {
				return err
			}
			imported = count
			_, err = tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", storeVersion))
			return err
		})
		if err != nil {
			return false, 0, err
		}
		created = true
	case version >= 1 && version < storeVersion:
		// A repeat sees the current version and skips the upgrade.
		if err := s.transact(func(tx *sql.Tx) error {
			if err := checkStore(tx, repo, version, version); err != nil {
				return err
			}
			if _, err := tx.Exec("CREATE TABLE IF NOT EXISTS spread_review (id INTEGER PRIMARY KEY CHECK (id = 1), document TEXT NOT NULL)"); err != nil {
				return err
			}
			if _, err := tx.Exec(membershipSchema); err != nil {
				return err
			}
			if version < 7 {
				if err := retireAcceptanceFilings(tx); err != nil {
					return err
				}
			}
			if version < 9 {
				// Check old path keys once the window job has the cursor tree.
				if _, err := tx.Exec(`UPDATE spread_review SET document = json_set(document, '$.CheckLegacyPaths', json('true'))`); err != nil {
					return err
				}
			}
			_, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", storeVersion))
			return err
		}); err != nil {
			return false, 0, err
		}
	}

	// A set user_version records the committed import. If the legacy directory
	// is still present, only the rename remains.
	if _, err := os.Lstat(s.legacy); err != nil {
		if os.IsNotExist(err) {
			return created, imported, nil
		}
		return false, 0, err
	}
	archive := s.legacy + legacyArchiveSuffix
	if _, err := os.Lstat(archive); err == nil {
		return false, 0, fmt.Errorf("rename %s to %s: destination exists", s.legacy, archive)
	} else if !os.IsNotExist(err) {
		return false, 0, fmt.Errorf("rename %s to %s: %w", s.legacy, archive, err)
	}
	if err := os.Rename(s.legacy, archive); err != nil {
		return false, 0, err
	}
	return created, imported, nil
}

func (s *issueStore) importLegacy(tx *sql.Tx, repo string) (int, error) {
	dir := filepath.Join(s.legacy, "issues")
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	path := filepath.Join(s.legacy, "store.json")
	var manifest storeManifest
	if err := readStoreJSON(path, &manifest); err != nil {
		if !os.IsNotExist(err) {
			return 0, err
		}
	} else if manifest.Repository != repo || manifest.Version != legacyManifestVersion {
		return 0, fmt.Errorf("%s: repository %q and format %d, expected %q and %d", path, manifest.Repository, manifest.Version, repo, legacyManifestVersion)
	}

	var numbers []int
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".json")
		n, err := strconv.Atoi(name)
		if ok && err == nil && n > 0 && strconv.Itoa(n) == name {
			numbers = append(numbers, n)
		}
	}
	slices.Sort(numbers)
	for _, n := range numbers {
		path := filepath.Join(dir, strconv.Itoa(n)+".json")
		var d *issueDocument
		if err := readStoreJSON(path, &d); err != nil {
			return 0, err
		}
		if d == nil {
			return 0, fmt.Errorf("%s: expected an issue document", path)
		}
		if err := writeRow(tx, n, d); err != nil {
			return 0, fmt.Errorf("%s: %w", path, err)
		}
	}
	return len(numbers), nil
}

func checkStore(q interface {
	QueryRow(string, ...any) *sql.Row
}, repo string, version, want int,
) error {
	var repository string
	if err := q.QueryRow("SELECT repository FROM store WHERE id = 1").Scan(&repository); err != nil {
		return fmt.Errorf("read repository for format %d: %w", version, err)
	}
	if version != want || repository != repo {
		return fmt.Errorf("repository %q and format %d, expected %q and %d", repository, version, repo, want)
	}
	return nil
}

// open settles every interrupted issue together before reconciliation starts.
func (s *issueStore) open(repo string) ([]int, error) {
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return nil, fmt.Errorf("%s: read format: %w", s.path, err)
	}
	if err := checkStore(s.db, repo, version, storeVersion); err != nil {
		return nil, fmt.Errorf("%s: %w", s.path, err)
	}

	var pending []int
	if err := s.transact(func(tx *sql.Tx) error {
		rows, err := tx.Query(`
			SELECT number, document FROM issues
			WHERE json_extract(document, '$.running') IS NOT NULL OR json_extract(document, '$.ledger_display.pending')
			ORDER BY number
		`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()

		// Finish scanning before updating the same table so the cursor sees
		// a stable set of documents.
		type selectedIssue struct {
			number   int
			document []byte
		}
		var selected []selectedIssue
		for rows.Next() {
			var row selectedIssue
			if err := rows.Scan(&row.number, &row.document); err != nil {
				return err
			}
			selected = append(selected, row)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, row := range selected {
			d, err := decodeDocument(row.document)
			if err != nil {
				return fmt.Errorf("issue %d: %w", row.number, err)
			}
			if d.settle(row.number, nil, outcomeAbandoned, "kindling exited before recording the attempt outcome") {
				if err := writeRow(tx, row.number, &d); err != nil {
					return fmt.Errorf("issue %d: %w", row.number, err)
				}
			}
			if d.LedgerDisplay != nil && d.LedgerDisplay.Pending && slices.ContainsFunc(d.Ledger.Attempts, func(a Attempt) bool {
				return a.Outcome == outcomeAbandoned || a.Outcome == outcomeStopped
			}) {
				pending = append(pending, row.number)
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}

	rows, err := s.db.Query("SELECT id FROM published")
	if err != nil {
		return nil, fmt.Errorf("%s: read published IDs: %w", s.path, err)
	}
	defer func() { _ = rows.Close() }()
	s.published.Clear()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("%s: read published ID: %w", s.path, err)
		}
		s.published.Store(id, true)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: read published IDs: %w", s.path, err)
	}
	return pending, nil
}

// saveRunning replaces the checkpoint with the same attempt identity, so
// later harness turns update the same entry even after a reload.
func (s *issueStore) saveRunning(n int, a Attempt) error {
	if n == windowJob {
		a.Outcome, a.Detail = "", ""
		return s.editSpread(func(d *spreadDocument) {
			d.Pending.Attempt = &a
			d.Pending.Raw = nil
		})
	}
	return s.edit(n, func(d *issueDocument) { d.checkpoint(a) })
}

func (d *issueDocument) checkpoint(a Attempt) {
	a.Outcome, a.Detail = "", ""
	i := slices.IndexFunc(d.Running, func(prior Attempt) bool { return prior.Started.Equal(a.Started) })
	if i < 0 {
		d.Running = append(d.Running, a)
	} else {
		d.Running[i] = a
	}
}

func readSpread(q querier) (spreadDocument, error) {
	var data []byte
	err := q.QueryRow("SELECT document FROM spread_review WHERE id = 1").Scan(&data)
	if err == sql.ErrNoRows {
		return spreadDocument{}, nil
	}
	if err != nil {
		return spreadDocument{}, err
	}
	// Decode stored settings over Defaults so a row written before a field
	// existed can still be measured.
	doc := &spreadDocument{Settings: spread.Defaults()}
	if err := json.Unmarshal(data, &doc); err != nil {
		return spreadDocument{}, err
	}
	if doc == nil {
		return spreadDocument{}, fmt.Errorf("expected a repository spread document")
	}
	return *doc, nil
}

func (s *issueStore) loadSpread() (spreadDocument, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if s.db == nil {
		return spreadDocument{}, fmt.Errorf("kindling store %s is closed", s.path)
	}
	return readSpread(s.db)
}

// The window reservation, result and filing bindings use one repository row.
// A repeat replaces that row in the same transaction as reading its prior state.
func (s *issueStore) editSpread(edit func(*spreadDocument)) error {
	return s.transact(func(tx *sql.Tx) error {
		doc, err := readSpread(tx)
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

// completeAttempt moves the running row and stages the ledger in one write.
// A repeat finds the terminal identity or the same triage's credits.
func (s *issueStore) completeAttempt(n int, a Attempt) (bool, error) {
	return s.update(n, func(d *issueDocument) bool {
		return d.completeAttempt(n, a)
	})
}

func (d *issueDocument) completeAttempt(n int, a Attempt) bool {
	if slices.ContainsFunc(d.Ledger.Attempts, func(prior Attempt) bool {
		return !a.Started.IsZero() && prior.Started.Equal(a.Started) ||
			a.Replan != nil && prior.Replan != nil && prior.Replan.TriageStarted.Equal(a.Replan.TriageStarted)
	}) {
		return false
	}
	d.removeRunning(a.Started)
	d.Ledger.Attempts = append(d.Ledger.Attempts, a)
	if a.Outcome == outcomeReleased {
		d.Ledger.Ceiling = nil
	}
	d.showLedger(n)
	return true
}

// hasRunning reports whether the attempt has a launch checkpoint in Running, excluding suspended attempts.
func (d issueDocument) hasRunning(started time.Time) bool {
	return slices.ContainsFunc(d.Running, func(a Attempt) bool { return a.Started.Equal(started) })
}

func (d *issueDocument) removeRunning(started time.Time) {
	d.Running = slices.DeleteFunc(d.Running, func(a Attempt) bool { return a.Started.Equal(started) })
}

// Only the departing job or the process opening the store can settle these
// rows. Startup passes nil to settle every identity. The replacement removes
// settled entries from the running slice, so a repeat does nothing.
func (s *issueStore) settleRunning(n int, owned []time.Time, outcome, detail string) (issueDocument, error) {
	var doc issueDocument
	_, err := s.update(n, func(d *issueDocument) bool {
		changed := d.settle(n, owned, outcome, detail)
		doc = *d
		return changed
	})
	return doc, err
}

func (d *issueDocument) settle(n int, owned []time.Time, outcome, detail string) bool {
	remaining := d.Running[:0]
	for _, a := range d.Running {
		if owned != nil && !slices.ContainsFunc(owned, a.Started.Equal) {
			remaining = append(remaining, a)
			continue
		}
		a.Outcome, a.Detail = outcome, detail
		if outcome == outcomeAbandoned {
			a.CostIncomplete = true
			a.Session, a.SessionUsage = "", nil
		}
		d.Ledger.Attempts = append(d.Ledger.Attempts, a)
	}
	if len(remaining) == len(d.Running) {
		return false
	}
	d.Running = remaining
	d.showLedger(n)
	return true
}

func (s *issueStore) index(d *display) {
	if d.ID != 0 {
		s.published.Store(d.ID, true)
	}
}

func (s *issueStore) lock(n int) func() {
	value, _ := s.locks.LoadOrStore(n, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (s *issueStore) load(n int) (issueDocument, error) {
	defer s.lock(n)()
	return s.read(n)
}

// read is called with the issue lock held.
func (s *issueStore) read(n int) (issueDocument, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if s.db == nil {
		return issueDocument{}, fmt.Errorf("kindling store %s is closed", s.path)
	}
	return s.readRow(s.db, n)
}

type querier interface {
	QueryRow(query string, args ...any) *sql.Row
}

func (s *issueStore) readRow(q querier, n int) (issueDocument, error) {
	var data []byte
	err := q.QueryRow("SELECT document FROM issues WHERE number = ?", n).Scan(&data)
	if err == sql.ErrNoRows {
		return issueDocument{}, nil
	}
	if err != nil {
		return issueDocument{}, fmt.Errorf("%s: issue %d: %w", s.path, n, err)
	}
	d, err := decodeDocument(data)
	if err != nil {
		return issueDocument{}, fmt.Errorf("%s: issue %d: %w", s.path, n, err)
	}
	return d, nil
}

func decodeDocument(data []byte) (issueDocument, error) {
	var d *issueDocument
	if err := json.Unmarshal(data, &d); err != nil {
		return issueDocument{}, err
	}
	if d == nil {
		return issueDocument{}, fmt.Errorf("expected an issue document")
	}
	return *d, nil
}

func (s *issueStore) edit(n int, edit func(*issueDocument)) error {
	_, err := s.update(n, func(d *issueDocument) bool {
		edit(d)
		return true
	})
	return err
}

// update holds the issue lock and writes the document and its index in one
// transaction. The edit callback only mutates the document.
func (s *issueStore) update(n int, edit func(*issueDocument) bool) (bool, error) {
	defer s.lock(n)()
	var d issueDocument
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
		d.displays(s.index)
	}
	return changed, err
}

// save is called with the issue lock held. Repeating it replaces the same
// issue row and adds only published IDs absent from the index.
func (s *issueStore) save(n int, d *issueDocument) error {
	if err := s.transact(func(tx *sql.Tx) error { return writeRow(tx, n, d) }); err != nil {
		return err
	}
	d.displays(s.index)
	return nil
}

func writeRow(tx *sql.Tx, n int, d *issueDocument) error {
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
	d.displays(func(d *display) {
		if err == nil && d.ID != 0 {
			_, err = tx.Exec("INSERT OR IGNORE INTO published (id) VALUES (?)", d.ID)
		}
	})
	return err
}

func (s *issueStore) transact(step func(*sql.Tx) error) error {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if s.db == nil {
		return fmt.Errorf("kindling store %s is closed", s.path)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("%s: begin transaction: %w", s.path, err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := step(tx); err != nil {
		return fmt.Errorf("%s: %w", s.path, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%s: commit transaction: %w", s.path, err)
	}
	return nil
}

func readStoreJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func lockState(stateDir string) (*os.File, error) {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(stateDir, "kindling.lock")
	f, err := filelock.Acquire(path)
	if err != nil {
		if errors.Is(err, filelock.ErrHeld) {
			return nil, fmt.Errorf("another kindling holds %s: %w", path, err)
		}
		return nil, fmt.Errorf("lock kindling state: %w", err)
	}
	return f, nil
}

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
type filingBatch struct {
	source, home int
	key          string
}

type filingEndpoint struct {
	key    string
	number int
	epic   bool
}

type reviewFollowUpOrigin struct {
	Head            string     `json:"head"`
	Round           int        `json:"round"`
	Finding         int        `json:"finding"`
	At              Location   `json:"at"`
	AdditionalSites int        `json:"additional_sites,omitempty"`
	CoveredSites    []Location `json:"covered_sites,omitempty"`
	Exclusion       string     `json:"exclusion,omitempty"`
}

func (o reviewFollowUpOrigin) equal(other reviewFollowUpOrigin) bool {
	return o.Head == other.Head && o.Round == other.Round && o.Finding == other.Finding && o.At == other.At &&
		o.AdditionalSites == other.AdditionalSites && o.Exclusion == other.Exclusion && slices.Equal(o.CoveredSites, other.CoveredSites)
}

type filedIssueRevision struct {
	Title string `json:"title"`
	Body  string `json:"body_revision"`
}

// reviewFiling belongs to the home issue and is written while the filing
// registration holds. It pins either the text about to be sent to create, or
// the existing issue selected by intake matching while it stays open.
type reviewFiling struct {
	Origin   reviewFollowUpOrigin `json:"origin"`
	Revision filedIssueRevision   `json:"revision,omitzero"`
	Matched  int                  `json:"matched,omitempty"`
}

// filedReviewFollowUp belongs to the resulting issue. Multiple source drafts
// can match it, so an exclusion from one source cannot replace another's record.
type filedReviewFollowUp struct {
	SourcePR  int                  `json:"source_pr"`
	Key       string               `json:"key"`
	Origin    reviewFollowUpOrigin `json:"origin"`
	Revision  filedIssueRevision   `json:"revision"`
	Exclusion string               `json:"exclusion,omitempty"`
}

func (s *issueStore) rememberReviewFiling(home, source int, key string, filing reviewFiling) error {
	_, err := s.update(home, func(d *issueDocument) bool {
		// A create intent describes the create about to be sent, so it is
		// replaced. A pin stays only while the same match is filed again for
		// the same origin; a closed or changed match is replaced.
		if previous := d.ReviewFilings[source][key]; previous.Matched != 0 && previous.Matched == filing.Matched && previous.Origin.equal(filing.Origin) {
			return false
		}
		if d.ReviewFilings == nil {
			d.ReviewFilings = map[int]map[string]reviewFiling{}
		}
		if d.ReviewFilings[source] == nil {
			d.ReviewFilings[source] = map[string]reviewFiling{}
		}
		d.ReviewFilings[source][key] = filing
		return true
	})
	return err
}

func (s *issueStore) recordReviewFollowUp(number int, record filedReviewFollowUp) error {
	_, err := s.update(number, func(d *issueDocument) bool {
		for _, r := range d.FiledReviewFollowUps {
			if r.SourcePR == record.SourcePR && r.Key == record.Key {
				return false
			}
		}
		d.FiledReviewFollowUps = append(d.FiledReviewFollowUps, record)
		return true
	})
	return err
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
		batch   filingBatch
		retired []string
		next    string
		closure bool
	}
	var changes []migration
	for rows.Next() {
		var b filingBatch
		var document []byte
		if err := rows.Scan(&b.source, &b.home, &b.key, &document); err != nil {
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
		for _, key := range strings.Split(b.key, ",") {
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
			if _, err := tx.Exec("DELETE FROM filings WHERE source = ? AND home = ? AND batch = ? AND key = ?", b.source, b.home, b.key, key); err != nil {
				return err
			}
		}
		if m.closure {
			// The closure account must be reassessed if it assigned a
			// requirement to a retired draft. Release its parent reservations
			// as on any filing refusal.
			if err := refuseBatches(tx, "source = ? AND home = ? AND batch = ?", b.source, b.home, b.key); err != nil {
				return err
			}
		}
		if m.next != "" {
			if _, err := tx.Exec(`INSERT INTO filings(source, home, batch, key, number, epic, refused)
				SELECT source, home, ?, key, number, epic, refused FROM filings WHERE source = ? AND home = ? AND batch = ?
				ON CONFLICT(source, home, batch, key, number) DO UPDATE SET refused = MIN(filings.refused, excluded.refused)`, m.next, b.source, b.home, b.key); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("DELETE FROM filings WHERE source = ? AND home = ? AND batch = ?", b.source, b.home, b.key); err != nil {
			return err
		}
	}
	return nil
}

// registerFiling extends a batch atomically, or leaves it untouched if a
// closing issue owns any endpoint. Repeated registration preserves prior
// bindings, including those discovered before an interruption. A new batch
// supersedes earlier batches of the same source and home. A repeat finds
// those registrations already refused, and a retry can register them again.
func (s *issueStore) registerFiling(batch filingBatch, endpoints []filingEndpoint) error {
	return s.transact(func(tx *sql.Tx) error {
		if batch.home > 0 {
			endpoints = append(endpoints, filingEndpoint{number: batch.home})
		}
		for _, e := range endpoints {
			var claimed bool
			if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM joined_epics WHERE number = ? AND claimed)", e.number).Scan(&claimed); err != nil {
				return err
			}
			if claimed {
				return fmt.Errorf("issue #%d is claimed for closure", e.number)
			}
			if _, err := tx.Exec("INSERT OR IGNORE INTO filings(source, home, batch, key, number, epic) VALUES (?, ?, ?, ?, ?, ?)", batch.source, batch.home, batch.key, e.key, e.number, e.epic); err != nil {
				return err
			}
		}
		if err := refuseBatches(tx, "source = ? AND home = ? AND batch <> ?", batch.source, batch.home, batch.key); err != nil {
			return err
		}
		_, err := tx.Exec("UPDATE filings SET refused = 0 WHERE source = ? AND home = ? AND batch = ?", batch.source, batch.home, batch.key)
		return err
	})
}

// filingBindings recovers numbers recorded before an interrupted batch.
func (s *issueStore) filingBindings(batch filingBatch) (map[string]int, error) {
	bindings := map[string]int{}
	err := s.transact(func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT key, number FROM filings WHERE source = ? AND home = ? AND batch = ? AND key <> '' AND number > 0", batch.source, batch.home, batch.key)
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

// refuseFiling releases the home and affected epic reservations. The draft
// identities stay excluded from scheduling while the refusal's hold stands.
// Repeating a refusal is safe. A retry registers the batch with refused = 0.
func (s *issueStore) refuseFiling(batch filingBatch) error {
	return s.transact(func(tx *sql.Tx) error {
		return refuseBatches(tx, "source = ? AND home = ? AND batch = ?", batch.source, batch.home, batch.key)
	})
}

// refuseBatches applies the refusal rule to active registrations matching the
// caller's SQL predicate, keeping draft identities until retirement.
func refuseBatches(tx *sql.Tx, where string, args ...any) error {
	if _, err := tx.Exec("DELETE FROM filings WHERE NOT refused AND key = '' AND ("+where+")", args...); err != nil {
		return err
	}
	_, err := tx.Exec("UPDATE filings SET refused = 1 WHERE NOT refused AND ("+where+")", args...)
	return err
}

// releaseFilings refuses batches and settles split reservations whose homes
// have closed without recovery work. Unsettled splits remain candidates even
// if the filing rows were already refused.
func (s *issueStore) releaseFilings(live map[int]bool) error {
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
		if _, err := s.update(home, func(d *issueDocument) bool {
			p := d.EpicSplit
			if p == nil || p.Refused {
				return false
			}
			if p.Applying {
				p.Refused = true
				p.LastRefusal = fmt.Sprintf("Its home #%d closed before the split finished.", home)
			} else {
				d.archiveEpicSplit(true)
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

// retireRefusedFilings makes drafts from final refusals eligible for ordinary
// scheduling. A repeat finds no retired rows, and active filings are untouched.
// Listed holds keep drafts excluded. For protected homes the ledger also
// preserves raised or escalated holds until release is recorded, even when
// the label is absent from the listing. A closed home is protected while
// its merged pull request's closing is pending. Other closed homes have no
// release left to wait for. Resync between refusal and recording the hold
// can still retire the batch.
// If resync observes a released hold before its batch retries, a draft may be
// scheduled just before filing retries its links.
func (s *issueStore) retireRefusedFilings(held, protected map[int]bool) error {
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
				if doc.Ledger.raised() || doc.Ledger.escalated() {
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

// finishFiling publishes the verified membership and releases its registration
// in the same transaction. Repeating it after success has no effect.
func (s *issueStore) finishFiling(batch filingBatch, verified ...int) ([]int, error) {
	var epics []int
	err := s.transact(func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT DISTINCT number FROM filings WHERE source = ? AND home = ? AND batch = ? AND epic AND number > 0", batch.source, batch.home, batch.key)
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
			SELECT DISTINCT number FROM filings WHERE source = ? AND home = ? AND batch = ? AND epic AND number > 0 AND key <> ''`, batch.source, batch.home, batch.key); err != nil {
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
		_, err = tx.Exec("DELETE FROM filings WHERE source = ? AND home = ? AND batch = ?", batch.source, batch.home, batch.key)
		return err
	})
	return epics, err
}

func pendingFiling(q querier, n int, mark *origin) (bool, error) {
	var source int
	var key string
	if mark != nil {
		source, key = mark.For, mark.key()
	}
	var pending bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM filings WHERE number = ? OR (source = ? AND key = ? AND key <> ''))
		OR EXISTS(SELECT 1 FROM issues WHERE json_extract(document, '$.epic_split.applying')
			AND (json_extract(document, '$.epic_split.epic') = ?
				OR EXISTS(SELECT 1 FROM json_each(document, '$.epic_split.numbers') WHERE value = ?)))`, n, source, key, n, n).Scan(&pending)
	return pending, err
}

func (s *issueStore) pendingFiling(n int) (bool, error) {
	var pending bool
	err := s.transact(func(tx *sql.Tx) error {
		var err error
		pending, err = pendingFiling(tx, n, nil)
		return err
	})
	return pending, err
}

// claimEpic excludes concurrent registration and resumes a persisted claim.
// The caller must refresh GitHub membership before acting on it.
func (s *issueStore) claimEpic(n int, mark *origin) (bool, error) {
	var pending bool
	err := s.transact(func(tx *sql.Tx) error {
		var err error
		if pending, err = pendingFiling(tx, n, mark); err != nil || pending {
			return err
		}
		_, err = tx.Exec("INSERT INTO joined_epics(number, claimed) VALUES (?, 1) ON CONFLICT(number) DO UPDATE SET claimed = 1", n)
		return err
	})
	return !pending && err == nil, err
}

func (s *issueStore) releaseEpic(n int, closed bool) error {
	defer s.lock(n)()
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

func (s *issueStore) joinEpics(numbers []int) error {
	return s.transact(func(tx *sql.Tx) error {
		for _, n := range numbers {
			if _, err := tx.Exec("INSERT OR IGNORE INTO joined_epics(number) VALUES (?)", n); err != nil {
				return err
			}
		}
		return nil
	})
}

type membershipState struct {
	joined       map[int]bool            // value is the close claim
	pending      map[int]bool            // bound draft numbers
	origins      map[int]map[string]bool // source and draft key, including unbound creates
	homes        map[int]bool            // home issues with unfinished filings
	refusedHomes map[int]bool            // homes with retained refused draft identities
}

func (s *issueStore) membership() (membershipState, error) {
	m := membershipState{
		joined:       map[int]bool{},
		pending:      map[int]bool{},
		origins:      map[int]map[string]bool{},
		refusedHomes: map[int]bool{},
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
			m.joined[n] = claim
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return err
		}
		m.homes, err = activeFilingHomes(tx)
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
				m.refusedHomes[home] = true
			}
			if m.origins[source] == nil {
				m.origins[source] = map[string]bool{}
			}
			m.origins[source][key] = true
			if n > 0 {
				m.pending[n] = true
			}
		}
		return rows.Err()
	})
	return m, err
}
