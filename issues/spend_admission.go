package issues

import (
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/review"
)

// SpendRoute identifies the controller's ordinary route into a requested step.
type SpendRoute uint8

const (
	OrdinarySpendRoute SpendRoute = iota
	FirstReview
	NarrowedReplan
	ApprovedDelivery
)

// SpendSequence names the credited author grant for first review or the
// applied triage grant for a narrowed replan, or the approving verdict that
// opened a finishing pass.
type SpendSequence struct {
	Route  SpendRoute
	Anchor string
}

type SpendStage uint8

const (
	SpendOther  SpendStage = iota
	SpendTriage            // Ordinary triage on a rejecting review.
	SpendPlanner
	SpendAuthor
	SpendRebase
	SpendResolver
	SpendRebaseFixer
	SpendScout
	SpendRisk
	SpendStructural
	SpendArchitecture
	SpendWiderSearch
	SpendReviewer
	SpendChecker
	SpendRechecker
	SpendNits
)

// SpendMember distinguishes parallel members of the same stage. A stage with
// no fan-out uses an empty member.
type SpendMember struct {
	Stage  SpendStage
	Member string
}

// SpendBinding pins a step to the scope (body revision), plan, workflow
// revision, owned open PR and exact head. Plan can be empty.
type SpendBinding struct {
	Scope    string
	Plan     string
	Workflow string
	PR       int
	Head     string
}

type SpendTrigger uint8

const (
	SpendInitialTrigger SpendTrigger = iota
	SpendMoreTrigger
	SpendStructureTrigger
)

// SpendStep is the ordinary due step. The controller supplies ordinary
// ordering, prerequisites, skips and fan-out, and tags credited steps with
// their sequence even when granted below the ceiling. An untagged step
// admitted to finishing uses the returned sequence. Slot is one-based.
// Predecessor identifies the triage, planner or author result being followed,
// the reviewer result for a checker, or the rebase job for its model turns.
// An ordinary triage grant uses the rejecting verdict's ID as its predecessor.
// In a finishing pass the approving verdict that opened it replaces the
// delivery as the review predecessor. A nit names its own approving verdict.
type SpendStep struct {
	Sequence    SpendSequence
	Binding     SpendBinding
	Member      SpendMember
	Trigger     SpendTrigger // Ordinary advisory trigger.
	Slot        int
	Predecessor string
	BaseTarget  string // The pinned base commit for a rebase job.
}

type SpendGrantState uint8

const (
	SpendInFlight SpendGrantState = iota
	SpendSucceeded
	SpendFailed   // Includes refused, expired and fenced grants.
	SpendFallback // The ordinary re-check permits full review.
)

// SpendGrant is a grant and its recorded outcome. ID also identifies its
// result. Result is the accepted plan binding or the verified author delivery,
// depending on the stage. A rebase job has its own grant even if mechanical.
type SpendGrant struct {
	ID            string
	Step          SpendStep
	AtGrant       *SpendOutcome // Required for credited triage and approved-delivery grants.
	State         SpendGrantState
	Result        SpendBinding
	Narrowing     *SpendNarrowingEvidence
	Push          *SpendRebasePush
	CommonFailure bool // A stop that applies across roles.
}

// SpendNarrowingEvidence pairs the Triager's quotes with the admitted plan
// text and observed replacement body. VerifiedRewrite means the controller
// verified application of that body and retention of the bound PR.
// RequirementDecision, when supplied, identifies a verified decision covering
// the changed requirement. The Triager owns the semantic reduction judgment.
type SpendNarrowingEvidence struct {
	Action              string
	PRDisposition       string
	VerifiedRewrite     bool
	AppliedScope        string
	OldPlanText         string
	AppliedBody         string
	ObligationQuote     string
	FindingID           string
	FindingQuote        string
	ExclusionQuote      string
	Explanation         string
	RemainingWork       string
	RequirementChanged  bool
	RequirementDecision string
}

type SpendCheckedFinding struct {
	ScopeFinding
	Text string
}

// SpendVerdict records a substantive delivery verdict after all required
// reviews and checks of findings. Supply them oldest first, including those
// from before the reset and from other plans and pull requests.
type SpendVerdict struct {
	ID        string
	Binding   SpendBinding
	Delivery  string
	Verdict   review.Verdict
	Findings  []SpendCheckedFinding
	MoveCount int // Number of confirmed head moves recorded at the verdict.
}

