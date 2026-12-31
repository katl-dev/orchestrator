package rebase

import (
	"context"
	"log/slog"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// cleanGit applies the head onto the base without conflicts. amended is the
// head after what was left in the worktree is folded in, and written the
// worktree's trees as the fixer's check sees them change.
type cleanGit struct {
	tree
	amended string
	trees   []string
}

func (*cleanGit) Rebase(context.Context, string, string) (bool, error) { return true, nil }
func (*cleanGit) Git(context.Context, string, []byte, ...string) (string, error) {
	return "base", nil
}
func (*cleanGit) Head(context.Context, string) (string, error)    { return "rebased", nil }
func (*cleanGit) Uncommit(context.Context, string, string) error  { return nil }
func (g *cleanGit) Amend(context.Context, string) (string, error) { return g.amended, nil }
func (*cleanGit) Discard(context.Context, string) error           { return nil }

func (g *cleanGit) WorktreeTree(context.Context, string) (string, error) {
	got := g.trees[0]
	g.trees = g.trees[1:]
	return got, nil
}

type failingOnce struct {
	*jobstest.Tree
	failed bool
}

func (t *failingOnce) Check(context.Context, []string, bool) (bool, string, error) {
	first := !t.failed
	t.failed = true
	return !first, "the build failed", nil
}

type plainText struct{ issueText }

func (plainText) IssueText(context.Context, issue.Snapshot) (string, error) { return "", nil }

func rebaseHead(t *testing.T, git *cleanGit, work jobs.Work) issue.Delivery {
	t.Helper()
	cfg := &config.Config{Roles: map[string]config.RoleSpec{config.RoleFixer: {Profiles: []string{"two/d/low"}}}}
	get := func() *config.Config { return cfg }
	mechanic := &author.Mechanic{
		Config:    get,
		Base:      func() string { return "origin/main" },
		Git:       jobstest.UnchangedTree{},
		CanResume: func(string) bool { return true },
		Drafts:    noDrafts{},
	}
	pr := &github.PR{Number: 70}
	pr.Head.SHA = "from"
	o := issue.Snapshot{
		Issue:  github.Issue{Number: 7},
		PR:     pr,
		Review: &issue.Review{Head: "from", Verdict: ledger.OutcomeApprove},
		Ledger: ledger.Ledger{Attempts: []ledger.Attempt{{Role: config.RoleImplementer, Profile: "two/c/low", Head: "from", Outcome: ledger.OutcomeDone}}},
	}
	c := &jobstest.Context{Tree: work, Answer: jobstest.Replies(`{"status":"done","commit_subject":"Repair"}`)}
	job := New(get, func() string { return "origin/main" }, func(string) bool { return true }, slog.New(slog.DiscardHandler), mechanic, nil, git, plainText{})

	update, err := job.Run(t.Context(), c, o)
	if err != nil {
		t.Fatal(err)
	}
	d, ok := update.(issue.Delivery)
	if !ok {
		t.Fatalf("update = %#v, want a delivery", update)
	}
	return d
}

type noDrafts struct{}

func (noDrafts) CheckResultDrafts(context.Context, int, string, []issue.Draft, int, []issue.Draft) (string, error) {
	return "", nil
}

// A clean rebase records the writer's profile on the new head and keeps the
// approval. Rejects attributing the head to nobody, or reviewing it again.
func TestCleanRebaseKeepsWriterAndReview(t *testing.T) {
	d := rebaseHead(t, &cleanGit{amended: "rebased"}, &jobstest.Tree{})

	row := d.Batch[d.Final]
	if row.Outcome != ledger.OutcomeRebased || row.Head != "rebased" || row.From != "from" || row.Profile != "two/c/low" || d.Expected != "from" {
		t.Errorf("delivery = %+v, want the rebase of the writer's head", d)
	}
	if d.Carry == nil || d.Carry.Source.Head != "from" {
		t.Errorf("carry = %+v, want the approval", d.Carry)
	}
}

// A fixer that leaves the files alone must not take credit for what the check
// left behind, while one that changes a file becomes the writer.
func TestRebaseAttributesMechanicalChangesToTheRightWriter(t *testing.T) {
	for _, tc := range []struct {
		name, after, writer string
	}{
		{"fixer leaves files alone", "checked", "two/c/low"},
		{"fixer changes a file", "repaired", "two/d/low"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			git := &cleanGit{amended: "amended", trees: []string{"checked", tc.after}}

			d := rebaseHead(t, git, &failingOnce{Tree: &jobstest.Tree{}})

			l := ledger.Ledger{Attempts: append([]ledger.Attempt{
				{Role: config.RoleImplementer, Profile: "two/c/low", Head: "from", Outcome: ledger.OutcomeDone},
			}, d.Batch...)}
			if got := l.Writer("amended"); got == nil || *got != tc.writer {
				t.Errorf("batch = %+v, want writer %s", d.Batch, tc.writer)
			}
			if d.Carry != nil {
				t.Errorf("carry = %+v, want no approval of an amended head", d.Carry)
			}
		})
	}
}
