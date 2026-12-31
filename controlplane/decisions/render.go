package decisions

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
)

func renderDecision(record decisionRecord) string {
	q := record.Question
	body := fmt.Sprintf("## Decision (%s)\n\n%s\n\nOptions: %s\n\nDefault: %s\n\nDeadline: %s",
		field.CodeSpan(q.Rule), q.Text, renderOptions(q.Options), field.CodeSpan(q.Default), record.deadline().UTC().Format(time.RFC3339Nano))
	if len(q.Links) > 0 {
		var links []string
		for _, link := range q.Links {
			links = append(links, fmt.Sprintf("#%d", link))
		}
		body += "\n\nRelated: " + strings.Join(links, ", ")
	}
	return body
}

func renderOptions(options []string) string {
	spans := make([]string, 0, len(options))
	for _, option := range options {
		spans = append(spans, field.CodeSpan(option))
	}
	return strings.Join(spans, ", ")
}

func renderAnswer(record decisionRecord) string {
	choice := field.CodeSpan(record.Answer)
	switch record.AnswerCause {
	case "maintainer":
		return "The maintainer answered " + choice + "."
	case deadlineAnswerCause:
		return "There was no usable answer by the deadline. The default is " + choice + "."
	case "unusable":
		return "The answer was unusable. The default is " + choice + "."
	default:
		return "The decision attempt answered " + choice + ".\n\n" + field.CodeBlock(record.Reason)
	}
}

func renderChoice(record decisionRecord) string {
	return "The maintainer chose " + field.CodeSpan(record.Choice) + "."
}

func (d *Decisions) renderEscalation(record decisionRecord) string {
	why := "The choice changes the north star or a stated requirement."
	if record.Question.Escalation == EscalationAccess {
		why = "The question requires a credential, access outside the repository, or authority over the installation."
	}
	return fmt.Sprintf("## Action needed: a decision that needs the maintainer\n\n"+
		"**What blocks this issue.** %s\n\n"+
		"**Why the orchestrator cannot resolve it.** %s\n\n"+
		"**What to do.** Choose from %s and answer in a comment. The recommended choice is %s.\n\n"+
		"**Then** remove the %s label.\n\n"+
		"The decision attempt gave this reason.\n\n%s",
		record.Question.Text, why, renderOptions(record.Question.Options), field.CodeSpan(record.Question.Default), field.CodeSpan(d.label()), field.CodeBlock(record.Reason))
}

// statementHeadingPrefix opens the first line of a statement comment. The
// pointer repeats the rest of that line as its heading.
const statementHeadingPrefix = "## Action needed: "

// thenRemove ends a statement: the label comes off the issue, and off its open
// pull request when that was labelled too.
func (d *Decisions) thenRemove(pr int, purpose string) string {
	if pr == 0 {
		return fmt.Sprintf("**Then** remove the %s label %s.", field.CodeSpan(d.label()), purpose)
	}
	return fmt.Sprintf("**Then** remove the %s label from this issue and from #%d %s. Work continues once neither carries it.",
		field.CodeSpan(d.label()), pr, purpose)
}

// renderPointer renders the comment on a pull request that points at the
// statement on its issue (docs/design/issues.md, On the pull request).
//
// Deliberate duplication: renderHoldPointer in
// kindling/internal/control/hold/statement.go renders the same template for the
// holds kindling raises. Joining them is worth it when the control plane's
// holds replace kindling's and kindling's copy goes.
func (d *Decisions) renderPointer(issue int, heading, url string) string {
	return fmt.Sprintf(`## Action needed on #%d: %s

Work on this pull request has stopped until the maintainer acts: it is not rebased, fixed, reviewed or merged. What blocks it, why, and what to do are in [the statement on #%d](%s). Answer there: comments on the issue go into the next brief.

`+"**Then** remove the %s label from this pull request and from #%d. Work continues once neither carries it.",
		issue, heading, issue, url, field.CodeSpan(d.label()), issue)
}

func (d *Decisions) renderApproval(r ApprovalRequest, pr int) string {
	return fmt.Sprintf(statementHeadingPrefix+"approval to merge a change to a protected section\n\n"+
		"**What blocks this issue.** %s requested approval to merge head %s.\n\n%s\n\n"+
		"**Why the orchestrator cannot resolve it.** The head changes a protected section of the north star.\n\n"+
		"**What to do.** Review the quoted change on this pull request.\n\n"+
		"%s",
		field.CodeSpan(r.Requester), field.CodeSpan(r.Head), field.CodeBlock(r.Quote), d.thenRemove(pr, "to approve this head"))
}

