package review

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

const reviewDraftsNote = "These are the author's follow-ups. Kindling files them when the pull request merges. Use them to recognise work already in force."

// brief briefs a review of the PR head. A later round carries the
// earlier review. When haveChanges is true, /launch/changes.patch holds the
// zero-context diff Kindling uses to cap findings on unchanged lines.
func (r *reviewing) brief(ctx context.Context, o issue.Snapshot, haveChanges bool) (string, error) {
	text, err := r.text.IssueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	purpose := "implements this issue"
	if o.DesignReview() {
		purpose = "answers this design issue"
	}
	fmt.Fprintf(&b, `
# Task

Review pull request #%d, which %s. /work holds its head
(%s), read-only, and it has passed the repository's checks. The change against
the default branch is in /launch/diff.patch.
`, o.PR.Number, purpose, o.PR.Head.SHA)
	r.writeRisk(&b, o)
	issue.WritePlan(&b, o.Plan)
	issue.WritePlanHistory(&b, o.PlanHistory, false)
	if err := r.writeReviewSource(ctx, &b, o, reviewDraftsNote); err != nil {
		return "", err
	}
	if len(o.Judged) > 0 || o.LatestJudged != nil {
		b.WriteString("\n## Architectural review\n\nThe decisions about similar or duplicate code are settled. Do not weigh duplication again.\n")
		instances := o.Judged
		if o.LatestJudged != nil {
			fmt.Fprintf(&b, "\n%s\n", o.LatestJudged.Detail)
			instances = o.LatestJudged.Instances
		}
		issue.WriteInstances(&b, instances)
	}
	if o.Review == nil {
		b.WriteString("\nThis is a full review. Report every finding and leave carries null.\n")
		return b.String(), nil
	}
	fmt.Fprintf(&b, "\n## Earlier review\n\nThe review of %s recorded the findings below. This is a later round.\n", issue.ShortSHA(o.Review.Head))
	if haveChanges {
		b.WriteString("/launch/changes.patch contains the `git diff -U0` from the earlier head to this head. Kindling checks the line of each finding that would block against this diff. After a rebase, the diff also includes what the default branch gained.\n")
	}
	b.WriteString("\nFor an earlier finding that still holds, set `carries` to that finding's number below. For a new finding, leave `carries` null. Kindling records a finding that would block on a line outside the available diff as a follow-up unless it carries an earlier blocking finding. Return each earlier follow-up that still applies as a finding that carries it.\n")
	issue.WriteReview(&b, o.Review)
	rounds := o.Reviews
	if o.Risk.Risky() {
		rounds = slices.DeleteFunc(slices.Clone(rounds), func(r issue.Review) bool { return !r.Risky })
	}
	writeEarlierRounds(&b, rounds)
	return b.String(), nil
}

func (r *reviewing) checkerBrief(ctx context.Context, o issue.Snapshot, findings []finderFinding, haveChanges bool) (string, error) {
	text, err := r.text.IssueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	fmt.Fprintf(&b, "\n# Task\n\nVerify the findings for pull request #%d at head %s. /work is read-only and /launch/diff.patch holds the change against the default branch.\n", o.PR.Number, o.PR.Head.SHA)
	issue.WritePlan(&b, o.Plan)
	issue.WritePlanHistory(&b, o.PlanHistory, false)
	if err := r.writeReviewSource(ctx, &b, o, "These are the author's follow-ups that will be filed at merge. Cite the draft's key if a finding duplicates it."); err != nil {
		return "", err
	}
	if o.Review != nil {
		b.WriteString("\n## Earlier review\n\nUse these numbers only to interpret `carries`.\n")
		if haveChanges {
			b.WriteString("\nThe changes since the earlier review are in /launch/changes.patch.\n")
		}
		issue.WriteReview(&b, o.Review)
	}
	b.WriteString("\n## Findings to verify in this review\n\nUse the numbers below for `finding` and for numeric `duplicate` citations.\n")
	for i, f := range findings {
		data, err := json.MarshalIndent(f.templateFinding, "", "  ")
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "\n### Finding %d\n\n```json\n%s\n```\n", i+1, data)
	}
	return b.String(), nil
}

// writeReviewSource gives the finder and checker the same source material.
func (j *Job) writeReviewSource(ctx context.Context, b *strings.Builder, o issue.Snapshot, draftsNote string) error {
	if o.Spike() {
		b.WriteString("\n## The investigation\n")
		var briefed []int
		if inv := o.Ledger.Author(o.PR.Head.SHA, config.RoleInvestigator); inv != nil {
			briefed = inv.Dependants
			fmt.Fprintf(b, "\nAnswer: %s\n", inv.Answer)
			for i, f := range inv.Followups {
				fmt.Fprintf(b, "\n### %d. %s (%s, %s)\n\n%s\n\nBlocks: %v. After: %v.\n", i+1, f.Title, f.Key, f.Kind, f.Body, f.Blocks, f.After)
			}
		}
		dependants, err := j.text.OpenDependants(ctx, o.Issue.Number)
		if err != nil {
			return err
		}
		b.WriteString("\n## Dependants\n\n")
		if len(dependants) == 0 {
			b.WriteString("No open issue waits on this spike.\n")
		}
		for _, d := range dependants {
			title, admitted := j.text.Render(d.User.Login, d.Title)
			fmt.Fprintf(b, "- #%d", d.Number)
			if admitted {
				fmt.Fprintf(b, " %s", title)
			} else {
				b.WriteString(" (its text is not passed on)")
			}
			if !slices.Contains(briefed, d.Number) {
				b.WriteString(" (linked after the report was briefed)")
			}
			b.WriteByte('\n')
		}
	} else if o.Design() {
		drafts := o.AuthorDrafts()
		if len(drafts) == 0 {
			b.WriteString("\n## Drafts in force\n\nThe designer has no drafts in force. Consider whether the design requires any.\n")
		}
		issue.WriteDrafts(b, drafts, "These are the designer's drafts. They are part of the design under review.")
		j.text.WriteOpenBlockerChains(b, drafts)
	} else {
		issue.WriteDrafts(b, o.HeadFollowUps, draftsNote)
	}
	return nil
}

func (j *Job) writeRisk(b *strings.Builder, o issue.Snapshot) {
	if !o.Risk.Risky() {
		return
	}
	b.WriteString("\n## Risk\n\nThis change is marked as hard to undo.\n")
	for _, path := range o.Risk.Paths {
		fmt.Fprintf(b, "- Changed risk path %q\n", path)
	}
	if o.Risk.Label {
		fmt.Fprintf(b, "- The issue or pull request carries the %q label\n", j.cfg().Risk.Label)
	}
	if a := o.Risk.Judged; a != nil && a.Outcome == ledger.OutcomeRisky {
		fmt.Fprintf(b, "- A cheap model judged it risky. Its reason, which is a claim to check: %s\n", issue.Neutralise(ledger.OneLine(a.Detail, 600)))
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

// writeEarlierRounds lists the reviews before the latest one, one line each, so
// a reader sees how the review moved without the full text of each.
func writeEarlierRounds(b *strings.Builder, reviews []issue.Review) {
	if len(reviews) < 2 {
		return
	}
	b.WriteString("\n## Earlier rounds, oldest first\n\n")
	for _, r := range reviews[:len(reviews)-1] {
		blocking := 0
		for _, f := range r.Findings {
			if f.Severity == "blocking" {
				blocking++
			}
		}
		fmt.Fprintf(b, "- %s, `%s`: %s, %d blocking. %s\n", issue.ShortSHA(r.Head), r.Profile, r.Verdict, blocking, ledger.OneLine(r.Summary, 300))
	}
}
