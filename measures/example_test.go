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

var (
	largeRates = agent.Price{Input: 5, Output: 25, CacheRead: 0.5, CacheWrite: 6.25, CacheWriteLong: 10}
	smallRates = agent.Price{Input: 1, Output: 5, CacheRead: 0.1, CacheWrite: 1.25, CacheWriteLong: 2}
)

func tokens(input, output, read, short, long int64) agent.Tokens {
	return agent.Tokens{Input: input, Output: output, CacheRead: read, CacheWriteShort: short, CacheWriteLong: long}
}

// settled is an applied, successful attempt on one issue with final usage.
func settled(id string, issue, generation int, role, profile, model string, granted, ended time.Time, usage agent.Tokens, rates agent.Price, spend float64) measures.Line {
	return measures.Line{
		Issue: issue, AttemptID: id, Generation: generation, Role: role, Profile: profile,
		Lane: "b", Shares: 1, PrimaryIssue: issue,
		State: measures.StateSettled, Settlement: measures.SettlementApplied, Outcome: measures.OutcomeDone,
		Granted: granted, Ended: ended,
		Usage: map[string]agent.Tokens{model: usage}, UsageSequence: 1, UsageFinal: true,
		Rates: map[string]agent.Price{model: rates}, Spend: spend,
	}
}

func exampleRecords() measures.Records {
	a1 := settled("A1", 500, 1, "planner", "fake/large/high", large, at(8, 9, 0), at(8, 9, 10),
		tokens(2000, 3000, 40000, 0, 30000), largeRates, 0.4050)
	a2 := settled("A2", 500, 2, "implementer", "fake/small/medium", small, at(8, 9, 15), at(8, 10, 40),
		tokens(5000, 20000, 600000, 80000, 20000), smallRates, 0.3050)
	a2.Outcome = measures.OutcomeFailed
	a3 := settled("A3", 500, 3, "triager", "fake/small/low", small, at(8, 11, 0), at(8, 11, 5),
		tokens(4000, 2000, 0, 16000, 0), smallRates, 0.0340)
	a3.Shares, a3.PrimaryIssue = 4, 498
	a4 := settled("A4", 500, 4, "implementer", "fake/large/medium", large, at(8, 11, 10), at(9, 15, 30),
		tokens(10000, 40000, 1500000, 0, 120000), largeRates, 3.0000)
	a5 := settled("A5", 500, 5, "reviewer", "fake/small/high", small, at(9, 15, 40), at(9, 16, 10),
		tokens(3000, 6000, 200000, 50000, 0), smallRates, 0.1155)
	a6 := settled("A6", 500, 6, "implementer", "fake/large/medium", large, at(11, 9, 0), at(11, 9, 20),
		tokens(1000, 2000, 100000, 0, 10000), largeRates, 0.2050)

	lines := []measures.Line{a1, a2, a3, a4, a5, a6}
	for _, issue := range []int{498, 499, 501} {
		other := a3
		other.Issue = issue
		lines = append(lines, other)
	}

	row := func(id string, compactions int, loads map[measures.LoadKind]map[string]agent.Tokens) measures.AttemptRow {
		return measures.AttemptRow{
			AttemptID: id, Compactions: compactions, CompactionsObserved: true,
			Loads: loads, LoadsObserved: true, Sequence: 1,
		}
	}
	load := func(kind measures.LoadKind, model string, usage agent.Tokens) map[measures.LoadKind]map[string]agent.Tokens {
		return map[measures.LoadKind]map[string]agent.Tokens{kind: {model: usage}}
	}
	a4Loads := load(measures.LoadStart, large, tokens(500, 0, 20000, 0, 15000))
	a4Loads[measures.LoadCompaction] = map[string]agent.Tokens{large: tokens(1000, 0, 30000, 0, 40000)}

	return measures.Records{
		Lines: lines,
		Attempts: []measures.AttemptRow{
			row("A1", 0, load(measures.LoadStart, large, tokens(1000, 0, 0, 0, 22000))),
			row("A2", 0, load(measures.LoadStart, small, tokens(1000, 0, 18000, 6000, 0))),
			{AttemptID: "A3", Sequence: 1},
			row("A4", 2, a4Loads),
			{AttemptID: "A5", Sequence: 1},
			row("A6", 0, load(measures.LoadResume, large, tokens(200, 0, 90000, 0, 2000))),
		},
		MergedPRs: []measures.MergedPR{{Number: 510, Issue: 500, Merged: at(10, 12, 0)}},
	}
}
