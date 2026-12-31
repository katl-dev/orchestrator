package decisions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

const (
	holdPrefix = "hold/"
	holdPost   = "action-needed-hold"
	// These are the comments on the WorkItem's open pull request that point at
	// the statement on the issue.
	holdPointer     = "action-needed-hold-pointer"
	approvalPointer = "approval-pointer"
)

type HoldCategory string

const (
	HoldSpend           HoldCategory = "spend"
	HoldMergeSettings   HoldCategory = "merge-settings"
	HoldFiling          HoldCategory = "filing"
	HoldGrooming        HoldCategory = "grooming"
	HoldQueueRemoval    HoldCategory = "queue-removal"
	HoldStop            HoldCategory = "stopped-attempt"
	HoldReleaseIssue    HoldCategory = "release-issue"
	HoldDependencyCycle HoldCategory = "dependency-cycle"
	HoldManual          HoldCategory = "manual"
)

type HoldState string

const (
	Held     HoldState = "held"
	Released HoldState = "released"
)

type HoldRequest struct {
	Number      int
	Category    HoldCategory
	Cause       string
	What        string
	Cycle       *issues.Cycle[int] `json:"-"`
	Heading     string             `json:"heading,omitempty"`
	Why         string             `json:"why,omitempty"`
	Steps       string             `json:"steps,omitempty"`
	Unconfirmed bool               `json:"unconfirmed,omitempty"`
}

type holdRecord struct {
	Request HoldRequest `json:"request"`
	// PR is the WorkItem's open pull request when the hold was raised, or 0.
	PR int `json:"pr,omitempty"`
	// AdditionalHoldPRs records later pull requests seen open with the label.
	AdditionalHoldPRs []int                         `json:"additional_hold_prs,omitempty"`
	Posts             map[string]github.KeyedCreate `json:"posts,omitempty"`
	Released          time.Time                     `json:"released,omitempty"`
}

