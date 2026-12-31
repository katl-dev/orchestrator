package controlplane

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
)

// Reject time-window truncation, charging a reopened issue's first attempts
// again, full-cost batch attribution, counting mechanics and treating missing
// evidence as zero. The dashboard must agree on the overlapping cohort.
func TestHistoricalMergeCosts(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "store.db"))
	leases := NewLeases(store, LeaseConfig{})
	ctx := t.Context()
	now := time.Now()
	ago := func(days int) time.Time { return now.Add(-time.Duration(days) * 24 * time.Hour) }
	merges := []measures.MergedPR{
		{Number: 71, Issue: 7, Merged: ago(3)},
		{Number: 70, Issue: 7, Merged: ago(45)},
		{Number: 80, Issue: 8, Merged: ago(2)},
		{Number: 90, Issue: 9, Merged: ago(2)},
		{Number: 100, Issue: 10, Merged: ago(1)},
	}
	add := func(days int, issues []int, role string, inputs LeaseInputs, writing bool, reports int, outcome measures.Outcome, partial bool) {
		t.Helper()
		grant := Grant{
			Runner:       "worker",
			WorkItem:     fmt.Sprintf("%d-%v-%s", days, issues, role),
			Role:         role,
			Inputs:       inputs,
			Charged:      issues,
			WritesBranch: writing,
			Rates:        map[string]agent.Price{"model": {Input: 2}},
		}
		if writing {
			grant.Branch = "work"
		}
		a, err := store.grantAttempt(ctx, grant, ago(days), nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= reports; i++ {
			files := map[string][]byte{apitransport.CheckReportName: []byte(fmt.Sprintf("check %d", i))}
			if end, err := leases.RecordRoundFiles(ctx, "worker", a.ID, a.Generation, int64(i), files); err != nil || end != int64(i) {
				t.Fatalf("upload round %d: %d, %v", i, end, err)
			}
			// Replaying the upload cannot add another fix.
			if _, err := leases.RecordRoundFiles(ctx, "worker", a.ID, a.Generation, int64(i), files); err != nil {
				t.Fatal(err)
			}
		}
		result := AttemptResult{
			Outcome:       outcome,
			Body:          []byte(`{"status":"done"}`),
			Usage:         map[string]agent.Tokens{"model": {Input: 1_000_000}},
			UsageSequence: 3,
			UsageFinal:    true,
		}
		if partial {
			result.Usage["unpriced"] = agent.Tokens{Input: 1_000_000}
			result.UsageFinal = false
		}
		if _, apply, err := store.EndAttempt(ctx, a.ID, result); err != nil || !apply {
			t.Fatalf("end %s: %t, %v", a.ID, apply, err)
		}
		if _, err := store.SettleApplied(ctx, a.ID); err != nil {
			t.Fatal(err)
		}
	}
	add(50, []int{7}, "implementer", LeaseInputs{}, true, 1, measures.OutcomeDone, false)
	add(40, []int{7, 8}, "triager", LeaseInputs{}, false, 0, measures.OutcomeDone, false)
	add(10, []int{7}, "reviewer", LeaseInputs{}, false, 0, measures.OutcomeFailed, false)
	add(6, []int{7}, "implementer", LeaseInputs{}, true, 2, measures.OutcomeDone, false)
	add(5, []int{8}, "reviewer", LeaseInputs{}, false, 0, measures.OutcomeDone, true)
	add(4, []int{7}, RebaseRole, LeaseInputs{RebaseInputs{Onto: "base"}}, true, 0, measures.OutcomeDone, false)
	add(4, []int{7}, "gate", LeaseInputs{&GateRun{Name: "gate"}}, false, 0, measures.OutcomeDone, false)
	add(2, []int{10}, "implementer", LeaseInputs{}, true, 0, measures.OutcomeDone, false)

	costs, err := store.MergeCosts(ctx, merges, []int{70, 71, 80, 90, 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		pr, attempts, fixes, inexact int
		dollars                      float64
		dollarsKnown, fixesKnown     bool
	}{
		{70, 1, 0, 0, 2, true, true},
		{71, 3, 1, 0, 5, true, true},
		{80, 2, 0, 1, 3, false, true},
		{100, 1, 0, 0, 2, true, false},
	} {
		got := costs[want.pr]
		if got.RecordedDollars != want.dollars || got.InexactAttempts != want.inexact ||
			got.Attempts == nil || *got.Attempts != want.attempts ||
			(got.Dollars != nil) != want.dollarsKnown || got.Dollars != nil && *got.Dollars != want.dollars ||
			(got.FixRounds != nil) != want.fixesKnown || got.FixRounds != nil && *got.FixRounds != want.fixes {
			t.Errorf("PR %d cost = %+v, want %+v", want.pr, got, want)
		}
	}
	if got := costs[90]; got.Dollars != nil || got.Attempts != nil || got.FixRounds != nil {
		t.Errorf("absent ledger gave observations %+v", got)
	}
	attempts, err := store.measureAttempts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	figures, err := measures.Compute(measures.Records{Attempts: attempts, MergedPRs: merges}, now)
	if err != nil {
		t.Fatal(err)
	}
	totals := map[int]float64{}
	for key, value := range figures.PRDollars {
		totals[key.PR] += value
	}
	if _, ok := totals[70]; ok {
		t.Fatal("dashboard included a merge outside its 28-day window")
	}
	for _, pr := range []int{71, 80, 90, 100} {
		if totals[pr] != costs[pr].RecordedDollars {
			t.Errorf("PR %d dashboard dollars %g, historical dollars %g", pr, totals[pr], costs[pr].RecordedDollars)
		}
	}
}

// Reject omitting a charged turn, counting the parent lease as another attempt,
// or requiring delivery check evidence for a rebase turn.
func TestRebaseTurnMergeCost(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "store.db"))
	ctx := t.Context()
	record := grantAttempt(t, store, Grant{
		WorkItem:     "7",
		Runner:       "worker",
		Role:         RebaseRole,
		Charged:      []int{7},
		Branch:       "work",
		WritesBranch: true,
		Inputs: LeaseInputs{RebaseInputs{
			Onto: "base",
			Turns: []TurnGrant{
				{Role: "fixer", Profile: "test/m/default", Rates: map[string]agent.Price{"m": {Input: 2}}},
			},
		}},
	})
	leases := NewLeases(store, LeaseConfig{})
	if err := leases.RecordTurnUsage(ctx, "worker", record.ID, record.Generation, TurnUsage{
		Role:  "fixer",
		Final: true,
		Usage: UsageSnapshot{Sequence: 1, Usage: map[string]agent.Tokens{"m": {Input: 1_000_000}}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, apply, err := store.EndAttempt(ctx, record.ID, AttemptResult{Outcome: measures.OutcomeDone}); err != nil || !apply {
		t.Fatalf("end rebase = %t (%v)", apply, err)
	}
	costs, err := store.MergeCosts(ctx, []measures.MergedPR{
		{Issue: 7, Number: 70, Merged: record.Granted.Add(time.Minute)},
	}, []int{70})
	cost := costs[70]
	if err != nil || cost.Dollars == nil || *cost.Dollars != 2 || cost.Attempts == nil || *cost.Attempts != 1 ||
		cost.FixRounds == nil || *cost.FixRounds != 0 {
		t.Fatalf("rebase turn cost = %+v (%v), want $2, one attempt and zero fix rounds", cost, err)
	}
}

// An unstated cache-write retention still has a recorded upper-bound price.
// It is inexact but supplies a dollar observation, unlike a missing rate.
func TestMergeCostRetainsPricedInexactObservation(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "store.db"))
	ctx := t.Context()
	record := grantAttempt(t, store, Grant{
		WorkItem: "7",
		Role:     "reviewer",
		Charged:  []int{7},
		Rates:    map[string]agent.Price{"model": {CacheWrite: 2, CacheWriteLong: 4}},
	})
	if _, apply, err := store.EndAttempt(ctx, record.ID, AttemptResult{
		Outcome:       measures.OutcomeDone,
		UsageSequence: 1,
		UsageFinal:    true,
		Usage:         map[string]agent.Tokens{"model": {CacheWriteUnstated: 1_000_000}},
	}); err != nil || !apply {
		t.Fatalf("end: %t, %v", apply, err)
	}
	costs, err := store.MergeCosts(ctx, []measures.MergedPR{
		{Issue: 7, Number: 70, Merged: record.Granted.Add(time.Minute)},
	}, []int{70})
	if err != nil {
		t.Fatal(err)
	}
	got := costs[70]
	if got.Dollars == nil || *got.Dollars != 4 || got.RecordedDollars != 4 || got.InexactAttempts != 1 {
		t.Errorf("upper bound observation = %+v", got)
	}
}

