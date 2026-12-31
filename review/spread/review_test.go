package spread

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/issues"
)

// Cutting the serialized file would lose the last candidate or its matches.
// Cutting an entire candidate first would hide its citation identifiers.
func TestArchitectureEvidenceKeepsIdentifiersWithinBudget(t *testing.T) {
	const end = "pinned"
	large := strings.Repeat(`"界`, MaxEvidenceBytes)
	corpus := map[int]issues.Text{17: {Title: "Parser default", Body: large}}
	for _, window := range []bool{false, true} {
		input := ReviewEvidence{End: end, Settings: Defaults()}
		if window {
			for _, id := range []string{"first", "last"} {
				input.Window = append(input.Window, WindowReviewCandidate{
					ID:      id,
					Key:     Key{Measure: Hot, Path: "parser.go"},
					Related: []int{17},
					Evidence: WindowEvidence{
						Count:       30,
						Denominator: 50,
						Threshold:   10,
						Changes: []ChangeEvidence{
							{ID: "1", Commit: "old", Paths: []PathEvidence{{ID: "1.1", Path: "parser.go", HunkEvidence: HunkEvidence{Lines: []string{large}}}}},
						},
					},
				})
			}
		} else {
			input.Head = &Head{Revision: end}
			for _, id := range []string{"first", "last"} {
				input.Head.Candidates = append(input.Head.Candidates, Candidate{
					ID:        id,
					FileCount: 2,
					Edit:      Edit{Before: "Parser", After: "default"},
					Sites:     []Site{{Path: "parser.go", After: large}, {Path: "other.go", Before: large}},
				})
			}
		}
		data, context, err := input.Render(corpus, issues.MatchFloor)
		if err != nil || !json.Valid(data) || len(data) > MaxEvidenceBytes {
			t.Fatalf("window %t rendered %d invalid bytes, err %v", window, len(data), err)
		}
		if len(context.Candidates) != 2 || context.Window != window {
			t.Fatalf("window %t got context %+v", window, context)
		}
		for _, c := range context.Candidates {
			if !bytes.Contains(data, []byte(c.ID)) || !bytes.Contains(data, []byte(c.Sites["1"])) {
				t.Fatalf("window %t lost identifiers for %s", window, c.ID)
			}
			if window && (!c.Matches[17] || c.WindowSites["1.1"].File != "parser.go") {
				t.Fatalf("window lost coverage or file identity for %s: %+v", c.ID, c)
			}
		}
	}
}
