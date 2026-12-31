// Package budget paces plan allowances and reconciles per-item spend holds.
package budget

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/measures"
)

const (
	pollInterval    = time.Minute
	readingInterval = 30 * time.Minute
)

type Config struct {
	Margin float64 // percentage points, defaults to five
	Cap    func(ctx context.Context, issue int) (float64, bool, error)
	Now    func() time.Time
}

type snapshot struct {
	ready         bool
	pools         map[string]poolPace
	blocked       map[string]bool // WorkItem IDs
	level         Level
	newestReading map[string]time.Time
}

type Budget struct {
	store     *controlplane.Store
	agents    *agent.Config
	decisions *decisions.Decisions
	cfg       Config

	passMu  sync.Mutex // one pass may advance a hold at a time
	mu      sync.RWMutex
	last    snapshot
	lastAsk map[string]time.Time
}

func New(store *controlplane.Store, agents *agent.Config, gates *decisions.Decisions, cfg Config) (*Budget, error) {
	if store == nil || agents == nil || (cfg.Cap != nil && gates == nil) ||
		cfg.Margin < 0 || math.IsNaN(cfg.Margin) || math.IsInf(cfg.Margin, 0) {
		return nil, errors.New("invalid budget configuration")
	}
	if cfg.Margin == 0 {
		cfg.Margin = 5
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Budget{store: store, agents: agents, decisions: gates, cfg: cfg, lastAsk: make(map[string]time.Time)}, nil
}

// Level returns the fleet-wide step at the last pass.
func (b *Budget) Level() Level {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.last.level
}

func (b *Budget) profileState(p agent.Profile) paceState {
	name, pool, ok := b.agents.PoolFor(p.Harness)
	if !ok {
		return onPace
	}
	return b.last.pools[name].forModel(pool, b.agents.Models[p.ModelAlias()])
}

// Choose selects from the role's list starting at from. When supplied, author
// is the profile text of the attempt whose work is being judged. Keep a
// previous profile when it can still run and matches the family preference.
func (b *Budget) Choose(role string, from int, author *string, previous string) (agent.Profile, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	profiles := b.agents.ProfilesForRole(role)
	if from < 0 || from >= len(profiles) {
		return agent.Profile{}, false
	}
	family := func(profile string) string {
		p, err := agent.ParseProfile(profile)
		if err != nil {
			return ""
		}
		return b.agents.Families[b.agents.Models[p.ModelAlias()]]
	}
	if previous != "" {
		var available []string
		var prior agent.Profile
		for _, profile := range profiles[from:] {
			if b.profileState(profile) != spent {
				name := profile.String()
				available = append(available, name)
				if name == previous {
					prior = profile
				}
			}
		}
		if selected, _ := agent.SelectIndependent(available, author, previous, family); selected == previous {
			return prior, true
		}
	}
	var chosen agent.Profile
	const noCandidate = int(spent) * 2
	best := noCandidate
	for _, profile := range profiles[from:] {
		state := b.profileState(profile)
		if state == spent {
			continue
		}
		rank := int(state) * 2
		if agent.RelateFamilies(author, profile.String(), family) == agent.SameFamily {
			rank++
		}
		if rank < best {
			chosen, best = profile, rank
		}
		if rank == 0 {
			break
		}
	}
	return chosen, best < noCandidate
}

// Rates returns the configured price of the profile's model to fix at grant.
func (b *Budget) Rates(profile agent.Profile) map[string]agent.Price {
	model := b.agents.Models[profile.ModelAlias()]
	if price, ok := b.price(model); ok {
		return map[string]agent.Price{model: price}
	}
	return nil
}

// UsageRate returns the current price of an additional model. The profile's
// model was already observed at grant, even if it had no price then.
func (b *Budget) UsageRate(grant controlplane.Grant, model string) (agent.Price, bool) {
	if profile, err := agent.ParseProfile(grant.Profile); err == nil && model == b.agents.Models[profile.ModelAlias()] {
		return agent.Price{}, false
	}
	return b.price(model)
}

func (b *Budget) price(model string) (agent.Price, bool) {
	price, ok := b.agents.Prices[model]
	return price, ok
}

// Admits reports whether the last pass allows a new grant for this item and
// its profiles. A concurrent usage update takes effect at the next pass.
func (b *Budget) Admits(grant controlplane.Grant) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.last.blocked[grant.WorkItem] {
		return false
	}
	for _, issue := range grant.Charged {
		if b.last.blocked[strconv.Itoa(issue)] {
			return false
		}
	}
	profileSpent := func(raw string) bool {
		profile, err := agent.ParseProfile(raw)
		return err == nil && b.profileState(profile) == spent
	}
	rebase, _ := grant.Rebase()
	return !profileSpent(grant.Profile) && !slices.ContainsFunc(rebase.Turns, func(turn controlplane.TurnGrant) bool {
		return profileSpent(turn.Profile)
	})
}

