package github

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/katl-dev/orchestrator/queue"
)

const mergeSnapshotQuery = `query MergeSnapshot($owner: String!, $repo: String!, $number: Int!) {
	repository(owner: $owner, name: $repo) {
		defaultBranchRef { name }
		squashMergeCommitTitle
		squashMergeCommitMessage
		mergeQueue { configuration { mergeMethod } }
		pullRequest(number: $number) {
			id state merged isDraft baseRefName headRefOid title body isInMergeQueue
			timelineItems(itemTypes: [REMOVED_FROM_MERGE_QUEUE_EVENT], last: 1) {
				nodes { ... on RemovedFromMergeQueueEvent {
					id reason beforeCommit { oid }
					actor { login ` + actorIDFields + ` }
				} }
			}
		}
	}
}`

type graphRemoval struct {
	ID, Reason   string
	BeforeCommit struct{ OID string }
	Actor        struct {
		Login      string
		DatabaseID int64
	}
}

type graphMergePR struct {
	ID, State, BaseRefName, HeadRefOID, Title, Body string
	Merged, IsDraft, IsInMergeQueue                 bool
	TimelineItems                                   connection[graphRemoval]
}

type graphMergeRepo struct {
	DefaultBranchRef                                 struct{ Name string }
	SquashMergeCommitTitle, SquashMergeCommitMessage string
	MergeQueue                                       *struct{ Configuration struct{ MergeMethod string } }
	PullRequest                                      *graphMergePR
}

// MergeSnapshot reads the PR and its queue and squash settings together, directly from GitHub.
func (c *Client) MergeSnapshot(ctx context.Context, number int) (queue.PullRequest, queue.Settings, error) {
	data, err := graphQuery[graphMergeRepo](ctx, c, mergeSnapshotQuery, map[string]any{"number": number})
	if err != nil {
		return queue.PullRequest{}, queue.Settings{}, err
	}
	pr := data.PullRequest
	if pr == nil {
		return queue.PullRequest{}, queue.Settings{}, ErrNotFound
	}
	snapshot := queue.PullRequest{
		ID:      pr.ID,
		State:   pr.State,
		Base:    pr.BaseRefName,
		Head:    pr.HeadRefOID,
		Title:   pr.Title,
		Body:    pr.Body,
		Draft:   pr.IsDraft,
		Merged:  pr.Merged,
		InQueue: pr.IsInMergeQueue,
	}
	for _, event := range pr.TimelineItems.Nodes {
		snapshot.LastRemoval = queue.RemovalEvent{
			ID:         event.ID,
			Reason:     event.Reason,
			Group:      event.BeforeCommit.OID,
			ActorID:    event.Actor.DatabaseID,
			ActorLogin: event.Actor.Login,
		}
	}
	settings := queue.Settings{
		TargetBranch:  data.DefaultBranchRef.Name,
		SquashTitle:   data.SquashMergeCommitTitle,
		SquashMessage: data.SquashMergeCommitMessage,
		HasQueue:      data.MergeQueue != nil,
	}
	if data.MergeQueue != nil {
		settings.MergeMethod = data.MergeQueue.Configuration.MergeMethod
	}
	return snapshot, settings, nil
}

// Enqueue guards the reviewed head. The controller checks queue membership,
// merge state and the latest removal before repeating a write.
//
// Deliberate duplication: Enqueue in kindling/internal/github/github.go uses
// the same guarded mutation. Share it when both clients use a common transport.
func (c *Client) Enqueue(ctx context.Context, id, head string) error {
	const mutation = `mutation Enqueue($id: ID!, $head: GitObjectID!) {
		enqueuePullRequest(input: {pullRequestId: $id, expectedHeadOid: $head}) { mergeQueueEntry { id } }
	}`
	data, err := graphPost(ctx, c, mutation, map[string]any{"id": id, "head": head})
	if err != nil {
		return err
	}
	var result struct {
		EnqueuePullRequest struct{ MergeQueueEntry struct{ ID string } }
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return err
	}
	if result.EnqueuePullRequest.MergeQueueEntry.ID == "" {
		return errors.New("GitHub returned no merge queue entry")
	}
	return nil
}

// SquashMerge names the reviewed head. The controller reads merge state before
// repeating a write, and GitHub refuses a merge of a different head.
//
// Deliberate duplication: Merge in kindling/internal/github/github.go makes
// the same guarded squash write. Share it when the clients use a common transport.
func (c *Client) SquashMerge(ctx context.Context, number int, head, title, body string) error {
	var result struct {
		Merged  bool
		Message string
	}
	_, err := c.restJSON(ctx, http.MethodPut, c.repoURL(fmt.Sprintf("/pulls/%d/merge", number)), map[string]string{
		"sha":            head,
		"merge_method":   "squash",
		"commit_title":   fmt.Sprintf("%s (#%d)", title, number),
		"commit_message": body,
	}, &result)
	if err == nil && !result.Merged {
		return fmt.Errorf("GitHub did not merge PR #%d: %s", number, result.Message)
	}
	return err
}

// Compare returns how many commits base has that head lacks, and their merge base.
//
// Deliberate duplication: Behind in kindling/internal/github/github.go uses
// the same comparison for its behind count. Share it with a common REST transport.
func (c *Client) Compare(ctx context.Context, base, head string) (int, string, error) {
	result, err := c.compareFirst(ctx, base, head)
	if err != nil {
		return 0, "", err
	}
	if result.BehindBy == nil || result.MergeBase.SHA == "" {
		return 0, "", errors.New("GitHub comparison lacks a behind count or merge base")
	}
	return *result.BehindBy, result.MergeBase.SHA, nil
}

type MergeCheckRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	URL        string `json:"html_url"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	AppSlug    string `json:"-"`
	SuiteID    int64  `json:"-"`
	Title      string `json:"-"`
}

// LatestCheckRun returns the latest run reported by app for check, or a zero
// run when that App has not reported the check.
func LatestCheckRun(runs []MergeCheckRun, app, check string) MergeCheckRun {
	var latest MergeCheckRun
	for _, run := range runs {
		if run.AppSlug == app && run.Name == check && run.ID > latest.ID {
			latest = run
		}
	}
	return latest
}

// CheckPassed reports whether a CI check conclusion satisfies a gate.
func CheckPassed(conclusion string) bool {
	switch conclusion {
	case "success", "neutral", "skipped":
		return true
	default:
		return false
	}
}

// MergeCheckRuns reads all pages of check runs for one commit.
func (c *Client) MergeCheckRuns(ctx context.Context, commit string) ([]MergeCheckRun, error) {
	listed, err := c.listCheckRuns(ctx, commit, "")
	if err != nil {
		return nil, err
	}
	var checks []MergeCheckRun
	for _, run := range listed {
		check := MergeCheckRun{
			ID:         run.ID,
			Name:       run.Name,
			URL:        cmp.Or(run.HTMLURL, run.DetailsURL, run.APIURL),
			Status:     run.Status,
			Conclusion: run.Conclusion,
			Title:      run.Output.Title,
		}
		if run.App != nil {
			check.AppSlug = run.App.Slug
		}
		if run.CheckSuite != nil {
			check.SuiteID = run.CheckSuite.ID
		}
		checks = append(checks, check)
	}
	return checks, nil
}
