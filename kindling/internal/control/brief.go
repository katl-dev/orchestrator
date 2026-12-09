package control

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Briefs carry only text written by allowed authors: the issue, their comments
// and kindling's own findings. Shared instructions come from the role file, so
// the brief is the only part that differs between attempts of a role.

func (s *Kindling) issueText(ctx context.Context, o observed) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "# Issue #%d: %s\n\n%s\n", o.issue.Number, o.issue.Title, stripMarkers(o.issue.Body))
	comments, err := s.gh.Comments(ctx, o.issue.Number)
	if err != nil {
		return "", err
	}
	header := false
	for _, c := range comments {
		if !s.admitted(c) {
			continue
		}
		if !header {
			b.WriteString("\n## Comments\n")
			header = true
		}
		fmt.Fprintf(&b, "\n**%s** wrote:\n\n%s\n", c.User.Login, strings.TrimSpace(c.Body))
	}
	return b.String(), nil
}

// trusts reports whether text by login may reach a model.
func (s *Kindling) trusts(login string) bool { return slices.Contains(s.authors, login) }

// render is what a model may read of text by login: an admitted author's text
// without kindling's markers, which identify displays and mean nothing
// to a model. A marker is stripped only after admission, so an outsider cannot
// pass text off as kindling's.
func (s *Kindling) render(login, text string) (string, bool) {
	if !s.trusts(login) {
		return "", false
	}
	return stripMarkers(text), true
}

// admitted reports whether a comment is text a person with a say wrote, not one
// of kindling's own.
func (s *Kindling) admitted(c github.Comment) bool {
	_, published := s.store.published.Load(c.ID)
	return !published && s.trusts(c.User.Login) && !strings.Contains(c.Body, "<!-- kindling:")
}

// writePRComments adds what admitted authors said on the pull request, which
// is where the maintainer asks for changes to a PR that is theirs to merge.
func (s *Kindling) writePRComments(b *strings.Builder, comments []github.Comment) {
	header := false
	for _, c := range comments {
		if !s.admitted(c) {
			continue
		}
		if !header {
			b.WriteString("\n## Comments on the pull request\n")
			header = true
		}
		fmt.Fprintf(b, "\n**%s** wrote:\n\n%s\n", c.User.Login, strings.TrimSpace(c.Body))
	}
}

const mergeGroupEvidence = "These jobs ran in the merge queue with this head merged onto the default branch and any pull requests queued ahead of it, so a failure may come from how the change combines with that work."

func (s *Kindling) implementBrief(ctx context.Context, o observed, fix *fixInput) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	if o.design() {
		if err := s.writeLinkedWork(ctx, &b, o.issue.Number); err != nil {
			return "", err
		}
	}
	if o.applyingPlan() {
		b.WriteString("\n# Task\n\nImplement the replacement plan for this issue.")
		if o.pr != nil {
			fmt.Fprintf(&b, " /work holds the head of pull request #%d. Update that change to satisfy the plan.", o.pr.Number)
		} else {
			b.WriteString(" /work holds a clean checkout of the default branch.")
		}
		b.WriteString("\n")
		writeTriageGuidance(&b, o)
		writePlan(&b, o.plan)
		writeHandovers(&b, o.ledger, o.authorRole())
		return b.String(), nil
	}
	if fix == nil {
		b.WriteString("\n# Task\n\nImplement this issue in /work, which is a clean checkout of the default branch.\n")
	} else if err := s.writeFix(ctx, &b, o, fix); err != nil {
		return "", err
	}
	writeTriageGuidance(&b, o)
	if o.plan != nil {
		b.WriteString("\nFollow the plan below. The review holds the change to it.\n")
	}
	writePlan(&b, o.plan)
	if fix != nil {
		writeDrafts(&b, o.authorDrafts(), replaceDraftsNote)
	}
	writeHandovers(&b, o.ledger, o.authorRole())
	return b.String(), nil
}

