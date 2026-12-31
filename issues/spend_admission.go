package issues

import (
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/review"
)

// SpendRoute identifies the controller's ordinary route into a requested step.
// Only FirstReview and NarrowedReplan can receive an exception here. Ledgers
// store the value, so append new routes.
type SpendRoute uint8

const (
	OrdinarySpendRoute SpendRoute = iota
	FirstReview
	NarrowedReplan
	ApprovedDelivery
)

// SpendSequence names the credited author grant for first review or the
// applied triage grant for a narrowed replan.
type SpendSequence struct {
	Route  SpendRoute
	Anchor string
}

// SpendStage names the work a step does. Ledgers store the value, so append
// new stages.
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
)

// SpendMember distinguishes parallel members of the same stage. A stage with
// no fan-out uses an empty member.
type SpendMember struct {
	Stage  SpendStage
	Member string
}

// SpendBinding pins a step to the scope (body revision), plan, owned open PR
// and exact head. The Plan is empty while the replacement plan is due.
type SpendBinding struct {
	Scope string
	Plan  string
	PR    int
	Head  string
}

// SpendStep is the ordinary due step. The controller supplies ordinary
// ordering, prerequisites, skips and fan-out, and tags credited steps with
// their sequence even when granted below the ceiling. Slot is one-based.
// Predecessor identifies the triage, planner or author result being followed,
// the reviewer result for a checker, or the rebase job for its model turns.
// An ordinary triage grant uses the rejecting verdict's ID as its predecessor.
type SpendStep struct {
	Sequence    SpendSequence
	Binding     SpendBinding
	Member      SpendMember
	Slot        int
	Predecessor string
	BaseTarget  string // The pinned base commit for a rebase job.
}

type SpendGrantState uint8

const (
	SpendInFlight SpendGrantState = iota
	SpendSucceeded
	SpendFailed // Includes refused, expired and fenced grants.
)

