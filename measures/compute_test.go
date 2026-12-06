package measures_test

import (
	"math"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/measures"
)

func compute(t *testing.T, records measures.Records) measures.Figures {
	t.Helper()
	figures, err := measures.Compute(records, now)
	if err != nil {
		t.Fatal(err)
	}
	return figures
}

func near(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Errorf("%s = %v, want %v", name, got, want)
	}
}

// line is an attempt of one million small input tokens, which costs $1.
func line(id string, issue, generation int, granted, ended time.Time) measures.Line {
	return settled(id, issue, generation, "implementer", "fake/small/medium", small, granted, ended,
		tokens(1e6, 0, 0, 0, 0), smallRates, 1)
}

func TestReopenedIssueChargesEachLineOnce(t *testing.T) {
	figures := compute(t, measures.Records{
		Lines: []measures.Line{
			line("first", 1, 1, at(7, 0, 0), at(7, 1, 0)),
			line("second", 1, 2, at(9, 0, 0), at(9, 1, 0)),
			line("third", 1, 3, at(11, 0, 0), at(11, 1, 0)),
		},
		// Listed latest first: attribution goes by merge time.
		MergedPRs: []measures.MergedPR{
			{Number: 11, Issue: 1, Merged: at(10, 0, 0)},
			{Number: 10, Issue: 1, Merged: at(8, 0, 0)},
		},
	})
	for _, pr := range []int{10, 11} {
		near(t, "PR dollars", figures.PRDollars[measures.PRRole{PR: pr, Issue: 1, Lane: "b", Role: "implementer"}], 1)
	}
	charged := func(charge measures.Charge) float64 {
		return figures.ChargedDollars[measures.WindowLaneCharge{Window: measures.Window7Days, Lane: "b", Charge: charge}]
	}
	near(t, "merged", charged(measures.ChargeMerged), 2)
	near(t, "open", charged(measures.ChargeOpen), 1)
}

func TestChargeWithoutMerge(t *testing.T) {
	figures := compute(t, measures.Records{
		Lines: []measures.Line{
			line("closed", 1, 1, at(7, 0, 0), at(7, 1, 0)),
			line("none", 2, 1, at(7, 0, 0), at(7, 1, 0)),
		},
		Closed:            map[int]bool{1: true, 2: true},
		UnattributedIssue: 2,
	})
	for _, charge := range []measures.Charge{measures.ChargeAbandoned, measures.ChargeUnattributed} {
		near(t, string(charge), figures.ChargedDollars[measures.WindowLaneCharge{Window: measures.Window7Days, Lane: "b", Charge: charge}], 1)
	}
}

func TestBatchedAttemptIsReadFromItsPrimaryLine(t *testing.T) {
	primary := line("batch", 1, 1, at(7, 0, 0), at(7, 1, 0))
	primary.Shares = 2
	primary.Usage = map[string]agent.Tokens{small: tokens(1e6, 0, 7, 0, 0)}
	primary.Spend = 1.0000007
	secondary := primary
	secondary.Issue, secondary.Ended, secondary.Role, secondary.Usage = 2, time.Time{}, "other", nil
	secondary.Spend, secondary.Rates = 50, nil

	// The secondary line comes first, so the order of lines decides nothing.
	figures := compute(t, measures.Records{Lines: []measures.Line{secondary, primary}})
	key := measures.WindowRoleProfile{Window: measures.Window7Days, Role: "implementer", Profile: "fake/small/medium"}
	if got := figures.CacheReadTokens[key]; got != 7 {
		t.Errorf("cache reads = %d, want 7", got)
	}
	count := 0
	for k, n := range figures.Attempts {
		if k.Window == measures.Window7Days {
			count += n
		}
	}
	if count != 1 {
		t.Errorf("attempts = %d, want 1", count)
	}
	near(t, "charged", figures.ChargedDollars[measures.WindowLaneCharge{Window: measures.Window7Days, Lane: "b", Charge: measures.ChargeOpen}], 1.0000007) // both halves, cache reads included
}

