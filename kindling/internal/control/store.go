package control

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const storeVersion = 1

type storeManifest struct {
	Repository string `json:"repository"`
	Version    int    `json:"version"`
}

type issueStore struct {
	dir       string
	locks     sync.Map // issue number to mutex
	published sync.Map // published GitHub comment IDs, including displays owned by another issue
}

type issueDocument struct {
	Push               *pendingPush                   `json:"push,omitempty"`
	Running            []Attempt                      `json:"running,omitempty"`
	Ledger             Ledger                         `json:"ledger"`
	LedgerDisplay      *display                       `json:"ledger_display,omitempty"`
	Plans              []displayRecord[Plan]          `json:"plans,omitempty"`
	Drafts             []displayRecord[attemptDrafts] `json:"drafts,omitempty"`
	Statements         []displayRecord[Statement]     `json:"statements,omitempty"`
	PullRequests       map[int]pullRequestRecords     `json:"pull_requests,omitempty"`
	Blocked            *display                       `json:"blocked,omitempty"`
	Closing            *display                       `json:"closing,omitempty"`
	MovedRequirements  *Closing                       `json:"moved_requirements,omitempty"`
	ClosureAssessments []displayRecord[closureResult] `json:"closure_assessments,omitempty"`
	Duplicates         []display                      `json:"duplicates,omitempty"`
	Filed              map[int]map[string]int         `json:"filed,omitempty"`
}

// The ledger is append-only. The pending push owns this half-open span and
// identifies the row that carries the head sent to GitHub.
type pendingPush struct {
	Start   int    `json:"start"`
	End     int    `json:"end"`
	Attempt int    `json:"attempt"`
	Outcome string `json:"outcome"`
}

type pullRequestRecords struct {
	Reviews        []displayRecord[Review]    `json:"reviews,omitempty"`
	MergeRequests  []displayRecord[ready]     `json:"merge_requests,omitempty"`
	ReplanClosures []displayRecord[time.Time] `json:"replan_closures,omitempty"`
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
	for _, single := range []*display{d.LedgerDisplay, d.Blocked, d.Closing} {
		if single != nil {
			visit(single)
		}
	}
	eachDisplay(d.Plans, visit)
	eachDisplay(d.Drafts, visit)
	eachDisplay(d.Statements, visit)
	eachDisplay(d.ClosureAssessments, visit)
	for _, pr := range d.PullRequests {
		eachDisplay(pr.Reviews, visit)
		eachDisplay(pr.MergeRequests, visit)
		eachDisplay(pr.ReplanClosures, visit)
	}
	for i := range d.Duplicates {
		visit(&d.Duplicates[i])
	}
}

func newIssueStore(stateDir string) *issueStore {
	return &issueStore{dir: filepath.Join(stateDir, "store")}
}

func (s *issueStore) manifestPath() string { return filepath.Join(s.dir, "store.json") }
func (s *issueStore) issuesPath() string   { return filepath.Join(s.dir, "issues") }

// create makes the store if it has no manifest, and reports whether it did. The
// caller holds the state lock. Issue documents already there are kept, and the
// manifest is written last, so an interrupted creation is repeated.
func (s *issueStore) create(repo string) (bool, error) {
	path := s.manifestPath()
	if _, err := os.Lstat(path); err == nil {
		return false, nil
	} else if !os.IsNotExist(err) {
		return false, err
	}
	if err := os.MkdirAll(s.issuesPath(), 0o700); err != nil {
		return false, err
	}
	for _, dir := range []string{s.dir, filepath.Dir(s.dir)} {
		if err := syncDirectory(dir); err != nil {
			return false, fmt.Errorf("sync %s: %w", dir, err)
		}
	}
	if err := writeStoreJSON(path, storeManifest{Repository: repo, Version: storeVersion}); err != nil {
		return false, err
	}
	return true, nil
}

// open walks every document while kindling.lock excludes other processes.
func (s *issueStore) open(repo string) ([]int, error) {
	var manifest storeManifest
	if err := readStoreJSON(s.manifestPath(), &manifest); err != nil {
		return nil, err
	}
	if manifest.Repository != repo || manifest.Version != storeVersion {
		return nil, fmt.Errorf("%s: repository %q and format %d, expected %q and %d", s.manifestPath(), manifest.Repository, manifest.Version, repo, storeVersion)
	}
	entries, err := os.ReadDir(s.issuesPath())
	if err != nil {
		return nil, err
	}
	var pending []int
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".json")
		n, err := strconv.Atoi(name)
		if !ok || err != nil || n <= 0 || strconv.Itoa(n) != name {
			continue
		}
		d, err := s.settleRunning(n, nil, outcomeAbandoned, "kindling exited before recording the attempt outcome")
		if err != nil {
			return nil, err
		}
		d.displays(s.index)
		if d.LedgerDisplay != nil && d.LedgerDisplay.Pending && slices.ContainsFunc(d.Ledger.Attempts, func(a Attempt) bool {
			return a.Outcome == outcomeAbandoned || a.Outcome == outcomeStopped
		}) {
			pending = append(pending, n)
		}
	}
	return pending, nil
}

