// Package jobstest lends a job what the loop would, scripted, so that a job is
// tested with no store, worktree or agent.
package jobstest

import (
	"context"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Context is a job's context and its slot.
type Context struct {
	Answer   func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) // every turn's reply
	Turns    []jobs.Turn                                          // those asked
	Tree     jobs.Work                                            // nil for a new Tree
	OpenErr  error                                                // what opening a tree fails with
	Resuming bool                                                 // the run continues a suspended one
}

func (c *Context) Open(context.Context, string) (jobs.Work, error) { return c.worktree() }

func (c *Context) Checkout(context.Context, string, bool) (jobs.Work, error) { return c.worktree() }

func (c *Context) worktree() (jobs.Work, error) {
	if c.OpenErr != nil {
		return nil, c.OpenErr
	}
	if c.Tree == nil {
		return &Tree{}, nil
	}
	return c.Tree, nil
}

func (c *Context) Resume(string, any) bool { return c.Resuming }

func (c *Context) Save(string, any) {}

func (c *Context) Stamp(*ledger.Attempt) {}

func (c *Context) WithSlot(_ context.Context, fn func(jobs.Slot) error) error { return fn(c) }

func (c *Context) Ask(_ context.Context, _ jobs.Work, rec *ledger.Attempt, t jobs.Turn) (jobs.Reply, error) {
	c.Turns = append(c.Turns, t)
	return c.Answer(rec, t)
}

// Tree is a worktree with no checkout, whose checks pass.
type Tree struct {
	Unloadable string // what Prepare reports
	Staged     []bool // each shell load
}

func (*Tree) Dir() string   { return "" }
func (*Tree) EnvID() string { return "env" }

func (t *Tree) Shell(_ context.Context, staged bool) (string, error) {
	t.Staged = append(t.Staged, staged)
	return "", nil
}

func (t *Tree) Prepare(context.Context) (string, error) { return t.Unloadable, nil }

func (*Tree) Check(context.Context, []string, bool) (bool, string, error) { return true, "", nil }

func (*Tree) Provides(string) bool { return false }

func (*Tree) Install(context.Context) (string, error) { return "", nil }

func (*Tree) Refresh(context.Context) (string, error) { return "", nil }

// Replies is an Answer that gives each turn the next of results, in one
// session, and fails a turn past the last.
func Replies(results ...string) func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) {
	next := 0
	return func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) {
		if next >= len(results) {
			return jobs.Reply{Outcome: ledger.OutcomeFailed, Detail: "not scripted"}, nil
		}
		next++
		return jobs.Reply{Result: []byte(results[next-1]), Session: "s"}, nil
	}
}

// Head is what a job reads of a head commit from the loop's repository: every
// file has a hundred lines and nothing changed.
type Head struct{}

func (Head) Diff(context.Context, string, string) (string, error)         { return "", nil }
func (Head) ChangesSince(context.Context, string, string) (string, error) { return "", nil }

func (Head) ChangeAdded(context.Context, string, string) (map[string]map[int]bool, error) {
	return map[string]map[int]bool{}, nil
}

func (Head) LineChanges(context.Context, string, string, []string) (gitws.LineChanges, error) {
	return gitws.LineChanges{}, nil
}

func (Head) BlobLines(context.Context, string, string) ([]string, bool, error) {
	return strings.SplitAfter(strings.Repeat("line\n", 100), "\n")[:100], true, nil
}

// UnchangedTree supplies a head identical to the worktree snapshot, with no
// changes against the base. Tests with edits use a temporary Git workspace.
type UnchangedTree struct{}

func (UnchangedTree) Head(context.Context, string) (string, error) { return "head", nil }

func (UnchangedTree) WorktreeTree(context.Context, string) (string, error) { return "tree", nil }

func (UnchangedTree) GitOutput(_ context.Context, _, _ string, _ []byte, args ...string) ([]byte, error) {
	switch args[0] {
	case "rev-parse":
		return []byte("tree"), nil
	case "merge-base":
		return []byte("base"), nil
	case "diff":
		return nil, nil
	default:
		return nil, fmt.Errorf("unexpected Git command: %s", args[0])
	}
}