// SpendGrant is a grant and its recorded outcome. ID also identifies its
// result. Result is the accepted plan binding or the verified author delivery,
// depending on the stage. A rebase job has its own grant even if mechanical.
type SpendGrant struct {
	ID        string
	Step      SpendStep
	AtGrant   *SpendOutcome // Required evidence for a credited triage grant.
	State     SpendGrantState
	Result    SpendBinding
	Narrowing *SpendNarrowingEvidence
	Push      *SpendRebasePush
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

// SpendVerdict records a final round verdict. Supply issue-wide verdicts,
// including those from before the reset and from other plans and pull requests.
type SpendVerdict struct {
	ID       string
	Binding  SpendBinding
	Delivery string
	Verdict  review.Verdict
	Findings []SpendCheckedFinding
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

type SpendRequest struct {
	Spend             SpendOutcome
	ResolutionPending bool // A recorded resolution owns the next step.
	GrantID           string
	Step              SpendStep
	Slots             int // Ordinary grant limit for the requested member.
}

// SpendHistory is scoped to one issue. Grants are oldest first. ResetAt is
// the number granted before the latest release or reset, regardless of when
// their outcomes arrived.
type SpendHistory struct {
	Grants   []SpendGrant
	Verdicts []SpendVerdict
	ResetAt  int
}

type SpendPath uint8

const (
	SpendCeilingPath SpendPath = iota
	SpendCapPath
	SpendOrdinary
	SpendException
	SpendRecorded // The ID already exists and cannot create a grant.
)

type SpendAdmission struct {
	Path     SpendPath
	Sequence SpendSequence // Populated for an exception.
	Member   SpendMember
	Resume   bool // An exact in-flight identity can settle its existing grant.
}

// AssessSpendAdmission applies the monetary limit to an ordinary due step.
// Controllers check holds and other non-spend prerequisites and persist grants
// before dispatch. Resuming a recorded turn makes no new grant.
func AssessSpendAdmission(request SpendRequest, history SpendHistory) SpendAdmission {
	if request.GrantID != "" {
		if i := slices.IndexFunc(history.Grants, func(g SpendGrant) bool { return g.ID == request.GrantID }); i >= 0 {
			g := history.Grants[i]
			return SpendAdmission{Path: SpendRecorded, Resume: g.State == SpendInFlight && g.Step == request.Step}
		}
	}
	if request.Spend == AtCap {
		return SpendAdmission{Path: SpendCapPath}
	}
	if request.ResolutionPending {
		return SpendAdmission{Path: SpendCeilingPath}
	}
	if request.Spend == BelowLimits {
		return SpendAdmission{Path: SpendOrdinary}
	}
	if request.Step.Slot > request.Slots || !history.admits(request.Step) {
		return SpendAdmission{Path: SpendCeilingPath}
	}
	return SpendAdmission{Path: SpendException, Sequence: request.Step.Sequence, Member: request.Step.Member}
}

// spendSequenceState is reconstructed from immutable grant identities, their
// outcomes and the verified push. It holds no persistent allowance state.
type spendSequenceState struct {
	binding     SpendBinding
	due         SpendStage // Planner or Author, then Reviewer for the round.
	predecessor string
	delivery    string
	reviews     map[SpendMember][]SpendGrant
	rebase      *SpendGrant
	rebased     bool
	resolver    *SpendGrant
	fixer       *SpendGrant
}

func (h SpendHistory) admits(step SpendStep) bool {
	state := h.replay(step.Sequence)
	if state == nil || rebaseTurn(step.Member.Stage) && (state.rebase == nil || state.rebase.State != SpendInFlight) {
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

// NextSlot numbers a member's next grant using the same replay as admission,
// retaining slots across a verified rebase when their evidence still applies.
func (h SpendHistory) NextSlot(step SpendStep) int {
	if state := h.replay(step.Sequence); state != nil && state.finishRebase() {
		return state.nextSlot(step.Member)
	}
	return 1
}

func (h SpendHistory) replay(sequence SpendSequence) *spendSequenceState {
	if sequence.Anchor == "" || h.ResetAt < 0 || h.ResetAt > len(h.Grants) {
		return nil
	}
	state, start := h.openSpendSequence(sequence)
	if state == nil {
		return nil
	}
	for i, g := range h.Grants {
		if g.Step.Sequence.Route != sequence.Route {
			continue
		}
		if g.Step.Sequence != sequence {
			if i >= h.ResetAt {
				return nil // A different sequence has already used this allowance.
			}
			continue
		}
		if i < h.ResetAt || i <= start || !state.accepts(g.Step) || !state.record(g) {
			return nil
		}
	}
	return state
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
	state := &spendSequenceState{reviews: make(map[SpendMember][]SpendGrant), predecessor: anchor.ID}
	switch sequence.Route {
	case FirstReview:
		if anchor.Step.Sequence.Route != OrdinarySpendRoute || anchor.Step.Member.Stage != SpendAuthor ||
			!anchor.Result.openPR() ||
			slices.ContainsFunc(h.Verdicts, func(v SpendVerdict) bool { return v.Verdict != "" }) {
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

func (b SpendBinding) openPR() bool {
	return b.Scope != "" && b.PR > 0 && b.Head != ""
}

func (h SpendHistory) verifiedNarrowing(g SpendGrant) bool {
	n := g.Narrowing
	b := g.Step.Binding
	if n == nil || g.Step.Member.Stage != SpendTriage || g.Step.Sequence.Route != OrdinarySpendRoute ||
		g.AtGrant == nil || *g.AtGrant != BelowLimits || n.Action != "change" || n.PRDisposition != "keep" ||
		!n.VerifiedRewrite || !b.openPR() || b.Plan == "" {
		return false
	}
	return slices.ContainsFunc(h.Verdicts, func(v SpendVerdict) bool {
		return v.ID != "" && v.ID == g.Step.Predecessor && v.Binding == b && n.Matches(v)
	})
}

// Matches checks the narrowing account against its plan, replacement and
// checked verdict. The controller verifies the rewrite separately.
func (n SpendNarrowingEvidence) Matches(v SpendVerdict) bool {
	return v.Verdict == review.Changes && n.AppliedScope != "" && n.AppliedScope != v.Binding.Scope &&
		strings.TrimSpace(n.Explanation) != "" && strings.TrimSpace(n.RemainingWork) != "" &&
		(!n.RequirementChanged || strings.TrimSpace(n.RequirementDecision) != "") &&
		includesSpendQuote(n.OldPlanText, n.ObligationQuote) && includesSpendQuote(n.AppliedBody, n.ExclusionQuote) &&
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
	if s.due != SpendReviewer || !reviewStage(stage) {
		return false
	}
	attempts := s.reviews[step.Member]
	if step.Slot != s.nextSlot(step.Member) || len(attempts) > 0 && attempts[len(attempts)-1].State != SpendFailed {
		return false
	}
	if stage == SpendChecker {
		return s.hasReviewer(step.Predecessor)
	}
	return step.Predecessor == s.delivery
}

func (s *spendSequenceState) nextSlot(member SpendMember) int {
	return len(s.reviews[member]) + 1
}

func rebaseTurn(stage SpendStage) bool {
	return stage == SpendResolver || stage == SpendRebaseFixer
}

func reviewStage(stage SpendStage) bool {
	switch stage {
	case SpendScout, SpendRisk, SpendStructural, SpendArchitecture, SpendWiderSearch, SpendReviewer, SpendChecker:
		return true
	default:
		return false
	}
}

func (s *spendSequenceState) hasReviewer(id string) bool {
	for member, grants := range s.reviews {
		if member.Stage == SpendReviewer && slices.ContainsFunc(grants, func(g SpendGrant) bool {
			return g.ID == id && g.State == SpendSucceeded
		}) {
			return true
		}
	}
	return false
}

func (s *spendSequenceState) record(g SpendGrant) bool {
	stage := g.Step.Member.Stage
	if g.ID == "" || g.State == SpendFailed && stage != SpendScout && stage != SpendArchitecture &&
		stage != SpendWiderSearch && stage != SpendStructural {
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
	default:
		s.reviews[g.Step.Member] = append(s.reviews[g.Step.Member], g)
	}
	return true
}

func (s *spendSequenceState) recordDelivery(g SpendGrant) bool {
	if g.State != SpendSucceeded {
		return false // Still settling, so no successor is due.
	}
	result := s.binding
	if g.Step.Member.Stage == SpendPlanner {
		result.Plan = g.Result.Plan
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
	if job.State != SpendSucceeded || push == nil || push.PR != s.binding.PR ||
		push.SourceHead != s.binding.Head || push.BaseTarget != job.Step.BaseTarget ||
		push.Head == "" || push.Head == s.binding.Head && len(push.Invalidated) != 0 ||
		s.resolver != nil && s.resolver.State != SpendSucceeded ||
		s.fixer != nil && s.fixer.State != SpendSucceeded {
		return false
	}
	s.binding.Head = push.Head
	s.rebased = true
	for _, member := range push.Invalidated {
		delete(s.reviews, member)
	}
	return true
}
