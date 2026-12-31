package spread

import (
	"maps"
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/issues"
)

// Related issues get the first places even without a text match. Duplicates
// and unadmitted numbers must not use up places ahead of ranked matches.
func TestCoverageMatchesSelection(t *testing.T) {
	query := issues.Text{Title: "Parser defaults", Body: "settings reload"}
	corpus := map[int]issues.Text{
		11: {Title: "Parser defaults"},
		19: {Title: "Parser defaults"},
		27: {Title: "Parser defaults"},
		38: {Title: "Parser defaults"},
		44: {Title: "Parser defaults"},
		70: query,
		90: {Title: "Archive reports"},
	}
	got := CoverageMatches(issues.NewScorer(corpus), corpus, query, []int{99, 90, 90}, issues.MatchFloor)
	if want := []int{90, 70, 11, 19, 27}; !slices.Equal(got, want) {
		t.Fatalf("offered issues = %v, want %v", got, want)
	}
}

// A fixed floor would ignore one of these calls. Applying the floor to
// related issues would drop the issue that has no text in common.
func TestCoverageMatchesFloor(t *testing.T) {
	query := issues.Text{Title: "Parser defaults"}
	corpus := map[int]issues.Text{
		7: {Title: "Parser errors"},
		8: {Title: "Archive reports"},
	}
	scorer := issues.NewScorer(corpus)
	partial := scorer.Rank(query, -1)[0]
	if partial.Number != 7 || partial.Score <= 0 || partial.Score >= 1 {
		t.Fatalf("expected issue 7 to be a partial match, got %+v", partial)
	}
	for _, tc := range []struct {
		name  string
		floor float64
		want  []int
	}{
		{name: "below", floor: partial.Score / 2, want: []int{8, 7}},
		{name: "above", floor: (partial.Score + 1) / 2, want: []int{8}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := CoverageMatches(scorer, corpus, query, []int{8}, tc.floor)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("offered issues = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRenderCoverageQueries(t *testing.T) {
	const end = "pinned"
	t.Run("window members", func(t *testing.T) {
		// The display key omits Members, which would erase the only matching terms.
		key := Key{Measure: GainSet, Class: Code}.WithMembers([]Name{
			{Path: "parser/lexer.go"},
			{Path: "parser/tokens.go"},
		})
		input := ReviewEvidence{End: end, Window: []WindowReviewCandidate{{ID: "members", Key: key}}}
		corpus := map[int]issues.Text{17: {Body: "parser/lexer.go parser/tokens.go"}}
		_, context, err := input.Render(corpus, issues.MatchFloor)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := context.Candidates[0].Matches, (map[int]bool{17: true}); !maps.Equal(got, want) {
			t.Fatalf("offered issues = %v, want %v", got, want)
		}
	})
	t.Run("author decision", func(t *testing.T) {
		// Using the repeated-edit title would offer issue 18 in place of issue 17.
		input := ReviewEvidence{
			End: end,
			Head: &Head{
				Revision: end,
				Candidates: []Candidate{{
					ID:       "author",
					Kind:     AuthorDecision,
					Decision: "Normalize parser defaults",
					Edit:     Edit{Before: "hydrate", After: "serializer"},
				}},
			},
		}
		corpus := map[int]issues.Text{
			17: {Title: "Normalize parser defaults"},
			18: {Title: "hydrate serializer"},
		}
		_, context, err := input.Render(corpus, issues.MatchFloor)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := context.Candidates[0].Matches, (map[int]bool{17: true}); !maps.Equal(got, want) {
			t.Fatalf("offered issues = %v, want %v", got, want)
		}
	})
}