func (s *Kindling) writeFix(ctx context.Context, b *strings.Builder, o observed, fix *fixInput) error {
	comments, err := s.gh.Comments(ctx, o.pr.Number)
	if err != nil {
		return err
	}
	s.writePRComments(b, comments)
	fmt.Fprintf(b, "\n# Task\n\n/work holds the head of pull request #%d for this issue. Fix what is reported below and nothing else. Your summary and commit message replace the earlier ones, so they still describe the pull request's whole change, not only this fix.\n", o.pr.Number)
	if o.ledger.rebasedTo(fix.head) {
		b.WriteString("\nThis head is the pull request rebased onto the default branch, so a failure may come from how the change combines with work merged since it was written. Keep that work intact.\n")
	}
	if fix.asked {
		b.WriteString("\nThe maintainer read the pull request and asked for changes in a comment on the pull request, above. Make them.\n")
	}
	if len(fix.ci) > 0 {
		b.WriteString("\n## CI failures\n")
		if fix.group {
			b.WriteString("\n" + mergeGroupEvidence + "\n")
		}
		for _, job := range fix.ci {
			fmt.Fprintf(b, "\n### %s: %s\n\n%s\n", job.Name, job.Conclusion, s.ciExcerpt(ctx, job.ID))
		}
	}
	if fix.review != nil {
		b.WriteString("\n## Review findings\n")
		writeReview(b, fix.review)
	}
	return nil
}

const spikeFollowupReportInstruction = "Update the report's Follow-ups section to reflect every revised follow-up, including changes to which issues it blocks."

func (s *Kindling) investigateBrief(ctx context.Context, o observed, fix *fixInput, profile string) (string, []int, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", nil, err
	}
	var b strings.Builder
	b.WriteString(text)
	n := o.issue.Number
	if fix == nil {
		fmt.Fprintf(&b, "\n# Task\n\nInvestigate the question this spike asks. /work is a clean checkout of the default branch. Write the report as exactly one file `docs/spikes/%d-<slug>.md`.\n", n)
		paths, err := s.ws.git(ctx, s.ws.issueWorktree(n), nil, "ls-files", "-z", "--", spikeReportPattern(n))
		if err != nil {
			return "", nil, err
		}
		for _, path := range strings.FieldsFunc(paths, func(r rune) bool { return r == 0 }) {
			fmt.Fprintf(&b, "The checkout already has `%s`. Amend it.\n", path)
		}
	} else if fix.conflict {
		writeConflict(&b, o.pr.Number, fix.conflicted)
	} else if err := s.writeFix(ctx, &b, o, fix); err != nil {
		return "", nil, err
	}

	dependants, err := s.openDependants(ctx, n)
	if err != nil {
		return "", nil, err
	}
	var numbers []int
	b.WriteString("\n## Dependants\n\n")
	if len(dependants) == 0 {
		b.WriteString("No open issue waits on this spike.\n")
	}
	for _, d := range dependants {
		numbers = append(numbers, d.Number)
		title, admitted := s.render(d.User.Login, d.Title)
		if !admitted {
			fmt.Fprintf(&b, "- #%d (its text is not passed on)\n", d.Number)
			continue
		}
		body, _ := s.render(d.User.Login, d.Body)
		paragraph, _, _ := strings.Cut(strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n")), "\n\n")
		runes := []rune(paragraph)
		fmt.Fprintf(&b, "- #%d %s\n\n  %s\n", d.Number, title, string(runes[:min(len(runes), 600)]))
	}
	b.WriteString("\n## Follow-ups\n\nReturn at most five. The blocks field may name only the dependants above.\n")
	if o.spawned {
		b.WriteString("This spike was filed by kindling, so a follow-up may be a task or a design issue, not a spike.\n")
	} else {
		b.WriteString("A follow-up may be a task, a design issue or a spike.\n")
	}
	if fix != nil {
		fmt.Fprintln(&b, spikeFollowupReportInstruction)
		if prior := o.ledger.author(o.pr.Head.SHA, config.RoleInvestigator); prior != nil {
			followups, err := json.MarshalIndent(prior.Followups, "", "  ")
			if err != nil {
				return "", nil, err
			}
			fmt.Fprintf(&b, "\n## Follow-ups in force\n\n```json\n%s\n```\n\nYour result's follow-ups replace these whole. Keep a key unchanged for a follow-up that still applies.\n", followups)
		}
	}

	b.WriteString("\n## Sandbox\n\n")
	p, _ := s.config().Profile(profile)
	access, err := s.investigatorAccess(p.Harness)
	if err != nil {
		return "", nil, err
	}
	if scratch := s.config().Scratch.Repo; scratch != "" {
		fmt.Fprintf(&b, "Scratch repository: %s.\n", scratch)
	} else {
		b.WriteString("No scratch repository is set up.\n")
	}
	for _, name := range slices.Sorted(maps.Keys(access.executables)) {
		fmt.Fprintf(&b, "- Headless executable for %s: `%s`\n", name, access.executables[name])
	}
	for _, mount := range access.mounts {
		fmt.Fprintf(&b, "- Read-only: `%s`\n", mount.Sandbox)
	}
	writeHandovers(&b, o.ledger, o.authorRole())
	return b.String(), numbers, nil
}

