package nits

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// fakeGit is a mirror in which the approved change touched a.go alone.
type fakeGit struct{}

func (fakeGit) Sync(context.Context) error { return nil }
func (fakeGit) BranchChanges(context.Context, string, string, []string) ([]string, error) {
	return []string{"a.go"}, nil
}
func (fakeGit) Amend(context.Context, string) (string, error) { return "", nil }
func (fakeGit) Changes(context.Context, string, string, []string) ([]string, error) {
	return nil, nil
}

func approved(head string) issue.Snapshot {
	pr := &github.PR{Number: 70, State: "open", Draft: true}
	pr.Head.SHA = head
	return issue.Snapshot{Issue: github.Issue{Number: 7, State: "open"}, PR: pr}
}

// underTest is the nit edit of an approved head with one nit.
func underTest() (*Job, issue.Snapshot) {
	cfg := &config.Config{Roles: map[string]config.RoleSpec{config.RoleImplementer: {Profiles: []string{"two/c/low"}}}}
	get := func() *config.Config { return cfg }
	mechanic := &author.Mechanic{Config: get, CanResume: func(string) bool { return true }, Halt: func() error { return nil }}
	o := approved("approved")
	o.Review = &issue.Review{
		Findings: []issue.Finding{{Location: ledger.Location{Path: "a.go", Line: 1}, Disposition: reviewpolicy.Nit}},
	}
	return New(get, func() string { return "origin/main" }, mechanic, fakeGit{}), o
}

// Reject reporting success, or staging a push, when the review that restoring
// a head would carry is no longer recorded.
func TestRestoreNitsWithoutItsReviewStagesNothing(t *testing.T) {
	o := approved("edited")
	o.Ledger.Attempts = []ledger.Attempt{{Nit: true, From: "approved", Head: "edited", Outcome: ledger.OutcomeDone}}
	update, err := NewRestore(fakeGit{}).Run(t.Context(), nil, o)
	if err != nil {
		t.Fatal(err)
	}

	var doc issue.Document
	err = update.Apply(7, &doc)

	if err == nil || !strings.Contains(err.Error(), "no carried nit review") {
		t.Fatalf("error = %v, want the missing review", err)
	}
	if doc.Push != nil || len(doc.Ledger.Attempts) != 0 {
		t.Fatalf("stored push %+v and ledger %+v, want neither", doc.Push, doc.Ledger.Attempts)
	}
}

// Reject dropping the nits of a resumed job because the shell its predecessor
// was working in no longer loads, which abandons the edit it had started.
func TestResumedNitsKeepWorkingWithoutTheShell(t *testing.T) {
	for _, resuming := range []bool{false, true} {
		j, o := underTest()
		c := &jobstest.Context{
			Resuming: resuming,
			Tree:     &jobstest.Tree{Unloadable: "broken"},
			Answer:   func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) { return jobs.Reply{}, jobs.ErrSuspended },
		}

		update, err := j.Run(t.Context(), c, o)

		if resuming && (len(c.Turns) != 1 || update != nil || !errors.Is(err, jobs.ErrSuspended)) {
			t.Errorf("resumed: %d turns, update %+v, err %v; want the agent asked again", len(c.Turns), update, err)
		}
		if !resuming && (len(c.Turns) != 0 || update == nil || err != nil) {
			t.Errorf("fresh: %d turns, update %+v; want the nits dropped", len(c.Turns), update)
		}
	}
}

// Reject recording dropped nits for a kindling that was told to stop, which
// records the stop as the nits' failure.
func TestStoppedNitsStoreNothing(t *testing.T) {
	j, o := underTest()
	ctx, cancel := context.WithCancel(t.Context())
	c := &jobstest.Context{Answer: func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) {
		cancel()
		return jobs.Reply{}, context.Canceled
	}}

	update, err := j.Run(ctx, c, o)

	if update != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("update %+v, err %v; want only the stop", update, err)
	}
}
