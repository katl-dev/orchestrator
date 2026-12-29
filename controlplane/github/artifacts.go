package github

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
)

type WorkflowArtifact struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Size    int64  `json:"size_in_bytes"`
	Expired bool   `json:"expired"`
}

// WorkflowArtifacts reads all artifacts kept by one workflow run.
func (c *Client) WorkflowArtifacts(ctx context.Context, runID int64) ([]WorkflowArtifact, error) {
	var artifacts []WorkflowArtifact
	err := c.restPages(c.repoURL(workflowRunPath(runID)+"/artifacts")+"?per_page=100", 0, func(next string) (string, error) {
		var page struct {
			Artifacts []WorkflowArtifact `json:"artifacts"`
		}
		link, err := c.restJSON(ctx, http.MethodGet, next, nil, &page)
		if err != nil {
			return "", err
		}
		if page.Artifacts == nil {
			return "", errors.New("GitHub response is missing the artifacts array")
		}
		artifacts = append(artifacts, page.Artifacts...)
		return link, nil
	})
	return artifacts, err
}

// ArtifactArchive downloads a zip archive up to the caller's byte limit.
func (c *Client) ArtifactArchive(ctx context.Context, id int64, limit int) ([]byte, error) {
	download, err := c.actionsDownload(ctx, fmt.Sprintf("/actions/artifacts/%d/zip", id), "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = download.Body.Close() }()
	if download.StatusCode != http.StatusOK {
		return nil, &StatusError{Status: download.StatusCode}
	}
	if download.ContentLength > int64(limit) {
		return nil, fmt.Errorf("artifact %d exceeds %d bytes", id, limit)
	}
	data, err := io.ReadAll(io.LimitReader(download.Body, int64(limit)+1))
	if err == nil && len(data) > limit {
		return nil, fmt.Errorf("artifact %d exceeds %d bytes", id, limit)
	}
	return data, err
}
