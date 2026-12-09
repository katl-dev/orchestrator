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
	case "deadline":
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

func (d *Decisions) renderApproval(r ApprovalRequest) string {
	return fmt.Sprintf("## Action needed: approval to merge a change to a protected section\n\n"+
		"**What blocks this issue.** %s requested approval to merge head %s.\n\n%s\n\n"+
		"**Why the orchestrator cannot resolve it.** The head changes a protected section of the north star.\n\n"+
		"**What to do.** Review the quoted change on this pull request.\n\n"+
		"**Then** remove the %s label to approve this head.",
		codeSpan(r.Requester), codeSpan(r.Head), codeBlock(r.Quote), codeSpan(d.label()))
}

func (d *Decisions) renderHold(r HoldRequest) string {
	return fmt.Sprintf("## Action needed: work item reached its spend cap\n\n"+
		"**What blocks this issue.** %s\n\n"+
		"**Why the orchestrator cannot resolve it.** The spend limit prevents new attempts on this item.\n\n"+
		"**What to do.** Review the item's spend.\n\n"+
		"**Then** remove the %s label to release the item and count its spend afresh.",
		r.What, codeSpan(d.label()))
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
