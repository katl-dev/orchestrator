package decide

import "github.com/katl-dev/orchestrator/kindling/internal/config"

// RulesFrom is the configuration in force, as the rule reads it.
func RulesFrom(cfg *config.Config, defaultBranch string) Rules {
	diagnoser := len(cfg.Roles[config.RoleDiagnoser].Profiles) > 0
	return Rules{
		Limits:             cfg.Limits,
		QueueConfigured:    cfg.Merge.Queue,
		DefaultBranch:      defaultBranch,
		MinAdded:           cfg.Architecture.MinAdded,
		RerunLines:         cfg.Architecture.RerunLines,
		NoRequirementJudge: len(cfg.Roles[config.RoleRequirementJudge].Profiles) == 0,
		NoDiagnoser:        !diagnoser,
	}
}

// JobName is what status shows for a step's job, and what a suspended run
// records it as.
func JobName(o Facts, k ActionKind) string {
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
