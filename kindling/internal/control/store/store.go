package store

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

	_ "modernc.org/sqlite"

	"github.com/katl-dev/orchestrator/internal/filelock"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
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
	// Version 11 protects failed merge-group jobs carried by rebases.
	// Version 12 protects the planning trial's one-time enrollment.
	storeVersion          = 12
	legacyManifestVersion = 1
	legacyArchiveSuffix   = ".imported"
)

type storeManifest struct {
	Repository string `json:"repository"`
	Version    int    `json:"version"`
}

// Store is kindling's database and the files beside it.
type Store struct {
	dir       string
	path      string
	legacy    string
	dbMu      sync.RWMutex // keeps shutdown from closing the database during an operation
	db        *sql.DB
	machineMu sync.Mutex
	locks     sync.Map // issue number to mutex
	published sync.Map // published GitHub comment IDs, including displays owned by another issue
}

// New names the store of a state directory. Create and Open make it usable.
func New(stateDir string) *Store {
	return &Store{
		dir:    stateDir,
		path:   filepath.Join(stateDir, "kindling.db"),
		legacy: filepath.Join(stateDir, "store"),
	}
}

// Path is the database file.
func (s *Store) Path() string { return s.path }

// LegacyArchive is where Create moves the files of the JSON store it imports.
func (s *Store) LegacyArchive() string { return s.legacy + legacyArchiveSuffix }

// Close waits for operations on the database and closes it.
func (s *Store) Close() error {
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
func (s *Store) connect() (err error) {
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
		Scheme:   "file",
		Path:     path,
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

// Create initialises, imports or upgrades the store in one transaction under kindling.lock.
func (s *Store) Create(repo string) (created bool, imported int, err error) {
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
			if _, err := tx.Exec(planningTrialSchema); err != nil {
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
			if version < 12 {
				if _, err := tx.Exec(planningTrialSchema); err != nil {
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

func (s *Store) importLegacy(tx *sql.Tx, repo string) (int, error) {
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
		var d *issue.Document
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

// Open settles every interrupted issue together before reconciliation starts.
func (s *Store) Open(repo string) ([]int, error) {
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
			if d.Settle(row.number, nil, ledger.OutcomeAbandoned, "kindling exited before recording the attempt outcome") {
				if err := writeRow(tx, row.number, &d); err != nil {
					return fmt.Errorf("issue %d: %w", row.number, err)
				}
			}
			if d.LedgerDisplay != nil && d.LedgerDisplay.Pending && slices.ContainsFunc(d.Ledger.Attempts, func(a ledger.Attempt) bool {
				return a.Outcome == ledger.OutcomeAbandoned || a.Outcome == ledger.OutcomeStopped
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

func (s *Store) transact(step func(*sql.Tx) error) error {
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

// LockState takes the lock that makes one process the owner of a state
// directory, until the returned file is closed.
func LockState(stateDir string) (*os.File, error) {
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
