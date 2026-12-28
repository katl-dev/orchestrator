package decisions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	PR       int                           `json:"pr,omitempty"`
	Posts    map[string]github.KeyedCreate `json:"posts,omitempty"`
	Released time.Time                     `json:"released,omitempty"`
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
			held, err := d.labelHolds(ctx, r.Number)
			if err != nil {
				return Held, 0, err
			}
			if held {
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
		Phase: phase, Cause: cause, Data: data,
	}, record.Request.Number, record.Request.Cause)
	if err == nil && !written {
		return "", 0, nil
	}
	return Held, after, err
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
		number: record.Request.Number, pr: record.PR, kind: holdPost, pointerKind: holdPointer,
		terminal: string(Released), body: d.renderHold(record.Request, record.PR), released: &record.Released,
	})
	if finished {
		return Released, after, err
	}
	return Held, after, err
}

func holdKey(number int, category HoldCategory, cause string) controlplane.Key {
	return controlplane.Key{Kind: controlplane.Decision, ID: fmt.Sprintf("%s%d/%s/%s", holdPrefix, number, category, cause)}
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
		number: record.Request.Number, pr: record.PR, terminal: string(Released),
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
}

// stepLabelGate polls a maintainer gate after posting its statement and setting
// the label on the issue and on the pull request that was open at the raise.
// Each effect is observed on retry through a keyed comment checkpoint or the
// label's set membership, so a repeated pass writes nothing.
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
		if err := d.gh.EnsureLabel(ctx, g.number, d.label()); err != nil {
			return false, 0, err
		}
		if g.pr != 0 {
			if err := d.gh.EnsureLabel(ctx, g.pr, d.label()); err != nil {
				return false, 0, err
			}
		}
		return false, nextPass, d.write(ctx, key, row, "open", "action-needed label set", "", record)
	case "open":
		held, err := d.labelHolds(ctx, g.number)
		if err != nil {
			return false, 0, err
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

// labelHolds reports whether the issue or its open pull request now carries
// the label. The pull request is read afresh: a label on one that closed holds
// nothing, and one the maintainer put on a later pull request still holds.
func (d *Decisions) labelHolds(ctx context.Context, issue int) (bool, error) {
	present, err := d.hasLabel(ctx, issue)
	if err != nil || present {
		return present, err
	}
	pr, err := d.gh.OpenPullRequest(ctx, issue)
	if err != nil || pr == 0 {
		return false, err
	}
	return d.hasLabel(ctx, pr)
}

// renderPointerFor renders the pointer to the statement comment on the issue.
// It fails with errStatementNotListed while the comment list lacks the statement.
var errStatementNotListed = errors.New("statement comment is not yet listed")

func (d *Decisions) renderPointerFor(ctx context.Context, issue int, statementID int64, statement string) (string, error) {
	first, _, _ := strings.Cut(statement, "\n")
	heading, ok := strings.CutPrefix(first, statementHeadingPrefix)
	if !ok {
		return "", fmt.Errorf("statement for #%d has no %q heading", issue, statementHeadingPrefix)
	}
	comments, err := d.gh.Comments(ctx, issue)
	if err != nil {
		return "", err
	}
	for _, comment := range comments {
		if comment.ID == statementID && comment.URL != "" {
			return d.renderPointer(issue, heading, comment.URL), nil
		}
	}
	return "", errStatementNotListed
}
