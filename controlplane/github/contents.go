package github

import (
	"context"
	"errors"
)

var (
	ErrFileMissing  = errors.New("file does not exist at the head")
	ErrNotFile      = errors.New("path is not a file")
	ErrFileBinary   = errors.New("file is binary")
	ErrFileTooLarge = errors.New("file is too large for GitHub to return")
)

const fileAtQuery = `query FileAt($owner: String!, $repo: String!, $expression: String!) {
	repository(owner: $owner, name: $repo) {
		object(expression: $expression) {
			__typename
			... on Blob { text isBinary isTruncated }
		}
	}
}`

// FileAt reads a text blob from the tree at a commit.
//
// Deliberate duplication: FileAt in kindling/internal/github/github.go serves
// the same read through the REST contents API. Share it when Kindling can
// use this GitHub client and read the blob without following symlinks.
func (c *Client) FileAt(ctx context.Context, path, commit string) (string, error) {
	result, err := graphQuery[struct {
		Object *struct {
			Type                  string `json:"__typename"`
			Text                  *string
			IsBinary, IsTruncated bool
		}
	}](ctx, c, fileAtQuery, map[string]any{"expression": commit + ":" + path})
	if err != nil {
		return "", err
	}
	object := result.Object
	switch {
	case object == nil:
		return "", ErrFileMissing
	case object.Type != "Blob":
		return "", ErrNotFile
	case object.IsBinary:
		return "", ErrFileBinary
	case object.IsTruncated:
		return "", ErrFileTooLarge
	case object.Text == nil:
		return "", errors.New("GitHub returned a text blob without text")
	default:
		return *object.Text, nil
	}
}
