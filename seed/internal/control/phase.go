package control

import (
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/seed/internal/config"
	"github.com/katl-dev/orchestrator/seed/internal/github"
)

const labelStuck = "seed/stuck"

// maxHarnessFailures stops an issue whose attempts keep failing to run at all,
// such as a reviewer whose harness is signed out, which no other limit counts.
const maxHarnessFailures = 2

type ciState int

const (
	ciNone ciState = iota // no CI jobs on the head yet
	ciPending
	ciSuccess
	ciFailure
)

// observed is everything the seed knows about one issue, all of it read from
// GitHub on each reconcile.
type observed struct {
	issue github.Issue
	// pr is the branch's open pull request, else its merged one, else nil. A
	// pull request closed without merging is ignored, so the next attempt
	// opens a new one.
	pr         *github.PR
	branchHead string // the seed branch's commit, or empty when it does not exist
	blockedBy  []int  // open issues GitHub records as blocking this one; read only while there is no PR
	conflict   bool   // the open PR conflicts with its base
	behind     bool   // the open PR's head lacks commits the default branch has
	ledger     Ledger
	review     *Review // the latest review, of whichever head
	ci         ciState
	ciFailed   []github.Job // the failing Actions jobs, when ci is ciFailure
}

type actionKind int

const (
	actNone      actionKind = iota // finished: nothing more to do
	actWait                        // waiting on CI or the maintainer; resync looks again
	actHold                        // the maintainer holds the issue with the stuck label
	actStuck                       // hand the issue to the maintainer
	actImplement                   // run the implementer, fresh or to fix the PR head
	actOpenPR                      // the branch holds a finished attempt but no PR
	actReview                      // run the reviewer on the PR head
	actRebase                      // the PR conflicts with or is behind its base: rebase it, resolving conflicts if needed
	actMerge                       // approved, green and up to date: merge it
)

func (k actionKind) String() string {
	return [...]string{"none", "wait", "hold", "stuck", "implement", "open-pr", "review", "rebase", "merge"}[k]
}

type action struct {
	kind   actionKind
	reason string
	fix    *fixInput // actImplement on an existing PR
}

// fixInput is what a fix attempt must address on the PR head.
type fixInput struct {
	head   string
	ci     []github.Job // failing CI jobs
	review *Review      // blocking review of the head, or nil
}

// derive decides the next step for an issue from what GitHub holds. It is the
// only place the seed's phases are defined, and it reads no state of its own,
// so a restart or a repeated reconcile reaches the same decision.
func derive(o observed, limits config.Limits) action {
	switch {
	case o.issue.State != "open":
		return action{kind: actNone, reason: "issue closed"}
	case o.pr != nil && o.pr.Merged:
		return action{kind: actNone, reason: fmt.Sprintf("PR #%d merged", o.pr.Number)}
	case o.issue.HasLabel(labelStuck):
		return action{kind: actHold, reason: "labelled " + labelStuck + "; remove the label to continue"}
	}
	if spend := o.ledger.currentSpend(); spend >= limits.IssueSpend {
		return action{kind: actStuck, reason: fmt.Sprintf("spent $%.2f of the $%.2f cap", spend, limits.IssueSpend)}
	}
	if last := o.ledger.last(); last != nil && last.Role == config.RoleImplementer && last.Outcome == outcomeBlocked {
		return action{kind: actStuck, reason: "the implementer asks: " + last.Detail}
	}
	if n := o.ledger.trailingHarnessFailures(); n >= maxHarnessFailures {
		return action{kind: actStuck, reason: fmt.Sprintf("%d attempts in a row failed to run: %s", n, o.ledger.last().Detail)}
	}

	if o.pr == nil {
		if li := o.ledger.lastImplementer(); o.branchHead != "" && li != nil && li.Outcome == outcomeDone && li.Head == o.branchHead {
			return action{kind: actOpenPR, reason: "branch holds a finished attempt"}
		}
		if len(o.blockedBy) > 0 {
			return action{kind: actWait, reason: "blocked by " + issueRefs(o.blockedBy)}
		}
		return implement(o, limits, nil, "no pull request yet")
	}

	head := o.pr.Head.SHA
	reviewed := o.review != nil && o.review.Head == head
	switch {
	case o.conflict:
		// Neither CI nor a review of this head says anything about the change
		// once it no longer applies to the base.
		return rebase(o, limits, fmt.Sprintf("PR #%d conflicts with its base", o.pr.Number))
	case o.ci == ciFailure:
		fix := &fixInput{head: head, ci: o.ciFailed}
		if reviewed && o.review.Verdict == outcomeChanges {
			fix.review = o.review
		}
		return implement(o, limits, fix, "CI failed on "+shortSHA(head))
	case o.ci == ciPending:
		return action{kind: actWait, reason: "CI running on " + shortSHA(head)}
	case !reviewed:
		return action{kind: actReview, reason: "head " + shortSHA(head) + " not reviewed"}
	case o.review.Verdict == outcomeChanges:
		return implement(o, limits, &fixInput{head: head, review: o.review}, "review asked for changes")
	case o.ci != ciSuccess:
		// No runs yet is not a pass: right after a push, Actions has not
		// registered the head's runs.
		return action{kind: actWait, reason: "approved; waiting for CI to report on " + shortSHA(head)}
	case o.behind:
		// CI tested the head against an older default branch. Rebasing makes
		// CI test exactly what the merge will produce; that run is the merge
		// check, and a failure of it is fixed like any CI failure.
		return rebase(o, limits, fmt.Sprintf("PR #%d is behind the default branch", o.pr.Number))
	}
	return action{kind: actMerge, reason: "approved, green and up to date"}
}

