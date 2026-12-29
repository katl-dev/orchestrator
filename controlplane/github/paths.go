package github

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/target"
)

// ComparedFile is a changed file on the first page of a comparison.
type ComparedFile struct {
	Filename, Patch, Status string
	Additions, Deletions    int
	PreviousFilename        string `json:"previous_filename"`
}

type comparison struct {
	Files   []ComparedFile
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

func (c *Client) compareFiles(ctx context.Context, base, head string) ([]ComparedFile, error) {
	result, err := c.compareFirst(ctx, base, head)
	return result.Files, err
}

// LineAdded reports whether the head added at since the earlier reviewed head.
func (c *Client) LineAdded(ctx context.Context, earlier, head string, at field.Location) (review.Added, error) {
	comparison, err := c.compareFirst(ctx, earlier, head)
	if err != nil {
		return review.DiffUnreadable, err
	}
	if comparison.MergeBase.SHA != earlier {
		paths, err := c.TreeDiff(ctx, earlier, head)
		if err == nil && !paths.Truncated && !slices.Contains(paths.Paths, at.Path()) {
			return review.OffAddedLines, nil
		}
		return review.DiffUnreadable, err
	}
	for _, file := range comparison.Files {
		if file.Filename == at.Path() {
			return lineInPatch(file, at.Line()), nil
		}
	}
	if comparison.Files != nil && len(comparison.Files) < ComparisonFileLimit {
		return review.OffAddedLines, nil
	}
	return review.DiffUnreadable, nil
}

func lineInPatch(file ComparedFile, line int) review.Added {
	found, added := false, false
	additions, deletions := 0, 0
	for hunk := range gitdiff.Hunks(file.Patch) {
		found = true
		oldCount, newCount := 0, 0
		for _, text := range hunk.Lines {
			switch text[0] {
			case '+':
				additions++
				added = added || hunk.New.Line+newCount == line
				newCount++
			case ' ':
				newCount++
				oldCount++
			case '-':
				deletions++
				oldCount++
			case '\\':
				// No-newline marker.
			default:
				return review.DiffUnreadable
			}
		}
		if oldCount != hunk.Old.Lines || newCount != hunk.New.Lines {
			return review.DiffUnreadable
		}
	}
	// Even complete hunks can be followed by missing hunks.
	switch {
	case !found || additions != file.Additions || deletions != file.Deletions:
		return review.DiffUnreadable
	case added:
		return review.OnAddedLine
	default:
		return review.OffAddedLines
	}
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

// ComparisonBase uses the observed base commit when available.
func ComparisonBase(ref, oid string) string {
	if oid != "" {
		return oid
	}
	return ref
}

// ComparedFiles holds the changed files GitHub reports for a comparison.
type ComparedFiles struct {
	Files     []ComparedFile
	Truncated bool
}

// ComparisonFileLimit is the maximum number of files GitHub lists in a comparison.
const ComparisonFileLimit = 300

// CompareFiles reads the file list from the merge base of base and commit.
func (c *Client) CompareFiles(ctx context.Context, base, commit string) (ComparedFiles, error) {
	files, err := c.compareFiles(ctx, base, commit)
	if err != nil {
		return ComparedFiles{}, err
	}
	if files == nil {
		return ComparedFiles{}, fmt.Errorf("comparison of %s against %s lacks a file list", commit, base)
	}
	// At the cap the response cannot tell us whether more files exist.
	return ComparedFiles{Files: files, Truncated: len(files) >= ComparisonFileLimit}, nil
}

// ChangedPaths is the set of paths affected by a diff.
// Truncated means the list may omit paths because it hit a GitHub limit.
type ChangedPaths struct {
	Paths     []string
	Truncated bool
}

// Matches reports whether a path matches a glob or an omitted path could match.
func (changed ChangedPaths) Matches(globs []string) bool {
	return changed.Truncated || slices.ContainsFunc(changed.Paths, func(name string) bool {
		return target.MatchPath(globs, name)
	})
}

// ChangedPaths reads the diff from the merge base of base and commit.
// The commit is addressed by hash and need only exist on an attempt ref.
func (c *Client) ChangedPaths(ctx context.Context, base, commit string) (ChangedPaths, error) {
	compared, err := c.CompareFiles(ctx, base, commit)
	if err != nil {
		return ChangedPaths{}, fmt.Errorf("read changed paths for %s against %s: %w", commit, base, err)
	}
	result := ChangedPaths{
		Paths:     make([]string, 0, len(compared.Files)),
		Truncated: compared.Truncated,
	}
	for _, file := range compared.Files {
		result.Paths = append(result.Paths, file.Filename)
		if file.PreviousFilename != "" {
			result.Paths = append(result.Paths, file.PreviousFilename)
		}
	}
	return result, nil
}

type treeEntry struct {
	Path, Mode, Type, SHA string
}

func (c *Client) commitTree(ctx context.Context, commit string) (map[string]treeEntry, bool, error) {
	path := "/git/trees/" + url.PathEscape(commit) + "?recursive=1"
	var result struct {
		Tree      []treeEntry
		Truncated bool
	}
	if err := c.getJSON(ctx, c.repoURL(path), &result); err != nil {
		return nil, false, fmt.Errorf("read tree for %s: %w", commit, err)
	}
	if result.Tree == nil {
		return nil, false, fmt.Errorf("response for tree %s lacks an entry list", commit)
	}
	entries := make(map[string]treeEntry, len(result.Tree))
	for _, entry := range result.Tree {
		if entry.Type != "tree" {
			entries[entry.Path] = entry
		}
	}
	return entries, result.Truncated, nil
}

// TreeDiff compares the entries of two commit trees directly. A rename affects
// both paths, and a mode change counts even when the object ID stays the same.
func (c *Client) TreeDiff(ctx context.Context, from, to string) (ChangedPaths, error) {
	before, beforeTruncated, err := c.commitTree(ctx, from)
	if err != nil {
		return ChangedPaths{}, err
	}
	after, afterTruncated, err := c.commitTree(ctx, to)
	if err != nil {
		return ChangedPaths{}, err
	}
	diff := ChangedPaths{Truncated: beforeTruncated || afterTruncated}
	for path, entry := range before {
		if next, ok := after[path]; !ok || entry != next {
			diff.Paths = append(diff.Paths, path)
		}
	}
	for path := range after {
		if _, present := before[path]; !present {
			diff.Paths = append(diff.Paths, path)
		}
	}
	slices.Sort(diff.Paths)
	return diff, nil
}