func (d *Decisions) renderHold(r HoldRequest, pr int) string {
	heading := "work item reached its spend cap"
	reason := "The spend limit prevents new attempts on this item."
	steps := "Review the item's spend."
	release := "to release the item and count its spend afresh"
	switch r.Category {
	case HoldMergeSettings:
		heading = "merge queue settings need correction"
		reason = "Only an operator can change the target repository's merge settings."
		steps = "Update the merge queue and repository settings listed above."
		release = "to release the item and check the settings again"
	case HoldFiling:
		heading = "issue filing refused"
		reason = "Filing could not finish the batch."
		steps = "Correct the problem described above. If filing still fails after release, it stops. File by hand any drafts that should become issues, and complete missing links and placements."
		release = "to check the filing once more"
		if r.Unconfirmed {
			heading = "issue filing outcome is unknown"
			reason = "GitHub did not confirm the create and the lookups found no issue with its marker. A second issue could still appear."
			steps = "Check whether the draft was filed. If two issues with the draft's title appear, close the later one as a duplicate."
			release = "to permit one more lookup and, if it finds nothing, one more create"
		}
	case HoldGrooming:
		heading = "spike grooming cannot finish"
		reason = "Continuing would release dependants early."
		steps = "Supply what is missing, or close the spike to let its dependants start."
		release = "to start a new investigation of the spike"
	case HoldStop:
		heading, reason, steps = r.Heading, r.Why, r.Steps
		release = "to resume work after addressing the stop"
	case HoldReleaseIssue:
		heading, reason, steps = r.Heading, r.Why, r.Steps
		release = "to permit one more lookup and, if it finds nothing, one more create"
	case HoldDependencyCycle:
		heading = "open dependency cycle"
		reason = "The issues wait on one another. Only the maintainer can judge which requirements still hold."
		steps = "Check the [blocked-by links on GitHub](https://docs.github.com/en/issues/tracking-your-work-with-issues/using-issues/creating-issue-dependencies). Correct mistaken dependencies or close completed issues until no cycle remains in the component. Breaking one loop can leave others."
		release = "to check the dependency graph again"
	case HoldQueueRemoval:
		heading = "pull request was removed from the merge queue"
		reason = "The removal gives no cause the orchestrator can act on."
		steps = "Resolve why the pull request was removed from the merge queue."
		release = "to release the item so its head is enqueued again once it is ready"
	}
	return fmt.Sprintf(statementHeadingPrefix+"%s\n\n"+
		"**What blocks this issue.** %s\n\n"+
		"**Why the orchestrator cannot resolve it.** %s\n\n"+
		"**What to do.** %s\n\n"+
		"%s",
		heading, r.What, reason, steps, d.thenRemove(pr, release))
}

// cycleWhat chooses the evidence before the raising entry records it.
func (d *Decisions) cycleWhat(r HoldRequest, pr int, key string) (string, error) {
	fits := func(what string) bool {
		r.What = what
		return len(d.markedComment(d.renderHold(r, pr), holdPost, key)) <= github.TextLimit
	}
	all := r.Cycle.Edges
	if what := renderCycleLinks(all); fits(what) {
		return what, nil
	}
	cycle := shortestCycle(r.Number, all)
	if len(cycle) == 0 {
		return "", fmt.Errorf("issue #%d has no cycle through it", r.Number)
	}
	short := func(links string, shown int) string {
		return fmt.Sprintf("%s\n\nThe component had %d issues when this hold was raised. This statement omits %d internal links. "+
			"From the target checkout, run %s and find #%d in %s. The component's %s lists every %s pair. "+
			"The report shows the current links, so a cycle already broken will be absent.",
			links, len(r.Cycle.Members), len(all)-shown,
			field.CodeSpan("seter issue graph --repo "+d.store.Identity().Repository), r.Number,
			field.CodeSpan("cycles[].members"), field.CodeSpan("edges"), field.CodeSpan("[issue, blocker]"))
	}
	if what := short(renderCycleLinks(cycle), len(cycle)); fits(what) {
		return what, nil
	}
	first := fmt.Sprintf("#%d is blocked by #%d, which leads back to #%d through other open dependencies.", cycle[0][0], cycle[0][1], r.Number)
	if what := short(first, 1); fits(what) {
		return what, nil
	}
	return "", fmt.Errorf("dependency cycle statement for issue #%d exceeds %d bytes", r.Number, github.TextLimit)
}

func renderCycleLinks(edges [][2]int) string {
	var text strings.Builder
	text.WriteString("Open dependency links form a cycle.\n")
	for _, edge := range edges {
		fmt.Fprintf(&text, "\n- #%d is blocked by #%d.", edge[0], edge[1])
	}
	return text.String()
}

// The sorted links visit equal-length paths in lexical order. The first
// return edge found by breadth-first search therefore closes the chosen cycle.
func shortestCycle(root int, edges [][2]int) [][2]int {
	blockers := make(map[int][]int)
	for _, edge := range edges {
		blockers[edge[0]] = append(blockers[edge[0]], edge[1])
	}
	parent := map[int]int{root: root}
	queue := []int{root}
	for i := 0; i < len(queue); i++ {
		n := queue[i]
		for _, b := range blockers[n] {
			if b == root {
				path := [][2]int{{n, root}}
				for n != root {
					path = append(path, [2]int{parent[n], n})
					n = parent[n]
				}
				slices.Reverse(path)
				return path
			}
			if _, visited := parent[b]; !visited {
				parent[b] = n
				queue = append(queue, b)
			}
		}
	}
	return nil
}

func authorises(r ApprovalRequest) string {
	switch r.Action {
	case ActionMergeProtectedSection:
		return fmt.Sprintf("merging head %s of #%d, which changes a protected section of the north star", r.Head, r.Number)
	default:
		return ""
	}
}