// writeHandovers passes forward the work left by attempts since the last
// successful delivery by this author.
func writeHandovers(b *strings.Builder, l Ledger, role string) {
	start := len(l.Attempts)
	for start > 0 {
		a := l.Attempts[start-1]
		if authored(a, role) && a.Outcome == outcomeDone {
			break
		}
		start--
	}

	heading := false
	for _, a := range l.Attempts[start:] {
		n := a.Need
		if n == nil || n.Kind != needHandover {
			continue
		}
		if !heading {
			b.WriteString("\n## Handovers\n")
			heading = true
		}
		fmt.Fprintf(b, "\n**%s (%s)**", neutralise(a.Profile), neutralise(a.Outcome))
		if n.Built {
			b.WriteString(" (built by kindling)")
		}
		fmt.Fprintf(b, "\n\n%s\n\n**Concluded.** %s\n\n**State.** %s\n\n**Suggests.** %s\n",
			neutralise(n.What), neutralise(n.Why), neutralise(n.State), neutralise(n.Suggest))
	}
}

func writeTriageGuidance(b *strings.Builder, o observed) {
	_, decision := o.ledger.deferral(o.authorRole())
	if decision != nil && decision.Triage != nil && strings.TrimSpace(decision.Triage.Guidance) != "" {
		fmt.Fprintf(b, "\n## Triage guidance\n\n%s\n\n%s\n", decision.Triage.Reason, decision.Triage.Guidance)
	}
}

func (s *Kindling) conflictBrief(ctx context.Context, o observed, conflicted []string, author bool) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	writeConflict(&b, o.pr.Number, conflicted)
	writeDrafts(&b, o.authorDrafts(), replaceDraftsNote)
	if author {
		writeTriageGuidance(&b, o)
	}
	writeHandovers(&b, o.ledger, o.authorRole())
	return b.String(), nil
}

func writeConflict(b *strings.Builder, pr int, conflicted []string) {
	fmt.Fprintf(b, `
# Task

Pull request #%d implements this issue, and the default branch has since
changed so that the pull request no longer applies. /work holds the default
branch with the pull request's whole change applied on top, uncommitted.
/launch/pr.patch is the pull request's change as it was written.

Resolve the conflicts so that the result keeps everything the default branch
changed and still does what the pull request intended.
`, pr)
	if len(conflicted) > 0 {
		b.WriteString("\nThese files hold conflict markers:\n\n")
		for _, f := range conflicted {
			fmt.Fprintf(b, "- %s\n", f)
		}
	}
}

// ciExcerpt returns the end of a failed Actions job's log.
func (s *Kindling) ciExcerpt(ctx context.Context, id int64) string {
	log, err := s.gh.JobLog(ctx, id)
	if err != nil {
		s.log.Warn("read job log", "job", id, "err", err)
		return "(the job's log could not be read)"
	}
	return "```\n" + lastLines(log, 60) + "\n```"
}