// SpendRebasePush is evidence of the job's verified push, including a folded
// repair if any. Invalidated lists the review members whose evidence the
// controller found no longer applies on the successor.
type SpendRebasePush struct {
	PR          int
	SourceHead  string
	BaseTarget  string
	Head        string
	Invalidated []SpendMember
}

type SpendMoveKind uint8

const (
	SpendUnrelatedMove SpendMoveKind = iota
	SpendRebaseMove
	SpendNitMove
	SpendNitRestore
	SpendCIMove
)

// SpendHeadMove records a confirmed PR push, including pushes whose purpose
// was unknown. The controller classifies verified rebases and nit edits
// using their ordinary evidence. AfterGrants locates the push in grant order.
// A CI delivery requires its recorded required-check failure and no other
// assignment. A move during the pass names the job or nit grant it settles.
type SpendHeadMove struct {
	From            SpendBinding
	Head            string
	Kind            SpendMoveKind
	AfterGrants     int
	GrantID         string
	CIFailure       string
	OtherAssignment bool
}

type SpendRequest struct {
	Spend             SpendOutcome
	ResolutionPending bool // A recorded resolution owns the next step.
	RecordedFault     bool // A diagnosed fault explains this stop.
	PositiveScope     bool // Independent positive scope evidence applies.
	ConfirmedBlocker  bool // A confirmed review blocker remains outstanding.
	WithoutModel      bool // Ordinary delivery can finish without a new grant.
	GrantID           string
	Step              SpendStep
	Slots             int // Ordinary grant limit for this member and trigger.
}

// SpendHistory is scoped to one issue. Grants are oldest first. ResetAt is
// the number granted before the latest release or reset, regardless of when
// their outcomes arrived.
type SpendHistory struct {
	Grants        []SpendGrant
	Verdicts      []SpendVerdict
	ResetAt       int
	Moves         []SpendHeadMove // All confirmed moves in order, including unrelated pushes.
	FinishingStop string          // The recorded terminal reason for the pass since ResetAt.
}

type SpendPath uint8

const (
	SpendCeilingPath SpendPath = iota
	SpendCapPath
	SpendOrdinary
	SpendException
	SpendRecorded // The ID already exists and cannot create a grant.
	SpendWithoutModel
)

type SpendAdmission struct {
	Path           SpendPath
	Sequence       SpendSequence
	Member         SpendMember
	Resume         bool // An exact in-flight identity can settle its existing grant.
	StartFinishing bool // An approved-delivery exception with false continues the existing pass.
	Reason         string
}

// spendSequenceState is reconstructed from immutable grant identities, their
// outcomes and the verified push. It holds no persistent allowance state.
type spendSequenceState struct {
	binding     SpendBinding
	due         SpendStage // Planner or Author, then Reviewer for the round.
	predecessor string
	delivery    string
	reviews     map[spendReviewKey][]SpendGrant
	finishing   bool
	rebase      *SpendGrant
	rebased     bool
	resolver    *SpendGrant
	fixer       *SpendGrant
	nits        map[string]SpendGrant // Keyed by approving verdict.
	nitMove     *SpendHeadMove
	recheckable bool
}

type spendReviewKey struct {
	member  SpendMember
	trigger SpendTrigger
}

func (h SpendHistory) admits(step SpendStep) bool {
	sequence := step.Sequence
	if sequence.Anchor == "" || h.ResetAt < 0 || h.ResetAt > len(h.Grants) {
		return false
	}
	state, start := h.openSpendSequence(sequence)
	if state == nil {
		return false
	}
	for i, g := range h.Grants {
		if g.Step.Sequence.Route != sequence.Route {
			continue
		}
		if g.Step.Sequence != sequence {
			if i >= h.ResetAt {
				return false // A different sequence has already used this allowance.
			}
			continue
		}
		if i < h.ResetAt || i <= start || !state.accepts(g.Step) || !state.record(g) {
			return false
		}
	}
	if rebaseTurn(step.Member.Stage) && (state.rebase == nil || state.rebase.State != SpendInFlight) {
		return false
	}
	if !state.accepts(step) {
		return false
	}
	return !slices.ContainsFunc(h.Verdicts, func(v SpendVerdict) bool {
		return v.Verdict != "" && state.delivery != "" &&
			(v.Delivery == state.delivery || v.Binding == state.binding)
	})
}

