package github

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"sort"
	"sync"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/target"
)

const (
	fullInterval        = time.Hour
	incrementalInterval = time.Minute
)

var ErrNotFound = errors.New("GitHub item not found")

// Actor identifies a GitHub account. A zero ID means identity is unknown.
type Actor struct {
	ID  int64
	Bot bool
}

// Attribution records a GitHub timeline event or body edit. A zero time means
// no event was found. An event with a deleted actor still carries its time.
type Attribution struct {
	ID    string
	Actor Actor
	At    time.Time
	// Edited is set when GitHub records an edit, even one whose actor or time
	// it did not give. A zero Actor and At with Edited false is no edit.
	Edited bool
}

// BodyHistory identifies the latest body edit's position and predecessor.
// The count excludes the creation entry.
type BodyHistory struct {
	Count      int
	PreviousID string
}

type Milestone struct {
	Number int
	Title  string
	State  string    // Only the REST milestone lists populate the state.
	Due    time.Time `json:"due_on"` // Only the REST milestone lists populate the due date.
}

type IssueRef = issues.IssueRef

type Issue struct {
	Number                                int
	State, StateReason, Title, Body, Type string
	Milestone                             Milestone
	Assignees                             []Actor
	Labels                                map[string]Attribution
	FieldValues                           map[string]string
	BlockedBy, SubIssues                  []IssueRef
	LastSubIssueRemoval                   string // Latest removal event ID on a direct issue read.
	Parent                                IssueRef
	CreatedAt, UpdatedAt, ClosedAt        time.Time
	Author                                Actor
	TitleEdit, BodyEdit                   Attribution
	BodyHistory                           *BodyHistory
}

type PR struct {
	Number                  int
	BaseRef, BaseOID        string
	HeadRef, HeadOID, State string
	Title, Body             string
	Author                  Actor
	Merged                  bool
	IsCrossRepository       bool
	MergeOID                string
	MergedAt, UpdatedAt     time.Time
	Labels                  []string
}

type cached[T any] struct {
	value          T
	present, stale bool
	version        uint64
}

// Cache keeps snapshots for one repository. Returned snapshots are read-only.
type Cache struct {
	client              *Client
	requeue             func(int)
	beforeResyncPublish func()
	resynced            func()
	recordTarget        func(data []byte, commit string) error

	mu                  sync.RWMutex
	version             uint64
	issues              map[int]cached[Issue]
	prs                 map[int]cached[PR]
	issueWater, prWater time.Time
	issueFields         []issues.SingleSelectField
	resyncedOnce        bool

	resyncMu sync.Mutex
}

func NewCache(client *Client, requeue func(int), recordTarget func(data []byte, commit string) error) *Cache {
	if requeue == nil {
		requeue = func(int) {}
	}
	return &Cache{
		client:       client,
		requeue:      requeue,
		recordTarget: recordTarget,
		issues:       make(map[int]cached[Issue]),
		prs:          make(map[int]cached[PR]),
	}
}

// OnResync registers callbacks for successful resyncs. beforePublish runs
// under the cache lock and must not call back into the cache. notify runs
// after the complete snapshot becomes readable.
func (c *Cache) OnResync(beforePublish, notify func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.beforeResyncPublish, c.resynced = beforePublish, notify
}

func (c *Cache) invalidateIssues(numbers []int) {
	c.mu.Lock()
	invalidate(c, c.issues, numbers)
	c.mu.Unlock()
	for _, n := range numbers {
		c.requeue(n)
	}
}

// InvalidateIssue requests a new observation after a write or a fresh read
// supersedes a cached issue. The next cache read refreshes it.
func (c *Cache) InvalidateIssue(n int) { c.invalidateIssues([]int{n}) }

func (c *Cache) invalidatePRs(numbers []int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	invalidate(c, c.prs, numbers)
}

func (c *Cache) invalidateOpenPRs() {
	c.mu.Lock()
	defer c.mu.Unlock()
	// A merge_group webhook gives the synthetic ref and SHA, without its
	// membership. Invalidate open snapshots without requesting that ref.
	for n, entry := range c.prs {
		if !entry.present || entry.value.State == "OPEN" {
			invalidate(c, c.prs, []int{n})
		}
	}
}

func invalidate[T any](c *Cache, entries map[int]cached[T], numbers []int) {
	for _, n := range numbers {
		entry := entries[n]
		c.version++
		entry.version, entry.stale = c.version, true
		entries[n] = entry
	}
}

func (c *Cache) Issue(ctx context.Context, n int) (Issue, error) {
	return readCached(c, c.issues, n, func() (Issue, error) { return c.fetchIssue(ctx, n) })
}

// KnownIssue reads a snapshot already tracked by the cache or invalidated by
// a webhook. Absence from the cache returns ErrNotFound without a GitHub read.
// A resync can discover an open issue even if its closed snapshot was evicted.
func (c *Cache) KnownIssue(ctx context.Context, n int) (Issue, error) {
	c.mu.RLock()
	entry := c.issues[n]
	c.mu.RUnlock()
	if entry.stale {
		return c.Issue(ctx, n)
	}
	if !entry.present {
		return Issue{}, ErrNotFound
	}
	return entry.value, nil
}

