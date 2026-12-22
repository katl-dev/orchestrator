package review

import (
	"fmt"
	"strconv"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
)

type Site struct {
	Path string `json:"path"`
	Line int    `json:"line"`
}

// FollowupFinding holds the fields used to render a finding as an issue.
type FollowupFinding struct {
	Question  string `json:"question"`
	At        Site   `json:"at"`
	Effect    string `json:"effect"`
	Elsewhere []Site `json:"elsewhere"`
	Evidence  string `json:"evidence"`
	Title     string `json:"title"`
	DoneWhen  string `json:"done_when"`
}

func (f FollowupFinding) Render(section string) (field.Line, field.Prose, error) {
	title, err := field.NewLine(f.Title, field.LineCap)
	if err != nil {
		return field.Line{}, field.Prose{}, err
	}
	// The acceptance section comes before model prose, so neither a fence
	// in the finding nor an excerpt of that fence can hide the criterion.
	acceptance := issues.RequiredSectionLine(section, f.DoneWhen)
	if acceptance == "" {
		acceptance = f.DoneWhen
	}
	acceptance += "\n\n## Finding details\n\n"
	details := fmt.Sprintf("%s:%d", strconv.Quote(f.At.Path), f.At.Line)
	for _, site := range f.Elsewhere {
		details += fmt.Sprintf("\n%s:%d", strconv.Quote(site.Path), site.Line)
	}
	details += "\n\n" + f.Effect + "\n\n" + f.Evidence
	budget := max(0, field.ProseCap-len(acceptance))
	details = field.PrefixBytes(details, budget)
	if start, closing, open := field.OpenFence(details); open {
		shorter := field.PrefixBytes(details, max(0, budget-len(closing)-1))
		if opener, fence, stillOpen := field.OpenFence(shorter); stillOpen && opener == start && fence == closing {
			details = shorter + "\n" + closing
		} else {
			details = details[:start]
		}
	}
	body, err := field.NewProse(acceptance+details, field.ProseCap)
	if err != nil {
		return field.Line{}, field.Prose{}, err
	}
	return title, body, nil
}
