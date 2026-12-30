package author

import (
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Choose picks the profile for the next attempt of the authoring role and
// the session to resume, if any. Each unfinished attempt steps up once, with
// one timeout grace per profile. A fix round after a successful attempt resumes
// that attempt's session when its harness can, so its cache is still warm.
func Choose(l ledger.Ledger, role string, profiles []string, canResume func(profile string) bool) (profile, resume string) {
	cur := l.Current()
	var last *ledger.Attempt
	start := 0
	for i := len(cur) - 1; i >= 0; i-- {
		a := &cur[i]
		if !ledger.Authored(*a, role) {
			continue
		}
		if last == nil {
			last = a
		}
		if a.Outcome == ledger.OutcomeDone {
			start = i + 1
			break
		}
	}

	steps := 0
	timedOut := make(map[string]bool)
	for _, a := range cur[start:] {
		if !ledger.Authored(a, role) || a.Class().OperatorStopped {
			continue
		}
		if a.Outcome == ledger.OutcomeTimeout && !timedOut[a.Profile] {
			timedOut[a.Profile] = true
			continue
		}
		steps++
	}
	profile = profiles[min(steps, len(profiles)-1)]
	if last != nil && last.Outcome == ledger.OutcomeDone && last.Profile == profile && last.Session != "" && canResume(profile) {
		resume = last.Session
	}
	return profile, resume
}