func (c *Cache) fetchIssue(ctx context.Context, n int) (Issue, error) {
	data, err := graphQuery[struct{ Issue *graphIssue }](ctx, c.client, issueQuery, map[string]any{"number": n}, optionalIssueEditHistory)
	if err != nil {
		return Issue{}, err
	}
	if data.Issue == nil {
		return Issue{}, ErrNotFound
	}
	return c.client.issueSnapshot(ctx, *data.Issue)
}

func (c *Cache) PR(ctx context.Context, n int) (PR, error) {
	return readCached(c, c.prs, n, func() (PR, error) { return c.fetchPR(ctx, n) })
}

func (c *Cache) fetchPR(ctx context.Context, n int) (PR, error) {
	data, err := graphQuery[struct{ PullRequest *graphPR }](ctx, c.client, prQuery, map[string]any{"number": n})
	if err != nil {
		return PR{}, err
	}
	if data.PullRequest == nil {
		return PR{}, ErrNotFound
	}
	return data.PullRequest.snapshot(), nil
}

func readCached[T any](c *Cache, entries map[int]cached[T], n int, fetch func() (T, error)) (T, error) {
	c.mu.RLock()
	entry := entries[n]
	c.mu.RUnlock()
	if entry.present && !entry.stale {
		return entry.value, nil
	}
	value, err := fetch()
	if err != nil && !errors.Is(err, ErrNotFound) {
		return value, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	// A fetch can race with a webhook or resync. Preserve their observations
	// so that a webhook received during the request still forces a read.
	if entries[n].version == entry.version {
		c.version++
		entries[n] = cached[T]{value: value, present: err == nil, version: c.version}
	}
	return value, err
}

func (c *Cache) OpenIssues() []Issue {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var result []Issue
	for _, entry := range c.issues {
		if entry.present && entry.value.State == "OPEN" {
			result = append(result, entry.value)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Number < result[j].Number })
	return result
}

// HasResynced reports whether a complete repository scan has been published.
func (c *Cache) HasResynced() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.resyncedOnce
}

// IssueFields returns the last complete list of single-select fields and
// reports whether a list has been read. An empty list can be a complete read.
func (c *Cache) IssueFields() ([]issues.SingleSelectField, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.issueFields, c.issueFields != nil
}

func (c *Cache) OpenPRs() []PR {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var result []PR
	for _, entry := range c.prs {
		if entry.present && entry.value.State == "OPEN" {
			result = append(result, entry.value)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Number < result[j].Number })
	return result
}

