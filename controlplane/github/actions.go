package github

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

const workflowDispatchEvent = "workflow_dispatch"

// WorkflowRun is the GitHub record of one Actions run.
type WorkflowRun struct {
	ID              int64  `json:"id"`
	URL             string `json:"html_url,omitempty"`
	Path            string `json:"path"`
	Event           string `json:"event"`
	HeadBranch      string `json:"head_branch"`
	HeadSHA         string `json:"head_sha"`
	TriggeringActor struct {
		ID int64 `json:"id"`
	} `json:"triggering_actor"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	CreatedAt  time.Time `json:"created_at"`
}

// AppDispatch reports whether the App triggered the named workflow on the
// ref within the intent's lookup window.
func (run WorkflowRun) AppDispatch(appID int64, workflow, ref string, since time.Time) bool {
	workflowPath, _, _ := strings.Cut(run.Path, "@")
	return run.ID > 0 && appID > 0 && run.TriggeringActor.ID == appID &&
		workflowPath == workflow && run.Event == workflowDispatchEvent &&
		run.HeadBranch == ref && !run.CreatedAt.Before(since)
}

// WorkflowJob is the part of a job needed in the release record.
type WorkflowJob struct {
	ID         int64          `json:"id,omitempty"`
	Name       string         `json:"name"`
	URL        string         `json:"html_url,omitempty"`
	Conclusion string         `json:"conclusion"`
	Steps      []WorkflowStep `json:"steps,omitempty"`
}

type WorkflowStep struct {
	Name       string `json:"name"`
	Conclusion string `json:"conclusion"`
}

func workflowPath(workflow string) string {
	return "/actions/workflows/" + url.PathEscape(path.Base(workflow))
}

func workflowRunPath(id int64) string {
	return "/actions/runs/" + strconv.FormatInt(id, 10)
}

// DispatchWorkflow starts a run. The caller saves an intent first and uses
// AppWorkflowRuns to settle a POST whose response was lost.
func (c *Client) DispatchWorkflow(ctx context.Context, workflow, ref string, inputs map[string]string) (int64, error) {
	body := struct {
		Ref              string            `json:"ref"`
		Inputs           map[string]string `json:"inputs,omitempty"`
		ReturnRunDetails bool              `json:"return_run_details"`
	}{Ref: ref, Inputs: inputs, ReturnRunDetails: true}
	var response struct {
		ID int64 `json:"workflow_run_id"`
	}
	_, err := c.restJSON(ctx, http.MethodPost, c.repoURL(workflowPath(workflow)+"/dispatches"), body, &response)
	if err != nil {
		return 0, err
	}
	if response.ID <= 0 {
		return 0, errors.New("GitHub dispatch response did not name a workflow run")
	}
	return response.ID, nil
}

// AppWorkflowRuns finds the App's dispatches, oldest run ID first. Query
// filters narrow the list. AppDispatch establishes which runs can be adopted.
func (c *Client) AppWorkflowRuns(ctx context.Context, workflow, ref string, since time.Time) ([]WorkflowRun, error) {
	appID, err := c.AppAccountID(ctx)
	if err != nil {
		return nil, err
	}
	query := url.Values{
		"event":    {workflowDispatchEvent},
		"branch":   {ref},
		"per_page": {"100"},
		"created":  {">=" + since.UTC().Format(time.RFC3339)},
	}
	var runs []WorkflowRun
	err = c.restPages(c.repoURL(workflowPath(workflow)+"/runs")+"?"+query.Encode(), 0, func(next string) (string, error) {
		var page struct {
			Runs []WorkflowRun `json:"workflow_runs"`
		}
		link, err := c.restJSON(ctx, http.MethodGet, next, nil, &page)
		if err != nil {
			return "", err
		}
		if page.Runs == nil {
			return "", errors.New("GitHub response is missing the workflow_runs array")
		}
		for _, run := range page.Runs {
			if run.AppDispatch(appID, workflow, ref, since) {
				runs = append(runs, run)
			}
		}
		return link, nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(runs, func(a, b WorkflowRun) int { return cmp.Compare(a.ID, b.ID) })
	return runs, nil
}

// WorkflowRun reads the current status of a run by ID.
func (c *Client) WorkflowRun(ctx context.Context, id int64) (WorkflowRun, error) {
	var run WorkflowRun
	err := c.getJSON(ctx, c.repoURL(workflowRunPath(id)), &run)
	return run, err
}

// WorkflowJobs reads all pages of jobs for the run's latest execution.
func (c *Client) WorkflowJobs(ctx context.Context, id int64) ([]WorkflowJob, error) {
	var jobs []WorkflowJob
	err := c.restPages(c.repoURL(workflowRunPath(id)+"/jobs")+"?per_page=100", 0, func(next string) (string, error) {
		var page struct {
			Jobs []WorkflowJob `json:"jobs"`
		}
		link, err := c.restJSON(ctx, http.MethodGet, next, nil, &page)
		if err != nil {
			return "", err
		}
		if page.Jobs == nil {
			return "", errors.New("GitHub response is missing the jobs array")
		}
		for _, job := range page.Jobs {
			job.Steps = slices.DeleteFunc(job.Steps, func(step WorkflowStep) bool {
				return step.Conclusion == "success" || step.Conclusion == "skipped"
			})
			jobs = append(jobs, job)
		}
		return link, nil
	})
	if err != nil {
		return nil, err
	}
	return jobs, nil
}

type releasePublication struct {
	Tag        string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
}

// PublishedFinalTags lists the tags of published releases that are not pre-releases.
func (c *Client) PublishedFinalTags(ctx context.Context) ([]string, error) {
	var tags []string
	err := readRESTList(ctx, c, c.repoURL("/releases?per_page=100"), func(release releasePublication) bool {
		if !release.Draft && !release.Prerelease {
			tags = append(tags, release.Tag)
		}
		return true
	})
	return tags, err
}

// CandidatePublished reports whether a published candidate for the version
// points at the given commit.
func (c *Client) CandidatePublished(ctx context.Context, version, commit string) (bool, error) {
	prefix := "v" + version + "-"
	var found bool
	var tagErr error
	err := readRESTList(ctx, c, c.repoURL("/releases?per_page=100"), func(release releasePublication) bool {
		if release.Draft || !release.Prerelease || !strings.HasPrefix(release.Tag, prefix) {
			return true
		}
		var target struct {
			SHA string `json:"sha"`
		}
		// The commits endpoint resolves the tag to its commit, including an
		// annotated tag. A release's target_commitish can be a moving branch.
		if err := c.getJSON(ctx, c.repoURL("/commits/tags/"+url.PathEscape(release.Tag)), &target); err != nil {
			tagErr = fmt.Errorf("resolve release tag %q: %w", release.Tag, err)
			return false
		}
		found = target.SHA != "" && target.SHA == commit
		return !found
	})
	return found, errors.Join(err, tagErr)
}

// FinalPublished reports whether the exact version tag has a published final.
func (c *Client) FinalPublished(ctx context.Context, version string) (bool, error) {
	var release releasePublication
	err := c.getJSON(ctx, c.repoURL("/releases/tags/"+url.PathEscape("v"+version)), &release)
	var status *StatusError
	if errors.As(err, &status) && status.Status == http.StatusNotFound {
		return false, nil
	}
	return err == nil && !release.Draft && !release.Prerelease, err
}