func (h SpendHistory) openSpendSequence(sequence SpendSequence) (*spendSequenceState, int) {
	i := slices.IndexFunc(h.Grants, func(g SpendGrant) bool { return g.ID == sequence.Anchor })
	if i < 0 {
		return nil, 0
	}
	anchor := h.Grants[i]
	if anchor.State != SpendSucceeded {
		return nil, 0
	}
	state := &spendSequenceState{reviews: make(map[spendReviewKey][]SpendGrant), predecessor: anchor.ID}
	switch sequence.Route {
	case FirstReview:
		if anchor.Step.Sequence.Route != OrdinarySpendRoute || anchor.Step.Member.Stage != SpendAuthor ||
			!anchor.Result.openPR() ||
			h.latestSpendVerdict() != nil {
			return nil, 0
		}
		state.binding, state.due, state.delivery = anchor.Result, SpendReviewer, anchor.ID
	case NarrowedReplan:
		if i < h.ResetAt || !h.verifiedNarrowing(anchor) {
			return nil, 0
		}
		state.binding, state.due = anchor.Step.Binding, SpendPlanner
		state.binding.Scope, state.binding.Plan = anchor.Narrowing.AppliedScope, ""
	default:
		return nil, 0
	}
	return state, i
}

func (h SpendHistory) latestSpendVerdict() *SpendVerdict {
	for i := len(h.Verdicts) - 1; i >= 0; i-- {
		if h.Verdicts[i].Verdict != "" {
			return &h.Verdicts[i]
		}
	}
	return nil
}

func (b SpendBinding) openPR() bool {
	return b.Scope != "" && b.PR > 0 && b.Head != ""
}

func (h SpendHistory) verifiedNarrowing(g SpendGrant) bool {
	n := g.Narrowing
	b := g.Step.Binding
	if n == nil || g.Step.Member.Stage != SpendTriage || g.Step.Sequence.Route != OrdinarySpendRoute ||
		g.AtGrant == nil || *g.AtGrant != BelowLimits || n.Action != "change" || n.PRDisposition != "keep" ||
		!n.VerifiedRewrite || !b.openPR() || b.Plan == "" || n.AppliedScope == "" || n.AppliedScope == b.Scope ||
		strings.TrimSpace(n.Explanation) == "" || strings.TrimSpace(n.RemainingWork) == "" ||
		n.RequirementChanged && strings.TrimSpace(n.RequirementDecision) == "" ||
		!includesSpendQuote(n.OldPlanText, n.ObligationQuote) || !includesSpendQuote(n.AppliedBody, n.ExclusionQuote) {
		return false
	}
	v := h.latestSpendVerdict()
	return v != nil && v.ID != "" && v.ID == g.Step.Predecessor && v.Binding == b && v.Verdict == review.Changes &&
		slices.ContainsFunc(v.Findings, func(f SpendCheckedFinding) bool {
			return f.ID != "" && f.ID == n.FindingID && f.Disposition == review.Block &&
				includesSpendQuote(f.Text, n.FindingQuote)
		})
}

func includesSpendQuote(source, quote string) bool {
	return strings.TrimSpace(quote) != "" && strings.Contains(source, quote)
}

func (s *spendSequenceState) accepts(step SpendStep) bool {
	stage := step.Member.Stage
	if rebaseTurn(stage) {
		return s.acceptsRebaseTurn(step)
	}
	if !s.finishRebase() || s.binding != step.Binding {
		return false
	}
	if stage == SpendRebase {
		return s.rebase == nil && step.BaseTarget != "" && step.Slot == 1 && step.Predecessor == s.predecessor
	}
	if s.due == SpendPlanner || s.due == SpendAuthor {
		return stage == s.due && step.Slot == 1 && step.Predecessor == s.predecessor
	}
	if s.finishing {
		switch stage {
		case SpendNits:
			_, used := s.nits[step.Predecessor]
			return !used && s.nitMove == nil && step.Slot == 1 &&
				step.Member.Member == "" && step.Trigger == SpendInitialTrigger
		case SpendRechecker:
			if !s.recheckable {
				return false
			}
		case SpendWiderSearch:
			return false // Finishing accounts for the wider search under its advisory trigger.
		}
		if s.nitMove != nil || !advisoryStage(stage) && step.Slot != 1 {
			return false
		}
	} else if stage == SpendRechecker {
		return false
	}
	if s.due != SpendReviewer || !reviewStage(stage) {
		return false
	}
	if step.Trigger != SpendInitialTrigger &&
		(!s.finishing || !advisoryStage(stage) || step.Trigger > SpendStructureTrigger) {
		return false
	}
	if s.finishing && (advisoryStage(stage) || stage == SpendRechecker) && step.Member.Member != "" {
		return false
	}
	attempts := s.reviews[spendReviewKey{step.Member, step.Trigger}]
	if step.Slot != len(attempts)+1 || len(attempts) > 0 && attempts[len(attempts)-1].State != SpendFailed {
		return false
	}
	if stage == SpendChecker {
		return s.hasReviewer(step.Predecessor)
	}
	return step.Predecessor == s.delivery
}