// Run resyncs immediately, then until ctx is canceled. It waits for GitHub
// independently of the controller and webhook workers.
func (c *Cache) Run(ctx context.Context, log *slog.Logger) {
	var nextFull time.Time
	for ctx.Err() == nil {
		start := time.Now()
		full := !start.Before(nextFull)
		resyncErr := c.resync(ctx, full)
		if ctx.Err() != nil {
			return
		}
		if resyncErr != nil {
			log.Warn("resync GitHub repository", "error", resyncErr)
		} else if full {
			nextFull = start.Add(fullInterval)
		}
		targetErr := c.resyncTarget(ctx, log)
		if targetErr != nil && ctx.Err() == nil {
			log.Warn("read target configuration", "error", targetErr)
		}
		next := start.Add(incrementalInterval)
		if nextFull.After(start) && nextFull.Before(next) {
			next = nextFull
		}
		for _, err := range []error{resyncErr, targetErr} {
			var limit *rateLimitError
			if errors.As(err, &limit) && limit.until.After(next) {
				next = limit.until
			}
		}
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *Cache) resyncTarget(ctx context.Context, log *slog.Logger) error {
	fieldsFailed := false
	data, err := graphQuery[struct {
		IssueFields      json.RawMessage
		DefaultBranchRef *struct {
			Target struct {
				OID  string
				File struct {
					Object *struct {
						Text                  *string
						IsBinary, IsTruncated bool
					}
				}
			}
		}
	}](ctx, c.client, targetConfigQuery, map[string]any{"path": target.ConfigPath}, func(failure graphFailure) bool {
		path := failure.Path
		if len(path) >= 2 && path[0] == "repository" && path[1] == "issueFields" {
			fieldsFailed = true
			return true
		}
		return false
	})
	if err != nil {
		return err
	}
	// Field errors and null connections leave the last complete list intact.
	// Decode separately so a malformed field cannot discard the config read.
	if !fieldsFailed {
		fields, err := decodeIssueFields(data.IssueFields)
		if err != nil {
			log.Warn("read repository issue fields", "error", err)
		} else if fields != nil {
			c.mu.Lock()
			c.issueFields = fields
			c.mu.Unlock()
		}
	}
	if c.recordTarget == nil {
		return nil
	}
	if data.DefaultBranchRef == nil || data.DefaultBranchRef.Target.OID == "" {
		return errors.New("GitHub default branch has no head commit")
	}
	head := data.DefaultBranchRef.Target
	blob := head.File.Object
	var contents []byte
	var reason string
	switch {
	case blob == nil:
		reason = "file is missing"
	case blob.IsBinary:
		reason = "file is binary"
	case blob.IsTruncated:
		reason = "file is truncated"
	case blob.Text == nil:
		reason = "file has no blob text"
	default:
		contents = []byte(*blob.Text)
	}
	// RecordTarget leaves the same state when repeated with the same bytes and commit.
	if err := c.recordTarget(contents, head.OID); err != nil {
		log.Warn("reject target configuration", "commit", head.OID, "reason", reason, "error", err)
	}
	return nil
}

func (c *Cache) resync(ctx context.Context, full bool) error {
	c.resyncMu.Lock()
	defer c.resyncMu.Unlock()
	c.mu.RLock()
	version, issueWater, prWater := c.version, c.issueWater, c.prWater
	c.mu.RUnlock()

	issueStates, prStates := []string{"OPEN"}, []string{"OPEN"}
	if !full {
		issueStates = append(issueStates, "CLOSED")
		prStates = append(prStates, "CLOSED", "MERGED")
	}
	issues := make(map[int]Issue)
	issueHigh, err := c.client.scanIssues(ctx, full, issueWater, issueStates, func(node graphIssue) error {
		issue, err := c.client.issueSnapshot(ctx, node)
		if err == nil {
			issues[node.Number] = issue
		}
		return err
	})
	if err != nil {
		return err
	}

	prs := make(map[int]PR)
	prHigh, err := c.client.scanPRs(ctx, full, prWater, prStates, func(pr PR) {
		prs[pr.Number] = pr
	})
	if err != nil {
		return err
	}

	// Publish a pass only once both collections have finished. Failed pages
	// never advance the watermarks or drop entries on a partial full scan.
	c.mu.Lock()
	if c.beforeResyncPublish != nil {
		c.beforeResyncPublish()
	}
	c.version++
	changed := merge(c.issues, issues, full, version, c.version, nil)
	// The full pass reads only open PRs, so it cannot account for closed
	// or merged PRs. The incremental pass keeps those snapshots fresh.
	merge(c.prs, prs, full, version, c.version, func(pr PR) bool {
		return pr.State != "OPEN"
	})
	c.issueWater = issueHigh
	// A full pass covers only open PRs and could skip unseen terminal updates
	// if it advanced the watermark used by the next incremental pass.
	if !full || prWater.IsZero() {
		c.prWater = prHigh
	}
	c.resyncedOnce = true
	notify := c.resynced
	c.mu.Unlock()
	for _, n := range changed {
		c.requeue(n)
	}
	if notify != nil {
		notify()
	}
	return nil
}

func scan[T any](ctx context.Context, full bool, water time.Time,
	page func(*string) (connection[T], error), updated func(T) time.Time, visit func(T) error,
) (time.Time, error) {
	high := water
	var after *string
	for {
		if err := ctx.Err(); err != nil {
			return water, err
		}
		items, err := page(after)
		if err != nil {
			return water, err
		}
		for _, node := range items.Nodes {
			stamp := updated(node)
			if !full && !stamp.After(water) {
				return high, nil
			}
			if stamp.After(high) {
				high = stamp
			}
			if err := visit(node); err != nil {
				return water, err
			}
		}
		if !items.PageInfo.HasNextPage {
			return high, nil
		}
		next := items.PageInfo.EndCursor
		if next == "" || (after != nil && *after == next) {
			return water, errors.New("GitHub collection cursor did not advance")
		}
		after = &next
	}
}

func merge[T any](entries map[int]cached[T], snapshots map[int]T, full bool, start, version uint64, retain func(T) bool) []int {
	var changed []int
	for n, value := range snapshots {
		old := entries[n]
		if old.version > start {
			continue
		}
		if !old.present || !reflect.DeepEqual(old.value, value) {
			changed = append(changed, n)
		}
		entries[n] = cached[T]{value: value, present: true, version: version}
	}
	if full {
		for n, old := range entries {
			if _, seen := snapshots[n]; !seen && old.version <= start {
				if retain != nil && old.present && retain(old.value) {
					continue
				}
				delete(entries, n)
				if old.present {
					changed = append(changed, n)
				}
			}
		}
	}
	return changed
}

// RefreshIssue reads the issue from GitHub now, whatever the cache holds. A
// caller that decides from an issue's authorship or edits uses it, because a
// webhook for an edit can arrive after the decision. The read is the caller's
// alone: the cache keeps the snapshot it holds, so the next resync still sees
// the change against it and requeues the issue, which recovers a webhook that
// was missed.
func (c *Cache) RefreshIssue(ctx context.Context, n int) (Issue, error) {
	return c.fetchIssue(ctx, n)
}

// RefreshPR is RefreshIssue for a pull request.
func (c *Cache) RefreshPR(ctx context.Context, n int) (PR, error) {
	return c.fetchPR(ctx, n)
}
