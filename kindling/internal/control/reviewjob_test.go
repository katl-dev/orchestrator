package control

// The review job's own types are its own, so the tests here that script its
// agents run the job itself to read what it briefs.

import (
	"context"
	"maps"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/judges"
	reviewjob "github.com/katl-dev/orchestrator/kindling/internal/control/jobs/review"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Deliberate duplication: followUpDrafts in jobs/review/judge.go selects the
// same drafts. Join them if anything outside the job needs the selection.
func followUpDrafts(findings []issue.Finding) []issue.Draft {
	var drafts []issue.Draft
	for _, f := range findings {
		if f.FilesFollowUp() {
			drafts = append(drafts, *f.Draft)
		}
	}
	return drafts
}

// briefs returns what the job asks the finder and the checker of o's head.
func briefs(t *testing.T, f *fixture, text reviewText, o issue.Snapshot) (finder, checker string) {
	t.Helper()
	// The roles are changed on a copy, which leaves the fixture's loop as it is.
	cfg := *f.s.config()
	cfg.Roles = maps.Clone(cfg.Roles)
	if cfg.Roles == nil {
		cfg.Roles = map[string]config.RoleSpec{}
	}
	cfg.Roles[o.ReviewRole()] = config.RoleSpec{Profiles: []string{"one/a/low"}}
	cfg.Roles[config.RoleChecker] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	get := func() *config.Config { return &cfg }
	found := jobstest.ReviewResultJSON(ledger.OutcomeChanges, jobstest.BlockingAt("a.go", 1, issue.GroundRegression, 0))
	run := &jobstest.Context{Answer: jobstest.Replies(found, jobstest.ConfirmReview(found))}
	job := reviewjob.New(get, f.s.id.defaultRef, f.s.log, judges.New(get), jobstest.Head{}, text, f.s.reader.Consolidation, f.s.filer, f.s.gh)
	if _, err := job.Run(t.Context(), run, o); err != nil {
		t.Fatal(err)
	}
	if len(run.Turns) != 2 {
		t.Fatalf("%d turns, want the finder's and the checker's: %+v", len(run.Turns), run.Turns)
	}
	return run.Turns[0].Text, run.Turns[1].Text
}

// reviewText is what the review's briefs take from the loop.
//
// Deliberate duplication: issueText in jobs/review names the same methods. Join
// them if the job has to export the interface.
type reviewText interface {
	IssueText(ctx context.Context, o issue.Snapshot) (string, error)
	PlanHistory(ctx context.Context, n int, plan *issue.Plan, head string) issue.PlanHistory
	Render(login, text string) (string, bool)
	WriteOpenBlockerChains(b *brief.Brief, drafts []issue.Draft)
}
