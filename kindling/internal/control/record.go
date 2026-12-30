package control

import (
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// labelMaintainerMerge shows on a pull request that it changes kindling, so
// it merges only once the maintainer approves it. Kindling writes it from the
// changed paths and never decides anything from it.
const labelMaintainerMerge = "kindling/maintainer-merge"

// ownsPath reports causes that already name the step only the maintainer can
// take. No diagnosis or ceiling recovery overrules them. Add new causes that
// only the maintainer can act on here. Each caller handles harness failures itself.
func ownsPath(cause string) bool {
	switch cause {
	case ledger.CauseNeed, ledger.CauseParent, ledger.CauseUnassignedDrafts, ledger.CauseSpend, ledger.CauseCeiling, ledger.CauseDesignReview:
		return true
	default:
		return false
	}
}

func attemptAllowance(l ledger.Ledger, role string, base int, openBlockers []int) int {
	if l.CeilingRemainder() != nil {
		if role == config.RolePlanner {
			return 1
		}
		return 2
	}
	credited := map[time.Time]bool{}
	for _, a := range l.SinceRelease() {
		if a.Outcome == ledger.OutcomeDeferred && a.CeilingDiagnosis == nil && role != config.RolePlanner {
			blockers := a.RecordedBlockers()
			switch {
			case len(blockers) == 0:
				base++
			case !slices.ContainsFunc(blockers, func(n int) bool { return slices.Contains(openBlockers, n) }):
				base += 2
			}
		}
		if a.Replan == nil || credited[a.Replan.TriageStarted] {
			continue
		}
		credited[a.Replan.TriageStarted] = true
		switch role {
		case config.RolePlanner:
			base++
		case config.RoleImplementer:
			base++
			if len(a.RecordedBlockers()) > 0 {
				base++
			}
		}
	}
	return base
}
