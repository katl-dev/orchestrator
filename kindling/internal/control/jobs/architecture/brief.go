package architecture

import (
	"context"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// brief asks for a judgment of the candidates.
func (j *Job) brief(ctx context.Context, o issue.Snapshot, marks []gitws.Mark, moreAllowed, haveChanges bool, earlierInstances []ledger.Instance) (string, error) {
	text, err := j.text.IssueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	head := o.PR.Head.SHA
	fmt.Fprintf(&b, "\n# Task\n\nJudge the supplied architecture candidates for pull request #%d. The read-only head is %s and /launch/diff.patch shows the change against the merge base.\n", o.PR.Number, head)
	issue.WritePlan(&b, o.Plan)
	for _, a := range o.Ledger.Attempts {
		if a.PR == o.PR.Number && len(a.SpreadAnswers) > 0 {
			b.WriteString("\nEarlier spread judgment, including any checked author decisions. Judge only the supplied candidates.\n")
			issue.WriteSpreadAnswers(&b, a)
		}
	}
	if earlier := o.LatestJudged; earlier != nil {
		fmt.Fprintf(&b, "\n## Earlier architectural judgment on %s\n\n%s\n", issue.ShortSHA(earlier.Head), earlier.Detail)
		if o.Ledger.KeptChange(head, earlier.Head) {
			b.WriteString("Judge the newly reported candidates. Earlier decisions at the locations below are settled.\n")
			issue.WriteInstances(&b, o.JudgedOnHead)
		} else {
			if haveChanges {
				b.WriteString("/launch/changes.patch contains the `git diff -U0` from the earlier judged head to this head. After a rebase, the diff also includes what the default branch gained.\n")
				b.WriteString("For a new instance, cite in `added` the line of changes.patch where the changed responsibility lives.\n")
			}
			b.WriteString("Judge lines added since that head. Earlier decisions stand, and Kindling files applicable consolidate and issue decisions as follow-ups when the pull request merges. Omit earlier decisions that still stand, including earlier `leave` entries. If nothing added since warrants a new judgment, return `status: judged` with `instances: []`.\n")
			b.WriteString("For a repeated consolidation, its existing locations below are the surviving lines in this head. Other locations from the earlier judgment are historical.\n")
			issue.WriteInstances(&b, earlierInstances)
		}
	}
	if moreAllowed {
		b.WriteString("\nA wider search is available once on this head. Return more with a specific search instruction if you need it.\n")
	} else {
		b.WriteString("\nNo wider scout search is available. Return judged.\n")
	}

	writeRange := func(r issue.Range) error {
		code, err := answers.Excerpt(ctx, j.git, head, r)
		if err != nil {
			return err
		}
		fence := "```"
		for strings.Contains(code, fence) {
			fence += "`"
		}
		fmt.Fprintf(&b, "\nExcerpt of %s:%d (%d lines)\n%s\n%s", r.Path, r.Line, r.Lines, fence, code)
		if !strings.HasSuffix(code, "\n") {
			b.WriteByte('\n')
		}
		fmt.Fprintln(&b, fence)
		return nil
	}
	fmt.Fprintf(&b, "\nSearch terms: %s\n", strings.Join(o.ScoutReport.Searched, ", "))
	for i, c := range o.ScoutReport.Candidates {
		fmt.Fprintf(&b, "\n## Candidate %d\n\nAdded responsibility: %s\n", i+1, c.Does)
		if err := writeRange(c.Added); err != nil {
			return "", err
		}
		for _, site := range c.Sites {
			fmt.Fprintf(&b, "\nSite responsibility: %s\nUsed by: %s\nDifference: %s\n", site.Does, site.Used, site.Differs)
			if err := writeRange(site.At); err != nil {
				return "", err
			}
			if len(site.Callers) > 0 {
				fmt.Fprintf(&b, "Callers: %s\n", issue.Locations(site.Callers))
			}
			for _, m := range marks {
				if m.Path == site.At.Path && m.Line >= site.At.Line-3 && m.Line-site.At.Line < site.At.Lines+3 {
					fmt.Fprintf(&b, "Duplication record at %s:%d: %s\n", m.Path, m.Line, m.Text)
				}
			}
		}
		if len(c.Designs) > 0 {
			fmt.Fprintf(&b, "Designs: %s\n", issue.Locations(c.Designs))
		}
	}
	return b.String(), nil
}
