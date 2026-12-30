package decide

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/review/spread"
)

// Reject using the scout's incremental count as PR size, suppressing the
// first run (including on a replacement PR), or letting pending spread
// candidates bypass the size check.
func TestArchitectureRerunSize(t *testing.T) {
	pr := githubtest.OpenPR("current", true)
	earlier := &ledger.Attempt{Head: "earlier", PR: pr.Number}
	structure := &issue.Review{Findings: []issue.Finding{{Verified: &issue.VerifiedFinding{Question: reviewpolicy.QuestionStructure}}}}
	unverified := &issue.Review{Findings: []issue.Finding{{Severity: "structure"}}}
	for _, tt := range []struct {
		name       string
		latest     *ledger.Attempt
		review     *issue.Review
		addedSince int
		prLines    int
		rerunLines int
		want       ActionKind
	}{
		{"small later head", earlier, nil, 80, 100, 700, ActNone},
		{"small later head with spread alone", earlier, nil, 0, 100, 700, ActNone},
		{"verified structure finding", earlier, structure, 80, 100, 700, ActScout},
		{"unverified structure finding", earlier, unverified, 80, 100, 700, ActNone},
		{"at threshold", earlier, nil, 2, 700, 700, ActScout},
		{"above threshold with spread alone", earlier, nil, 0, 701, 700, ActArchReview},
		{"first head", nil, nil, 2, 0, 700, ActScout},
		{"first head of replacement PR", &ledger.Attempt{Head: "earlier", PR: pr.Number - 1}, nil, 2, 100, 700, ActScout},
		{"size check disabled", earlier, nil, 2, 2, 0, ActScout},
		{"judgment on current head", &ledger.Attempt{Head: "current", PR: pr.Number}, nil, 0, 100, 700, ActArchReview},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := Facts{
				Snapshot: issue.Snapshot{
					PR:           pr,
					LatestJudged: tt.latest,
					Review:       tt.review,
					SpreadHead:   spread.Head{Candidates: []spread.Candidate{{ID: "edit"}}},
				},
				Arch:       tt.latest,
				AddedSince: tt.addedSince,
				PRLines:    tt.prLines,
			}
			c := testCascade()
			c.Rules.MinAdded, c.Rules.RerunLines = 1, tt.rerunLines
			if got := c.architectureStep(o, "current").Kind; got != tt.want {
				t.Errorf("architecture step = %s, want %s", got, tt.want)
			}
		})
	}
}
