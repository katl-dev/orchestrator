package status

import (
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Measures describes the work on issues seen to merge during this process.
type Measures struct {
	Merged                    int
	Cost                      float64
	ReachedCheck, PassedFirst int
	Rounds                    int
	FreshStarts               int
}

// Measure totals the ledgers of merged issues, keyed by issue number.
func Measure(ledgers map[int]ledger.Ledger) Measures {
	m := Measures{Merged: len(ledgers)}
	for _, l := range ledgers {
		m.Cost += l.TotalSpend()
		for _, a := range l.Attempts {
			if !a.Class().Is(ledger.KindAuthor) || a.Role != config.RoleImplementer {
				continue
			}
			switch a.Outcome {
			case ledger.OutcomeDone, ledger.OutcomeChecksFailed, ledger.OutcomeNoProgress:
				m.ReachedCheck++
			}
			if a.Outcome == ledger.OutcomeDone && a.Rounds == 1 {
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
