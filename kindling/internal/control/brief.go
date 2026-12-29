package control

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/gitws"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// Briefs carry only text written by allowed authors: the issue, their comments
// and kindling's own findings. Shared instructions come from the role file, so
// the brief is the only part that differs between attempts of a role.

func (s *Kindling) issueText(ctx context.Context, o observed) (string, error) {
	comments, err := s.gh.Comments(ctx, o.issue.Number)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	s.writeIssueText(&b, o.issue, comments)
	writeRequirementContext(&b, o.ledger)
	return b.String(), nil
}

func (s *Kindling) writeIssueText(b *strings.Builder, issue github.Issue, comments []github.Comment) {
	fmt.Fprintf(b, "# Issue #%d: %s\n\n%s\n", issue.Number, issue.Title, stripMarkers(issue.Body))
	header := false
	for _, c := range comments {
		if !s.admitted(c) {
			continue
		}
		if !header {
			b.WriteString("\n## Comments\n")
			header = true
		}
		fmt.Fprintf(b, "\n**%s** wrote:\n\n%s\n", c.User.Login, strings.TrimSpace(c.Body))
	}
}

func (s *Kindling) requirementBrief(o observed, comments []github.Comment, stop *Attempt, j requirementJudgment) string {
	var b strings.Builder
	s.writeIssueText(&b, o.issue, comments)
	writeRequirementContext(&b, o.ledger)
	fmt.Fprintf(&b, "\n# Task\n\nJudge this requirement conflict. /work is the read-only default branch at %s.\n", j.Base)
	if j.Inputs.PR != 0 {
		fmt.Fprintf(&b, "The diff of PR #%d at %s is in /launch/diff.patch.\n", j.Inputs.PR, j.Inputs.Head)
		switch o.ci {
		case ciSuccess:
			b.WriteString("CI passed on that head.\n")
		case ciFailure:
			b.WriteString("CI failed on that head.\n")
			for _, job := range o.ciFailed {
				fmt.Fprintf(&b, "- %s: %s\n", job.Name, job.Conclusion)
			}
		case ciPending:
			b.WriteString("CI is pending on that head.\n")
		}
	}
	writeRequirementNeed(&b, *stop.Need)
	s.writeStopEvidence(&b, o)
	return b.String()
}

func writeRequirementNeed(b *strings.Builder, n Need) {
	fmt.Fprintf(b, "\n**%s.** %s / %s", neutralise(n.Summary), n.Kind, n.Category)
	if n.Scope != "" {
		fmt.Fprintf(b, " / %s", n.Scope)
	}
	if n.Issue != 0 {
		fmt.Fprintf(b, " (source #%d)", n.Issue)
	}
	fmt.Fprintf(b, "\n\n**Conflict.** %s\n\n**Why the author stopped.** %s\n\n**Options and steps.** %s\n",
		neutralise(n.What), neutralise(n.Why), neutralise(n.Do))
}

