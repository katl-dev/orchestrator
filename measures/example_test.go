package measures_test

import (
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/measures"
)

// The fixture is the worked example of docs/design/budget.md.

const (
	large = "fixture-large"
	small = "fixture-small"
)

var now = at(12, 0, 0)

func at(day, hour, minute int) time.Time {
	return time.Date(2026, time.December, day, hour, minute, 0, 0, time.UTC)
}

func examplePrices() map[string]agent.Price {
	return map[string]agent.Price{
		large: {Input: 5, Output: 25, CacheRead: 0.5, CacheWrite: 6.25, CacheWriteLong: 10},
		small: {Input: 1, Output: 5, CacheRead: 0.1, CacheWrite: 1.25, CacheWriteLong: 2},
	}
}

func tokens(input, output, read, short, long int64) agent.Tokens {
	return agent.Tokens{Input: input, Output: output, CacheRead: read, CacheWriteShort: short, CacheWriteLong: long}
}

// settled is an applied, successful attempt on one issue with final usage.
func settled(id string, issue int, generation int64, role, profile, model string, granted, ended time.Time, usage agent.Tokens) measures.Attempt {
	return measures.Attempt{
		Issues:        []int{issue},
		ID:            id,
		Generation:    generation,
		Role:          role,
		Profile:       profile,
		Rates:         examplePrices(),
		State:         measures.StateSettled,
		Settlement:    measures.SettlementApplied,
		Outcome:       measures.OutcomeDone,
		Granted:       granted,
		Ended:         ended,
		Usage:         map[string]agent.Tokens{model: usage},
		UsageSequence: 1,
		UsageFinal:    true,
	}
}

func exampleRecords() measures.Records {
	a1 := settled("A1", 500, 1, "planner", "fake/large/high", large, at(8, 9, 0), at(8, 9, 10),
		tokens(2000, 3000, 40000, 0, 30000))
	a2 := settled("A2", 500, 2, "implementer", "fake/small/medium", small, at(8, 9, 15), at(8, 10, 40),
		tokens(5000, 20000, 600000, 80000, 20000))
	a2.Outcome = measures.OutcomeFailed
	a3 := settled("A3", 500, 3, "triager", "fake/small/low", small, at(8, 11, 0), at(8, 11, 5),
		tokens(4000, 2000, 0, 16000, 0))
	a3.Issues = []int{498, 499, 500, 501}
	a4 := settled("A4", 500, 4, "implementer", "fake/large/medium", large, at(8, 11, 10), at(9, 15, 30),
		tokens(10000, 40000, 1500000, 0, 120000))
	a5 := settled("A5", 500, 5, "reviewer", "fake/small/high", small, at(9, 15, 40), at(9, 16, 10),
		tokens(3000, 6000, 200000, 50000, 0))
	a6 := settled("A6", 500, 6, "implementer", "fake/large/medium", large, at(11, 9, 0), at(11, 9, 20),
		tokens(1000, 2000, 100000, 0, 10000))

	observe := func(a *measures.Attempt, compactions int, loads map[agent.LoadKind]map[string]agent.Tokens) {
		a.Compactions, a.CompactionsObserved = compactions, true
		a.Loads, a.LoadsObserved = loads, true
	}
	observe(&a1, 0, map[agent.LoadKind]map[string]agent.Tokens{
		agent.LoadStart: {large: tokens(1000, 0, 0, 0, 22000)},
	})
	observe(&a2, 0, map[agent.LoadKind]map[string]agent.Tokens{
		agent.LoadStart: {small: tokens(1000, 0, 18000, 6000, 0)},
	})
	observe(&a4, 2, map[agent.LoadKind]map[string]agent.Tokens{
		agent.LoadStart:      {large: tokens(500, 0, 20000, 0, 15000)},
		agent.LoadCompaction: {large: tokens(1000, 0, 30000, 0, 40000)},
	})
	observe(&a6, 0, map[agent.LoadKind]map[string]agent.Tokens{
		agent.LoadResume: {large: tokens(200, 0, 90000, 0, 2000)},
	})

	return measures.Records{
		Attempts:  []measures.Attempt{a1, a2, a3, a4, a5, a6},
		MergedPRs: []measures.MergedPR{{Number: 510, Issue: 500, Merged: at(10, 12, 0)}},
	}
}
