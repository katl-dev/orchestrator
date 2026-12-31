package budget

import (
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/measures"
)

func TestReadingCalibratesEachLimit(t *testing.T) {
	// Reject consecutive pairs, whole-pool marks for scoped limits, and
	// fallback to manual calibration after a measured reading goes stale.
	store, cfg := testStore(t), agentConfig(t)
	start := time.Now().UTC().Add(-time.Hour)
	pool := cfg.Pools["claude"]
	for i := range pool.Limits[:2] {
		pool.Limits[i].Anchor, pool.Limits[i].Dollars = start, 0
	}
	now := start.Add(2 * time.Hour)
	b := testBudget(t, store, cfg, nil, Config{Now: func() time.Time { return now }})
	for _, scope := range []string{"", "Fable"} {
		if err := b.RecordCalibration(t.Context(), "claude", "weekly", scope, 10); err != nil {
			t.Fatal(err)
		}
	}
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	work := grantAttempt(t, store, testGrant("1", "claude/fable/medium"))
	tokens := func(f, s int64) map[string]agent.Tokens {
		return map[string]agent.Tokens{fable: {Input: f * 1_000_000}, sonnet: {Input: s * 1_000_000}}
	}
	reset := start.Add(168 * time.Hour)
	record := func(at time.Time, used float64, resetsAt time.Time) {
		t.Helper()
		report(t, b, "claude", at,
			agent.LimitRow{Window: agent.WindowWeekly, Used: used, ResetsAt: resetsAt},
			agent.LimitRow{Window: agent.WindowWeekly, Scope: "Fable", Used: used, ResetsAt: resetsAt})
	}
	checkCalibration := func(anchorAt time.Time, measured [2]float64) int64 {
		t.Helper()
		var rows poolRecord
		resource, err := b.readRecord(t.Context(), poolKey("claude"), &rows)
		if err != nil {
			t.Fatal(err)
		}
		for i, id := range []string{"weekly|", "weekly|Fable"} {
			row := rows[id]
			if row.Anchor == nil || !row.Anchor.ObservedAt.Equal(anchorAt) || row.Measured != measured[i] || row.Calibration != 10 {
				t.Fatalf("%s = %+v, want anchor at %v with measured %v and manual 10", id, row, anchorAt, measured[i])
			}
		}
		return resource.Revision
	}

	upload(t, leases, work.ID, work.Generation, 1, tokens(1, 2))
	record(now, 20, reset)
	first := now
	now = now.Add(30 * time.Minute)
	upload(t, leases, work.ID, work.Generation, 2, tokens(2, 4))
	record(now, 25, reset.Add(time.Second))
	checkCalibration(first, [2]float64{})
	now = now.Add(time.Minute)
	record(now, 80, time.Time{})
	checkCalibration(first, [2]float64{})
	now = now.Add(30 * time.Minute)
	upload(t, leases, work.ID, work.Generation, 3, tokens(3, 6))
	record(now, 31, reset.Add(time.Second))
	pairEnd := now
	measured := [2]float64{11.0 / 8, 11.0 / 4}
	checkCalibration(pairEnd, measured)

	if _, _, err := store.EndAttempt(t.Context(), work.ID, controlplane.AttemptResult{
		Outcome:       measures.OutcomeStopped,
		Usage:         tokens(4, 9),
		UsageSequence: 4,
		UsageFinal:    true,
	}); err != nil {
		t.Fatal(err)
	}
	checkPacing := func(want [2]float64) {
		t.Helper()
		pass(t, b)
		for i, w := range want {
			if got := b.last.pools["claude"].limits[i].used; got != w {
				t.Errorf("limit %d uses %v%%, want %v%%", i, got, w)
			}
		}
	}
	checkPacing([2]float64{31 + 5*measured[0], 31 + 2*measured[1]})
	now = pairEnd.Add(5 * time.Hour)
	checkPacing([2]float64{17 * measured[0], 8 * measured[1]})

	record(now, 60, reset.Add(168*time.Hour))
	checkCalibration(now, measured)
	now = now.Add(time.Minute)
	record(now, 40, reset.Add(168*time.Hour))
	last := now
	revision := checkCalibration(last, measured)
	// Both skewed observations are newer than the last stored reading.
	now = now.Add(10 * time.Minute)
	for _, skew := range []time.Duration{-6 * time.Minute, 6 * time.Minute} {
		record(now.Add(skew), 90, reset.Add(168*time.Hour))
		if got := checkCalibration(last, measured); got != revision {
			t.Fatalf("reading with skew %v changed revision to %d, want %d", skew, got, revision)
		}
	}
}

func TestSyncRequestsDueReadingsOncePerPool(t *testing.T) {
	// Reject asking for fresh pools, taking the oldest row as the pool's
	// freshness, or reserving a pool separately for each runner.
	store, cfg := testStore(t), agentConfig(t)
	cfg.Pools["empty"] = agent.Pool{Harness: "other"}
	now := weekStart.Add(time.Hour)
	b := testBudget(t, store, cfg, nil, Config{Now: func() time.Time { return now }})
	weekly := agent.LimitRow{Window: agent.WindowWeekly, Used: 20}
	report(t, b, "claude", now, weekly)
	report(t, b, "codex", now, weekly)
	now = now.Add(31 * time.Minute)
	report(t, b, "codex", now, agent.LimitRow{Window: agent.WindowSession, Used: 35})
	pass(t, b)

	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{ReadingsDue: b.ReadingsDue})
	sync := func(runner string, labels, want []string) {
		t.Helper()
		answer, err := leases.Sync(t.Context(), runner, controlplane.SyncReport{Labels: labels})
		if err != nil || !slices.Equal(answer.ReadPlanUsage, want) {
			t.Fatalf("Sync(%s, %v) = %v, %v, want %v", runner, labels, answer.ReadPlanUsage, err, want)
		}
	}
	sync("no-harness", []string{"build"}, nil)
	labels := []string{"other", "codex", "claude"}
	sync("first", labels, []string{"claude", "empty"})
	sync("second", labels, nil)
	now = now.Add(30 * time.Minute)
	sync("second", labels, []string{"claude", "empty"})
}
