package review

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

const reviewDraftsNote = "These are the author's follow-ups. Kindling files them when the pull request merges. Use them to recognise work already in force."

// brief briefs a review of the PR head. A later round carries the
// earlier review. When haveChanges is true, /launch/changes.patch holds the
// zero-context diff Kindling compares with the pull request's own added lines.
func (r *reviewing) brief(ctx context.Context, o issue.Snapshot, haveChanges bool) (string, map[string]string, error) {
	text, err := r.text.IssueText(ctx, o)
	if err != nil {
		return "", nil, err
	}
	b := brief.New(text)
	purpose := "implements this issue"
	if o.DesignReview() {
		purpose = "answers this design issue"
	}
	b.Task("Review pull request #%d, which %s. /work holds its head (%s), read-only, and it has passed the repository's checks.", o.PR.Number, purpose, o.PR.Head.SHA)
	if o.Review == nil {
		b.Task("This is a full review. Report every finding and leave carries null.")
	}
	b.File("diff.patch", r.diff, "holds the change against the default branch.")
	if haveChanges {
		b.File("changes.patch", r.changes, "contains the `git diff -U0` from the earlier head to this head. After a rebase, the diff also includes what the default branch gained.")
	}
	r.writeRisk(b, o)
	writePlan(b, o)
	if err := r.writeReviewSource(ctx, b, o, reviewDraftsNote); err != nil {
		return "", nil, err
	}
	if a := o.Ledger.IncompleteArchitecture(o.PR.Head.SHA, o.PlanScope()); a != nil {
		b.Section("Incomplete architectural review")
		b.Text("%s", issue.RenderArchitecture(*a))
	}
	if len(o.Judged) > 0 || o.LatestJudged != nil {
		b.Section("Architectural review")
		b.Text("The decisions about similar or duplicate code are settled. Do not weigh duplication again.")
		instances := o.Judged
		if o.LatestJudged != nil {
			b.Text("%s", o.LatestJudged.Detail)
			instances = o.LatestJudged.Instances
		}
		b.Instances(instances)
	}
	if o.Review != nil {
		b.Section("Earlier review")
		b.Text("The review of %s recorded the findings below. This is a later round.", issue.ShortSHA(o.Review.Head))
		b.Text("For an earlier finding that still holds, set `carries` to that finding's number below. For a new finding, leave `carries` null. Return each earlier follow-up that still applies as a finding that carries it.")
		b.Text("A finding that would block and carries no earlier block becomes a follow-up if its line is outside the diff since the earlier head, or if its line is in that diff but outside the head's own diff from its merge base with the default branch and the checker verified its origin as `main`. An added line can also carry an earlier capped follow-up if its old cited line disappeared from a different path and the checker verifies the same failure after the move. Otherwise a would-be block with verified origin `change` still blocks on an added line. If either diff cannot be read, nothing is capped.")
		b.Review(o.Review)
		rounds := o.Reviews
		if o.Risk.Risky() {
			rounds = slices.DeleteFunc(slices.Clone(rounds), func(r issue.Review) bool { return !r.Risky })
		}
		writeEarlierRounds(b, rounds)
	}
	text, files := b.Turn()
	return text, files, nil
}

func (r *reviewing) checkerBrief(ctx context.Context, o issue.Snapshot, findings []finderFinding, haveChanges bool, moves []moveCandidate) (string, map[string]string, error) {
	text, err := r.text.IssueText(ctx, o)
	if err != nil {
		return "", nil, err
	}
	b := brief.New(text)
	b.Task("Verify the findings for pull request #%d at head %s. /work is read-only.", o.PR.Number, o.PR.Head.SHA)
	b.File("diff.patch", r.diff, "holds the change against the default branch.")
	if haveChanges {
		b.File("changes.patch", r.changes, "holds the changes since the earlier review.")
	}
	writePlan(b, o)
	if err := r.writeReviewSource(ctx, b, o, "These are the author's follow-ups that will be filed at merge. Cite the draft's key if a finding duplicates it."); err != nil {
		return "", nil, err
	}
	if o.Review != nil {
		b.Section("Earlier review")
		b.Text("Use these numbers only to interpret `carries`.")
		b.Review(o.Review)
	}
	b.Section("Findings to verify in this review")
	b.Text("Use the numbers below for `finding` and for numeric `duplicate` citations.")
	for i, f := range findings {
		data, err := json.MarshalIndent(f.templateFinding, "", "  ")
		if err != nil {
			return "", nil, err
		}
		b.Subsection("Finding %d", i+1)
		b.Text("```json\n%s\n```", data)
	}
	if len(moves) > 0 {
		b.Section("Compare failures after a move")
		b.Text("For each candidate below, compare the current failure and trigger with the earlier verified finding and the attached old file. Use `same` if the earlier head already failed this way for this trigger, including when only a narrower remainder still fails. Use `worse` if the move or any other change since the earlier head introduced the failure, widened it or added a trigger. Use `unclear` if the evidence does not settle it.")
		b.Text("Alongside `checks`, return `moved_failures` in the form `[{\"finding\":\"%d\",\"comparison\":\"same\"}]`. Give exactly one entry per listed candidate using its current finding number as a decimal string. Give an entry even if `holds` is `no`, in which case the comparison is ignored.", moves[0].number)
		for _, move := range moves {
			f := findings[move.number-1]
			name := fmt.Sprintf("moved-%d.txt", move.number)
			b.File(name, move.file, "holds the earlier file for finding %d.", move.number)
			b.Text("Finding %d at `%s` carries earlier follow-up %s at `%s` (see `/launch/%s`).", move.number, issue.Located(f.At), *f.Carries, issue.Located(move.from), name)
		}
	}
	text, files := b.Turn()
	return text, files, nil
}

