package issue

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// WriteReview adds a review's summary and findings to a brief.
func WriteReview(b *strings.Builder, r *Review) {
	fmt.Fprintf(b, "\n%s\n", r.Summary)
	for i, f := range r.Findings {
		fmt.Fprintf(b, "\n- [%d] %s", i+1, f.DispositionText())
		if f.Path != "" {
			fmt.Fprintf(b, " `%s:%d`", f.Path, f.Line)
		}
		fmt.Fprintf(b, ": %s", f.Body)
		if v := f.Verified; v != nil {
			fmt.Fprintf(b, "\n  Verified %s, %s, %s, %s.", v.Question, v.Origin, v.Trigger, v.Consequence)
			for _, site := range v.Elsewhere {
				fmt.Fprintf(b, " Elsewhere at `%s:%d`.", site.Path, site.Line)
			}
			if f.Severity == SeverityFollowUp {
				fmt.Fprintf(b, "\n  Follow-up title: %s. Done when: %s", v.Title, v.DoneWhen)
			}
		} else if f.Draft != nil {
			// A review stored before the checker carried this text in the draft.
			fmt.Fprintf(b, "\n  Follow-up title: %s\n\n%s", f.Draft.Title, f.Draft.Body)
		}
		if f.Disposition == reviewpolicy.Nit {
			WriteNitEdits(b, f.Edits)
		}
	}
	b.WriteString("\n")
}

// WriteNitEdits adds the line edits of a nit.
func WriteNitEdits(b *strings.Builder, edits []TemplateLineEdit) {
	if len(edits) == 0 {
		return
	}
	b.WriteString("\n\n")
	enc := json.NewEncoder(b)
	enc.SetEscapeHTML(false)
	// The edit fields are JSON strings, integers and slices written to memory.
	_ = enc.Encode(edits)
}

// WriteHandovers passes forward the work left by non-nit attempts since the
// last successful delivery by this author.
func WriteHandovers(b *strings.Builder, l Ledger, role string) {
	start := len(l.Attempts)
	for start > 0 {
		a := l.Attempts[start-1]
		if Authored(a, role) && a.Outcome == OutcomeDone || a.Replan != nil && a.Purpose == PurposeCeilingTriage {
			break
		}
		start--
	}

	heading := false
	for _, a := range l.Attempts[start:] {
		if !a.Class().Is(KindAuthor, KindReviewAttempt, KindJudge, KindMechanical, KindClosureAttempt, KindKindling) {
			continue
		}
		n := a.Need
		if n == nil || n.Kind != NeedHandover {
			continue
		}
		if !heading {
			b.WriteString("\n## Handovers\n")
			heading = true
		}
		fmt.Fprintf(b, "\n**%s (%s)**", Neutralise(a.Profile), Neutralise(a.Outcome))
		if n.Built {
			b.WriteString(" (built by kindling)")
		}
		fmt.Fprintf(b, "\n\n%s\n\n**Concluded.** %s\n\n**State.** %s\n\n**Suggests.** %s\n",
			Neutralise(n.What), Neutralise(n.Why), Neutralise(n.State), Neutralise(n.Suggest))
	}
}

// WriteTriageGuidance adds the guidance of the decision that deferred the role.
func WriteTriageGuidance(b *strings.Builder, o Snapshot, role string) {
	if o.Ledger.CeilingRemainder() != nil {
		return
	}
	_, decision := o.Ledger.Deferral(role)
	if decision != nil && decision.Triage != nil && strings.TrimSpace(decision.Triage.Guidance) != "" {
		heading := "Triage guidance"
		if decision.Role == config.RoleDiagnoser {
			heading = "Diagnosis guidance"
		}
		fmt.Fprintf(b, "\n## %s\n\n%s\n\n%s\n", heading, decision.Triage.Reason, decision.Triage.Guidance)
	}
}

// WritePlan adds the recorded plan the change is held to.
func WritePlan(b *strings.Builder, p *Plan) {
	if p != nil {
		fmt.Fprintf(b, "\n## Plan\n\n%s\n", strings.TrimSpace(p.Text))
	}
}

// WritePlanHistory lists the merges since the plan that touch files it names.
func WritePlanHistory(b *strings.Builder, history PlanHistory, author bool) {
	if len(history.Commits) == 0 {
		return
	}
	b.WriteString("\n## Merges since the plan\n\n")
	if author {
		b.WriteString("These commits landed after the plan was written. Check the parts of the plan that touch these files against the checkout. The plan's scope, design decisions and Done-when still bind. If repository evidence disproves a planned detail, correct it within those constraints and test the required behaviour. Stop with a `design` need if the correction requires a new design decision.\n\n")
	} else {
		b.WriteString("The plan predates these commits, which changed files it names.\n\n")
	}
	for _, commit := range history.Commits {
		fmt.Fprintf(b, "- `%s` %s", ShortSHA(commit.Hash), Neutralise(OneLine(commit.Subject, 200)))
		for _, path := range commit.Paths {
			fmt.Fprintf(b, " %s", field.CodeSpan(Neutralise(path)))
		}
		b.WriteByte('\n')
	}
	if omitted := history.Total - len(history.Commits); omitted > 0 {
		fmt.Fprintf(b, "\nOmitted %d of %d matching commits.\n", omitted, history.Total)
	}
}
