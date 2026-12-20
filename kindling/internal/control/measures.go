package control

import "github.com/katl-dev/orchestrator/kindling/internal/config"

// Measures describes the work on issues seen to merge during this process.
type Measures struct {
	Merged                    int
	Cost                      float64
	ReachedCheck, PassedFirst int
	Rounds                    int
	FreshStarts               int
}

func measure(ledgers map[int]Ledger) Measures {
	m := Measures{Merged: len(ledgers)}
	for _, l := range ledgers {
		m.Cost += l.totalSpend()
		for _, a := range l.Attempts {
			if !a.class().is(kindAuthor) || a.Role != config.RoleImplementer {
				continue
			}
			switch a.Outcome {
			case outcomeDone, outcomeChecksFailed, outcomeNoProgress:
				m.ReachedCheck++
			}
			if a.Outcome == outcomeDone && a.Rounds == 1 {
				m.PassedFirst++
			}
			m.Rounds += a.Rounds
			if !a.Resumed {
				m.FreshStarts++
			}
		}
	}
	return m
}
