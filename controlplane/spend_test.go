package controlplane

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
)

// Reject binding at first usage or first reconcile, repricing history, and
// replacing a fixed ceiling on every risk or configuration change.
func TestIssueSpendBindsAtGrant(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "store.db")
	store := openStore(t, path)
	grant := Grant{
		WorkItem: "ask-batch",
		Role:     "decision",
		Runner:   "worker",
		Charged:  []int{7, 8},
		Rates:    map[string]agent.Price{"model": {Input: 2}},
	}
	terms := map[int]SpendTerms{
		7: {Ceiling: issues.DollarsByRisk{Ordinary: 5, Risky: 10}, Cap: 20, HasCap: true},
		8: {Risky: true, Ceiling: issues.DollarsByRisk{Ordinary: 5, Risky: 10}, Cap: 40, HasCap: true},
	}
	rejected, err := store.grantAttempt(ctx, grant, time.Now(), terms, nil, func() bool { return false })
	if err != nil || rejected.ID != "" {
		t.Fatalf("rejected grant = %+v, %v", rejected, err)
	}
	items, err := store.AssessIssueSpend(ctx, terms)
	if err != nil || items[7].Ceiling != nil || items[8].Ceiling != nil {
		t.Fatalf("rejected grant left ceiling facts: %+v, %v", items, err)
	}

	first, err := store.grantAttempt(ctx, grant, time.Now(), terms, nil, nil)
	if err != nil || first.ID == "" {
		t.Fatalf("grant = %+v, %v", first, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = reopenStore(t, path, "o/r")
	grant.Rates["model"] = agent.Price{Input: 20}
	reportIssueSpend(t, store, first, 1, 7_000_000, 1)
	reportIssueSpend(t, store, first, 3, 8_000_000, 3)
	reportIssueSpend(t, store, first, 2, 4_000_000, 3)

	expect := func(number int, dollars float64, outcome issues.SpendOutcome, fact CeilingFact) {
		t.Helper()
		items, err := store.AssessIssueSpend(ctx, terms)
		item := items[number]
		if err != nil || item.Dollars != dollars || item.Outcome != outcome || item.Ceiling == nil || *item.Ceiling != fact {
			t.Fatalf("issue #%d spend = %+v, ceiling = %+v, err = %v, want $%g, outcome %v and %+v", number, item, item.Ceiling, err, dollars, outcome, fact)
		}
		if len(item.Charges) != 1 || item.Charges[0].AttemptID != first.ID || item.Charges[0].Dollars != dollars ||
			!slices.Equal(item.Charges[0].Inexact, []measures.Reason{measures.ReasonPartial}) {
			t.Fatalf("issue #%d charge evidence = %+v", number, item.Charges)
		}
	}
	terms[7] = SpendTerms{Ceiling: issues.DollarsByRisk{Ordinary: 30, Risky: 60}, Cap: 8, HasCap: true}
	terms[8] = SpendTerms{Ceiling: issues.DollarsByRisk{Ordinary: 30, Risky: 60}, Cap: 20, HasCap: true}
	expect(7, 8, issues.AtCap, CeilingFact{FirstGrant: first.ID, InitialAmount: 5, Amount: 5})
	expect(8, 8, issues.BelowLimits, CeilingFact{FirstGrant: first.ID, InitialRisky: true, InitialAmount: 10, Risky: true, Amount: 10})
	terms[7] = SpendTerms{Risky: true, Ceiling: issues.DollarsByRisk{Ordinary: 6, Risky: 9}, Cap: 8, HasCap: true}
	capped, err := store.grantAttempt(ctx, grant, time.Now(), terms, nil, nil)
	if err != nil || capped.ID != "" {
		t.Fatalf("capped grant = %+v, %v", capped, err)
	}
	terms[7] = SpendTerms{Ceiling: issues.DollarsByRisk{Ordinary: 30, Risky: 60}, Cap: 20, HasCap: true}
	expect(7, 8, issues.BelowLimits, CeilingFact{FirstGrant: first.ID, InitialAmount: 5, Risky: true, Amount: 9})
	terms[7] = SpendTerms{Risky: true, Ceiling: issues.DollarsByRisk{Ordinary: 30, Risky: 60}, Cap: 40, HasCap: true}
	expect(7, 8, issues.BelowLimits, CeilingFact{FirstGrant: first.ID, InitialAmount: 5, Risky: true, Amount: 9})
}

// Reject discarding old ceiling-less records, filtering by role or lifecycle,
// and treating later usage or an event on a released hold as a fresh grant.
func TestIssueSpendLegacyAndAllowanceBoundaries(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "store.db")
	store := openStore(t, path)
	writeChange(t, store, IssueKey(7), Change{Phase: "admitted", Cause: "admitted"})
	grant := Grant{
		WorkItem: "7",
		Role:     "planner",
		Runner:   "worker",
		Charged:  []int{7},
		Rates:    map[string]agent.Price{"model": {Input: 1}},
	}
	legacy := grantAttempt(t, store, grant)
	reportIssueSpend(t, store, legacy, 1, 4_000_000, 1)
	grant.Role = "reviewer"
	grant.Charged = []int{7, 8}
	review := grantAttempt(t, store, grant)
	reportIssueSpend(t, store, review, 1, 6_000_000, 1)
	if _, err := store.db.ExecContext(ctx, "DROP TABLE issue_ceilings"); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = reopenStore(t, path, "o/r")

	terms := map[int]SpendTerms{
		7: {Ceiling: issues.DollarsByRisk{Ordinary: 5, Risky: 10}, Cap: 20, HasCap: true},
		8: {Ceiling: issues.DollarsByRisk{Ordinary: 5, Risky: 10}, Cap: 20, HasCap: true},
	}
	expect := func(number int, dollars float64, outcome issues.SpendOutcome, first string, ceiling float64) {
		t.Helper()
		items, err := store.AssessIssueSpend(ctx, terms)
		item := items[number]
		if err != nil || item.Dollars != dollars || item.Outcome != outcome {
			t.Fatalf("issue #%d spend = %+v, %v, want $%g and outcome %v", number, item, err, dollars, outcome)
		}
		if first == "" && item.Ceiling != nil || first != "" && (item.Ceiling == nil || item.Ceiling.FirstGrant != first || item.Ceiling.Amount != ceiling) {
			t.Fatalf("issue #%d ceiling = %+v, want first grant %s and $%g", number, item.Ceiling, first, ceiling)
		}
	}
	expect(7, 7, issues.AtCeiling, legacy.ID, 5)
	expect(8, 3, issues.BelowLimits, review.ID, 5)
	terms[7] = SpendTerms{Ceiling: issues.DollarsByRisk{Ordinary: 6, Risky: 12}, Cap: 20, HasCap: true}
	expect(7, 7, issues.AtCeiling, legacy.ID, 5)

	hold := Key{Kind: Decision, ID: "hold/7/stopped-attempt/first"}
	writeChange(t, store, hold, Change{Phase: "open", Cause: "action-needed label set"})
	expect(7, 7, issues.AtCeiling, legacy.ID, 5)
	writeChange(t, store, hold, Change{ExpectedRevision: 1, Phase: "released", Cause: "action-needed label removed"})
	writeChange(t, store, SpendHoldKey(7), Change{Data: []byte(`{"Seq":1,"Holding":false,"Baseline":7}`)})
	if expired, err := store.ExpireAttempt(ctx, review.ID); err != nil || !expired {
		t.Fatalf("expire review = %t, %v", expired, err)
	}
	record, applied, err := store.EndAttempt(ctx, review.ID, AttemptResult{
		Outcome:       measures.OutcomeFailed,
		Usage:         map[string]agent.Tokens{"model": {Input: 12_000_000}},
		UsageSequence: 2,
		UsageFinal:    true,
	})
	if err != nil || applied || record.Settlement != measures.SettlementFenced {
		t.Fatalf("late result = %+v, %t, %v, want fenced", record, applied, err)
	}
	expect(7, 0, issues.BelowLimits, "", 0)
	expect(8, 6, issues.AtCeiling, review.ID, 5)

	grant.Role, grant.Charged = "checker", []int{7}
	fresh, err := store.grantAttempt(ctx, grant, time.Now(), terms, nil, nil)
	if err != nil || fresh.ID == "" {
		t.Fatalf("grant after release = %+v, %v", fresh, err)
	}
	reportIssueSpend(t, store, fresh, 1, 5_000_000, 1)
	if err := store.RecordEvent(ctx, hold, "publication observed"); err != nil {
		t.Fatal(err)
	}
	expect(7, 5, issues.BelowLimits, fresh.ID, 6)
	if _, err := store.ResetCounters(ctx, 7, "operator-reset"); err != nil {
		t.Fatal(err)
	}
	reportIssueSpend(t, store, fresh, 2, 10_000_000, 2)
	expect(7, 0, issues.BelowLimits, "", 0)
	expect(8, 6, issues.AtCeiling, review.ID, 5)
}

func reportIssueSpend(t *testing.T, store *Store, attempt AttemptRecord, seq, tokens, wantSeq int64) {
	t.Helper()
	leases := NewLeases(store, LeaseConfig{})
	held, err := leases.RecordUsage(t.Context(), "worker", attempt.ID, attempt.Generation, UsageSnapshot{
		Sequence: seq,
		Usage:    map[string]agent.Tokens{"model": {Input: tokens}},
	})
	if err != nil || held != wantSeq {
		t.Fatalf("usage sequence = %v, %v, want %d", held, err, wantSeq)
	}
}
