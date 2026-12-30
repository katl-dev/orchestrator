package control

import (
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/architecture"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/closure"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/diagnose"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/epicsplit"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/fix"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/implement"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/nits"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/plan"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/rebase"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/recheck"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/requirement"
	reviewjob "github.com/katl-dev/orchestrator/kindling/internal/control/jobs/review"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/risk"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/scout"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/triage"
)

// cascade is derive with the job values its steps are built from. A branch
// that chooses a model job builds it, with its order, onto the action. The
// cascade only holds the jobs and which roles are unavailable: deciding does no
// I/O.
type cascade struct {
	jobs               jobSet
	noRequirementJudge bool // no profile is configured for the role
	noDiagnoser        bool
}

type jobSet struct {
	implement   *implement.Job
	fix         *fix.Job
	rebase      *rebase.Job
	nits        *nits.Job
	restoreNits *nits.RestoreJob
	plan        *plan.Job
	scout       *scout.Job
	archReview  *architecture.Job
	risk        *risk.Job
	review      *reviewjob.Job
	recheck     *recheck.Job
	triage      *triage.Job
	diagnose    *diagnose.Job
	requirement *requirement.Job
	grouping    *epicsplit.Job
	closure     *closure.Job
}

func (s *Kindling) cascade() cascade {
	roles := s.config().Roles
	_, diagnoser := roles[config.RoleDiagnoser]
	return cascade{noRequirementJudge: len(roles[config.RoleRequirementJudge].Profiles) == 0, noDiagnoser: !diagnoser, jobs: jobSet{
		implement: s.implement, fix: s.fix, rebase: s.rebase, nits: s.nits, restoreNits: s.restoreNits,
		plan: s.plan, scout: s.scout, archReview: s.archReview, risk: s.risk, review: s.review, recheck: s.recheck,
		triage: s.triage, diagnose: s.diagnose, requirement: s.requirement, grouping: s.grouping, closure: s.closure,
	}}
}

// repair is what a change to an open pull request answers, which its stage
// names.
type repair int

const (
	repairNone repair = iota
	repairFindings
	repairCI
)

// implementStep has the author write the change, on an open pull request to
// answer fix.
func (c cascade) implementStep(reason string, fix *issue.Fix, freshAuthor bool) action {
	act := action{kind: actImplement, reason: reason, job: c.jobs.implement.With(implement.Order{Fix: fix, FreshAuthor: freshAuthor})}
	switch {
	case fix == nil:
	case len(fix.CI) > 0 || fix.Group:
		act.repairs = repairCI
	default:
		act.repairs = repairFindings
	}
	return act
}

// withFreshAuthor has an implement step start the author's session anew. Any
// other step is returned as it is.
func (c cascade) withFreshAuthor(act action, fix *issue.Fix) action {
	if act.kind != actImplement {
		return act
	}
	return c.implementStep(act.reason, fix, true)
}

func (c cascade) fixStep(reason string, in issue.Fix) action {
	return action{kind: actFix, reason: reason, job: c.jobs.fix.With(fix.Order{Fix: in})}
}

// rebaseStep is admitted without a slot, which a rebase takes only around its
// agents. escalated has the author resolve what the resolver could not.
func (c cascade) rebaseStep(reason string, escalated bool) action {
	return action{kind: actRebase, reason: reason, escalated: escalated, job: c.jobs.rebase, free: true}
}

// triageStep runs a triage on the order's terms, for the order's reason.
func (c cascade) triageStep(order triage.Order) action {
	return action{kind: actTriage, reason: order.Reason, restricted: order.Restricted, job: c.jobs.triage.With(order)}
}

// ordinaryTriageStep is a triage that is final once the issue's allowance is
// spent.
func (c cascade) ordinaryTriageStep(o observed, limits config.Limits, reason string) action {
	return c.triageStep(triage.Order{Reason: reason, Final: !triageable(o.Snapshot, limits)})
}

// jobName is what status shows for a step's job, and what a suspended run
// records it as.
func jobName(o observed, k actionKind) string {
	switch k {
	case actReview:
		if o.ReviewRole() == config.RoleRiskyReviewer {
			return "risky-review"
		}
	case actArchReview:
		return "architecture"
	case actJudgeRisk:
		return "risk"
	case actJudgeRequirement:
		return "requirement judge"
	case actDiagnose:
		return "diagnosis"
	case actAssessEpicSplit:
		return "epic split designer"
	case actAssessClosure:
		return "closure designer"
	}
	return k.String()
}