// rebase may end in a conflict the implementer resolves, so it counts against
// the implementer's attempts.
func rebase(o observed, limits config.Limits, reason string) action {
	if n := o.ledger.currentImplementerAttempts(); n >= limits.Attempts {
		return action{kind: actStuck, reason: fmt.Sprintf("%s after %d implementer attempts", reason, n)}
	}
	return action{kind: actRebase, reason: reason}
}

func issueRefs(ns []int) string {
	refs := make([]string, len(ns))
	for i, n := range ns {
		refs[i] = fmt.Sprintf("#%d", n)
	}
	return strings.Join(refs, ", ")
}

func implement(o observed, limits config.Limits, fix *fixInput, reason string) action {
	if n := o.ledger.currentImplementerAttempts(); n >= limits.Attempts {
		last := o.ledger.lastImplementer()
		return action{kind: actStuck, reason: fmt.Sprintf("%d implementer attempts; the last ended %s", n, last.Outcome)}
	}
	return action{kind: actImplement, reason: reason, fix: fix}
}

// chooseImplementer picks the profile for the next implementer attempt and the
// session to resume, if any. Each failed attempt in a row escalates one step
// along the role's profiles. A fix round after a successful attempt resumes
// that attempt's session when its harness can, so its cache is still warm.
func chooseImplementer(l Ledger, profiles []string, canResume func(profile string) bool) (profile, resume string) {
	cur := l.current()
	failures := 0
	var last *Attempt
	for i := len(cur) - 1; i >= 0; i-- {
		a := &cur[i]
		if a.Role != config.RoleImplementer {
			continue
		}
		if last == nil {
			last = a
		}
		if a.Outcome == outcomeDone {
			break
		}
		failures++
	}
	profile = profiles[min(failures, len(profiles)-1)]
	if last != nil && last.Outcome == outcomeDone && last.Profile == profile && last.Session != "" && canResume(profile) {
		resume = last.Session
	}
	return profile, resume
}

// chooseReviewer picks the first reviewer profile whose model family differs
// from the family that wrote the head. Configuration guarantees the list holds
// two families. An unknown author gets the first profile.
func chooseReviewer(profiles []string, authorFamily string, family func(profile string) string) string {
	for _, p := range profiles {
		if authorFamily == "" || family(p) != authorFamily {
			return p
		}
	}
	return profiles[0]
}
