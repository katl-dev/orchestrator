package github

import (
	"fmt"
	"slices"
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
	FollowUps    []ReviewFollowUp
	Architecture *ArchitectureReviewOutput
}

// ArchitectureReviewOutput displays advisory evidence on the judged head.
type ArchitectureReviewOutput struct {
	Summary field.Prose
	Notes   []field.Prose
}

// ReviewFollowUp describes what the filing step will do with a finding.
type ReviewFollowUp struct {
	Finding        int
	With           []int // Other findings in the same issue.
	SplitFrom      []int // Members of the same group in separate issues.
	Duplicate      int   // The cited finding, when it already represents this work.
	DuplicateIssue int
	DuplicateKey   string
}

// ReviewFinding carries the finder's report with the disposition code gave it.
type ReviewFinding struct {
	Disposition review.Disposition
	Refuted     bool
	Reason      field.Line
	Capped      bool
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

type ReviewLineEdit struct {
	At      field.Location
	Before  *field.EditLine // Nil inserts after At. An empty quote represents a blank line.
	Replace []field.EditLine
}

// TextLimit is the maximum GitHub body size used by our Markdown renderers.
const TextLimit = 65_536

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
	if architecture := output.Architecture; architecture != nil {
		var section reviewSection
		section.add("Summary", architecture.Summary.Markdown())
		for i, note := range architecture.Notes {
			section.add(fmt.Sprintf("Evidence %d", i+1), note.Markdown())
		}
		return fitReviewText("Architecture review", "\n\n"+marker, []reviewSection{section}), nil, nil
	}
	title, err := reviewVerdictTitle(output.Verdict)
	if err != nil {
		return "", nil, err
	}
	var summary reviewSection
	summary.add("Summary", output.Summary.Markdown())
	summary.add("Open decision", output.OpenDecision.Markdown())
	sections := []reviewSection{summary}
	if len(output.FollowUps) != 0 {
		followups := reviewSection{heading: "### Follow-ups on merge"}
		for _, followup := range output.FollowUps {
			followups.add(fmt.Sprintf("Finding %d", followup.Finding), followup.description())
		}
		sections = append(sections, followups)
	}
	var comments []reviewComment
	for _, blocking := range []bool{true, false} {
		if !blocking {
			refuted := reviewSection{heading: "### Did not hold"}
			for index, finding := range output.Findings {
				if finding.Refuted {
					refuted.add(fmt.Sprintf("Finding %d", index+1), RenderLocation(finding.At)+" — "+finding.Reason.Markdown())
				}
			}
			if len(refuted.values) != 0 {
				sections = append(sections, refuted)
			}
		}
		for index, finding := range output.Findings {
			if finding.Refuted || (finding.Disposition == review.Block) != blocking {
				continue
			}
			switch finding.Disposition {
			case review.Block, review.Nit, review.FollowUp, review.ArchitectureFollowUp, review.Structure:
			default:
				return "", nil, fmt.Errorf("unknown disposition %q for finding %d", finding.Disposition, index+1)
			}
			heading := fmt.Sprintf("### Finding %d (%s)", index+1, finding.Disposition)
			if finding.Capped {
				heading += " — not on a line added since the earlier review"
			}
			section := finding.section()
			if !diff.contains(finding.At) {
				section.heading = heading
				sections = append(sections, section)
				continue
			}
			body := fitReviewText(heading, "", []reviewSection{section})
			comments = append(comments, reviewComment{Path: finding.At.Path(), Line: finding.At.Line(), Side: "RIGHT", Body: body})
		}
	}
	title += " (" + reviewRiskClass(output.Risky) + ")"
	body := fitReviewText(title, "\n\n"+marker, sections)
	return body, comments, nil
}

func (f ReviewFollowUp) description() string {
	if f.Duplicate != 0 {
		return fmt.Sprintf("Will not be filed because it duplicates finding %d.", f.Duplicate)
	}
	if f.DuplicateIssue != 0 {
		return fmt.Sprintf("Will not be filed while #%d is open because it covers the same work.", f.DuplicateIssue)
	}
	if f.DuplicateKey != "" {
		return "Will not be filed because it duplicates the author's follow-up " + field.CodeSpan(f.DuplicateKey) + "."
	}
	text := "Will be filed on its own."
	if len(f.With) != 0 {
		text = "Will be filed in one issue with " + reviewFindingNames(f.With) + "."
	}
	if len(f.SplitFrom) != 0 {
		text += " Split from " + reviewFindingNames(f.SplitFrom) + " to fit the issue body limit."
	}
	return text
}

func reviewFindingNames(numbers []int) string {
	var names []string
	for _, n := range numbers {
		names = append(names, fmt.Sprintf("finding %d", n))
	}
	return strings.Join(names, ", ")
}

func (f ReviewFinding) section() reviewSection {
	var section reviewSection
	section.add("Location", RenderLocation(f.At))
	section.add("Question", field.Neutralise(f.Question.Value()))
	section.add("Origin", field.Neutralise(f.Origin.Value()))
	section.add("Trigger", field.Neutralise(f.Trigger.Value()))
	section.add("Consequence", field.Neutralise(f.Consequence.Value()))
	section.add("Effect", f.Effect.Markdown())
	section.add("On main", f.OnMain.Markdown())
	for index, at := range f.Elsewhere {
		section.add(fmt.Sprintf("Elsewhere %d", index+1), RenderLocation(at))
	}
	section.add("Evidence", f.Evidence.Markdown())
	for index, edit := range f.Edit {
		label := fmt.Sprintf("Edit %d", index+1)
		section.add(label+" location", RenderLocation(edit.At))
		if edit.Before != nil {
			before := "Blank line."
			if text := edit.Before.Markdown(); text != "" {
				before = field.CodeBlock(text)
			}
			section.add(label+" before", before)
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

// RenderLocation renders a file and line as an inline code span.
func RenderLocation(at field.Location) string {
	path := at.Path()
	if strings.ContainsFunc(path, unicode.IsControl) {
		path = strconv.Quote(path)
	}
	return field.CodeSpan(path + ":" + strconv.Itoa(at.Line()))
}

func fitReviewText(start, footer string, sections []reviewSection) string {
	const gap = "\n\n"
	const omission = gap + "Left out: "
	const separator = ", "
	const end = "."

	// Reserve headings and omission notes before fitting whole field values.
	reserved := make([]int, len(sections))
	size := len(start) + len(footer)
	for i, section := range sections {
		if section.heading != "" {
			reserved[i] += len(gap) + len(section.heading)
		}
		if len(section.values) != 0 {
			reserved[i] += len(omission) + (len(section.values)-1)*len(separator) + len(end)
			for _, value := range section.values {
				reserved[i] += len(value.label)
			}
		}
		size += reserved[i]
	}
	const sectionsOmitted = gap + "Sections left out: "
	keep := len(sections)
	var dropped []string
	for size > TextLimit && keep > 0 {
		keep--
		name := strings.TrimPrefix(sections[keep].heading, "### ")
		if name == "" {
			name = "Summary"
		}
		size -= reserved[keep]
		size += len(name)
		if len(dropped) == 0 {
			size += len(sectionsOmitted) + len(end)
		} else {
			size += len(separator)
		}
		dropped = append(dropped, name)
	}

	var text strings.Builder
	text.WriteString(start)
	for _, section := range sections[:keep] {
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
	if len(dropped) != 0 {
		slices.Reverse(dropped)
		text.WriteString(sectionsOmitted + strings.Join(dropped, separator) + end)
	}
	text.WriteString(footer)
	return text.String()
}
