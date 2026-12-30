package issue

import "github.com/katl-dev/orchestrator/kindling/internal/config"

// BriefState keys the brief of a job's agent in SuspendedJob.State. Records
// written before keyed state hold it in SuspendedJob.Brief.
const BriefState = "brief"

// GrantPurpose is the grant an attempt runs under when it names none.
func GrantPurpose(a Attempt) string {
	switch {
	case a.Role == config.RoleRequirementJudge:
		return config.RoleRequirementJudge
	case a.Role == config.RoleDiagnoser:
		return "diagnosis"
	case !a.ClosureFor.IsZero():
		return "closure-assessment"
	case a.Final && a.Role == config.RoleTriager:
		return "final-triage"
	default:
		return "ordinary"
	}
}