func TestInexactSpend(t *testing.T) {
	unpriced := line("unpriced", 1, 1, at(7, 0, 0), at(7, 1, 0))
	unpriced.Usage["unknown"] = tokens(1e6, 0, 5, 3, 0)

	free := line("free", 5, 1, at(7, 0, 0), at(7, 1, 0))
	free.Usage = map[string]agent.Tokens{"free": tokens(1e6, 0, 0, 0, 0)}
	free.Rates, free.Spend = map[string]agent.Price{"free": {}}, 0

	missing := line("missing", 2, 1, at(7, 0, 0), at(7, 1, 0))
	missing.State, missing.Settlement, missing.Outcome = measures.StateExpired, "", ""
	missing.Usage, missing.UsageSequence, missing.UsageFinal = nil, 0, false
	missing.Rates, missing.Spend = nil, 0

	partial := line("partial", 3, 1, at(7, 0, 0), at(7, 1, 0))
	partial.UsageFinal = false

	unstated := line("unstated", 4, 1, at(7, 0, 0), at(7, 1, 0))
	unstated.Usage = map[string]agent.Tokens{small: {CacheWriteUnstated: 1e6}}
	unstated.Spend = 2

	figures, err := measures.Compute(measures.Records{
		Lines:    []measures.Line{unpriced, free, missing, partial, unstated},
		Attempts: []measures.AttemptRow{{AttemptID: "partial", LoadsObserved: true, CompactionsObserved: true}},
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, reason := range []measures.Reason{
		measures.ReasonMissing, measures.ReasonPartial, measures.ReasonUnpriced, measures.ReasonRetention,
	} {
		key := measures.InexactKey{Figure: measures.FigureSpendDollars, Window: measures.Window7Days, Reason: reason}
		if got := figures.Inexact[key]; got != 1 {
			t.Errorf("%s attempts = %d, want 1", reason, got)
		}
	}
	var spend float64
	for k, v := range figures.SpendDollars {
		if k.Window == measures.Window7Days {
			spend += v
		}
	}
	near(t, "spend", spend, 1+1+2) // priced part, partial, unstated at the long rate

	profile := measures.WindowRoleProfile{Window: measures.Window7Days, Role: "implementer", Profile: "fake/small/medium"}
	if read, written := figures.CacheReadTokens[profile], figures.CacheWriteTokens[profile]; read != 5 || written != 3+1e6 {
		t.Errorf("cache reads and writes = %d, %d, want 5, %d", read, written, int64(3+1e6))
	}
	role := measures.WindowRole{Window: measures.Window7Days, Role: "implementer"}
	near(t, "startup cohort", figures.StartupCohortDollars[role], 0)
}

func TestFencedResultIsSuperseded(t *testing.T) {
	fenced := line("fenced", 1, 1, at(7, 0, 0), at(7, 1, 0))
	fenced.Settlement, fenced.Outcome, fenced.Need = measures.SettlementFenced, measures.OutcomeStopped, "decision"
	figures := compute(t, measures.Records{Lines: []measures.Line{fenced}})
	near(t, "superseded", figures.SpendDollars[measures.WindowRoleClass{
		Window: measures.Window7Days, Role: "implementer", Class: measures.ClassSuperseded,
	}], 1)
}

func TestWindowIsHalfOpen(t *testing.T) {
	start := now.Add(-7 * 24 * time.Hour)
	figures := compute(t, measures.Records{Lines: []measures.Line{
		line("start", 1, 1, start.Add(-time.Hour), start),
		line("end", 2, 1, now.Add(-time.Hour), now),
	}})
	for _, window := range []measures.Window{measures.Window7Days, measures.Window28Days} {
		near(t, string(window), figures.SpendDollars[measures.WindowRoleClass{
			Window: window, Role: "implementer", Class: measures.ClassUseful,
		}], 1)
	}
}

func TestSecondaryShareUsesThePrimaryGrantTime(t *testing.T) {
	primary := line("batch", 1, 1, at(9, 0, 0), at(9, 1, 0))
	primary.Shares = 2
	secondary := primary
	secondary.Issue, secondary.Granted = 2, time.Time{}

	// Issue 2 merged before the attempt was granted.
	figures := compute(t, measures.Records{
		Lines:     []measures.Line{primary, secondary},
		MergedPRs: []measures.MergedPR{{Number: 20, Issue: 2, Merged: at(8, 0, 0)}},
	})
	near(t, "earlier PR", figures.PRDollars[measures.PRRole{PR: 20, Issue: 2, Lane: "b", Role: "implementer"}], 0)
	near(t, "open", figures.ChargedDollars[measures.WindowLaneCharge{Window: measures.Window7Days, Lane: "b", Charge: measures.ChargeOpen}], 1)
}

// Repricing from recorded rates would change spend. Sharing one model's
// rates across attempts would change load dollars and their coverage.
func TestHistoricalSpendAndLoadRates(t *testing.T) {
	old := line("old", 1, 1, at(7, 0, 0), at(7, 1, 0))
	old.Rates[small], old.Spend = agent.Price{Input: 2, Output: 5}, 19
	newer := line("newer", 1, 2, at(9, 0, 0), at(9, 1, 0))
	newer.Rates[small], newer.Spend = agent.Price{Input: 6, Output: 10}, 23
	legacy := line("legacy", 1, 3, at(10, 0, 0), at(10, 1, 0))
	legacy.Rates, legacy.Spend = nil, 9

	loads := map[measures.LoadKind]map[string]agent.Tokens{
		measures.LoadStart:  {small: {Input: 250000, Output: 10000}},
		measures.LoadResume: {small: {Input: 500000}},
	}
	row := func(id string) measures.AttemptRow {
		return measures.AttemptRow{AttemptID: id, Loads: loads, LoadsObserved: true, CompactionsObserved: true}
	}
	figures := compute(t, measures.Records{
		Lines:    []measures.Line{old, newer, legacy},
		Attempts: []measures.AttemptRow{row("old"), row("newer"), row("legacy")},
	})
	role := measures.WindowRole{Window: measures.Window7Days, Role: "implementer"}
	near(t, "recorded spend", figures.SpendDollars[measures.WindowRoleClass{
		Window: role.Window, Role: role.Role, Class: measures.ClassUseful,
	}], 51)
	near(t, "startup dollars", figures.StartupDollars[role], 2)
	near(t, "startup cohort", figures.StartupCohortDollars[role], 42)
	near(t, "resume dollars", figures.ReloadDollars[measures.WindowRoleKind{
		Window: role.Window, Role: role.Role, Kind: measures.LoadResume,
	}], 4)
	near(t, "reload cohort", figures.ReloadCohortDollars[role], 42)
	if got := figures.Inexact[measures.InexactKey{
		Figure: measures.FigureSpendDollars, Window: role.Window, Reason: measures.ReasonUnpriced,
	}]; got != 1 {
		t.Errorf("unpriced attempts = %d, want 1", got)
	}
}

// An exact primary line does not make a load priced when its row names
// another model with input tokens and no recorded rate.
func TestUnpricedLoadExcludesReloadCohort(t *testing.T) {
	a := line("a", 1, 1, at(7, 0, 0), at(7, 1, 0))
	figures := compute(t, measures.Records{
		Lines: []measures.Line{a},
		Attempts: []measures.AttemptRow{{
			AttemptID: "a", LoadsObserved: true, CompactionsObserved: true,
			Loads: map[measures.LoadKind]map[string]agent.Tokens{
				measures.LoadStart:  {small: {Input: 250000}},
				measures.LoadResume: {"unknown": {Input: 500000}},
			},
		}},
	})
	role := measures.WindowRole{Window: measures.Window7Days, Role: "implementer"}
	near(t, "startup dollars", figures.StartupDollars[role], 0.25)
	near(t, "startup cohort", figures.StartupCohortDollars[role], 1)
	near(t, "reload cohort", figures.ReloadCohortDollars[role], 0)
}
