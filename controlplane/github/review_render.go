package github

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/review"
)

// ReviewOutput holds the typed result of a review whose verdict has been decided.
type ReviewOutput struct {
	Verdict      review.Verdict
	Risky        bool
	Summary      field.Prose
	OpenDecision field.Prose
	Findings     []ReviewFinding
	Dropped      []DroppedFinding
}

// ReviewFinding carries the finder's report with the disposition code gave it.
type ReviewFinding struct {
	Number      int
	Capped      bool
	Disposition review.Disposition
	At          field.Location
	Question    field.Choice
	Origin      field.Choice
	Trigger     field.Choice
	Consequence field.Choice
	Effect      field.Prose
	OnMain      field.Prose
	Elsewhere   []field.Location
	Evidence    field.Prose
	Edit        []ReviewLineEdit
	Title       field.Line
	DoneWhen    field.Line
	Carries     field.Line
}

type DroppedFinding struct {
	Number int
	At     field.Location
	Reason field.Line
}

type ReviewLineEdit struct {
	At      field.Location
	Before  field.Line
	Replace []field.Line
}

// TextLimit is the maximum GitHub body size used by our Markdown renderers.
const TextLimit = 65_536

// ErrReviewTooLong is a permanent rendering refusal.
var ErrReviewTooLong = errors.New("review exceeds the text limit")

type reviewComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side"`
	Body string `json:"body"`
}

type reviewValue struct {
	label, text string
}

type reviewSection struct {
	heading string
	values  []reviewValue
}

func renderReview(output ReviewOutput, diff reviewDiff, marker string) (string, []reviewComment, error) {
	title, err := reviewVerdictTitle(output.Verdict)
	if err != nil {
		return "", nil, err
	}
	var summary reviewSection
	summary.add("Summary", output.Summary.Markdown())
	summary.add("Open decision", output.OpenDecision.Markdown())
	sections := []reviewSection{summary}
	var comments []reviewComment
	for _, blocking := range []bool{true, false} {
		for index, finding := range output.Findings {
			if (finding.Disposition == review.Block) != blocking {
				continue
			}
			switch finding.Disposition {
			case review.Block, review.Nit, review.FollowUp, review.ArchitectureFollowUp, review.Structure:
			default:
				return "", nil, fmt.Errorf("unknown disposition %q for finding %d", finding.Disposition, index+1)
			}
			number := finding.Number
			if number == 0 {
				number = index + 1
			}
			heading := fmt.Sprintf("### Finding %d (%s)", number, finding.Disposition)
			if finding.Capped {
				heading += " (not on a line added since the earlier review)"
			}
			section := finding.section()
			if !diff.contains(finding.At) {
				section.heading = heading
				sections = append(sections, section)
				continue
			}
			body, err := fitReviewText(heading, "", []reviewSection{section})
			if err != nil {
				return "", nil, fmt.Errorf("render inline finding %d: %w", index+1, err)
			}
			comments = append(comments, reviewComment{Path: finding.At.Path(), Line: finding.At.Line(), Side: "RIGHT", Body: body})
		}
	}
	if len(output.Dropped) > 0 {
		section := reviewSection{heading: "### Did not hold"}
		for _, dropped := range output.Dropped {
			section.add(fmt.Sprintf("Finding %d", dropped.Number), renderReviewLocation(dropped.At)+"\n\n"+dropped.Reason.Markdown())
		}
		sections = append(sections, section)
	}
	title += " (" + reviewRiskClass(output.Risky) + ")"
	body, err := fitReviewText(title, "\n\n"+marker, sections)
	return body, comments, err
}

func (f ReviewFinding) section() reviewSection {
	var section reviewSection
	section.add("Location", renderReviewLocation(f.At))
	section.add("Question", field.Neutralise(f.Question.Value()))
	section.add("Origin", field.Neutralise(f.Origin.Value()))
	section.add("Trigger", field.Neutralise(f.Trigger.Value()))
	section.add("Consequence", field.Neutralise(f.Consequence.Value()))
	section.add("Effect", f.Effect.Markdown())
	section.add("On main", f.OnMain.Markdown())
	for index, at := range f.Elsewhere {
		section.add(fmt.Sprintf("Elsewhere %d", index+1), renderReviewLocation(at))
	}
	section.add("Evidence", f.Evidence.Markdown())
	for index, edit := range f.Edit {
		label := fmt.Sprintf("Edit %d", index+1)
		section.add(label+" location", renderReviewLocation(edit.At))
		if before := edit.Before.Markdown(); before != "" {
			section.add(label+" before", field.CodeBlock(before))
		}
		for line, replacement := range edit.Replace {
			section.add(fmt.Sprintf("%s replacement line %d", label, line+1), field.CodeBlock(replacement.Markdown()))
		}
	}
	section.add("Title", f.Title.Markdown())
	section.add("Done-when", f.DoneWhen.Markdown())
	section.add("Carries", f.Carries.Markdown())
	return section
}

func (s *reviewSection) add(label, value string) {
	if value != "" {
		s.values = append(s.values, reviewValue{label, "**" + label + "**\n\n" + value})
	}
}

func renderReviewLocation(at field.Location) string {
	path := at.Path()
	if strings.ContainsFunc(path, unicode.IsControl) {
		path = strconv.Quote(path)
	}
	return field.CodeSpan(path + ":" + strconv.Itoa(at.Line()))
}

func fitReviewText(start, footer string, sections []reviewSection) (string, error) {
	const gap = "\n\n"
	const omission = gap + "Left out: "
	const separator = ", "
	const end = "."

	// Reserve headings and omission notes before fitting whole values.
	reserved := func(sections []reviewSection) int {
		size := len(start) + len(footer)
		for _, section := range sections {
			if section.heading != "" {
				size += len(gap) + len(section.heading)
			}
			if len(section.values) != 0 {
				size += len(omission) + (len(section.values)-1)*len(separator) + len(end)
				for _, value := range section.values {
					size += len(value.label)
				}
			}
		}
		return size
	}
	var dropped []string
	size := reserved(sections)
	for size > TextLimit && len(sections) > 1 {
		last := sections[len(sections)-1]
		if last.heading == "" {
			break
		}
		name := strings.TrimPrefix(last.heading, "### ")
		dropped = append([]string{strings.TrimPrefix(name, "Finding ")}, dropped...)
		sections = sections[:len(sections)-1]
		size = reserved(sections) + len(omission+"findings "+strings.Join(dropped, separator)+end)
	}
	if size > TextLimit {
		return "", ErrReviewTooLong
	}

	var text strings.Builder
	text.WriteString(start)
	for _, section := range sections {
		if section.heading != "" {
			text.WriteString(gap + section.heading)
		}
		remaining := len(section.values)
		var omitted []string
		for _, value := range section.values {
			freed := len(value.label) + len(separator)
			if remaining == 1 {
				freed = len(value.label) + len(omission) + len(end)
			}
			cost := len(gap) + len(value.text) - freed
			if size+cost > TextLimit {
				omitted = append(omitted, value.label)
				continue
			}
			size += cost
			remaining--
			text.WriteString(gap)
			text.WriteString(value.text)
		}
		if len(omitted) > 0 {
			text.WriteString(omission + strings.Join(omitted, separator) + end)
		}
	}
	if len(dropped) > 0 {
		text.WriteString(omission + "findings " + strings.Join(dropped, separator) + end)
	}
	text.WriteString(footer)
	return text.String(), nil
}
