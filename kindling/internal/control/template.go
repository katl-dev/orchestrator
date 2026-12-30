package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
)

type templateReview struct {
	Summary      string            `json:"summary"`
	Findings     []templateFinding `json:"findings"`
	OpenDecision *string           `json:"open_decision"`
}

type templateFinding struct {
	Question    reviewpolicy.Question    `json:"question"`
	At          issue.Location           `json:"at"`
	Origin      reviewpolicy.Origin      `json:"origin"`
	Trigger     reviewpolicy.Trigger     `json:"trigger"`
	Consequence reviewpolicy.Consequence `json:"consequence"`
	Effect      string                   `json:"effect"`
	OnMain      string                   `json:"on_main"`
	Elsewhere   []issue.Location         `json:"elsewhere"`
	Evidence    string                   `json:"evidence"`
	Edit        []issue.TemplateLineEdit `json:"edit"`
	Title       string                   `json:"title"`
	DoneWhen    string                   `json:"done_when"`
	Carries     *string                  `json:"carries"`
}

type finderFinding struct {
	templateFinding
	Facts reviewpolicy.Facts
}

type reviewerResult struct {
	Summary      string
	Findings     []finderFinding
	OpenDecision bool
}

func reviewContext(earlier *issue.Review) roles.Context {
	c := roles.Context{LaterRound: earlier != nil}
	if earlier != nil {
		c.EarlierFindings = len(earlier.Findings)
	}
	return c
}

var findingEditPath = regexp.MustCompile(`^(findings\[[0-9]+\]\.edit)(\[|\.|$)`)

func reviewerValidationProblems(err error) []string {
	problems := answers.Problems(err)
	var invalid *roles.Invalid
	if !errors.As(err, &invalid) {
		return problems
	}
	seen := make(map[string]bool)
	for _, p := range invalid.Problems {
		match := findingEditPath.FindStringSubmatch(p.Path)
		if match == nil || seen[match[1]] {
			continue
		}
		seen[match[1]] = true
		problems = append(problems, match[1]+": Correct the edit or, if the finding is cosmetic, keep the finding and its cosmetic consequence with `edit: null`.")
	}
	return problems
}

// decodeReviewer validates the result and reads the facts the finder reported.
func decodeReviewer(t *roles.Template, raw json.RawMessage, c roles.Context) (reviewerResult, []string) {
	if err := t.Validate(raw, c); err != nil {
		return reviewerResult{}, reviewerValidationProblems(err)
	}
	var in templateReview
	if err := json.Unmarshal(raw, &in); err != nil {
		return reviewerResult{}, []string{"$: " + err.Error()}
	}
	out := reviewerResult{Summary: in.Summary, OpenDecision: in.OpenDecision != nil}
	if in.OpenDecision != nil {
		out.Summary += "\n\n" + *in.OpenDecision
	}
	for i, f := range in.Findings {
		facts := reviewpolicy.Facts{
			Question: f.Question, Origin: f.Origin, Trigger: f.Trigger,
			Consequence: f.Consequence,
		}
		for j, site := range f.Elsewhere {
			// The checker reads the cited sites. Here the cited line is
			// the only bound available.
			location, err := field.NewLocation(site.Path, site.Line, func(string) (int, bool) { return site.Line, true })
			if err != nil {
				return reviewerResult{}, []string{fmt.Sprintf("findings[%d].elsewhere[%d]: %v", i, j, err)}
			}
			facts.Elsewhere = append(facts.Elsewhere, location)
		}
		out.Findings = append(out.Findings, finderFinding{templateFinding: f, Facts: facts})
	}
	return out, nil
}

type templateCheck struct {
	Finding     string                   `json:"finding"`
	Holds       string                   `json:"holds"`
	Reason      string                   `json:"reason"`
	Origin      reviewpolicy.Origin      `json:"origin"`
	Trigger     reviewpolicy.Trigger     `json:"trigger"`
	Consequence reviewpolicy.Consequence `json:"consequence"`
	Confirmed   []issue.Location         `json:"confirmed"`
	Duplicate   *string                  `json:"duplicate"`
	Group       *string                  `json:"group"`
}

type findingCheck struct {
	reviewpolicy.Check
	Holds     bool
	Reason    string
	Duplicate string
	Group     string
}

// decodeChecker returns the validated checks in finder order.
func decodeChecker(t *roles.Template, raw json.RawMessage, c roles.Context) ([]findingCheck, []string) {
	if err := t.Validate(raw, c); err != nil {
		return nil, answers.Problems(err)
	}
	var in struct {
		Checks []templateCheck `json:"checks"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, []string{"$: " + err.Error()}
	}
	checks := make([]findingCheck, len(c.Elsewhere))
	for _, entry := range in.Checks {
		number, _ := strconv.Atoi(entry.Finding) // validated as a finding number
		check := findingCheck{
			Check: reviewpolicy.Check{Origin: entry.Origin, Trigger: entry.Trigger, Consequence: entry.Consequence},
			Holds: entry.Holds == "yes", Reason: entry.Reason,
			Duplicate: answers.Deref(entry.Duplicate), Group: answers.Deref(entry.Group),
		}
		for _, site := range c.Elsewhere[number-1] {
			if slices.Contains(entry.Confirmed, issue.Location{Path: site.Path(), Line: site.Line()}) {
				check.Confirmed = append(check.Confirmed, site)
			}
		}
		checks[number-1] = check
	}
	return checks, nil
}

func decodeRequirementAnswer(template *roles.Template, raw json.RawMessage) (*issue.RequirementAnswer, []string) {
	if err := template.Validate(raw, roles.Context{}); err != nil {
		return nil, answers.Problems(err)
	}
	var answer issue.RequirementAnswer
	if err := json.Unmarshal(raw, &answer); err != nil {
		return nil, []string{err.Error()}
	}
	return &answer, nil
}
