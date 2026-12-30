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
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/proc"
)

// Briefs carry only text written by allowed authors: the issue, their comments
// and kindling's own findings. Shared instructions come from the role file, so
// the brief is the only part that differs between attempts of a role.

func (s *Kindling) IssueText(ctx context.Context, o issue.Snapshot) (string, error) {
	comments, err := s.gh.Comments(ctx, o.Issue.Number)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	s.writeIssueText(&b, o.Issue, comments)
	writeRequirementContext(&b, o.Ledger)
	return b.String(), nil
}

func (s *Kindling) writeIssueText(b *strings.Builder, ghIssue github.Issue, comments []github.Comment) {
	fmt.Fprintf(b, "# Issue #%d: %s\n\n%s\n", ghIssue.Number, ghIssue.Title, issue.StripMarkers(ghIssue.Body))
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

func (s *Kindling) requirementBrief(o issue.Snapshot, comments []github.Comment, stop *issue.Attempt, j issue.RequirementJudgment) string {
	var b strings.Builder
	s.writeIssueText(&b, o.Issue, comments)
	writeRequirementContext(&b, o.Ledger)
	fmt.Fprintf(&b, "\n# Task\n\nJudge this requirement conflict. /work is the read-only default branch at %s.\n", j.Base)
	if j.Inputs.PR != 0 {
		fmt.Fprintf(&b, "The diff of PR #%d at %s is in /launch/diff.patch.\n", j.Inputs.PR, j.Inputs.Head)
		switch o.CI {
		case issue.CISuccess:
			b.WriteString("CI passed on that head.\n")
		case issue.CIFailure:
			b.WriteString("CI failed on that head.\n")
			for _, job := range o.CIFailed {
				fmt.Fprintf(&b, "- %s: %s\n", job.Name, job.Conclusion)
			}
		case issue.CIPending:
			b.WriteString("CI is pending on that head.\n")
		}
	}
	writeRequirementNeed(&b, *stop.Need)
	s.writeStopEvidence(&b, o)
	return b.String()
}

func writeRequirementNeed(b *strings.Builder, n issue.Need) {
	fmt.Fprintf(b, "\n**%s.** %s / %s", issue.Neutralise(n.Summary), n.Kind, n.Category)
	if n.Scope != "" {
		fmt.Fprintf(b, " / %s", n.Scope)
	}
	if n.Issue != 0 {
		fmt.Fprintf(b, " (source #%d)", n.Issue)
	}
	fmt.Fprintf(b, "\n\n**Conflict.** %s\n\n**Why the author stopped.** %s\n\n**Options and steps.** %s\n",
		issue.Neutralise(n.What), issue.Neutralise(n.Why), issue.Neutralise(n.Do))
}

func writeRequirementContext(b *strings.Builder, l issue.Ledger) {
	if a, _ := l.RequirementDirection(); a != nil && a.Reversal != nil {
		c := a.Reversal.Comment
		fmt.Fprintf(b, "\n## Maintainer direction on release\n\nThis direction supersedes the previous Requirement judge choice.\n\n**%s** wrote:\n\n%s\n",
			c.User.Login, strings.TrimSpace(c.Body))
	}
	for _, j := range l.RequirementDecisions() {
		fmt.Fprintf(b, "\n%s\n\nUse the replacement for the cited clause wherever it appears in the issue, plan or earlier findings. Check the cited requirements if the default branch advanced. Stop again if they changed. Update any contradicted design in the same change and cover the replacement in the evidence and review.\n", j.Account())
	}
	if stop := l.ReleasedRequirement(); stop != nil {
		b.WriteString("\n## Saved requirement stop\n\nThe maintainer released the hold. Recheck this saved conflict. If it still blocks the work, return it as a fresh typed need with scope. The release itself supplies no decision.\n")
		writeRequirementNeed(b, *stop.Need)
	}
}

// trusts reports whether text by login may reach a model.
func (s *Kindling) trusts(login string) bool { return slices.Contains(s.authors, login) }

// Render is what a model may read of text by login: an admitted author's text
// without kindling's markers, which identify displays and mean nothing
// to a model. A marker is stripped only after admission, so an outsider cannot
// pass text off as kindling's.
func (s *Kindling) Render(login, text string) (string, bool) {
	if !s.trusts(login) {
		return "", false
	}
	return issue.StripMarkers(text), true
}

// Deliberate duplication: controlplane/admission commentAdmitted decides the
// same question for the control plane's briefs, by account ID and with the last
// writer. Join them when kindling's briefs move to the control plane's.
//
// admitted reports whether a comment is text a person with a say wrote, not one
// of kindling's own.
func (s *Kindling) admitted(c github.Comment) bool {
	published := s.store.Published(c.ID)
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

func (s *Kindling) implementBrief(ctx context.Context, o issue.Snapshot, fix *fixInput) (string, error) {
	text, err := s.IssueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	// An issue with sub-issues lists them, so that the author leaves their work
	// to them.
	if o.Design() || o.Issue.SubIssues.Total > 0 {
		if err := s.WriteLinkedWork(ctx, &b, o.Issue.Number); err != nil {
			return "", err
		}
	}
	if o.Design() {
		s.writeOpenEpics(&b, o.Issue)
	}
	if marker := s.config().Architecture.Marker; marker != "" && !o.Design() {
		fmt.Fprintf(&b, "\nThe configured duplication marker is %q.\n", marker)
	}
	if o.ApplyingPlan() {
		b.WriteString("\n# Task\n\nImplement the replacement plan for this issue.")
		if o.PR != nil {
			fmt.Fprintf(&b, " /work holds the head of pull request #%d. Update that change to satisfy the plan.", o.PR.Number)
		} else {
			b.WriteString(" /work holds a clean checkout of the default branch.")
		}
		b.WriteString("\n")
		writeCompletedPrerequisites(&b, o)
		issue.WriteTriageGuidance(&b, o, o.AuthorRole())
		issue.WritePlan(&b, o.Plan)
		issue.WritePlanHistory(&b, o.PlanHistory, true)
		issue.WriteHandovers(&b, o.Ledger, o.AuthorRole())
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
	issue.WriteTriageGuidance(&b, o, o.AuthorRole())
	if o.Plan != nil {
		b.WriteString("\nFollow the plan below. The review holds the change to its scope and decisions, and accepts a corrected detail or choice of package that you explain.\n")
	}
	issue.WritePlan(&b, o.Plan)
	issue.WritePlanHistory(&b, o.PlanHistory, true)
	if fix != nil {
		writeAuthorDrafts(&b, o, replaceNote(o))
	}
	issue.WriteHandovers(&b, o.Ledger, o.AuthorRole())
	return b.String(), nil
}

func (s *Kindling) writeOpenEpics(b *strings.Builder, ghIssue github.Issue) {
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
	parent := s.gh.ParentOf(ghIssue)
	var parentTitle string
	// Resync records the admitted epics in issue-number order.
	for _, epic := range epics {
		title := issue.StripMarkers(epic.Title)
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

func writeCompletedPrerequisites(b *strings.Builder, o issue.Snapshot) {
	for _, p := range o.Prerequisites {
		if p.InHead {
			fmt.Fprintf(b, "\n#%d closed; its merged change (%s) is in /work. Read it before answering.\n", p.Issue, p.Commit)
		}
	}
}

func (s *Kindling) writeFix(ctx context.Context, b *strings.Builder, o issue.Snapshot, fix *fixInput) error {
	comments, err := s.gh.Comments(ctx, o.PR.Number)
	if err != nil {
		return err
	}
	s.writePRComments(b, comments)
	fmt.Fprintf(b, "\n# Task\n\n/work holds the head of pull request #%d for this issue. Fix what is reported below and nothing else. Your summary and commit message replace the earlier ones, so they still describe the pull request's whole change, not only this fix.\n", o.PR.Number)
	if o.Ledger.RebasedTo(fix.head) {
		b.WriteString("\nThis head is the pull request rebased onto the default branch, so a failure may come from how the change combines with work merged since it was written. Keep that work intact.\n")
	}
	if fix.asked {
		b.WriteString("\nThe maintainer read the pull request and asked for changes, in a comment on the pull request above or in a review. Make them.\n")
		for _, r := range fix.requested {
			body, admitted := s.Render(r.User.Login, r.Body)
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
			fmt.Fprintf(b, "\nKindling rebased this head onto the default branch and ran the checks. The fixer's repair ended %s: %s. Its edits were discarded and the rebase was pushed as it was.\n", r.Outcome, issue.Neutralise(r.Detail))
		}
	}
	if fix.review != nil {
		b.WriteString("\n## Review findings\n")
		issue.WriteReview(b, fix.review)
	}
	if o.AuthorRole() == config.RoleImplementer && !fix.conflict {
		if err := s.writeOptionalConsolidations(ctx, b, o); err != nil {
			if ctx.Err() != nil {
				return err
			}
			s.log.Warn("continue fix without optional consolidations", "issue", o.Issue.Number, "err", err)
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
		links[i] = fmt.Sprintf("\n- [%s](%s) (%s)\n", issue.Neutralise(job.Name), job.URL, job.Conclusion)
		remaining -= len(issue.Neutralise(links[i]))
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
			message := issue.Neutralise(logTail(strings.Join(messages, "\n")))
			message = strings.ReplaceAll(message, "\n", "\n  ")
			available := share - len(openingFence+closingFence)
			if limit != math.MaxInt {
				// Filing neutralises the body again, which can expand references
				// that overlapped on the first pass.
				for {
					excess := len(issue.Neutralise(message)) - available
					if excess <= 0 {
						break
					}
					prefix := len(message) - excess - len("…")
					if prefix <= 0 {
						message = ""
						break
					}
					message = issue.TruncateBytes(message, prefix)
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

func (s *Kindling) writeOptionalConsolidations(ctx context.Context, b *strings.Builder, o issue.Snapshot) error {
	followUps, err := s.architectureFollowUpsForHead(ctx, o)
	if err != nil {
		return err
	}
	consolidations := slices.DeleteFunc(followUps, func(f architectureFollowUp) bool {
		return f.instance.Decision != issue.DecisionConsolidate
	})
	if len(consolidations) == 0 {
		return nil
	}
	paths, err := s.ws.BranchChanges(ctx, s.defaultRef(), o.PR.Head.SHA, nil)
	if err != nil {
		return err
	}
	b.WriteString("\n## Optional consolidations\n\nThese do not block the pull request and are the only exception to \"Fix what is reported below and nothing else.\" Make each consolidation whose existing code fits and whose edit stays within the files this pull request already changes. Leave the others for filing at merge.\n")
	b.WriteString("\nFiles changed by this pull request:\n")
	for _, path := range paths {
		fmt.Fprintf(b, "- %q\n", path)
	}
	for _, f := range consolidations {
		fmt.Fprintf(b, "\n### %s (judged at %s)\n", f.draft.Key, issue.ShortSHA(f.head))
		issue.WriteInstances(b, []issue.Instance{f.instance})
	}
	return nil
}

func (s *Kindling) investigateBrief(ctx context.Context, o issue.Snapshot, fix *fixInput, profile string) (string, []int, error) {
	text, err := s.IssueText(ctx, o)
	if err != nil {
		return "", nil, err
	}
	var b strings.Builder
	b.WriteString(text)
	n := o.Issue.Number
	if fix == nil {
		fmt.Fprintf(&b, "\n# Task\n\nInvestigate the question this spike asks. /work is a clean checkout of the default branch. Write the report as exactly one file `docs/spikes/%d-<slug>.md`.\n", n)
		paths, err := s.ws.GitRaw(ctx, s.ws.IssueWorktree(n), nil, "ls-files", "-z", "--", author.SpikeReportPattern(n))
		if err != nil {
			return "", nil, err
		}
		for _, path := range strings.FieldsFunc(paths, func(r rune) bool { return r == 0 }) {
			fmt.Fprintf(&b, "The checkout already has `%s`. Amend it.\n", path)
		}
	} else if fix.conflict {
		writeConflict(&b, o.PR.Number, fix.conflicted)
	} else if err := s.writeFix(ctx, &b, o, fix); err != nil {
		return "", nil, err
	}

	// A spike with sub-issues lists them, so that its follow-ups leave their
	// work to them.
	if o.Issue.SubIssues.Total > 0 {
		if err := s.WriteLinkedWork(ctx, &b, n); err != nil {
			return "", nil, err
		}
	}

	dependants, err := s.OpenDependants(ctx, n)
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
		title, admitted := s.Render(d.User.Login, d.Title)
		if !admitted {
			fmt.Fprintf(&b, "- #%d (its text is not passed on)\n", d.Number)
			continue
		}
		body, _ := s.Render(d.User.Login, d.Body)
		paragraph, _, _ := strings.Cut(strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n")), "\n\n")
		runes := []rune(paragraph)
		fmt.Fprintf(&b, "- #%d %s\n\n  %s\n", d.Number, title, string(runes[:min(len(runes), 600)]))
	}
	b.WriteString("\n## Follow-ups\n\nReturn at most five. The blocks field may name only the dependants above.\n")
	if o.Spawned {
		b.WriteString("This spike was filed by kindling, so a follow-up may be a task or a design issue, not a spike.\n")
	} else {
		b.WriteString("A follow-up may be a task, a design issue or a spike.\n")
	}
	if fix != nil {
		fmt.Fprintln(&b, author.SpikeFollowupInstruction)
		if prior := o.Ledger.Author(o.PR.Head.SHA, config.RoleInvestigator); prior != nil {
			followups, err := json.MarshalIndent(prior.Followups, "", "  ")
			if err != nil {
				return "", nil, err
			}
			fmt.Fprintf(&b, "\n## Follow-ups in force\n\n```json\n%s\n```\n\nYour result's follow-ups replace these whole. Keep a key unchanged for a follow-up that still applies.\n", followups)
		}
	}

	b.WriteString("\n## Sandbox\n\n")
	p, _ := s.config().Profile(profile)
	access, err := s.attempts.InvestigatorAccess(p.Harness)
	if err != nil {
		return "", nil, err
	}
	if scratch := s.config().Scratch.Repo; scratch != "" {
		fmt.Fprintf(&b, "Scratch repository: %s.\n", scratch)
	} else {
		b.WriteString("No scratch repository is set up.\n")
	}
	for _, name := range slices.Sorted(maps.Keys(access.Executables)) {
		fmt.Fprintf(&b, "- Headless executable for %s: `%s`\n", name, access.Executables[name])
	}
	for _, mount := range access.Mounts {
		fmt.Fprintf(&b, "- Read-only: `%s`\n", mount.Sandbox)
	}
	issue.WriteHandovers(&b, o.Ledger, o.AuthorRole())
	return b.String(), numbers, nil
}

func (s *Kindling) conflictBrief(ctx context.Context, o issue.Snapshot, conflicted []string, author bool) (string, error) {
	text, err := s.IssueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	writeConflict(&b, o.PR.Number, conflicted)
	// Only the author's result carries the drafts; the resolver's has no field
	// for them.
	if author {
		writeCompletedPrerequisites(&b, o)
		if o.Review != nil && o.Review.Head == o.PR.Head.SHA && o.Review.Verdict != issue.OutcomeApprove {
			b.WriteString("\n## Review findings\n")
			issue.WriteReview(&b, o.Review)
		}
		writeAuthorDrafts(&b, o, replaceNote(o))
		issue.WriteTriageGuidance(&b, o, o.AuthorRole())
	}
	issue.WriteHandovers(&b, o.Ledger, o.AuthorRole())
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
	return "```\n" + proc.LastLines(log, 60) + "\n```"
}

func (s *Kindling) WriteOpenBlockerChains(b *strings.Builder, drafts []issue.Draft) {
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
			if title, admitted := s.Render(node.User.Login, node.Title); admitted {
				fmt.Fprintf(b, " %s\n", title)
			} else {
				b.WriteString(" (its text is not passed on)\n")
			}
		}
	}
}

// rebaseFixBrief asks the fixer to make a rebased PR pass the checks again.
func (s *Kindling) rebaseFixBrief(ctx context.Context, o issue.Snapshot, clean bool, report string) (string, error) {
	text, err := s.IssueText(ctx, o)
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
`, o.PR.Number, how, report)
	// A design's drafts are its designer's, so the fixer returns none for it.
	if !o.Design() {
		issue.WriteDrafts(&b, o.FollowUps, addDraftsNote)
	}
	return b.String(), nil
}

// CheckFixBrief asks the fixer to make a change that fails the checks pass
// them, without changing what it says.
func (s *Kindling) CheckFixBrief(ctx context.Context, o issue.Snapshot, failure string) (string, error) {
	text, err := s.IssueText(ctx, o)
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

// WriteStop writes the need from the stop being triaged, looking past a trailing
// spent diagnosis and any triage decisions and refusals. It also writes handovers,
// the last check report and review, the plan, the history and the open pull request.
func (s *Kindling) WriteStop(b *strings.Builder, o issue.Snapshot) {
	var need *issue.Need
	if last := o.Ledger.WithoutSpentDiagnosis().BeforeTriage().Last(); last != nil && last.Outcome == issue.OutcomeStopped && last.Need != nil {
		need = last.Need
	} else if last != nil && last.Requirement != nil {
		need = last.Need
		if stop := o.Ledger.RequirementAuthor(last.Requirement.Stop); stop != nil {
			writeRequirementNeed(b, *stop.Need)
		}
	} else if stop := o.ReleasedPrerequisite(); stop != nil && len(o.NamedOpen) > 0 {
		// The release starts the history below, so the need is shown here.
		need = stop.Need
		fmt.Fprintf(b, "\nThe maintainer released the hold while %s, which the need below names, remained open.\n", issueRefs(o.NamedOpen))
	}
	if need != nil {
		fmt.Fprintf(b, "\n**Need.** %s\n\n%s\n\n%s\n", issue.Neutralise(need.Kind), issue.Neutralise(need.What), issue.Neutralise(need.Why))
		if need.Kind == issue.NeedSplit {
			fmt.Fprintf(b, "\n**Remains.** %s\n", issue.Neutralise(need.State))
		}
	}
	s.writeStopEvidence(b, o)
}

func (s *Kindling) writeStopEvidence(b *strings.Builder, o issue.Snapshot) {
	issue.WriteHandovers(b, o.Ledger, o.AuthorRole())
	if report := s.lastCheckReport(o); report != "" {
		fmt.Fprintf(b, "\n## Last check report\n\n%s\n", issue.Neutralise(report))
	}
	if o.LatestReview != nil {
		b.WriteString("\n## Latest review\n\n")
		issue.WriteReview(b, o.LatestReview)
	}
	if o.ReadablePlan() {
		issue.WritePlan(b, o.Plan)
	}
	b.WriteString("\n## History\n\n")
	for _, a := range o.Ledger.SinceRelease() {
		fmt.Fprintf(b, "- %s %s `%s` %s: %s\n", a.Started.UTC().Format("2006-01-02 15:04 UTC"),
			a.Role, a.Profile, a.Outcome, issue.OneLine(issue.Neutralise(a.Detail), 160))
	}
	if o.PR != nil && o.PR.State == "open" {
		fmt.Fprintf(b, "\nOpen pull request #%d at %s.\n", o.PR.Number, o.PR.Head.SHA)
	} else {
		b.WriteString("\nThere is no open pull request.\n")
	}
}

func (s *Kindling) WriteOpenIssues(ctx context.Context, b *strings.Builder, except int) error {
	open, err := s.gh.OpenIssues(ctx, nil)
	if err != nil {
		return err
	}
	b.WriteString("\n## Other open issues\n\n")
	for _, i := range open {
		if i.Number != except && s.trusts(i.User.Login) {
			fmt.Fprintf(b, "- #%d: %s\n", i.Number, i.Title)
		}
	}
	return nil
}
