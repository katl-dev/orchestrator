package github

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type compareFile struct {
	Filename, Patch  string
	PreviousFilename string `json:"previous_filename"`
}

type comparison struct {
	Files   []compareFile
	Commits []struct {
		SHA    string
		Commit struct{ Message string }
	}
	BehindBy  *int                 `json:"behind_by"`
	MergeBase struct{ SHA string } `json:"merge_base_commit"`
}

func (c *Client) compareURL(base, head string, perPage int) string {
	return c.repoURL("/compare/" + url.PathEscape(base) + "..." + url.PathEscape(head) + "?per_page=" + strconv.Itoa(perPage))
}

// compareFirst reads the first page, which holds the file list for the comparison.
func (c *Client) compareFirst(ctx context.Context, base, head string) (comparison, error) {
	var result comparison
	err := c.getJSON(ctx, c.compareURL(base, head, 1), &result)
	return result, err
}

func (c *Client) compareFiles(ctx context.Context, base, head string) ([]compareFile, error) {
	result, err := c.compareFirst(ctx, base, head)
	return result.Files, err
}

// ComparePatches returns the file paths and patches GitHub reports for the comparison.
func (c *Client) ComparePatches(ctx context.Context, base, head string) ([]byte, error) {
	files, err := c.compareFiles(ctx, base, head)
	if err != nil {
		return nil, err
	}
	var diff strings.Builder
	for _, file := range files {
		if file.PreviousFilename != "" {
			fmt.Fprintf(&diff, "File %s (was %s)\n", file.Filename, file.PreviousFilename)
		} else {
			fmt.Fprintf(&diff, "File %s\n", file.Filename)
		}
		fmt.Fprintln(&diff, file.Patch)
	}
	return []byte(diff.String()), nil
}

type ComparedCommit struct {
	SHA, Title string
}

// CompareCommits returns the commits ahead of base in GitHub's comparison order.
func (c *Client) CompareCommits(ctx context.Context, base, head string) ([]ComparedCommit, error) {
	var commits []ComparedCommit
	err := c.restPages(c.compareURL(base, head, 100), 0, func(page string) (string, error) {
		var result comparison
		link, err := c.restJSON(ctx, http.MethodGet, page, nil, &result)
		if err != nil {
			return "", err
		}
		for _, commit := range result.Commits {
			title, _, _ := strings.Cut(commit.Commit.Message, "\n")
			commits = append(commits, ComparedCommit{SHA: commit.SHA, Title: title})
		}
		return link, nil
	})
	return commits, err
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
