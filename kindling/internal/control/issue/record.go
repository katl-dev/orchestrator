package issue

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

// These markers identify Kindling displays, a maintainer's closing input,
// and the draft for which Kindling filed an issue.
const (
	KindClosure         = "closure"
	KindClosingPending  = "closingpending" // schedules recovery after the PR closes
	KindSplit           = "split"          // temporary scheduling marker in the source issue body
	KindPRClose         = "prclose"
	KindLedger          = "ledger"
	KindReview          = "review"
	KindPlan            = "plan"
	KindBlocked         = "blocked" // one comment saying which issue was linked as a blocker, or that kindling retries
	KindIngest          = "ingest"
	KindOrigin          = "origin"      // in the body of an issue kindling filed from a draft
	KindDraft           = "draft"       // in the comment on an issue that a draft repeats
	KindRequirement     = "requirement" // decision notice keyed by the author stop
	KindRequirementLink = "requirement-link"
	KindStatement       = "statement" // each comment saying what the maintainer must do
	KindPointer         = "pointer"   // points from a pull request to the hold statement
	KindReady           = "ready"     // a pull request comment asking the maintainer to approve
	// KindClosing marks the comment with which kindling closes an issue it
	// accounts for. On a sub-issue closed as not planned it says the work was
	// done elsewhere, which keeps the closure from reading as a dropped
	// requirement; on a parent it lists the sub-issues.
	KindClosing = "closing"
	// KindDrafts identifies the display of an author attempt's draft set.
	KindDrafts = "drafts"
)

// MaxCommentBody is GitHub's limit on the length of a comment body.
const MaxCommentBody = 65536

// SpreadMerge pins checked author sites and correction cohorts to the squash
// so a window can join them to its first-parent observations.
type SpreadMerge struct {
	Revision  string                           `json:"revision"`
	Decisions []spread.CheckedDecision         `json:"decisions,omitempty"`
	Cohorts   map[string][]spread.HeadIdentity `json:"cohorts,omitempty"`
}

// Closing records moved work and decodes legacy closing markers.
type Closing struct {
	// Moved lists the issues that carry the closed issue's requirements. The
	// parent closes only once each is closed.
	Moved []int `json:"moved,omitempty"`
}

// Ready marks the request to approve one change. Author is the Started of the
// attempt that wrote the head, which a rebase keeps, and Change identifies the
// diff against the default branch, so a rebase that keeps the diff is not asked
// about again and a head whose diff differs is. Records written before Change
// existed have none, so their pull requests are asked about once more.
type Ready struct {
	PlanStarted time.Time `json:"plan_started,omitzero"`
	Author      time.Time `json:"author"`
	Change      string    `json:"change,omitempty"`
}

func (r Ready) Key() string {
	key := TimeKey(r.Author)
	if !r.PlanStarted.IsZero() {
		key += ":" + TimeKey(r.PlanStarted)
	}
	if r.Change != "" {
		key += ":" + r.Change
	}
	return key
}

func MarkerPrefix(kind string) string { return "<!-- kindling:" + kind + " " }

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

const (
	NeedEnvironment  = "environment"
	NeedHandover     = "handover"
	NeedPrerequisite = "prerequisite"
	NeedDesign       = "design"
	NeedSplit        = "split"
	NeedMaintainer   = "maintainer"
)

// Need records why an attempt stopped.
//
// Deliberate duplication: kindling/roles/planner.md and kindling/roles/triager.md
// also describe the first part and remainder of a split request. Generate the
// shared field descriptions from one definition if changes to the split fields
// leave the Go comments and role instructions out of sync.
type Need struct {
	Kind     string   `json:"kind"`            // environment, handover, prerequisite, design, split or maintainer
	Summary  string   `json:"summary"`         // one line, at most 120 characters (split: the first part's title)
	What     string   `json:"what"`            // what is missing and what was tried (handover: approaches and failures, split: first part with its Done-when)
	Why      string   `json:"why"`             // why this attempt cannot provide it (handover: conclusions, split: why the parts can land separately)
	Issue    int      `json:"issue"`           // the issue that provides it, or 0
	Tools    []string `json:"tools"`           // environment: command names expected on PATH
	State    string   `json:"state"`           // handover: what in the worktree works, what fails and how to show it. Split: what remains on the source issue
	Suggest  string   `json:"suggest"`         // handover: retry, design or split
	Category string   `json:"category"`        // maintainer: as Statement.Category
	Scope    string   `json:"scope,omitempty"` // requirement: local or reserved
	Do       string   `json:"do"`              // maintainer: the steps
	Built    bool     `json:"built"`           // handover: kindling composed it, because the agent gave none
}

const (
	KindScout          = "scout"
	KindArchitecture   = "architecture"
	OutcomeStructured  = "structured"
	OutcomeRestructure = "restructure"
	OutcomeMore        = "more"
	ScoutAdded         = "added"
	ScoutConsolidate   = "consolidate"
	ScoutMore          = "more"
	ScoutUnrecorded    = "unrecorded"
)

// Attempt is one ledger line.
type Attempt struct {
	CeilingDiagnosis  *CeilingDiagnosis `json:"ceiling_diagnosis,omitempty"`
	Purpose           string            `json:"purpose,omitempty"`            // purpose of the grant, retained across suspension
	SwitchInterrupted bool              `json:"switch_interrupted,omitempty"` // at most one switch interruption per attempt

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

	SpreadDiscarded  []roles.DecisionSite `json:"spread_discarded,omitempty"`
	SpreadCandidates []spread.Candidate   `json:"spread_candidates,omitempty"`
	SpreadAnswers    []roles.SpreadAnswer `json:"spread_answers,omitempty"`
	JudgedLines      []string             `json:"judged_lines,omitempty"` // trimmed added lines, in instance order
}

