package issues

import (
	"slices"

	"github.com/katl-dev/orchestrator/review"
)

func (h SpendHistory) firstFinishingGrant() int {
	for i := max(h.ResetAt, 0); i < len(h.Grants); i++ {
		g := h.Grants[i]
		if g.Step.Sequence.Route == ApprovedDelivery && g.AtGrant != nil && *g.AtGrant == AtCeiling {
			return i
		}
	}
	return -1
}

func (h SpendHistory) assessFinishing(request SpendRequest, first int) SpendAdmission {
	step := request.Step
	stop := SpendAdmission{Path: SpendCeilingPath, Sequence: step.Sequence, Member: step.Member}
	switch {
	case h.FinishingStop != "":
		if request.WithoutModel {
			return spendWithoutModel(SpendSequence{})
		}
		stop.Reason = h.FinishingStop
	case request.ConfirmedBlocker:
		stop.Reason = "A confirmed review blocker remains."
	case h.ResetAt < 0 || h.ResetAt > len(h.Grants):
		stop.Reason = "The allowance has no valid release or reset position."
	}
	if stop.Reason != "" {
		return stop
	}

	sequence := step.Sequence
	if sequence == (SpendSequence{}) {
		if first >= 0 {
			sequence = h.Grants[first].Step.Sequence
		} else if latest := h.latestSpendVerdict(); spendApproval(latest) {
			sequence = SpendSequence{Route: ApprovedDelivery, Anchor: latest.ID}
		}
	}
	stop.Sequence = sequence
	anchor := sequence.Anchor
	if first >= 0 {
		anchor = h.Grants[first].Step.Sequence.Anchor
	}
	approval, rejected := h.finishingApproval(anchor, first >= 0)
	if request.WithoutModel && rejected {
		return spendWithoutModel(SpendSequence{})
	}
	if sequence.Route != ApprovedDelivery || sequence.Anchor == "" ||
		first >= 0 && h.Grants[first].Step.Sequence != sequence {
		stop.Reason = "The finishing allowance is bound to its original approval."
		return stop
	}
	if approval == nil {
		stop.Reason = "No current substantive delivery approval qualifies."
		return stop
	}

	state, reason := h.replayFinishing(*approval, sequence, first)
	if reason != "" {
		stop.Reason = reason
		return stop
	}
	if (request.WithoutModel || !rebaseTurn(step.Member.Stage)) && !state.finishRebase() {
		stop.Reason = "The rebase has not settled with a verified result."
		return stop
	}
	if step.Binding != state.binding {
		stop.Reason = "The live PR, head, scope, plan or workflow differs from the bound delivery."
		return stop
	}
	if request.WithoutModel {
		return spendWithoutModel(sequence)
	}
	if step.Slot <= request.Slots && state.accepts(step) &&
		(!rebaseTurn(step.Member.Stage) || state.rebase.State == SpendInFlight) &&
		(step.Member.Stage != SpendNits || step.Predecessor == h.latestSpendVerdict().ID) {
		return SpendAdmission{
			Path:           SpendException,
			Sequence:       sequence,
			Member:         step.Member,
			StartFinishing: first < 0,
			Reason:         "The due step is within the approved delivery's finishing pass.",
		}
	}
	stop.Reason = "The due step is outside the finishing pass or has exhausted its stage."
	return stop
}

// finishingApproval checks the anchor and reports whether a later rejection
// ended the pass.
func (h SpendHistory) finishingApproval(id string, active bool) (*SpendVerdict, bool) {
	i := slices.IndexFunc(h.Verdicts, func(v SpendVerdict) bool { return v.ID == id })
	if i < 0 {
		return nil, false
	}
	approval := &h.Verdicts[i]
	if !spendApproval(approval) || approval.MoveCount < 0 || approval.MoveCount > len(h.Moves) ||
		!active && approval != h.latestSpendVerdict() {
		return nil, false
	}
	// Once the pass has started, a rejection ends it even if another
	// approval subsequently appears. A new approval never changes its anchor.
	for _, v := range h.Verdicts[i+1:] {
		switch v.Verdict {
		case "":
			continue
		case review.Changes, review.Design:
			return nil, true
		}
		if !spendApproval(&v) || v.MoveCount < approval.MoveCount || v.MoveCount > len(h.Moves) {
			return nil, false
		}
		binding := approval.Binding
		if v.MoveCount > approval.MoveCount {
			binding.Head = h.Moves[v.MoveCount-1].Head
		}
		if v.Binding != binding {
			return nil, false
		}
	}
	return approval, false
}