func writePlan(b *brief.Brief, o issue.Snapshot) {
	b.Plan(o.Plan)
	b.PlanHistory(o.PlanHistory, false)
}

// writeReviewSource gives the finder and checker the same source material.
func (j *Job) writeReviewSource(ctx context.Context, b *brief.Brief, o issue.Snapshot, draftsNote string) error {
	if o.Spike() {
		b.Section("The investigation")
		var briefed []int
		if inv := o.Ledger.Author(o.PR.Head.SHA, config.RoleInvestigator); inv != nil {
			briefed = inv.Dependants
			b.Text("Answer: %s", inv.Answer)
			for i, f := range inv.Followups {
				b.Subsection("%d. %s (%s, %s)", i+1, f.Title, f.Key, f.Kind)
				b.Text("%s", f.Body)
				b.Text("Blocks: %v. After: %v.", f.Blocks, f.After)
			}
		}
		dependants, err := j.blocked.OpenDependants(ctx, o.Issue.Number)
		if err != nil {
			return err
		}
		b.Section("Dependants")
		if len(dependants) == 0 {
			b.Text("No open issue waits on this spike.")
		}
		var waiting []string
		for _, d := range dependants {
			line := fmt.Sprintf("#%d", d.Number)
			if title, admitted := j.text.Render(d.User.Login, d.Title); admitted {
				line += " " + title
			} else {
				line += " (its text is not passed on)"
			}
			if !slices.Contains(briefed, d.Number) {
				line += " (linked after the report was briefed)"
			}
			waiting = append(waiting, line)
		}
		b.List(waiting)
	} else if o.Design() {
		drafts := o.AuthorDrafts()
		if len(drafts) == 0 {
			b.Section("Drafts in force")
			b.Text("The designer has no drafts in force. Consider whether the design requires any.")
		}
		b.Drafts(drafts, "These are the designer's drafts. They are part of the design under review.")
		j.text.WriteOpenBlockerChains(b, drafts)
	} else {
		b.Drafts(o.HeadFollowUps, draftsNote)
	}
	return nil
}

func (j *Job) writeRisk(b *brief.Brief, o issue.Snapshot) {
	if !o.Risk.Risky() {
		return
	}
	b.Section("Risk")
	b.Text("This change is marked as hard to undo.")
	var marks []string
	for _, path := range o.Risk.Paths {
		marks = append(marks, fmt.Sprintf("Changed risk path %q", path))
	}
	if o.Risk.Label {
		marks = append(marks, fmt.Sprintf("The issue or pull request carries the %q label", j.cfg().Risk.Label))
	}
	if a := o.Risk.Judged; a != nil && a.Outcome == ledger.OutcomeRisky {
		marks = append(marks, "A cheap model judged it risky. Its reason, which is a claim to check: "+issue.Neutralise(ledger.OneLine(a.Detail, 600)))
	} else if a != nil {
		marks = append(marks, "The risk judge could not run on it")
	}
	b.List(marks)
	if o.Returnable() {
		b.Text(`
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

// writeEarlierRounds lists the reviews before the latest one, one line each, so
// a reader sees how the review moved without the full text of each.
func writeEarlierRounds(b *brief.Brief, reviews []issue.Review) {
	if len(reviews) < 2 {
		return
	}
	b.Section("Earlier rounds, oldest first")
	var rounds []string
	for _, r := range reviews[:len(reviews)-1] {
		blocking := 0
		for _, f := range r.Findings {
			if f.Severity == "blocking" {
				blocking++
			}
		}
		rounds = append(rounds, fmt.Sprintf("%s, `%s`: %s, %d blocking. %s", issue.ShortSHA(r.Head), r.Profile, r.Verdict, blocking, ledger.OneLine(r.Summary, 300)))
	}
	b.List(rounds)
}