// CoveredPRs returns the pull requests recorded for the hold, starting with PR
// when set. PR remains the original pull request as later ones are added.
func (a *Attempt) CoveredPRs() []int {
	return issues.CoveredHoldPRs(a.PR, a.AdditionalHoldPRs)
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

type attemptKind int

const (
	KindAuthor attemptKind = iota
	KindReviewAttempt
	KindJudge
	KindMechanical
	KindNit
	KindClosureAttempt
	KindKindling
	numAttemptKinds
)

type attemptClass struct {
	kind            attemptKind
	OperatorStopped bool
}

// Class derives the kind from the ledger's existing fields. Job marks take
// precedence over the role because they can reuse roles that do other work.
func (a Attempt) Class() attemptClass {
	c := attemptClass{OperatorStopped: a.OperatorStopped()}
	switch {
	case a.Nit:
		c.kind = KindNit
	case !a.ClosureFor.IsZero() || a.Purpose == PurposeEpicSplit:
		c.kind = KindClosureAttempt
	case a.Role == RoleKindling:
		c.kind = KindKindling
	case MechanicalRole(a.Role):
		c.kind = KindMechanical
	case Reviews(a.Role):
		c.kind = KindReviewAttempt
	case config.Declared(a.Role).Judges:
		c.kind = KindJudge
	default:
		c.kind = KindAuthor
	}
	return c
}

func (c attemptClass) Is(kinds ...attemptKind) bool {
	return slices.Contains(kinds, c.kind)
}

func (c attemptClass) Active(kinds ...attemptKind) bool {
	return !c.OperatorStopped && c.Is(kinds...)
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

// Statement is what the maintainer is told when an issue becomes Action
// needed. A hold the maintainer applied by hand has only Cause and Raised.
type Statement struct {
	Summary  string    `json:"summary"`  // one line: what is missing
	Blocks   string    `json:"blocks"`   // what cannot proceed and what was tried
	Why      string    `json:"why"`      // why the orchestrator cannot resolve it
	Do       string    `json:"do"`       // the steps
	Category string    `json:"category"` // access, spend, requirement, outside or installation
	Cause    string    `json:"cause"`    // one of the cause constants
	Raised   time.Time `json:"raised"`   // Started of the ledger entry that raised it: the comment's key
	URL      string    `json:"url"`      // the statement comment
}

const (
	CauseNeed     = "need"
	CauseStopped  = "stopped"
	CauseTriage   = "triage"
	CauseHarness  = "harness"
	CauseRefused  = "refused" // attempts ran and kindling refused their results
	CauseDelivery = "delivery"
	CauseBudget   = "budget"
	CauseSpend    = "spend"
	CauseCeiling  = "ceiling"
	CauseManual   = "manual"
	// CauseParent: a sub-issue was closed without being done.
	CauseParent = "parent"
	// CauseDrafts: the drafts of a merged design cannot be filed.
	CauseDrafts           = "drafts"
	CauseSpike            = "spike"
	CauseUnassignedDrafts = "unassigned-drafts"
	CauseDesignReview     = "design-review"
)

const (
	CategoryInstallation = "installation"
	CategoryRequirement  = "requirement"
	RequirementLocal     = "local"
	RequirementReserved  = "reserved"
)

// Triage is the triager's decision on how a blocked issue proceeds.
type Triage struct {
	Evidence string `json:"evidence,omitempty"`
	Action   string `json:"action"` // one of the triage constants
	Reason   string `json:"reason"` // what blocks the issue
	Summary  string `json:"summary,omitempty"`
	Why      string `json:"why,omitempty"`
	Do       string `json:"do,omitempty"`
	Category string `json:"category,omitempty"`
	Issue    int    `json:"issue"` // legacy existing decisions
	Title    string `json:"title"` // filing decisions: the issue to open
	Body     string `json:"body"`
	// Defect applies to filing decisions. An empty value in an older entry
	// counts as defectNone.
	Defect    string `json:"defect"`
	BlockedBy []int  `json:"blocked_by,omitempty"` // open prerequisites of the source or the filed issue
	// ReleaseDependants names open issues that wait on the source and need
	// nothing that stays on it. It applies to TriageSplit and TriageExisting.
	ReleaseDependants []int  `json:"release_dependants,omitempty"`
	Guidance          string `json:"guidance,omitempty"`
	MovedOutcome      string `json:"moved_outcome,omitempty"`
	ReplacementBody   string `json:"replacement_body,omitempty"`
	PRDisposition     string `json:"pr_disposition,omitempty"`
	KindlingChange    bool   `json:"kindling_change"`
}

const (
	TriageClose      = "close_issue"
	TriageChange     = "change"
	TriageRedo       = "redo"
	TriageSplit      = "split"
	PrKeep           = "keep"
	PrClose          = "close"
	TriageRetry      = "retry"      // nothing blocks it any more
	TriageExisting   = "existing"   // open issues resolve it
	TriageTask       = "task"       // a new task resolves it
	TriageDesign     = "design"     // a new design issue resolves it
	TriageMaintainer = "maintainer" // only the maintainer can
)

func (t Triage) Replans() bool {
	return t.Action == TriageChange || t.Action == TriageRedo || t.Action == TriageSplit
}

func (t Triage) ExistingBlockers() []int {
	return mergeBlockers(t.BlockedBy, t.Issue)
}

var (
	blockedBySummary = regexp.MustCompile(`^Blocked by #\d+(, #\d+)*:`)
	issueNumber      = regexp.MustCompile(`#(\d+)`)
)

// NamedIssues are the issues the need says provide what it lacks: its Issue and
// the numbers in a summary of the form "Blocked by #N, #M:", without the issue
// that stopped.
func (n Need) NamedIssues(self int) []int {
	var list []int
	if prefix := blockedBySummary.FindString(n.Summary); prefix != "" {
		for _, m := range issueNumber.FindAllStringSubmatch(prefix, -1) {
			if v, err := strconv.Atoi(m[1]); err == nil {
				list = append(list, v)
			}
		}
	}
	return slices.DeleteFunc(mergeBlockers(list, n.Issue), func(v int) bool { return v == 0 || v == self })
}

// mergeBlockers combines the list with any legacy singular fields, preserving
// order and treating zero as unset only for the singular fields.
func mergeBlockers(list []int, legacy ...int) []int {
	var blockers []int
	for _, n := range legacy {
		if n != 0 && !slices.Contains(blockers, n) {
			blockers = append(blockers, n)
		}
	}
	for _, n := range list {
		if !slices.Contains(blockers, n) {
			blockers = append(blockers, n)
		}
	}
	return blockers
}

// TriageTarget identifies the evidence shown to the triager. The controller
// supplies it independently of the model's choice of disposition.
type TriageTarget struct {
	AllowFiling      bool      `json:"allow_filing,omitempty"`
	ReplacementScope string    `json:"replacement_scope,omitempty"`
	SourceScope      string    `json:"source_scope,omitempty"`
	Stop             string    `json:"stop,omitempty"`
	PlanStarted      time.Time `json:"plan_started,omitzero"`
	PR               int       `json:"pr,omitempty"`
	Head             string    `json:"head,omitempty"`
}

type ReplanCompletion struct {
	TriageStarted time.Time `json:"triage_started"`
	Blocker       int       `json:"blocker,omitempty"`
	Blockers      []int     `json:"blockers,omitempty"`
	SplitPart     int       `json:"split_part,omitempty"` // evidence even if the part never blocked the source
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

// Replan finds the active replan decision, including across a release, and
// its successful planner entry. Closing the issue ends the replan.
func (l Ledger) Replan() (decision, planned *Attempt) {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := &l.Attempts[i]
		if a.CompletedIssue() {
			break
		}
		if a.Replan != nil {
			for j := i; j >= 0; j-- {
				d := &l.Attempts[j]
				if d.CompletedIssue() {
					break
				}
				// An entry can be its own decision: kindling's plan before triage.
				if d.Triage != nil && d.Started.Equal(a.Replan.TriageStarted) {
					return d, planned
				}
			}
			return nil, nil
		}
		if planned == nil && Authored(*a, config.RolePlanner) && a.Outcome == OutcomeDone {
			planned = a
		}
	}
	return nil, nil
}

func (l Ledger) PlanApplication(started time.Time) *Attempt {
	if started.IsZero() {
		return nil
	}
	for i := range l.Attempts {
		a := &l.Attempts[i]
		if a.Class().Is(KindAuthor) && a.Role == config.RoleImplementer && a.Outcome == OutcomeDone && a.Head != "" && a.PlanStarted.Equal(started) {
			return a
		}
	}
	return nil
}

// Triages counts the triager's attempts since the last release or legacy final
// hold, before credit for landed splits.
func (l Ledger) Triages() int { return l.RunsSinceRelease(config.RoleTriager) }

func (l Ledger) FinalLinks() int {
	n := 0
	for _, a := range l.triageWindow() {
		if a.Role == config.RoleTriager && a.Final && a.Outcome == OutcomeDone && a.Class().Active(KindJudge) &&
			a.Triage != nil && a.Triage.Action == TriageExisting {
			n++
		}
	}
	return n
}

// SplitParts returns the issue that stands for each applied split in the
// triage window, once per triager attempt even if its completion was replayed.
func (l Ledger) SplitParts() []int {
	partsByStart := map[time.Time]int{}
	var parts []int
	for _, a := range slices.Backward(l.triageWindow()) {
		if c := a.Replan; c != nil {
			key := c.TriageStarted.UTC()
			if partsByStart[key] == 0 {
				part := c.SplitPart
				if part == 0 {
					// Older completions identify a part only through a single blocker.
					if blockers := a.RecordedBlockers(); len(blockers) == 1 {
						part = blockers[0]
					}
				}
				partsByStart[key] = part
			}
		}
		if a.Role == config.RoleTriager && a.Purpose != PurposeCeilingTriage && a.Outcome == OutcomeDone && a.Triage != nil && a.Triage.Action == TriageSplit {
			key := a.Started.UTC()
			if part := partsByStart[key]; part > 0 {
				parts = append(parts, part)
				delete(partsByStart, key)
			}
		}
	}
	return parts
}

func (l Ledger) RunsSinceRelease(role string) int {
	n := 0
	for _, a := range l.triageWindow() {
		if a.Role == role && a.Class().Active(KindJudge) {
			n++
		}
	}
	return n
}

func (l Ledger) triageWindow() []Attempt {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := l.Attempts[i]
		if a.Outcome == OutcomeReleased || a.Outcome == OutcomeStuck && a.Final {
			return l.Attempts[i+1:]
		}
	}
	return l.Attempts
}

type Ceiling struct {
	Dollars float64 `json:"dollars"`
	Risky   bool    `json:"risky"`
}

type Ledger struct {
	Ceiling  *Ceiling  `json:"ceiling,omitempty"` // bound for the allowance and raised at most once on a risk mark
	Attempts []Attempt `json:"attempts"`
	// Writers holds head profiles from ledgers that recorded them separately.
	Writers map[string]string `json:"writers,omitempty"`
}

func (l Ledger) MergedInvestigation(head string) *Attempt {
	investigation, _ := l.Authorship(head, config.RoleInvestigator, true)
	current := l.SinceRelease()
	for i := range current {
		if &current[i] == investigation {
			return investigation
		}
	}
	return nil
}

// ReleasedFilingHold identifies the hold associated with the latest release.
func (l Ledger) ReleasedFilingHold(head string) bool {
	for i := len(l.Attempts) - 1; i > 0; i-- {
		if l.Attempts[i].Outcome != OutcomeReleased {
			continue
		}
		hold := l.Attempts[i-1]
		return hold.Outcome == OutcomeEscalated && hold.Head == head &&
			hold.Statement != nil && hold.Statement.Cause == CauseDrafts
	}
	return false
}

const RoleKindling = "kindling"

// Writes reports whether role's attempts change the worktree, and so can be
// the writer of a head.
func Writes(role string) bool {
	return config.Declared(role).Writes
}

// Current begins after the last deferral, release, completion or
// old hold, within the attempts SinceRelease returns. Profile choice and review
// rounds start fresh after a deferral; the allowance does not (see
// attemptAllowance).
func (l Ledger) Current() []Attempt {
	attempts := l.SinceRelease()
	for i := len(attempts) - 1; i >= 0; i-- {
		if attempts[i].Outcome == OutcomeDeferred || attempts[i].CompletedIssue() || attempts[i].Replan != nil && attempts[i].Purpose == PurposeCeilingTriage {
			return attempts[i+1:]
		}
	}
	return attempts
}

// SinceRelease returns the entries since the last release or legacy hold.
// Reopening an issue closed as met does not end it, so spending and the
// triage History carry across a reopen.
func (l Ledger) SinceRelease() []Attempt {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := l.Attempts[i]
		if a.Outcome == OutcomeReleased || a.Outcome == OutcomeStuck {
			return l.Attempts[i+1:]
		}
	}
	return l.Attempts
}

