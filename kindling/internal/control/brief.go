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
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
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
	b := brief.New("")
	s.WriteIssueText(b, o.Issue, comments)
	b.RequirementContext(o.Ledger)
	return b.Preamble(), nil
}

// WriteIssueText adds the issue and its admitted comments ahead of b's task.
func (s *Kindling) WriteIssueText(b *brief.Brief, ghIssue github.Issue, comments []github.Comment) {
	b.Issue("# Issue #%d: %s\n\n%s", ghIssue.Number, ghIssue.Title, issue.StripMarkers(ghIssue.Body))
	s.writeComments(b, "Comments", comments)
}

// writeComments adds what admitted authors said, with the issue.
func (s *Kindling) writeComments(b *brief.Brief, title string, comments []github.Comment) {
	header := false
	for _, c := range comments {
		if !s.admitted(c) {
			continue
		}
		if !header {
			b.Issue("## %s", title)
			header = true
		}
		b.Issue("**%s** wrote:\n\n%s", c.User.Login, strings.TrimSpace(c.Body))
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

func (s *Kindling) ImplementBrief(ctx context.Context, o issue.Snapshot, fix *issue.Fix) (string, error) {
	text, err := s.IssueText(ctx, o)
	if err != nil {
		return "", err
	}
	b := brief.New(text)
	// An issue with sub-issues lists them, so that the author leaves their work
	// to them.
	if o.Design() || o.Issue.SubIssues.Total > 0 {
		if err := s.WriteLinkedWork(ctx, b, o.Issue.Number); err != nil {
			return "", err
		}
	}
	if o.Design() {
		s.writeOpenEpics(b, o.Issue)
	}
	switch {
	case o.ApplyingPlan() && o.PR != nil:
		b.Task("Implement the replacement plan for this issue. /work holds the head of pull request #%d. Update that change to satisfy the plan.", o.PR.Number)
	case o.ApplyingPlan():
		b.Task("Implement the replacement plan for this issue. /work holds a clean checkout of the default branch.")
	case fix == nil:
		b.Task("Implement this issue in /work, which is a clean checkout of the default branch.")
	default:
		if err := s.writeFix(ctx, b, o, fix); err != nil {
			return "", err
		}
	}
	if marker := s.config().Architecture.Marker; marker != "" && !o.Design() {
		b.Task("The configured duplication marker is %q.", marker)
	}
	if o.ApplyingPlan() || fix != nil {
		b.CompletedPrerequisites(o)
	}
	b.TriageGuidance(o, o.AuthorRole())
	if o.Plan != nil && !o.ApplyingPlan() {
		b.Task("Follow the plan below. The review holds the change to its scope and decisions, and accepts a corrected detail or choice of package that you explain.")
	}
	b.Plan(o.Plan)
	b.PlanHistory(o.PlanHistory, true)
	if fix != nil && !o.ApplyingPlan() {
		b.AuthorDrafts(o)
	}
	b.Handovers(o.Ledger, o.AuthorRole())
	text, _ = b.Turn()
	return text, nil
}

func (s *Kindling) writeOpenEpics(b *brief.Brief, ghIssue github.Issue) {
	s.mu.Lock()
	epics := slices.Clone(s.epics)
	epicsRead := s.epicsRead
	s.mu.Unlock()

	b.Section("Open epics")
	if !epicsRead {
		b.Text("The open epics are unknown because Kindling has yet to complete its first epic read since startup. Open epics may already exist. Search the tracker for an open epic before drafting a new one.")
	} else if len(epics) == 0 {
		b.Text("There are no open epics.")
	}
	parent := s.gh.ParentOf(ghIssue)
	var parentTitle string
	var lines []string
	// Resync records the admitted epics in issue-number order.
	for _, epic := range epics {
		title := issue.StripMarkers(epic.Title)
		level := "top level"
		if epic.Parent != 0 {
			level = fmt.Sprintf("parent epic #%d", epic.Parent)
		}
		lines = append(lines, fmt.Sprintf("#%d %s: %s, %d direct children (open and closed)", epic.Number, title, level, epic.Children))
		if epic.Number == parent {
			parentTitle = title
		}
	}
	b.List(lines)
	if parent == 0 {
		b.Text("This issue has no parent.")
		return
	}
	line := fmt.Sprintf("This issue's parent is #%d", parent)
	if parentTitle != "" {
		line += " " + parentTitle
	}
	b.Text("%s.", line)
}

func (s *Kindling) writeFix(ctx context.Context, b *brief.Brief, o issue.Snapshot, fix *issue.Fix) error {
	comments, err := s.gh.Comments(ctx, o.PR.Number)
	if err != nil {
		return err
	}
	// The maintainer asks for changes by comment. The comments go with the
	// issue's, above the task that refers to them.
	s.writeComments(b, "Comments on the pull request", comments)
	b.Task("/work holds the head of pull request #%d for this issue. Fix what is reported below and nothing else. Your summary and commit message replace the earlier ones, so they still describe the pull request's whole change, not only this fix.", o.PR.Number)
	if o.Ledger.RebasedTo(fix.Head) {
		b.Task("This head is the pull request rebased onto the default branch, so a failure may come from how the change combines with work merged since it was written. Keep that work intact.")
	}
	if fix.Asked {
		b.Task("The maintainer read the pull request and asked for changes, in a comment on the pull request above or in a review. Make them.")
		for _, r := range fix.Requested {
			body, admitted := s.Render(r.User.Login, r.Body)
			if !admitted || body == "" {
				continue
			}
			b.Task("**%s** requested changes in a review:\n\n%s", r.User.Login, body)
		}
		if len(fix.Requested) > 0 {
			b.Task("The review's comments on lines of the diff are not shown here. Read them with the tracker's `read_issue` tool, passing `reviews`.")
		}
	}
	if len(fix.CI) > 0 || len(fix.Interrupted) > 0 || fix.Repair != nil {
		b.Section("CI failures")
		if fix.Group {
			b.Text("%s", issue.MergeGroupEvidence)
		}
		for _, job := range fix.CI {
			b.Subsection("%s: %s", job.Name, job.Conclusion)
			b.Text("%s", s.CIExcerpt(ctx, job.ID))
		}
		var interrupted strings.Builder
		s.WriteInterruptedJobs(ctx, &interrupted, fix.Interrupted, math.MaxInt)
		b.Text("%s", interrupted.String())
		if r := fix.Repair; r != nil {
			b.Text("Kindling rebased this head onto the default branch and ran the checks. The fixer's repair ended %s: %s. Its edits were discarded and the rebase was pushed as it was.", r.Outcome, issue.Neutralise(r.Detail))
		}
	}
	if fix.Review != nil {
		b.Section("Review findings")
		b.Review(fix.Review)
	}
	if o.AuthorRole() == config.RoleImplementer && !fix.Conflict {
		if err := s.writeOptionalConsolidations(ctx, b, o); err != nil {
			if ctx.Err() != nil {
				return err
			}
			s.log.Warn("continue fix without optional consolidations", "issue", o.Issue.Number, "err", err)
		}
	}
	return nil
}

func (s *Kindling) WriteInterruptedJobs(ctx context.Context, b *strings.Builder, jobs []github.Job, limit int) {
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
			message := issue.Neutralise(issue.LogTail(strings.Join(messages, "\n")))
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

func (s *Kindling) writeOptionalConsolidations(ctx context.Context, b *brief.Brief, o issue.Snapshot) error {
	followUps, err := s.architectureFollowUpsForHead(ctx, o)
	if err != nil {
		return err
	}
	consolidations := slices.DeleteFunc(followUps, func(f architectureFollowUp) bool {
		return f.instance.Decision != ledger.DecisionConsolidate
	})
	if len(consolidations) == 0 {
		return nil
	}
	paths, err := s.ws.BranchChanges(ctx, s.defaultRef(), o.PR.Head.SHA, nil)
	if err != nil {
		return err
	}
	b.Section("Optional consolidations")
	b.Text("These do not block the pull request and are the only exception to \"Fix what is reported below and nothing else.\" Make each consolidation whose existing code fits and whose edit stays within the files this pull request already changes. Leave the others for filing at merge.")
	b.Text("Files changed by this pull request:")
	var changed []string
	for _, path := range paths {
		changed = append(changed, fmt.Sprintf("%q", path))
	}
	b.List(changed)
	for _, f := range consolidations {
		b.Subsection("%s (judged at %s)", f.draft.Key, issue.ShortSHA(f.head))
		b.Instances([]ledger.Instance{f.instance})
	}
	return nil
}

func (s *Kindling) InvestigateBrief(ctx context.Context, o issue.Snapshot, fix *issue.Fix, profile string) (string, []int, error) {
	text, err := s.IssueText(ctx, o)
	if err != nil {
		return "", nil, err
	}
	b := brief.New(text)
	n := o.Issue.Number
	if fix == nil {
		b.Task("Investigate the question this spike asks. /work is a clean checkout of the default branch. Write the report as exactly one file `docs/spikes/%d-<slug>.md`.", n)
		paths, err := s.ws.GitRaw(ctx, s.ws.IssueWorktree(n), nil, "ls-files", "-z", "--", author.SpikeReportPattern(n))
		if err != nil {
			return "", nil, err
		}
		for _, path := range strings.FieldsFunc(paths, func(r rune) bool { return r == 0 }) {
			b.Task("The checkout already has `%s`. Amend it.", path)
		}
	} else if fix.Conflict {
		b.Conflict(o.PR.Number, fix.Conflicted)
	} else if err := s.writeFix(ctx, b, o, fix); err != nil {
		return "", nil, err
	}

	// A spike with sub-issues lists them, so that its follow-ups leave their
	// work to them.
	if o.Issue.SubIssues.Total > 0 {
		if err := s.WriteLinkedWork(ctx, b, n); err != nil {
			return "", nil, err
		}
	}

	dependants, err := s.gh.OpenDependants(ctx, n)
	if err != nil {
		return "", nil, err
	}
	var numbers []int
	b.Section("Dependants")
	if len(dependants) == 0 {
		b.Text("No open issue waits on this spike.")
	}
	for _, d := range dependants {
		numbers = append(numbers, d.Number)
		title, admitted := s.Render(d.User.Login, d.Title)
		if !admitted {
			b.Text("- #%d (its text is not passed on)", d.Number)
			continue
		}
		body, _ := s.Render(d.User.Login, d.Body)
		paragraph, _, _ := strings.Cut(strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n")), "\n\n")
		runes := []rune(paragraph)
		b.Text("- #%d %s\n\n  %s", d.Number, title, string(runes[:min(len(runes), 600)]))
	}
	b.Section("Follow-ups")
	b.Text("Return at most five. The blocks field may name only the dependants above.")
	if o.Spawned {
		b.Text("This spike was filed by kindling, so a follow-up may be a task or a design issue, not a spike.")
	} else {
		b.Text("A follow-up may be a task, a design issue or a spike.")
	}
	if fix != nil {
		b.Text("%s", author.SpikeFollowupInstruction)
		if prior := o.Ledger.Author(o.PR.Head.SHA, config.RoleInvestigator); prior != nil {
			followups, err := json.MarshalIndent(prior.Followups, "", "  ")
			if err != nil {
				return "", nil, err
			}
			b.Section("Follow-ups in force")
			b.Text("```json\n%s\n```", followups)
			b.Text("Your result's follow-ups replace these whole. Keep a key unchanged for a follow-up that still applies.")
		}
	}

	b.Section("Sandbox")
	p, _ := s.config().Profile(profile)
	access, err := s.attempts.InvestigatorAccess(p.Harness)
	if err != nil {
		return "", nil, err
	}
	if scratch := s.config().Scratch.Repo; scratch != "" {
		b.Text("Scratch repository: %s.", scratch)
	} else {
		b.Text("No scratch repository is set up.")
	}
	var reachable []string
	for _, name := range slices.Sorted(maps.Keys(access.Executables)) {
		reachable = append(reachable, fmt.Sprintf("Headless executable for %s: `%s`", name, access.Executables[name]))
	}
	for _, mount := range access.Mounts {
		reachable = append(reachable, fmt.Sprintf("Read-only: `%s`", mount.Sandbox))
	}
	b.List(reachable)
	b.Handovers(o.Ledger, o.AuthorRole())
	text, _ = b.Turn()
	return text, numbers, nil
}

// CIExcerpt returns the end of a failed Actions job's log.
func (s *Kindling) CIExcerpt(ctx context.Context, id int64) string {
	log, err := s.gh.JobLog(ctx, id)
	if err != nil {
		s.log.Warn("read job log", "job", id, "err", err)
		return "(the job's log could not be read)"
	}
	return "```\n" + proc.LastLines(log, 60) + "\n```"
}

func (s *Kindling) WriteOpenBlockerChains(b *brief.Brief, drafts []issue.Draft) {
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

	b.Section("Open blocker chains")
	if g == nil {
		b.Text("No complete issue graph has been published. The review continues without chains.")
		return
	}
	b.Text("These chains come from the last complete poll. Each lists work in the order it can start and ends at the named blocker. A parent waits on its open sub-issues.")
	for _, n := range blockers {
		b.Subsection("Blocker #%d", n)
		id, listed := g.listed[n]
		if !listed {
			b.Text("This issue was absent from the last complete poll's list of open issues. It may be closed or may have opened since that poll, so no chain is shown.")
			continue
		}
		chain, cycles := issues.LongestChain(id, g.edges)
		if len(cycles) > 0 {
			b.Text("A dependency cycle prevents a chain from being shown.")
			var shown []string
			for _, cycle := range cycles {
				shown = append(shown, renderCycle(cycle, g.nodes, "waits for").Text)
			}
			b.List(shown)
			continue
		}
		var lines []string
		for i, id := range chain {
			node := g.nodes[id]
			repo := s.gh.RepositoryOf(node)
			if strings.EqualFold(repo, s.gh.Repo) {
				repo = ""
			}
			line := fmt.Sprintf("%d. %s#%d", i+1, repo, node.Number)
			if title, admitted := s.Render(node.User.Login, node.Title); admitted {
				line += " " + title
			} else {
				line += " (its text is not passed on)"
			}
			lines = append(lines, line)
		}
		b.Text("%s", strings.Join(lines, "\n"))
	}
}

// CheckFixBrief asks the fixer to make a change that fails the checks pass
// them, without changing what it says.
func (s *Kindling) CheckFixBrief(ctx context.Context, o issue.Snapshot, failure string) (string, error) {
	text, err := s.IssueText(ctx, o)
	if err != nil {
		return "", err
	}
	b := brief.New(text)
	b.Task("/work holds the change that resolves this issue, and it fails the checks:")
	b.Task("%s", failure)
	b.Task("Make the smallest change that makes the checks pass, such as repairing a\nbroken link or a malformed table. Keep what the change decides and says.")
	text, _ = b.Turn()
	return text, nil
}

// WriteStop writes the need from the stop being triaged, looking past a trailing
// spent diagnosis and any triage decisions and refusals. It also writes handovers,
// the last check report and review, the plan, the history and the open pull request.
func (s *Kindling) WriteStop(b *brief.Brief, o issue.Snapshot) {
	var need *ledger.Need
	if last := o.Ledger.WithoutSpentDiagnosis().BeforeTriage().Last(); last != nil && last.Outcome == ledger.OutcomeStopped && last.Need != nil {
		need = last.Need
	} else if last != nil && last.Requirement != nil {
		need = last.Need
		if stop := o.Ledger.RequirementAuthor(last.Requirement.Stop); stop != nil {
			b.RequirementNeed(*stop.Need)
		}
	} else if stop := o.ReleasedPrerequisite(); stop != nil && len(o.NamedOpen) > 0 {
		// The release starts the history below, so the need is shown here.
		need = stop.Need
		b.Text("The maintainer released the hold while %s, which the need below names, remained open.", issueRefs(o.NamedOpen))
	}
	if need != nil {
		b.Text("**Need.** %s\n\n%s\n\n%s", issue.Neutralise(need.Kind), issue.Neutralise(need.What), issue.Neutralise(need.Why))
		if need.Kind == ledger.NeedSplit {
			b.Text("**Remains.** %s", issue.Neutralise(need.State))
		}
	}
	s.WriteStopEvidence(b, o)
}

func (s *Kindling) WriteStopEvidence(b *brief.Brief, o issue.Snapshot) {
	b.Handovers(o.Ledger, o.AuthorRole())
	if report := s.lastCheckReport(o); report != "" {
		b.Section("Last check report")
		b.Text("%s", issue.Neutralise(report))
	}
	if o.LatestReview != nil {
		b.Section("Latest review")
		b.Review(o.LatestReview)
	}
	if o.ReadablePlan() {
		b.Plan(o.Plan)
	}
	b.Section("History")
	var history []string
	for _, a := range o.Ledger.SinceRelease() {
		history = append(history, fmt.Sprintf("%s %s `%s` %s: %s", a.Started.UTC().Format("2006-01-02 15:04 UTC"),
			a.Role, a.Profile, a.Outcome, ledger.OneLine(issue.Neutralise(a.Detail), 160)))
	}
	b.List(history)
	if o.PR != nil && o.PR.State == "open" {
		b.Text("Open pull request #%d at %s.", o.PR.Number, o.PR.Head.SHA)
	} else {
		b.Text("There is no open pull request.")
	}
}

func (s *Kindling) WriteOpenIssues(ctx context.Context, b *brief.Brief, except int) error {
	open, err := s.gh.OpenIssues(ctx, nil)
	if err != nil {
		return err
	}
	b.Section("Other open issues")
	var others []string
	for _, i := range open {
		if i.Number != except && s.trusts(i.User.Login) {
			others = append(others, fmt.Sprintf("#%d: %s", i.Number, i.Title))
		}
	}
	b.List(others)
	return nil
}
