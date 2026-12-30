package control

import (
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

func (s *Kindling) cascade() decide.Cascade {
	return decide.Cascade{Jobs: s.jobs, Rules: decide.RulesFrom(s.config(), s.id.defaultBranch)}
}

// Triageable is the package function under the configured limits.
func (s *Kindling) Triageable(o issue.Snapshot) bool { return decide.Triageable(o, s.config().Limits) }