// RecordedSpend uses the cost saved at the time of each grant's launches.
func (l Ledger) RecordedSpend() float64 {
	return (Ledger{Attempts: l.SinceRelease()}).TotalSpend()
}

// LastGrant preserves the link to a blocker across holds and operator stops.
// An intervening attempt means the issue has already proceeded past the grant.
func (l Ledger) LastGrant() *Attempt {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := &l.Attempts[i]
		if a.Class().OperatorStopped {
			continue
		}
		switch a.Outcome {
		case OutcomeRaised, OutcomeEscalated, OutcomeReleased:
		default:
			return a
		}
	}
	return nil
}

// HeldBlockers returns the last grant's recorded blockers that have not been released.
func (l Ledger) HeldBlockers() []int {
	grant := l.LastGrant()
	if grant == nil {
		return nil
	}
	return grant.unreleasedBlockers()
}

// RecordedPrerequisites keeps evidence across releases because a release does
// not change what the kept head contains. The latest record of a blocker
// decides whether it counts.
func (l Ledger) RecordedPrerequisites() []int {
	var prerequisites []int
	for _, a := range l.Attempts {
		prerequisites = slices.DeleteFunc(prerequisites, func(n int) bool {
			return slices.Contains(a.ReleasedBlockers, n)
		})
		if a.Outcome != OutcomeDeferred && a.Outcome != OutcomeLinked {
			continue
		}
		blockers := a.unreleasedBlockers()
		prerequisites = mergeBlockers(slices.Concat(prerequisites, blockers))
	}
	return prerequisites
}

// Deferral returns the last deferral still waiting for an author and the
// triager's or diagnoser's decision that led to it, when the ledger holds it.
// A replan supersedes earlier guidance for the planner. A completion ends
// the deferral for every role.
func (l Ledger) Deferral(role string) (deferred, decision *Attempt) {
	attempts := l.SinceRelease()
	for i := len(attempts) - 1; i >= 0; i-- {
		a := &attempts[i]
		if a.Class().OperatorStopped {
			continue
		}
		if a.CompletedIssue() || Authored(*a, role) || role == config.RolePlanner && a.Outcome == OutcomeReplanned {
			return nil, nil
		}
		if a.Outcome == OutcomeDeferred {
			prior := Ledger{Attempts: attempts[:i]}.Last()
			if prior != nil && (prior.Role == config.RoleTriager || prior.Role == config.RoleDiagnoser) {
				return a, prior
			}
			return a, nil
		}
	}
	return nil, nil
}

func (l Ledger) LastIndex() int {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if !l.Attempts[i].Class().OperatorStopped && l.Attempts[i].Purpose != PurposeEpicSplit {
			return i
		}
	}
	return -1
}

func (l Ledger) Last() *Attempt {
	if i := l.LastIndex(); i >= 0 {
		return &l.Attempts[i]
	}
	return nil
}

// BeforeTriage is the ledger without the triage decisions, their assessments
// and refusals that end it, which is the history the stop being triaged left.
func (l Ledger) BeforeTriage() Ledger {
	for i := l.LastIndex(); i >= 0; i = l.LastIndex() {
		a := l.Attempts[i]
		if a.Role != config.RoleTriager && a.Outcome != OutcomeRefused && a.ClosureFor.IsZero() {
			break
		}
		l.Attempts = l.Attempts[:i]
	}
	return l
}

