package control

import (
	"encoding/base64"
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
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

// These markers identify Kindling displays, a maintainer's closing input,
// and the draft for which Kindling filed an issue.
const (
	kindClosure         = "closure"
	kindClosingPending  = "closingpending" // schedules recovery after the PR closes
	kindSplit           = "split"          // temporary scheduling marker in the source issue body
	kindPRClose         = "prclose"
	kindLedger          = "ledger"
	kindReview          = "review"
	kindPlan            = "plan"
	kindBlocked         = "blocked" // one comment saying which issue was linked as a blocker, or that kindling retries
	kindIngest          = "ingest"
	kindOrigin          = "origin"      // in the body of an issue kindling filed from a draft
	kindDraft           = "draft"       // in the comment on an issue that a draft repeats
	kindRequirement     = "requirement" // decision notice keyed by the author stop
	kindRequirementLink = "requirement-link"
	kindStatement       = "statement" // each comment saying what the maintainer must do
	kindPointer         = "pointer"   // points from a pull request to the hold statement
	kindReady           = "ready"     // a pull request comment asking the maintainer to approve
	// kindClosing marks the comment with which kindling closes an issue it
	// accounts for. On a sub-issue closed as not planned it says the work was
	// done elsewhere, which keeps the closure from reading as a dropped
	// requirement; on a parent it lists the sub-issues.
	kindClosing = "closing"
	// kindDrafts identifies the display of an author attempt's draft set.
	kindDrafts = "drafts"
)

// maxCommentBody is GitHub's limit on the length of a comment body.
const maxCommentBody = 65536

// spreadMerge pins checked author sites and correction cohorts to the squash
// so a window can join them to its first-parent observations.
type spreadMerge struct {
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

// ready marks the request to approve one change. Author is the Started of the
// attempt that wrote the head, which a rebase keeps, and Change identifies the
// diff against the default branch, so a rebase that keeps the diff is not asked
// about again and a head whose diff differs is. Records written before Change
// existed have none, so their pull requests are asked about once more.
type ready struct {
	PlanStarted time.Time `json:"plan_started,omitzero"`
	Author      time.Time `json:"author"`
	Change      string    `json:"change,omitempty"`
}

func (r ready) key() string {
	key := timeKey(r.Author)
	if !r.PlanStarted.IsZero() {
		key += ":" + timeKey(r.PlanStarted)
	}
	if r.Change != "" {
		key += ":" + r.Change
	}
	return key
}

// labelActionNeeded is the one terminal state: kindling adds it and only the
// maintainer removes it.
const labelActionNeeded = "kindling/action-needed"

// labelNoPlan sends an implementer issue to the implementer without a plan,
// unless it also carries the risk label. Labels are the only input to that
// decision.
const labelNoPlan = "kindling/no-plan"

// labelMaintainerMerge shows on a pull request that it changes kindling, so
// it merges only once the maintainer approves it. Kindling writes it from the
// changed paths and never decides anything from it.
const labelMaintainerMerge = "kindling/maintainer-merge"

func markerPrefix(kind string) string { return "<!-- kindling:" + kind + " " }

var markerRE = regexp.MustCompile(`<!-- kindling:([a-z]+) (key:[A-Za-z0-9_.:-]+|[A-Za-z0-9+/=]+) -->`)

// stripMarkers removes kindling's markers from text a model will read.
func stripMarkers(text string) string {
	return strings.TrimSpace(markerRE.ReplaceAllString(text, ""))
}

// encodeMarker hides data in an HTML comment. Base64 keeps "--" and anything
// else a model wrote from ending the comment early.
func encodeMarker(kind string, v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return markerPrefix(kind) + base64.StdEncoding.EncodeToString(b) + " -->", nil
}

// trustedMarkers returns the marker and its address in comment order.
func trustedMarkers(comments []github.Comment, trusted func(login string) bool, kind string, visit func(string, github.Comment)) {
	for _, c := range comments {
		if !trusted(c.User.Login) {
			continue
		}
		for _, m := range markerRE.FindAllStringSubmatch(c.Body, -1) {
			if m[1] == kind {
				visit(m[2], c)
			}
		}
	}
}

func decodeMarker[T any](token string, c github.Comment) (T, error) {
	var v T
	b, err := base64.StdEncoding.DecodeString(token)
	if err == nil {
		err = json.Unmarshal(b, &v)
	}
	if err != nil {
		return v, fmt.Errorf("comment %d: %w", c.ID, err)
	}
	return v, nil
}

// findMarker decodes a maintainer's closing input or a filed issue's origin.
func findMarker[T any](comments []github.Comment, trusted func(login string) bool, kind string) (*T, error) {
	var result *T
	var resultErr error
	trustedMarkers(comments, trusted, kind, func(token string, c github.Comment) {
		if strings.HasPrefix(token, "key:") {
			return
		}
		v, err := decodeMarker[T](token, c)
		if err != nil && resultErr == nil {
			resultErr = err
		}
		result = &v
	})
	return result, resultErr
}

// Outcomes of an attempt. An escalated entry is not an attempt: it records that
// the issue is Action needed, and the released entry after it that the
// maintainer removed the label. Limits count only what follows a release. A
// stuck entry is the retired form of a hold, read for old ledgers. An attempt
// that finished its role's work is done, whatever the role, unless its result is
// a verdict, which the outcome then names. Done alone therefore does not say
// that a head was delivered.
const (
	outcomePushing       = "pushing"        // checked head awaiting push settlement
	outcomeRaised        = "raised"         // hold awaiting its statement comment and label
	outcomeDone          = "done"           // the role finished its work; author: checked delivery, including application to an unchanged head
	outcomeNoChanges     = "no_changes"     // author: reported done but changed nothing
	outcomeChecksFailed  = "checks_failed"  // author: round limit reached with failing checks
	outcomeNoProgress    = "no_progress"    // author: the same failure twice in a row
	outcomeMet           = "met"            // planner or implementer: Done-when met, evidence checked
	outcomeCompleted     = "completed"      // kindling: the issue was closed for a merge or a decision
	outcomeMetUnchecked  = "met_unchecked"  // planner or implementer: Done-when met, evidence unchecked
	outcomeFailed        = "failed"         // the harness failed or gave no valid result
	outcomePushFailed    = "push_failed"    // the runner's push of a checked head did not land
	outcomeTimeout       = "timeout"        // the runtime limit stopped it
	outcomeGroomed       = "groomed"        // not an attempt: kindling filed a spike's follow-ups and moved its dependants
	outcomeStopped       = "stopped"        // the operator cancelled it, or the role returned a need
	outcomeAbandoned     = "abandoned"      // kindling exited with the attempt still running
	outcomeVerified      = "verified"       // checker: verified the findings
	outcomeApprove       = "approve"        // reviewer
	outcomeChanges       = "changes"        // reviewer
	outcomeDesign        = "design"         // reviewer: the fix needs a decision; a design's designer settles it, any other issue goes to triage
	outcomeNotMechanical = "not_mechanical" // the mechanical job needs judgment
	outcomeHolds         = "holds"          // rechecker: the review still applies to the rewritten head
	outcomeStale         = "stale"          // rechecker: the rewrite could invalidate the review
	outcomeStuck         = "stuck"          // not an attempt; see above
	outcomeEscalated     = "escalated"      // not an attempt; see above
	outcomeReleased      = "released"       // not an attempt; see above
	outcomeDeferred      = "deferred"       // grants attempts by the rule in attemptAllowance
	outcomeLinked        = "linked"         // records prerequisites without granting attempts
	outcomeRefused       = "refused"        // kindling could not apply an unblock decision or link a stop
	outcomeFilingRefused = "filing_refused" // merged filing still refused after hold release
	outcomeReplanned     = "replanned"      // kindling: carried out a replan decision
	outcomeRestored      = "restored"       // kindling restored the approved head after failed nit CI
	outcomeRebased       = "rebased"        // not an attempt: kindling rebased From onto the base without conflicts
)

const (
	needEnvironment  = "environment"
	needHandover     = "handover"
	needPrerequisite = "prerequisite"
	needDesign       = "design"
	needSplit        = "split"
	needMaintainer   = "maintainer"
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
	kindScout          = "scout"
	kindArchitecture   = "architecture"
	outcomeStructured  = "structured"
	outcomeRestructure = "restructure"
	outcomeMore        = "more"
	scoutAdded         = "added"
	scoutConsolidate   = "consolidate"
	scoutMore          = "more"
	scoutUnrecorded    = "unrecorded"
)

// Attempt is one ledger line.
type Attempt struct {
	CeilingDiagnosis  *ceilingDiagnosis `json:"ceiling_diagnosis,omitempty"`
	Purpose           string            `json:"purpose,omitempty"`            // purpose of the grant, retained across suspension
	SwitchInterrupted bool              `json:"switch_interrupted,omitempty"` // at most one switch interruption per attempt

	Answer         string               `json:"answer,omitempty"`
	Followups      []Followup           `json:"followups,omitempty"`
	Dependants     []int                `json:"dependants,omitempty"`
	Report         string               `json:"report,omitempty"`
	Filed          []int                `json:"filed,omitempty"`
	Resumed        bool                 `json:"resumed,omitempty"`
	Requirement    *requirementJudgment `json:"requirement,omitempty"`
	Reversal       *requirementReversal `json:"requirement_reversal,omitempty"`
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
	Completion     *completion          `json:"completion,omitempty"`
	Rounds         int                  `json:"rounds,omitempty"`
	FixRounds      *int                 `json:"fix_rounds,omitempty"`    // further check-driven rounds, excluding result repairs
	Plan           bool                 `json:"plan,omitempty"`          // reviewer: reviewed a plan, not a head, in an earlier ledger
	Head           string               `json:"head,omitempty"`          // commit pushed or reviewed
	From           string               `json:"from,omitempty"`          // rebased or mechanical: the head it rewrote
	RebaseRepair   *time.Time           `json:"rebase_repair,omitempty"` // rebase delivery: failed fixer's identity, zero if none, nil for older records
	EnvID          string               `json:"env,omitempty"`
	Turns          []executionEvidence  `json:"turns,omitempty"` // one entry per launch of the attempt
	Cost           float64              `json:"cost"`
	CostIncomplete bool                 `json:"cost_incomplete"`           // at least one launch supplied incomplete usage
	CostUnverified bool                 `json:"cost_unverified,omitempty"` // written before launches recorded completeness: the recorded cost may be partial
	Started        time.Time            `json:"started"`
	Usage          []modelUsage         `json:"usage,omitempty"` // tokens and rates for this attempt
	// SessionUsage is the session's cumulative usage per model when the
	// attempt ended: the baseline for pricing a later resume of it.
	SessionUsage  []agent.Usage     `json:"session_usage,omitempty"`
	OtherModels   []string          `json:"other_models,omitempty"`    // models used besides the profile's
	Triage        *Triage           `json:"triage,omitempty"`          // triager: the decision
	Unchanged     bool              `json:"unchanged,omitempty"`       // author applied the plan without writing a head
	KeptPRSummary *string           `json:"kept_pr_summary,omitempty"` // checked delivery can recover its PR opening or edit
	KeptPRTitle   string            `json:"kept_pr_title,omitempty"`   // empty for deliveries recorded without a title
	PlanStarted   time.Time         `json:"plan_started,omitzero"`     // plan applied by an author or judged by a reviewer
	TriageTarget  *triageTarget     `json:"triage_target,omitempty"`
	ClosureFor    time.Time         `json:"closure_for,omitzero"`
	Replan        *replanCompletion `json:"replan,omitempty"`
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

// coveredPRs returns the pull requests recorded for the hold, starting with PR
// when set. PR remains the original pull request as later ones are added.
func (a *Attempt) coveredPRs() []int {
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
		a.stop(Need{Kind: needPrerequisite, Summary: oneLine(a.Detail, 120), What: a.Detail})
	case "planned", "triaged", "diagnosed", "scouted": // names stored ledgers give done
		a.Outcome = outcomeDone
	}
	return nil
}

func (a *Attempt) stop(n Need) {
	a.Outcome, a.Detail, a.Need = outcomeStopped, n.Summary, &n
}

func (a Attempt) operatorStopped() bool {
	return a.Outcome == outcomeStopped && a.Need == nil
}

const prepareFailedPrefix = "prepare failed: "

// failedPreparation identifies the delivery ledger entry written before any
// model launch, including entries already persisted with this detail prefix.
func (a Attempt) failedPreparation() bool {
	return a.Outcome == outcomeFailed && writes(a.Role) &&
		a.Rounds == 0 && len(a.Turns) == 0 && a.Session == "" &&
		a.Cost == 0 && len(a.Usage) == 0 && strings.HasPrefix(a.Detail, prepareFailedPrefix)
}

type attemptKind int

const (
	kindAuthor attemptKind = iota
	kindReviewAttempt
	kindJudge
	kindMechanical
	kindNit
	kindClosureAttempt
	kindKindling
	numAttemptKinds
)

type attemptClass struct {
	kind            attemptKind
	operatorStopped bool
}

// class derives the kind from the ledger's existing fields. Job marks take
// precedence over the role because they can reuse roles that do other work.
func (a Attempt) class() attemptClass {
	c := attemptClass{operatorStopped: a.operatorStopped()}
	switch {
	case a.Nit:
		c.kind = kindNit
	case !a.ClosureFor.IsZero() || a.Purpose == purposeEpicSplit:
		c.kind = kindClosureAttempt
	case a.Role == roleKindling:
		c.kind = kindKindling
	case mechanicalRole(a.Role):
		c.kind = kindMechanical
	case reviews(a.Role):
		c.kind = kindReviewAttempt
	case config.Declared(a.Role).Judges:
		c.kind = kindJudge
	default:
		c.kind = kindAuthor
	}
	return c
}

func (c attemptClass) is(kinds ...attemptKind) bool {
	return slices.Contains(kinds, c.kind)
}

func (c attemptClass) active(kinds ...attemptKind) bool {
	return !c.operatorStopped && c.is(kinds...)
}

// MetEvidence is the default-branch evidence reported by the attempt.
type MetEvidence struct {
	Account   string   `json:"account"`
	Refs      []string `json:"refs"`
	Unchecked string   `json:"unchecked,omitempty"`
	Closed    bool     `json:"closed,omitempty"` // legacy completion, kept for old ledgers
}

func (a Attempt) completedIssue() bool {
	return a.Outcome == outcomeCompleted || a.Outcome == outcomeMet && a.Met != nil && a.Met.Closed
}

type modelUsage struct {
	Tokens        agent.Usage `json:"tokens"`
	Price         agent.Price `json:"price"`
	FallbackModel string      `json:"fallback_model,omitempty"`
}

func addTokens(total *agent.Usage, delta agent.Usage) {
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
	causeNeed     = "need"
	causeStopped  = "stopped"
	causeTriage   = "triage"
	causeHarness  = "harness"
	causeRefused  = "refused" // attempts ran and kindling refused their results
	causeDelivery = "delivery"
	causeBudget   = "budget"
	causeSpend    = "spend"
	causeCeiling  = "ceiling"
	causeManual   = "manual"
	// causeParent: a sub-issue was closed without being done.
	causeParent = "parent"
	// causeDrafts: the drafts of a merged design cannot be filed.
	causeDrafts           = "drafts"
	causeSpike            = "spike"
	causeUnassignedDrafts = "unassigned-drafts"
	causeDesignReview     = "design-review"
)

// ownsPath reports causes that already name the step only the maintainer can
// take. No diagnosis or ceiling recovery overrules them. Add new causes that
// only the maintainer can act on here. Each caller handles harness failures itself.
func ownsPath(cause string) bool {
	switch cause {
	case causeNeed, causeParent, causeUnassignedDrafts, causeSpend, causeCeiling, causeDesignReview:
		return true
	default:
		return false
	}
}

const (
	categoryInstallation = "installation"
	categoryRequirement  = "requirement"
	requirementLocal     = "local"
	requirementReserved  = "reserved"
)

var statementCategories = []string{"access", "spend", categoryRequirement, "outside", categoryInstallation}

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
	// nothing that stays on it. It applies to triageSplit and triageExisting.
	ReleaseDependants []int  `json:"release_dependants,omitempty"`
	Guidance          string `json:"guidance,omitempty"`
	MovedOutcome      string `json:"moved_outcome,omitempty"`
	ReplacementBody   string `json:"replacement_body,omitempty"`
	PRDisposition     string `json:"pr_disposition,omitempty"`
	KindlingChange    bool   `json:"kindling_change"`
}

const (
	defectNone       = "none"        // the issue is not a fix for a defect in merged code
	defectMerged     = "merged"      // the issue fixes a defect in merged code
	defectFailsCheck = "fails_check" // a defect in merged code that fails a check on the default branch or the checks of several pull requests
)

const (
	triageClose      = "close_issue"
	triageChange     = "change"
	triageRedo       = "redo"
	triageSplit      = "split"
	prKeep           = "keep"
	prClose          = "close"
	triageRetry      = "retry"      // nothing blocks it any more
	triageExisting   = "existing"   // open issues resolve it
	triageTask       = "task"       // a new task resolves it
	triageDesign     = "design"     // a new design issue resolves it
	triageMaintainer = "maintainer" // only the maintainer can
)

func (t Triage) replans() bool {
	return t.Action == triageChange || t.Action == triageRedo || t.Action == triageSplit
}

func (t Triage) existingBlockers() []int {
	return mergeBlockers(t.BlockedBy, t.Issue)
}

var (
	blockedBySummary = regexp.MustCompile(`^Blocked by #\d+(, #\d+)*:`)
	issueNumber      = regexp.MustCompile(`#(\d+)`)
)

// namedIssues are the issues the need says provide what it lacks: its Issue and
// the numbers in a summary of the form "Blocked by #N, #M:", without the issue
// that stopped.
func (n Need) namedIssues(self int) []int {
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

// triageTarget identifies the evidence shown to the triager. The controller
// supplies it independently of the model's choice of disposition.
type triageTarget struct {
	AllowFiling      bool      `json:"allow_filing,omitempty"`
	ReplacementScope string    `json:"replacement_scope,omitempty"`
	SourceScope      string    `json:"source_scope,omitempty"`
	Stop             string    `json:"stop,omitempty"`
	PlanStarted      time.Time `json:"plan_started,omitzero"`
	PR               int       `json:"pr,omitempty"`
	Head             string    `json:"head,omitempty"`
}

type replanCompletion struct {
	TriageStarted time.Time `json:"triage_started"`
	Blocker       int       `json:"blocker,omitempty"`
	Blockers      []int     `json:"blockers,omitempty"`
	SplitPart     int       `json:"split_part,omitempty"` // evidence even if the part never blocked the source
}

func (a *Attempt) recordedBlockers() []int {
	switch a.Outcome {
	case outcomeDeferred, outcomeLinked:
		return mergeBlockers(a.Blockers, a.Blocker)
	case outcomeReplanned:
		if a.Replan != nil {
			return mergeBlockers(slices.Concat(a.Blockers, a.Replan.Blockers), a.Blocker, a.Replan.Blocker)
		}
		return mergeBlockers(a.Blockers, a.Blocker)
	default:
		return nil
	}
}

func (a *Attempt) unreleasedBlockers() []int {
	return slices.DeleteFunc(a.recordedBlockers(), func(n int) bool {
		return slices.Contains(a.ReleasedBlockers, n)
	})
}

// replan finds the active replan decision, including across a release, and
// its successful planner entry. Closing the issue ends the replan.
func (l Ledger) replan() (decision, planned *Attempt) {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := &l.Attempts[i]
		if a.completedIssue() {
			break
		}
		if a.Replan != nil {
			for j := i; j >= 0; j-- {
				d := &l.Attempts[j]
				if d.completedIssue() {
					break
				}
				// An entry can be its own decision: kindling's plan before triage.
				if d.Triage != nil && d.Started.Equal(a.Replan.TriageStarted) {
					return d, planned
				}
			}
			return nil, nil
		}
		if planned == nil && authored(*a, config.RolePlanner) && a.Outcome == outcomeDone {
			planned = a
		}
	}
	return nil, nil
}

func (l Ledger) planApplication(started time.Time) *Attempt {
	if started.IsZero() {
		return nil
	}
	for i := range l.Attempts {
		a := &l.Attempts[i]
		if a.class().is(kindAuthor) && a.Role == config.RoleImplementer && a.Outcome == outcomeDone && a.Head != "" && a.PlanStarted.Equal(started) {
			return a
		}
	}
	return nil
}

func (l Ledger) attemptAllowance(role string, base int, openBlockers []int) int {
	if l.ceilingRemainder() != nil {
		if role == config.RolePlanner {
			return 1
		}
		return 2
	}
	credited := map[time.Time]bool{}
	for _, a := range l.sinceRelease() {
		if a.Outcome == outcomeDeferred && a.CeilingDiagnosis == nil && role != config.RolePlanner {
			blockers := a.recordedBlockers()
			switch {
			case len(blockers) == 0:
				base++
			case !slices.ContainsFunc(blockers, func(n int) bool { return slices.Contains(openBlockers, n) }):
				base += 2
			}
		}
		if a.Replan == nil || credited[a.Replan.TriageStarted] {
			continue
		}
		credited[a.Replan.TriageStarted] = true
		switch role {
		case config.RolePlanner:
			base++
		case config.RoleImplementer:
			base++
			if len(a.recordedBlockers()) > 0 {
				base++
			}
		}
	}
	return base
}

// triages counts the triager's attempts since the last release or legacy final
// hold, before credit for landed splits.
func (l Ledger) triages() int { return l.runsSinceRelease(config.RoleTriager) }

func (l Ledger) finalLinks() int {
	n := 0
	for _, a := range l.triageWindow() {
		if a.Role == config.RoleTriager && a.Final && a.Outcome == outcomeDone && a.class().active(kindJudge) &&
			a.Triage != nil && a.Triage.Action == triageExisting {
			n++
		}
	}
	return n
}

// splitParts returns the issue that stands for each applied split in the
// triage window, once per triager attempt even if its completion was replayed.
func (l Ledger) splitParts() []int {
	partsByStart := map[time.Time]int{}
	var parts []int
	for _, a := range slices.Backward(l.triageWindow()) {
		if c := a.Replan; c != nil {
			key := c.TriageStarted.UTC()
			if partsByStart[key] == 0 {
				part := c.SplitPart
				if part == 0 {
					// Older completions identify a part only through a single blocker.
					if blockers := a.recordedBlockers(); len(blockers) == 1 {
						part = blockers[0]
					}
				}
				partsByStart[key] = part
			}
		}
		if a.Role == config.RoleTriager && a.Purpose != purposeCeilingTriage && a.Outcome == outcomeDone && a.Triage != nil && a.Triage.Action == triageSplit {
			key := a.Started.UTC()
			if part := partsByStart[key]; part > 0 {
				parts = append(parts, part)
				delete(partsByStart, key)
			}
		}
	}
	return parts
}

func (l Ledger) runsSinceRelease(role string) int {
	n := 0
	for _, a := range l.triageWindow() {
		if a.Role == role && a.class().active(kindJudge) {
			n++
		}
	}
	return n
}

func (l Ledger) triageWindow() []Attempt {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := l.Attempts[i]
		if a.Outcome == outcomeReleased || a.Outcome == outcomeStuck && a.Final {
			return l.Attempts[i+1:]
		}
	}
	return l.Attempts
}

