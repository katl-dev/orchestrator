package author

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/intake"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Briefs writes what the roles that change code are asked: to implement, to
// investigate, to fix and to make failing checks pass.
type Briefs struct {
	Config func() *config.Config
	Log    *slog.Logger
	Facts  interface {
		IssueText(ctx context.Context, o issue.Snapshot) (string, error)
		WriteComments(b *brief.Brief, title string, comments []github.Comment)
		WriteLinkedWork(ctx context.Context, b *brief.Brief, n int) error
		WriteInterruptedJobs(ctx context.Context, b *strings.Builder, jobs []github.Job, limit int)
		CIExcerpt(ctx context.Context, id int64) string
		Render(login, text string) (string, bool)
	}
	GitHub interface {
		Comments(ctx context.Context, n int) ([]github.Comment, error)
		OpenDependants(ctx context.Context, n int) ([]github.Issue, error)
		ParentOf(i github.Issue) int
	}
	Git interface {
		IssueWorktree(n int) string
		GitRaw(ctx context.Context, dir string, stdin []byte, args ...string) (string, error)
	}
	// Epics returns the open epics in number order, and false until they have
	// been read once.
	Epics   func() ([]intake.EpicState, bool)
	Sandbox interface {
		InvestigatorAccess(harness string) (attempt.Access, error)
	}
	Consolidation interface {
		WriteOptional(ctx context.Context, b *brief.Brief, o issue.Snapshot) error
	}
}

