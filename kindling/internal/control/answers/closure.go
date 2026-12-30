package answers

import (
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// ValidateClosure says why a closure assessment of source cannot be acted on,
// and returns "" for one that can.
func ValidateClosure(r issue.ClosureResult, source github.Issue) string {
	if strings.TrimSpace(r.Reason) == "" {
		return "The closure assessment has no reason."
	}
	switch r.Verdict {
	case issue.ClosureStands, issue.ClosureUnsure:
		if len(r.Account)+len(r.Replacements)+len(r.Drafts) != 0 {
			return "An assessment that does not recommend closure must leave the account, replacements and drafts empty."
		}
		return ""
	case issue.ClosureClose:
	default:
		return "The closure assessment has no supported verdict."
	}
	if len(r.Account) == 0 {
		return "The closure assessment does not account for any source requirements."
	}
	coveredIssues, coveredDrafts := map[int]bool{}, map[string]bool{}
	quotes := map[string]bool{}
	visible := issue.StripMarkers(source.Body)
	for _, row := range r.Account {
		quote := strings.TrimSpace(row.Quote)
		if quote == "" || quotes[quote] || !strings.Contains(visible, quote) {
			return "The closure account must quote distinct requirements from the source body."
		}
		quotes[quote] = true
		switch {
		case (row.Disposition == "met" || row.Disposition == "dropped") &&
			strings.TrimSpace(row.Evidence) != "" && row.Issue == 0 && row.Draft == "":
		case row.Disposition == "moved" && row.Issue > 0 && row.Issue != source.Number && row.Draft == "":
			coveredIssues[row.Issue] = true
		case row.Disposition == "draft" && row.Issue == 0 && row.Draft != "":
			coveredDrafts[row.Draft] = true
		default:
			return "Unsupported or uncovered requirement: " + ledger.OneLine(quote, 200)
		}
	}
	for _, move := range r.Replacements {
		if !coveredIssues[move.Issue] || strings.TrimSpace(move.Revision) == "" ||
			issue.ReplacementScope(move.Body) == "" || !issues.HasSection(move.Body, issue.DoneWhenName) {
			return fmt.Sprintf("Destination #%d needs one integrated body with a Done when and a body revision.", move.Issue)
		}
		delete(coveredIssues, move.Issue)
	}
	for _, d := range r.Drafts {
		what, _, ok := issues.SectionWithPrefix(d.Body, issue.DoneWhenName)
		if !coveredDrafts[d.Key] || strings.TrimSpace(what) == "" || !ok {
			return fmt.Sprintf("Draft %q needs its own scope and Done when and must carry an accounted requirement.", d.Key)
		}
		delete(coveredDrafts, d.Key)
	}
	if len(coveredIssues)+len(coveredDrafts) != 0 {
		return "The closure account names a destination without a replacement body or draft."
	}
	return ""
}