type issueCeiling struct {
	Dollars float64 `json:"dollars"`
	Risky   bool    `json:"risky"`
}

type Ledger struct {
	Ceiling  *issueCeiling `json:"ceiling,omitempty"` // bound for the allowance and raised at most once on a risk mark
	Attempts []Attempt     `json:"attempts"`
	// Writers holds head profiles from ledgers that recorded them separately.
	Writers map[string]string `json:"writers,omitempty"`
}

func (l Ledger) mergedInvestigation(head string) *Attempt {
	investigation, _ := l.authorship(head, config.RoleInvestigator, true)
	current := l.sinceRelease()
	for i := range current {
		if &current[i] == investigation {
			return investigation
		}
	}
	return nil
}

// releasedFilingHold identifies the hold associated with the latest release.
func (l Ledger) releasedFilingHold(head string) bool {
	for i := len(l.Attempts) - 1; i > 0; i-- {
		if l.Attempts[i].Outcome != outcomeReleased {
			continue
		}
		hold := l.Attempts[i-1]
		return hold.Outcome == outcomeEscalated && hold.Head == head &&
			hold.Statement != nil && hold.Statement.Cause == causeDrafts
	}
	return false
}

const roleKindling = "kindling"

// writes reports whether role's attempts change the worktree, and so can be
// the writer of a head.
func writes(role string) bool {
	return config.Declared(role).Writes
}

