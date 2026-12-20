package spread

import (
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/roles"
)

// Evidence maps citation IDs to distinct supporting paths (head) or commits
// (window). Matches names the admitted open issues offered for this candidate.
type Evidence struct {
	ID      string
	Sites   map[string]string
	Matches map[int]bool
}

// ValidateAnswers checks the full judgment against the evidence actually
// supplied. Render checks the target's draft bounds for an uncovered correction.
func ValidateAnswers(candidates []Evidence, answers []roles.SpreadAnswer, render func(roles.SpreadAnswer) error) []string {
	known := map[string]Evidence{}
	for _, c := range candidates {
		known[c.ID] = c
	}
	seen := map[string]bool{}
	var problems []string
	for i, a := range answers {
		bad := func(message string) { problems = append(problems, fmt.Sprintf("spread_answers[%d]: %s", i, message)) }
		line := func(name, value string) {
			if _, err := field.NewLine(value, field.LineCap); err != nil || strings.TrimSpace(value) == "" {
				bad(name + " needs nonempty Line text")
			}
		}
		prose := func(name, value string) {
			if _, err := field.NewProse(value, field.ProseCap); err != nil || strings.TrimSpace(value) == "" {
				bad(name + " needs nonempty Prose text")
			}
		}
		line("reason", a.Reason)
		line("obligation", a.Obligation)
		prose("next_edit", a.NextEdit)
		prose("cost", a.Cost)
		if len(a.Candidates) < 1 || len(a.Candidates) > 5 {
			bad("group one to five candidates")
		}
		for _, citation := range a.Candidates {
			c, ok := known[citation.Candidate]
			if !ok || seen[citation.Candidate] {
				bad("unknown or repeated candidate " + citation.Candidate)
				continue
			}
			seen[citation.Candidate] = true
			if len(citation.Evidence) < 1 || len(citation.Evidence) > 5 {
				bad("cite one to five evidence identifiers per candidate")
			}
			ids, sites := map[string]bool{}, map[string]bool{}
			for _, id := range citation.Evidence {
				site, ok := c.Sites[id]
				if !ok || ids[id] {
					bad("unknown or repeated evidence " + id)
					continue
				}
				ids[id], sites[site] = true, true
			}
			if a.Decision == "issue" && len(sites) < 2 {
				bad("issue requires evidence from two distinct sites per candidate")
			}
			if a.CoveredBy != nil && !c.Matches[*a.CoveredBy] {
				bad("covered_by must be an offered open match for each candidate")
			}
		}
		switch a.Decision {
		case "leave":
			if a.CoveredBy != nil || a.Correction != nil {
				bad("leave has no covered_by or correction")
			}
		case "issue":
			if (a.CoveredBy == nil) == (a.Correction == nil) {
				bad("issue needs exactly one of covered_by or correction")
			}
		default:
			bad("decision must be leave or issue")
		}
		if c := a.Correction; c != nil {
			line("title", c.Title)
			prose("change", c.Change)
			prose("acceptance", c.Acceptance)
			switch c.Kind {
			case "task":
				if c.Planning != "plan" && c.Planning != "direct" {
					bad("task planning must be plan or direct")
				}
				if c.Planning == "direct" {
					line("planning_reason", c.PlanningReason)
				} else if c.PlanningReason != "" {
					bad("plan has no planning_reason")
				}
			case "design":
				if c.Planning != "" || c.PlanningReason != "" {
					bad("design has no planning choice")
				}
			default:
				bad("correction kind must be task or design")
			}
			if render != nil {
				if err := render(a); err != nil {
					bad(err.Error())
				}
			}
		}
	}
	for _, c := range candidates {
		if !seen[c.ID] {
			problems = append(problems, "spread_answers: missing decision for "+c.ID)
		}
	}
	return problems
}
