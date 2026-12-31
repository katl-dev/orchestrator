package architecture

import (
	"context"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// brief asks for a judgment of the candidates. A nil changes means there is no
// earlier judgment whose lines were changed since.
func (j *Job) brief(ctx context.Context, o issue.Snapshot, marks []gitws.Mark, moreAllowed bool, diff string, changes *string, earlierInstances []ledger.Instance) (*brief.Brief, error) {
	text, err := j.text.IssueText(ctx, o)
	if err != nil {
		return nil, err
	}
	b := brief.New(text)
	head := o.PR.Head.SHA
	b.Task("Judge the supplied architecture candidates for pull request #%d. The read-only head is %s.", o.PR.Number, head)
	b.File("diff.patch", diff, "shows the change against the merge base.")
	if changes != nil {
		b.File("changes.patch", *changes, "contains the `git diff -U0` from the earlier judged head to this head. After a rebase, the diff also includes what the default branch gained.\nFor a new instance, cite in `added` the head location of a line added by this patch.")
	}
	b.Plan(o.Plan)
	b.ReviewOwnership(o.Ledger.Ownership(head))
	for _, a := range o.Ledger.Attempts {
		if a.PR == o.PR.Number && len(a.SpreadAnswers) > 0 {
			b.Section("Earlier spread judgment")
			b.Text("Earlier spread judgment, including any checked author decisions. Judge only the supplied candidates.")
			b.SpreadAnswers(a)
		}
	}
	if earlier := o.LatestJudged; earlier != nil {
		b.Section(fmt.Sprintf("Earlier architectural judgment on %s", issue.ShortSHA(earlier.Head)))
		b.Text("%s", earlier.Detail)
		if o.Ledger.KeptChange(head, earlier.Head) {
			b.Text("Judge the newly reported candidates. Earlier decisions at the locations below are settled.")
			b.Instances(o.JudgedOnHead)
		} else {
			b.Text("Judge lines added since that head. Earlier decisions stand, and Kindling files applicable consolidate and issue decisions as follow-ups when the pull request merges. Omit earlier decisions that still stand, including earlier `leave` entries. If nothing added since warrants a new judgment, return `status: judged` with `instances: []`.")
			b.Text("For a repeated consolidation, its existing locations below are the surviving lines in this head. Other locations from the earlier judgment are historical.")
			b.Instances(earlierInstances)
		}
	}
	if moreAllowed {
		b.Task("A wider search is available once on this head. Return more with a specific search instruction if you need it.")
	} else {
		b.Task("No wider scout search is available. Return judged.")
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
		if !strings.HasSuffix(code, "\n") {
			code += "\n"
		}
		b.Text("Excerpt of %s:%d (%d lines)\n%s\n%s%s", r.Path, r.Line, r.Lines, fence, code, fence)
		return nil
	}
	b.Task("Search terms: %s", strings.Join(o.ScoutReport.Searched, ", "))
	for i, c := range o.ScoutReport.Candidates {
		b.Section(fmt.Sprintf("Candidate %d", i+1))
		b.Text("Added responsibility: %s", c.Does)
		if err := writeRange(c.Added); err != nil {
			return nil, err
		}
		for _, site := range c.Sites {
			b.Text("Site responsibility: %s\nUsed by: %s\nDifference: %s", site.Does, site.Used, site.Differs)
			if err := writeRange(site.At); err != nil {
				return nil, err
			}
			if len(site.Callers) > 0 {
				b.Text("Callers: %s", issue.Locations(site.Callers))
			}
			for _, m := range marks {
				if m.Path == site.At.Path && m.Line >= site.At.Line-3 && m.Line-site.At.Line < site.At.Lines+3 {
					b.Text("Search lead from a duplication marker at %s:%d: %s", m.Path, m.Line, m.Text)
				}
			}
		}
		if len(c.Designs) > 0 {
			b.Text("Designs: %s", issue.Locations(c.Designs))
		}
	}
	return b, nil
}