// readsReferences reports which roles are instructed to read another repository.
// Judging roles read the repository under review and their brief.
func readsReferences(role string) bool {
	return config.Declared(role).ReadsReferences
}

// current begins after the last deferral, release, completion or
// old hold, within the attempts sinceRelease returns. Profile choice and review
// rounds start fresh after a deferral; the allowance does not (see
// attemptAllowance).
func (l Ledger) current() []Attempt {
	attempts := l.sinceRelease()
	for i := len(attempts) - 1; i >= 0; i-- {
		if attempts[i].Outcome == outcomeDeferred || attempts[i].completedIssue() || attempts[i].Replan != nil && attempts[i].Purpose == purposeCeilingTriage {
			return attempts[i+1:]
		}
	}
	return attempts
}

// sinceRelease returns the entries since the last release or legacy hold.
// Reopening an issue closed as met does not end it, so spending and the
// triage History carry across a reopen.
func (l Ledger) sinceRelease() []Attempt {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := l.Attempts[i]
		if a.Outcome == outcomeReleased || a.Outcome == outcomeStuck {
			return l.Attempts[i+1:]
		}
	}
	return l.Attempts
}

// recordedSpend uses the cost saved at the time of each grant's launches.
func (l Ledger) recordedSpend() float64 {
	return (Ledger{Attempts: l.sinceRelease()}).totalSpend()
}

