package budget

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/internal/holdtest"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/roles"
)

func testStore(t *testing.T) *controlplane.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "seter.db")
	if _, err := controlplane.Init(t.Context(), path, "o/r", false); err != nil {
		t.Fatal(err)
	}
	store, err := controlplane.Open(t.Context(), path, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.RecordTarget([]byte("[commands]\ncheck = [\"check\"]\ntimeout = \"1m\"\n[priority]\nfield = \"Priority\"\noptions = [\"p0\"]\n[labels]\ndesign = [\"design\"]\nspike = [\"spike\"]\nbug = [\"bug\"]\narea_prefix = \"area/\"\n"), "config"); err != nil {
		t.Fatal(err)
	}
	return store
}

func testBudget(t *testing.T, store *controlplane.Store, cfg *agent.Config, gates *decisions.Decisions, config Config) *Budget {
	t.Helper()
	b, err := New(store, cfg, gates, config)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func pass(t *testing.T, b *Budget) {
	t.Helper()
	if _, err := b.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func testGrant(item, profile string, charged ...int) controlplane.Grant {
	return controlplane.Grant{
		WorkItem: item,
		Role:     "implementer",
		Profile:  profile,
		Runner:   "runner",
		Charged:  charged,
		Rates:    map[string]agent.Price{fable: {Input: 2}, sonnet: {Input: 1}, astra: {Input: 1}},
	}
}

func demand(t *testing.T, leases *controlplane.Leases, grant controlplane.Grant) {
	t.Helper()
	if err := leases.Want(controlplane.Job{Grant: grant}); err != nil {
		t.Fatal(err)
	}
}

func syncRunner(t *testing.T, leases *controlplane.Leases) []controlplane.LeaseGrant {
	t.Helper()
	answer, err := leases.Sync(t.Context(), "runner", controlplane.SyncReport{Labels: []string{"claude", "codex"}})
	if err != nil {
		t.Fatal(err)
	}
	return answer.Granted
}

func assertGrant(t *testing.T, leases *controlplane.Leases, item string) controlplane.LeaseGrant {
	t.Helper()
	grants := syncRunner(t, leases)
	if len(grants) != 1 || grants[0].WorkItem != item {
		t.Fatalf("grants = %+v, want only item %s", grants, item)
	}
	return grants[0]
}

func grantAttempt(t *testing.T, store *controlplane.Store, grant controlplane.Grant) controlplane.AttemptRecord {
	t.Helper()
	record, err := store.GrantAttempt(t.Context(), grant)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func upload(t *testing.T, leases *controlplane.Leases, id string, generation, sequence int64, usage map[string]agent.Tokens) {
	t.Helper()
	got, err := leases.RecordUsage(t.Context(), "runner", id, generation, controlplane.UsageSnapshot{Sequence: sequence, Usage: usage})
	if err != nil || got != sequence {
		t.Fatalf("upload usage = %d, %v, want %d", got, err, sequence)
	}
}

func report(t *testing.T, b *Budget, name string, at time.Time, rows ...agent.LimitRow) {
	t.Helper()
	if err := b.RecordReading(t.Context(), name, at, agent.PlanUsage{Limits: rows}); err != nil {
		t.Fatal(err)
	}
}

// A zero share must survive even when the limit has no calibration. A limit
// without a reading or calibration must have an unknown share.
func TestPacing(t *testing.T) {
	now := weekStart.Add(time.Hour)
	cfg := agentConfig(t)
	b := testBudget(t, testStore(t), cfg, nil, Config{Now: func() time.Time { return now }})
	if _, ready := b.Pacing(); ready {
		t.Fatal("pacing is ready before the first pass")
	}

	reset := now.Add(3 * time.Hour)
	report(t, b, "claude", now, agent.LimitRow{Window: agent.WindowSession, Used: 0, ResetsAt: reset})
	pass(t, b)
	view, ready := b.Pacing()
	if !ready || len(view.Pools) != 2 || view.Pools[0].Name != "claude" || view.Pools[1].Name != "codex" {
		t.Fatalf("pacing = %+v, ready %t, want both pools in name order", view, ready)
	}
	claude, codex := view.Pools[0].Limits, view.Pools[1].Limits
	if len(claude) != 3 || len(codex) != 2 {
		t.Fatalf("pacing limits = %+v", view.Pools)
	}
	if got := claude[2]; got.Window != "session" || got.Paced || !got.UsedKnown || got.Used != 0 ||
		!got.Uncalibrated || got.ResetSource != "reading" || !got.Reset.Equal(reset) {
		t.Errorf("fresh zero reading = %+v", got)
	}
	if got := codex[1]; got.UsedKnown || !got.Uncalibrated || got.State != "on pace" || got.ResetSource != ResetAnchor {
		t.Errorf("limit without known share = %+v", got)
	}
	if got := claude[1]; got.Window != "weekly" || got.Scope != "Fable" || !got.Paced || !got.UsedKnown ||
		got.Uncalibrated || !got.Reset.Equal(weekStart.Add(168*time.Hour)) || got.ResetSource != ResetAnchor {
		t.Errorf("calibrated limit on its anchor = %+v", got)
	}

	now = now.Add(time.Minute)
	report(t, b, "claude", now, agent.LimitRow{Window: agent.WindowSession, Used: 95, ResetsAt: reset})
	pass(t, b)
	updated, _ := b.Pacing()
	if got := updated.Pools[0].Limits[2]; got.Used != 95 || got.State != "spent" {
		t.Errorf("next reading = %+v", got)
	}
	if got := view.Pools[0].Limits[2]; got.Used != 0 || got.State != "on pace" {
		t.Errorf("retained view changed after another pass: %+v", got)
	}
}

// Reject pricing the profile's model for the first time after its grant.
func TestUsageRateExcludesProfileModel(t *testing.T) {
	cfg := agentConfig(t)
	cfg.Prices = map[string]agent.Price{sonnet: {Input: 2}}
	b := testBudget(t, testStore(t), cfg, nil, Config{})
	profile, err := agent.ParseProfile("claude/fable/medium")
	if err != nil {
		t.Fatal(err)
	}
	grant := controlplane.Grant{Profile: profile.String(), Rates: b.Rates(profile)}
	if len(grant.Rates) != 0 {
		t.Fatalf("unpriced profile got grant rates: %v", grant.Rates)
	}
	cfg.Prices[fable] = agent.Price{Input: 1}
	if price, ok := b.UsageRate(grant, fable); ok {
		t.Fatalf("unpriced profile got a late rate: %v", price)
	}
	if price, ok := b.UsageRate(grant, sonnet); !ok || price != cfg.Prices[sonnet] {
		t.Fatalf("additional model rate = (%v, %v), want (%v, true)", price, ok, cfg.Prices[sonnet])
	}
	if price, ok := b.UsageRate(grant, "unknown"); ok {
		t.Fatalf("unknown model got a rate: %v", price)
	}
}

func TestReadingPricesUsageSinceMark(t *testing.T) {
	// Reject marks that omit running usage or include other pools/models,
	// repeated or late readings that move the mark, and stale reset data.
	store, cfg := testStore(t), agentConfig(t)
	now := weekStart.Add(24 * time.Hour)
	b := testBudget(t, store, cfg, nil, Config{Now: func() time.Time { return now }})
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	fableWork := grantAttempt(t, store, testGrant("1", "claude/fable/medium"))
	otherWork := grantAttempt(t, store, testGrant("2", "codex/astra/high"))
	upload(t, leases, fableWork.ID, fableWork.Generation, 1, map[string]agent.Tokens{
		fable:  {Input: 1_000_000},
		sonnet: {Input: 3_000_000},
	})
	upload(t, leases, otherWork.ID, otherWork.Generation, 1, map[string]agent.Tokens{astra: {Input: 9_000_000}})

	reset := weekStart.Add(164 * time.Hour)
	observed := now
	rows := []agent.LimitRow{
		{Window: "weekly", Used: 20, ResetsAt: reset},
		{Window: "weekly", Scope: "fable", Used: 90, ResetsAt: reset},
		{Window: "weekly", Scope: "Fable", Used: 30, ResetsAt: reset},
		{Window: "session", Used: 80}, // Vendors may omit a reset.
	}
	if err := b.RecordCalibration(t.Context(), "claude", "weekly", "", 10); err != nil {
		t.Fatal(err)
	}
	report(t, b, "claude", observed, rows...)
	upload(t, leases, fableWork.ID, fableWork.Generation, 2, map[string]agent.Tokens{
		fable:  {Input: 2_000_000},
		sonnet: {Input: 7_000_000},
	})
	report(t, b, "claude", observed, rows...)
	report(t, b, "claude", observed.Add(-time.Hour), agent.LimitRow{Window: "weekly", Used: 80})
	now = observed.Add(time.Hour)
	pass(t, b)

	limits := b.last.pools["claude"].limits
	for i, want := range []float64{26, 32, 80} {
		if limits[i].used != want {
			t.Errorf("limit %d used = %v, want %v", i, limits[i].used, want)
		}
	}
	if limits[0].source != resetReading || !limits[0].reset.Equal(reset) ||
		limits[2].source != ResetAnchor || !limits[2].uncalibrated {
		t.Fatalf("reported reset sources and calibration = %+v", limits)
	}

	var records poolRecord
	if _, err := b.readRecord(t.Context(), poolKey("claude"), &records); err != nil {
		t.Fatal(err)
	}
	if records["weekly|"].Reading.Mark != 5 || records["weekly|Fable"].Reading.Mark != 2 {
		t.Fatalf("unexpected marks: %+v", records)
	}

	now = observed.Add(5 * time.Hour)
	pass(t, b)
	weekly := b.last.pools["claude"].limits[0]
	if weekly.used != 0 || weekly.source != ResetAnchor || !weekly.reset.Equal(weekStart.Add(168*time.Hour)) {
		t.Fatalf("stale reading or running spend leaked into anchor fallback: %+v", weekly)
	}
}

func TestSpentPoolDefersOnlyItsOwnGrants(t *testing.T) {
	store, cfg := testStore(t), agentConfig(t)
	now := weekStart.Add(time.Hour)
	b := testBudget(t, store, cfg, nil, Config{Now: func() time.Time { return now }})
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{Admit: b.Admits})
	reset := now.Add(time.Hour)
	report(t, b, "claude", now, agent.LimitRow{Window: "session", Used: 90, ResetsAt: reset})
	pass(t, b)

	demand(t, leases, testGrant("1", "claude/sonnet/medium"))
	demand(t, leases, testGrant("2", "codex/astra/high"))
	assertGrant(t, leases, "2")

	// The same demand dispatches after reset, without being posted again.
	now = reset
	pass(t, b)
	assertGrant(t, leases, "1")
}

// Reject dropping a rebase turn's dollars from the item cap or pool, and
// admitting a rebase that names a spent pool even when its first turn can run.
func TestRebaseTurnSpendHolds(t *testing.T) {
	store := testStore(t)
	now := weekStart.Add(time.Hour)
	gates, err := decisions.New(store, holdtest.NewGitHub(), unusedAsker{}, decisions.Config{Prefix: "seter"})
	if err != nil {
		t.Fatal(err)
	}
	b := testBudget(t, store, agentConfig(t), gates, Config{
		Now:        func() time.Time { return now },
		SpendTerms: fixedCap(2, 1),
	})
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{Admit: b.Admits})
	resolver := controlplane.TurnGrant{
		Role:    "resolver",
		Profile: "claude/sonnet/medium",
		Rates:   map[string]agent.Price{sonnet: {Input: 3}},
	}
	rebase := func(item string, turns ...controlplane.TurnGrant) controlplane.Grant {
		return controlplane.Grant{
			WorkItem:  item,
			Runner:    "runner",
			Branch:    "wi-" + item,
			StartHead: "head",
			Inputs:    controlplane.LeaseInputs{KindInputs: controlplane.RebaseInputs{Onto: "onto", Turns: turns}},
		}
	}
	billed := rebase("99", resolver)
	billed.Role, billed.Charged = controlplane.RebaseRole, []int{1}
	record := grantAttempt(t, store, billed)
	report(t, b, "claude", now, agent.LimitRow{Window: "weekly", Used: 88, ResetsAt: weekStart.Add(168 * time.Hour)})
	err = leases.RecordTurnUsage(t.Context(), "runner", record.ID, record.Generation, controlplane.TurnUsage{
		Role:  "resolver",
		Usage: controlplane.UsageSnapshot{Sequence: 1, Usage: map[string]agent.Tokens{sonnet: {Input: 1_000_000}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	pass(t, b)
	if !b.last.blocked["1"] || b.last.pools["claude"].limits[0].used != 91 || b.last.pools["codex"].limits[0].used != 0 {
		t.Fatalf("budget after $3 rebase turn = %+v", b.last)
	}
	demand(t, leases, rebase("2", controlplane.TurnGrant{Role: "fixer", Profile: "codex/astra/high"}, resolver))
	demand(t, leases, rebase("3"))
	answer, err := leases.Sync(t.Context(), "runner", controlplane.SyncReport{
		Labels:    []string{"claude", "codex"},
		FreeSlots: map[string]int{"build": 2},
	})
	if err != nil || len(answer.Granted) != 1 || answer.Granted[0].WorkItem != "3" {
		t.Fatalf("grants with a spent pool = %+v (%v), want only the rebase without turns", answer.Granted, err)
	}
}

type unusedAsker struct{}

func (unusedAsker) Send(context.Context, decisions.Batch) error { panic("hold must not ask a model") }

func (unusedAsker) Result(context.Context, decisions.Batch) (json.RawMessage, bool, error) {
	panic("hold must not ask a model")
}

func fixedCap(cap float64, number int) func(context.Context, int) (controlplane.SpendTerms, error) {
	return func(_ context.Context, issue int) (controlplane.SpendTerms, error) {
		return controlplane.SpendTerms{Cap: cap, HasCap: issue == number}, nil
	}
}

func TestSpendCapStopsAndReleasesDemand(t *testing.T) {
	// The batch's $12 grants a $6 share to each issue, then only issue
	// #1 hits its cap. Restarts and requeues must keep the same hold.
	store, agents := testStore(t), agentConfig(t)
	now := weekStart.Add(time.Hour)
	gh := holdtest.NewGitHub()
	gates, err := decisions.New(store, gh, unusedAsker{}, decisions.Config{Prefix: "seter", Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Now: func() time.Time { return now },
		SpendTerms: func(_ context.Context, issue int) (controlplane.SpendTerms, error) {
			if issue == 1 {
				return controlplane.SpendTerms{Cap: 5, HasCap: true}, nil
			}
			return controlplane.SpendTerms{Cap: 7, HasCap: issue == 2}, nil
		},
	}
	b := testBudget(t, store, agents, gates, cfg)
	batch := grantAttempt(t, store, testGrant("99", "claude/sonnet/medium", 1, 2))
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	upload(t, leases, batch.ID, batch.Generation, 1, map[string]agent.Tokens{sonnet: {Input: 12_000_000}})
	pass(t, b)

	// Recreate the controller before publication to exercise the durable cause.
	b = testBudget(t, store, agents, gates, cfg)
	pass(t, b)
	leases = controlplane.NewLeases(store, controlplane.LeaseConfig{Admit: b.Admits})
	demand(t, leases, testGrant("1", "claude/sonnet/medium", 1))
	demand(t, leases, testGrant("2", "claude/sonnet/medium", 2))
	assertGrant(t, leases, "2")
	if grants := syncRunner(t, leases); len(grants) != 0 {
		t.Fatalf("granted the capped item: %+v", grants)
	}

	for range 10 {
		pass(t, b)
	}
	const label = "seter/action-needed"
	if gh.LastID != 1 || gh.LabelAdds != 1 || !slices.Equal(gh.IssueLabels[1], []string{label}) {
		t.Fatalf("writes after ten requeues: comments=%v, labels=%v (adds %d)", gh.Posted, gh.IssueLabels, gh.LabelAdds)
	}
	assertStatement(t, gh.Posted[1][0].Body, "hold/1/spend/0", "$6.00 against its cap of $5.00")
	if approvals, err := store.List(t.Context(), controlplane.Approval); err != nil || len(approvals) != 0 {
		t.Fatalf("approvals = %v, error = %v, want none", approvals, err)
	}
	if listed, err := decisions.ListDecisions(t.Context(), store); err != nil || len(listed) != 0 {
		t.Fatalf("decisions = %v, error = %v, want none", listed, err)
	}

	delete(gh.IssueLabels, 1)
	pass(t, b)
	fresh := assertGrant(t, leases, "1")
	upload(t, leases, fresh.ID, fresh.Generation, 1, map[string]agent.Tokens{sonnet: {Input: 4_000_000}})
	pass(t, b)
	if !b.Admits(testGrant("1", "claude/sonnet/medium", 1)) || gh.LastID != 1 {
		t.Fatal("spend below the new cap re-held the work item")
	}

	upload(t, leases, fresh.ID, fresh.Generation, 2, map[string]agent.Tokens{sonnet: {Input: 5_000_000}})
	for range 4 {
		pass(t, b)
	}
	if b.Admits(testGrant("1", "claude/sonnet/medium", 1)) || len(gh.Posted[1]) != 2 || gh.LabelAdds != 2 {
		t.Fatalf("second cap did not open a new hold: comments=%v labels=%v", gh.Posted, gh.IssueLabels)
	}
	assertStatement(t, gh.Posted[1][1].Body, "hold/1/spend/1", "$5.00 against its cap of $5.00")
}

// Reject admitting a batch whose second charge is held or stripping the held
// issue from queued demand to get the rest of the batch granted.
func TestSpendHoldBlocksSecondChargedIssue(t *testing.T) {
	store, agents := testStore(t), agentConfig(t)
	gh := holdtest.NewGitHub()
	gates, err := decisions.New(store, gh, unusedAsker{}, decisions.Config{Prefix: "seter"})
	if err != nil {
		t.Fatal(err)
	}
	b := testBudget(t, store, agents, gates, Config{
		SpendTerms: fixedCap(5, 2),
	})
	previous := grantAttempt(t, store, testGrant("2", "claude/sonnet/medium", 2))
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{Admit: b.Admits})
	upload(t, leases, previous.ID, previous.Generation, 1, map[string]agent.Tokens{sonnet: {Input: 6_000_000}})
	for range 10 {
		pass(t, b)
	}
	if len(gh.IssueLabels[2]) != 1 {
		t.Fatalf("spend hold was not posted: %v", gh.IssueLabels)
	}
	batch := testGrant("ask-batch", "claude/sonnet/medium", 1, 2)
	batch.Role = roles.DecisionRole
	demand(t, leases, batch)
	if grants := syncRunner(t, leases); len(grants) != 0 {
		t.Fatalf("batch granted with second issue held: %+v", grants)
	}
	delete(gh.IssueLabels, 2)
	pass(t, b)
	lease := assertGrant(t, leases, batch.WorkItem)
	attempt, err := store.Attempt(t.Context(), lease.ID)
	if err != nil || !slices.Equal(attempt.Charged, []int{1, 2}) {
		t.Fatalf("charges after release = %v, %v, want [1 2]", attempt.Charged, err)
	}
}

func TestSpendCapReadFailure(t *testing.T) {
	// Reject a pass that abandons other items or clears an existing hold
	// when a cap read fails.
	store := testStore(t)
	gh := holdtest.NewGitHub()
	gates, err := decisions.New(store, gh, unusedAsker{}, decisions.Config{Prefix: "seter"})
	if err != nil {
		t.Fatal(err)
	}
	readErr := errors.New("cap unavailable")
	failingIssue := 1
	b := testBudget(t, store, agentConfig(t), gates, Config{
		Now: func() time.Time { return weekStart.Add(time.Hour) },
		SpendTerms: func(_ context.Context, issue int) (controlplane.SpendTerms, error) {
			if issue == failingIssue {
				return controlplane.SpendTerms{}, readErr
			}
			return controlplane.SpendTerms{Cap: 5, HasCap: true}, nil
		},
	})
	batch := grantAttempt(t, store, testGrant("99", "claude/sonnet/medium", 1, 2))
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	upload(t, leases, batch.ID, batch.Generation, 1, map[string]agent.Tokens{sonnet: {Input: 12_000_000}})
	for range 10 {
		if _, err := b.Pass(t.Context()); !errors.Is(err, readErr) {
			t.Fatalf("Pass error = %v, want %v", err, readErr)
		}
	}
	if !b.Admits(testGrant("1", "claude/sonnet/medium", 1)) || b.Admits(testGrant("2", "claude/sonnet/medium", 2)) {
		t.Fatal("cap error did not leave admission independent for the two items")
	}
	if gh.LastID != 1 || gh.LabelAdds != 1 || len(gh.Posted[2]) != 1 || len(gh.IssueLabels[2]) != 1 {
		t.Fatalf("expected one hold for issue 2: comments=%v labels=%v", gh.Posted, gh.IssueLabels)
	}
	failingIssue = 2
	if _, err := b.Pass(t.Context()); !errors.Is(err, readErr) {
		t.Fatalf("Pass error = %v, want %v", err, readErr)
	}
	if b.Admits(testGrant("2", "claude/sonnet/medium", 2)) {
		t.Fatal("cap error unblocked an existing hold")
	}
}

func assertStatement(t *testing.T, body, key, amount string) {
	t.Helper()
	if got, ok := issues.MarkerKey(body, "seter", "action-needed-hold"); !ok || got != key {
		t.Fatalf("statement has marker %q, want %q", got, key)
	}
	for _, fragment := range []string{
		amount,
		"**What blocks this issue.**",
		"**Why the orchestrator cannot resolve it.**",
		"**What to do.**",
		"**Then**",
		"count its spend afresh",
	} {
		if !strings.Contains(body, fragment) {
			t.Errorf("statement missing %q: %s", fragment, body)
		}
	}
}

// Reject counting late spend by reporting time, filtering pool usage, and
// forgetting a post-reset rebase turn whose ID differs from its grant's ID.
func TestSpendCapResetUsesGrantOrder(t *testing.T) {
	store := testStore(t)
	ctx := t.Context()
	if _, err := store.Write(ctx, controlplane.IssueKey(1), controlplane.Change{Phase: "admitted", Cause: "admitted"}); err != nil {
		t.Fatal(err)
	}
	now := weekStart.Add(time.Hour)
	b := testBudget(t, store, agentConfig(t), nil, Config{Now: func() time.Time { return now }})
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	local := grantAttempt(t, store, testGrant("1", "claude/sonnet/medium", 1))
	shared := grantAttempt(t, store, testGrant("99", "claude/sonnet/medium", 1, 2))
	report(t, b, "claude", now, agent.LimitRow{Window: "weekly", Used: 20, ResetsAt: weekStart.Add(168 * time.Hour)})
	upload(t, leases, local.ID, local.Generation, 1, map[string]agent.Tokens{sonnet: {Input: 4_000_000}})
	pass(t, b)
	if got := b.last.pools["claude"].limits[0].used; got != 24 {
		t.Fatalf("pool usage before reset = %v, want 24", got)
	}
	if _, err := store.ResetCounters(ctx, 1, "reset-1"); err != nil {
		t.Fatal(err)
	}
	pass(t, b)
	if got := b.last.pools["claude"].limits[0].used; got != 24 {
		t.Fatalf("pool usage after reset = %v, want 24", got)
	}
	terms := map[int]controlplane.SpendTerms{1: {}, 2: {}}
	items, err := store.AssessIssueSpend(ctx, terms)
	if err != nil {
		t.Fatal(err)
	}
	if item, ok := items[1]; !ok || item.Dollars != 0 {
		t.Fatalf("spend immediately after reset = $%.2f, counted = %t, want a zero total", item.Dollars, ok)
	}

	upload(t, leases, local.ID, local.Generation, 2, map[string]agent.Tokens{sonnet: {Input: 8_000_000}})
	upload(t, leases, shared.ID, shared.Generation, 1, map[string]agent.Tokens{sonnet: {Input: 6_000_000}})
	fresh := grantAttempt(t, store, testGrant("1", "claude/sonnet/medium", 1))
	upload(t, leases, fresh.ID, fresh.Generation, 1, map[string]agent.Tokens{sonnet: {Input: 2_000_000}})
	rebased := grantAttempt(t, store, controlplane.Grant{
		WorkItem:  "99",
		Runner:    "runner",
		Role:      controlplane.RebaseRole,
		Charged:   []int{1, 2},
		Branch:    "wi-99",
		StartHead: "head",
		Inputs: controlplane.LeaseInputs{KindInputs: controlplane.RebaseInputs{
			Onto: "onto",
			Turns: []controlplane.TurnGrant{{
				Role:    "resolver",
				Profile: "claude/sonnet/medium",
				Rates:   map[string]agent.Price{sonnet: {Input: 1}},
			}},
		}},
	})
	if err := leases.RecordTurnUsage(ctx, "runner", rebased.ID, rebased.Generation, controlplane.TurnUsage{
		Role:  "resolver",
		Usage: controlplane.UsageSnapshot{Sequence: 1, Usage: map[string]agent.Tokens{sonnet: {Input: 4_000_000}}},
	}); err != nil {
		t.Fatal(err)
	}

	items, err = store.AssessIssueSpend(ctx, terms)
	if err != nil {
		t.Fatal(err)
	}
	if items[1].Dollars != 4 || items[2].Dollars != 5 {
		t.Fatalf("spend for reset and unreset items = $%.2f and $%.2f, want $4 and $5", items[1].Dollars, items[2].Dollars)
	}
	pass(t, b)
	if got := b.last.pools["claude"].limits[0].used; got != 40 {
		t.Fatalf("pool usage with late usage and rebase = %v, want 40", got)
	}
}

// Reject subtracting a release baseline from the wrong reset and treating a
// reset as the release of a still-open spend hold.
func TestSpendCapResetAndHoldRelease(t *testing.T) {
	for _, resetFirst := range []bool{true, false} {
		name := "release then reset"
		if resetFirst {
			name = "reset then release"
		}
		t.Run(name, func(t *testing.T) {
			store := testStore(t)
			ctx := t.Context()
			if _, err := store.Write(ctx, controlplane.IssueKey(1), controlplane.Change{Phase: "admitted", Cause: "admitted"}); err != nil {
				t.Fatal(err)
			}
			now := weekStart.Add(time.Hour)
			gh := holdtest.NewGitHub()
			gates, err := decisions.New(store, gh, unusedAsker{}, decisions.Config{Prefix: "seter", Now: func() time.Time { return now }})
			if err != nil {
				t.Fatal(err)
			}
			b := testBudget(t, store, agentConfig(t), gates, Config{
				Now:        func() time.Time { return now },
				SpendTerms: fixedCap(5, 1),
			})
			leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
			grant := testGrant("1", "claude/sonnet/medium", 1)
			spend := func(tokens int64) {
				a := grantAttempt(t, store, grant)
				upload(t, leases, a.ID, a.Generation, 1, map[string]agent.Tokens{sonnet: {Input: tokens}})
			}
			reset := func() {
				if _, err := store.ResetCounters(ctx, 1, "reset-1"); err != nil {
					t.Fatal(err)
				}
				pass(t, b)
			}

			spend(6_000_000)
			for range 4 {
				pass(t, b)
			}
			if b.Admits(grant) || len(gh.IssueLabels[1]) != 1 || len(gh.Posted[1]) != 1 {
				t.Fatal("initial spend did not open a hold")
			}
			if resetFirst {
				reset()
				if b.Admits(grant) || len(gh.IssueLabels[1]) != 1 || len(gh.Posted[1]) != 1 {
					t.Fatal("reset released or replaced the open hold")
				}
				spend(3_000_000)
			}

			delete(gh.IssueLabels, 1)
			pass(t, b)
			if !b.Admits(grant) {
				t.Fatal("removing the hold label did not restore admission")
			}
			if !resetFirst {
				reset()
			}
			spend(4_000_000)
			pass(t, b)
			if !b.Admits(grant) || len(gh.Posted[1]) != 1 {
				t.Fatal("four dollars since the final reset or release reached the cap")
			}
			spend(1_000_000)
			for range 4 {
				pass(t, b)
			}
			if b.Admits(grant) || len(gh.Posted[1]) != 2 {
				t.Fatal("five dollars since the final reset or release did not open a second hold")
			}
			assertStatement(t, gh.Posted[1][1].Body, "hold/1/spend/1", "$5.00 against its cap of $5.00")
		})
	}
}

// Reject checking only the last Budget pass, which cannot see a first charge
// at a zero cap or a newer usage snapshot on a pending request.
func TestSpendCapAtGrantWithoutBudgetRefresh(t *testing.T) {
	for _, cap := range []float64{0, 5} {
		name := "zero before first grant"
		if cap != 0 {
			name = "usage since last pass"
		}
		t.Run(name, func(t *testing.T) {
			store := testStore(t)
			ctx := t.Context()
			if _, err := store.Write(ctx, controlplane.IssueKey(1), controlplane.Change{Phase: "admitted", Cause: "admitted"}); err != nil {
				t.Fatal(err)
			}
			gh := holdtest.NewGitHub()
			gates, err := decisions.New(store, gh, unusedAsker{}, decisions.Config{Prefix: "seter"})
			if err != nil {
				t.Fatal(err)
			}
			terms := fixedCap(cap, 1)
			b := testBudget(t, store, agentConfig(t), gates, Config{SpendTerms: terms})
			leases := controlplane.NewLeases(store, controlplane.LeaseConfig{Admit: b.Admits, SpendTerms: terms})
			if cap > 0 {
				prior := grantAttempt(t, store, testGrant("99", "claude/sonnet/medium", 1))
				pass(t, b)
				upload(t, leases, prior.ID, prior.Generation, 1, map[string]agent.Tokens{sonnet: {Input: 5_000_000}})
			}
			batch := testGrant("ask-first", "claude/sonnet/medium", 2, 1)
			batch.Role = roles.DecisionRole
			demand(t, leases, batch)
			if granted := syncRunner(t, leases); len(granted) != 0 {
				t.Fatalf("granted a capped batch: %+v", granted)
			}
			listed, err := store.WorkItemAttempts(ctx, batch.WorkItem)
			if err != nil || len(listed) != 0 {
				t.Fatalf("denied grant left attempts: %+v, %v", listed, err)
			}
			for range 4 {
				pass(t, b)
			}
			if len(gh.IssueLabels[1]) != 1 || len(gh.Posted[1]) != 1 || len(gh.Posted[2]) != 0 {
				t.Fatalf("expected one spend hold for issue 1: comments=%v, labels=%v", gh.Posted, gh.IssueLabels)
			}
		})
	}
}
