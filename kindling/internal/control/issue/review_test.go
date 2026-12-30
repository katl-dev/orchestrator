package issue

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// Publication used to clip the last refutations when the review filled the
// display. Every checker reason must survive the actual comment limit.
func TestPublishedReviewRetainsEveryRefutation(t *testing.T) {
	r := reviewWithLongRefutations()
	comment := (Display{Body: RenderReview(r), Marker: KeyMarker(KindReview, "test")}).Text()
	if len(comment) > MaxCommentBody || strings.Count(comment, "**Reason:**") != len(r.Refuted) {
		t.Fatalf("comment is %d bytes and contains %d reasons", len(comment), strings.Count(comment, "**Reason:**"))
	}
	for _, finding := range r.Refuted {
		if !strings.Contains(comment, finding.Reason) {
			t.Errorf("comment lost reason %q", finding.Reason)
		}
	}
}

// Full bodies or a fixed allowance can crowd out locations. The body budget
// also needs to leave room for the checker reasons in a full review.
func TestPublishedReviewRetainsEveryDroppedNit(t *testing.T) {
	review := reviewWithLongRefutations()
	review.Nits = ReviewNits{Status: NitDropped, Reason: "Required CI failed on the nit edit in lint."}
	for _, refuted := range review.Refuted {
		review.Findings = append(review.Findings, Finding{
			Path:        refuted.Path,
			Line:        refuted.Line,
			Body:        strings.Repeat("文", 8000),
			Disposition: reviewpolicy.Nit,
		})
	}
	for _, carried := range []bool{false, true} {
		t.Run(fmt.Sprintf("carried=%t", carried), func(t *testing.T) {
			r := review
			if carried {
				r.Carried = &CarriedReview{From: "previous", Note: "Restored the approved head.", Origin: "original"}
			}
			comment := (Display{Body: RenderReview(r), Marker: KeyMarker(KindReview, "test")}).Text()
			if len(comment) > MaxCommentBody || !utf8.ValidString(comment) {
				t.Fatalf("comment is %d bytes with UTF-8 validity %t", len(comment), utf8.ValidString(comment))
			}
			if !strings.Contains(comment, r.Nits.Reason) {
				t.Errorf("comment lost drop reason %q", r.Nits.Reason)
			}
			for _, finding := range r.Findings {
				location := fmt.Sprintf("\n- `%s…:%d`\n", finding.Path[:512], finding.Line)
				if !strings.Contains(comment, location) {
					t.Errorf("dropped-nit section lost location on line %d", finding.Line)
				}
			}
			if !carried {
				for _, finding := range r.Refuted {
					if !strings.Contains(comment, finding.Reason) {
						t.Errorf("comment lost refutation reason %q", finding.Reason)
					}
				}
			}
		})
	}
}

func reviewWithLongRefutations() Review {
	r := Review{Summary: strings.Repeat("é", 2000)}
	for i := 1; i <= 30; i++ {
		r.Refuted = append(r.Refuted, RefutedFinding{
			Location: ledger.Location{Path: strings.Repeat("directory/", 84) + "file.go", Line: i},
			Body:     strings.Repeat("文", 4000),
			Reason:   fmt.Sprintf("The cited branch cannot reach operation %d.", i),
		})
	}
	return r
}