func rebaseTurn(stage SpendStage) bool {
	return stage == SpendResolver || stage == SpendRebaseFixer
}

func reviewStage(stage SpendStage) bool {
	switch stage {
	case SpendScout, SpendRisk, SpendStructural, SpendArchitecture, SpendWiderSearch,
		SpendReviewer, SpendChecker, SpendRechecker:
		return true
	default:
		return false
	}
}

func advisoryStage(stage SpendStage) bool {
	return stage == SpendScout || stage == SpendArchitecture
}

func (s *spendSequenceState) hasReviewer(id string) bool {
	for key, grants := range s.reviews {
		if key.member.Stage == SpendReviewer && slices.ContainsFunc(grants, func(g SpendGrant) bool {
			return g.ID == id && g.State == SpendSucceeded
		}) {
			return true
		}
	}
	return false
}

func (s *spendSequenceState) record(g SpendGrant) bool {
	stage := g.Step.Member.Stage
	if g.ID == "" || g.CommonFailure ||
		g.State == SpendFailed && !advisoryStage(stage) && stage != SpendNits ||
		g.State == SpendFallback && stage != SpendRechecker {
		return false
	}
	switch stage {
	case SpendPlanner, SpendAuthor:
		return s.recordDelivery(g)
	case SpendRebase:
		s.rebase = &g
	case SpendResolver:
		s.resolver = &g
	case SpendRebaseFixer:
		s.fixer = &g
	case SpendNits:
		s.nits[g.Step.Predecessor] = g
	default:
		key := spendReviewKey{g.Step.Member, g.Step.Trigger}
		s.reviews[key] = append(s.reviews[key], g)
	}
	return true
}

func (s *spendSequenceState) recordDelivery(g SpendGrant) bool {
	if g.State != SpendSucceeded {
		return false // Still settling, so no successor is due.
	}
	result := s.binding
	if g.Step.Member.Stage == SpendPlanner {
		result.Plan, result.Workflow = g.Result.Plan, g.Result.Workflow
		if result.Plan == "" || result != g.Result {
			return false
		}
		s.due = SpendAuthor
	} else {
		result.Head = g.Result.Head
		if !result.openPR() || result != g.Result {
			return false
		}
		s.due, s.delivery = SpendReviewer, g.ID
	}
	s.binding, s.predecessor = result, g.ID
	return true
}

func (s *spendSequenceState) acceptsRebaseTurn(step SpendStep) bool {
	if s.rebase == nil || s.rebased || step.Binding != s.rebase.Step.Binding ||
		step.Predecessor != s.rebase.ID || step.Slot != 1 || s.fixer != nil {
		return false
	}
	if step.Member.Stage == SpendResolver {
		return s.resolver == nil
	}
	return s.resolver == nil || s.resolver.State == SpendSucceeded
}

func (s *spendSequenceState) finishRebase() bool {
	job := s.rebase
	if job == nil || s.rebased {
		return true
	}
	push := job.Push
	if s.finishing && push != nil && push.Head != s.binding.Head {
		return false // The finishing history must confirm the move.
	}
	return s.applyRebase()
}

func (s *spendSequenceState) applyRebase() bool {
	job := s.rebase
	push := job.Push
	if job.State != SpendSucceeded || push == nil || push.PR != s.binding.PR ||
		push.SourceHead != s.binding.Head || push.BaseTarget != job.Step.BaseTarget ||
		push.Head == "" || push.Head == s.binding.Head && len(push.Invalidated) != 0 ||
		s.resolver != nil && s.resolver.State != SpendSucceeded ||
		s.fixer != nil && s.fixer.State != SpendSucceeded {
		return false
	}
	changed := s.binding.Head != push.Head
	s.binding.Head = push.Head
	s.rebased = true
	advisoryInvalidated := s.finishing && changed && slices.ContainsFunc(push.Invalidated, func(m SpendMember) bool {
		return advisoryStage(m.Stage)
	})
	for key := range s.reviews {
		if slices.Contains(push.Invalidated, key.member) ||
			s.finishing && changed && key.member.Stage == SpendRechecker ||
			advisoryInvalidated && advisoryStage(key.member.Stage) {
			delete(s.reviews, key)
		}
	}
	return true
}