// reviewBrief briefs a review of the PR head. A later round carries the
// earlier review. When haveChanges is true, /launch/changes.patch holds the
// zero-context diff Kindling uses to check new blocking findings.
func (s *Kindling) reviewBrief(ctx context.Context, o observed, haveChanges bool) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	fmt.Fprintf(&b, `
# Task

Review pull request #%d, which implements this issue. /work holds its head
(%s), read-only, and it has passed the repository's checks. The change against
the default branch is in /launch/diff.patch.
`, o.pr.Number, o.pr.Head.SHA)
	if o.risk.risky() {
		b.WriteString("\n## Risk\n\nThis change is among the hardest to undo.\n")
		for _, path := range o.risk.paths {
			fmt.Fprintf(&b, "- Changed risk path %q\n", path)
		}
		if o.risk.label {
			fmt.Fprintf(&b, "- The issue or pull request carries the %q label\n", s.config().Risk.Label)
		}
		if len(o.risk.categories) > 0 {
			for _, mark := range o.plan.Risk {
				fmt.Fprintf(&b, "- The plan marks %s. %s\n", mark.Category, mark.Reason)
			}
		}
	}
	writePlan(&b, o.plan)
	if o.spike() {
		b.WriteString("\n## The investigation\n")
		var briefed []int
		if inv := o.ledger.author(o.pr.Head.SHA, config.RoleInvestigator); inv != nil {
			briefed = inv.Dependants
			fmt.Fprintf(&b, "\nAnswer: %s\n", inv.Answer)
			for i, f := range inv.Followups {
				fmt.Fprintf(&b, "\n### %d. %s (%s, %s)\n\n%s\n\nBlocks: %v. After: %v.\n", i+1, f.Title, f.Key, f.Kind, f.Body, f.Blocks, f.After)
			}
		}
		dependants, err := s.openDependants(ctx, o.issue.Number)
		if err != nil {
			return "", err
		}
		b.WriteString("\n## Dependants\n\n")
		if len(dependants) == 0 {
			b.WriteString("No open issue waits on this spike.\n")
		}
		for _, d := range dependants {
			title, admitted := s.render(d.User.Login, d.Title)
			fmt.Fprintf(&b, "- #%d", d.Number)
			if admitted {
				fmt.Fprintf(&b, " %s", title)
			} else {
				b.WriteString(" (its text is not passed on)")
			}
			if !slices.Contains(briefed, d.Number) {
				b.WriteString(" (linked after the report was briefed)")
			}
			b.WriteByte('\n')
		}
	} else {
		writeDrafts(&b, o.followUps, reviewDraftsNote)
	}
	if o.review == nil {
		b.WriteString("\nThis is a full review. Report every blocking finding.\n")
		return b.String(), nil
	}
	fmt.Fprintf(&b, "\n## Earlier review\n\nThe review of %s asked for the changes below. This is a later round.\n", shortSHA(o.review.Head))
	if haveChanges {
		b.WriteString("/launch/changes.patch contains the `git diff -U0` from the earlier head to this head. Kindling checks the line of each new blocking finding against this diff. After a rebase, the diff also includes what the default branch gained.\n")
	}
	b.WriteString("\nThe findings are numbered. A blocking finding of yours must either set `carries` to the number of one of the earlier review's blocking findings that the head has not resolved, or lie on a line the head added since the earlier review. Kindling records any other blocking finding as a nit.\n")
	if !o.spike() {
		b.WriteString("\nA follow-up finding of the earlier review is filed only if the last review of the merged head returns it, so return again each one that still applies.\n")
	}
	writeReview(&b, o.review)
	rounds := o.reviews
	if o.risk.risky() {
		rounds = slices.DeleteFunc(slices.Clone(rounds), func(r Review) bool { return !r.Risky })
	}
	writeEarlierRounds(&b, rounds)
	return b.String(), nil
}

// repairBrief asks the agent whose result was refused for the whole result
// again.
func repairBrief(problems []string, what string) string {
	var b strings.Builder
	b.WriteString("Your result was refused, for these reasons:\n\n")
	for _, p := range problems {
		fmt.Fprintf(&b, "- %s\n", p)
	}
	fmt.Fprintf(&b, "\nReturn the whole result again with them corrected. Make no other change to your %s.\n", what)
	return b.String()
}

// writeEarlierRounds lists the reviews before the latest one, one line each, so
// a reader sees how the review moved without the full text of each.
func writeEarlierRounds(b *strings.Builder, reviews []Review) {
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
		fmt.Fprintf(b, "- %s, `%s`: %s, %d blocking. %s\n", shortSHA(r.Head), r.Profile, r.Verdict, blocking, oneLine(r.Summary, 300))
	}
}

