package github

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
)

// CheckAnnotation is a file location and message reported by a check run.
type CheckAnnotation struct {
	Path    string
	Line    int `json:"start_line"`
	Message string
}

// FirstFailureAnnotation reads the first failure in GitHub's annotation order.
//
// Deliberate duplication: FailureAnnotations in
// kindling/internal/github/github.go reads the same endpoint. Share the
// annotation reader when both clients use one REST transport.
func (c *Client) FirstFailureAnnotation(ctx context.Context, runID int64) (*CheckAnnotation, error) {
	var first *CheckAnnotation
	url := c.repoURL(fmt.Sprintf("/check-runs/%d/annotations?per_page=100", runID))
	err := readRESTList(ctx, c, url, func(row struct {
		CheckAnnotation
		Level string `json:"annotation_level"`
	},
	) bool {
		if row.Level == "failure" {
			first = &row.CheckAnnotation
			return false
		}
		return true
	})
	return first, err
}

// JobLog reads the end of an Actions job's log, bounded by keep bytes.
func (c *Client) JobLog(ctx context.Context, jobID int64, keep int) ([]byte, error) {
	if keep <= 0 {
		return nil, nil
	}
	download, err := c.actionsDownload(ctx, fmt.Sprintf("/actions/jobs/%d/logs", jobID), fmt.Sprintf("bytes=-%d", keep))
	if err != nil {
		return nil, err
	}
	defer func() { _ = download.Body.Close() }()
	if download.StatusCode == http.StatusRequestedRangeNotSatisfiable && download.Header.Get("Content-Range") == "bytes */0" {
		return nil, nil
	}
	if download.StatusCode != http.StatusOK && download.StatusCode != http.StatusPartialContent {
		return nil, &StatusError{Status: download.StatusCode}
	}
	return readLogTail(download.Body, keep)
}

// actionsDownload follows the signed redirect using the unauthenticated
// transport. No error from that transport may expose the signed URL.
func (c *Client) actionsDownload(ctx context.Context, path, byteRange string) (*http.Response, error) {
	apiURL := c.repoURL(path)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	response, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusFound {
		if err := c.auth.responseError(response); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("expected an Actions download redirect, got HTTP %d", response.StatusCode)
	}
	location, err := response.Location()
	if err != nil || location.User != nil ||
		(location.Scheme != "https" && (location.Scheme != "http" || req.URL.Scheme == "https")) {
		return nil, fmt.Errorf("invalid Actions download redirect for %s", path)
	}
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, location.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("invalid Actions download request for %s", path)
	}
	// The signed URL authorizes this request. The App transport would attach
	// the installation token to the storage host.
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	download, err := c.auth.raw.Do(req)
	if err != nil {
		// The transport's error can include the signed URL.
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, context.DeadlineExceeded
		}
		return nil, fmt.Errorf("could not download Actions data for %s", path)
	}
	return download, nil
}

func readLogTail(body io.Reader, keep int) ([]byte, error) {
	tail := make([]byte, keep)
	next := 0
	full := false
	for {
		n, err := body.Read(tail[next:])
		next += n
		if next == len(tail) {
			full = true
			next = 0
		}
		switch err {
		case nil:
			continue
		case io.EOF:
			if !full {
				return bytes.Clone(tail[:next]), nil
			}
			// Rotate from the oldest byte so the most recent bytes come last.
			slices.Reverse(tail[:next])
			slices.Reverse(tail[next:])
			slices.Reverse(tail)
			return tail, nil
		default:
			return nil, err
		}
	}
}