func writeRequirementContext(b *strings.Builder, l Ledger) {
	if a, _ := l.requirementDirection(); a != nil && a.Reversal != nil {
		c := a.Reversal.Comment
		fmt.Fprintf(b, "\n## Maintainer direction on release\n\nThis direction supersedes the previous Requirement judge choice.\n\n**%s** wrote:\n\n%s\n",
			c.User.Login, strings.TrimSpace(c.Body))
	}
	for _, j := range l.requirementDecisions() {
		fmt.Fprintf(b, "\n%s\n\nUse the replacement for the cited clause wherever it appears in the issue, plan or earlier findings. Check the cited requirements if the default branch advanced. Stop again if they changed. Update any contradicted design in the same change and cover the replacement in the evidence and review.\n", j.account())
	}
	if stop := l.releasedRequirement(); stop != nil {
		b.WriteString("\n## Saved requirement stop\n\nThe maintainer released the hold. Recheck this saved conflict. If it still blocks the work, return it as a fresh typed need with scope. The release itself supplies no decision.\n")
		writeRequirementNeed(b, *stop.Need)
	}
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

// Deliberate duplication: controlplane/admission commentAdmitted decides the
// same question for the control plane's briefs, by account ID and with the last
// writer. Join them when kindling's briefs move to the control plane's.
//
// admitted reports whether a comment is text a person with a say wrote, not one
// of kindling's own.
func (s *Kindling) admitted(c github.Comment) bool {
	_, published := s.store.published.Load(c.ID)
	return !published && s.trusts(c.User.Login) && !strings.Contains(c.Body, "<!-- kindling:")
}

// writePRComments adds what admitted authors said on the pull request, which
// is where the maintainer asks for changes by comment.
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
	// An issue with sub-issues lists them, so that the author leaves their work
	// to them.
	if o.design() || o.issue.SubIssues.Total > 0 {
		if err := s.writeLinkedWork(ctx, &b, o.issue.Number); err != nil {
			return "", err
		}
	}
	if o.design() {
		s.writeOpenEpics(&b, o.issue)
	}
	if marker := s.config().Architecture.Marker; marker != "" && !o.design() {
		fmt.Fprintf(&b, "\nThe configured duplication marker is %q.\n", marker)
	}
	if o.applyingPlan() {
		b.WriteString("\n# Task\n\nImplement the replacement plan for this issue.")
		if o.pr != nil {
			fmt.Fprintf(&b, " /work holds the head of pull request #%d. Update that change to satisfy the plan.", o.pr.Number)
		} else {
			b.WriteString(" /work holds a clean checkout of the default branch.")
		}
		b.WriteString("\n")
		writeCompletedPrerequisites(&b, o)
		writeTriageGuidance(&b, o, o.authorRole())
		writePlan(&b, o.plan)
		writePlanHistory(&b, o.planHistory, true)
		writeHandovers(&b, o.ledger, o.authorRole())
		return b.String(), nil
	}
	if fix == nil {
		b.WriteString("\n# Task\n\nImplement this issue in /work, which is a clean checkout of the default branch.\n")
	} else if err := s.writeFix(ctx, &b, o, fix); err != nil {
		return "", err
	}
	if fix != nil {
		writeCompletedPrerequisites(&b, o)
	}
	writeTriageGuidance(&b, o, o.authorRole())
	if o.plan != nil {
		b.WriteString("\nFollow the plan below. The review holds the change to its scope and decisions, and accepts a corrected detail or choice of package that you explain.\n")
	}
	writePlan(&b, o.plan)
	writePlanHistory(&b, o.planHistory, true)
	if fix != nil {
		writeAuthorDrafts(&b, o, o.replaceNote())
	}
	writeHandovers(&b, o.ledger, o.authorRole())
	return b.String(), nil
}

func (s *Kindling) writeOpenEpics(b *strings.Builder, issue github.Issue) {
	s.mu.Lock()
	epics := slices.Clone(s.epics)
	epicsRead := s.epicsRead
	s.mu.Unlock()

	b.WriteString("\n## Open epics\n\n")
	if !epicsRead {
		b.WriteString("The open epics are unknown because Kindling has yet to complete its first epic read since startup. Open epics may already exist. Search the tracker for an open epic before drafting a new one.\n")
	} else if len(epics) == 0 {
		b.WriteString("There are no open epics.\n")
	}
	parent := s.gh.ParentOf(issue)
	var parentTitle string
	// Resync records the admitted epics in issue-number order.
	for _, epic := range epics {
		title := stripMarkers(epic.Title)
		fmt.Fprintf(b, "- #%d %s: ", epic.Number, title)
		if epic.Parent == 0 {
			b.WriteString("top level")
		} else {
			fmt.Fprintf(b, "parent epic #%d", epic.Parent)
		}
		fmt.Fprintf(b, ", %d direct children (open and closed)\n", epic.Children)
		if epic.Number == parent {
			parentTitle = title
		}
	}
	b.WriteByte('\n')
	if parent == 0 {
		b.WriteString("This issue has no parent.\n")
		return
	}
	fmt.Fprintf(b, "This issue's parent is #%d", parent)
	if parentTitle != "" {
		fmt.Fprintf(b, " %s", parentTitle)
	}
	b.WriteString(".\n")
}

