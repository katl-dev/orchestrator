package github

import (
	"context"
	"fmt"
	"net/url"
)

// WalkFirstParents visits commit and each of its first parents, newest first,
// until visit returns false, reports an error, or reaches the root.
func (c *Client) WalkFirstParents(ctx context.Context, commit string, visit func(commit, parent string) (bool, error)) error {
	type commitEntry struct {
		SHA     string
		Parents []struct{ SHA string }
	}
	for commit != "" {
		var entry commitEntry
		// Anchor each read at the wanted commit so no page of side-branch
		// history must be scanned to reach its first parent.
		endpoint := c.repoURL("/commits?sha=" + url.QueryEscape(commit) + "&per_page=1")
		if err := readRESTList(ctx, c, endpoint, func(row commitEntry) bool {
			entry = row
			return false
		}); err != nil {
			return err
		}
		if entry.SHA != commit || entry.Parents == nil {
			return fmt.Errorf("GitHub commit history lacks first-parent data for %s", commit)
		}
		var parent string
		if len(entry.Parents) > 0 {
			parent = entry.Parents[0].SHA
		}
		if more, err := visit(commit, parent); err != nil || !more {
			return err
		}
		commit = parent
	}
	return nil
}
