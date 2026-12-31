// Package spreadissue owns how a spread finding meets the issues: which open
// issues could already cover it, how they are shown to a reviewer and how an
// accepted correction is drafted. Which findings are reviewed, what evidence
// they carry and whether a draft is filed are its callers' decisions.
package spreadissue

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

// Corpus returns the open issues that can already cover a finding: those a
// trusted login opened, other than epics and exclude.
func Corpus(all []github.Issue, exclude int, trusts func(login string) bool) map[int]issues.Text {
	corpus := map[int]issues.Text{}
	for _, i := range all {
		if i.State == "open" && i.PullRequest == nil && i.Number != exclude && trusts(i.User.Login) && !issue.IsEpic(i) {
			corpus[i.Number] = filing.Text(i)
		}
	}
	return corpus
}

// WriteMatches shows the issues offered as coverage and records them on e as
// the ones an answer may cite. A negative allowance leaves the existing excerpt limit in force.
func WriteMatches(b *strings.Builder, corpus map[int]issues.Text, numbers []int, e *spread.Evidence, allowance int) {
	e.Matches = make(map[int]bool)
	for i, number := range numbers {
		t := corpus[number]
		label := fmt.Sprintf("Possible coverage #%d: ", number)
		excerpt := t.Title + "\n" + issue.TruncateBytes(t.Body, 2000)
		if allowance >= 0 {
			room := allowance/(len(numbers)-i) - len(label) - 1
			if len(excerpt) > room {
				excerpt = issue.TruncateBytes(excerpt, room-len("…"))
			}
			allowance -= len(label) + len(excerpt) + 1
		}
		e.Matches[number] = true
		fmt.Fprintf(b, "%s%s\n", label, excerpt)
	}
}

// Draft renders the correction of an accepted answer under its evidence. It
// fails when the draft would not fit its bounds.
func Draft(a roles.SpreadAnswer, key, evidence string, paths ...string) (issue.Draft, error) {
	c := a.Correction
	details := fmt.Sprintf("\n\nObligation: %s\n\nNext edit: %s\n\nCost: %s\n\nReason: %s\n\n%s",
		a.Obligation, a.NextEdit, a.Cost, a.Reason, c.Change)
	if c.PlanningReason != "" {
		details += "\n\nPlanning: " + c.PlanningReason
	}
	evidence = field.Neutralise(evidence)
	details = field.Neutralise(details) + "\n\n"
	acceptance := issue.DoneWhenHeading + " " + field.Neutralise(c.Acceptance)
	room := field.ProseCap - utf8.RuneCountInString(evidence+details+acceptance)
	prefix := evidence + pathLine(paths, room) + details
	body := prefix + acceptance
	sectionPrefix, _, ok := issues.SectionWithPrefix(body, issue.DoneWhenName)
	title := field.Neutralise(c.Title)
	_, titleErr := field.NewLine(title, field.LineCap)
	_, bodyErr := field.NewProse(body, field.ProseCap)
	if len(body) > issue.MaxDraftBody || titleErr != nil || bodyErr != nil || !ok || sectionPrefix != prefix {
		return issue.Draft{}, fmt.Errorf("rendered correction exceeds the draft bounds or lacks the acceptance section")
	}
	kindlingChange := answers.MentionsKindling(title, body) || slices.ContainsFunc(paths, func(path string) bool {
		return answers.MentionsKindling("", path)
	})
	return issue.Draft{
		Key:            key,
		Title:          title,
		Body:           body,
		Kind:           c.Kind,
		KindlingChange: kindlingChange,
		NoPlan:         c.Planning == "direct",
	}, nil
}

// The path list is supplemental to the cited sites and uses only the space
// left after the evidence and correction. Keep whole paths and mark omissions.
func pathLine(paths []string, room int) string {
	const label, separator = "\nAffected paths: ", ", "
	if len(paths) == 0 || room <= len(label) {
		return ""
	}
	line := label + field.Neutralise(strings.Join(paths, separator))
	if utf8.RuneCountInString(line) <= room {
		return line
	}
	remaining := room - len(label) - len(fmt.Sprintf(" (%d more paths omitted)", len(paths)))
	var kept []string
	for _, path := range paths {
		path = field.Neutralise(path)
		cost := utf8.RuneCountInString(path)
		if len(kept) > 0 {
			cost += len(separator)
		}
		if cost > remaining {
			break
		}
		kept = append(kept, path)
		remaining -= cost
	}
	if len(kept) > 0 {
		return fmt.Sprintf("%s%s (%d more paths omitted)", label, strings.Join(kept, separator), len(paths)-len(kept))
	}
	line = fmt.Sprintf("%s%d paths omitted", label, len(paths))
	if len(line) <= room {
		return line
	}
	return ""
}
