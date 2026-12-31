package spend

import (
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

func identity(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return ledger.TimeKey(t)
}

// Delivery selects the ledger binding for one ordinary due step. Monetary
// admission and replay of the grants are owned by issues.AssessSpendAdmission.
func Delivery(o issue.Snapshot, member issues.SpendMember) *issues.SpendStep {
	if o.Issue.State != "open" || o.PR == nil ||
		o.PR.State != "open" || o.PR.Merged || o.PR.Head.Ref != issue.BranchName(o.Issue.Number) {
		return nil
	}
	b := issues.SpendBinding{Scope: issue.ClosureScope(o.Issue), PR: o.PR.Number, Head: o.PR.Head.SHA}
	step := issues.SpendStep{Binding: b, Member: member, Slot: 1}
	author := o.Ledger.Author(b.Head, o.AuthorRole())
	if o.PlanInForce() {
		step.Binding.Plan = identity(o.Plan.Started)
	}
	if decision := o.Replan; decision != nil && decision.Triage != nil && decision.TriageTarget != nil &&
		issue.HoldsReplacement(o.Issue, decision) && decision.TriageTarget.PR == b.PR {
		for a := range o.Ledger.NarrowedReplans() {
			if !a.Replan.TriageStarted.Equal(decision.Started) {
				continue
			}
			_, revision := o.Ledger.RequirementDirection()
			if !decision.TriageTarget.Requirement.Equal(revision) {
				return nil
			}
			step.Sequence = issues.SpendSequence{Route: issues.NarrowedReplan, Anchor: identity(decision.Started)}
			switch member.Stage {
			case issues.SpendPlanner:
				step.Predecessor = step.Sequence.Anchor
			case issues.SpendAuthor:
				if !o.PlanInForce() || !o.ApplyingPlan() {
					return nil
				}
				step.Predecessor = identity(o.Plan.Started)
			case issues.SpendRebase:
				switch {
				case !o.PlanInForce():
					step.Predecessor = step.Sequence.Anchor
				case o.ApplyingPlan():
					step.Predecessor = identity(o.Plan.Started)
				default:
					if author == nil || !author.PlanStarted.Equal(o.Plan.Started) {
						return nil
					}
					step.Predecessor = identity(author.Started)
				}
			default:
				if author == nil || !o.PlanInForce() || !author.PlanStarted.Equal(o.Plan.Started) {
					return nil
				}
				step.Predecessor = identity(author.Started)
			}
			return &step
		}
	}
	if member.Stage == issues.SpendPlanner || member.Stage == issues.SpendAuthor ||
		author == nil || author.Started.IsZero() || !author.PlanStarted.Equal(o.PlanScope()) ||
		author.PR != 0 && author.PR != b.PR ||
		author.DeliveryScope != "" && author.DeliveryScope != b.Scope {
		return nil
	}
	if slices.ContainsFunc(o.Ledger.Attempts, func(a ledger.Attempt) bool { return verdict(a) != "" }) ||
		o.LatestReview != nil || o.Review != nil {
		return nil
	}
	step.Sequence = issues.SpendSequence{Route: issues.FirstReview, Anchor: identity(author.Started)}
	step.Predecessor = step.Sequence.Anchor
	return &step
}

func verdict(a ledger.Attempt) reviewpolicy.Verdict {
	if ledger.Reviews(a.Role) && !a.Plan {
		switch a.Outcome {
		case ledger.OutcomeApprove, ledger.OutcomeChanges, ledger.OutcomeDesign:
			return reviewpolicy.Verdict(a.Outcome)
		}
	}
	return ""
}

// ScoutMember keeps a widened search on a separate allowance.
func ScoutMember(trigger string) issues.SpendMember {
	if trigger == issue.ScoutMore {
		return issues.SpendMember{Stage: issues.SpendWiderSearch, Member: trigger}
	}
	return issues.SpendMember{Stage: issues.SpendScout, Member: trigger}
}

// ArchitectureMember ties a candidate judgment to the scout that supplied it.
func ArchitectureMember(scout time.Time) issues.SpendMember {
	if scout.IsZero() {
		return issues.SpendMember{Stage: issues.SpendStructural}
	}
	return issues.SpendMember{Stage: issues.SpendArchitecture, Member: identity(scout)}
}

// DeliveryException checks the sequence even for ordinary grants, so steps
// taken before a crossing remain part of the same delivery.
func DeliveryException(o issue.Snapshot, step issues.SpendStep) bool {
	h := deliveryHistory(o.Ledger, nil, step, "")
	step.Slot = h.NextSlot(step)
	return issues.AssessSpendAdmission(issues.SpendRequest{
		Spend:             issues.AtCeiling,
		Step:              step,
		Slots:             deliverySlots(step.Member),
		ResolutionPending: deliveryResolution(o),
	}, h).Path == issues.SpendException
}

func deliverySlots(member issues.SpendMember) int {
	return max(1, ledger.AdvisorySlots(member))
}

// deliveryHistory projects the durable attempts and verified deliveries into
// the shared admission policy. The running reviewer has answered when its
// checker asks for a grant. A rebase whose push is pending has no successor.
func deliveryHistory(l ledger.Ledger, running []ledger.Attempt, step issues.SpendStep, checking string) issues.SpendHistory {
	var h issues.SpendHistory
	narrowed := make(map[string]ledger.Attempt)
	rebases := make(map[string]int)
	release := len(l.Attempts) - len(l.SinceRelease())
	anchorBinding := step.Binding
	legacySlots := make(map[issues.SpendMember]int)
	var pastAnchor bool
	var scoutStarted time.Time
	var reviewer ledger.Attempt
	for _, a := range l.SinceRelease() {
		if a.DeliveryGrant != nil && a.DeliveryGrant.Sequence == step.Sequence {
			anchorBinding = a.DeliveryGrant.Binding
			break
		}
	}
	for a := range l.NarrowedReplans() {
		if a.NarrowingVerdict != nil && l.RejectedSinceRelease(a.NarrowingVerdict.ID) {
			narrowed[identity(a.Replan.TriageStarted)] = a
		}
	}
	appendGrant := func(a ledger.Attempt, active bool) {
		id := identity(a.Started)
		if v := verdict(a); v != "" {
			h.Verdicts = append(h.Verdicts, issues.SpendVerdict{ID: id, Verdict: v})
			if a.DeliveryGrant != nil {
				got := &h.Verdicts[len(h.Verdicts)-1]
				got.Binding, got.Delivery = a.DeliveryGrant.Binding, a.DeliveryGrant.Predecessor
			}
		}
		if id == "" {
			return
		}
		g := issues.SpendGrant{ID: id, AtGrant: a.SpendAtGrant, State: grantState(a, active, id == checking)}
		if a.DeliveryGrant != nil {
			g.Step = *a.DeliveryGrant
			switch g.Step.Member.Stage {
			case issues.SpendPlanner:
				g.Result = g.Step.Binding
				g.Result.Plan = id
			case issues.SpendAuthor:
				g.Result = g.Step.Binding
				g.Result.Head = a.Head
			}
		} else if c, ok := narrowed[id]; ok && c.NarrowingEvidence != nil && c.NarrowingVerdict != nil {
			v := *c.NarrowingVerdict
			h.Verdicts = append(h.Verdicts, v)
			g.Step = issues.SpendStep{Binding: v.Binding, Member: issues.SpendMember{Stage: issues.SpendTriage}, Predecessor: v.ID, Slot: 1}
			g.Narrowing = c.NarrowingEvidence
		} else if step.Sequence.Route == issues.FirstReview && id == step.Sequence.Anchor {
			g.Step.Member.Stage = issues.SpendAuthor
			g.Result = anchorBinding
			g.Result.Head = a.Head
			anchorBinding = g.Result
			pastAnchor = true
		} else {
			// Existing ledgers have scoped attempts without the delivery stamp.
			// Only inherit attempts on the original delivered head and plan.
			if !pastAnchor || a.Head != anchorBinding.Head || identity(a.PlanStarted) != anchorBinding.Plan ||
				a.PR != 0 && a.PR != anchorBinding.PR || a.Plan || a.FailedPreparation() {
				return
			}
			predecessor := step.Sequence.Anchor
			var member issues.SpendMember
			switch a.Role {
			case config.RoleScout:
				member = ScoutMember(a.Trigger)
			case config.RoleArchitecture:
				var scout time.Time
				if a.Candidates > 0 {
					scout = scoutStarted
				}
				member = ArchitectureMember(scout)
			case config.RoleRiskJudge:
				member.Stage = issues.SpendRisk
			case config.RoleReviewer, config.RoleRiskyReviewer:
				member = issues.SpendMember{Stage: issues.SpendReviewer, Member: a.Role}
			case config.RoleChecker:
				if reviewer.Started.IsZero() {
					return
				}
				member = issues.SpendMember{Stage: issues.SpendChecker, Member: reviewer.Role}
				predecessor = identity(reviewer.Started)
			default:
				return
			}
			legacySlots[member]++
			g.Step = issues.SpendStep{Sequence: step.Sequence, Binding: anchorBinding, Member: member, Predecessor: predecessor, Slot: legacySlots[member]}
		}
		if a.Role == config.RoleScout && g.State == issues.SpendSucceeded {
			scoutStarted = a.Started
		}
		if g.Step.Member.Stage == issues.SpendReviewer {
			reviewer = a
		}
		if a.RebaseJob != nil && g.Step.Sequence.Route != issues.OrdinarySpendRoute {
			job := rebaseGrant(g.Step, *a.RebaseJob)
			i, ok := rebases[job.ID]
			if !ok {
				i = len(h.Grants)
				rebases[job.ID] = i
				h.Grants = append(h.Grants, job)
			}
			if a.RebaseJob.Final && a.Head != "" && grantState(a, active, false) == issues.SpendSucceeded {
				push := &issues.SpendRebasePush{PR: a.RebaseJob.PR, SourceHead: a.RebaseJob.From, BaseTarget: a.RebaseJob.Base, Head: a.Head}
				if a.Head != a.RebaseJob.From {
					for _, prior := range h.Grants[:i] {
						if prior.Step.Sequence == g.Step.Sequence && invalidated(l, prior.Step, a.Head) {
							push.Invalidated = append(push.Invalidated, prior.Step.Member)
						}
					}
				}
				h.Grants[i].State, h.Grants[i].Push = issues.SpendSucceeded, push
			}
			if g.Step.Member.Stage == issues.SpendRebase {
				return
			}
		}
		h.Grants = append(h.Grants, g)
	}
	for i, a := range l.Attempts {
		if i == release {
			h.ResetAt = len(h.Grants)
		}
		appendGrant(a, false)
	}
	if release == len(l.Attempts) {
		h.ResetAt = len(h.Grants)
	}
	for _, a := range running {
		appendGrant(a, a.Outcome == "")
	}
	return h
}

func invalidated(l ledger.Ledger, step issues.SpendStep, head string) bool {
	switch step.Member.Stage {
	case issues.SpendScout, issues.SpendWiderSearch, issues.SpendStructural, issues.SpendArchitecture, issues.SpendRisk:
		return !l.KeptChange(head, step.Binding.Head)
	case issues.SpendReviewer, issues.SpendChecker:
		return true
	}
	return false
}

func rebaseGrant(step issues.SpendStep, job ledger.RebaseJob) issues.SpendGrant {
	step.Member = issues.SpendMember{Stage: issues.SpendRebase}
	step.BaseTarget, step.Slot, step.Predecessor = job.Base, 1, job.Predecessor
	// A resolver or fixer is preceded by the rebase job, whose own
	// predecessor is the author or planner selected for this job.
	return issues.SpendGrant{ID: identity(job.Started), Step: step, State: issues.SpendInFlight}
}

func grantState(a ledger.Attempt, active, checking bool) issues.SpendGrantState {
	switch {
	case checking && active && ledger.Reviews(a.Role):
		return issues.SpendSucceeded
	case active || a.Outcome == ledger.OutcomePushing:
		return issues.SpendInFlight
	}
	switch a.Outcome {
	case ledger.OutcomeDone, ledger.OutcomeRebased, ledger.OutcomeStructured, ledger.OutcomeRestructure,
		ledger.OutcomeMore, ledger.OutcomeOrdinary, ledger.OutcomeRisky, ledger.OutcomeLowRisk,
		ledger.OutcomeVerified, ledger.OutcomeHolds, ledger.OutcomeApprove, ledger.OutcomeChanges, ledger.OutcomeDesign:
		return issues.SpendSucceeded
	}
	return issues.SpendFailed
}

func (l Launches) checkDelivery(d issue.Document, a ledger.Attempt, current issue.Spend) error {
	o := *l.delivery
	o.Ledger, o.Spend = d.Ledger, current
	o.Plan, o.Replan = d.DeliveryPlan()
	if o.PR != nil {
		o.LatestReview = d.PullRequests[o.PR.Number].LatestReview()
	}
	if a.SpendAtGrant != nil {
		if o.PR == nil {
			return issue.ErrDeliveryReobserve
		}
		o.Reviews = nil
		for _, review := range d.PullRequests[o.PR.Number].Reviews {
			o.Reviews = append(o.Reviews, review.Value)
		}
		target := o.NarrowingTarget()
		if target == nil || a.TriageTarget == nil || *target != *a.TriageTarget {
			return issue.ErrDeliveryReobserve
		}
		*a.SpendAtGrant = current.Outcome
	}
	if a.DeliveryGrant == nil {
		if !a.ChecksReview.IsZero() && current.Outcome == issues.AtCeiling &&
			a.Purpose != ledger.PurposeCeilingRecovery && a.Purpose != ledger.PurposeCeilingRemainder &&
			l.delivery.Spend.Outcome == issues.BelowLimits {
			return issue.ErrDeliveryReobserve
		}
		return nil
	}
	step := a.DeliveryGrant
	if step.Member.Stage == issues.SpendRebase && a.RebaseJob == nil {
		return issue.ErrDeliveryReobserve
	}
	member := step.Member
	if a.RebaseJob != nil {
		member = issues.SpendMember{Stage: issues.SpendRebase}
	}
	want := Delivery(o, member)
	if want == nil || want.Sequence != step.Sequence || want.Binding != step.Binding ||
		deliveryResolution(o) || d.Push != nil {
		return issue.ErrDeliveryReobserve
	}
	if job := a.RebaseJob; job != nil {
		if job.PR != step.Binding.PR || job.From != step.Binding.Head || job.Base == "" || job.Started.IsZero() ||
			want.Predecessor != job.Predecessor {
			return issue.ErrDeliveryReobserve
		}
	} else if step.Member.Stage != issues.SpendChecker && want.Predecessor != step.Predecessor {
		return issue.ErrDeliveryReobserve
	}
	running := slices.Clone(d.Running)
	if job := a.RebaseJob; job != nil && step.Member.Stage == issues.SpendRebaseFixer {
		// A fixer starts only after the resolver's checked resolution. Its
		// checkpoint remains running until the whole push batch settles.
		for i := range running {
			r := &running[i]
			if r.Role == config.RoleResolver && r.RebaseJob != nil && r.RebaseJob.Started.Equal(job.Started) {
				r.Outcome = ledger.OutcomeDone
			}
		}
	}
	h := deliveryHistory(d.Ledger, running, *step, identity(a.ChecksReview))
	if job := a.RebaseJob; job != nil && step.Member.Stage != issues.SpendRebase {
		g := rebaseGrant(*step, *job)
		if !slices.ContainsFunc(h.Grants, func(prior issues.SpendGrant) bool { return prior.ID == g.ID }) {
			h.Grants = append(h.Grants, g)
		}
	}
	step.Slot = h.NextSlot(*step)
	admission := issues.AssessSpendAdmission(issues.SpendRequest{
		Spend:   current.Outcome,
		Step:    *step,
		Slots:   deliverySlots(step.Member),
		GrantID: identity(a.Started),
	}, h)
	switch admission.Path {
	case issues.SpendOrdinary, issues.SpendException:
		return nil
	case issues.SpendCapPath:
		return jobs.ErrSpendCap
	default:
		return issue.ErrDeliveryReobserve
	}
}

func deliveryResolution(o issue.Snapshot) bool {
	closure, _ := o.PendingClosure()
	diagnosis, _ := o.Ledger.LastDiagnosis()
	fault, _ := o.Ledger.CeilingFault()
	return closure != nil || diagnosis != nil && (o.Spend.Outcome == issues.AtCeiling ||
		diagnosis.Purpose == ledger.PurposeCeilingDiagnosis || o.Ledger.ScopeDiagnosis() != nil) ||
		fault != nil || o.Ledger.Escalated() ||
		o.Ledger.CeilingTriage() != nil || o.Ledger.CeilingRemainder() != nil
}