func writeCompletedPrerequisites(b *strings.Builder, o observed) {
	for _, p := range o.prerequisites {
		if p.inHead {
			fmt.Fprintf(b, "\n#%d closed; its merged change (%s) is in /work. Read it before answering.\n", p.issue, p.commit)
		}
	}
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
		b.WriteString("\nThe maintainer read the pull request and asked for changes, in a comment on the pull request above or in a review. Make them.\n")
		for _, r := range fix.requested {
			body, admitted := s.render(r.User.Login, r.Body)
			if !admitted || body == "" {
				continue
			}
			fmt.Fprintf(b, "\n**%s** requested changes in a review:\n\n%s\n", r.User.Login, body)
		}
		if len(fix.requested) > 0 {
			b.WriteString("\nThe review's comments on lines of the diff are not shown here. Read them with the tracker's `read_issue` tool, passing `reviews`.\n")
		}
	}
	if len(fix.ci) > 0 || len(fix.interrupted) > 0 || fix.repair != nil {
		b.WriteString("\n## CI failures\n")
		if fix.group {
			b.WriteString("\n" + mergeGroupEvidence + "\n")
		}
		for _, job := range fix.ci {
			fmt.Fprintf(b, "\n### %s: %s\n\n%s\n", job.Name, job.Conclusion, s.ciExcerpt(ctx, job.ID))
		}
		s.writeInterruptedJobs(ctx, b, fix.interrupted, math.MaxInt)
		if r := fix.repair; r != nil {
			fmt.Fprintf(b, "\nKindling rebased this head onto the default branch and ran the checks. The fixer's repair ended %s: %s. Its edits were discarded and the rebase was pushed as it was.\n", r.Outcome, neutralise(r.Detail))
		}
	}
	if fix.review != nil {
		b.WriteString("\n## Review findings\n")
		writeReview(b, fix.review)
	}
	if o.authorRole() == config.RoleImplementer && !fix.conflict {
		if err := s.writeOptionalConsolidations(ctx, b, o); err != nil {
			if ctx.Err() != nil {
				return err
			}
			s.log.Warn("continue fix without optional consolidations", "issue", o.issue.Number, "err", err)
		}
	}
	return nil
}

func (s *Kindling) writeInterruptedJobs(ctx context.Context, b *strings.Builder, jobs []github.Job, limit int) {
	if len(jobs) == 0 {
		return
	}
	const (
		heading      = "\n### Interrupted jobs\n"
		unreadable   = "  Failure annotations could not be read.\n"
		openingFence = "\n  ```\n  "
		closingFence = "\n  ```\n"
	)
	// Keep every job link and share the remaining space across the annotations.
	links := make([]string, len(jobs))
	remaining := limit - len(heading)
	for i, job := range jobs {
		links[i] = fmt.Sprintf("\n- [%s](%s) (%s)\n", neutralise(job.Name), job.URL, job.Conclusion)
		remaining -= len(neutralise(links[i]))
	}
	share := remaining / len(jobs)

	b.WriteString(heading)
	for i, job := range jobs {
		b.WriteString(links[i])
		if share <= 0 {
			continue
		}
		messages, err := s.gh.FailureAnnotations(ctx, job.ID)
		switch {
		case err != nil:
			if len(unreadable) <= share {
				b.WriteString(unreadable)
			}
		case len(messages) > 0:
			message := neutralise(logTail(strings.Join(messages, "\n")))
			message = strings.ReplaceAll(message, "\n", "\n  ")
			available := share - len(openingFence+closingFence)
			if limit != math.MaxInt {
				// Filing neutralises the body again, which can expand references
				// that overlapped on the first pass.
				for {
					excess := len(neutralise(message)) - available
					if excess <= 0 {
						break
					}
					prefix := len(message) - excess - len("…")
					if prefix <= 0 {
						message = ""
						break
					}
					message = truncateBytes(message, prefix)
				}
				if message == "" {
					continue
				}
			}
			b.WriteString(openingFence)
			b.WriteString(message)
			b.WriteString(closingFence)
		}
	}
}

