package rebase

import (
	"context"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

type issueOnly struct{ issueText }

func (issueOnly) IssueText(context.Context, issue.Snapshot) (string, error) { return "", nil }

// Only the author handles an escalated conflict with the follow-ups in force
// to replace; the resolver's result has no field for them.
func TestConflictBriefShowsFollowUpsOnlyToTheAuthor(t *testing.T) {
	o := issue.Snapshot{PR: &github.PR{}, FollowUps: []issue.Draft{{Key: "lease", Kind: issue.DraftTask, Title: "Expire leases", Body: "Expire them."}}}
	for _, escalated := range []bool{true, false} {
		r := &rebasing{Job: &Job{base: func() string { return "origin/main" }, text: issueOnly{}}, o: o, st: &state{Escalated: escalated}}
		brief, err := r.conflictBrief(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(brief, "Follow-ups in force"); got != escalated {
			t.Errorf("escalated %v: brief shows follow-ups in force: %v", escalated, got)
		}
	}
}
