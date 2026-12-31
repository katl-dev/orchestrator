package decide

import (
	"errors"
	"fmt"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/lane"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Facts is what the rule reads about one issue. The Snapshot is what a job is
// given; the rest only the loop reads.
type Facts struct {
	issue.Snapshot

	EarlyScope *ledger.ScopeEvidence // observations for an eligible early assessment
	// ReplacementPending includes both a chosen answer and its reserved batch.
	ReplacementPending    bool
	ReplacementRegistered bool
	ReplacementDone       bool
	DeliveryWaitProblem   string

	Investigation *ledger.Attempt // the merged spike report

	BlockedBy []int // open issues GitHub records as blocking this one; read until the PR merges
	Conflict  bool  // the open PR conflicts with its base
	Behind    bool  // the open PR's head lacks commits the default branch has
	// RecordedPRHeld says a pull request covered by the hold still carries
	// kindling/action-needed, even if it is closed or merged.
	RecordedPRHeld bool
	// Place is what the capacity board read for this issue.
	Place lane.Place
	// NoPlan says the issue's labels send it to the implementer without a plan.
	NoPlan          bool
	MergeQueue      github.MergeQueueState // zero until the queue is read
	RemainderPart   github.Issue           // current observation of the ceiling split part
	NeedsBuild      *RebuildNeed
	RecoveryProblem error

	GroupFailed         []github.Job // failed merge-group jobs to send to fix
	GroupInterrupted    []github.Job // interrupted jobs in the same group
	GroupOwnCause       bool         // a further interruption of its cause's own PR needs a fix
	WaitForInterruption int          // open cause of a recorded repeat interruption

	ScoutNeedsReplacement bool // a pending report is missing or its ranges changed
	Arch                  *ledger.Attempt
	AddedSince            int
	// PRLines counts additions and deletions against the PR merge base when
	// the size gate applies. A skipped measurement leaves it zero.
	PRLines       int
	ArchFollowUps []issue.Draft
	// Own lists the paths of kindling's own that the open PR changes. Any
	// makes the PR need the maintainer's approval before it merges.
	Own []string
	// RiskUnjudged is set when the judge has yet to see the head's change and
	// nothing else marks it.
	RiskUnjudged bool
	// MaintainerApproved says that a trusted login's approving review holds for the
	// head's change. Requested holds the trusted logins' standing requests for
	// changes. The verdicts are read from GitHub on every pass.
	MaintainerApproved bool
	Requested          []github.Review
	// Ready is set when the maintainer has been asked to approve the head's
	// change. Asked is set for a review submitted after the author started or
	// a comment replying to an approval request for that author attempt.
	Ready bool
	Asked bool
	// SubIssues are the sub-issues of a parent, open and closed.
	SubIssues         []github.Issue
	PendingMembership bool
	ClosingRecorded   bool
}

// RebuildNeed is a merged blocker that the running build does not contain.
type RebuildNeed struct {
	Blocker       int
	Merged, Built string
}

var (
	ErrUnverifiedFix        = errors.New("cannot verify the diagnosed Kindling fix in the running build")
	ErrRecoveryInstallation = fmt.Errorf("%w: no running build or rebuild procedure can be identified", ErrUnverifiedFix)
	ErrRecoveryOffDefault   = fmt.Errorf("%w: the default branch does not contain the merge", ErrUnverifiedFix)
	ErrRecoveryUpdateFailed = fmt.Errorf("%w: Kindling's own update keeps failing", ErrUnverifiedFix)
)

// SplitPartDelivered uses GitHub's completed closure as evidence of delivery.
// An open part, a part closed for another reason, and the zero issue returned
// by RecordedIssue for a missing part all count as undelivered.
func SplitPartDelivered(part github.Issue) bool {
	return part.State == "closed" && part.StateReason == "completed"
}

// Owned reports whether kindling would merge the open pull request itself:
// not one that changes kindling and has no trusted login's approval, which
// waits for it, and not one held by the action-needed label. A change to
// kindling that holds such an approval takes its place in the merge lane and
// counts against the cap like any other.
func (o Facts) Owned() bool {
	return o.Issue.State == "open" && !o.Held() &&
		o.PR != nil && o.PR.State == "open" && !o.PR.Merged && (len(o.Own) == 0 || o.MaintainerApproved)
}

// Approved reports whether the head holds an approving review. A head that
// rebases the approved one counts while it awaits its recheck, so a head that
// has just been rebased keeps its place in the lane. A head under diagnosed
// recovery counts only once its full review approves it.
func (o Facts) Approved() bool {
	if o.Review == nil || o.Review.Verdict != ledger.OutcomeApprove {
		return false
	}
	head := o.PR.Head.SHA
	return (o.Review.Head == head && !o.Rereview) || o.carriesRebasedReview(head)
}

// carriesRebasedReview reports whether a head rebases the reviewed one and
// carries that review while its recheck is owed, provided no recheck was
// refused. Diagnosed recovery owes a full review and never carries one.
func (o Facts) carriesRebasedReview(head string) bool {
	return !o.Rereview && o.Review != nil && o.Review.Head != head &&
		o.Ledger.RewriteOf(head, o.Review.Head) && !o.Ledger.RecheckRefused(head, o.PlanScope())
}
