package observe

import (
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/status"
)

// A replacement PR has its own denominator. Stored structure findings have no
// effect on scout statistics, including on PRs with scout reports.
func TestArchitectureStatsAcrossPullRequests(t *testing.T) {
	finding := issue.DisplayRecord[issue.Review]{Value: issue.Review{Findings: []issue.Finding{{Severity: "structure"}}}}
	nonempty := issue.DisplayRecord[issue.ScoutReport]{Value: issue.ScoutReport{Candidates: []issue.Candidate{duplicateCandidate()}}}
	doc := issue.Document{
		Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.ReviewRow(config.RoleArchitecture, ledger.OutcomeMore, "", decidetest.WithStarted(decidetest.PlanStarted))}},
		PullRequests: map[int]issue.PullRequestRecords{
			70: {
				Scouts:        []issue.DisplayRecord[issue.ScoutReport]{nonempty, {}},
				Architectures: []issue.DisplayRecord[time.Time]{{Value: decidetest.PlanStarted}},
				Reviews:       []issue.DisplayRecord[issue.Review]{finding},
			},
			71: {Scouts: []issue.DisplayRecord[issue.ScoutReport]{nonempty}, Reviews: []issue.DisplayRecord[issue.Review]{finding}},
			72: {Reviews: []issue.DisplayRecord[issue.Review]{finding}},
		},
	}
	want := status.ArchitectureStats{ScoutRuns: 3, EmptyScoutRuns: 1, ScoutedPRs: 2, More: 1}
	if got := architectureStats(doc); got != want {
		t.Errorf("architecture stats = %+v, want %+v", got, want)
	}
}

func duplicateCandidate() issue.Candidate {
	return issue.Candidate{Added: issue.Range{Path: "b.go", Line: 3, Lines: 1}}
}
