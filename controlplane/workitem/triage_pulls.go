package workitem

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
)

const triageCloseComment = "triage-pr-close"

type triageDisposal struct {
	Explanation     string             `json:"explanation"`
	Post            github.KeyedCreate `json:"post,omitzero"`
	CommentVerified bool               `json:"comment_verified,omitempty"`
	CloseIntent     bool               `json:"close_intent,omitempty"`
	Closed          bool               `json:"closed,omitempty"`
	BranchAbsent    bool               `json:"branch_absent,omitempty"`
}

type checkTriageTarget func(context.Context) (github.PR, string, error)

// checkTriagePR uses the recorded number even when the branch lookup no longer
// lists it. Before effects, a merge of the owned PR on its recorded base
// supersedes triage regardless of head. Disposal requires the recorded head.
func (r reconciler) checkTriagePR(ctx context.Context, item itemRecord, d triageDecision) (github.PR, string, error) {
	branch := Branch(item.Issue)
	prs, err := r.branchPullRequests(ctx, item)
	if err != nil {
		return github.PR{}, "", err
	}
	for _, pr := range prs {
		if pr.Number != d.PR && isOpenPullRequest(pr) {
			return github.PR{}, "", triageRefusal(fmt.Sprintf("An unexpected open pull request #%d uses the work branch.", pr.Number))
		}
		if d.PR == 0 && (pr.Merged || pr.State == "MERGED") && !slices.Contains(d.Input.PriorMergedPRs, pr.Number) {
			owned, err := r.openedByApp(ctx, &PRFact{AuthorID: pr.Author.ID})
			if err != nil {
				return github.PR{}, "", err
			}
			if !owned || pr.IsCrossRepository || pr.HeadRef != branch {
				return github.PR{}, "", triageRefusal("An unrelated pull request appeared after triage.")
			}
			return github.PR{}, "", d.triageMerge(item)
		}
	}
	if d.PR == 0 {
		if d.Progress.Disposal != nil {
			return github.PR{}, "", triageRefusal("The decision did not show a pull request to close.")
		}
		return github.PR{}, "", nil
	}
	pr, err := r.issues.RefreshPR(ctx, d.PR)
	if errors.Is(err, github.ErrNotFound) {
		return github.PR{}, "", triageRefusal("The pull request shown to triage is missing.")
	}
	if err != nil {
		return github.PR{}, "", err
	}
	owned, err := r.openedByApp(ctx, &PRFact{AuthorID: pr.Author.ID})
	if err != nil {
		return github.PR{}, "", err
	}
	merged := pr.Merged || pr.State == "MERGED"
	if !owned || pr.Number != d.PR || pr.IsCrossRepository || pr.HeadRef != branch ||
		!merged && (d.Head == "" || pr.HeadOID != d.Head) || pr.BaseRef != d.Input.PRBase {
		return github.PR{}, "", triageRefusal("The pull request's ownership, branch, base or head changed after triage.")
	}
	if slices.ContainsFunc(pr.Labels, isActionNeeded) {
		return github.PR{}, "", errTriagePaused
	}
	if merged {
		return github.PR{}, "", d.triageMerge(item)
	}

	disposal := d.Progress.Disposal
	switch {
	case isOpenPullRequest(pr) && disposal != nil && disposal.Closed:
		return github.PR{}, "", triageRefusal("The recorded pull request was reopened after its closure was verified.")
	case !isOpenPullRequest(pr) && (pr.State != "CLOSED" || disposal == nil || !disposal.CloseIntent):
		return github.PR{}, "", triageRefusal("The pull request's state changed outside the recorded disposition.")
	}
	if disposal == nil {
		return pr, "", nil
	}
	base, err := r.repo.DefaultBranch(ctx)
	if err != nil {
		return github.PR{}, "", err
	}
	if pr.BaseRef != base {
		return github.PR{}, "", triageRefusal("The pull request is stacked on a non-default base.")
	}
	stack, err := r.repo.OpenPullRequestsBasedOn(ctx, branch)
	if err != nil {
		return github.PR{}, "", err
	}
	if len(stack) != 0 {
		return github.PR{}, "", triageRefusal(fmt.Sprintf("Open pull request #%d uses this work branch as its base. Restack it before continuing.", stack[0]))
	}
	head, err := r.repo.BranchHead(ctx, branch)
	if err != nil {
		return github.PR{}, "", err
	}
	if head != d.Head && (head != "" || pr.State != "CLOSED") ||
		head != "" && disposal.BranchAbsent {
		return github.PR{}, "", triageRefusal("The work branch changed after triage.")
	}
	return pr, head, nil
}