func spendApproval(v *SpendVerdict) bool {
	return v != nil && v.ID != "" && v.Verdict == review.Approve && v.Binding.openPR() &&
		!slices.ContainsFunc(v.Findings, func(f SpendCheckedFinding) bool { return f.Disposition == review.Block })
}

// Replay the moves before the pass to establish the starting head. Then
// account for any ordinary work already granted on it and replay the pass's
// grants and confirmed moves together. A grant can precede its push by
// multiple resolver or fixer grants.
func (h SpendHistory) replayFinishing(approval SpendVerdict, sequence SpendSequence, first int) (*spendSequenceState, string) {
	const brokenChain = "The approved head has no continuous confirmed path to the current delivery."
	state := &spendSequenceState{
		binding:     approval.Binding,
		due:         SpendReviewer,
		predecessor: approval.ID,
		delivery:    approval.ID,
		reviews:     make(map[spendReviewKey][]SpendGrant),
		finishing:   true,
		nits:        make(map[string]SpendGrant),
	}
	start := first
	if first < 0 {
		start = len(h.Grants)
	}
	moves := h.Moves[approval.MoveCount:]
	for len(moves) > 0 && moves[0].AfterGrants <= start {
		if moves[0].AfterGrants < 0 || len(moves) > 1 && moves[1].AfterGrants < moves[0].AfterGrants ||
			!state.followFinishingMove(moves[0], false) {
			return nil, brokenChain
		}
		moves = moves[1:]
	}

	for i := h.ResetAt; i < start; i++ {
		g := h.Grants[i]
		if g.Step.Sequence == sequence && g.Step.Binding == state.binding &&
			!state.recordPriorFinishing(g) {
			return nil, "Earlier delivery grants have exhausted the due stage or stopped the pass."
		}
	}
	for i := start; i < len(h.Grants); i++ {
		g := h.Grants[i]
		if g.Step.Sequence != sequence || !state.accepts(g.Step) || !state.record(g) {
			return nil, "A recorded finishing grant failed or no longer fits the pass."
		}
		for len(moves) > 0 && moves[0].AfterGrants == i+1 {
			if !state.followFinishingMove(moves[0], true) {
				return nil, brokenChain
			}
			moves = moves[1:]
		}
	}
	if len(moves) != 0 {
		return nil, brokenChain
	}
	return state, ""
}

func (s *spendSequenceState) recordPriorFinishing(g SpendGrant) bool {
	switch g.Step.Member.Stage {
	case SpendRebase:
		if g.State == SpendSucceeded && g.Push != nil && g.Push.Head == s.binding.Head {
			return true // A no-op rebase job ended before the pass.
		}
	case SpendResolver, SpendRebaseFixer:
		if s.rebase == nil {
			return true // Its ordinary rebase ended before the pass.
		}
	}
	return s.accepts(g.Step) && s.record(g)
}

func (s *spendSequenceState) followFinishingMove(move SpendHeadMove, active bool) bool {
	if move.From != s.binding || move.Head == "" || move.Head == s.binding.Head || move.OtherAssignment {
		return false
	}
	switch move.Kind {
	case SpendCIMove:
		if active || move.GrantID == "" || move.CIFailure == "" {
			return false
		}
		s.recheckable = false
	case SpendRebaseMove:
		if active && (s.rebase == nil || s.rebased || s.rebase.ID != move.GrantID ||
			s.rebase.Push == nil || s.rebase.Push.Head != move.Head || !s.applyRebase()) {
			return false
		}
		s.nitMove = nil
		s.recheckable = true
	case SpendNitMove:
		if s.nitMove != nil || active && !s.hasNitEdit(move.GrantID) {
			return false
		}
		s.nitMove = &move
	case SpendNitRestore:
		if s.nitMove == nil || move.Head != s.nitMove.From.Head || move.GrantID != s.nitMove.GrantID {
			return false
		}
		s.nitMove = nil
	default:
		return false
	}
	s.binding.Head = move.Head
	return true
}

func (s *spendSequenceState) hasNitEdit(id string) bool {
	for _, g := range s.nits {
		if g.ID == id && g.State == SpendSucceeded && g.Step.Binding == s.binding {
			return true
		}
	}
	return false
}
