package ledger

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

// Outcomes of an attempt. An escalated entry is not an attempt: it records that
// the issue is Action needed, and the released entry after it that the
// maintainer removed the label. Limits count only what follows a release. A
// stuck entry is the retired form of a hold, read for old ledgers. An attempt
// that finished its role's work is done, whatever the role, unless its result is
// a verdict, which the outcome then names. Done alone therefore does not say
// that a head was delivered.
const (
	OutcomePushing       = "pushing"        // checked head awaiting push settlement
	OutcomeRaised        = "raised"         // hold awaiting its statement comment and label
	OutcomeDone          = "done"           // the role finished its work; author: checked delivery, including application to an unchanged head
	OutcomeNoChanges     = "no_changes"     // author: reported done but changed nothing
	OutcomeChecksFailed  = "checks_failed"  // author: round limit reached with failing checks
	OutcomeNoProgress    = "no_progress"    // author: the same failure twice in a row
	OutcomeMet           = "met"            // planner or implementer: Done-when met, evidence checked
	OutcomeCompleted     = "completed"      // kindling: the issue was closed for a merge or a decision
	OutcomeMetUnchecked  = "met_unchecked"  // planner or implementer: Done-when met, evidence unchecked
	OutcomeFailed        = "failed"         // the harness failed or gave no valid result
	OutcomePushFailed    = "push_failed"    // the runner's push of a checked head did not land
	OutcomeTimeout       = "timeout"        // the runtime limit stopped it
	OutcomeGroomed       = "groomed"        // not an attempt: kindling filed a spike's follow-ups and moved its dependants
	OutcomeStopped       = "stopped"        // the operator cancelled it, or the role returned a need
	OutcomeAbandoned     = "abandoned"      // kindling exited with the attempt still running
	OutcomeVerified      = "verified"       // checker: verified the findings
	OutcomeApprove       = "approve"        // reviewer
	OutcomeChanges       = "changes"        // reviewer
	OutcomeDesign        = "design"         // reviewer: the fix needs a decision; a design's designer settles it, any other issue goes to triage
	OutcomeNotMechanical = "not_mechanical" // the mechanical job needs judgment
	OutcomeHolds         = "holds"          // rechecker: the review still applies to the rewritten head
	OutcomeStale         = "stale"          // rechecker: the rewrite could invalidate the review
	OutcomeStuck         = "stuck"          // not an attempt; see above
	OutcomeEscalated     = "escalated"      // not an attempt; see above
	OutcomeReleased      = "released"       // not an attempt; see above
	OutcomeDeferred      = "deferred"       // grants attempts by the rule in attemptAllowance
	OutcomeLinked        = "linked"         // records prerequisites without granting attempts
	OutcomeRefused       = "refused"        // kindling could not apply an unblock decision or link a stop
	OutcomeFilingRefused = "filing_refused" // merged filing still refused after hold release
	OutcomeReplanned     = "replanned"      // kindling: carried out a replan decision
	OutcomeRestored      = "restored"       // kindling restored the approved head after failed nit CI
	OutcomeRebased       = "rebased"        // not an attempt: kindling rebased From onto the base without conflicts
)

