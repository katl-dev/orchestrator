package issue

import (
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// NarrowingTarget is the reviewed delivery ordinary triage may narrow.
func (o Snapshot) NarrowingTarget() *ledger.TriageTarget {
	if o.Spend.Outcome != issues.BelowLimits || o.Ledger.NarrowingUsed() || !o.ReadablePlan() {
		return nil
	}
	source := o.DiagnosisScopeSource()
	review := o.ScopeReview()
	if !source.Reviewed || review == nil || review.Started.IsZero() || review.CheckerStarted.IsZero() ||
		review.Verdict != ledger.OutcomeChanges || !o.Ledger.RejectedSinceRelease(ledger.TimeKey(review.Started)) ||
		!slices.ContainsFunc(review.Findings, checkedBlocker) {
		return nil
	}
	return &ledger.TriageTarget{
		NarrowingOffered: true,
		SourceScope:      source.Issue,
		PlanStarted:      source.Plan,
		ReviewStarted:    source.Review,
		Requirement:      source.Requirement,
		PR:               source.PR,
		Head:             source.Head,
	}
}

func checkedBlocker(f Finding) bool {
	return f.Number > 0 && f.Verified != nil && f.Severity == SeverityBlocking && strings.TrimSpace(f.Body) != ""
}

// NarrowingEvidence checks the account against the original plan and checked
// review. The triager judges whether the exclusion actually reduces the work.
func (o Snapshot) NarrowingEvidence(a *ledger.Attempt) (*issues.SpendNarrowingEvidence, *issues.SpendVerdict) {
	target, t := a.TriageTarget, a.Triage
	if target == nil || !target.NarrowingOffered || a.Final || a.Purpose == ledger.PurposeCeilingTriage ||
		t == nil || t.Action != ledger.TriageChange || t.PRDisposition != ledger.PrKeep || t.Narrowing == nil ||
		o.PR == nil || o.PR.Number != target.PR || o.PR.Head.SHA != target.Head ||
		!o.ReadablePlan() || !o.Plan.Started.Equal(target.PlanStarted) {
		return nil, nil
	}
	n, r := t.Narrowing, o.ScopeReview()
	if r == nil || !r.Started.Equal(target.ReviewStarted) || r.CheckerStarted.IsZero() ||
		r.Verdict != ledger.OutcomeChanges || !o.Ledger.RejectedSinceRelease(ledger.TimeKey(r.Started)) {
		return nil, nil
	}
	direction, revision := o.Ledger.RequirementDirection()
	if !revision.Equal(target.Requirement) {
		return nil, nil
	}
	if n.Requirement != "" {
		cited, err := time.Parse(time.RFC3339Nano, n.Requirement)
		if err != nil || direction == nil || !cited.Equal(revision) ||
			direction.Reversal == nil && (direction.Requirement == nil || direction.Requirement.Answer == nil) {
			return nil, nil
		}
	}
	if !HasDoneWhen(t.ReplacementBody) {
		return nil, nil
	}
	for _, f := range r.Findings {
		if !checkedBlocker(f) {
			continue
		}
		e := &issues.SpendNarrowingEvidence{
			Action:              t.Action,
			PRDisposition:       t.PRDisposition,
			AppliedScope:        target.ReplacementScope,
			OldPlanText:         o.Plan.Text,
			AppliedBody:         ReplacementScope(t.ReplacementBody),
			ObligationQuote:     n.Obligation,
			FindingID:           r.ScopeFindingID(f),
			FindingQuote:        n.Finding,
			ExclusionQuote:      n.Exclusion,
			Explanation:         n.Reason,
			RemainingWork:       n.Remaining,
			RequirementChanged:  n.Requirement != "",
			RequirementDecision: n.Requirement,
		}
		v := &issues.SpendVerdict{
			ID:       ledger.TimeKey(r.Started),
			Verdict:  reviewpolicy.Changes,
			Binding:  issues.SpendBinding{Scope: target.SourceScope, Plan: ledger.TimeKey(target.PlanStarted), PR: target.PR, Head: target.Head},
			Findings: []issues.SpendCheckedFinding{{ScopeFinding: issues.ScopeFinding{ID: e.FindingID, Disposition: reviewpolicy.Block}, Text: f.Body}},
		}
		if e.Matches(*v) {
			return e, v
		}
	}
	return nil, nil
}