// A completed model result without a check establishes that its initial
// delivery round ended without a fix. It must not hide later fix evidence.
func TestMergeCostFirstRoundWithoutCheck(t *testing.T) {
	for _, test := range []struct {
		status, need string
		outcome      measures.Outcome
		known        bool
	}{
		{status: "stopped", need: "handover", outcome: measures.OutcomeStopped, known: true},
		{status: "met", outcome: measures.OutcomeDone, known: true},
		{status: "done", need: measures.NeedRoundLimit, outcome: measures.OutcomeStopped},
	} {
		t.Run(test.status, func(t *testing.T) {
			store := openStore(t, filepath.Join(t.TempDir(), "store.db"))
			leases := NewLeases(store, LeaseConfig{})
			ctx := t.Context()
			grant := Grant{
				Runner:       "worker",
				WorkItem:     "7",
				Role:         "implementer",
				Charged:      []int{7},
				WritesBranch: true,
				Branch:       "work",
			}
			first := grantAttempt(t, store, grant)
			if _, apply, err := store.EndAttempt(ctx, first.ID, AttemptResult{
				Outcome: test.outcome,
				Need:    test.need,
				Body:    []byte(fmt.Sprintf(`{"status":%q}`, test.status)),
			}); err != nil || !apply {
				t.Fatalf("end first attempt: %t, %v", apply, err)
			}
			if _, err := store.SettleApplied(ctx, first.ID); err != nil {
				t.Fatal(err)
			}

			later := grantAttempt(t, store, grant)
			for round := int64(1); round <= 2; round++ {
				files := map[string][]byte{apitransport.CheckReportName: []byte("check report")}
				if _, err := leases.RecordRoundFiles(ctx, "worker", later.ID, later.Generation, round, files); err != nil {
					t.Fatal(err)
				}
			}
			if _, apply, err := store.EndAttempt(ctx, later.ID, AttemptResult{
				Outcome: measures.OutcomeDone,
				Body:    []byte(`{"status":"done"}`),
			}); err != nil || !apply {
				t.Fatalf("end later attempt: %t, %v", apply, err)
			}
			costs, err := store.MergeCosts(ctx, []measures.MergedPR{
				{Issue: 7, Number: 70, Merged: later.Granted.Add(time.Minute)},
			}, []int{70})
			if err != nil {
				t.Fatal(err)
			}
			fixes := costs[70].FixRounds
			if (fixes != nil) != test.known || fixes != nil && *fixes != 1 {
				t.Errorf("fix rounds = %v, want one with coverage %t", fixes, test.known)
			}
		})
	}
}