// saveRunning replaces the checkpoint with the same attempt identity, so
// later harness turns update the same entry even after a reload.
func (s *issueStore) saveRunning(n int, a Attempt) error {
	a.Outcome, a.Detail = "", ""
	return s.edit(n, func(d *issueDocument) {
		i := slices.IndexFunc(d.Running, func(prior Attempt) bool { return prior.Started.Equal(a.Started) })
		if i < 0 {
			d.Running = append(d.Running, a)
		} else {
			d.Running[i] = a
		}
	})
}

// completeAttempt moves the running row and stages the ledger in one write.
// A repeat finds the terminal identity or the same triage's credits.
func (s *issueStore) completeAttempt(n int, a Attempt) (bool, error) {
	defer s.lock(n)()
	d, err := s.read(n)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(d.Ledger.Attempts, func(prior Attempt) bool {
		return !a.Started.IsZero() && prior.Started.Equal(a.Started) ||
			a.Replan != nil && prior.Replan != nil && prior.Replan.TriageStarted.Equal(a.Replan.TriageStarted)
	}) {
		return false, nil
	}
	d.removeRunning(a.Started)
	d.Ledger.Attempts = append(d.Ledger.Attempts, a)
	d.showLedger(n)
	return true, s.save(n, &d)
}

func (d *issueDocument) removeRunning(started time.Time) {
	d.Running = slices.DeleteFunc(d.Running, func(a Attempt) bool { return a.Started.Equal(started) })
}

// Only the departing job or the process opening the store can settle these
// rows. Startup passes nil to settle every identity. The replacement removes
// settled entries from the running slice, so a repeat does nothing.
func (s *issueStore) settleRunning(n int, owned []time.Time, outcome, detail string) (issueDocument, error) {
	defer s.lock(n)()
	d, err := s.read(n)
	if err != nil || len(d.Running) == 0 {
		return d, err
	}
	remaining := d.Running[:0]
	for _, a := range d.Running {
		if owned != nil && !slices.ContainsFunc(owned, a.Started.Equal) {
			remaining = append(remaining, a)
			continue
		}
		a.Outcome, a.Detail = outcome, detail
		if outcome == outcomeAbandoned {
			a.Cost, a.Usage, a.OtherModels = 0, nil, nil
			a.Session, a.SessionUsage = "", nil
		}
		d.Ledger.Attempts = append(d.Ledger.Attempts, a)
	}
	if len(remaining) == len(d.Running) {
		return d, nil
	}
	d.Running = remaining
	d.showLedger(n)
	return d, s.save(n, &d)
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

func (s *issueStore) issuePath(n int) string {
	return filepath.Join(s.issuesPath(), strconv.Itoa(n)+".json")
}

func (s *issueStore) load(n int) (issueDocument, error) {
	defer s.lock(n)()
	return s.read(n)
}

// read is called with the issue lock held.
func (s *issueStore) read(n int) (issueDocument, error) {
	var d *issueDocument
	path := s.issuePath(n)
	if err := readStoreJSON(path, &d); err != nil {
		if os.IsNotExist(err) {
			return issueDocument{}, nil
		}
		return issueDocument{}, err
	}
	if d == nil {
		return issueDocument{}, fmt.Errorf("%s: expected an issue document", path)
	}
	return *d, nil
}

func (s *issueStore) edit(n int, edit func(*issueDocument)) error {
	defer s.lock(n)()
	d, err := s.read(n)
	if err != nil {
		return err
	}
	edit(&d)
	return s.save(n, &d)
}

func (s *issueStore) save(n int, d *issueDocument) error {
	if err := writeStoreJSON(s.issuePath(n), d); err != nil {
		return err
	}
	d.displays(s.index)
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

// Each replacement is durable before the next side effect. A retry reads the
// whole old or new document, and temporary files are outside the issue namespace.
func writeStoreJSON(path string, v any) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("write %s: %w", path, err)
		}
	}()
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".write-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if err := json.NewEncoder(f).Encode(v); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	return syncDirectory(dir)
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

func lockState(stateDir string) (*os.File, error) {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(stateDir, "kindling.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("another kindling holds %s: %w", f.Name(), err)
	}
	return f, nil
}
