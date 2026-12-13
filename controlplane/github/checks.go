package github

import (
	"context"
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
		Status: state.Status, Conclusion: state.Conclusion,
		Output: checkOutput{Title: state.Title, Summary: state.Summary},
	}
}

// CheckRuns lists all runs of the given name on the head that belong to the App.
//
// Deliberate duplication: readRulesets in settings.go also reads numbered REST
// pages until a short raw page. Keeping the loop here keeps the App and name
// filters next to the listing. Share it when a third REST reader needs the same
// pagination contract.
func (c *Client) CheckRuns(ctx context.Context, head, name string) ([]CheckRun, error) {
	const pageSize = 100
	base := fmt.Sprintf("%s/repos/%s/commits/%s/check-runs", c.baseURL, c.auth.repositoryPath, url.PathEscape(head))
	var runs []CheckRun
	for page := 1; ; page++ {
		var result struct {
			Runs []struct {
				ID   int64
				Name string
				Key  string `json:"external_id"`
				App  *struct{ ID int64 }
				checkRunState
			} `json:"check_runs"`
		}
		// GitHub's default filter can hide a stray with the same name.
		target := fmt.Sprintf("%s?check_name=%s&filter=all&per_page=%d&page=%d", base, url.QueryEscape(name), pageSize, page)
		if err := c.getJSON(ctx, target, &result); err != nil {
			return nil, fmt.Errorf("list check runs %q on %s page %d: %w", name, head, page, err)
		}
		for _, run := range result.Runs {
			if run.App == nil || run.App.ID != c.appID || run.Name != name {
				continue
			}
			runs = append(runs, CheckRun{
				ID: run.ID, Key: run.Key,
				CheckState: CheckState{
					Status: run.Status, Conclusion: run.Conclusion,
					Title: run.Output.Title, Summary: run.Output.Summary,
				},
			})
		}
		// Only the raw page size shows whether there is another page.
		if len(result.Runs) < pageSize {
			return runs, nil
		}
	}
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
