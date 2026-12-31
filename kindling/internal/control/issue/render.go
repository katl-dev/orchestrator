package issue

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// WriteReview renders a review's summary and findings, for a brief and for the
// statement of a hold.
func WriteReview(b *strings.Builder, r *Review) {
	fmt.Fprintf(b, "\n%s\n", r.Summary)
	for i, f := range r.Findings {
		fmt.Fprintf(b, "\n- [%d] %s", i+1, f.dispositionText())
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

func RenderReview(r Review) string {
	const pathLimit = 512
	var refuted strings.Builder
	if r.Carried == nil && len(r.Refuted) > 0 {
		refuted.WriteString("\n\n### Findings that did not hold\n")
		for _, f := range r.Refuted {
			path := TruncateBytes(Neutralise(f.Path), pathLimit)
			evidence := TruncateBytes(Neutralise(ledger.OneLine(f.Body, 400)), 400)
			fmt.Fprintf(&refuted, "\n- `%s:%d`: %s **Reason:** %s", path, f.Line, evidence, Neutralise(f.Reason))
		}
	}
	// Reserve the complete refutation list, display marker and final ellipsis.
	limit := max(0, MaxCommentBody-1024-refuted.Len()-len("…"))

	var b strings.Builder
	title := "Kindling review"
	if r.Risky {
		title = "Kindling risky-change review"
	}
	fmt.Fprintf(&b, "**%s** of %s by `%s`: **%s**\n\n", title, ShortSHA(r.Head), r.Profile, r.Verdict)
	if c := r.Carried; c != nil {
		fmt.Fprintf(&b, "Carried over from %s: %s\n\n", ShortSHA(c.From), Neutralise(c.Note))
		if c.URL != "" {
			fmt.Fprintf(&b, "The [review of %s](%s) still holds.\n", ShortSHA(c.Origin), c.URL)
		} else {
			fmt.Fprintf(&b, "The review of %s above still holds.\n", ShortSHA(c.Origin))
		}
	} else {
		fmt.Fprintln(&b, Neutralise(r.Summary))
	}
	switch r.Family {
	case "same":
		fmt.Fprintf(&b, "\n**Same model family.** This judgment comes from the model family of `%s`, which wrote the head, because kindling's configuration lists no profile of another family for this role that can run.\n", Neutralise(r.Author))
	case "unknown":
		fmt.Fprintf(&b, "\n**Model family unknown.** The model family of `%s`, which wrote the head, is not in kindling's configuration, so this judgment may come from the same family.\n", Neutralise(r.Author))
	}
	allDropped := r.Nits.Status == NitDropped
	if allDropped || (r.Nits.Status == NitMade && len(r.Nits.Uneditable) > 0) {
		fmt.Fprintf(&b, "\n\n### Dropped nits\n\n%s\n", Neutralise(r.Nits.Reason))
		type droppedNit struct {
			location string
			body     string
		}
		var nits []droppedNit
		budget := limit - b.Len()
		for _, f := range r.Findings {
			if f.Disposition == reviewpolicy.Nit && (allDropped || slices.Contains(r.Nits.Uneditable, f.Path)) {
				path := TruncateBytes(Neutralise(f.Path), pathLimit)
				location := fmt.Sprintf("\n- `%s:%d`\n", path, f.Line)
				nits = append(nits, droppedNit{location: location, body: f.Body})
				budget -= len(location)
			}
		}
		if len(nits) > 0 {
			// Each body also needs its surrounding newlines and possible ellipsis.
			share := budget/len(nits) - len("\n\n…")
			for _, nit := range nits {
				b.WriteString(nit.location)
				if share > 0 {
					cut := TruncateBytes(Neutralise(nit.body), share)
					if start, closing, open := field.OpenFence(cut); open {
						if len(cut)+1+len(closing) <= share+len("…") {
							cut += "\n" + closing
						} else {
							cut = cut[:start] + "…"
						}
					}
					fmt.Fprintf(&b, "\n%s\n", cut)
				}
			}
		}
	}
	if r.Carried == nil {
		if r.CheckerSameFamily {
			fmt.Fprintf(&b, "\n**Checker used the author's model family.** The checker shares the family of `%s`, which wrote the head.\n", Neutralise(r.Author))
		}
		if r.FilingWarning != "" {
			fmt.Fprintf(&b, "\n**Follow-up filing limit.** The combined author, correctness and architectural drafts exceed the limit (%s). Filing waits for a maintainer decision after merge if the batch remains over the limit.\n", r.FilingWarning)
		}
		writeFindings(&b, r.Findings)
		if refuted.Len() > 0 {
			return TruncateBytes(b.String(), limit) + refuted.String()
		}
	}
	return b.String()
}

func writeFindings(b *strings.Builder, findings []Finding) {
	for _, f := range findings {
		fmt.Fprintf(b, "\n- **%s**", f.dispositionText())
		if f.Severity == SeverityBlocking && f.Ground != "" {
			fmt.Fprintf(b, " (%s)", f.Ground)
		}
		if f.Path != "" {
			fmt.Fprintf(b, " `%s:%d`", f.Path, f.Line)
		}
		if f.CappedMovedFrom != nil {
			fmt.Fprintf(b, " (capped because it carries earlier follow-up %d, its code moved here from `%s`, and the checker verified the same failure)", f.Carries, Neutralise(Located(*f.CappedMovedFrom)))
		} else if f.CappedOutsideChange {
			b.WriteString(" (capped because it carries no earlier block, its verified origin is main, and this pull request's own diff does not add its line)")
		} else if f.Capped {
			b.WriteString(" (capped because it carries no earlier block and lies on an unchanged line)")
		}
		fmt.Fprintf(b, ": %s", Neutralise(ledger.OneLine(f.Body, 2000)))
		if f.FilesFollowUp() {
			fmt.Fprintf(b, " Files the issue %q when the pull request merges.", Neutralise(ledger.OneLine(f.Draft.Title, 200)))
		}
		if f.CoveredBy != "" {
			fmt.Fprintf(b, " Covered by %s.", Neutralise(f.CoveredBy))
		}
	}
}
