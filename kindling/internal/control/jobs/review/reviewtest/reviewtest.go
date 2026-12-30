// Package reviewtest runs the review job over scripted results, for tests that
// start from the review it stores.
package reviewtest

import (
	"context"
	"log/slog"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/judges"
	reviewjob "github.com/katl-dev/orchestrator/kindling/internal/control/jobs/review"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
	"github.com/katl-dev/orchestrator/roles"
)

// Reviewer and Checker are the templates the job's two roles answer in.
var (
	Reviewer = load("reviewer")
	Checker  = load("checker")
)

func load(name string) *roles.Template {
	tmpl, err := roles.Load(name)
	if err != nil {
		panic(err)
	}
	return tmpl
}

// Stored is the review the job stores for the findings and their checks.
func Stored(t testing.TB, findings []jobstest.ReviewFinding, checks []jobstest.ReviewCheck, earlier *issue.Review) issue.Review {
	t.Helper()
	cfg := &config.Config{
		Roles: map[string]config.RoleSpec{
			config.RoleReviewer: {Profiles: []string{"one/a/low"}},
			config.RoleChecker:  {Profiles: []string{"two/c/low"}},
		},
		Templates: map[string]*roles.Template{config.RoleReviewer: Reviewer, config.RoleChecker: Checker},
	}
	get := func() *config.Config { return cfg }
	run := &jobstest.Context{Answer: jobstest.Replies(
		jobstest.JSON(jobstest.ReviewResult{Summary: "s", Findings: findings}),
		jobstest.CheckResultJSON(checks...),
	)}
	// A design takes no follow-ups, so this is an ordinary issue's review, and
	// it needs nothing of the loop beyond these.
	job := reviewjob.New(get, func() string { return "main" }, slog.New(slog.DiscardHandler), judges.New(get), jobstest.Head{}, noText{}, noDrafts{}, noDrafts{}, nil)
	o := issue.Snapshot{Issue: decidetest.OpenIssue(), PR: githubtest.OpenPR("merged-head", true), Review: earlier}
	update, err := job.Run(t.Context(), run, o)
	if err != nil {
		t.Fatal(err)
	}
	var doc issue.Document
	if err := update.Apply(o.Issue.Number, &doc); err != nil {
		t.Fatal(err)
	}
	r := doc.PullRequests[o.PR.Number].LatestReview()
	if r == nil {
		t.Fatalf("no review stored: %+v", update)
	}
	return *r
}

// noText is an empty issue with no plan history.
type noText struct{}

func (noText) IssueText(context.Context, issue.Snapshot) (string, error) { return "", nil }

func (noText) PlanHistory(context.Context, int, *issue.Plan, string) issue.PlanHistory {
	return issue.PlanHistory{}
}

// noDrafts previews nothing and refuses no draft.
type noDrafts struct{}

func (noDrafts) PreviewArchitectureDrafts(context.Context, *issue.Snapshot) ([]issue.Draft, error) {
	return nil, nil
}

func (noDrafts) CheckDraft(context.Context, int, issue.Draft) (string, error) { return "", nil }
func (noDrafts) CheckDraftCount(int) error                                    { return nil }

func (noText) Render(_, text string) (string, bool) { return text, true }

func (noText) WriteOpenBlockerChains(*brief.Brief, []issue.Draft) {}
