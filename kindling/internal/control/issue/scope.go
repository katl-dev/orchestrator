package issue

import (
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// ScopeReview is the latest settled review of the delivered head in this scope.
func (o Snapshot) ScopeReview() *Review {
	if o.PR == nil {
		return nil
	}
	for _, r := range slices.Backward(o.Reviews) {
		if r.Head == o.PR.Head.SHA && r.PlanStarted.Equal(o.PlanScope()) && r.MatchesRequirement(o.Ledger) && (!o.Risk.Risky() || r.Risky) {
			return &r
		}
	}
	return nil
}

// DiagnosisScopeSource identifies an owned implementation PR and its reviewed delivery.
func (o Snapshot) DiagnosisScopeSource() ledger.ScopeSource {
	if o.AuthorRole() != config.RoleImplementer || o.PR == nil || o.PR.State != "open" || o.PR.Merged ||
		o.PR.Head.Ref != BranchName(o.Issue.Number) {
		return ledger.ScopeSource{}
	}
	source := ledger.ScopeSource{Issue: ClosureScope(o.Issue), PR: o.PR.Number, Head: o.PR.Head.SHA, Target: o.PR.Base.Ref}
	if o.PlanInForce() {
		source.Plan = o.Plan.Started
	}
	_, source.Requirement = o.Ledger.RequirementDirection()
	if a := o.Ledger.Author(source.Head, o.AuthorRole()); a != nil && a.PlanStarted.Equal(o.PlanScope()) && !o.ApplyingPlan() {
		source.Author = a.Started
		if r := o.ScopeReview(); r != nil {
			source.Review, source.Reviewed = r.Started, true
		}
	}
	return source
}

// DiffBase gives the reference to compare this PR's head against.
func (o Snapshot) DiffBase(defaultRef string) string {
	if o.PR != nil {
		if o.PR.Merged {
			return o.PR.MergeCommitSHA + "^"
		}
		if o.PR.Base.Ref != "" {
			return "origin/" + o.PR.Base.Ref
		}
	}
	return defaultRef
}

// DeliveryLedger exposes the interrupted step when a diagnosis is spent or
// the reviewed delivery it assessed has changed.
func (o Snapshot) DeliveryLedger() ledger.Ledger {
	l := o.Ledger.WithoutSpentDiagnosis()
	if l.Diagnosed() {
		last := l.Last()
		if last.CeilingDiagnosis != nil && !o.MatchesDiagnosisScope(*last.CeilingDiagnosis) {
			l.Attempts = l.Attempts[:l.LastIndex()]
		}
	}
	return l
}

// MatchesDiagnosisScope checks the source issue and reviewed delivery that a
// diagnosis was granted against, including the current plan and requirements.
func (o Snapshot) MatchesDiagnosisScope(d ledger.CeilingDiagnosis) bool {
	if d.Scope == nil {
		return true
	}
	want, got := d.Scope.Source, o.DiagnosisScopeSource()
	return want.Issue == got.Issue && want.PR == got.PR && want.Head == got.Head && want.Target == got.Target && want.Reviewed == got.Reviewed &&
		want.Plan.Equal(got.Plan) && want.Requirement.Equal(got.Requirement) && want.Author.Equal(got.Author) && want.Review.Equal(got.Review)
}

// ScopeFindingID identifies a checked finding in the review that made it.
func (r Review) ScopeFindingID(f Finding) string {
	if f.Number == 0 || r.Started.IsZero() {
		return ""
	}
	return r.Started.Format(time.RFC3339Nano) + "/" + strconv.Itoa(f.Number)
}

// ErrDiagnosisReobserve requests fresh facts before granting or applying a diagnosis.
var ErrDiagnosisReobserve = errors.New("observe fresh diagnosis inputs")

// ErrDeliveryReobserve requests fresh inputs when a delivery grant cannot proceed.
var ErrDeliveryReobserve = errors.New("observe fresh delivery admission inputs")

// MatchesLiveDiagnosisSource checks the GitHub parts of a diagnosis grant.
func MatchesLiveDiagnosisSource(live github.Observation, source ledger.ScopeSource) bool {
	return live.Issue.State == "open" && !Held(live.Issue, live.PR) && ClosureScope(live.Issue) == source.Issue &&
		live.PR != nil && live.PR.State == "open" && !live.PR.Merged &&
		live.PR.Number == source.PR && live.PR.Head.SHA == source.Head && live.PR.Base.Ref == source.Target
}