// ReadingsDue reserves any due pools that a runner can read. The reservation
// expires even if the runner does not return a reading.
func (b *Budget) ReadingsDue(_ string, labels []string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()

	now := b.cfg.Now()
	var due []string
	for name, pool := range b.agents.Pools {
		newest, asked := b.last.newestReading[name], b.lastAsk[name]
		if !slices.Contains(labels, pool.Harness) ||
			(!newest.IsZero() && now.Sub(newest) <= readingInterval) ||
			(!asked.IsZero() && now.Sub(asked) < readingInterval) {
			continue
		}
		due = append(due, name)
		b.lastAsk[name] = now
	}
	slices.Sort(due)
	return due
}

type itemSpend struct {
	row    controlplane.Resource
	record itemRecord
	reset  int64
	total  float64
	spent  float64
	cap    float64
	atCap  bool
	capErr error
}

// Pass publishes pacing and admission before advancing the durable holds.
func (b *Budget) Pass(ctx context.Context) (time.Duration, error) {
	b.passMu.Lock()
	defer b.passMu.Unlock()

	now := b.cfg.Now()
	// Load readings before attempts so the spend snapshot cannot predate
	// any mark written by a concurrent reading.
	readings := make(map[string]poolRecord, len(b.agents.Pools))
	for name := range b.agents.Pools {
		var records poolRecord
		if _, err := b.readRecord(ctx, poolKey(name), &records); err != nil {
			return 0, err
		}
		readings[name] = records
	}
	attempts, err := b.store.Attempts(ctx)
	if err != nil {
		return 0, err
	}
	snap := snapshot{
		ready:         true,
		pools:         make(map[string]poolPace, len(b.agents.Pools)),
		blocked:       make(map[string]bool),
		newestReading: make(map[string]time.Time, len(readings)),
	}
	for name, pool := range b.agents.Pools {
		for _, record := range readings[name] {
			if reading := record.Reading; reading != nil && reading.ObservedAt.After(snap.newestReading[name]) {
				snap.newestReading[name] = reading.ObservedAt
			}
		}
		snap.pools[name] = pacePool(now, b.cfg.Margin, pool, readings[name], poolAttempts(pool, attempts))
	}
	snap.level = fleetLevel(snap.pools, b.cfg.Margin)

	items, err := b.itemSpends(ctx, attempts)
	if err != nil {
		return 0, err
	}
	for issue, item := range items {
		if item.record.Holding || item.atCap {
			snap.blocked[controlplane.IssueKey(issue).ID] = true
		}
	}
	b.mu.Lock()
	b.last = snap
	b.mu.Unlock()

	var after time.Duration
	var failures []error
	for _, issue := range slices.Sorted(maps.Keys(items)) {
		item := items[issue]
		if item.capErr != nil {
			// Preserve a recorded hold's admission block while its cap is
			// unknown, and retry before publishing any statement.
			failures = append(failures, fmt.Errorf("spend cap for #%d: %w", issue, item.capErr))
			continue
		}
		if !item.record.Holding && !item.atCap {
			continue
		}
		wait, err := b.stepHold(ctx, issue, item)
		if err != nil {
			failures = append(failures, fmt.Errorf("spend hold for #%d: %w", issue, err))
		}
		after = controlplane.Sooner(after, wait)
	}
	return after, errors.Join(failures...)
}

