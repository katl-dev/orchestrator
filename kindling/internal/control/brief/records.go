package brief

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Conflict asks, in the task, for the conflicts of pull request pr, replayed
// onto the default branch, to be resolved.
func (b *Brief) Conflict(pr int, conflicted []string) {
	b.Task(`Pull request #%d implements this issue, and the default branch has since
changed so that the pull request no longer applies. /work holds the default
branch with the pull request's whole change applied on top, uncommitted.
/launch/pr.patch is the pull request's change as it was written.

Resolve the conflicts so that the result keeps everything the default branch
changed and still does what the pull request intended.`, pr)
	if len(conflicted) > 0 {
		b.Task("These files hold conflict markers:\n\n- %s", strings.Join(conflicted, "\n- "))
	}
}

// CompletedPrerequisites names, in the task, the closed prerequisites whose
// changes the checkout holds.
func (b *Brief) CompletedPrerequisites(o issue.Snapshot) {
	for _, p := range o.Prerequisites {
		if p.InHead {
			b.Task("#%d closed; its merged change (%s) is in /work. Read it before answering.", p.Issue, p.Commit)
		}
	}
}

// RequirementContext adds, with the issue, what the ledger records of earlier
// requirement decisions, the maintainer's replacements and a saved stop.
func (b *Brief) RequirementContext(l ledger.Ledger) {
	if a, _ := l.RequirementDirection(); a != nil && a.Reversal != nil {
		c := a.Reversal.Comment
		b.Issue("## Maintainer direction on release\n\nThis direction supersedes the previous Requirement judge choice.\n\n**%s** wrote:\n\n%s",
			c.User.Login, strings.TrimSpace(c.Body))
	}
	for _, j := range l.RequirementDecisions() {
		b.Issue("%s\n\nUse the replacement for the cited clause wherever it appears in the issue, plan or earlier findings. Check the cited requirements if the default branch advanced. Stop again if they changed. Update any contradicted design in the same change and cover the replacement in the evidence and review.", issue.RequirementAccount(*j))
	}
	if stop := l.ReleasedRequirement(); stop != nil {
		b.Issue("## Saved requirement stop\n\nThe maintainer released the hold. Recheck this saved conflict. If it still blocks the work, return it as a fresh typed need with scope. The release itself supplies no decision.")
		b.Issue("%s", requirementNeed(*stop.Need))
	}
}

// RequirementNeed adds the conflict an author stopped on.
func (b *Brief) RequirementNeed(n ledger.Need) {
	b.Text("%s", requirementNeed(n))
}

func requirementNeed(n ledger.Need) string {
	var s strings.Builder
	fmt.Fprintf(&s, "**%s.** %s / %s", issue.Neutralise(n.Summary), n.Kind, n.Category)
	if n.Scope != "" {
		fmt.Fprintf(&s, " / %s", n.Scope)
	}
	if n.Issue != 0 {
		fmt.Fprintf(&s, " (source #%d)", n.Issue)
	}
	fmt.Fprintf(&s, "\n\n**Conflict.** %s\n\n**Why the author stopped.** %s\n\n**Options and steps.** %s",
		issue.Neutralise(n.What), issue.Neutralise(n.Why), issue.Neutralise(n.Do))
	return s.String()
}

// Review adds a review's summary and findings to the current section.
func (b *Brief) Review(r *issue.Review) {
	b.rendered(func(s *strings.Builder) { issue.WriteReview(s, r) })
}

// NitEdits adds the line edits of a nit to the current section.
func (b *Brief) NitEdits(edits []issue.TemplateLineEdit) {
	b.rendered(func(s *strings.Builder) { issue.WriteNitEdits(s, edits) })
}

// Instances lists a judgment's instances in the current section.
func (b *Brief) Instances(instances []ledger.Instance) {
	b.rendered(func(s *strings.Builder) { issue.WriteInstances(s, instances) })
	for _, in := range instances {
		if in.Repair != nil {
			b.inForce("Repair for "+issue.Located(in.Added), in.Repair, "")
		}
	}
}

// SpreadAnswers adds a judgment's answers about repeated edits to the current
// section.
func (b *Brief) SpreadAnswers(a ledger.Attempt) {
	b.rendered(func(s *strings.Builder) { issue.WriteSpreadAnswers(s, a) })
}

func (b *Brief) rendered(write func(*strings.Builder)) {
	var s strings.Builder
	write(&s)
	b.Text("%s", s.String())
}

