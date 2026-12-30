package control

import (
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// rules is the configuration in force, as the rule reads it.
func (s *Kindling) rules() Rules {
	cfg := s.config()
	_, diagnoser := cfg.Roles[config.RoleDiagnoser]
	return Rules{
		Limits:             cfg.Limits,
		QueueConfigured:    cfg.Merge.Queue,
		DefaultBranch:      s.defaultBranch,
		MinAdded:           cfg.Architecture.MinAdded,
		RerunLines:         cfg.Architecture.RerunLines,
		NoRequirementJudge: len(cfg.Roles[config.RoleRequirementJudge].Profiles) == 0,
		NoDiagnoser:        !diagnoser,
	}
}

func (s *Kindling) cascade() Cascade {
	return Cascade{Jobs: s.jobs, Rules: s.rules()}
}

// jobName is what status shows for a step's job, and what a suspended run
// records it as.
func jobName(o Observation, k ActionKind) string {
	switch k {
	case ActReview:
		if o.ReviewRole() == config.RoleRiskyReviewer {
			return "risky-review"
		}
	case ActArchReview:
		return "architecture"
	case ActJudgeRisk:
		return "risk"
	case ActJudgeRequirement:
		return "requirement judge"
	case ActDiagnose:
		return "diagnosis"
	case ActAssessEpicSplit:
		return "epic split designer"
	case ActAssessClosure:
		return "closure designer"
	}
	return k.String()
}

// Triageable is the package function under the configured limits.
func (s *Kindling) Triageable(o issue.Snapshot) bool { return Triageable(o, s.config().Limits) }
