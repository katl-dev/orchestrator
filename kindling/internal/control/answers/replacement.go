package answers

import (
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// ReviewedReplacement applies the shared account policy and transforms the
// recorded answer into filing drafts. Labels, placement and links are derived.
func ReviewedReplacement(o issue.Snapshot, a *ledger.Attempt) ([]issue.Draft, error) {
	t, target := a.Triage, a.TriageTarget
	if a.Purpose != ledger.PurposeCeilingTriage || target == nil || target.ReviewReplacement == nil ||
		issue.ClosureScope(o.Issue) != target.SourceScope || target.PR == 0 || target.Head == "" {
		return nil, fmt.Errorf("reviewed replacement needs its recorded restricted offer and unchanged source scope")
	}
	offer := target.ReviewReplacement
	if t.PRDisposition != ledger.PrClose || strings.TrimSpace(t.Reason) == "" ||
		t.Summary != "" || t.Why != "" || t.Do != "" || t.Category != "" || t.Evidence != "" ||
		t.Issue != 0 || t.Title != "" || t.Body != "" || t.Guidance != "" || t.ReplacementBody != "" || t.MovedOutcome != "" ||
		t.KindlingChange || (t.Defect != "" && t.Defect != issue.DefectNone) || len(t.BlockedBy)+len(t.ReleaseDependants) != 0 ||
		t.ReplacementAnswer == nil || t.Parts == nil || t.Criteria == nil || t.Requirements == nil || t.Findings == nil {
		return nil, fmt.Errorf("reviewed replacement requires close and a complete ordered account with no single draft, guidance, body rewrite or extra links")
	}
	if _, err := issues.DeriveFilingOrigin(issues.FileReviewedReplacementPart,
		issues.FilingOrigin{Generation: o.Generation, SplitDepth: o.SplitDepth}, offer.Allowance); err != nil {
		return nil, err
	}
	normal := func(s string) string { return issue.ReplacementScope(issue.StripMarkers(s)) }
	source := normal(o.Issue.Body)
	var account issues.ReplacementAccount
	var drafts []issue.Draft
	for _, p := range t.Parts {
		d := p.Draft
		if !slices.Contains([]string{issue.DefectNone, issue.DefectMerged, issue.DefectFailsCheck}, d.Defect) {
			return nil, fmt.Errorf("replacement part %q has no defect classification", p.Key)
		}
		if d.Workflow != nil {
			if err := d.Workflow.Validate(d.Kind); err != nil {
				return nil, fmt.Errorf("replacement part %q: %w", p.Key, err)
			}
		}
		body := normal(d.Body)
		if issues.SameOutcome(source, body) {
			return nil, fmt.Errorf("replacement part %q copies the whole source", p.Key)
		}
		account.Parts = append(account.Parts, issues.ReplacementPart{
			Key:     p.Key,
			Draft:   issues.Draft{Kind: d.Kind, Text: issues.Text{Title: d.Title, Body: body}},
			Outcome: p.Outcome,
			Design:  p.Design,
		})
		drafts = append(drafts, issue.Draft{
			Key:            p.Key,
			Kind:           d.Kind,
			Title:          d.Title,
			Body:           body,
			Defect:         d.Defect,
			Workflow:       d.Workflow,
			KindlingChange: d.KindlingChange,
		})
	}
	for _, span := range t.Criteria {
		account.Criteria = append(account.Criteria, issues.ReplacementSpan{Item: span.Item, Quote: normal(span.Quote), PartKey: span.PartKey})
	}
	for _, req := range t.Requirements {
		account.Requirements = append(account.Requirements, issues.ReplacementRequirement{Quote: normal(req.Quote), PartKeys: req.PartKeys})
	}
	for _, f := range t.Findings {
		account.Findings = append(account.Findings, issues.ReplacementRegression{FindingID: f.FindingID, PartKey: f.PartKey, Case: f.Case})
	}
	if _, err := issues.ValidateReplacement(source, issue.DoneWhenName, offer.FilingCap, offer.Findings, account); err != nil {
		return nil, err
	}
	for i, p := range t.Parts {
		var context strings.Builder
		fmt.Fprintf(&context, "**Delivery outcome**\n\n%s\n\nGoverning design %s", issue.Neutralise(p.Outcome), issue.Neutralise(p.Design))
		if i > 0 {
			context.WriteString("\n\n**Predecessor outcomes already assigned outside this task**")
			for _, earlier := range t.Parts[:i] {
				fmt.Fprintf(&context, "\n\n- %s", issue.Neutralise(earlier.Outcome))
			}
		}
		for _, f := range t.Findings {
			if f.PartKey == p.Key {
				fmt.Fprintf(&context, "\n\n**Regression for finding %s**\n\n%s", issue.Neutralise(f.FindingID), issue.Neutralise(f.Case))
			}
		}
		drafts[i].Body = context.String() + "\n\n" + drafts[i].Body
	}
	return drafts, nil
}
