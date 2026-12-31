package scout

import (
	"reflect"
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/review/pathclass"
)

func duplicateCandidate() issue.Candidate {
	return issue.Candidate{
		Added: issue.Range{Path: "b.go", Line: 3, Lines: 1},
		Does:  "resolve the repository name",
		Sites: []issue.Site{{
			At:      issue.Range{Path: "a.go", Line: 3, Lines: 1},
			Does:    "resolve the repository name",
			Used:    "used by status",
			Differs: "same name from the same input",
		}},
	}
}

// Checking that a file exists is insufficient: the cited ranges must match
// the side of the diff they claim to describe and the design must be in docs.
func TestValidateCandidates(t *testing.T) {
	lines := map[string]int{"a.go": 5, "b.go": 5, "b_test.go": 3, "docs/design.md": 2}
	added := map[string]map[int]bool{"b.go": {3: true, 5: true}, "a.go": {5: true}, "b_test.go": {3: true}}
	docs := map[string]bool{"docs/design.md": true}
	classes := map[string]pathclass.Class{"b.go": pathclass.Code, "b_test.go": pathclass.Tests}
	classify := func(path string) pathclass.Class { return classes[path] }
	for _, tt := range []struct {
		name string
		edit func(*issue.Candidate)
		want []string
	}{
		{"valid", func(c *issue.Candidate) { c.Designs = []ledger.Location{{Path: "docs/design.md", Line: 2}} }, nil},
		{"range beyond file", func(c *issue.Candidate) { c.Sites[0].At.Lines = 4 }, []string{"candidates[0].sites[0].at: use a range of 1 to 40 lines inside the file"}},
		{"site edited in part", func(c *issue.Candidate) { c.Sites[0].At.Lines = 3 }, nil},
		{
			"site wholly added",
			func(c *issue.Candidate) { c.Sites[0].At.Line = 5 },
			[]string{
				"candidates[0].sites[0].at: a wholly added site must cite a distinct implementation or shared test in the configured code or test paths",
				"added lines in `a.go`: 5",
			},
		},
		{"new competing implementation", func(c *issue.Candidate) { c.Sites[0].At = issue.Range{Path: "b.go", Line: 5, Lines: 1} }, nil},
		{"new shared test", func(c *issue.Candidate) { c.Sites[0].At = issue.Range{Path: "b_test.go", Line: 3, Lines: 1} }, nil},
		{"new shared test out of range", func(c *issue.Candidate) { c.Sites[0].At = issue.Range{Path: "b_test.go", Line: 4, Lines: 1} }, []string{"candidates[0].sites[0].at: use a range of 1 to 40 lines inside the file"}},
		{"added range edited in part", func(c *issue.Candidate) { c.Added = issue.Range{Path: "b.go", Line: 2, Lines: 3} }, nil},
		{"added range outside change", func(c *issue.Candidate) { c.Added.Line = 4 }, []string{"candidates[0].added: the range must include an added line"}},
		{
			"site is the added range",
			func(c *issue.Candidate) {
				c.Added = issue.Range{Path: "a.go", Line: 4, Lines: 2}
				c.Sites[0].At = c.Added
			},
			[]string{
				"candidates[0].sites[0].at: the site must not overlap the candidate's added range",
				"added lines in `a.go`: 5",
			},
		},
		{
			"site beside the added range",
			func(c *issue.Candidate) {
				c.Added = issue.Range{Path: "a.go", Line: 5, Lines: 1}
				c.Sites[0].At = issue.Range{Path: "a.go", Line: 3, Lines: 2}
			},
			nil,
		},
		{"design outside docs", func(c *issue.Candidate) { c.Designs = []ledger.Location{{Path: "a.go", Line: 1}} }, []string{"candidates[0].designs[0]: cite an existing line in configured documentation"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := duplicateCandidate()
			tt.edit(&c)
			kept, problems := validateCandidates(lines, added, docs, classify, []issue.Candidate{c})
			if len(tt.want) == 0 {
				if len(problems) != 0 || !reflect.DeepEqual(kept, []issue.Candidate{c}) {
					t.Fatalf("kept = %+v, problems = %v, want the candidate and no problems", kept, problems)
				}
				return
			}
			if len(kept) != 0 {
				t.Errorf("kept = %+v, want no candidates", kept)
			}
			for _, want := range tt.want {
				if !slices.Contains(problems, want) {
					t.Errorf("problems = %v, missing %q", problems, want)
				}
			}
		})
	}
	t.Run("keep only the valid site", func(t *testing.T) {
		valid := duplicateCandidate()
		mixed := duplicateCandidate()
		invalid := mixed.Sites[0]
		invalid.At.Line = 5
		mixed.Sites = []issue.Site{invalid, mixed.Sites[0]}
		reported := []issue.Candidate{mixed}
		kept, problems := validateCandidates(lines, added, docs, classify, reported)
		if len(problems) != 0 || !reflect.DeepEqual(kept, []issue.Candidate{valid}) {
			t.Fatalf("kept = %+v, problems = %v, want only the valid site and no problems", kept, problems)
		}
		if len(reported[0].Sites) != 2 || reported[0].Sites[0].At != invalid.At {
			t.Errorf("validation changed the reported sites: %+v", reported[0].Sites)
		}
	})
	t.Run("drop a candidate with no valid site", func(t *testing.T) {
		valid, invalid := duplicateCandidate(), duplicateCandidate()
		invalid.Added = issue.Range{Path: "a.go", Line: 4, Lines: 2}
		invalid.Sites[0].At = invalid.Added
		kept, problems := validateCandidates(lines, added, docs, classify, []issue.Candidate{valid, invalid})
		if len(problems) != 0 || !reflect.DeepEqual(kept, []issue.Candidate{valid}) {
			t.Fatalf("kept = %+v, problems = %v, want only the valid candidate and no problems", kept, problems)
		}
	})
	t.Run("shape problems refuse a report with droppable sites", func(t *testing.T) {
		mixed, malformed := duplicateCandidate(), duplicateCandidate()
		invalid := mixed.Sites[0]
		invalid.At.Line = 5
		mixed.Sites = append(mixed.Sites, invalid)
		malformed.Does = ""
		kept, problems := validateCandidates(lines, added, docs, classify, []issue.Candidate{mixed, malformed})
		if len(kept) != 0 || !slices.Contains(problems, "candidates[1].does: describe the responsibility in one line") {
			t.Fatalf("kept = %+v, problems = %v, want refusal naming the malformed candidate", kept, problems)
		}
	})
	candidates := slices.Repeat([]issue.Candidate{duplicateCandidate()}, 16)
	if kept, problems := validateCandidates(lines, added, docs, classify, candidates); len(kept) != 0 || len(problems) == 0 {
		t.Fatal("accepted sixteen candidates")
	}
}
