package github

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
)

const (
	reviewMarkerKind = "review"
	pendingReview    = "PENDING"
)

// ReviewKey identifies one review on a pull request by its reviewer attempt.
func ReviewKey(pr int, attempt string) string {
	return strconv.Itoa(pr) + "/" + attempt
}

// ReviewRecord keeps the identity and write progress of a judged review.
// The caller supplies Head and Plan from the attempt and persists it with Save.
type ReviewRecord struct {
	Head      string      `json:"head"`
	Plan      string      `json:"plan"`
	Create    KeyedCreate `json:"create"`
	Submitted bool        `json:"submitted"`
}

type reviewRange struct {
	first, count int
}

type reviewDiff map[string][]reviewRange

func (d reviewDiff) contains(at field.Location) bool {
	for _, lines := range d[at.Path()] {
		if at.Line() >= lines.first && at.Line()-lines.first < lines.count {
			return true
		}
	}
	return false
}

var reviewHunk = regexp.MustCompile(`^@@ -[0-9]+(?:,[0-9]+)? \+([0-9]+)(?:,([0-9]+))? @@`)

func (c *Client) pullRequestURL(pr int) string {
	return fmt.Sprintf("%s/repos/%s/pulls/%d", c.baseURL, c.auth.repositoryPath, pr)
}

func (c *Client) reviewDiffLines(ctx context.Context, pr int, head string) (reviewDiff, error) {
	var pull struct{ Base struct{ Ref string } }
	if err := c.getJSON(ctx, c.pullRequestURL(pr), &pull); err != nil {
		return nil, fmt.Errorf("read base of pull request %d: %w", pr, err)
	}
	if pull.Base.Ref == "" || head == "" {
		return nil, fmt.Errorf("review of pull request %d needs a base ref and judged head", pr)
	}
	// Compare against the judged commit even if the PR head has moved.
	files, err := c.compareFiles(ctx, pull.Base.Ref, head)
	if err != nil {
		return nil, fmt.Errorf("read review diff for pull request %d at %s: %w", pr, head, err)
	}
	diff := make(reviewDiff)
	for _, file := range files {
		for line := range strings.SplitSeq(file.Patch, "\n") {
			match := reviewHunk.FindStringSubmatch(line)
			if match == nil {
				continue
			}
			first, err := strconv.Atoi(match[1])
			if err != nil {
				return nil, fmt.Errorf("read new-side hunk start for %q: %w", file.Filename, err)
			}
			count := 1
			if match[2] != "" {
				count, err = strconv.Atoi(match[2])
				if err != nil {
					return nil, fmt.Errorf("read new-side hunk length for %q: %w", file.Filename, err)
				}
			}
			if count > 0 {
				diff[file.Filename] = append(diff[file.Filename], reviewRange{first, count})
			}
		}
	}
	return diff, nil
}

type appReview struct {
	ID          int64
	Body, State string
	Commit      string `json:"commit_id"`
}

func (c *Client) appReviews(ctx context.Context, pr int) ([]appReview, error) {
	id, err := c.AppAccountID(ctx)
	if err != nil {
		return nil, err
	}
	type reviewRow struct {
		appReview
		User struct{ ID int64 }
	}
	var result []appReview
	target := c.pullRequestURL(pr) + "/reviews?per_page=100"
	if err := readRESTList(ctx, c, target, func(row reviewRow) bool {
		if row.User.ID == id {
			result = append(result, row.appReview)
		}
		return true
	}); err != nil {
		return nil, fmt.Errorf("list App reviews of pull request %d: %w", pr, err)
	}
	return result, nil
}

// createPendingReview posts the body and comments together. KeepReview saves
// the intent before the POST and recovers a lost response by the body's marker.
func (c *Client) createPendingReview(ctx context.Context, pr int, head, body string, comments []reviewComment) (int64, error) {
	payload := struct {
		Commit   string          `json:"commit_id"`
		Body     string          `json:"body"`
		Comments []reviewComment `json:"comments,omitempty"`
	}{head, body, comments}
	var created struct{ ID int64 }
	target := c.pullRequestURL(pr) + "/reviews"
	if _, err := c.restJSON(ctx, http.MethodPost, target, payload, &created); err != nil {
		return 0, fmt.Errorf("create pending review of pull request %d at %s: %w", pr, head, err)
	}
	return created.ID, nil
}

func (c *Client) reviewURL(pr int, id int64) string {
	return fmt.Sprintf("%s/reviews/%d", c.pullRequestURL(pr), id)
}

// ReviewHTMLURL links to the submitted review on the pull request.
func (c *Client) ReviewHTMLURL(pr int, id int64) string {
	return fmt.Sprintf("https://github.com/%s/pull/%d#pullrequestreview-%d", c.auth.repositoryPath, pr, id)
}

func (c *Client) reviewState(ctx context.Context, pr int, id int64) (string, error) {
	var result struct{ State string }
	if err := c.getJSON(ctx, c.reviewURL(pr, id), &result); err != nil {
		return "", fmt.Errorf("read review %d of pull request %d: %w", id, pr, err)
	}
	return result.State, nil
}