// itemSpends counts each issue's shares by grant order and applies any hold
// release baseline measured from the same reset.
func (b *Budget) itemSpends(ctx context.Context, attempts []controlplane.AttemptRecord) (map[int]itemSpend, error) {
	keys, err := b.store.List(ctx, controlplane.Budget)
	if err != nil {
		return nil, err
	}
	resets, err := b.store.LatestCounterResetSequences(ctx)
	if err != nil {
		return nil, err
	}
	var grants map[string]int64
	if len(resets) > 0 {
		first := slices.Min(slices.Collect(maps.Values(resets)))
		grants, err = b.store.AttemptGrantSequencesAfter(ctx, first)
		if err != nil {
			return nil, err
		}
	}
	totals := make(map[int]float64)
	for _, key := range keys {
		if number, ok := strings.CutPrefix(key.ID, itemPrefix); ok {
			issue, err := strconv.Atoi(number)
			if err != nil || issue <= 0 {
				return nil, fmt.Errorf("invalid budget item %q", key.ID)
			}
			totals[issue] = 0
		}
	}
	for _, record := range attempts {
		// The turn views share the attempt's attribution and grant.
		var share float64
		for _, view := range record.SpendRecords() {
			share += ChargedShare(view)
		}
		for _, issue := range record.Charged {
			total := totals[issue]
			if reset := resets[issue]; reset == 0 || grants[record.ID] > reset {
				total += share
			}
			// An issue with prior charges still has a cap at zero spend.
			totals[issue] = total
		}
	}

	items := make(map[int]itemSpend, len(totals))
	for issue, total := range totals {
		item := itemSpend{reset: resets[issue], total: total, spent: total}
		row, err := b.readRecord(ctx, itemKey(issue), &item.record)
		if err != nil {
			return nil, err
		}
		item.row = row
		if item.record.Reset == item.reset {
			item.spent -= item.record.Baseline
		}
		if b.cfg.Cap != nil {
			cap, ok, err := b.cfg.Cap(ctx, issue)
			item.capErr = err
			item.cap, item.atCap = cap, err == nil && ok && item.spent >= cap
		}
		items[issue] = item
	}
	return items, nil
}

// ChargedShare prices the share of an attempt billed to each charged issue.
func ChargedShare(attempt controlplane.AttemptRecord) float64 {
	if len(attempt.Charged) == 0 {
		return 0
	}
	dollars, _ := measures.Spend(attempt.Measure(), nil)
	return dollars / float64(len(attempt.Charged))
}

func itemKey(issue int) controlplane.Key {
	return controlplane.Key{Kind: controlplane.Budget, ID: itemPrefix + strconv.Itoa(issue)}
}

func (b *Budget) stepHold(ctx context.Context, issue int, item itemSpend) (time.Duration, error) {
	if b.decisions == nil {
		return 0, errors.New("spend holds require the decisions service")
	}
	key := itemKey(issue)
	record := item.record
	if !record.Holding {
		// Persist the sequence's hold before asking GitHub. A repeat uses the
		// same cause until release, when a spend baseline starts the next
		// sequence without comparing any clocks.
		record.Holding = true
		if err := b.writeRecord(ctx, key, item.row, record); err != nil {
			return 0, err
		}
		item.row.Revision++
	}
	state, after, err := b.decisions.Hold(ctx, decisions.HoldRequest{
		Number:   issue,
		Category: decisions.HoldSpend,
		Cause:    strconv.Itoa(record.Seq),
		What:     fmt.Sprintf("This item spent $%.2f against its cap of $%.2f.", item.spent, item.cap),
	})
	if err != nil || state != decisions.Released {
		return after, err
	}
	record = itemRecord{Seq: record.Seq + 1, Baseline: item.total, Reset: item.reset}
	if err := b.writeRecord(ctx, key, item.row, record); err != nil {
		return 0, err
	}
	b.mu.Lock()
	if item.cap != 0 || !item.atCap {
		delete(b.last.blocked, controlplane.IssueKey(issue).ID)
	}
	b.mu.Unlock()
	return 0, nil
}

// Run reconciles on store changes, hold requeues and the minute clock.
func (b *Budget) Run(ctx context.Context) {
	wake := make(chan struct{}, 1)
	unsubscribe := b.store.Subscribe(func(key controlplane.Key) {
		if key.Kind == controlplane.Attempt || key.Kind == controlplane.Budget {
			select {
			case wake <- struct{}{}:
			default:
			}
		}
	})
	defer unsubscribe()

	timer := time.NewTimer(pollInterval)
	defer timer.Stop()
	var backoff time.Duration
	for ctx.Err() == nil {
		after, err := b.Pass(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Error("reconcile budget", "error", err)
			backoff = min(pollInterval, max(time.Second, 2*backoff))
			// Deliberate duplication: controlplane/branches.go pushBackoff and
			// the loops in runner/runner.go and internal/issuegraph/graphql.go
			// also back off with jitter. Share the policy when the callers need
			// the same cap and stopping rule.
			after = backoff - time.Duration(rand.Int64N(int64(backoff/5)))
		} else {
			backoff = 0
		}
		if after <= 0 {
			after = pollInterval
		}
		timer.Reset(min(after, pollInterval))
		changes := wake
		if backoff > 0 {
			changes = nil // writes must not spin a failed pass
		}
		select {
		case <-ctx.Done():
			return
		case <-changes:
		case <-timer.C:
		}
	}
}
