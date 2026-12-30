package control

import (
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
)

// rules is the configuration in force, as the rule reads it.
func (s *Kindling) rules() decide.Rules {
	cfg := s.config()
	_, diagnoser := cfg.Roles[config.RoleDiagnoser]
	return decide.Rules{
		Limits:             cfg.Limits,
		QueueConfigured:    cfg.Merge.Queue,
		DefaultBranch:      s.id.defaultBranch,
		MinAdded:           cfg.Architecture.MinAdded,
		RerunLines:         cfg.Architecture.RerunLines,
		NoRequirementJudge: len(cfg.Roles[config.RoleRequirementJudge].Profiles) == 0,
		NoDiagnoser:        !diagnoser,
	}
}

func (s *Kindling) cascade() decide.Cascade {
	return decide.Cascade{Jobs: s.jobs, Rules: s.rules()}
}

// jobName is what status shows for a step's job, and what a suspended run
// records it as.
func jobName(o observe.Observation, k decide.ActionKind) string {
	switch k {
	case decide.ActReview:
		if o.ReviewRole() == config.RoleRiskyReviewer {
			return "risky-review"
		}
	case decide.ActArchReview:
		return "architecture"
	case decide.ActJudgeRisk:
		return "risk"
	case decide.ActJudgeRequirement:
		return "requirement judge"
	case decide.ActDiagnose:
		return "diagnosis"
	case decide.ActAssessEpicSplit:
		return "epic split designer"
	case decide.ActAssessClosure:
		return "closure designer"
	}
	return k.String()
}

// Triageable is the package function under the configured limits.
func (s *Kindling) Triageable(o issue.Snapshot) bool { return decide.Triageable(o, s.config().Limits) }