func (a *Briefs) ImplementBrief(ctx context.Context, o issue.Snapshot, fix *issue.Fix) (string, error) {
	text, err := a.Facts.IssueText(ctx, o)
	if err != nil {
		return "", err
	}
	b := brief.New(text)
	// An issue with sub-issues lists them, so that the author leaves their work
	// to them.
	if o.Design() || o.Issue.SubIssues.Total > 0 {
		if err := a.Facts.WriteLinkedWork(ctx, b, o.Issue.Number); err != nil {
			return "", err
		}
	}
	if o.Design() {
		a.writeOpenEpics(b, o.Issue)
	}
	switch {
	case o.ApplyingPlan() && o.PR != nil:
		b.Task("Implement the replacement plan for this issue. /work holds the head of pull request #%d. Update that change to satisfy the plan.", o.PR.Number)
	case o.ApplyingPlan():
		b.Task("Implement the replacement plan for this issue. /work holds a clean checkout of the default branch.")
	case fix == nil:
		b.Task("Implement this issue in /work, which is a clean checkout of the default branch.")
	default:
		if err := a.writeFix(ctx, b, o, fix); err != nil {
			return "", err
		}
	}
	if marker := a.Config().Architecture.Marker; marker != "" && !o.Design() {
		b.Task("Comments that begin %q record old copies. Use them as search leads for the decision owner.", marker)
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
	if o.PR != nil && (fix != nil || o.ApplyingPlan()) {
		b.Ownership(o.Ledger.Ownership(o.PR.Head.SHA))
	}
	if fix != nil && !o.ApplyingPlan() {
		b.AuthorDrafts(o)
	}
	b.Handovers(o.Ledger, o.AuthorRole())
	text, _ = b.Turn()
	return text, nil
}

func (a *Briefs) writeOpenEpics(b *brief.Brief, ghIssue github.Issue) {
	epics, epicsRead := a.Epics()

	b.Section("Open epics")
	if !epicsRead {
		b.Text("The open epics are unknown because Kindling has yet to complete its first epic read since startup. Open epics may already exist. Search the tracker for an open epic before drafting a new one.")
	} else if len(epics) == 0 {
		b.Text("There are no open epics.")
	}
	parent := a.GitHub.ParentOf(ghIssue)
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

func (a *Briefs) writeFix(ctx context.Context, b *brief.Brief, o issue.Snapshot, fix *issue.Fix) error {
	comments, err := a.GitHub.Comments(ctx, o.PR.Number)
	if err != nil {
		return err
	}
	// The maintainer asks for changes by comment. The comments go with the
	// issue's, above the task that refers to them.
	a.Facts.WriteComments(b, "Comments on the pull request", comments)
	b.Task("/work holds the head of pull request #%d for this issue. Fix what is reported below and nothing else. Your summary and commit message replace the earlier ones, so they still describe the pull request's whole change, not only this fix.", o.PR.Number)
	if o.Ledger.RebasedTo(fix.Head) {
		b.Task("This head is the pull request rebased onto the default branch, so a failure may come from how the change combines with work merged since it was written. Keep that work intact.")
	}
	if fix.Asked {
		b.Task("The maintainer read the pull request and asked for changes, in a comment on the pull request above or in a review. Make them.")
		for _, r := range fix.Requested {
			body, admitted := a.Facts.Render(r.User.Login, r.Body)
			if !admitted || body == "" {
				continue
			}
			b.Task("**%s** requested changes in a review:\n\n%s", r.User.Login, body)
		}
		if len(fix.Requested) > 0 {
			b.Task("The review's comments on lines of the diff are not shown here. Read them with the tracker's `read_issue` tool, passing `reviews`.")
		}
	}
	carried := slices.DeleteFunc(o.Ledger.CarriedGroupFailures(fix.Head, o.RealGroupFailures), func(job github.Job) bool {
		return slices.ContainsFunc(fix.CI, func(current github.Job) bool { return current.Name == job.Name })
	})
	if len(fix.CI) > 0 || len(carried) > 0 || len(fix.Interrupted) > 0 || fix.Repair != nil {
		b.Section("CI failures")
		if fix.Group {
			b.Text("%s", issue.MergeGroupEvidence)
		}
		a.writeFailedJobs(ctx, b, fix.CI)
		a.WriteCarriedGroupFailures(ctx, b, carried)
		var interrupted strings.Builder
		a.Facts.WriteInterruptedJobs(ctx, &interrupted, fix.Interrupted, math.MaxInt)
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
		if err := a.Consolidation.WriteOptional(ctx, b, o); err != nil {
			if ctx.Err() != nil {
				return err
			}
			a.Log.Warn("continue fix without optional consolidations", "issue", o.Issue.Number, "err", err)
		}
	}
	return nil
}

// WriteCarriedGroupFailures adds evidence from groups that ran before the rebase.
func (a *Briefs) WriteCarriedGroupFailures(ctx context.Context, b *brief.Brief, jobs []github.Job) {
	if len(jobs) == 0 {
		return
	}
	b.Text("These jobs failed in the merge group before the rebase and may already be fixed.")
	a.writeFailedJobs(ctx, b, jobs)
}

func (a *Briefs) writeFailedJobs(ctx context.Context, b *brief.Brief, jobs []github.Job) {
	for _, job := range jobs {
		b.Subsection("%s: %s", job.Name, job.Conclusion)
		b.Text("%s", a.Facts.CIExcerpt(ctx, job.ID))
	}
}

func (a *Briefs) InvestigateBrief(ctx context.Context, o issue.Snapshot, fix *issue.Fix, profile string) (string, []int, error) {
	text, err := a.Facts.IssueText(ctx, o)
	if err != nil {
		return "", nil, err
	}
	b := brief.New(text)
	n := o.Issue.Number
	if fix == nil {
		b.Task("Investigate the question this spike asks. /work is a clean checkout of the default branch. Write the report as exactly one file `docs/spikes/%d-<slug>.md`.", n)
		paths, err := a.Git.GitRaw(ctx, a.Git.IssueWorktree(n), nil, "ls-files", "-z", "--", SpikeReportPattern(n))
		if err != nil {
			return "", nil, err
		}
		for _, path := range strings.FieldsFunc(paths, func(r rune) bool { return r == 0 }) {
			b.Task("The checkout already has `%s`. Amend it.", path)
		}
	} else if fix.Conflict {
		b.Conflict(o.PR.Number, fix.Conflicted)
	} else if err := a.writeFix(ctx, b, o, fix); err != nil {
		return "", nil, err
	}

	// A spike with sub-issues lists them, so that its follow-ups leave their
	// work to them.
	if o.Issue.SubIssues.Total > 0 {
		if err := a.Facts.WriteLinkedWork(ctx, b, n); err != nil {
			return "", nil, err
		}
	}

	dependants, err := a.GitHub.OpenDependants(ctx, n)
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
		title, admitted := a.Facts.Render(d.User.Login, d.Title)
		if !admitted {
			b.Text("- #%d (its text is not passed on)", d.Number)
			continue
		}
		body, _ := a.Facts.Render(d.User.Login, d.Body)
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
		b.Text("%s", SpikeFollowupInstruction)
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
	p, _ := a.Config().Profile(profile)
	access, err := a.Sandbox.InvestigatorAccess(p.Harness)
	if err != nil {
		return "", nil, err
	}
	if scratch := a.Config().Scratch.Repo; scratch != "" {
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

// CheckFixBrief asks the fixer to make a change that fails the checks pass
// them, without changing what it says.
func (a *Briefs) CheckFixBrief(ctx context.Context, o issue.Snapshot, failure string) (string, error) {
	text, err := a.Facts.IssueText(ctx, o)
	if err != nil {
		return "", err
	}
	b := brief.New(text)
	b.Task("/work holds the change that resolves this issue, and it fails the checks:")
	b.Task("%s", failure)
	b.Task("Make the smallest change that makes the checks pass, such as repairing a\nbroken link or a malformed table. Keep what the change decides and says.")
	if o.PR != nil && !o.Design() && !o.Spike() {
		b.Ownership(o.Ledger.Ownership(o.PR.Head.SHA))
	}
	text, _ = b.Turn()
	return text, nil
}