// Hold keeps an item held until the maintainer removes its action-needed label.
// The cause identifies one hold across requeues and restarts. If the graph is
// pending or no longer authorizes a new cycle hold at commit, Hold returns an
// empty state, zero delay and nil error without recording or publishing it.
func (d *Decisions) Hold(ctx context.Context, r HoldRequest) (HoldState, time.Duration, error) {
	if r.Number <= 0 || (r.Category != HoldSpend && r.Category != HoldMergeSettings && r.Category != HoldFiling && r.Category != HoldGrooming && r.Category != HoldQueueRemoval && r.Category != HoldStop && r.Category != HoldReleaseIssue && r.Category != HoldDependencyCycle) || strings.TrimSpace(r.Cause) == "" ||
		strings.Contains(r.Cause, "/") || r.Category != HoldDependencyCycle && strings.TrimSpace(r.What) == "" {
		return "", 0, errors.New("invalid hold request")
	}

	if (r.Category == HoldStop || r.Category == HoldReleaseIssue) && (strings.TrimSpace(r.Heading) == "" || strings.TrimSpace(r.Why) == "" || strings.TrimSpace(r.Steps) == "") {
		return "", 0, fmt.Errorf("%s hold requires a heading, reason and steps", r.Category)
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	key := holdKey(r.Number, r.Category, r.Cause)
	var record holdRecord
	row, err := d.load(ctx, key, &record)
	if err != nil {
		return Held, 0, err
	}
	if row.Revision == 0 {
		record.Request = r
		if r.Category == HoldDependencyCycle {
			if r.Cycle == nil || len(r.Cycle.Edges) == 0 {
				return "", 0, errors.New("dependency-cycle hold requires internal links")
			}
			// Record the existing manual hold without publishing a statement
			// or copying labels. Its release must retire this graph's cause
			// before Scope can request another escalation.
			held, labelledPR, err := d.labelHolds(ctx, r.Number, nil)
			if err != nil {
				return Held, 0, err
			}
			if held {
				if labelledPR != 0 {
					record.AdditionalHoldPRs = []int{labelledPR}
				}
				return d.startCycleHold(ctx, key, &record, "open", "observed existing hold", time.Minute)
			}
		}
		// The pull request open at the raise gets the label and the pointer. A
		// repeat reads it from the row.
		if record.PR, err = d.gh.OpenPullRequest(ctx, r.Number); err != nil {
			return Held, 0, err
		}
		if r.Category == HoldDependencyCycle {
			record.Request.What, err = d.cycleWhat(r, record.PR, key.ID)
			if err != nil {
				return Held, 0, err
			}
			return d.startCycleHold(ctx, key, &record, "requested", "requested", nextPass)
		}
		return Held, nextPass, d.write(ctx, key, row, "requested", "requested", "", &record)
	}

	return d.stepHold(ctx, key, row, &record)
}

func (d *Decisions) startCycleHold(ctx context.Context, key controlplane.Key, record *holdRecord, phase, cause string, after time.Duration) (HoldState, time.Duration, error) {
	data, err := json.Marshal(record)
	if err != nil {
		return Held, after, err
	}
	written, err := d.store.WriteIfDependencyRaise(ctx, key, controlplane.Change{
		Phase: phase,
		Cause: cause,
		Data:  data,
	}, record.Request.Number, record.Request.Cause)
	if err == nil && !written {
		return "", 0, nil
	}
	return Held, after, err
}

// RecordManualHold records a label already observed by the WorkItem. Starting
// at "open" uses the ordinary release path without publishing or adding labels.
func (d *Decisions) RecordManualHold(ctx context.Context, number, labelledPR int, lastRelease time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	cause := lastRelease.UTC().Format(time.RFC3339Nano)
	key := holdKey(number, HoldManual, cause)
	record := holdRecord{}
	row, err := d.load(ctx, key, &record)
	// Re-observing the same hold finds its row by the preceding release.
	if err != nil || row.Revision != 0 {
		return err
	}
	record = holdRecord{Request: HoldRequest{Number: number, Category: HoldManual, Cause: cause}, PR: labelledPR}
	return d.write(ctx, key, row, "open", "observed existing hold", "", &record)
}

// PollHold steps an existing hold using its recorded request. A missing
// hold remains absent.
func (d *Decisions) PollHold(ctx context.Context, number int, category HoldCategory, cause string) (HoldState, time.Duration, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	key := holdKey(number, category, cause)
	var record holdRecord
	row, err := d.load(ctx, key, &record)
	if err != nil || row.Revision == 0 {
		return Held, 0, err
	}
	return d.stepHold(ctx, key, row, &record)
}

func (d *Decisions) stepHold(ctx context.Context, key controlplane.Key, row controlplane.Resource, record *holdRecord) (HoldState, time.Duration, error) {
	finished, after, err := d.stepLabelGate(ctx, key, row, record, &record.Posts, labelGate{
		number:            record.Request.Number,
		pr:                record.PR,
		kind:              holdPost,
		pointerKind:       holdPointer,
		terminal:          string(Released),
		body:              d.renderHold(record.Request, record.PR),
		released:          &record.Released,
		additionalHoldPRs: &record.AdditionalHoldPRs,
	})
	if finished {
		return Released, after, err
	}
	return Held, after, err
}

func holdKey(number int, category HoldCategory, cause string) controlplane.Key {
	return controlplane.Key{Kind: controlplane.Decision, ID: fmt.Sprintf("%s%d/%s/%s", holdPrefix, number, category, cause)}
}

// StopStatementID finds the statement checkpoint for a stopped attempt.
func StopStatementID(ctx context.Context, store *controlplane.Store, issue int, attempt string) (int64, error) {
	var record holdRecord
	_, err := load(ctx, store, holdKey(issue, HoldStop, attempt), &record)
	return record.Posts[holdPost].ObjectID, err
}

// WatchReleasedHold advances comment cleanup without applying a hold or
// checking its labels. A zero delay means its watch has finished.
func (d *Decisions) WatchReleasedHold(ctx context.Context, number int, category HoldCategory, cause string) (time.Duration, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	key := holdKey(number, category, cause)
	var record holdRecord
	row, err := d.load(ctx, key, &record)
	if err != nil || row.Phase != string(Released) {
		return 0, err
	}
	_, after, err := d.stepLabelGate(ctx, key, row, &record, &record.Posts, labelGate{
		number:   record.Request.Number,
		pr:       record.PR,
		terminal: string(Released),
	})
	return after, err
}

// labelGate describes one maintainer gate on an issue and, when one was open
// at the raise, its pull request.
type labelGate struct {
	number      int
	pr          int
	kind        string
	pointerKind string
	terminal    string
	body        string
	released    *time.Time
	// additionalHoldPRs tracks labelled open pull requests beyond the one in pr.
	additionalHoldPRs *[]int
}

// stepLabelGate posts the statement and pointer, then raises and polls the
// label gate. A retry finds comments by their checkpoints, and observes label
// membership and removal events before writing a missing label.
func (d *Decisions) stepLabelGate(ctx context.Context, key controlplane.Key, row controlplane.Resource, record any,
	posts *map[string]github.KeyedCreate, g labelGate,
) (finished bool, after time.Duration, err error) {
	now := d.cfg.Now()
	if err := d.watchPosts(ctx, key, &row, record, posts, now, g.number, g.pr, ""); err != nil {
		return false, 0, err
	}
	defer func() {
		if err == nil {
			after = watchRequeue(after, *posts, now)
		}
	}()

	switch row.Phase {
	case "requested":
		if (*posts)[g.kind].ObjectID == 0 {
			if after, err := d.post(ctx, key, &row, record, posts, now, g.number, g.kind, key.ID, g.body); after > 0 || err != nil {
				return false, after, err
			}
			return false, nextPass, nil
		}
		if g.pr != 0 && (*posts)[g.pointerKind].ObjectID == 0 {
			// Without the statement's link there is nothing to point at. A
			// statement that is not listed yet is an error, so the controller
			// retries with its capped, jittered backoff.
			body, err := d.renderPointerFor(ctx, g.number, (*posts)[g.kind].ObjectID, g.body)
			if err != nil {
				return false, 0, err
			}
			if after, err := d.post(ctx, key, &row, record, posts, now, g.pr, g.pointerKind, key.ID, body); after > 0 || err != nil {
				return false, after, err
			}
			return false, nextPass, nil
		}
		var unlabelled []int
		for _, number := range [...]int{g.number, g.pr} {
			if number == 0 {
				continue
			}
			present, err := d.hasLabel(ctx, number)
			if err != nil {
				return false, 0, err
			}
			if !present {
				unlabelled = append(unlabelled, number)
			}
		}
		removed, err := d.holdLabelRemoved(ctx, g, *posts, unlabelled)
		if err != nil {
			return false, 0, err
		}
		if removed {
			return false, nextPass, d.write(ctx, key, row, "open", "label removed during raise", "", record)
		}
		for _, number := range unlabelled {
			if err := d.gh.EnsureLabel(ctx, number, d.label()); err != nil {
				return false, 0, err
			}
		}
		return false, nextPass, d.write(ctx, key, row, "open", "action-needed label set", "", record)
	case "open":
		covered := issues.CoveredHoldPRs(g.pr, *g.additionalHoldPRs)
		held, labelledPR, err := d.labelHolds(ctx, g.number, covered)
		if err != nil {
			return false, 0, err
		}
		if labelledPR != 0 {
			// A repeat finds the pull request already covered by the stored hold.
			*g.additionalHoldPRs = append(*g.additionalHoldPRs, labelledPR)
			return false, time.Minute, d.write(ctx, key, row, "open", "", "", record)
		}
		if held {
			return false, time.Minute, nil
		}
		if g.released != nil {
			*g.released = now
		}
		if err := d.write(ctx, key, row, g.terminal, "label removed", "", record); err != nil {
			return false, 0, err
		}
		return true, 0, nil
	case g.terminal:
		return true, 0, nil
	default:
		return false, 0, fmt.Errorf("%s %q has unexpected phase %q", g.kind, key.ID, row.Phase)
	}
}

// holdLabelRemoved checks each unlabelled item for a removal during the raise.
func (d *Decisions) holdLabelRemoved(ctx context.Context, g labelGate, posts map[string]github.KeyedCreate, unlabelled []int) (bool, error) {
	var statement Comment
	label := d.label()
	for _, number := range unlabelled {
		timeline, err := d.gh.IssueTimeline(ctx, number)
		if err != nil {
			return false, err
		}
		events := make([]issues.HoldTimelineEvent, len(timeline))
		for i, event := range timeline {
			events[i] = issues.HoldTimelineEvent{ID: event.ID, Event: event.Event, Label: event.Label.Name, CreatedAt: event.CreatedAt}
		}
		removed, err := issues.HoldLabelRemoved(events, label, func() (time.Time, int64, error) {
			if statement.ID == 0 {
				var err error
				statement, err = d.statementComment(ctx, g.number, posts[g.kind].ObjectID)
				if err != nil {
					return time.Time{}, 0, err
				}
			}
			comment := statement.ID
			if number == g.pr {
				comment = posts[g.pointerKind].ObjectID
			}
			return statement.CreatedAt, comment, nil
		})
		if err != nil {
			return false, fmt.Errorf("check hold label removal on #%d: %w", number, err)
		}
		if removed {
			return true, nil
		}
	}
	return false, nil
}

// labelHolds checks the issue and its open pull request first. A labelled open
// pull request joins the hold even if the issue or an earlier PR is labelled.
func (d *Decisions) labelHolds(ctx context.Context, issue int, covered []int) (held bool, labelledPR int, err error) {
	issueHeld, err := d.hasLabel(ctx, issue)
	if err != nil {
		return false, 0, err
	}
	pr, err := d.gh.OpenPullRequest(ctx, issue)
	if err != nil {
		return false, 0, err
	}
	if pr != 0 {
		openHeld, err := d.hasLabel(ctx, pr)
		if err != nil {
			return false, 0, err
		}
		if openHeld {
			if issues.ShouldCoverHoldPR(covered, pr) {
				return true, pr, nil
			}
			return true, 0, nil
		}
	}
	if issueHeld {
		return true, 0, nil
	}
	held, err = issues.CoveredHoldPRHeld(covered, func(number int) (bool, error) {
		if number == pr {
			return false, nil // The current open pull request was already checked.
		}
		return d.hasLabel(ctx, number)
	}, func(err error) bool {
		var status *github.StatusError
		return errors.As(err, &status) && status.Status == http.StatusNotFound
	})
	return held, 0, err
}

var errStatementNotListed = errors.New("statement comment is not yet listed")

// renderPointerFor renders the pointer to the statement comment on the issue.
// It fails with errStatementNotListed while the comment list lacks the statement.
func (d *Decisions) renderPointerFor(ctx context.Context, issue int, statementID int64, statement string) (string, error) {
	first, _, _ := strings.Cut(statement, "\n")
	heading, ok := strings.CutPrefix(first, statementHeadingPrefix)
	if !ok {
		return "", fmt.Errorf("statement for #%d has no %q heading", issue, statementHeadingPrefix)
	}
	comment, err := d.statementComment(ctx, issue, statementID)
	if err != nil {
		return "", err
	}
	if comment.URL == "" {
		return "", errStatementNotListed
	}
	return d.renderPointer(issue, heading, comment.URL), nil
}

func (d *Decisions) statementComment(ctx context.Context, issue int, statementID int64) (Comment, error) {
	comments, err := d.gh.Comments(ctx, issue)
	if err != nil {
		return Comment{}, err
	}
	for _, comment := range comments {
		if comment.ID == statementID {
			return comment, nil
		}
	}
	return Comment{}, errStatementNotListed
}