// Handovers passes forward the work left by non-nit attempts since the last
// successful delivery by this author.
func (b *Brief) Handovers(l ledger.Ledger, role string) {
	start := len(l.Attempts)
	for start > 0 {
		a := l.Attempts[start-1]
		if ledger.Authored(a, role) && a.Outcome == ledger.OutcomeDone || a.Replan != nil && a.Purpose == ledger.PurposeCeilingTriage {
			break
		}
		start--
	}

	heading := false
	for _, a := range l.Attempts[start:] {
		if !a.Class().Is(ledger.KindAuthor, ledger.KindReviewAttempt, ledger.KindJudge, ledger.KindMechanical, ledger.KindClosureAttempt, ledger.KindKindling) {
			continue
		}
		n := a.Need
		if n == nil || n.Kind != ledger.NeedHandover {
			continue
		}
		if !heading {
			b.Section("Handovers")
			heading = true
		}
		built := ""
		if n.Built {
			built = " (built by kindling)"
		}
		b.Text("**%s (%s)**%s\n\n%s\n\n**Concluded.** %s\n\n**State.** %s\n\n**Suggests.** %s",
			issue.Neutralise(a.Profile), issue.Neutralise(a.Outcome), built,
			issue.Neutralise(n.What), issue.Neutralise(n.Why), issue.Neutralise(n.State), issue.Neutralise(n.Suggest))
	}
}

// TriageGuidance adds the guidance of the decision that deferred the role.
func (b *Brief) TriageGuidance(o issue.Snapshot, role string) {
	if o.Ledger.CeilingRemainder() != nil {
		return
	}
	_, decision := o.Ledger.Deferral(role)
	if decision != nil && decision.Triage != nil && strings.TrimSpace(decision.Triage.Guidance) != "" {
		heading := "Triage guidance"
		if decision.Role == config.RoleDiagnoser {
			heading = "Diagnosis guidance"
		}
		b.Section(heading)
		b.Text("%s\n\n%s", decision.Triage.Reason, decision.Triage.Guidance)
	}
}

// Plan adds the recorded plan the change is held to.
func (b *Brief) Plan(p *issue.Plan) {
	if p != nil {
		b.Section("Plan")
		b.Text("%s", strings.TrimSpace(p.Text))
	}
}

// PlanHistory lists the merges since the plan that touch files it names.
func (b *Brief) PlanHistory(history issue.PlanHistory, author bool) {
	if len(history.Commits) == 0 {
		return
	}
	b.Section("Merges since the plan")
	if author {
		b.Text("These commits landed after the plan was written. Check the parts of the plan that touch these files against the checkout. The plan's scope, design decisions and Done-when still bind. If repository evidence disproves a planned detail, correct it within those constraints and test the required behaviour. Stop with a `design` need if the correction requires a new design decision.")
	} else {
		b.Text("The plan predates these commits, which changed files it names.")
	}
	var commits []string
	for _, commit := range history.Commits {
		line := fmt.Sprintf("`%s` %s", issue.ShortSHA(commit.Hash), issue.Neutralise(ledger.OneLine(commit.Subject, 200)))
		for _, path := range commit.Paths {
			line += " " + field.CodeSpan(issue.Neutralise(path))
		}
		commits = append(commits, line)
	}
	b.List(commits)
	if omitted := history.Total - len(history.Commits); omitted > 0 {
		b.Text("Omitted %d of %d matching commits.", omitted, history.Total)
	}
}

// Drafts tells an attempt which drafts are in force and how its own relate to
// them: note says whether they replace these or join them. It adds nothing when
// none are in force.
func (b *Brief) Drafts(drafts []issue.Draft, note string) {
	if len(drafts) > 0 {
		b.inForce("Drafts in force", drafts, note)
	}
}

// AuthorDrafts shows the drafts in force of o's author, which its result
// replaces. The implementer's result names follow-ups by key, so it is shown
// them so.
func (b *Brief) AuthorDrafts(o issue.Snapshot) {
	drafts := o.AuthorDrafts()
	if o.AuthorRole() != config.RoleImplementer {
		b.Drafts(drafts, "Your result's drafts replace these whole. Return each one that still applies, with its key unchanged.")
		return
	}
	// The implementer's result field is follow_ups.
	if len(drafts) > 0 {
		b.inForce("Follow-ups in force", answers.RenderFollowUps(drafts), "Your result's follow_ups replace these whole. Return each one that still applies, with its key unchanged.")
	}
}

func (b *Brief) inForce(title string, drafts any, note string) {
	// Drafts hold only strings, numbers, booleans and slices of them.
	text, _ := json.MarshalIndent(drafts, "", "  ")
	b.Section(title)
	b.Text("```json\n%s\n```", text)
	b.Text("%s", note)
}

// Ownership shows a later author the account its result replaces.
func (b *Brief) Ownership(account *ledger.OwnershipAccount) {
	if account == nil {
		return
	}
	b.Section("Decision owners in force")
	b.Text("This is the current account for the whole pull request. Return the whole account again as it stands after your work, with every completed and deferred repair that still applies. To replace a repair, keep its question unchanged. Kindling keeps and checks omitted repair evidence that still applies.")
	var data strings.Builder
	enc := json.NewEncoder(&data)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	// The account holds only strings and slices, written to memory.
	_ = enc.Encode(account.Reported())
	b.Text("```json\n%s```", data.String())
}

// ReviewOwnership shows the author's checked account alongside the plan.
func (b *Brief) ReviewOwnership(account *ledger.OwnershipAccount) {
	if account != nil {
		b.inForce("Author's decision owners and checked repair observations", account,
			"Compare these routes with the plan and the head. Observations identify the pinned revisions, source citations and literal matches that Kindling checked.")
	}
}