func (s *Kindling) writeOptionalConsolidations(ctx context.Context, b *strings.Builder, o observed) error {
	followUps, err := s.architectureFollowUpsForHead(ctx, o)
	if err != nil {
		return err
	}
	consolidations := slices.DeleteFunc(followUps, func(f architectureFollowUp) bool {
		return f.instance.Decision != decisionConsolidate
	})
	if len(consolidations) == 0 {
		return nil
	}
	paths, err := s.ws.BranchChanges(ctx, s.defaultRef(), o.pr.Head.SHA, nil)
	if err != nil {
		return err
	}
	b.WriteString("\n## Optional consolidations\n\nThese do not block the pull request and are the only exception to \"Fix what is reported below and nothing else.\" Make each consolidation whose existing code fits and whose edit stays within the files this pull request already changes. Leave the others for filing at merge.\n")
	b.WriteString("\nFiles changed by this pull request:\n")
	for _, path := range paths {
		fmt.Fprintf(b, "- %q\n", path)
	}
	for _, f := range consolidations {
		fmt.Fprintf(b, "\n### %s (judged at %s)\n", f.draft.Key, shortSHA(f.head))
		writeInstances(b, []Instance{f.instance})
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
		paths, err := s.ws.GitRaw(ctx, s.ws.IssueWorktree(n), nil, "ls-files", "-z", "--", spikeReportPattern(n))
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

	// A spike with sub-issues lists them, so that its follow-ups leave their
	// work to them.
	if o.issue.SubIssues.Total > 0 {
		if err := s.writeLinkedWork(ctx, &b, n); err != nil {
			return "", nil, err
		}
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

// writeHandovers passes forward the work left by non-nit attempts since the
// last successful delivery by this author.
func writeHandovers(b *strings.Builder, l Ledger, role string) {
	start := len(l.Attempts)
	for start > 0 {
		a := l.Attempts[start-1]
		if authored(a, role) && a.Outcome == outcomeDone || a.Replan != nil && a.Purpose == purposeCeilingTriage {
			break
		}
		start--
	}

	heading := false
	for _, a := range l.Attempts[start:] {
		if !a.class().is(kindAuthor, kindReviewAttempt, kindJudge, kindMechanical, kindClosureAttempt, kindKindling) {
			continue
		}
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

func writeTriageGuidance(b *strings.Builder, o observed, role string) {
	if o.ledger.ceilingRemainder() != nil {
		return
	}
	_, decision := o.ledger.deferral(role)
	if decision != nil && decision.Triage != nil && strings.TrimSpace(decision.Triage.Guidance) != "" {
		heading := "Triage guidance"
		if decision.Role == config.RoleDiagnoser {
			heading = "Diagnosis guidance"
		}
		fmt.Fprintf(b, "\n## %s\n\n%s\n\n%s\n", heading, decision.Triage.Reason, decision.Triage.Guidance)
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
	// Only the author's result carries the drafts; the resolver's has no field
	// for them.
	if author {
		writeCompletedPrerequisites(&b, o)
		if o.review != nil && o.review.Head == o.pr.Head.SHA && o.review.Verdict != outcomeApprove {
			b.WriteString("\n## Review findings\n")
			writeReview(&b, o.review)
		}
		writeAuthorDrafts(&b, o, o.replaceNote())
		writeTriageGuidance(&b, o, o.authorRole())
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
// zero-context diff Kindling uses to cap findings on unchanged lines.
func (s *Kindling) reviewBrief(ctx context.Context, o observed, haveChanges bool) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	purpose := "implements this issue"
	if o.designReview() {
		purpose = "answers this design issue"
	}
	fmt.Fprintf(&b, `
# Task

Review pull request #%d, which %s. /work holds its head
(%s), read-only, and it has passed the repository's checks. The change against
the default branch is in /launch/diff.patch.
`, o.pr.Number, purpose, o.pr.Head.SHA)
	s.writeRisk(&b, o)
	writePlan(&b, o.plan)
	writePlanHistory(&b, o.planHistory, false)
	if err := s.writeReviewSource(ctx, &b, o, reviewDraftsNote); err != nil {
		return "", err
	}
	if len(o.judged) > 0 || o.latestJudged != nil {
		b.WriteString("\n## Architectural review\n\nThe decisions about similar or duplicate code are settled. Do not weigh duplication again.\n")
		instances := o.judged
		if o.latestJudged != nil {
			fmt.Fprintf(&b, "\n%s\n", o.latestJudged.Detail)
			instances = o.latestJudged.Instances
		}
		writeInstances(&b, instances)
	}
	if o.review == nil {
		b.WriteString("\nThis is a full review. Report every finding and leave carries null.\n")
		return b.String(), nil
	}
	fmt.Fprintf(&b, "\n## Earlier review\n\nThe review of %s recorded the findings below. This is a later round.\n", shortSHA(o.review.Head))
	if haveChanges {
		b.WriteString("/launch/changes.patch contains the `git diff -U0` from the earlier head to this head. Kindling checks the line of each finding that would block against this diff. After a rebase, the diff also includes what the default branch gained.\n")
	}
	b.WriteString("\nFor an earlier finding that still holds, set `carries` to that finding's number below. For a new finding, leave `carries` null. Kindling records a finding that would block on a line outside the available diff as a follow-up unless it carries an earlier blocking finding. Return each earlier follow-up that still applies as a finding that carries it.\n")
	writeReview(&b, o.review)
	rounds := o.reviews
	if o.risk.risky() {
		rounds = slices.DeleteFunc(slices.Clone(rounds), func(r Review) bool { return !r.Risky })
	}
	writeEarlierRounds(&b, rounds)
	return b.String(), nil
}

func (s *Kindling) checkerBrief(ctx context.Context, o observed, findings []finderFinding, haveChanges bool) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	fmt.Fprintf(&b, "\n# Task\n\nVerify the findings for pull request #%d at head %s. /work is read-only and /launch/diff.patch holds the change against the default branch.\n", o.pr.Number, o.pr.Head.SHA)
	writePlan(&b, o.plan)
	writePlanHistory(&b, o.planHistory, false)
	if err := s.writeReviewSource(ctx, &b, o, "These are the author's follow-ups that will be filed at merge. Cite the draft's key if a finding duplicates it."); err != nil {
		return "", err
	}
	if o.review != nil {
		b.WriteString("\n## Earlier review\n\nUse these numbers only to interpret `carries`.\n")
		if haveChanges {
			b.WriteString("\nThe changes since the earlier review are in /launch/changes.patch.\n")
		}
		writeReview(&b, o.review)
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
func (s *Kindling) writeReviewSource(ctx context.Context, b *strings.Builder, o observed, draftsNote string) error {
	if o.spike() {
		b.WriteString("\n## The investigation\n")
		var briefed []int
		if inv := o.ledger.author(o.pr.Head.SHA, config.RoleInvestigator); inv != nil {
			briefed = inv.Dependants
			fmt.Fprintf(b, "\nAnswer: %s\n", inv.Answer)
			for i, f := range inv.Followups {
				fmt.Fprintf(b, "\n### %d. %s (%s, %s)\n\n%s\n\nBlocks: %v. After: %v.\n", i+1, f.Title, f.Key, f.Kind, f.Body, f.Blocks, f.After)
			}
		}
		dependants, err := s.openDependants(ctx, o.issue.Number)
		if err != nil {
			return err
		}
		b.WriteString("\n## Dependants\n\n")
		if len(dependants) == 0 {
			b.WriteString("No open issue waits on this spike.\n")
		}
		for _, d := range dependants {
			title, admitted := s.render(d.User.Login, d.Title)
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
	} else if o.design() {
		drafts := o.authorDrafts()
		if len(drafts) == 0 {
			b.WriteString("\n## Drafts in force\n\nThe designer has no drafts in force. Consider whether the design requires any.\n")
		}
		writeDrafts(b, drafts, "These are the designer's drafts. They are part of the design under review.")
		s.writeOpenBlockerChains(b, drafts)
	} else {
		writeDrafts(b, o.headFollowUps, draftsNote)
	}
	return nil
}

func (s *Kindling) writeOpenBlockerChains(b *strings.Builder, drafts []draft) {
	seen := map[int]bool{}
	var blockers []int
	for _, d := range drafts {
		for _, n := range d.BlockedBy {
			if !seen[n] {
				seen[n] = true
				blockers = append(blockers, n)
			}
		}
	}
	if len(blockers) == 0 {
		return
	}

	// The published graph is immutable, so the walk and rendering need no lock.
	s.mu.Lock()
	g := s.waitGraph
	s.mu.Unlock()

	b.WriteString("\n## Open blocker chains\n\n")
	if g == nil {
		b.WriteString("No complete issue graph has been published. The review continues without chains.\n")
		return
	}
	b.WriteString("These chains come from the last complete poll. Each lists work in the order it can start and ends at the named blocker. A parent waits on its open sub-issues.\n")
	for _, n := range blockers {
		fmt.Fprintf(b, "\n### Blocker #%d\n\n", n)
		id, listed := g.listed[n]
		if !listed {
			b.WriteString("This issue was absent from the last complete poll's list of open issues. It may be closed or may have opened since that poll, so no chain is shown.\n")
			continue
		}
		chain, cycles := issues.LongestChain(id, g.edges)
		if len(cycles) > 0 {
			b.WriteString("A dependency cycle prevents a chain from being shown.\n\n")
			for _, cycle := range cycles {
				fmt.Fprintf(b, "- %s\n", renderCycle(cycle, g.nodes, "waits for").Text)
			}
			continue
		}
		for i, id := range chain {
			node := g.nodes[id]
			repo := s.gh.RepositoryOf(node)
			if strings.EqualFold(repo, s.gh.Repo) {
				repo = ""
			}
			fmt.Fprintf(b, "%d. %s#%d", i+1, repo, node.Number)
			if title, admitted := s.render(node.User.Login, node.Title); admitted {
				fmt.Fprintf(b, " %s\n", title)
			} else {
				b.WriteString(" (its text is not passed on)\n")
			}
		}
	}
}

func (s *Kindling) scoutBrief(ctx context.Context, o observed, input scoutInput, marks []gitws.Mark, haveChanges bool) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	fmt.Fprintf(&b, "\n# Task\n\nScout pull request #%d for existing code that does what its change adds. /work is the read-only head. /launch/diff.patch shows what the change adds against the merge base.\n", o.pr.Number)
	if haveChanges {
		b.WriteString("The changes since the last scout report are in /launch/changes.patch.\n")
	}
	if input.line != "" {
		fmt.Fprintf(&b, "\nSearch for what this finding identified as missing from the report.\n\n%s\n", input.line)
	}
	if len(marks) > 0 {
		b.WriteString("\n## Recorded duplications\n\n")
		for _, m := range marks {
			fmt.Fprintf(&b, "%s:%d: %s\n", m.Path, m.Line, m.Text)
		}
	}
	return b.String(), nil
}

func (s *Kindling) archBrief(ctx context.Context, o observed, marks []gitws.Mark, moreAllowed, haveChanges bool, earlierInstances []Instance) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	head := o.pr.Head.SHA
	fmt.Fprintf(&b, "\n# Task\n\nJudge the supplied architecture candidates for pull request #%d. The read-only head is %s and /launch/diff.patch shows the change against the merge base.\n", o.pr.Number, head)
	writePlan(&b, o.plan)
	for _, a := range o.ledger.Attempts {
		if a.PR == o.pr.Number && len(a.SpreadAnswers) > 0 {
			b.WriteString("\nEarlier spread judgment, including any checked author decisions. Judge only the supplied candidates.\n")
			writeSpreadAnswers(&b, a)
		}
	}
	if earlier := o.latestJudged; earlier != nil {
		fmt.Fprintf(&b, "\n## Earlier architectural judgment on %s\n\n%s\n", shortSHA(earlier.Head), earlier.Detail)
		if o.ledger.keptChange(head, earlier.Head) {
			b.WriteString("Judge the newly reported candidates. Earlier decisions at the locations below are settled.\n")
			writeInstances(&b, o.judgedOnHead)
		} else {
			if haveChanges {
				b.WriteString("/launch/changes.patch contains the `git diff -U0` from the earlier judged head to this head. After a rebase, the diff also includes what the default branch gained.\n")
				b.WriteString("For a new instance, cite in `added` the line of changes.patch where the changed responsibility lives.\n")
			}
			b.WriteString("Judge lines added since that head. Earlier decisions stand, and Kindling files applicable consolidate and issue decisions as follow-ups when the pull request merges. Omit earlier decisions that still stand, including earlier `leave` entries. If nothing added since warrants a new judgment, return `status: judged` with `instances: []`.\n")
			b.WriteString("For a repeated consolidation, its existing locations below are the surviving lines in this head. Other locations from the earlier judgment are historical.\n")
			writeInstances(&b, earlierInstances)
		}
	}
	if moreAllowed {
		b.WriteString("\nA wider search is available once on this head. Return more with a specific search instruction if you need it.\n")
	} else {
		b.WriteString("\nNo wider scout search is available. Return judged.\n")
	}

	writeRange := func(r Range) error {
		code, err := excerpt(ctx, s.ws, head, r)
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
	fmt.Fprintf(&b, "\nSearch terms: %s\n", strings.Join(o.scoutReport.Searched, ", "))
	for i, c := range o.scoutReport.Candidates {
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
				fmt.Fprintf(&b, "Callers: %s\n", locations(site.Callers))
			}
			for _, m := range marks {
				if m.Path == site.At.Path && m.Line >= site.At.Line-3 && m.Line-site.At.Line < site.At.Lines+3 {
					fmt.Fprintf(&b, "Duplication record at %s:%d: %s\n", m.Path, m.Line, m.Text)
				}
			}
		}
		if len(c.Designs) > 0 {
			fmt.Fprintf(&b, "Designs: %s\n", locations(c.Designs))
		}
	}
	return b.String(), nil
}

// repairBrief asks the agent whose result was refused for the whole result
// again.
//
// Deliberate duplication: roles/validate.go renders the same repair
// request. Share it once kindling and the agent layer use the same result validator.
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
			if f.Severity == severityFollowUp {
				fmt.Fprintf(b, "\n  Follow-up title: %s. Done when: %s", v.Title, v.DoneWhen)
			}
		} else if f.Draft != nil {
			// A review stored before the checker carried this text in the draft.
			fmt.Fprintf(b, "\n  Follow-up title: %s\n\n%s", f.Draft.Title, f.Draft.Body)
		}
		if f.Disposition == reviewpolicy.Nit {
			writeNitEdits(b, f.Edits)
		}
	}
	b.WriteString("\n")
}

func writeNitEdits(b *strings.Builder, edits []templateLineEdit) {
	if len(edits) == 0 {
		return
	}
	b.WriteString("\n\n")
	enc := json.NewEncoder(b)
	enc.SetEscapeHTML(false)
	// The edit fields are JSON strings, integers and slices written to memory.
	_ = enc.Encode(edits)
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
	var b strings.Builder
	b.WriteString(text)
	if o.replan == nil {
		b.WriteString("\n# Task\n\n/work holds the default branch, read-only. Plan the work needed to meet the issue's Done-when.\n")
		writeTriageGuidance(&b, o, config.RolePlanner)
		return b.String(), nil
	}
	if o.replan.Role == roleKindling {
		return s.stopPlanBrief(ctx, o, &b)
	}
	b.WriteString("\n# Task\n\n/work holds the default branch, read-only. Write a complete replacement plan for the issue above.\n")
	t, target := o.replan.Triage, o.replan.TriageTarget
	if completion := o.ledger.ceilingRemainder(); completion != nil {
		fmt.Fprintf(&b, "\nThe completed part #%d delivered this outcome, now out of scope: %s\nReturn this exact line in excluded_outcome and describe the delivered work as out of scope in the new plan. Plan only the rewritten issue.\n\n%s\n", completion.Replan.SplitPart, t.MovedOutcome, t.Guidance)
		return b.String(), nil
	}
	fmt.Fprintf(&b, "\n## Triage reason and guidance\n\n%s\n\n%s\n", t.Reason, t.Guidance)
	writeTriageGuidance(&b, o, config.RolePlanner)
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

// stopPlanBrief completes the brief of a plan that kindling asked for, in place
// of triage, because an issue that went to the implementer without a plan did
// not converge.
func (s *Kindling) stopPlanBrief(ctx context.Context, o observed, b *strings.Builder) (string, error) {
	target := o.replan.TriageTarget
	b.WriteString("\n# Task\n\n/work holds the default branch, read-only. Write a plan for the issue above. The issue went to an implementer without a plan and stopped before it converged, so plan with what that attempt found.\n")
	fmt.Fprintf(b, "\n## Why it stopped\n\n%s\n", neutralise(target.Stop))
	writeHandovers(b, o.ledger, o.authorRole())
	if target.PR != 0 {
		doc, err := s.store.load(o.issue.Number)
		if err != nil {
			return "", err
		}
		if review := doc.PullRequests[target.PR].latestReview(); review != nil {
			b.WriteString("\n## Latest review of the prior work\n\n")
			writeReview(b, review)
		}
		fmt.Fprintf(b, "\nPull request #%d holds the prior work and stays open; the implementer continues on it with your plan.\n", target.PR)
	}
	return b.String(), nil
}
