package recheck

import (
	"context"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/judges"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// fakeGit is a rebase whose interdiff is what it holds.
type fakeGit string

func (fakeGit) RevisionDiff(context.Context, string, string, string) (string, error) {
	return "before", nil
}

func (fakeGit) Diff(context.Context, string, string) (string, error) { return "current", nil }

func (g fakeGit) Interdiff(context.Context, string, string, string, string) (string, error) {
	return string(g), nil
}

type fakeText struct{}

func (fakeText) IssueText(context.Context, issue.Snapshot) (string, error) { return "the issue", nil }

// recheck runs the job on a head whose writer is one/a and whose earlier review
// is stored as review. It returns the attempt and the reviews stored after it.
func recheck(t *testing.T, interdiff, writerRole string, review issue.Review, answer string) (*jobstest.Context, ledger.Attempt, []issue.DisplayRecord[issue.Review]) {
	t.Helper()
	cfg := &config.Config{
		Models: map[string]config.Model{"one/a": {Family: "x"}, "two/c": {Family: "x"}, "two/d": {Family: "y"}},
		Roles:  map[string]config.RoleSpec{config.RoleRechecker: {Profiles: []string{"two/c/low"}}},
	}
	pr := &github.PR{Number: 70, State: "open"}
	pr.Head.SHA = "head"
	o := issue.Snapshot{
		Issue:  github.Issue{Number: 7, State: "open"},
		PR:     pr,
		Review: &review,
		Ledger: ledger.Ledger{Attempts: []ledger.Attempt{{Role: writerRole, Profile: "one/a/low", Head: "head", Outcome: ledger.OutcomeDone}}},
	}
	c := &jobstest.Context{Answer: func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) {
		return jobs.Reply{Result: []byte(answer)}, nil
	}}
	job := New(func() string { return "main" }, judges.New(func() *config.Config { return cfg }), fakeGit(interdiff), fakeText{})

	update, err := job.Run(t.Context(), c, o)
	if err != nil {
		t.Fatal(err)
	}
	var doc issue.Document
	doc.EditPR(70, func(p *issue.PullRequestRecords) {
		issue.AddRecord(&p.Reviews, review, 70, "earlier", issue.RenderReview(review))
	})
	if err := update.Apply(7, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Ledger.Attempts) != 1 {
		t.Fatalf("attempts = %+v, want one", doc.Ledger.Attempts)
	}
	return c, doc.Ledger.Attempts[0], doc.PullRequests[70].Reviews[1:]
}

const sameFamily = "**Same model family.** This judgment comes from the model family of `one/a/low`"

// Reject asking a model to judge an empty interdiff, and skipping it for a
// change: the first costs a model run to confirm nothing, the second carries a
// review over a change nobody read.
func TestRecheckSkipsTheModelOnlyForAnEmptyInterdiff(t *testing.T) {
	review := issue.Review{Head: "earlier", Verdict: ledger.OutcomeApprove, Profile: "two/c/low", Summary: "fine", Family: "same", Author: "one/a/low"}
	t.Run("empty", func(t *testing.T) {
		c, last, carried := recheck(t, "", config.RoleImplementer, review, "")

		if len(c.Turns) != 0 {
			t.Errorf("the model was asked %d times", len(c.Turns))
		}
		if last.Outcome != ledger.OutcomeHolds || !strings.Contains(last.Detail, "No model was asked") {
			t.Errorf("attempt = %+v, want holds without a model", last)
		}
		if len(carried) != 1 || carried[0].Value.Head != "head" || carried[0].Value.Carried == nil ||
			!strings.Contains(carried[0].Value.Carried.Note, "interdiff was empty") {
			t.Fatalf("reviews = %+v, want the review carried over to the head", carried)
		}
		// An unused other-family rechecker must not erase the original disclosure.
		if body := carried[0].Display.Body; !strings.Contains(body, sameFamily) {
			t.Errorf("carried review lost the same-family disclosure:\n%s", body)
		}
	})
	t.Run("not empty", func(t *testing.T) {
		c, last, carried := recheck(t, "changes", config.RoleImplementer, review, `{"verdict":"stale","summary":"the change moved"}`)

		if len(c.Turns) != 1 {
			t.Errorf("the model was asked %d times, want once", len(c.Turns))
		}
		if last.Outcome != ledger.OutcomeStale || len(carried) != 0 {
			t.Errorf("attempt = %+v, carried %d, want the model's verdict and no review carried", last, len(carried))
		}
	})
}

// A real holds verdict must replace the earlier review's family relation with
// the rechecker's relation to the writer of the current head.
func TestRecheckThatHoldsUpdatesModelFamilyDisclosure(t *testing.T) {
	review := issue.Review{Head: "earlier", Verdict: ledger.OutcomeApprove, Profile: "two/d/low", Summary: "fine"}

	_, _, carried := recheck(t, "changes", config.RoleFixer, review, `{"verdict":"holds","summary":"the change still holds"}`)

	if len(carried) != 1 {
		t.Fatalf("carried %d reviews, want one", len(carried))
	}
	if body := carried[0].Display.Body; !strings.Contains(body, "the change still holds") || !strings.Contains(body, sameFamily) {
		t.Errorf("carried review does not show the rechecker's judgment and disclosure:\n%s", body)
	}
}