// submitReview reads the state before submitting, so a repeat after a lost
// response sees the submitted review and leaves its body and comments alone.
func (c *Client) submitReview(ctx context.Context, pr int, id int64) error {
	state, err := c.reviewState(ctx, pr, id)
	if err != nil {
		return err
	}
	switch state {
	case "APPROVED", "CHANGES_REQUESTED", "COMMENTED", "DISMISSED":
		return nil
	case pendingReview:
		target := c.reviewURL(pr, id) + "/events"
		if _, err := c.restJSON(ctx, http.MethodPost, target, map[string]string{"event": "COMMENT"}, nil); err != nil {
			return fmt.Errorf("submit review %d of pull request %d: %w", id, pr, err)
		}
		return nil
	default:
		return fmt.Errorf("unexpected state %q for review %d of pull request %d", state, id, pr)
	}
}

// deletePendingReview retires a stray. A fresh list skips the deleted review,
// and the keyed retirement treats a 404 as done after a lost response.
func (c *Client) deletePendingReview(ctx context.Context, pr int, id int64) error {
	_, err := c.restJSON(ctx, http.MethodDelete, c.reviewURL(pr, id), nil, nil)
	return err
}

func keyedPendingReviews(listed []appReview, prefix string) []Keyed {
	var pending []Keyed
	for _, item := range listed {
		if key, ok := issues.MarkerKey(item.Body, prefix, reviewMarkerKind); ok && item.State == pendingReview {
			pending = append(pending, Keyed{ID: item.ID, Kind: reviewMarkerKind, Key: key})
		}
	}
	return pending
}

// KeepReview checkpoints and submits one App review. The caller supplies Save,
// Checkpointed and Retired, and requeues on Progress.After even when Done.
func (c *Client) KeepReview(ctx context.Context, now time.Time, prefix string, pr int, attempt string, output ReviewOutput, record *ReviewRecord, scope Scope) (Progress, error) {
	key := ReviewKey(pr, attempt)
	var body string
	var comments []reviewComment
	scope.Repeat, scope.SharedRefusal = true, true
	scope.Create = func(ctx context.Context) (int64, error) {
		return c.createPendingReview(ctx, pr, record.Head, body, comments)
	}
	scope.Delete = func(ctx context.Context, id int64) error {
		return c.deletePendingReview(ctx, pr, id)
	}
	scope.Prepare = func(ctx context.Context) error {
		var diff reviewDiff
		if output.Architecture == nil {
			var err error
			diff, err = c.reviewDiffLines(ctx, pr, record.Head)
			if err != nil {
				return err
			}
		}
		var err error
		body, comments, err = renderReview(output, diff, issues.Marker(prefix, reviewMarkerKind, key))
		if err != nil {
			return err
		}
		return c.settlePendingReviews(ctx, now, prefix, pr, key, scope)
	}
	scope.Lookup = func(ctx context.Context) ([]Keyed, error) {
		listed, err := c.appReviews(ctx, pr)
		if err != nil {
			return nil, err
		}
		var objects []Keyed
		if record.Create.ObjectID == 0 {
			// Prefer the earliest submitted review with our key. A later
			// attempt can have submitted it, and only pending strays can be deleted.
			for _, item := range listed {
				itemKey, ok := issues.MarkerKey(item.Body, prefix, reviewMarkerKind)
				if ok && itemKey == key && item.State != pendingReview {
					objects = append(objects, Keyed{ID: item.ID, Kind: reviewMarkerKind, Key: key})
					break
				}
			}
		}
		return append(objects, keyedPendingReviews(listed, prefix)...), nil
	}
	progress, err := record.Create.Step(ctx, now, reviewMarkerKind, key, scope)
	if err != nil || !progress.Done || record.Submitted {
		return progress, err
	}
	progress.Done = false
	if err := c.submitReview(ctx, pr, record.Create.ObjectID); err != nil {
		return progress, err
	}
	record.Submitted = true
	if err := scope.Save(ctx); err != nil {
		record.Submitted = false
		return progress, err
	}
	progress.Done = true
	return progress, nil
}

func (c *Client) settlePendingReviews(ctx context.Context, now time.Time, prefix string, pr int, key string, scope Scope) error {
	listed, err := c.appReviews(ctx, pr)
	if err != nil {
		return err
	}
	retired, err := retireOtherKeys(ctx, now, reviewMarkerKind, key, keyedPendingReviews(listed, prefix), scope)
	if err != nil {
		return err
	}
	for _, item := range listed {
		if item.State != pendingReview || retired[item.ID] {
			continue
		}
		itemKey, _ := issues.MarkerKey(item.Body, prefix, reviewMarkerKind)
		if itemKey != key {
			if err := c.submitReview(ctx, pr, item.ID); err != nil {
				return err
			}
		}
	}
	return nil
}