// ReleasedPrerequisite returns, when the ledger ends with the maintainer's
// release of a hold, the attempt whose prerequisite need led to that hold.
// Only the entries of the hold itself lie between them.
func (l Ledger) ReleasedPrerequisite() *Attempt {
	i := l.LastIndex()
	if i < 0 || l.Attempts[i].Outcome != OutcomeReleased {
		return nil
	}
	for i--; i >= 0; i-- {
		a := &l.Attempts[i]
		switch {
		case a.Class().OperatorStopped:
		case a.Outcome == OutcomeStopped || a.Outcome == OutcomeNotMechanical:
			if a.PrerequisiteStop() {
				return a
			}
			return nil
		case a.Outcome == OutcomeEscalated || a.Outcome == OutcomeRaised || a.Outcome == OutcomeRefused ||
			a.Role == config.RoleTriager || a.Role == config.RoleDiagnoser:
		default:
			return nil
		}
	}
	return nil
}

func (a *Attempt) PrerequisiteStop() bool {
	return a != nil && (a.Outcome == OutcomeStopped || a.Outcome == OutcomeNotMechanical) &&
		a.Class().Is(KindAuthor, KindReviewAttempt, KindJudge, KindMechanical, KindKindling) &&
		a.Need != nil && a.Need.Kind == NeedPrerequisite
}

func MechanicalRole(role string) bool {
	return config.Declared(role).Mechanical
}

// LinkedStops bounds waits introduced by mechanical jobs, which can run again
// on a new head without spending an author attempt.
func (l Ledger) LinkedStops(role string) int {
	var count int
	var previous *Attempt
	attempts := l.SinceRelease()
	for i := range attempts {
		a := &attempts[i]
		if a.Class().OperatorStopped {
			continue
		}
		if a.Outcome == OutcomeLinked && previous.PrerequisiteStop() && previous.Role == role {
			count++
		}
		previous = a
	}
	return count
}

func (l Ledger) Raised() bool {
	last := l.Last()
	return last != nil && last.Outcome == OutcomeRaised
}

// Escalated reports whether the ledger ends with a recorded hold.
func (l Ledger) Escalated() bool {
	last := l.Last()
	return last != nil && last.Outcome == OutcomeEscalated
}

func (l Ledger) TotalSpend() float64 {
	var s float64
	for _, a := range l.Attempts {
		s += a.Cost
	}
	return s
}

func HarnessFailure(outcome string) bool {
	return outcome == OutcomeFailed || outcome == OutcomeTimeout || outcome == OutcomeAbandoned
}

// TrailingHarnessFailures counts consecutive harness failures since the last
// reset and reports whether all were architectural refusals or spread-only
// failures. An operator stop leaves the streak in force.
func (l Ledger) TrailingHarnessFailures() (n int, onlyArchRefusals bool) {
	cur := l.Current()
	onlyArchRefusals = true
	for i := len(cur) - 1; i >= 0; i-- {
		if !cur[i].Class().Active(KindAuthor, KindReviewAttempt, KindJudge, KindMechanical, KindClosureAttempt, KindKindling) ||
			config.Declared(cur[i].Role).FailuresExempt {
			continue
		}
		// The finder completed its turn. The checker directly after it
		// accounts for the failed review, including when startup abandons
		// both checkpoints from one verification.
		if a := cur[i]; a.Class().Is(KindReviewAttempt) && i+1 < len(cur) {
			checker := cur[i+1]
			if checker.Role == config.RoleChecker && checker.Head == a.Head && checker.PlanStarted.Equal(a.PlanStarted) &&
				(a.Outcome == OutcomeFailed && a.Detail == CheckerFailedDetail ||
					a.Outcome == OutcomeAbandoned && checker.Outcome == OutcomeAbandoned) {
				continue
			}
		}
		if !HarnessFailure(cur[i].Outcome) || cur[i].Outcome == OutcomeTimeout && cur[i].Need != nil {
			break
		}
		n++
		// A mixed review still uses the duplicate review's harness-failure policy.
		onlyArchRefusals = onlyArchRefusals && (cur[i].ArchRefused() || len(cur[i].SpreadCandidates) > 0 && !cur[i].MixedArchReview())
	}
	return n, n > 0 && onlyArchRefusals
}

func (a Attempt) ArchRefused() bool {
	return a.Refused && (a.Role == config.RoleScout || a.Role == config.RoleArchitecture)
}

// MixedArchReview reports whether the attempt carries both repeated edits and
// scout duplicate candidates. Unlike a spread-only failure, a mixed failure
// leaves the duplicate candidates under their normal review and harness-failure policy.
func (a Attempt) MixedArchReview() bool {
	return len(a.SpreadCandidates) > 0 && a.Candidates > 0
}

// archRefusals counts refused architectural judge attempts for the kept change
// since the last successful architectural judge step in this plan.
func archRefusals(l Ledger, head string, scope time.Time) (n int, last *Attempt) {
	for i := range l.Attempts {
		a := &l.Attempts[i]
		if !a.PlanStarted.Equal(scope) {
			continue
		}
		switch {
		case a.Role == config.RoleScout && a.Outcome == OutcomeDone && a.Class().Is(KindJudge),
			a.Role == config.RoleArchitecture && (a.Outcome == OutcomeMore || a.ArchJudgment()) && a.Class().Is(KindJudge):
			n, last = 0, nil
		case a.ArchRefused() && a.Class().Active(KindJudge) && l.KeptChange(head, a.Head):
			n++
			last = a
		}
	}
	return n, last
}

func (l Ledger) IncompleteArchitecture(head string, scope time.Time) *Attempt {
	if n, last := archRefusals(l, head, scope); n >= MaxHarnessFailures {
		return last
	}
	return nil
}

func (a Attempt) ArchJudgment() bool {
	return a.Role == config.RoleArchitecture && (a.Outcome == OutcomeStructured || a.Outcome == OutcomeRestructure)
}

// TrailingPushFailures counts missed pushes in the current ledger since the
// last delivered head.
func (l Ledger) TrailingPushFailures() int {
	cur := l.Current()
	n := 0
	for i := len(cur) - 1; i >= 0; i-- {
		a := cur[i]
		if !a.Class().Is(KindAuthor, KindReviewAttempt, KindJudge, KindMechanical, KindClosureAttempt, KindKindling) {
			continue
		}
		switch a.Outcome {
		case OutcomeRestored:
			return n
		case OutcomePushFailed:
			n++
		case OutcomeDone, OutcomeRebased:
			// A scout is done on a head it only read.
			if a.Head != "" && !a.Unchanged && (Writes(a.Role) || a.Outcome == OutcomeRebased) {
				return n
			}
		}
	}
	return n
}

// RoleArchitect is what earlier ledgers recorded the planner as.
const RoleArchitect = "architect"

// Authored reports whether a was run by role. A design issue's designer attempts
// were once recorded as the implementer's, and the planner's as the architect's,
// so those entries still count.
func Authored(a Attempt, role string) bool {
	if !a.Class().Is(KindAuthor, KindMechanical) {
		return false
	}
	return a.Role == role ||
		role == config.RoleDesigner && a.Role == config.RoleImplementer ||
		role == config.RolePlanner && a.Role == RoleArchitect
}

// CurrentAttempts counts the attempts in role since the issue was last stuck.
func (l Ledger) CurrentAttempts(role string) int {
	if fault, _ := l.CeilingFault(); fault != nil {
		l.Attempts = slices.DeleteFunc(slices.Clone(l.Attempts), func(a Attempt) bool {
			return a.Started.Equal(fault.Started)
		})
	}
	return countAttempts(l.Current(), role)
}

