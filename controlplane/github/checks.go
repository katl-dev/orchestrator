package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// CheckState is the status and output that a check run should hold.
type CheckState struct {
	Status, Conclusion, Title, Summary string
}

// CheckRun is an observed run of the configured App.
type CheckRun struct {
	ID  int64
	Key string
	CheckState
}

// Check identifies a check on a head and its wanted state.
type Check struct {
	Head, Name, Key string
	CheckState
}

// NewCheck owns the external_id format that KeepCheck uses to find a run after
// a lost create response. Changing the format orphans runs with the old key.
func NewCheck(head, name string, state CheckState) Check {
	return Check{Head: head, Name: name, Key: head + "/" + name, CheckState: state}
}

type checkOutput struct {
	Title   string `json:"title"`
	Summary string `json:"summary"`
}

type checkRunState struct {
	Status     string      `json:"status"`
	Conclusion string      `json:"conclusion,omitempty"`
	Output     checkOutput `json:"output"`
}

func (state CheckState) payload() checkRunState {
	return checkRunState{
		Status:     state.Status,
		Conclusion: state.Conclusion,
		Output:     checkOutput{Title: state.Title, Summary: state.Summary},
	}
}

type listedCheckRun struct {
	ID   int64
	Name string
	Key  string `json:"external_id"`
	App  *struct {
		ID   int64
		Slug string
	}
	CheckSuite *struct{ ID int64 } `json:"check_suite"`
	HTMLURL    string              `json:"html_url"`
	DetailsURL string              `json:"details_url"`
	APIURL     string              `json:"url"`
	checkRunState
}

func (c *Client) listCheckRuns(ctx context.Context, commit, name string) ([]listedCheckRun, error) {
	// GitHub's default filter can hide a stray with the same name.
	first := c.repoURL("/commits/" + url.PathEscape(commit) + "/check-runs?filter=all&per_page=100")
	if name != "" {
		first += "&check_name=" + url.QueryEscape(name)
	}
	var runs []listedCheckRun
	if err := c.restPages(first, 0, func(next string) (string, error) {
		var page struct {
			Runs []listedCheckRun `json:"check_runs"`
		}
		link, err := c.restJSON(ctx, http.MethodGet, next, nil, &page)
		if err != nil {
			return "", err
		}
		if page.Runs == nil {
			return "", errors.New("GitHub response lacks check runs")
		}
		runs = append(runs, page.Runs...)
		return link, nil
	}); err != nil {
		return nil, err
	}
	return runs, nil
}

// CheckRuns lists all runs of the given name on the head that belong to the App.
func (c *Client) CheckRuns(ctx context.Context, head, name string) ([]CheckRun, error) {
	listed, err := c.listCheckRuns(ctx, head, name)
	if err != nil {
		return nil, fmt.Errorf("list check runs %q on %s: %w", name, head, err)
	}
	var runs []CheckRun
	for _, run := range listed {
		if run.App == nil || run.App.ID != c.appID || run.Name != name {
			continue
		}
		runs = append(runs, CheckRun{
			ID:  run.ID,
			Key: run.Key,
			CheckState: CheckState{
				Status:     run.Status,
				Conclusion: run.Conclusion,
				Title:      run.Output.Title,
				Summary:    run.Output.Summary,
			},
		})
	}
	return runs, nil
}

// CreateCheckRun posts a run. KeepCheck saves its intent before the POST and
// observes external_id on the App's runs after an unknown outcome.
func (c *Client) CreateCheckRun(ctx context.Context, check Check) (int64, error) {
	target := c.baseURL + "/repos/" + c.auth.repositoryPath + "/check-runs"
	payload := struct {
		Name string `json:"name"`
		Head string `json:"head_sha"`
		Key  string `json:"external_id"`
		checkRunState
	}{Name: check.Name, Head: check.Head, Key: check.Key, checkRunState: check.payload()}
	var result struct{ ID int64 }
	if _, err := c.restJSON(ctx, http.MethodPost, target, payload, &result); err != nil {
		return 0, fmt.Errorf("create check run %q on %s: %w", check.Name, check.Head, err)
	}
	return result.ID, nil
}

// UpdateCheckRun sets a run's state. KeepCheck compares the listed state before
// writing. If the list omits the checkpoint, repeating the set by ID is safe.
func (c *Client) UpdateCheckRun(ctx context.Context, id int64, state CheckState) error {
	target := fmt.Sprintf("%s/repos/%s/check-runs/%d", c.baseURL, c.auth.repositoryPath, id)
	if _, err := c.restJSON(ctx, http.MethodPatch, target, state.payload(), nil); err != nil {
		return fmt.Errorf("update check run %d: %w", id, err)
	}
	return nil
}

// KeepCheck checkpoints a create and sets the wanted state on all of the App's
// runs with the key. Requeue on Progress.After even when Done to catch strays.
func (c *Client) KeepCheck(ctx context.Context, now time.Time, intent *KeyedCreate, check Check, save func(context.Context) error) (Progress, error) {
	// Use the same bounded summary for writes and for comparing observed state.
	const summaryLimit = 65535 // Checks API maximum in characters.
	if len(check.Summary) > summaryLimit {
		runes := []rune(check.Summary)
		if len(runes) > summaryLimit {
			const omitted = "\n\nAdditional output omitted."
			check.Summary = string(runes[:summaryLimit-len(omitted)]) + omitted
		}
	}
	var runs []CheckRun
	var lookedUp, created bool
	progress, err := intent.Step(ctx, now, check.Name, check.Key, Scope{
		Repeat: true,
		Save:   save,
		Lookup: func(ctx context.Context) ([]Keyed, error) {
			listed, err := c.CheckRuns(ctx, check.Head, check.Name)
			if err != nil {
				return nil, err
			}
			runs, lookedUp = listed, true
			objects := make([]Keyed, 0, len(runs))
			for _, run := range runs {
				objects = append(objects, Keyed{ID: run.ID, Kind: check.Name, Key: run.Key})
			}
			return objects, nil
		},
		Create: func(ctx context.Context) (int64, error) {
			id, err := c.CreateCheckRun(ctx, check)
			created = err == nil
			return id, err
		},
	})
	if err != nil || !progress.Done || created {
		return progress, err
	}
	if !lookedUp {
		runs, err = c.CheckRuns(ctx, check.Head, check.Name)
		if err != nil {
			return progress, err
		}
	}
	var checkpointListed bool
	for _, run := range runs {
		if run.ID == intent.ObjectID {
			checkpointListed = true
		}
		if run.Key == check.Key && run.CheckState != check.CheckState {
			if err := c.UpdateCheckRun(ctx, run.ID, check.CheckState); err != nil {
				return progress, err
			}
		}
	}
	// The list can lag a create. The checkpoint still identifies our run.
	if !checkpointListed {
		return progress, c.UpdateCheckRun(ctx, intent.ObjectID, check.CheckState)
	}
	return progress, nil
}