// lastGrant preserves the link to a blocker across holds and operator stops.
// An intervening attempt means the issue has already proceeded past the grant.
func (l Ledger) lastGrant() *Attempt {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := &l.Attempts[i]
		if a.class().operatorStopped {
			continue
		}
		switch a.Outcome {
		case outcomeRaised, outcomeEscalated, outcomeReleased:
		default:
			return a
		}
	}
	return nil
}

// heldBlockers returns the last grant's recorded blockers that have not been released.
func (l Ledger) heldBlockers() []int {
	grant := l.lastGrant()
	if grant == nil {
		return nil
	}
	return grant.unreleasedBlockers()
}

// recordedPrerequisites keeps evidence across releases because a release does
// not change what the kept head contains. The latest record of a blocker
// decides whether it counts.
func (l Ledger) recordedPrerequisites() []int {
	var prerequisites []int
	for _, a := range l.Attempts {
		prerequisites = slices.DeleteFunc(prerequisites, func(n int) bool {
			return slices.Contains(a.ReleasedBlockers, n)
		})
		if a.Outcome != outcomeDeferred && a.Outcome != outcomeLinked {
			continue
		}
		blockers := a.unreleasedBlockers()
		prerequisites = mergeBlockers(slices.Concat(prerequisites, blockers))
	}
	return prerequisites
}

// deferral returns the last deferral still waiting for an author and the
// triager's or diagnoser's decision that led to it, when the ledger holds it.
// A replan supersedes earlier guidance for the planner. A completion ends
// the deferral for every role.
func (l Ledger) deferral(role string) (deferred, decision *Attempt) {
	attempts := l.sinceRelease()
	for i := len(attempts) - 1; i >= 0; i-- {
		a := &attempts[i]
		if a.class().operatorStopped {
			continue
		}
		if a.completedIssue() || authored(*a, role) || role == config.RolePlanner && a.Outcome == outcomeReplanned {
			return nil, nil
		}
		if a.Outcome == outcomeDeferred {
			prior := Ledger{Attempts: attempts[:i]}.last()
			if prior != nil && (prior.Role == config.RoleTriager || prior.Role == config.RoleDiagnoser) {
				return a, prior
			}
			return a, nil
		}
	}
	return nil, nil
}

func (l Ledger) lastIndex() int {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if !l.Attempts[i].class().operatorStopped && l.Attempts[i].Purpose != purposeEpicSplit {
			return i
		}
	}
	return -1
}

func (l Ledger) last() *Attempt {
	if i := l.lastIndex(); i >= 0 {
		return &l.Attempts[i]
	}
	return nil
}

// refusedDecision records a decision that kindling could not carry out.
func refusedDecision(problem string) Attempt {
	return Attempt{Role: roleKindling, Outcome: outcomeRefused, Detail: problem, Started: time.Now()}
}

// beforeTriage is the ledger without the triage decisions, their assessments
// and refusals that end it, which is the history the stop being triaged left.
func (l Ledger) beforeTriage() Ledger {
	for i := l.lastIndex(); i >= 0; i = l.lastIndex() {
		a := l.Attempts[i]
		if a.Role != config.RoleTriager && a.Outcome != outcomeRefused && a.ClosureFor.IsZero() {
			break
		}
		l.Attempts = l.Attempts[:i]
	}
	return l
}