func (l Ledger) SpentAttempts(role string) int {
	if l.CeilingRemainder() != nil {
		return l.RemainderRuns(role)
	}
	return countAttempts(l.SinceRelease(), role)
}

func countAttempts(attempts []Attempt, role string) int {
	n := 0
	for _, a := range attempts {
		if Authored(a, role) && !a.Class().OperatorStopped && a.Purpose != PurposeCeilingRecovery {
			n++
		}
	}
	return n
}

// SincePlan visits matching attempts in the current plan cycle. For entries
// without a plan identity, the last successful planner entry starts the cycle.
func (l Ledger) SincePlan(planStarted time.Time, match func(Attempt) bool) int {
	current := l.Current()
	if planStarted.IsZero() {
		for i := len(current) - 1; i >= 0; i-- {
			if Authored(current[i], config.RolePlanner) && !current[i].Class().OperatorStopped {
				current = current[i+1:]
				break
			}
		}
	}
	count := 0
	for _, a := range current {
		if a.PlanStarted.Equal(planStarted) && match(a) {
			count++
		}
	}
	return count
}

func (l Ledger) Rejections(planStarted time.Time, author string) (count int, latest string) {
	answered := true // The first rejection uses a round of its own.
	if fault, grants := l.CeilingFault(); fault != nil {
		// A ceiling fault consumes no new review cycle. Keep the earlier
		// rounds, excluding at most the one rejected verdict being replaced.
		// The other affected attempts explain the spend, not the allowance.
		var replaced *Attempt
		if d := fault.CeilingDiagnosis; d.Role == config.RoleReviewer {
			history := l.SinceRelease()
			before := history[:len(history)-len(grants)-1]
			for _, a := range slices.Backward(before) {
				if !Reviews(a.Role) || a.Plan || a.Class().OperatorStopped || a.Head != d.Head || !a.PlanStarted.Equal(d.Plan) {
					continue
				}
				switch a.Outcome {
				case OutcomeChanges, OutcomeDesign:
					if slices.ContainsFunc(d.Affected, a.Started.Equal) {
						replaced = &a
					}
				case OutcomeApprove:
				default:
					continue
				}
				break
			}
		}
		l.Attempts = slices.DeleteFunc(slices.Clone(l.Attempts), func(a Attempt) bool {
			return a.Started.Equal(fault.Started) ||
				replaced != nil && a.Started.Equal(replaced.Started)
		})
	}
	count = l.SincePlan(planStarted, func(a Attempt) bool {
		if Authored(a, author) && a.Outcome == OutcomeDone && a.Head != "" {
			answered = true
		}
		if !a.Class().Active(KindReviewAttempt) || a.Plan || (a.Outcome != OutcomeChanges && a.Outcome != OutcomeDesign) {
			return false
		}
		counted := answered
		answered = false
		latest = a.Outcome
		return counted
	})
	return count, latest
}

func Reviews(role string) bool {
	return config.Declared(role).Reviews
}

// FixerFailed reports whether the fixer was run on head since the issue was last
// stuck and did not produce a head that passed the checks.
func (l Ledger) FixerFailed(head string) bool {
	for _, a := range l.Current() {
		if a.Role == config.RoleFixer && a.From == head && a.Outcome != OutcomeDone && a.Class().Active(KindMechanical) {
			return true
		}
	}
	return false
}

// FailedRebaseRepair finds the failed fixer recorded in the same delivery
// batch as a rebase. A delivery explicitly identifies its failed fixer.
// Older clean deliveries were constructed after the fixer finished, whereas
// a resolver's delivery preceded its fixer and must match its starting head.
// Mere adjacency to an undelivered repair does not establish a connection.
func (l Ledger) FailedRebaseRepair(head string) *Attempt {
	attempts := l.SinceRelease()
	for i := len(attempts) - 2; i >= 0; i-- {
		delivery, fixer := attempts[i], &attempts[i+1]
		if delivery.Head == head && delivery.Rewrote() &&
			(delivery.Role == RoleKindling && delivery.Outcome == OutcomeRebased ||
				delivery.Role == config.RoleResolver && delivery.Outcome == OutcomeDone) &&
			fixer.Role == config.RoleFixer && fixer.Class().Is(KindMechanical) && fixer.Outcome != OutcomeDone {
			if delivery.RebaseRepair != nil {
				if !delivery.RebaseRepair.IsZero() && delivery.RebaseRepair.Equal(fixer.Started) {
					return fixer
				}
			} else if delivery.Role == RoleKindling && !fixer.Started.IsZero() && delivery.Started.After(fixer.Started) ||
				delivery.Role == config.RoleResolver && delivery.Head == fixer.From && fixer.Started.After(delivery.Started) {
				return fixer
			}
		}
	}
	return nil
}

// ResolverGaveUp reports whether the resolver tried to rebase head and did not
// produce a head that passed the checks.
func (l Ledger) ResolverGaveUp(head string) bool {
	for _, a := range l.Current() {
		if a.Role == config.RoleResolver && a.From == head && a.Outcome != OutcomeDone && a.Class().Active(KindMechanical) {
			return true
		}
	}
	return false
}

// LastPlanned returns the planner attempt that wrote the latest plan.
func (l Ledger) LastPlanned() *Attempt {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if a := &l.Attempts[i]; Authored(*a, config.RolePlanner) && a.Outcome == OutcomeDone {
			return a
		}
	}
	return nil
}

// LastDesigned returns the latest attempt in the whole ledger, not only the
// current one, that pushed a designer head, or nil. Its drafts are the ones in
// force.
func (l Ledger) LastDesigned() *Attempt {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if a := &l.Attempts[i]; Authored(*a, config.RoleDesigner) && a.Outcome == OutcomeDone && a.Head != "" {
			return a
		}
	}
	return nil
}

// OwesCodeReview reads the latest delivered author's requirement across the
// whole ledger. A maintainer's commit can break the head's rewrite chain.
func (l Ledger) OwesCodeReview() bool {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := &l.Attempts[i]
		if a.Outcome != OutcomeDone || a.Head == "" || !a.Class().Is(KindAuthor) ||
			(a.Role != config.RoleImplementer && a.Role != config.RoleDesigner) {
			continue
		}
		// Designers had their own role before launches recorded turns. Treat
		// an implementer row without turns as a legacy designer row.
		return a.ContinuesCodeHead || a.Role == config.RoleImplementer && len(a.Turns) > 0
	}
	return false
}

// FollowUpAttempts returns the attempts of an issue that is not a design whose
// follow-ups are in force, oldest first: the latest implementer attempt in the
// ledger after the last completion that pushed a head, which replaces
// the set, then each fixer attempt that pushed a head after it, which adds to
// it.
func (l Ledger) FollowUpAttempts() []Attempt {
	pushed := func(a Attempt, role string) bool {
		return a.Class().Is(KindAuthor, KindMechanical) && a.Role == role && a.Outcome == OutcomeDone && a.Head != ""
	}
	start := -1
	attempts := l.afterCompletion()
	for i := len(attempts) - 1; i >= 0 && start < 0; i-- {
		if pushed(attempts[i], config.RoleImplementer) {
			start = i
		}
	}
	if start < 0 {
		return nil
	}
	found := []Attempt{attempts[start]}
	for _, a := range attempts[start+1:] {
		if pushed(a, config.RoleFixer) {
			found = append(found, a)
		}
	}
	return found
}

