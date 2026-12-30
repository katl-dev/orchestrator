package control

// The review job's own types are its own, so the tests here that script its
// agents write results in the templates' shape and run the job itself to read
// what it stores or briefs.

import (
	"context"
	"log/slog"
	"maps"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/judges"
	reviewjob "github.com/katl-dev/orchestrator/kindling/internal/control/jobs/review"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
)

// Deliberate duplication: templateReview, templateFinding and templateCheck in
// jobs/review/result.go read what these write. The roles' templates validate
// both. Join them if another package needs to build these results.
type templateReview struct {
	Summary      string            `json:"summary"`
	Findings     []templateFinding `json:"findings"`
	OpenDecision *string           `json:"open_decision"`
}

type templateFinding struct {
	Question    reviewpolicy.Question    `json:"question"`
	At          ledger.Location          `json:"at"`
	Origin      reviewpolicy.Origin      `json:"origin"`
	Trigger     reviewpolicy.Trigger     `json:"trigger"`
	Consequence reviewpolicy.Consequence `json:"consequence"`
	Effect      string                   `json:"effect"`
	OnMain      string                   `json:"on_main"`
	Elsewhere   []ledger.Location        `json:"elsewhere"`
	Evidence    string                   `json:"evidence"`
	Edit        []issue.TemplateLineEdit `json:"edit"`
	Title       string                   `json:"title"`
	DoneWhen    string                   `json:"done_when"`
	Carries     *string                  `json:"carries"`
}

type templateCheck struct {
	Finding     string                   `json:"finding"`
	Holds       string                   `json:"holds"`
	Reason      string                   `json:"reason"`
	Origin      reviewpolicy.Origin      `json:"origin"`
	Trigger     reviewpolicy.Trigger     `json:"trigger"`
	Consequence reviewpolicy.Consequence `json:"consequence"`
	Confirmed   []ledger.Location        `json:"confirmed"`
	Duplicate   *string                  `json:"duplicate"`
	Group       *string                  `json:"group"`
}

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

// scriptedRun lends a review job a head whose every file has a hundred lines
// and no changes, and answers its turns in order.
//
// Deliberate duplication: reviewRun in jobs/review lends the job the same, for
// tests of its behaviour. This one only stores or briefs for tests of the loop.
type scriptedRun struct {
	jobs.Context
	jobs.Work
	replies []string
	turns   []string
}

func (r *scriptedRun) Open(context.Context, string) (jobs.Work, error) { return r, nil }

func (r *scriptedRun) WithSlot(_ context.Context, fn func(jobs.Slot) error) error { return fn(r) }

func (r *scriptedRun) Ask(_ context.Context, _ jobs.Work, _ *ledger.Attempt, t jobs.Turn) (jobs.Reply, error) {
	r.turns = append(r.turns, t.Text)
	if len(r.turns) > len(r.replies) {
		return jobs.Reply{Outcome: ledger.OutcomeFailed, Detail: "not scripted"}, nil
	}
	return jobs.Reply{Result: []byte(r.replies[len(r.turns)-1]), Session: "s"}, nil
}

func (*scriptedRun) Dir() string   { return "" }
func (*scriptedRun) EnvID() string { return "" }

func (*scriptedRun) Diff(context.Context, string, string) (string, error)         { return "", nil }
func (*scriptedRun) ChangesSince(context.Context, string, string) (string, error) { return "", nil }

func (*scriptedRun) BlobLines(context.Context, string, string) ([]string, bool, error) {
	return strings.SplitAfter(strings.Repeat("line\n", 100), "\n")[:100], true, nil
}

// storedReview is the review the job stores for the findings and their checks.
func storedReview(t *testing.T, findings []templateFinding, checks []templateCheck, earlier *issue.Review) issue.Review {
	t.Helper()
	cfg := &config.Config{
		Roles: map[string]config.RoleSpec{
			config.RoleReviewer: {Profiles: []string{"one/a/low"}},
			config.RoleChecker:  {Profiles: []string{"two/c/low"}},
		},
		Templates: map[string]*roles.Template{config.RoleReviewer: reviewerTemplate, config.RoleChecker: checkerTemplate},
	}
	get := func() *config.Config { return cfg }
	run := &scriptedRun{replies: []string{mustJSON(templateReview{Summary: "s", Findings: findings}), checkResultJSON(checks...)}}
	// A design takes no follow-ups, so this is an ordinary issue's review, and
	// it needs nothing of the loop beyond these.
	job := reviewjob.New(get, func() string { return "main" }, slog.New(slog.DiscardHandler), judges.New(get), run, loopless{}, loopless{}, loopless{})
	o := issue.Snapshot{Issue: openIssue(), PR: githubtest.OpenPR("merged-head", true), Review: earlier}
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
	found := reviewResultJSON(ledger.OutcomeChanges, blockingAt("a.go", 1, issue.GroundRegression, 0))
	run := &scriptedRun{replies: []string{found, confirmReview(found)}}
	job := reviewjob.New(get, f.s.defaultRef, f.s.log, judges.New(get), run, text, f.s, f.s.filer)
	if _, err := job.Run(t.Context(), run, o); err != nil {
		t.Fatal(err)
	}
	if len(run.turns) != 2 {
		t.Fatalf("%d turns, want the finder's and the checker's: %q", len(run.turns), run.turns)
	}
	return run.turns[0], run.turns[1]
}

// reviewText is what the review's briefs take from the loop.
//
// Deliberate duplication: issueText in jobs/review names the same methods. Join
// them if the job has to export the interface.
type reviewText interface {
	IssueText(ctx context.Context, o issue.Snapshot) (string, error)
	PlanHistory(ctx context.Context, n int, plan *issue.Plan, head string) issue.PlanHistory
	OpenDependants(ctx context.Context, n int) ([]github.Issue, error)
	Render(login, text string) (string, bool)
	WriteOpenBlockerChains(b *brief.Brief, drafts []issue.Draft)
}

// loopless has an empty issue and refuses no draft.
type loopless struct{ reviewText }

func (loopless) IssueText(context.Context, issue.Snapshot) (string, error) { return "", nil }

func (loopless) PlanHistory(context.Context, int, *issue.Plan, string) issue.PlanHistory {
	return issue.PlanHistory{}
}

func (loopless) PreviewArchitectureDrafts(context.Context, *issue.Snapshot) ([]issue.Draft, error) {
	return nil, nil
}

func (loopless) CheckDraft(context.Context, int, issue.Draft) (string, error) { return "", nil }

func (loopless) CheckDraftCount(int) error { return nil }