// Attempt is one ledger line.
type Attempt struct {
	CeilingDiagnosis  *CeilingDiagnosis              `json:"ceiling_diagnosis,omitempty"`
	DeliveryGrant     *issues.SpendStep              `json:"delivery_grant,omitempty"`
	DeliveryScope     string                         `json:"delivery_scope,omitempty"`
	SpendAtGrant      *issues.SpendOutcome           `json:"spend_at_grant,omitempty"`
	NarrowingEvidence *issues.SpendNarrowingEvidence `json:"narrowing_evidence,omitempty"`
	NarrowingVerdict  *issues.SpendVerdict           `json:"narrowing_verdict,omitempty"`
	RebaseJob         *RebaseJob                     `json:"rebase_job,omitempty"`
	ChecksReview      time.Time                      `json:"checks_review,omitzero"`
	Purpose           string                         `json:"purpose,omitempty"`            // purpose of the grant, retained across suspension
	SwitchInterrupted bool                           `json:"switch_interrupted,omitempty"` // legacy switch interruption, retained when reading old rows

	Answer         string               `json:"answer,omitempty"`
	Followups      []Followup           `json:"followups,omitempty"`
	Dependants     []int                `json:"dependants,omitempty"`
	Report         string               `json:"report,omitempty"`
	Filed          []int                `json:"filed,omitempty"`
	Resumed        bool                 `json:"resumed,omitempty"`
	Requirement    *RequirementJudgment `json:"requirement,omitempty"`
	Reversal       *RequirementReversal `json:"requirement_reversal,omitempty"`
	Need           *Need                `json:"need,omitempty"`
	Nit            bool                 `json:"nit,omitempty"`
	Refused        bool                 `json:"refused,omitempty"` // ended on a result refusal rather than a harness or check failure
	Candidates     int                  `json:"candidates,omitempty"`
	Instances      []Instance           `json:"instances,omitempty"`
	Trigger        string               `json:"trigger,omitempty"`
	Role           string               `json:"role"`
	Profile        string               `json:"profile"`
	Session        string               `json:"session,omitempty"`
	Outcome        string               `json:"outcome"`
	Detail         string               `json:"detail,omitempty"` // need summary, failure or deferral reason
	Met            *MetEvidence         `json:"met,omitempty"`
	Completion     *Completion          `json:"completion,omitempty"`
	Rounds         int                  `json:"rounds,omitempty"`
	FixRounds      *int                 `json:"fix_rounds,omitempty"`    // further check-driven rounds, excluding result repairs
	Plan           bool                 `json:"plan,omitempty"`          // reviewer: reviewed a plan, not a head, in an earlier ledger
	Head           string               `json:"head,omitempty"`          // commit pushed or reviewed
	From           string               `json:"from,omitempty"`          // rebased or mechanical: the head it rewrote
	RebaseRepair   *time.Time           `json:"rebase_repair,omitempty"` // rebase delivery: failed fixer's identity, zero if none, nil for older records
	GroupFailed    []github.Job         `json:"group_failed,omitempty"`  // merge-group jobs that failed on From before this rebase
	EnvID          string               `json:"env,omitempty"`
	Turns          []ExecutionEvidence  `json:"turns,omitempty"` // one entry per launch of the attempt
	Cost           float64              `json:"cost"`
	CostIncomplete bool                 `json:"cost_incomplete"`           // at least one launch supplied incomplete usage
	CostUnverified bool                 `json:"cost_unverified,omitempty"` // written before launches recorded completeness: the recorded cost may be partial
	Started        time.Time            `json:"started"`
	Usage          []ModelUsage         `json:"usage,omitempty"` // tokens and rates for this attempt
	// SessionUsage is the session's cumulative usage per model when the
	// attempt ended: the baseline for pricing a later resume of it.
	SessionUsage  []agent.Usage     `json:"session_usage,omitempty"`
	OtherModels   []string          `json:"other_models,omitempty"`    // models used besides the profile's
	Triage        *Triage           `json:"triage,omitempty"`          // triager: the decision
	Unchanged     bool              `json:"unchanged,omitempty"`       // author applied the plan without writing a head
	KeptPRSummary *string           `json:"kept_pr_summary,omitempty"` // checked delivery can recover its PR opening or edit
	KeptPRTitle   string            `json:"kept_pr_title,omitempty"`   // empty for deliveries recorded without a title
	PlanStarted   time.Time         `json:"plan_started,omitzero"`     // plan applied by an author or judged by a reviewer
	TriageTarget  *TriageTarget     `json:"triage_target,omitempty"`
	ClosureFor    time.Time         `json:"closure_for,omitzero"`
	Replan        *ReplanCompletion `json:"replan,omitempty"`
	Blocker       int               `json:"blocker,omitempty"` // legacy deferrals
	Blockers      []int             `json:"blockers,omitempty"`
	// ReleasedBlockers are the recorded blockers that a later decision on the
	// blocker stopped this issue waiting for, open or not.
	ReleasedBlockers []int `json:"released_blockers,omitempty"`
	// Final marks a stuck entry triage has no further say in, or a final triage.
	Final     bool       `json:"final,omitempty"`
	Statement *Statement `json:"statement,omitempty"` // the statement for a raised or held issue, or the one a diagnosis came before
	PR        int        `json:"pr,omitempty"`        // original pull request of the hold or pull request the architecture attempt reviews
	// AdditionalHoldPRs lists the pull requests later seen open with the hold
	// label. They keep the hold in force with PR. Numbers are only appended.
	AdditionalHoldPRs []int `json:"additional_hold_prs,omitempty"`

	ContinuesCodeHead bool `json:"continues_code_head,omitempty"` // author continued a head that owes code review

	// Decisions is the complete implementer account, including an empty list.
	// Nil is also readable for attempts recorded before the account existed.
	Decisions       []roles.DecisionGroup   `json:"decisions,omitzero"`
	DecisionAccount *spread.DecisionAccount `json:"decision_account,omitempty"`
	Consolidated    []string                `json:"consolidated,omitempty"`
	Ownership       *OwnershipAccount       `json:"ownership,omitempty"`

	SpreadDiscarded  []roles.DecisionSite `json:"spread_discarded,omitempty"`
	SpreadCandidates []spread.Candidate   `json:"spread_candidates,omitempty"`
	SpreadAnswers    []roles.SpreadAnswer `json:"spread_answers,omitempty"`
	JudgedLines      []string             `json:"judged_lines,omitempty"` // trimmed added lines, in instance order
}