// LastAuthor returns the latest attempt of the authoring role since the issue
// was last stuck.
func (l Ledger) LastAuthor(role string) *Attempt {
	return LastAuthorIn(l.Current(), role)
}

func LastAuthorIn(attempts []Attempt, role string) *Attempt {
	for i := len(attempts) - 1; i >= 0; i-- {
		if Authored(attempts[i], role) && !attempts[i].Class().OperatorStopped {
			return &attempts[i]
		}
	}
	return nil
}

// Undelivered attempts have no head. Look only as far back as the rewrite or
// rejection of this head, retaining the evidence across a hold release.
func (l Ledger) AuthorEndedAfterFailedCheck(head, role string) bool {
	for _, a := range slices.Backward(l.Attempts) {
		class := a.Class()
		if a.Head == head && (a.Rewrote() ||
			class.Is(KindReviewAttempt) && (a.Outcome == OutcomeChanges || a.Outcome == OutcomeDesign)) {
			return false
		}
		if !Authored(a, role) || class.OperatorStopped {
			continue
		}
		switch a.Outcome {
		case OutcomeDone, OutcomePushing, OutcomePushFailed, OutcomeNoChanges, OutcomeMet, OutcomeMetUnchecked:
			return false
		}
		return (a.FixRounds != nil && *a.FixRounds > 0) || (a.Outcome == OutcomeChecksFailed && !a.Refused)
	}
	return false
}

// Rewrote reports whether the attempt pushed a mechanical rewrite of From,
// by rebasing the change or making its nits. The implementer's own conflict
// resolution is a new change and records no From.
func (a Attempt) Rewrote() bool {
	return !a.Unchanged && a.From != "" && a.Head != "" && (a.Outcome == OutcomeRebased || a.Outcome == OutcomeDone)
}

// NitDelivery returns the nit delivery whose approved start head can be restored.
func (l Ledger) NitDelivery(head string) *Attempt {
	for _, a := range slices.Backward(l.Attempts) {
		if a.Class().Is(KindNit) && a.Outcome == OutcomeDone && a.Head == head && a.From != "" {
			return &a
		}
	}
	return nil
}

// RebasedTo reports whether head is a pull request rebased onto its base.
func (l Ledger) RebasedTo(head string) bool {
	for _, a := range l.Attempts {
		if a.Rewrote() && a.Head == head {
			return true
		}
	}
	return false
}

// RewriteOf reports whether head was produced from reviewed by one or more
// rebases that did not change what the PR does.
func (l Ledger) RewriteOf(head, reviewed string) bool {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if a := l.Attempts[i]; a.Head == head && a.Rewrote() && a.From != head {
			return a.From == reviewed || l.RewriteOf(a.From, reviewed)
		}
	}
	return false
}

// KeptChange follows rewrites known to have preserved the scouted change.
func (l Ledger) KeptChange(head, scouted string) bool {
	if head == scouted {
		return true
	}
	holds := false
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := l.Attempts[i]
		if a.Head != head {
			continue
		}
		if a.Role == config.RoleRechecker && a.Outcome == OutcomeHolds {
			holds = true
		}
		if a.Rewrote() && a.From != head {
			if a.Outcome != OutcomeRebased && !a.Class().Is(KindNit) && !holds {
				return false
			}
			head, holds = a.From, false
			if head == scouted {
				return true
			}
		}
	}
	return false
}

// RecheckRefused reports whether a recheck of head since the issue was last
// stuck ended without finding that the review still holds.
func (l Ledger) RecheckRefused(head string, planStarted time.Time) bool {
	for _, a := range l.Current() {
		if a.Head == head && a.PlanStarted.Equal(planStarted) && a.refusedRecheck() {
			return true
		}
	}
	return false
}

func (a Attempt) refusedRecheck() bool {
	return a.Role == config.RoleRechecker && a.Outcome != OutcomeHolds && a.Class().Active(KindJudge)
}

// Author returns the authoring attempt for open-PR plan and review logic.
func (l Ledger) Author(head, role string) *Attempt {
	a, _ := l.Authorship(head, role, false)
	return a
}

// Authorship walks the recorded rewrite chain backwards in ledger order.
// A checked unchanged plan application can serve review, but filing needs
// the attempt that supplied the change and the rewrites that connect it.
func (l Ledger) Authorship(head, role string, requireWriter bool) (*Attempt, []Attempt) {
	var rewrites []Attempt
	for i := len(l.Attempts) - 1; i >= 0 && head != ""; i-- {
		a := &l.Attempts[i]
		if a.Head != head {
			continue
		}
		switch {
		case Authored(*a, role) && a.Outcome == OutcomeDone && (!requireWriter || !a.Unchanged):
			slices.Reverse(rewrites)
			return a, rewrites
		case a.Rewrote() && a.From != head:
			rewrites = append(rewrites, *a)
			head = a.From
		}
	}
	return nil, nil
}

// AuthorDecisions returns the latest successful implementer's entire account
// for head, following mechanical rewrites. Sites still refer to the author's
// head. An empty or legacy account replaces earlier accounts just as a nonempty
// one does.
func (l Ledger) AuthorDecisions(head string) []roles.DecisionGroup {
	author, _ := l.Authorship(head, config.RoleImplementer, false)
	if author == nil {
		return nil
	}
	return author.Decisions
}

// Writer returns the profile whose model wrote head, or nil when none did, as
// for the maintainer's push. A resolver or fixer that produced head is its
// Writer. A clean rebase's head is attributed to the profile it records, the
// Writer of the head it rebased. Separate writer records still cover heads
// delivered before attempts were staged.
func (l Ledger) Writer(head string) *string {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := l.Attempts[i]
		if a.Head != head {
			continue
		}
		if (a.Outcome == OutcomeDone || a.Outcome == OutcomePushing) && !a.Unchanged && Writes(a.Role) {
			return &a.Profile
		}
		if a.Role == RoleKindling && (a.Outcome == OutcomeRebased || a.Outcome == OutcomePushing) && a.From != "" && a.From != head {
			if a.Profile != "" {
				return &a.Profile
			}
			// Older rebase records lack the profile. Following From still
			// yields nil when no attempt wrote that head.
			return l.Writer(a.From)
		}
	}
	if p, ok := l.Writers[head]; ok {
		return &p
	}
	return nil
}

// LastProfile returns the profile of the role's latest attempt, or empty.
func (l Ledger) LastProfile(role string) string {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if l.Attempts[i].Role == role && !l.Attempts[i].Class().OperatorStopped {
			return l.Attempts[i].Profile
		}
	}
	return ""
}

// AuthorStarted identifies the attempt that wrote head's change; it is zero
// when the ledger records none.
func (l Ledger) AuthorStarted(head, role string) time.Time {
	if a := l.Author(head, role); a != nil {
		return a.Started
	}
	return time.Time{}
}

// SessionBaseline returns a session's cumulative usage when it last ended.
func (l Ledger) SessionBaseline(session string) []agent.Usage {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if l.Attempts[i].Session == session {
			return l.Attempts[i].SessionUsage
		}
	}
	return nil
}

