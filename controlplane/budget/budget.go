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
	"github.com/katl-dev/orchestrator/issues"
)

const (
	pollInterval    = time.Minute
	readingInterval = 30 * time.Minute
)

type Config struct {
	Margin     float64 // percentage points, defaults to five
	SpendTerms func(ctx context.Context, issue int) (controlplane.SpendTerms, error)
	Now        func() time.Time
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
	if store == nil || agents == nil || (cfg.SpendTerms != nil && gates == nil) ||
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

// Admits provides the last pass's scheduling filter. The grant transaction
// checks current issue spend, while pool pacing uses the published snapshot.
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

	terms, unavailable, err := b.spendTerms(ctx, attempts)
	if err != nil {
		return 0, err
	}
	items, err := b.store.AssessIssueSpend(ctx, terms)
	if err != nil {
		return 0, err
	}
	for issue, item := range items {
		if item.SpendHeld() || item.Outcome == issues.AtCap {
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
		if err := unavailable[issue]; err != nil {
			failures = append(failures, fmt.Errorf("spend terms for #%d: %w", issue, err))
			continue
		}
		if !item.SpendHeld() && item.Outcome != issues.AtCap {
			continue
		}
		wait, err := b.stepHold(ctx, issue, terms[issue])
		if err != nil {
			failures = append(failures, fmt.Errorf("spend hold for #%d: %w", issue, err))
		}
		after = controlplane.Sooner(after, wait)
	}
	return after, errors.Join(failures...)
}

func (b *Budget) spendTerms(ctx context.Context, attempts []controlplane.AttemptRecord) (map[int]controlplane.SpendTerms, map[int]error, error) {
	terms := make(map[int]controlplane.SpendTerms)
	for _, record := range attempts {
		for _, issue := range record.Charged {
			terms[issue] = controlplane.SpendTerms{}
		}
	}
	keys, err := b.store.List(ctx, controlplane.Budget)
	if err != nil {
		return nil, nil, err
	}
	for _, key := range keys {
		if number, ok := strings.CutPrefix(key.ID, controlplane.SpendHoldPrefix); ok {
			issue, err := strconv.Atoi(number)
			if err != nil || issue <= 0 {
				return nil, nil, fmt.Errorf("invalid budget item %q", key.ID)
			}
			terms[issue] = controlplane.SpendTerms{}
		}
	}
	if b.cfg.SpendTerms == nil {
		return terms, nil, nil
	}
	// A zero cap can require a hold even if no grant exists yet.
	items, err := b.store.ListWorkItems(ctx, 0, -1)
	if err != nil {
		return nil, nil, err
	}
	for _, item := range items {
		terms[item.Issue] = controlplane.SpendTerms{}
	}
	unavailable := make(map[int]error)
	for issue := range terms {
		limit, err := b.cfg.SpendTerms(ctx, issue)
		if err != nil {
			unavailable[issue] = err
			continue
		}
		terms[issue] = limit
	}
	return terms, unavailable, nil
}

func (b *Budget) stepHold(ctx context.Context, issue int, terms controlplane.SpendTerms) (time.Duration, error) {
	if b.decisions == nil {
		return 0, errors.New("spend holds require the decisions service")
	}
	item, hold, err := b.store.StartSpendHold(ctx, issue, terms)
	if err != nil || !hold.Holding {
		return 0, err
	}
	state, after, err := b.decisions.Hold(ctx, decisions.HoldRequest{
		Number:   issue,
		Category: decisions.HoldSpend,
		Cause:    strconv.Itoa(hold.Seq),
		What:     fmt.Sprintf("This item spent $%.2f against its cap of $%.2f.", item.Dollars, terms.Cap),
	})
	if err != nil || state != decisions.Released {
		return after, err
	}
	key := controlplane.SpendHoldKey(issue)
	var record controlplane.SpendHold
	row, err := b.readRecord(ctx, key, &record)
	if err != nil || record != hold {
		return after, err
	}
	// The released Decision event starts the next allowance. The sequence
	// only identifies publication and advances once per released spend hold.
	record = controlplane.SpendHold{Seq: hold.Seq + 1}
	if err := b.writeRecord(ctx, key, row, record); err != nil {
		return 0, err
	}
	b.mu.Lock()
	if !terms.HasCap || terms.Cap > 0 {
		delete(b.last.blocked, controlplane.IssueKey(issue).ID)
	}
	b.mu.Unlock()
	return after, nil
}

// Run reconciles on store changes, hold requeues and the minute clock.
func (b *Budget) Run(ctx context.Context) {
	wake := make(chan struct{}, 1)
	unsubscribe := b.store.Subscribe(func(key controlplane.Key) {
		if key.Kind == controlplane.Attempt || key.Kind == controlplane.Budget ||
			key.Kind == controlplane.WorkItem || key == controlplane.ScopeKey ||
			key.Kind == controlplane.Decision && strings.HasPrefix(key.ID, controlplane.HoldPrefix) {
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
