package scout

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/review/pathclass"
)

type result struct {
	Searched   []string          `json:"searched"`
	Candidates []issue.Candidate `json:"candidates"`
}

// Schema is the schema of the scout's result.
var Schema = json.RawMessage(strings.NewReplacer("RANGE_ITEM", rangeSchema, "LOCATION_ITEM", answers.LocationSchema).Replace(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["searched", "candidates"],
  "properties": {
    "searched": {"type": "array", "items": {"type": "string"}},
    "candidates": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["added", "does", "sites", "designs"],
        "properties": {
          "added": RANGE_ITEM,
          "does": {"type": "string"},
          "sites": {
            "type": "array",
            "items": {
              "type": "object",
              "additionalProperties": false,
              "required": ["at", "does", "used", "callers", "differs"],
              "properties": {
                "at": RANGE_ITEM,
                "does": {"type": "string"},
                "used": {"type": "string"},
                "callers": {"type": "array", "items": LOCATION_ITEM},
                "differs": {"type": "string"}
              }
            }
          },
          "designs": {"type": "array", "items": LOCATION_ITEM}
        }
      }
    }
  }
}`))

// rangeSchema is the schema of a cited range.
const rangeSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["path", "line", "lines"],
  "properties": {"path": {"type": "string"}, "line": {"type": "integer"}, "lines": {"type": "integer"}}
}`

func validateCandidates(lines map[string]int, added map[string]map[int]bool, docs map[string]bool, classify func(string) pathclass.Class, candidates []issue.Candidate) (kept []issue.Candidate, problems []string) {
	if len(candidates) == 0 {
		return candidates, nil
	}
	if len(candidates) > 15 {
		return nil, []string{"candidates: report at most fifteen"}
	}
	const badRange = ": use a range of 1 to 40 lines inside the file"
	var siteProblems []string
	cited := map[string]bool{}
	for i, c := range candidates {
		field := fmt.Sprintf("candidates[%d]", i)
		cited[c.Added.Path] = true
		if !answers.ValidRange(c.Added, lines[c.Added.Path]) {
			problems = append(problems, field+".added"+badRange)
		} else if !rangeHasLine(c.Added, added[c.Added.Path], true) {
			problems = append(problems, field+".added: the range must include an added line")
		}
		if !answers.SingleLine(c.Does) {
			problems = append(problems, field+".does: describe the responsibility in one line")
		}
		if len(c.Sites) < 1 || len(c.Sites) > 5 {
			problems = append(problems, field+".sites: report one to five sites")
		}
		if len(c.Designs) > 3 {
			problems = append(problems, field+".designs: report at most three design locations")
		}
		for j, at := range c.Designs {
			cited[at.Path] = true
			if !docs[at.Path] || !answers.ValidLocation(at, lines) {
				problems = append(problems, fmt.Sprintf("%s.designs[%d]: cite an existing line in configured documentation", field, j))
			}
		}
		var sites []issue.Site
		for j, site := range c.Sites {
			field := fmt.Sprintf("%s.sites[%d]", field, j)
			cited[site.At.Path] = true
			if !answers.ValidRange(site.At, lines[site.At.Path]) {
				problems = append(problems, field+".at"+badRange)
			} else {
				before := len(siteProblems)
				class := classify(site.At.Path)
				if !rangeHasLine(site.At, added[site.At.Path], false) && class != pathclass.Code && class != pathclass.Tests {
					siteProblems = append(siteProblems, field+".at: a wholly added site must cite a distinct implementation or shared test in the configured code or test paths")
				}
				if overlaps(site.At, c.Added) {
					siteProblems = append(siteProblems, field+".at: the site must not overlap the candidate's added range")
				}
				if len(siteProblems) == before {
					sites = append(sites, site)
				}
			}
			if !answers.SingleLine(site.Does) || !answers.SingleLine(site.Used) || !answers.SingleLine(site.Differs) {
				problems = append(problems, field+": does, used and differs each need one line")
			}
			if len(site.Callers) > 5 {
				problems = append(problems, field+".callers: report at most five callers")
			}
			for k, at := range site.Callers {
				cited[at.Path] = true
				if !answers.ValidLocation(at, lines) {
					problems = append(problems, fmt.Sprintf("%s.callers[%d]: cite an existing line", field, k))
				}
			}
		}
		if len(sites) > 0 {
			c.Sites = sites
			kept = append(kept, c)
		}
	}
	if len(problems) == 0 && len(kept) > 0 {
		return kept, nil
	}
	problems = append(problems, siteProblems...)
	if len(siteProblems) > 0 {
		for _, path := range slices.Sorted(maps.Keys(cited)) {
			if ranges := formatAddedRanges(added[path]); ranges != "" {
				problems = append(problems, fmt.Sprintf("added lines in `%s`: %s", path, ranges))
			}
		}
	}
	return nil, problems
}

func overlaps(a, b issue.Range) bool {
	return a.Path == b.Path && a.Line < b.Line+b.Lines && b.Line < a.Line+a.Lines
}

// A range may include both added and existing lines, so either side may cite it.
func rangeHasLine(r issue.Range, added map[int]bool, wantAdded bool) bool {
	for i := range r.Lines {
		if added[r.Line+i] == wantAdded {
			return true
		}
	}
	return false
}

func formatAddedRanges(added map[int]bool) string {
	var lines []int
	for line, isAdded := range added {
		if isAdded {
			lines = append(lines, line)
		}
	}
	slices.Sort(lines)
	var ranges []string
	for i := 0; i < len(lines); {
		start, end := lines[i], lines[i]
		i++
		for i < len(lines) && lines[i]-end == 1 {
			end = lines[i]
			i++
		}
		if start == end {
			ranges = append(ranges, fmt.Sprint(start))
		} else {
			ranges = append(ranges, fmt.Sprintf("%d-%d", start, end))
		}
	}
	return strings.Join(ranges, ", ")
}
