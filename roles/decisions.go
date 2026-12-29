package roles

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	DecisionRole       = "decision"
	ReleasePlannerRole = "release-planner"
)

func decisionAnswerProblems(doc document, _ Context) []Problem {
	var problems []Problem
	seen := make(map[int]bool)
	answers, _ := doc["answers"].([]any)
	for i, entry := range answers {
		answer, ok := entry.(document)
		if !ok {
			continue
		}
		path := fmt.Sprintf("answers[%d]", i)
		if item, ok := answer["item"].(string); ok {
			position, valid := citedNumber(item)
			switch {
			case !valid || item != strconv.Itoa(position):
				problems = append(problems, Problem{path + ".item", "must be a one-based position as a decimal string without leading zeroes"})
			case seen[position]:
				problems = append(problems, Problem{path + ".item", "must not repeat a position"})
			}
			seen[position] = true
		}
		for _, field := range []string{"answer", "reason"} {
			if value, ok := answer[field].(string); ok {
				if problem := DecisionLineProblem(value); problem != "" {
					problems = append(problems, Problem{path + "." + field, problem})
				}
			}
		}
	}
	return problems
}

// DecisionLineProblem checks the Decision-specific constraints on a Line.
func DecisionLineProblem(value string) string {
	switch {
	case strings.TrimSpace(value) == "":
		return "must not be blank"
	case strings.ContainsAny(value, "\u2028\u2029"):
		return "must be one line"
	default:
		return ""
	}
}

// DecisionGroup names one choice repeated across the whole change.
// Decode it from a validated implementer result.
type DecisionGroup struct {
	Decision string         `json:"decision"`
	Sites    []DecisionSite `json:"sites"`
}

// DecisionSite cites an added line, including a replacement. The result
// validator checks its shape. Whether it survived delivery is checked separately.
type DecisionSite = Location

// Location is the wire form of a repository-relative, one-based citation.
type Location struct {
	Path string `json:"path"`
	Line int    `json:"line"`
}
