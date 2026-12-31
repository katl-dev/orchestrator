package roles

import (
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/field"
)

// SpreadEvidence maps citation IDs to paths on a head or commits in a window.
// WindowSites holds the more specific path citations for a window. Matches
// names the admitted open issues offered for this candidate.
type SpreadEvidence struct {
	ID          string
	Sites       map[string]string
	Matches     map[int]bool
	Measure     SpreadMeasure                 `json:",omitempty"`
	WindowSites map[string]SpreadEvidenceSite `json:",omitempty"`
}

// ValidateSpreadAnswers checks the full judgment against the evidence actually
// supplied. Render checks the target's draft bounds for an uncovered correction.
func ValidateSpreadAnswers(candidates []SpreadEvidence, answers []SpreadAnswer, render func(SpreadAnswer) error) []string {
	known := map[string]SpreadEvidence{}
	for _, c := range candidates {
		known[c.ID] = c
	}
	seen := map[string]bool{}
	var problems []string
	for i, a := range answers {
		path := fmt.Sprintf("spread_answers[%d]", i)
		bad := func(message string) { problems = append(problems, path+": "+message) }
		checkText := func(name, value string, err error) {
			switch {
			case err != nil:
				problems = append(problems, path+"."+name+": "+err.Error())
			case strings.TrimSpace(value) == "":
				problems = append(problems, path+"."+name+": must contain non-whitespace text")
			}
		}
		line := func(name, value string) {
			_, err := field.NewLine(value, field.LineCap)
			checkText(name, value, err)
		}
		prose := func(name, value string) {
			_, err := field.NewProse(value, field.ProseCap)
			checkText(name, value, err)
		}
		line("reason", a.Reason)
		line("obligation", a.Obligation)
		prose("next_edit", a.NextEdit)
		prose("cost", a.Cost)
		if len(a.Candidates) < 1 || len(a.Candidates) > MaxSpreadCandidates {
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
			var paths []SpreadEvidenceSite
			for _, id := range citation.Evidence {
				site, ok := c.Sites[id]
				path, pathOK := c.WindowSites[id]
				if (!ok && !pathOK) || ids[id] {
					bad("unknown or repeated evidence " + id)
					continue
				}
				if pathOK {
					site = path.Commit
					paths = append(paths, path)
				}
				ids[id], sites[site] = true, true
			}
			if a.Decision == "issue" {
				if problem := issueEvidence(c.Measure, len(sites), paths); problem != "" {
					bad(problem)
				}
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
			line("correction.title", c.Title)
			prose("correction.change", c.Change)
			prose("correction.acceptance", c.Acceptance)
			switch c.Kind {
			case "task":
				if c.Planning != "plan" && c.Planning != "direct" {
					bad("task planning must be plan or direct")
				}
				if c.Planning == "direct" {
					line("correction.planning_reason", c.PlanningReason)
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

func issueEvidence(measure SpreadMeasure, sites int, paths []SpreadEvidenceSite) string {
	files := map[string]bool{}
	byCommit := map[string]map[string]bool{}
	sides := map[string]bool{}
	for _, p := range paths {
		if byCommit[p.Commit] == nil {
			byCommit[p.Commit] = map[string]bool{}
		}
		files[p.File], byCommit[p.Commit][p.File], sides[p.Side] = true, true, true
	}
	switch measure {
	case SpreadGainSet:
		complete := 0
		for _, files := range byCommit {
			if len(files) >= 2 {
				complete++
			}
		}
		if complete < 2 || complete != sites {
			return "gain-set issue requires two cited files in each of at least two changes per candidate"
		}
	case SpreadUnitShare, SpreadUnitGrowth, SpreadSeparateGroups, SpreadCoupledUnits:
		if len(byCommit) < 2 || len(files) < 2 {
			return "unit issue requires path evidence from two distinct changes and two distinct files per candidate"
		}
		if (measure == SpreadSeparateGroups || measure == SpreadCoupledUnits) && (!sides[SpreadFirstSide] || !sides[SpreadSecondSide]) {
			return "unit issue requires cited files from both sides per candidate"
		}
	default:
		if sites < 2 {
			return "issue requires evidence from two distinct sites per candidate"
		}
	}
	return ""
}