func writeReview(b *strings.Builder, r *Review) {
	fmt.Fprintf(b, "\n%s\n", r.Summary)
	for i, f := range r.Findings {
		fmt.Fprintf(b, "\n- [%d] %s", i+1, f.Severity)
		if f.Path != "" {
			fmt.Fprintf(b, " `%s:%d`", f.Path, f.Line)
		}
		fmt.Fprintf(b, ": %s", f.Body)
	}
	b.WriteString("\n")
}

// writePlan adds the recorded plan the change is held to.
func writePlan(b *strings.Builder, p *Plan) {
	if p != nil {
		fmt.Fprintf(b, "\n## Plan\n\n%s\n", strings.TrimSpace(p.Text))
	}
}

// planBrief asks the planner to plan the issue.
func (s *Kindling) planBrief(ctx context.Context, o observed) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	if o.replan == nil {
		return text + "\n# Task\n\n/work holds the default branch, read-only. Plan the work needed to meet the issue's Done-when.\n", nil
	}
	var b strings.Builder
	b.WriteString(text)
	b.WriteString("\n# Task\n\n/work holds the default branch, read-only. Write a complete replacement plan for the issue above.\n")
	t, target := o.replan.Triage, o.replan.TriageTarget
	fmt.Fprintf(&b, "\n## Triage reason and guidance\n\n%s\n\n%s\n", t.Reason, t.Guidance)
	if t.Action != triageChange {
		b.WriteString("\nPlan afresh from the rewritten issue and the triage guidance.\n")
		return b.String(), nil
	}

	doc, err := s.store.load(o.issue.Number)
	if err != nil {
		return "", err
	}
	old := doc.latestPlan(target.PlanStarted)
	if old == nil || strings.TrimSpace(old.Text) == "" {
		return "", fmt.Errorf("the plan selected for revision is missing from issue #%d", o.issue.Number)
	}
	fmt.Fprintf(&b, "\n## Prior plan for revision\n\nRevise this plan using the issue and triage guidance.\n\n%s\n", old.Text)
	if review := doc.PullRequests[target.PR].latestReview(); review != nil {
		b.WriteString("\n## Latest review of the prior work\n\n")
		writeReview(&b, review)
	}
	return b.String(), nil
}

// rebaseFixBrief asks the fixer to make a rebased PR pass the checks again.
func (s *Kindling) rebaseFixBrief(ctx context.Context, o observed, clean bool, report string) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	how := "Its conflicts were resolved mechanically."
	if clean {
		how = "It applied without conflicts."
	}
	var b strings.Builder
	b.WriteString(text)
	fmt.Fprintf(&b, `
# Task

Kindling rebased pull request #%d, which implements this issue, onto the
default branch. %s /work holds the result, and it fails the checks:

%s

Make the smallest change that makes the checks pass while keeping both what
the default branch changed and what the pull request does.
`, o.pr.Number, how, report)
	// A design's drafts are its designer's, so the fixer returns none for it.
	if !o.design() {
		writeDrafts(&b, o.followUps, addDraftsNote)
	}
	return b.String(), nil
}

func (s *Kindling) recheckBrief(ctx context.Context, o observed) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	fmt.Fprintf(&b, `
# Task

Pull request #%d implements this issue. Its head %s was reviewed with the
verdict below. Kindling has since rebased it onto the default branch as %s,
which /work holds read-only, and a cheap model resolved conflicts or fixed the
build on the way. Decide whether the review still holds for the new head.

- /launch/reviewed.patch: the change as reviewed.
- /launch/current.patch: the change now.
- /launch/interdiff.patch: how the two patches differ, with line numbers and
  blob hashes removed. Start from it.

## The review of %s: %s
`, o.pr.Number, shortSHA(o.review.Head), shortSHA(o.pr.Head.SHA), shortSHA(o.review.Head), o.review.Verdict)
	writeReview(&b, o.review)
	return b.String(), nil
}

// checkFixBrief asks the fixer to make a change that fails the checks pass
// them, without changing what it says.
func (s *Kindling) checkFixBrief(ctx context.Context, o observed, failure string) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	return text + fmt.Sprintf(`
# Task

/work holds the change that resolves this issue, and it fails the checks:

%s

Make the smallest change that makes the checks pass, such as repairing a
broken link or a malformed table. Keep what the change decides and says.
`, failure), nil
}