// releasedPrerequisite returns, when the ledger ends with the maintainer's
// release of a hold, the attempt whose prerequisite need led to that hold.
// Only the entries of the hold itself lie between them.
func (l Ledger) releasedPrerequisite() *Attempt {
	i := l.lastIndex()
	if i < 0 || l.Attempts[i].Outcome != outcomeReleased {
		return nil
	}
	for i--; i >= 0; i-- {
		a := &l.Attempts[i]
		switch {
		case a.class().operatorStopped:
		case a.Outcome == outcomeStopped || a.Outcome == outcomeNotMechanical:
			if a.prerequisiteStop() {
				return a
			}
			return nil
		case a.Outcome == outcomeEscalated || a.Outcome == outcomeRaised || a.Outcome == outcomeRefused ||
			a.Role == config.RoleTriager || a.Role == config.RoleDiagnoser:
		default:
			return nil
		}
	}
	return nil
}

func (a *Attempt) prerequisiteStop() bool {
	return a != nil && (a.Outcome == outcomeStopped || a.Outcome == outcomeNotMechanical) &&
		a.class().is(kindAuthor, kindReviewAttempt, kindJudge, kindMechanical, kindKindling) &&
		a.Need != nil && a.Need.Kind == needPrerequisite
}

func mechanicalRole(role string) bool {
	return config.Declared(role).Mechanical
}

// linkedStops bounds waits introduced by mechanical jobs, which can run again
// on a new head without spending an author attempt.
func (l Ledger) linkedStops(role string) int {
	var count int
	var previous *Attempt
	attempts := l.sinceRelease()
	for i := range attempts {
		a := &attempts[i]
		if a.class().operatorStopped {
			continue
		}
		if a.Outcome == outcomeLinked && previous.prerequisiteStop() && previous.Role == role {
			count++
		}
		previous = a
	}
	return count
}

func (l Ledger) raised() bool {
	last := l.last()
	return last != nil && last.Outcome == outcomeRaised
}

// escalated reports whether the ledger ends with a recorded hold.
func (l Ledger) escalated() bool {
	last := l.last()
	return last != nil && last.Outcome == outcomeEscalated
}

func (l Ledger) totalSpend() float64 {
	var s float64
	for _, a := range l.Attempts {
		s += a.Cost
	}
	return s
}

func harnessFailure(outcome string) bool {
	return outcome == outcomeFailed || outcome == outcomeTimeout || outcome == outcomeAbandoned
}

// trailingHarnessFailures counts consecutive harness failures since the last
// reset and reports whether all were architectural refusals or spread-only
// failures. An operator stop leaves the streak in force.
func (l Ledger) trailingHarnessFailures() (n int, onlyArchRefusals bool) {
	cur := l.current()
	onlyArchRefusals = true
	for i := len(cur) - 1; i >= 0; i-- {
		if !cur[i].class().active(kindAuthor, kindReviewAttempt, kindJudge, kindMechanical, kindClosureAttempt, kindKindling) ||
			config.Declared(cur[i].Role).FailuresExempt {
			continue
		}
		// The finder completed its turn. The checker directly after it
		// accounts for the failed review, including when startup abandons
		// both checkpoints from one verification.
		if a := cur[i]; a.class().is(kindReviewAttempt) && i+1 < len(cur) {
			checker := cur[i+1]
			if checker.Role == config.RoleChecker && checker.Head == a.Head && checker.PlanStarted.Equal(a.PlanStarted) &&
				(a.Outcome == outcomeFailed && a.Detail == checkerFailedDetail ||
					a.Outcome == outcomeAbandoned && checker.Outcome == outcomeAbandoned) {
				continue
			}
		}
		if !harnessFailure(cur[i].Outcome) || cur[i].Outcome == outcomeTimeout && cur[i].Need != nil {
			break
		}
		n++
		// A mixed review still uses the duplicate review's harness-failure policy.
		onlyArchRefusals = onlyArchRefusals && (cur[i].archRefused() || len(cur[i].SpreadCandidates) > 0 && !cur[i].mixedArchReview())
	}
	return n, n > 0 && onlyArchRefusals
}

func (a Attempt) archRefused() bool {
	return a.Refused && (a.Role == config.RoleScout || a.Role == config.RoleArchitecture)
}

// mixedArchReview reports whether the attempt carries both repeated edits and
// scout duplicate candidates. Unlike a spread-only failure, a mixed failure
// leaves the duplicate candidates under their normal review and harness-failure policy.
func (a Attempt) mixedArchReview() bool {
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
		case a.Role == config.RoleScout && a.Outcome == outcomeDone && a.class().is(kindJudge),
			a.Role == config.RoleArchitecture && (a.Outcome == outcomeMore || a.archJudgment()) && a.class().is(kindJudge):
			n, last = 0, nil
		case a.archRefused() && a.class().active(kindJudge) && l.keptChange(head, a.Head):
			n++
			last = a
		}
	}
	return n, last
}

func (l Ledger) incompleteArchitecture(head string, scope time.Time) *Attempt {
	if n, last := archRefusals(l, head, scope); n >= maxHarnessFailures {
		return last
	}
	return nil
}

func (a Attempt) archJudgment() bool {
	return a.Role == config.RoleArchitecture && (a.Outcome == outcomeStructured || a.Outcome == outcomeRestructure)
}

// trailingPushFailures counts missed pushes in the current ledger since the
// last delivered head.
func (l Ledger) trailingPushFailures() int {
	cur := l.current()
	n := 0
	for i := len(cur) - 1; i >= 0; i-- {
		a := cur[i]
		if !a.class().is(kindAuthor, kindReviewAttempt, kindJudge, kindMechanical, kindClosureAttempt, kindKindling) {
			continue
		}
		switch a.Outcome {
		case outcomeRestored:
			return n
		case outcomePushFailed:
			n++
		case outcomeDone, outcomeRebased:
			// A scout is done on a head it only read.
			if a.Head != "" && !a.Unchanged && (writes(a.Role) || a.Outcome == outcomeRebased) {
				return n
			}
		}
	}
	return n
}

// roleArchitect is what earlier ledgers recorded the planner as.
const roleArchitect = "architect"

// authored reports whether a was run by role. A design issue's designer attempts
// were once recorded as the implementer's, and the planner's as the architect's,
// so those entries still count.
func authored(a Attempt, role string) bool {
	if !a.class().is(kindAuthor, kindMechanical) {
		return false
	}
	return a.Role == role ||
		role == config.RoleDesigner && a.Role == config.RoleImplementer ||
		role == config.RolePlanner && a.Role == roleArchitect
}

// currentAttempts counts the attempts in role since the issue was last stuck.
func (l Ledger) currentAttempts(role string) int {
	if fault, _ := l.ceilingFault(); fault != nil {
		l.Attempts = slices.DeleteFunc(slices.Clone(l.Attempts), func(a Attempt) bool {
			return a.Started.Equal(fault.Started)
		})
	}
	return countAttempts(l.current(), role)
}

func (l Ledger) spentAttempts(role string) int {
	if l.ceilingRemainder() != nil {
		return l.remainderRuns(role)
	}
	return countAttempts(l.sinceRelease(), role)
}

func countAttempts(attempts []Attempt, role string) int {
	n := 0
	for _, a := range attempts {
		if authored(a, role) && !a.class().operatorStopped && a.Purpose != purposeCeilingRecovery {
			n++
		}
	}
	return n
}

