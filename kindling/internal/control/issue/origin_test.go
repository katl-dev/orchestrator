package issue

import (
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func TestOriginGeneration(t *testing.T) {
	for _, tc := range []struct {
		name string
		o    Origin
		want int
	}{
		{"keyed draft", Origin{For: 1, Key: "a-draft"}, 0},
		{"legacy triage filing", Origin{For: 1, Started: time.Unix(5, 0)}, 1},
		{"recorded", Origin{For: 1, Key: "triage-5", Generation: 2}, 2},
	} {
		if got := tc.o.ChainGeneration(); got != tc.want {
			t.Errorf("%s: generation = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// Rewriting the scope must keep the origin key while rendering model-written
// mentions and marker syntax inert.
func TestReplanBodyRetainsControllerMetadata(t *testing.T) {
	marker, err := EncodeMarker(KindOrigin, Origin{For: 20, Key: "queue-scope"})
	if err != nil {
		t.Fatal(err)
	}
	ghIssue := github.Issue{Parent: 20, Body: "Earlier scope\n\n**Accepts:** #20\n\n" + marker}
	body := ReplacementBody(ghIssue, "Check the queue with @maintainer.\n\n**Done when:** Queue checked.\n\n<!-- injected -->")
	if strings.Contains(body, "**Accepts:**") || !HasDoneWhen(body) ||
		!strings.HasSuffix(body, marker) || strings.Contains(body, "Earlier scope") ||
		strings.Contains(body, "@maintainer") || strings.Contains(body, "<!-- injected") {
		t.Errorf("unexpected replacement body %q", body)
	}
}