func RenderLedger(l Ledger) string {
	var b strings.Builder
	b.WriteString("**Kindling ledger.** Recent attempts and recorded spend.\n\n")
	b.WriteString("| Started | Role | Profile | Outcome | Need | Turns | Tokens (input / cached input / cache write / output) | Cost |\n| --- | --- | --- | --- | --- | --- | --- | --- |\n")
	footer := fmt.Sprintf("\nTotal recorded spend: $%.2f", l.TotalSpend())
	const omitted = "\n\nOlder rows omitted."
	var rows []string
	size := b.Len() + len(footer) + len(omitted) + len(KeyMarker(KindLedger, "ledger")) + len("\n\n\n")
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := l.Attempts[i]
		role := a.Role
		if a.Plan {
			role += " (plan)"
		}
		if a.Class().Is(KindNit) {
			role += " (nits)"
		}
		need := ""
		if a.Need != nil {
			need = a.Need.Kind
		}
		if a.Outcome == OutcomeEscalated && a.Statement != nil && a.Statement.URL != "" {
			need = "[statement](" + a.Statement.URL + ")"
		}
		// Kindling's own entries launch no agent, and older ledgers recorded no turns.
		turns := ""
		if len(a.Turns) > 0 {
			turns = strconv.Itoa(len(a.Turns))
		}
		tokens := "No recorded rates"
		if len(a.Usage) > 0 {
			var total agent.Usage
			for _, u := range a.Usage {
				AddTokens(&total, u.Tokens)
			}
			tokens = fmt.Sprintf("%d / %d / %d / %d", total.Input, total.CacheRead, total.CacheWrite, total.Output)
		}
		cost := fmt.Sprintf("$%.2f", a.Cost)
		if a.Outcome == OutcomeAbandoned {
			if len(a.Usage) == 0 && a.Cost == 0 {
				tokens, cost = "unknown", "unknown"
			} else {
				cost += " (incomplete)"
			}
		}
		row := fmt.Sprintf("| %s | %s | `%s` | %s | %s | %s | %s | %s |\n",
			a.Started.UTC().Format("2006-01-02 15:04"), role, a.Profile, Neutralise(a.Outcome), need, turns, tokens, cost)
		if size+len(row) > MaxCommentBody {
			break
		}
		rows = append(rows, row)
		size += len(row)
	}
	for i := len(rows) - 1; i >= 0; i-- {
		b.WriteString(rows[i])
	}
	if len(rows) < len(l.Attempts) {
		b.WriteString(omitted)
		b.WriteByte('\n')
	}
	b.WriteString(footer)
	return b.String()
}

// Review is one review round of a pull request head.
type Review struct {
	RequirementRevision time.Time        `json:"requirement_revision,omitzero"`
	PlanStarted         time.Time        `json:"plan_started,omitzero"`
	Head                string           `json:"head"`
	Verdict             string           `json:"verdict"` // approve, changes or design
	Summary             string           `json:"summary"`
	Findings            []Finding        `json:"findings"`
	Refuted             []RefutedFinding `json:"refuted,omitempty"`
	Profile             string           `json:"profile"`
	ReviewerRole        string           `json:"reviewer_role,omitempty"`
	Risky               bool             `json:"risky,omitempty"`
	Family              string           `json:"family,omitempty"` // same or unknown relative to the author
	Author              string           `json:"author,omitempty"`
	CheckerSameFamily   bool             `json:"checker_same_family,omitempty"`
	FilingWarning       string           `json:"filing_warning,omitempty"`
	Nits                ReviewNits       `json:"nits,omitzero"`
	Carried             *CarriedReview   `json:"carried,omitempty"`
}

type nitStatus string

const (
	NitPending nitStatus = "pending"
	NitMade    nitStatus = "made"
	NitDropped nitStatus = "dropped"
)

type ReviewNits struct {
	Status     nitStatus `json:"status"`
	Reason     string    `json:"reason,omitempty"`
	Uneditable []string  `json:"uneditable,omitempty"`
}

// CarriedReview marks a review carried to a later head. Its comment links to
// the comment holding the full text.
type CarriedReview struct {
	From   string `json:"from"`          // the head it was carried from
	Note   string `json:"note"`          // why it still holds
	Origin string `json:"origin"`        // the head whose comment holds the full review
	URL    string `json:"url,omitempty"` // that comment, when it was published
}

type Location struct {
	Path string `json:"path"`
	Line int    `json:"line"`
}

type Range struct {
	Path  string `json:"path"`
	Line  int    `json:"line"`
	Lines int    `json:"lines"`
}

type Site struct {
	At      Range      `json:"at"`
	Does    string     `json:"does"`
	Used    string     `json:"used"`
	Callers []Location `json:"callers"`
	Differs string     `json:"differs"`
}

type Candidate struct {
	Added   Range      `json:"added"`
	Does    string     `json:"does"`
	Sites   []Site     `json:"sites"`
	Designs []Location `json:"designs"`
}

type Instance struct {
	What       string     `json:"what"`
	Added      Location   `json:"added"`
	Existing   []Location `json:"existing"`
	Relation   string     `json:"relation"`
	Risk       string     `json:"risk"`
	Divergence string     `json:"divergence"`
	Cost       string     `json:"cost"`
	Decision   string     `json:"decision"`
	Reason     string     `json:"reason"`
	Revisit    string     `json:"revisit"`
}

type ScoutReport struct {
	Started    time.Time   `json:"started"`
	Head       string      `json:"head"`
	Searched   []string    `json:"searched"`
	Candidates []Candidate `json:"candidates"`
}

type Finding struct {
	Location
	Severity      string                   `json:"severity"` // blocking, nit or follow-up
	Disposition   reviewpolicy.Disposition `json:"disposition,omitempty"`
	Body          string                   `json:"body"`
	Ground        string                   `json:"ground,omitempty"`  // why a blocking finding blocks
	Carries       int                      `json:"carries,omitempty"` // the earlier finding it repeats, by number
	Capped        bool                     `json:"capped,omitempty"`  // the later-round rule capped a block to a follow-up
	Verified      *VerifiedFinding         `json:"verified,omitempty"`
	Draft         *Draft                   `json:"draft,omitempty"` // the issue this finding starts at merge
	DraftEvidence *ReviewDraftEvidence     `json:"draft_evidence,omitempty"`
	Edits         []TemplateLineEdit       `json:"edit,omitempty"`
	CoveredBy     string                   `json:"covered_by,omitempty"` // another follow-up represents this finding
}

type VerifiedFinding struct {
	Question    reviewpolicy.Question    `json:"question"`
	Origin      reviewpolicy.Origin      `json:"origin"`
	Trigger     reviewpolicy.Trigger     `json:"trigger"`
	Consequence reviewpolicy.Consequence `json:"consequence"`
	Elsewhere   []Location               `json:"elsewhere,omitempty"`
	Title       string                   `json:"title"`
	DoneWhen    string                   `json:"done_when"`
}

type RefutedFinding struct {
	Location
	Body   string `json:"body"`
	Reason string `json:"reason"`
}

func (f Finding) DispositionText() string {
	if f.Disposition != "" {
		return string(f.Disposition)
	}
	return f.Severity // reviews recorded before the checker
}

