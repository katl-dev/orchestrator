package measures_test

import (
	"math"
	"strings"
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

// attempt is an attempt of one million small input tokens, which costs $1.
func attempt(id string, issue int, generation int64, granted, ended time.Time) measures.Attempt {
	return settled(id, issue, generation, "implementer", "fake/small/medium", small, granted, ended,
		tokens(1e6, 0, 0, 0, 0))
}

func TestReopenedIssueChargesEachAttemptOnce(t *testing.T) {
	figures := compute(t, measures.Records{
		Attempts: []measures.Attempt{
			attempt("first", 1, 1, at(7, 0, 0), at(7, 1, 0)),
			// A grant exactly at the previous merge belongs to the next one.
			attempt("second", 1, 2, at(8, 0, 0), at(9, 1, 0)),
			attempt("third", 1, 3, at(11, 0, 0), at(11, 1, 0)),
		},
		// Listed latest first: attribution goes by merge time.
		MergedPRs: []measures.MergedPR{
			{Number: 11, Issue: 1, Merged: at(10, 0, 0)},
			{Number: 10, Issue: 1, Merged: at(8, 0, 0)},
		},
	})
	for _, pr := range []int{10, 11} {
		near(t, "PR dollars", figures.PRDollars[measures.PRRole{PR: pr, Issue: 1, Role: "implementer"}], 1)
	}
	charged := func(charge measures.Charge) float64 {
		return figures.ChargedDollars[measures.WindowCharge{Window: measures.Window7Days, Charge: charge}]
	}
	near(t, "merged", charged(measures.ChargeMerged), 2)
	near(t, "open", charged(measures.ChargeOpen), 1)
}

// Reject attributing spend to both tied PRs or choosing the input's first PR.
func TestEqualTimeMergesChargeOnce(t *testing.T) {
	figures := compute(t, measures.Records{
		Attempts: []measures.Attempt{
			attempt("first", 1, 1, at(7, 0, 0), at(7, 1, 0)),
		},
		MergedPRs: []measures.MergedPR{
			{Number: 11, Issue: 1, Merged: at(8, 0, 0)},
			{Number: 10, Issue: 1, Merged: at(8, 0, 0)},
		},
	})
	near(t, "PR 10 dollars", figures.PRDollars[measures.PRRole{PR: 10, Issue: 1, Role: "implementer"}], 1)
	near(t, "PR 11 dollars", figures.PRDollars[measures.PRRole{PR: 11, Issue: 1, Role: "implementer"}], 0)
	for _, window := range []measures.Window{measures.Window7Days, measures.Window28Days} {
		near(t, "merged PR dollars", figures.MergedPRDollars[measures.WindowRole{Window: window, Role: "implementer"}], 1)
	}
}

func TestChargeWithoutMerge(t *testing.T) {
	unattributed := attempt("none", 2, 1, at(7, 0, 0), at(7, 1, 0))
	unattributed.Issues = nil
	figures := compute(t, measures.Records{
		Attempts: []measures.Attempt{
			attempt("closed", 1, 1, at(7, 0, 0), at(7, 1, 0)),
			unattributed,
		},
		Closed: map[int]bool{1: true},
	})
	near(t, "abandoned", figures.ChargedDollars[measures.WindowCharge{
		Window: measures.Window7Days,
		Charge: measures.ChargeAbandoned,
	}], 1)
	near(t, "unattributed", figures.ChargedDollars[measures.WindowCharge{
		Window: measures.Window7Days,
		Charge: measures.ChargeUnattributed,
	}], 1)
}

func TestBatchedAttemptCountsOnceAndSplitsSpend(t *testing.T) {
	batch := attempt("batch", 500, 1, at(7, 0, 0), at(7, 1, 0))
	batch.Issues = []int{498, 499, 500, 501}
	batch.Usage[small] = tokens(1e6, 0, 7, 0, 0)
	figures := compute(t, measures.Records{
		Attempts:  []measures.Attempt{batch},
		MergedPRs: []measures.MergedPR{{Number: 510, Issue: 500, Merged: at(8, 0, 0)}},
	})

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
	near(t, "PR dollars", figures.PRDollars[measures.PRRole{PR: 510, Issue: 500, Role: "implementer"}], 0.250000175)
	near(t, "open dollars", figures.ChargedDollars[measures.WindowCharge{
		Window: measures.Window7Days,
		Charge: measures.ChargeOpen,
	}], 0.750000525)
}

func TestInexactSpend(t *testing.T) {
	unpriced := attempt("unpriced", 1, 1, at(7, 0, 0), at(7, 1, 0))
	unpriced.Usage["unknown"] = tokens(1e6, 0, 5, 3, 0)

	free := attempt("free", 5, 1, at(7, 0, 0), at(7, 1, 0))
	free.Rates["free"] = agent.Price{}
	free.Usage = map[string]agent.Tokens{"free": tokens(1e6, 0, 0, 0, 0)}

	missing := attempt("missing", 2, 1, at(7, 0, 0), at(7, 1, 0))
	missing.State, missing.Settlement, missing.Outcome = measures.StateExpired, "", ""
	missing.Usage, missing.UsageSequence, missing.UsageFinal = nil, 0, false

	partial := attempt("partial", 3, 1, at(7, 0, 0), at(7, 1, 0))
	partial.UsageFinal = false
	partial.LoadsObserved, partial.CompactionsObserved = true, true

	unstated := attempt("unstated", 4, 1, at(7, 0, 0), at(7, 1, 0))
	unstated.Usage = map[string]agent.Tokens{small: {CacheWriteUnstated: 1e6}}

	figures := compute(t, measures.Records{
		Attempts: []measures.Attempt{unpriced, free, missing, partial, unstated},
	})
	for _, reason := range []measures.Reason{
		measures.ReasonMissing,
		measures.ReasonPartial,
		measures.ReasonUnpriced,
		measures.ReasonRetention,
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
	fenced := attempt("fenced", 1, 1, at(7, 0, 0), at(7, 1, 0))
	fenced.Settlement, fenced.Outcome, fenced.Need = measures.SettlementFenced, measures.OutcomeStopped, "decision"
	figures := compute(t, measures.Records{Attempts: []measures.Attempt{fenced}})
	near(t, "superseded", figures.SpendDollars[measures.WindowRoleClass{
		Window: measures.Window7Days,
		Role:   "implementer",
		Class:  measures.ClassSuperseded,
	}], 1)
}

func TestWindowIsHalfOpen(t *testing.T) {
	start := now.Add(-7 * 24 * time.Hour)
	figures := compute(t, measures.Records{Attempts: []measures.Attempt{
		attempt("start", 1, 1, start.Add(-time.Hour), start),
		attempt("end", 2, 1, now.Add(-time.Hour), now),
	}})
	for _, window := range []measures.Window{measures.Window7Days, measures.Window28Days} {
		near(t, string(window), figures.SpendDollars[measures.WindowRoleClass{
			Window: window,
			Role:   "implementer",
			Class:  measures.ClassUseful,
		}], 1)
	}
}

func TestBatchedAttemptUsesGrantTimeForEachShare(t *testing.T) {
	batch := attempt("batch", 1, 1, at(9, 0, 0), at(9, 1, 0))
	batch.Issues = []int{1, 2}

	// Issue 2 merged before the attempt was granted.
	figures := compute(t, measures.Records{
		Attempts:  []measures.Attempt{batch},
		MergedPRs: []measures.MergedPR{{Number: 20, Issue: 2, Merged: at(8, 0, 0)}},
	})
	near(t, "earlier PR", figures.PRDollars[measures.PRRole{PR: 20, Issue: 2}], 0)
	near(t, "open", figures.ChargedDollars[measures.WindowCharge{Window: measures.Window7Days, Charge: measures.ChargeOpen}], 1)
}

func TestAttemptUsesRecordedRatesForSpendAndLoads(t *testing.T) {
	first := attempt("first", 1, 1, at(7, 0, 0), at(7, 1, 0))
	second := attempt("second", 1, 2, at(7, 2, 0), at(7, 3, 0))
	second.Rates = map[string]agent.Price{small: {Input: 4}}
	for _, a := range []*measures.Attempt{&first, &second} {
		a.LoadsObserved = true
		a.Loads = map[agent.LoadKind]map[string]agent.Tokens{
			agent.LoadStart: {small: {Input: 100_000}},
		}
	}
	// Another attempt had a rate for this model, but the second one did not.
	second.Usage[large] = agent.Tokens{Input: 1_000_000}
	figures := compute(t, measures.Records{Attempts: []measures.Attempt{first, second}})
	spend := measures.WindowRoleClass{Window: measures.Window7Days, Role: "implementer", Class: measures.ClassUseful}
	near(t, "spend", figures.SpendDollars[spend], 5)
	inexact := measures.InexactKey{Figure: measures.FigureSpendDollars, Window: measures.Window7Days, Reason: measures.ReasonUnpriced}
	if got := figures.Inexact[inexact]; got != 1 {
		t.Errorf("unpriced attempts = %d, want 1", got)
	}

	delete(second.Usage, large)
	figures = compute(t, measures.Records{Attempts: []measures.Attempt{first, second}})
	role := measures.WindowRole{Window: measures.Window7Days, Role: "implementer"}
	near(t, "startup dollars", figures.StartupDollars[role], 0.5)
}

func TestComputeRejectsDuplicateAttribution(t *testing.T) {
	a := attempt("first", 1, 1, at(7, 0, 0), at(7, 1, 0))
	repeatedIssue := a
	repeatedIssue.Issues = []int{1, 2, 1}
	for _, tc := range []struct {
		name     string
		attempts []measures.Attempt
	}{
		{"duplicate attempt ID", []measures.Attempt{a, a}},
		{"repeated issue", []measures.Attempt{repeatedIssue}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := measures.Compute(measures.Records{Attempts: tc.attempts}, now)
			if err == nil || !strings.Contains(err.Error(), tc.name) {
				t.Errorf("compute error = %v, want %q", err, tc.name)
			}
		})
	}
}

// The figures of the worked example in docs/design/budget.md are keyed by
// window, role and charge alone.
func TestWorkedExampleWithoutLanes(t *testing.T) {
	figures := compute(t, exampleRecords())
	if got := figures.MergedPRs[measures.Window7Days]; got != 1 {
		t.Errorf("merged PRs = %d, want 1", got)
	}
	var perPR float64
	for k, v := range figures.MergedPRDollars {
		if k.Window == measures.Window7Days {
			perPR += v
		}
	}
	near(t, "dollars per merged PR", perPR, 3.8340)
	near(t, "merged", figures.ChargedDollars[measures.WindowCharge{Window: measures.Window7Days, Charge: measures.ChargeMerged}], 3.8340)
	near(t, "open", figures.ChargedDollars[measures.WindowCharge{Window: measures.Window7Days, Charge: measures.ChargeOpen}], 0.2305)
}
