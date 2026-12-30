package control

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

func (s *Kindling) writeRisk(b *strings.Builder, o issue.Snapshot) {
	if !o.Risk.Risky() {
		return
	}
	b.WriteString("\n## Risk\n\nThis change is marked as hard to undo.\n")
	for _, path := range o.Risk.Paths {
		fmt.Fprintf(b, "- Changed risk path %q\n", path)
	}
	if o.Risk.Label {
		fmt.Fprintf(b, "- The issue or pull request carries the %q label\n", s.config().Risk.Label)
	}
	if a := o.Risk.Judged; a != nil && a.Outcome == issue.OutcomeRisky {
		fmt.Fprintf(b, "- A cheap model judged it risky. Its reason, which is a claim to check: %s\n", issue.Neutralise(issue.OneLine(a.Detail, 600)))
	} else if a != nil {
		b.WriteString("- The risk judge could not run on it\n")
	}
	if o.Returnable() {
		b.WriteString(`
Decide first whether the mark is right, before you review. The change is low risk
when no plausible mistake in it could leak a credential, let a change merge
without its review, widen what a role or the sandbox may do, run an unintended
command, lose work, or break a running installation in a way that reverting the
commit does not undo. If it is low risk, set ` + "`low_risk`" + ` to one sentence that says
why, return an empty findings list and a null open decision, and stop: the ordinary reviewer then
reviews it in full. Otherwise, or when you are unsure, set ` + "`low_risk`" + ` to null and
review the change.
`)
	}
}

const lowRiskField = "low_risk"

// withLowRisk adds the hand-back field to the reviewer template's schema. It is
// kindling's own field, so splitLowRisk removes it before the template
// validates the result.
func withLowRisk(schema json.RawMessage) (json.RawMessage, error) {
	extended, err := answers.AddRequiredProperty(schema, lowRiskField, json.RawMessage(`{"type":["string","null"],"description":"Why the change is low risk, to hand it to the ordinary reviewer without reviewing it; otherwise null."}`))
	if err != nil {
		return nil, fmt.Errorf("reviewer schema: %w", err)
	}
	return extended, nil
}

// splitLowRisk takes the hand-back reason out of a result and returns the rest
// for the template. An absent field reads as null.
func splitLowRisk(raw json.RawMessage) (rest json.RawMessage, reason string, problems []string) {
	var reasonText *string
	rest, problems = answers.SplitProperty(raw, lowRiskField, &reasonText)
	return rest, strings.TrimSpace(answers.Deref(reasonText)), problems
}
