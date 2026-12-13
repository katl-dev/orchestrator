package decisions

import (
	"fmt"
	"strings"
	"time"
)

func renderDecision(record decisionRecord) string {
	q := record.Question
	body := fmt.Sprintf("## Decision (%s)\n\n%s\n\nOptions: %s\n\nDefault: %s\n\nDeadline: %s",
		codeSpan(q.Rule), q.Text, renderOptions(q.Options), codeSpan(q.Default), record.deadline().UTC().Format(time.RFC3339Nano))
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
		spans = append(spans, codeSpan(option))
	}
	return strings.Join(spans, ", ")
}

func renderAnswer(record decisionRecord) string {
	choice := codeSpan(record.Answer)
	switch record.AnswerCause {
	case "maintainer":
		return "The maintainer answered " + choice + "."
	case deadlineAnswerCause:
		return "There was no usable answer by the deadline. The default is " + choice + "."
	case "unusable":
		return "The answer was unusable. The default is " + choice + "."
	default:
		return "The decision attempt answered " + choice + ".\n\n" + codeBlock(record.Reason)
	}
}

func renderChoice(record decisionRecord) string {
	return "The maintainer chose " + codeSpan(record.Choice) + "."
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
		record.Question.Text, why, renderOptions(record.Question.Options), codeSpan(record.Question.Default), codeSpan(d.label()), codeBlock(record.Reason))
}

// statementHeadingPrefix opens the first line of a statement comment. The
// pointer repeats the rest of that line as its heading.
const statementHeadingPrefix = "## Action needed: "

// thenRemove ends a statement: the label comes off the issue, and off its open
// pull request when that was labelled too.
func (d *Decisions) thenRemove(pr int, purpose string) string {
	if pr == 0 {
		return fmt.Sprintf("**Then** remove the %s label %s.", codeSpan(d.label()), purpose)
	}
	return fmt.Sprintf("**Then** remove the %s label from this issue and from #%d %s. Work continues once neither carries it.",
		codeSpan(d.label()), pr, purpose)
}

// renderPointer renders the comment on a pull request that points at the
// statement on its issue (docs/design/issues.md, On the pull request).
//
// Deliberate duplication: renderHoldPointer in
// kindling/internal/control/statement.go renders the same template for the
// holds kindling raises. Joining them is worth it when the control plane's
// holds replace kindling's and kindling's copy goes.
func (d *Decisions) renderPointer(issue int, heading, url string) string {
	return fmt.Sprintf(`## Action needed on #%d: %s

Work on this pull request has stopped until the maintainer acts: it is not rebased, fixed, reviewed or merged. What blocks it, why, and what to do are in [the statement on #%d](%s). Answer there: comments on the issue go into the next brief.

`+"**Then** remove the %s label from this pull request and from #%d. Work continues once neither carries it.",
		issue, heading, issue, url, codeSpan(d.label()), issue)
}

func (d *Decisions) renderApproval(r ApprovalRequest, pr int) string {
	return fmt.Sprintf(statementHeadingPrefix+"approval to merge a change to a protected section\n\n"+
		"**What blocks this issue.** %s requested approval to merge head %s.\n\n%s\n\n"+
		"**Why the orchestrator cannot resolve it.** The head changes a protected section of the north star.\n\n"+
		"**What to do.** Review the quoted change on this pull request.\n\n"+
		"%s",
		codeSpan(r.Requester), codeSpan(r.Head), codeBlock(r.Quote), d.thenRemove(pr, "to approve this head"))
}

func (d *Decisions) renderHold(r HoldRequest, pr int) string {
	heading := "work item reached its spend cap"
	reason := "The spend limit prevents new attempts on this item."
	steps := "Review the item's spend."
	release := "to release the item and count its spend afresh"
	if r.Category == HoldMergeSettings {
		heading = "merge queue settings need correction"
		reason = "Only an operator can change the target repository's merge settings."
		steps = "Update the merge queue and repository settings listed above."
		release = "to release the item and check the settings again"
	}
	return fmt.Sprintf(statementHeadingPrefix+"%s\n\n"+
		"**What blocks this issue.** %s\n\n"+
		"**Why the orchestrator cannot resolve it.** %s\n\n"+
		"**What to do.** %s\n\n"+
		"%s",
		heading, r.What, reason, steps, d.thenRemove(pr, release))
}

func authorises(r ApprovalRequest) string {
	switch r.Action {
	case ActionMergeProtectedSection:
		return fmt.Sprintf("merging head %s of #%d, which changes a protected section of the north star", r.Head, r.Number)
	default:
		return ""
	}
}

func codeSpan(value string) string {
	delimiter := backtickFence(value, 1)
	if strings.HasPrefix(value, "`") || strings.HasSuffix(value, "`") ||
		(strings.HasPrefix(value, " ") && strings.HasSuffix(value, " ") && strings.TrimSpace(value) != "") {
		value = " " + value + " "
	}
	return delimiter + value + delimiter
}

func codeBlock(value string) string {
	fence := backtickFence(value, 3)
	return fence + "\n" + value + "\n" + fence
}

func backtickFence(value string, minimum int) string {
	run, width := 0, minimum
	for _, c := range value {
		if c == '`' {
			run++
			width = max(width, run+1)
		} else {
			run = 0
		}
	}
	return strings.Repeat("`", width)
}
