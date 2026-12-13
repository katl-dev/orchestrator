package github

import (
	"context"
	"fmt"
	"net/url"
)

type compareFile struct {
	Filename, Patch  string
	PreviousFilename string `json:"previous_filename"`
}

// compareFiles reads only the first page, where GitHub returns the file list
// for the entire comparison, regardless of how the commits are paginated.
func (c *Client) compareFiles(ctx context.Context, base, commit string) ([]compareFile, error) {
	path := "/compare/" + url.PathEscape(base) + "..." + url.PathEscape(commit) + "?per_page=1"
	var result struct{ Files []compareFile }
	err := c.getJSON(ctx, c.repoURL(path), &result)
	return result.Files, err
}

// ChangedPaths is the list of paths GitHub reported for a comparison.
// Truncated means the list may omit paths because it hit GitHub's file limit.
type ChangedPaths struct {
	Paths     []string
	Truncated bool
}

// ChangedPaths reads the diff from the merge base of base and commit.
// The commit is addressed by hash and need only exist on an attempt ref.
func (c *Client) ChangedPaths(ctx context.Context, base, commit string) (ChangedPaths, error) {
	files, err := c.compareFiles(ctx, base, commit)
	if err != nil {
		return ChangedPaths{}, fmt.Errorf("read changed paths for %s against %s: %w", commit, base, err)
	}
	if files == nil {
		return ChangedPaths{}, fmt.Errorf("comparison of %s against %s lacks a file list", commit, base)
	}
	result := ChangedPaths{
		Paths: make([]string, 0, len(files)),
		// At the cap the response cannot tell us whether more files exist.
		Truncated: len(files) >= 300,
	}
	for _, file := range files {
		result.Paths = append(result.Paths, file.Filename)
		if file.PreviousFilename != "" {
			result.Paths = append(result.Paths, file.PreviousFilename)
		}
	}
	return result, nil
}
