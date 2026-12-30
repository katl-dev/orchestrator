package issue

import "github.com/katl-dev/orchestrator/kindling/internal/control/ledger"

import "github.com/katl-dev/orchestrator/kindling/internal/github"

// Fix is what a fix attempt must address on the PR head.
type Fix struct {
	Head        string
	CI          []github.Job    // failing CI jobs
	Interrupted []github.Job    // interrupted merge-group jobs
	Repair      *ledger.Attempt // failed rebase fixer whose edits were discarded
	Group       bool            // the jobs ran in the merge queue
	Review      *Review         // blocking review of the head, or nil
	Asked       bool            // the maintainer asked for changes in a review or a comment
	Requested   []github.Review // the reviews that asked, whose text the author reads
	Conflict    bool            // the worktree holds a replay of the PR onto the default branch
	Conflicted  []string        // paths left after replaying a conflicting PR for its author
}

// MergeGroupEvidence tells an author how to read a job that ran in the merge queue.
const MergeGroupEvidence = "These jobs ran in the merge queue with this head merged onto the default branch and any pull requests queued ahead of it, so a failure may come from how the change combines with that work."