func (d triageDecision) triageMerge(item itemRecord) error {
	if d.startedEffects() || item.issueRewrite(d.Generation) != nil {
		return triageRefusal("The delivery merged after triage effects began. Reconcile the recorded effects with the merge.")
	}
	return errTriageMerged
}

// disposeTriagePR explains the close, confirms it and removes only the branch
// ref. The PR ref keeps the reviewed work available as evidence.
func (r reconciler) disposeTriagePR(ctx context.Context, issue int, d *triageDecision, check checkTriageTarget, save triageSave) (time.Duration, error) {
	disposal := d.Progress.Disposal
	markerKey := fmt.Sprintf("%d-%d", issue, d.Generation)
	if strings.TrimSpace(disposal.Explanation) == "" {
		return 0, triageRefusal("Closing the pull request requires an explanation.")
	}
	body := field.Neutralise(disposal.Explanation) + "\n\n" + issues.Marker(issues.ToolPrefix, triageCloseComment, markerKey)
	if len(body) > github.TextLimit {
		return 0, triageRefusal("The pull request explanation exceeds GitHub's comment limit.")
	}
	lookup := func(ctx context.Context) ([]github.Keyed, error) {
		return github.MarkedPRComments(ctx, r.repo, d.PR, issues.ToolPrefix, triageCloseComment)
	}
	if !disposal.CommentVerified {
		progress, err := disposal.Post.Step(ctx, r.now(), triageCloseComment, markerKey, github.Scope{
			Lookup: lookup,
			Prepare: func(ctx context.Context) error {
				_, _, err := check(ctx)
				return err
			},
			Create: func(ctx context.Context) (int64, error) {
				return r.repo.CreateComment(ctx, d.PR, body)
			},
			Save: func(ctx context.Context) error { return save(ctx, "") },
		})
		switch {
		case progress.Unconfirmed:
			return 0, triageRefusal("The keyed pull request explanation could not be confirmed. Releasing the hold allows one more lookup and, if no matching comment is found, one more attempt to post it.")
		case github.WriteRefused(err):
			return 0, triageRefusal("GitHub refused the pull request explanation.")
		case err != nil || !progress.Done:
			return progress.After, err
		}
		comments, err := lookup(ctx)
		if err != nil {
			return 0, err
		}
		if !slices.ContainsFunc(comments, func(c github.Keyed) bool { return c.Key == markerKey && c.ID == disposal.Post.ObjectID }) {
			return 0, errors.New("waiting to observe the pull request explanation")
		}
		disposal.CommentVerified = true
		if err := save(ctx, "pr-explained"); err != nil {
			return 0, err
		}
	}
	pr, _, err := check(ctx)
	if err != nil {
		return 0, err
	}
	if !disposal.Closed {
		if isOpenPullRequest(pr) {
			if !disposal.CloseIntent {
				disposal.CloseIntent = true
				if err := save(ctx, "pr-close-intent"); err != nil {
					return 0, err
				}
			}
			pr, _, err = check(ctx)
			if err != nil {
				return 0, err
			}
		}
		if isOpenPullRequest(pr) {
			// A fresh PR read detects a repeat after a lost PATCH response.
			writeErr := r.repo.ClosePullRequest(ctx, d.PR)
			pr, _, err = check(ctx)
			if err != nil {
				return 0, err
			}
			if pr.State != "CLOSED" {
				return 0, unverifiedTriageWrite("pull request close", writeErr)
			}
		}
		disposal.Closed = true
		if err := save(ctx, "pr-closed"); err != nil {
			return 0, err
		}
	}
	_, head, err := check(ctx)
	if err != nil || disposal.BranchAbsent {
		return 0, err
	}
	if head != "" {
		// The compare pins this delete to the head in the grant. The fresh
		// branch read detects a repeat and refuses a replacement ref.
		writeErr := r.repo.DeleteBranchAtHead(ctx, Branch(issue), d.Head)
		_, head, err = check(ctx)
		if err != nil {
			return 0, err
		}
		if head != "" {
			return 0, unverifiedTriageWrite("leased branch deletion", writeErr)
		}
	}
	disposal.BranchAbsent = true
	return 0, save(ctx, "branch-absent")
}

func unverifiedTriageWrite(name string, err error) error {
	if github.WriteRefused(err) {
		return triageRefusal("GitHub refused " + name + ".")
	}
	if err != nil {
		return fmt.Errorf("verify %s: %w", name, err)
	}
	return fmt.Errorf("waiting to observe %s", name)
}