func RenderReview(r Review) string {
	const pathLimit = 512
	var refuted strings.Builder
	if r.Carried == nil && len(r.Refuted) > 0 {
		refuted.WriteString("\n\n### Findings that did not hold\n")
		for _, f := range r.Refuted {
			path := TruncateBytes(Neutralise(f.Path), pathLimit)
			evidence := TruncateBytes(Neutralise(OneLine(f.Body, 400)), 400)
			fmt.Fprintf(&refuted, "\n- `%s:%d`: %s **Reason:** %s", path, f.Line, evidence, Neutralise(f.Reason))
		}
	}
	// Reserve the complete refutation list, display marker and final ellipsis.
	limit := max(0, MaxCommentBody-1024-refuted.Len()-len("…"))

	var b strings.Builder
	title := "Kindling review"
	if r.Risky {
		title = "Kindling risky-change review"
	}
	fmt.Fprintf(&b, "**%s** of %s by `%s`: **%s**\n\n", title, ShortSHA(r.Head), r.Profile, r.Verdict)
	if c := r.Carried; c != nil {
		fmt.Fprintf(&b, "Carried over from %s: %s\n\n", ShortSHA(c.From), Neutralise(c.Note))
		if c.URL != "" {
			fmt.Fprintf(&b, "The [review of %s](%s) still holds.\n", ShortSHA(c.Origin), c.URL)
		} else {
			fmt.Fprintf(&b, "The review of %s above still holds.\n", ShortSHA(c.Origin))
		}
	} else {
		fmt.Fprintln(&b, Neutralise(r.Summary))
	}
	switch r.Family {
	case "same":
		fmt.Fprintf(&b, "\n**Same model family.** This judgment comes from the model family of `%s`, which wrote the head, because kindling's configuration lists no profile of another family for this role that can run.\n", Neutralise(r.Author))
	case "unknown":
		fmt.Fprintf(&b, "\n**Model family unknown.** The model family of `%s`, which wrote the head, is not in kindling's configuration, so this judgment may come from the same family.\n", Neutralise(r.Author))
	}
	allDropped := r.Nits.Status == NitDropped
	if allDropped || (r.Nits.Status == NitMade && len(r.Nits.Uneditable) > 0) {
		fmt.Fprintf(&b, "\n\n### Dropped nits\n\n%s\n", Neutralise(r.Nits.Reason))
		type droppedNit struct {
			location string
			body     string
		}
		var nits []droppedNit
		budget := limit - b.Len()
		for _, f := range r.Findings {
			if f.Disposition == reviewpolicy.Nit && (allDropped || slices.Contains(r.Nits.Uneditable, f.Path)) {
				path := TruncateBytes(Neutralise(f.Path), pathLimit)
				location := fmt.Sprintf("\n- `%s:%d`\n", path, f.Line)
				nits = append(nits, droppedNit{location: location, body: f.Body})
				budget -= len(location)
			}
		}
		if len(nits) > 0 {
			// Each body also needs its surrounding newlines and possible ellipsis.
			share := budget/len(nits) - len("\n\n…")
			for _, nit := range nits {
				b.WriteString(nit.location)
				if share > 0 {
					cut := TruncateBytes(Neutralise(nit.body), share)
					if start, closing, open := field.OpenFence(cut); open {
						if len(cut)+1+len(closing) <= share+len("…") {
							cut += "\n" + closing
						} else {
							cut = cut[:start] + "…"
						}
					}
					fmt.Fprintf(&b, "\n%s\n", cut)
				}
			}
		}
	}
	if r.Carried == nil {
		if r.CheckerSameFamily {
			fmt.Fprintf(&b, "\n**Checker used the author's model family.** The checker shares the family of `%s`, which wrote the head.\n", Neutralise(r.Author))
		}
		if r.FilingWarning != "" {
			fmt.Fprintf(&b, "\n**Follow-up filing limit.** The combined author, correctness and architectural drafts exceed the limit (%s). Filing waits for a maintainer decision after merge if the batch remains over the limit.\n", r.FilingWarning)
		}
		writeFindings(&b, r.Findings)
		if refuted.Len() > 0 {
			return TruncateBytes(b.String(), limit) + refuted.String()
		}
	}
	return b.String()
}

func Neutralise(s string) string {
	return field.Neutralise(s)
}

func OneLine(s string, n int) string {
	line := []rune(strings.Join(strings.Fields(s), " "))
	if len(line) > n {
		return string(line[:n-1]) + "…"
	}
	return string(line)
}

// TruncateBytes caps the prefix at n bytes before adding an ellipsis.
func TruncateBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func ShortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

func writeFindings(b *strings.Builder, findings []Finding) {
	for _, f := range findings {
		fmt.Fprintf(b, "\n- **%s**", f.DispositionText())
		if f.Severity == SeverityBlocking && f.Ground != "" {
			fmt.Fprintf(b, " (%s)", f.Ground)
		}
		if f.Path != "" {
			fmt.Fprintf(b, " `%s:%d`", f.Path, f.Line)
		}
		if f.Capped {
			b.WriteString(" (capped because it carries no earlier block and lies on an unchanged line)")
		}
		fmt.Fprintf(b, ": %s", Neutralise(OneLine(f.Body, 2000)))
		if f.FilesFollowUp() {
			fmt.Fprintf(b, " Files the issue %q when the pull request merges.", Neutralise(OneLine(f.Draft.Title, 200)))
		}
		if f.CoveredBy != "" {
			fmt.Fprintf(b, " Covered by %s.", Neutralise(f.CoveredBy))
		}
	}
}

// Plan is a plan for an issue. Started identifies the planner attempt that
// wrote it, so the ledger can match that plan even after it is superseded.
type Plan struct {
	ExcludedOutcome string    `json:"excluded_outcome,omitempty"`
	Started         time.Time `json:"started"`
	Profile         string    `json:"profile"`
	Text            string    `json:"text"`
	// Base is the default-branch commit the planner's checkout held. Older plans leave it empty.
	Base string `json:"base,omitempty"`
}

func (l Ledger) CeilingTriage() *Attempt {
	for _, a := range l.SinceRelease() {
		if a.Role == config.RoleTriager && a.Purpose == PurposeCeilingTriage {
			return &a
		}
	}
	return nil
}

func (l Ledger) CeilingRemainder() *Attempt {
	for _, a := range slices.Backward(l.SinceRelease()) {
		if a.Replan != nil && a.Purpose == PurposeCeilingTriage {
			return &a
		}
	}
	return nil
}

// An external hold may interrupt applying a split. Its release cannot
// abandon the already recorded decision or give its writes a new key.
// Grouping a full epic is part of applying the split, not a later decision.
func (l Ledger) PendingCeilingSplit() *Attempt {
	for i := l.LastIndex(); i >= 0; i = l.LastIndex() {
		a := l.Attempts[i]
		switch a.Outcome {
		case OutcomeReleased, OutcomeRaised, OutcomeEscalated:
			l.Attempts = l.Attempts[:i]
			continue
		}
		if a.Role == config.RoleTriager && a.Purpose == PurposeCeilingTriage &&
			a.Outcome == OutcomeDone && a.Triage != nil && a.Triage.Action == TriageSplit {
			return &a
		}
		break
	}
	return nil
}

func (l Ledger) RemainderRuns(role string) int {
	completion := l.CeilingRemainder()
	if completion == nil {
		return 0
	}
	count := 0
	for _, a := range slices.Backward(l.SinceRelease()) {
		if a.Started.Equal(completion.Started) {
			break
		}
		if Authored(a, role) {
			count++
		}
	}
	return count
}

func (r Range) Overlaps(other Range) bool {
	return r.Path == other.Path && r.Line < other.Line+other.Lines && other.Line < r.Line+r.Lines
}

// MaxHarnessFailures bounds consecutive failures, including when a harness is
// signed out or an architectural review keeps returning refused results.
const MaxHarnessFailures = 2

// Compacted is how often the attempt's earlier turns compacted, which only a
// requirement judgment records.
func (a *Attempt) Compacted() int {
	if a.Requirement == nil {
		return 0
	}
	return a.Requirement.Compactions
}
