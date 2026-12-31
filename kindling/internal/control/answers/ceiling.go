package answers

import (
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// ValidateCeilingChoice says why a decision that triage at the spend ceiling
// may not make, or one made of a source that has since changed, is refused. It
// returns "" for one that stands.
func ValidateCeilingChoice(o issue.Snapshot, a *ledger.Attempt) string {
	t, target := a.Triage, a.TriageTarget
	if target == nil || issue.ClosureScope(o.Issue) != target.SourceScope {
		return "The source scope changed after ceiling triage."
	}
	switch t.Action {
	case ledger.TriageMaintainer, ledger.TriageClose:
		if t.MovedOutcome != "" {
			return "Only a ceiling split may name a moved outcome."
		}
		return ""
	case ledger.TriageSplit:
		if !target.AllowFiling || target.SplitForbidden || o.AuthorRole() != config.RoleImplementer {
			return "A ceiling split has no filing allowance."
		}
		if target.PR != 0 && t.PRDisposition != ledger.PrClose || target.PR == 0 && t.PRDisposition != "" {
			return "A ceiling split must close its recorded PR, if any."
		}
		source := issue.ReplacementScope(issue.StripMarkers(o.Issue.Body))
		part := issue.ReplacementScope(issue.StripMarkers(t.Body))
		remainder := issue.ReplacementScope(issue.StripMarkers(t.ReplacementBody))
		// Compare in the same publication form as the bodies. Keep the original
		// quote in the decision for the remainder planner.
		if err := issues.ValidateCeilingSplit(source, part, remainder, issue.Neutralise(t.MovedOutcome), issue.DoneWhenName); err != nil {
			return err.Error()
		}
		return ""
	default:
		return "Unavailable ceiling decision: " + t.Action
	}
}
