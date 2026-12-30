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

// Cascade is the rule with what it decides under. A branch that chooses a model
// job builds it, with its order, onto the action. It only holds the jobs and the
// rules: deciding does no I/O.
type Cascade struct {
	Jobs  Jobs
	Rules Rules
}

// Rules is the configuration the rule reads.
type Rules struct {
	Limits          config.Limits
	QueueConfigured bool
	DefaultBranch   string
	MinAdded        int
	RerunLines      int // minimum PR size for reruns after an earlier judgment
	// NoRequirementJudge and NoDiagnoser say no profile is configured for the role.
	NoRequirementJudge bool
	NoDiagnoser        bool
}

// Jobs are the values the steps that a model does are built from.
type Jobs struct {
	Implement   *implement.Job
	Fix         *fix.Job
	Rebase      *rebase.Job
	Nits        *nits.Job
	RestoreNits *nits.RestoreJob
	Plan        *plan.Job
	Scout       *scout.Job
	ArchReview  *architecture.Job
	Risk        *risk.Job
	Review      *reviewjob.Job
	Recheck     *recheck.Job
	Triage      *triage.Job
	Diagnose    *diagnose.Job
	Requirement *requirement.Job
	Grouping    *epicsplit.Job
	Closure     *closure.Job
}

// Repair is what a change to an open pull request answers, which its stage
// names.
type Repair int

const (
	RepairNone Repair = iota
	RepairFindings
	RepairCI
)

// implementStep has the author write the change, on an open pull request to
// answer fix.
func (c Cascade) implementStep(reason string, fix *issue.Fix, freshAuthor bool) Action {
	act := Action{Kind: ActImplement, Reason: reason, Job: c.Jobs.Implement.With(implement.Order{Fix: fix, FreshAuthor: freshAuthor})}
	switch {
	case fix == nil:
	case len(fix.CI) > 0 || fix.Group:
		act.Repairs = RepairCI
	default:
		act.Repairs = RepairFindings
	}
	return act
}

// withFreshAuthor has an implement step start the author's session anew. Any
// other step is returned as it is.
func (c Cascade) withFreshAuthor(act Action, fix *issue.Fix) Action {
	if act.Kind != ActImplement {
		return act
	}
	return c.implementStep(act.Reason, fix, true)
}

func (c Cascade) fixStep(reason string, in issue.Fix) Action {
	return Action{Kind: ActFix, Reason: reason, Job: c.Jobs.Fix.With(fix.Order{Fix: in})}
}

// rebaseStep is admitted without a slot, which a rebase takes only around its
// agents. escalated has the author resolve what the resolver could not.
func (c Cascade) rebaseStep(reason string, escalated bool) Action {
	return Action{Kind: ActRebase, Reason: reason, Escalated: escalated, Job: c.Jobs.Rebase, Free: true}
}

// triageStep runs a triage on the order's terms, for the order's reason.
func (c Cascade) triageStep(order triage.Order) Action {
	return Action{Kind: ActTriage, Reason: order.Reason, Restricted: order.Restricted, Job: c.Jobs.Triage.With(order)}
}

// ordinaryTriageStep is a triage that is final once the issue's allowance is
// spent.
func (c Cascade) ordinaryTriageStep(o Facts, limits config.Limits, reason string) Action {
	return c.triageStep(triage.Order{Reason: reason, Final: !Triageable(o.Snapshot, limits)})
}
