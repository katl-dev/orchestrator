package github

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"maps"
	"net/url"
)

const changeQuery = `query CommitChange($owner: String!, $repo: String!, $commit: GitObjectID!) {
	repository(owner: $owner, name: $repo) {
		defaultBranchRef { target { oid } }
		object(oid: $commit) { ... on Commit { tree { oid } } }
	}
}`

// ErrTruncatedTree means GitHub could not fit a recursive tree in its response.
var ErrTruncatedTree = errors.New("GitHub truncated the recursive tree")

// Change describes the complete set of file changes from a commit's merge
// base with the default branch. The zero value represents an unknown change.
type Change struct {
	entries map[string]entryChange
}

type treeEntry struct {
	Mode string
	Type string
	SHA  string
}

type entryChange struct {
	before, after treeEntry
}

// Paths yields changed paths, including both names of a renamed file.
func (d Change) Paths() iter.Seq[string] { return maps.Keys(d.entries) }

// Equal reports whether two known changes have identical old and new entries
// at every changed path, including their modes and object IDs.
func (d Change) Equal(other Change) bool {
	return d.entries != nil && other.entries != nil && maps.Equal(d.entries, other.entries)
}

// CommitChange reads a commit's change against its merge base with the current
// default branch. Every error returns an unknown change.
func (c *Client) CommitChange(ctx context.Context, commit string) (Change, error) {
	data, err := graphQuery[struct {
		DefaultBranchRef struct{ Target struct{ OID string } }
		Object           struct{ Tree struct{ OID string } }
	}](ctx, c, changeQuery, map[string]any{"commit": commit})
	if err != nil {
		return Change{}, err
	}
	base, headTree := data.DefaultBranchRef.Target.OID, data.Object.Tree.OID
	if base == "" || headTree == "" {
		return Change{}, errors.New("GitHub returned no default branch head or commit tree")
	}
	repoURL := c.baseURL + "/repos/" + c.auth.repositoryPath
	var comparison struct {
		MergeBase struct {
			SHA    string
			Commit struct{ Tree struct{ SHA string } }
		} `json:"merge_base_commit"`
	}
	compareURL := repoURL + "/compare/" + url.PathEscape(base) + "..." + url.PathEscape(commit)
	if err := c.getJSON(ctx, compareURL+"?per_page=1", &comparison); err != nil {
		return Change{}, fmt.Errorf("read GitHub merge base: %w", err)
	}
	baseTree := comparison.MergeBase.Commit.Tree.SHA
	if comparison.MergeBase.SHA == "" || baseTree == "" {
		return Change{}, errors.New("GitHub returned no merge base commit or tree")
	}
	before, err := c.readTree(ctx, repoURL, baseTree)
	if err != nil {
		return Change{}, err
	}
	after, err := c.readTree(ctx, repoURL, headTree)
	if err != nil {
		return Change{}, err
	}
	entries := make(map[string]entryChange)
	for name, old := range before {
		if current := after[name]; old != current {
			entries[name] = entryChange{before: old, after: current}
		}
	}
	for name, current := range after {
		if _, exists := before[name]; !exists {
			entries[name] = entryChange{after: current}
		}
	}
	return Change{entries: entries}, nil
}

func (c *Client) readTree(ctx context.Context, repoURL, oid string) (map[string]treeEntry, error) {
	var result struct {
		Truncated *bool
		Tree      []struct {
			Path string
			treeEntry
		}
	}
	if err := c.getJSON(ctx, repoURL+"/git/trees/"+url.PathEscape(oid)+"?recursive=1", &result); err != nil {
		return nil, fmt.Errorf("read GitHub tree %s: %w", oid, err)
	}
	if result.Truncated != nil && *result.Truncated {
		return nil, fmt.Errorf("tree %s: %w", oid, ErrTruncatedTree)
	}
	if result.Tree == nil || result.Truncated == nil {
		return nil, fmt.Errorf("GitHub returned an incomplete tree %s", oid)
	}
	entries := make(map[string]treeEntry, len(result.Tree))
	for _, entry := range result.Tree {
		if entry.Type == "tree" {
			continue
		}
		if entry.Path == "" || entry.Type == "" || entry.Mode == "" || entry.SHA == "" {
			return nil, fmt.Errorf("GitHub returned an incomplete entry in tree %s", oid)
		}
		entries[entry.Path] = entry.treeEntry
	}
	return entries, nil
}
