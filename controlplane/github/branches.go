package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

const repositoryIDQuery = `query RepositoryID($owner: String!, $repo: String!) {
	repository(owner: $owner, name: $repo) { id }
}`

const updateRefsMutation = `mutation UpdateRefs($input: UpdateRefsInput!) {
	updateRefs(input: $input) { clientMutationId }
}`

const absentRefOID = "0000000000000000000000000000000000000000"

func escapeRefPath(ref string) string {
	segments := strings.Split(ref, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	return strings.Join(segments, "/")
}

// MatchingRefs returns full ref names for a prefix such as "heads/release/".
func (c *Client) MatchingRefs(ctx context.Context, prefix string) ([]string, error) {
	var refs []string
	err := readRESTList(ctx, c, c.repoURL("/git/matching-refs/"+escapeRefPath(prefix)), func(row struct{ Ref string }) bool {
		refs = append(refs, row.Ref)
		return true
	})
	return refs, err
}

// BranchHead returns the commit the branch holds, or "" when it does not exist.
func (c *Client) BranchHead(ctx context.Context, branch string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.repoURL("/git/ref/heads/"+escapeRefPath(branch)), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	response, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusNotFound {
		return "", nil
	}
	if err := c.auth.responseError(response); err != nil {
		return "", fmt.Errorf("read branch %q: %w", branch, err)
	}
	var ref struct{ Object struct{ SHA string } }
	if err := json.NewDecoder(response.Body).Decode(&ref); err != nil {
		return "", err
	}
	if ref.Object.SHA == "" {
		return "", fmt.Errorf("read branch %q: GitHub returned no commit", branch)
	}
	return ref.Object.SHA, nil
}

// UpdateBranch asks GitHub, in one updateRefs call, to move the branch from
// before to after, which may be a non-fast-forward. before is "" when the
// branch must not exist yet, and after must name a commit. A failure says
// nothing about whether the move landed: the caller reads the branch with
// BranchHead.
func (c *Client) UpdateBranch(ctx context.Context, branch, before, after string) error {
	if after == "" || after == absentRefOID {
		return errors.New("branch update requires a commit")
	}
	if before == "" {
		before = absentRefOID
	}
	return c.updateBranch(ctx, branch, before, after)
}

// DeleteBranchAtHead removes only the head ref, under the same compare as
// UpdateBranch. The caller reads the branch back to detect a repeated delete.
func (c *Client) DeleteBranchAtHead(ctx context.Context, branch, head string) error {
	if branch == "" || head == "" || head == absentRefOID {
		return errors.New("branch deletion requires an existing head lease")
	}
	return c.updateBranch(ctx, branch, head, absentRefOID)
}

func (c *Client) updateBranch(ctx context.Context, branch, beforeOID, afterOID string) error {
	id, err := c.repositoryID(ctx)
	if err != nil {
		return err
	}
	input := map[string]any{
		"repositoryId": id,
		"refUpdates": []map[string]any{{
			"name":      "refs/heads/" + branch,
			"beforeOid": beforeOID,
			"afterOid":  afterOID,
			"force":     true,
		}},
	}
	_, err = graphPost(ctx, c, updateRefsMutation, map[string]any{"input": input})
	return err
}

func (c *Client) repositoryID(ctx context.Context) (string, error) {
	c.idMu.Lock()
	defer c.idMu.Unlock()
	if c.nodeID != "" {
		return c.nodeID, nil
	}
	repository, err := graphQuery[struct{ ID string }](ctx, c, repositoryIDQuery, map[string]any{})
	if err != nil {
		return "", err
	}
	if repository.ID == "" {
		return "", errors.New("GitHub returned no repository ID")
	}
	c.nodeID = repository.ID
	return c.nodeID, nil
}