func (a *Attempt) UnmarshalJSON(data []byte) error {
	type entry Attempt
	if err := json.Unmarshal(data, (*entry)(a)); err != nil {
		return err
	}
	var evidence struct {
		CostIncomplete *bool `json:"cost_incomplete"`
	}
	if err := json.Unmarshal(data, &evidence); err != nil {
		return err
	}
	if evidence.CostIncomplete == nil {
		if a.SwitchInterrupted {
			a.CostIncomplete = true
		} else {
			a.CostUnverified = true
		}
	}
	switch a.Outcome {
	case "blocked":
		a.Stop(Need{Kind: NeedPrerequisite, Summary: OneLine(a.Detail, 120), What: a.Detail})
	case "planned", "triaged", "diagnosed", "scouted": // names stored ledgers give done
		a.Outcome = OutcomeDone
	}
	return nil
}

func (a *Attempt) Stop(n Need) {
	a.Outcome, a.Detail, a.Need = OutcomeStopped, n.Summary, &n
}

func (a Attempt) OperatorStopped() bool {
	return a.Outcome == OutcomeStopped && a.Need == nil
}

const PrepareFailedPrefix = "prepare failed: "

// FailedPreparation identifies the delivery ledger entry written before any
// model launch, including entries already persisted with this detail prefix.
func (a Attempt) FailedPreparation() bool {
	return a.Outcome == OutcomeFailed && Writes(a.Role) &&
		a.Rounds == 0 && len(a.Turns) == 0 && a.Session == "" &&
		a.Cost == 0 && len(a.Usage) == 0 && strings.HasPrefix(a.Detail, PrepareFailedPrefix)
}

// MetEvidence is the default-branch evidence reported by the attempt.
type MetEvidence struct {
	Account   string   `json:"account"`
	Refs      []string `json:"refs"`
	Unchecked string   `json:"unchecked,omitempty"`
	Closed    bool     `json:"closed,omitempty"` // legacy completion, kept for old ledgers
}

func (a Attempt) CompletedIssue() bool {
	return a.Outcome == OutcomeCompleted || a.Outcome == OutcomeMet && a.Met != nil && a.Met.Closed
}

type ModelUsage struct {
	Tokens        agent.Usage `json:"tokens"`
	Price         agent.Price `json:"price"`
	FallbackModel string      `json:"fallback_model,omitempty"`
}

func AddTokens(total *agent.Usage, delta agent.Usage) {
	total.Input += delta.Input
	total.CacheRead += delta.CacheRead
	total.CacheWrite += delta.CacheWrite
	total.Output += delta.Output
}

func (a *Attempt) RecordedBlockers() []int {
	switch a.Outcome {
	case OutcomeDeferred, OutcomeLinked:
		return mergeBlockers(a.Blockers, a.Blocker)
	case OutcomeReplanned:
		if a.Replan != nil {
			return mergeBlockers(slices.Concat(a.Blockers, a.Replan.Blockers), a.Blocker, a.Replan.Blocker)
		}
		return mergeBlockers(a.Blockers, a.Blocker)
	default:
		return nil
	}
}

func (a *Attempt) unreleasedBlockers() []int {
	return slices.DeleteFunc(a.RecordedBlockers(), func(n int) bool {
		return slices.Contains(a.ReleasedBlockers, n)
	})
}

// SpendCoverage reports whether the attempt's cost is unknown, and whether its
// recorded figure is inexact, which an unknown one also is.
func (a Attempt) SpendCoverage() (unknown, inexact bool) {
	unknown = a.Outcome == OutcomeAbandoned || (a.Cost == 0 && len(a.Usage) == 0) || a.CostIncomplete
	inexact = unknown || a.CostUnverified
	for _, usage := range a.Usage {
		inexact = inexact || usage.FallbackModel != ""
	}
	return unknown, inexact
}