// sincePlan visits matching attempts in the current plan cycle. For entries
// without a plan identity, the last successful planner entry starts the cycle.
func (l Ledger) sincePlan(planStarted time.Time, match func(Attempt) bool) int {
	current := l.current()
	if planStarted.IsZero() {
		for i := len(current) - 1; i >= 0; i-- {
			if authored(current[i], config.RolePlanner) && !current[i].class().operatorStopped {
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

func (l Ledger) rejections(planStarted time.Time, author string) (count int, latest string) {
	answered := true // The first rejection uses a round of its own.
	if fault, grants := l.ceilingFault(); fault != nil {
		// A ceiling fault consumes no new review cycle. Keep the earlier
		// rounds, excluding at most the one rejected verdict being replaced.
		// The other affected attempts explain the spend, not the allowance.
		var replaced *Attempt
		if d := fault.CeilingDiagnosis; d.Role == config.RoleReviewer {
			history := l.sinceRelease()
			before := history[:len(history)-len(grants)-1]
			for _, a := range slices.Backward(before) {
				if !reviews(a.Role) || a.Plan || a.class().operatorStopped || a.Head != d.Head || !a.PlanStarted.Equal(d.Plan) {
					continue
				}
				switch a.Outcome {
				case outcomeChanges, outcomeDesign:
					if slices.ContainsFunc(d.Affected, a.Started.Equal) {
						replaced = &a
					}
				case outcomeApprove:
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
	count = l.sincePlan(planStarted, func(a Attempt) bool {
		if authored(a, author) && a.Outcome == outcomeDone && a.Head != "" {
			answered = true
		}
		if !a.class().active(kindReviewAttempt) || a.Plan || (a.Outcome != outcomeChanges && a.Outcome != outcomeDesign) {
			return false
		}
		counted := answered
		answered = false
		latest = a.Outcome
		return counted
	})
	return count, latest
}

func reviews(role string) bool {
	return config.Declared(role).Reviews
}

// fixerFailed reports whether the fixer was run on head since the issue was last
// stuck and did not produce a head that passed the checks.
func (l Ledger) fixerFailed(head string) bool {
	for _, a := range l.current() {
		if a.Role == config.RoleFixer && a.From == head && a.Outcome != outcomeDone && a.class().active(kindMechanical) {
			return true
		}
	}
	return false
}

// failedRebaseRepair finds the failed fixer recorded in the same delivery
// batch as a rebase. A delivery explicitly identifies its failed fixer.
// Older clean deliveries were constructed after the fixer finished, whereas
// a resolver's delivery preceded its fixer and must match its starting head.
// Mere adjacency to an undelivered repair does not establish a connection.
func (l Ledger) failedRebaseRepair(head string) *Attempt {
	attempts := l.sinceRelease()
	for i := len(attempts) - 2; i >= 0; i-- {
		delivery, fixer := attempts[i], &attempts[i+1]
		if delivery.Head == head && delivery.rewrote() &&
			(delivery.Role == roleKindling && delivery.Outcome == outcomeRebased ||
				delivery.Role == config.RoleResolver && delivery.Outcome == outcomeDone) &&
			fixer.Role == config.RoleFixer && fixer.class().is(kindMechanical) && fixer.Outcome != outcomeDone {
			if delivery.RebaseRepair != nil {
				if !delivery.RebaseRepair.IsZero() && delivery.RebaseRepair.Equal(fixer.Started) {
					return fixer
				}
			} else if delivery.Role == roleKindling && !fixer.Started.IsZero() && delivery.Started.After(fixer.Started) ||
				delivery.Role == config.RoleResolver && delivery.Head == fixer.From && fixer.Started.After(delivery.Started) {
				return fixer
			}
		}
	}
	return nil
}

// resolverGaveUp reports whether the resolver tried to rebase head and did not
// produce a head that passed the checks.
func (l Ledger) resolverGaveUp(head string) bool {
	for _, a := range l.current() {
		if a.Role == config.RoleResolver && a.From == head && a.Outcome != outcomeDone && a.class().active(kindMechanical) {
			return true
		}
	}
	return false
}

// lastPlanned returns the planner attempt that wrote the latest plan.
func (l Ledger) lastPlanned() *Attempt {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if a := &l.Attempts[i]; authored(*a, config.RolePlanner) && a.Outcome == outcomeDone {
			return a
		}
	}
	return nil
}

// lastDesigned returns the latest attempt in the whole ledger, not only the
// current one, that pushed a designer head, or nil. Its drafts are the ones in
// force.
func (l Ledger) lastDesigned() *Attempt {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if a := &l.Attempts[i]; authored(*a, config.RoleDesigner) && a.Outcome == outcomeDone && a.Head != "" {
			return a
		}
	}
	return nil
}

// owesCodeReview reads the latest delivered author's requirement across the
// whole ledger. A maintainer's commit can break the head's rewrite chain.
func (l Ledger) owesCodeReview() bool {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := &l.Attempts[i]
		if a.Outcome != outcomeDone || a.Head == "" || !a.class().is(kindAuthor) ||
			(a.Role != config.RoleImplementer && a.Role != config.RoleDesigner) {
			continue
		}
		// Designers had their own role before launches recorded turns. Treat
		// an implementer row without turns as a legacy designer row.
		return a.ContinuesCodeHead || a.Role == config.RoleImplementer && len(a.Turns) > 0
	}
	return false
}

// followUpAttempts returns the attempts of an issue that is not a design whose
// follow-ups are in force, oldest first: the latest implementer attempt in the
// ledger after the last completion that pushed a head, which replaces
// the set, then each fixer attempt that pushed a head after it, which adds to
// it.
func (l Ledger) followUpAttempts() []Attempt {
	pushed := func(a Attempt, role string) bool {
		return a.class().is(kindAuthor, kindMechanical) && a.Role == role && a.Outcome == outcomeDone && a.Head != ""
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

// lastAuthor returns the latest attempt of the authoring role since the issue
// was last stuck.
func (l Ledger) lastAuthor(role string) *Attempt {
	return lastAuthorIn(l.current(), role)
}

func lastAuthorIn(attempts []Attempt, role string) *Attempt {
	for i := len(attempts) - 1; i >= 0; i-- {
		if authored(attempts[i], role) && !attempts[i].class().operatorStopped {
			return &attempts[i]
		}
	}
	return nil
}

// Undelivered attempts have no head. Look only as far back as the rewrite or
// rejection of this head, retaining the evidence across a hold release.
func (l Ledger) authorEndedAfterFailedCheck(head, role string) bool {
	for _, a := range slices.Backward(l.Attempts) {
		class := a.class()
		if a.Head == head && (a.rewrote() ||
			class.is(kindReviewAttempt) && (a.Outcome == outcomeChanges || a.Outcome == outcomeDesign)) {
			return false
		}
		if !authored(a, role) || class.operatorStopped {
			continue
		}
		switch a.Outcome {
		case outcomeDone, outcomePushing, outcomePushFailed, outcomeNoChanges, outcomeMet, outcomeMetUnchecked:
			return false
		}
		return (a.FixRounds != nil && *a.FixRounds > 0) || (a.Outcome == outcomeChecksFailed && !a.Refused)
	}
	return false
}

// rewrote reports whether the attempt pushed a mechanical rewrite of From,
// by rebasing the change or making its nits. The implementer's own conflict
// resolution is a new change and records no From.
func (a Attempt) rewrote() bool {
	return !a.Unchanged && a.From != "" && a.Head != "" && (a.Outcome == outcomeRebased || a.Outcome == outcomeDone)
}

// nitDelivery returns the nit delivery whose approved start head can be restored.
func (l Ledger) nitDelivery(head string) *Attempt {
	for _, a := range slices.Backward(l.Attempts) {
		if a.class().is(kindNit) && a.Outcome == outcomeDone && a.Head == head && a.From != "" {
			return &a
		}
	}
	return nil
}

// rebasedTo reports whether head is a pull request rebased onto its base.
func (l Ledger) rebasedTo(head string) bool {
	for _, a := range l.Attempts {
		if a.rewrote() && a.Head == head {
			return true
		}
	}
	return false
}

// rewriteOf reports whether head was produced from reviewed by one or more
// rebases that did not change what the PR does.
func (l Ledger) rewriteOf(head, reviewed string) bool {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if a := l.Attempts[i]; a.Head == head && a.rewrote() && a.From != head {
			return a.From == reviewed || l.rewriteOf(a.From, reviewed)
		}
	}
	return false
}

// keptChange follows rewrites known to have preserved the scouted change.
func (l Ledger) keptChange(head, scouted string) bool {
	if head == scouted {
		return true
	}
	holds := false
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := l.Attempts[i]
		if a.Head != head {
			continue
		}
		if a.Role == config.RoleRechecker && a.Outcome == outcomeHolds {
			holds = true
		}
		if a.rewrote() && a.From != head {
			if a.Outcome != outcomeRebased && !a.class().is(kindNit) && !holds {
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

// recheckRefused reports whether a recheck of head since the issue was last
// stuck ended without finding that the review still holds.
func (l Ledger) recheckRefused(head string, planStarted time.Time) bool {
	for _, a := range l.current() {
		if a.Head == head && a.PlanStarted.Equal(planStarted) && a.refusedRecheck() {
			return true
		}
	}
	return false
}

func (a Attempt) refusedRecheck() bool {
	return a.Role == config.RoleRechecker && a.Outcome != outcomeHolds && a.class().active(kindJudge)
}

// author returns the authoring attempt for open-PR plan and review logic.
func (l Ledger) author(head, role string) *Attempt {
	a, _ := l.authorship(head, role, false)
	return a
}

// authorship walks the recorded rewrite chain backwards in ledger order.
// A checked unchanged plan application can serve review, but filing needs
// the attempt that supplied the change and the rewrites that connect it.
func (l Ledger) authorship(head, role string, requireWriter bool) (*Attempt, []Attempt) {
	var rewrites []Attempt
	for i := len(l.Attempts) - 1; i >= 0 && head != ""; i-- {
		a := &l.Attempts[i]
		if a.Head != head {
			continue
		}
		switch {
		case authored(*a, role) && a.Outcome == outcomeDone && (!requireWriter || !a.Unchanged):
			slices.Reverse(rewrites)
			return a, rewrites
		case a.rewrote() && a.From != head:
			rewrites = append(rewrites, *a)
			head = a.From
		}
	}
	return nil, nil
}

// authorDecisions returns the latest successful implementer's entire account
// for head, following mechanical rewrites. Sites still refer to the author's
// head. An empty or legacy account replaces earlier accounts just as a nonempty
// one does.
func (l Ledger) authorDecisions(head string) []roles.DecisionGroup {
	author, _ := l.authorship(head, config.RoleImplementer, false)
	if author == nil {
		return nil
	}
	return author.Decisions
}

// writer returns the profile whose model wrote head, or nil when none did, as
// for the maintainer's push. A resolver or fixer that produced head is its
// writer. A clean rebase's head is attributed to the profile it records, the
// writer of the head it rebased. Separate writer records still cover heads
// delivered before attempts were staged.
func (l Ledger) writer(head string) *string {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := l.Attempts[i]
		if a.Head != head {
			continue
		}
		if (a.Outcome == outcomeDone || a.Outcome == outcomePushing) && !a.Unchanged && writes(a.Role) {
			return &a.Profile
		}
		if a.Role == roleKindling && (a.Outcome == outcomeRebased || a.Outcome == outcomePushing) && a.From != "" && a.From != head {
			if a.Profile != "" {
				return &a.Profile
			}
			// Older rebase records lack the profile. Following From still
			// yields nil when no attempt wrote that head.
			return l.writer(a.From)
		}
	}
	if p, ok := l.Writers[head]; ok {
		return &p
	}
	return nil
}

// lastProfile returns the profile of the role's latest attempt, or empty.
func (l Ledger) lastProfile(role string) string {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if l.Attempts[i].Role == role && !l.Attempts[i].class().operatorStopped {
			return l.Attempts[i].Profile
		}
	}
	return ""
}

// authorStarted identifies the attempt that wrote head's change; it is zero
// when the ledger records none.
func (l Ledger) authorStarted(head, role string) time.Time {
	if a := l.author(head, role); a != nil {
		return a.Started
	}
	return time.Time{}
}

// sessionBaseline returns a session's cumulative usage when it last ended.
func (l Ledger) sessionBaseline(session string) []agent.Usage {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if l.Attempts[i].Session == session {
			return l.Attempts[i].SessionUsage
		}
	}
	return nil
}

func renderLedger(l Ledger) string {
	var b strings.Builder
	b.WriteString("**Kindling ledger.** Recent attempts and recorded spend.\n\n")
	b.WriteString("| Started | Role | Profile | Outcome | Need | Turns | Tokens (input / cached input / cache write / output) | Cost |\n| --- | --- | --- | --- | --- | --- | --- | --- |\n")
	footer := fmt.Sprintf("\nTotal recorded spend: $%.2f", l.totalSpend())
	const omitted = "\n\nOlder rows omitted."
	var rows []string
	size := b.Len() + len(footer) + len(omitted) + len(keyMarker(kindLedger, "ledger")) + len("\n\n\n")
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := l.Attempts[i]
		role := a.Role
		if a.Plan {
			role += " (plan)"
		}
		if a.class().is(kindNit) {
			role += " (nits)"
		}
		need := ""
		if a.Need != nil {
			need = a.Need.Kind
		}
		if a.Outcome == outcomeEscalated && a.Statement != nil && a.Statement.URL != "" {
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
				addTokens(&total, u.Tokens)
			}
			tokens = fmt.Sprintf("%d / %d / %d / %d", total.Input, total.CacheRead, total.CacheWrite, total.Output)
		}
		cost := fmt.Sprintf("$%.2f", a.Cost)
		if a.Outcome == outcomeAbandoned {
			if len(a.Usage) == 0 && a.Cost == 0 {
				tokens, cost = "unknown", "unknown"
			} else {
				cost += " (incomplete)"
			}
		}
		row := fmt.Sprintf("| %s | %s | `%s` | %s | %s | %s | %s | %s |\n",
			a.Started.UTC().Format("2006-01-02 15:04"), role, a.Profile, neutralise(a.Outcome), need, turns, tokens, cost)
		if size+len(row) > maxCommentBody {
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
	Refuted             []refutedFinding `json:"refuted,omitempty"`
	Profile             string           `json:"profile"`
	ReviewerRole        string           `json:"reviewer_role,omitempty"`
	Risky               bool             `json:"risky,omitempty"`
	Family              string           `json:"family,omitempty"` // same or unknown relative to the author
	Author              string           `json:"author,omitempty"`
	CheckerSameFamily   bool             `json:"checker_same_family,omitempty"`
	FilingWarning       string           `json:"filing_warning,omitempty"`
	Nits                reviewNits       `json:"nits,omitzero"`
	Carried             *carriedReview   `json:"carried,omitempty"`
}

type nitStatus string

const (
	nitPending nitStatus = "pending"
	nitMade    nitStatus = "made"
	nitDropped nitStatus = "dropped"
)

type reviewNits struct {
	Status     nitStatus `json:"status"`
	Reason     string    `json:"reason,omitempty"`
	Uneditable []string  `json:"uneditable,omitempty"`
}

// carriedReview marks a review carried to a later head. Its comment links to
// the comment holding the full text.
type carriedReview struct {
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

type scoutReport struct {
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
	Verified      *verifiedFinding         `json:"verified,omitempty"`
	Draft         *draft                   `json:"draft,omitempty"` // the issue this finding starts at merge
	DraftEvidence *reviewDraftEvidence     `json:"draft_evidence,omitempty"`
	Edits         []templateLineEdit       `json:"edit,omitempty"`
	CoveredBy     string                   `json:"covered_by,omitempty"` // another follow-up represents this finding
}

type verifiedFinding struct {
	Question    reviewpolicy.Question    `json:"question"`
	Origin      reviewpolicy.Origin      `json:"origin"`
	Trigger     reviewpolicy.Trigger     `json:"trigger"`
	Consequence reviewpolicy.Consequence `json:"consequence"`
	Elsewhere   []Location               `json:"elsewhere,omitempty"`
	Title       string                   `json:"title"`
	DoneWhen    string                   `json:"done_when"`
}

type refutedFinding struct {
	Location
	Body   string `json:"body"`
	Reason string `json:"reason"`
}

func (f Finding) dispositionText() string {
	if f.Disposition != "" {
		return string(f.Disposition)
	}
	return f.Severity // reviews recorded before the checker
}

func renderReview(r Review) string {
	const pathLimit = 512
	var refuted strings.Builder
	if r.Carried == nil && len(r.Refuted) > 0 {
		refuted.WriteString("\n\n### Findings that did not hold\n")
		for _, f := range r.Refuted {
			path := truncateBytes(neutralise(f.Path), pathLimit)
			evidence := truncateBytes(neutralise(oneLine(f.Body, 400)), 400)
			fmt.Fprintf(&refuted, "\n- `%s:%d`: %s **Reason:** %s", path, f.Line, evidence, neutralise(f.Reason))
		}
	}
	// Reserve the complete refutation list, display marker and final ellipsis.
	limit := max(0, maxCommentBody-1024-refuted.Len()-len("…"))

	var b strings.Builder
	title := "Kindling review"
	if r.Risky {
		title = "Kindling risky-change review"
	}
	fmt.Fprintf(&b, "**%s** of %s by `%s`: **%s**\n\n", title, shortSHA(r.Head), r.Profile, r.Verdict)
	if c := r.Carried; c != nil {
		fmt.Fprintf(&b, "Carried over from %s: %s\n\n", shortSHA(c.From), neutralise(c.Note))
		if c.URL != "" {
			fmt.Fprintf(&b, "The [review of %s](%s) still holds.\n", shortSHA(c.Origin), c.URL)
		} else {
			fmt.Fprintf(&b, "The review of %s above still holds.\n", shortSHA(c.Origin))
		}
	} else {
		fmt.Fprintln(&b, neutralise(r.Summary))
	}
	switch r.Family {
	case "same":
		fmt.Fprintf(&b, "\n**Same model family.** This judgment comes from the model family of `%s`, which wrote the head, because kindling's configuration lists no profile of another family for this role that can run.\n", neutralise(r.Author))
	case "unknown":
		fmt.Fprintf(&b, "\n**Model family unknown.** The model family of `%s`, which wrote the head, is not in kindling's configuration, so this judgment may come from the same family.\n", neutralise(r.Author))
	}
	allDropped := r.Nits.Status == nitDropped
	if allDropped || (r.Nits.Status == nitMade && len(r.Nits.Uneditable) > 0) {
		fmt.Fprintf(&b, "\n\n### Dropped nits\n\n%s\n", neutralise(r.Nits.Reason))
		type droppedNit struct {
			location string
			body     string
		}
		var nits []droppedNit
		budget := limit - b.Len()
		for _, f := range r.Findings {
			if f.Disposition == reviewpolicy.Nit && (allDropped || slices.Contains(r.Nits.Uneditable, f.Path)) {
				path := truncateBytes(neutralise(f.Path), pathLimit)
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
					cut := truncateBytes(neutralise(nit.body), share)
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
			fmt.Fprintf(&b, "\n**Checker used the author's model family.** The checker shares the family of `%s`, which wrote the head.\n", neutralise(r.Author))
		}
		if r.FilingWarning != "" {
			fmt.Fprintf(&b, "\n**Follow-up filing limit.** The combined author, correctness and architectural drafts exceed the limit (%s). Filing waits for a maintainer decision after merge if the batch remains over the limit.\n", r.FilingWarning)
		}
		writeFindings(&b, r.Findings)
		if refuted.Len() > 0 {
			return truncateBytes(b.String(), limit) + refuted.String()
		}
	}
	return b.String()
}

func neutralise(s string) string {
	return field.Neutralise(s)
}

func oneLine(s string, n int) string {
	line := []rune(strings.Join(strings.Fields(s), " "))
	if len(line) > n {
		return string(line[:n-1]) + "…"
	}
	return string(line)
}

// truncateBytes caps the prefix at n bytes before adding an ellipsis.
func truncateBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

func writeFindings(b *strings.Builder, findings []Finding) {
	for _, f := range findings {
		fmt.Fprintf(b, "\n- **%s**", f.dispositionText())
		if f.Severity == severityBlocking && f.Ground != "" {
			fmt.Fprintf(b, " (%s)", f.Ground)
		}
		if f.Path != "" {
			fmt.Fprintf(b, " `%s:%d`", f.Path, f.Line)
		}
		if f.Capped {
			b.WriteString(" (capped because it carries no earlier block and lies on an unchanged line)")
		}
		fmt.Fprintf(b, ": %s", neutralise(oneLine(f.Body, 2000)))
		if f.filesFollowUp() {
			fmt.Fprintf(b, " Files the issue %q when the pull request merges.", neutralise(oneLine(f.Draft.Title, 200)))
		}
		if f.CoveredBy != "" {
			fmt.Fprintf(b, " Covered by %s.", neutralise(f.CoveredBy))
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

func renderPlan(p Plan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**Kindling plan** by `%s`\n\n%s", p.Profile, neutralise(p.Text))
	return b.String()
}

func (l Ledger) ceilingTriage() *Attempt {
	for _, a := range l.sinceRelease() {
		if a.Role == config.RoleTriager && a.Purpose == purposeCeilingTriage {
			return &a
		}
	}
	return nil
}

func (l Ledger) ceilingRemainder() *Attempt {
	for _, a := range slices.Backward(l.sinceRelease()) {
		if a.Replan != nil && a.Purpose == purposeCeilingTriage {
			return &a
		}
	}
	return nil
}

// An external hold may interrupt applying a split. Its release cannot
// abandon the already recorded decision or give its writes a new key.
// Grouping a full epic is part of applying the split, not a later decision.
func (l Ledger) pendingCeilingSplit() *Attempt {
	for i := l.lastIndex(); i >= 0; i = l.lastIndex() {
		a := l.Attempts[i]
		switch a.Outcome {
		case outcomeReleased, outcomeRaised, outcomeEscalated:
			l.Attempts = l.Attempts[:i]
			continue
		}
		if a.Role == config.RoleTriager && a.Purpose == purposeCeilingTriage &&
			a.Outcome == outcomeDone && a.Triage != nil && a.Triage.Action == triageSplit {
			return &a
		}
		break
	}
	return nil
}

func (l Ledger) remainderRuns(role string) int {
	completion := l.ceilingRemainder()
	if completion == nil {
		return 0
	}
	count := 0
	for _, a := range slices.Backward(l.sinceRelease()) {
		if a.Started.Equal(completion.Started) {
			break
		}
		if authored(a, role) {
			count++
		}
	}
	return count
}
