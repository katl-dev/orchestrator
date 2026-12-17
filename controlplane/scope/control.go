package scope

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

const (
	prefix          = issues.ToolPrefix
	actionNeeded    = issues.ActionNeededLabel
	controlKind     = "control-issue"
	controlKey      = "scope"
	strayNoticeKind = "control-issue-duplicate"
	controlTitle    = "seter control issue"
	controlBody     = "Add the `" + actionNeeded + "` label to pause new work and releases. " +
		"Work in flight finishes. Remove the label to resume."
)

type controlGitHub interface {
	AppAccountID(context.Context) (int64, error)
	AppIssuesSince(context.Context, time.Time) ([]github.Issue, error)
	CreateIssue(context.Context, string, string, []string) (int64, error)
	ReopenIssue(context.Context, int) error
	CloseIssueAsDuplicate(context.Context, int, int) error
	IssueComments(context.Context, int) ([]github.Comment, error)
	CreateComment(context.Context, int, string) (int64, error)
}

type controlRecord struct {
	Issue  github.KeyedCreate   `json:"issue"`
	Strays map[int]*strayRecord `json:"strays,omitempty"`

	revision int64
}

type strayRecord struct {
	Closed  bool               `json:"closed,omitempty"`
	Missing bool               `json:"missing,omitempty"`
	Notice  github.KeyedCreate `json:"notice,omitzero"`
}

func readControl(ctx context.Context, store *controlplane.Store) (controlRecord, error) {
	row, err := store.Get(ctx, controlplane.ScopeKey)
	if err != nil {
		return controlRecord{}, err
	}
	record := controlRecord{revision: row.Revision}
	if row.Revision != 0 {
		if err := json.Unmarshal(row.Data, &record); err != nil {
			return controlRecord{}, fmt.Errorf("decode Scope record: %w", err)
		}
	}
	return record, nil
}

func (record *controlRecord) save(ctx context.Context, store *controlplane.Store, step, cause string) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	phase := "opening"
	if record.Issue.ObjectID != 0 {
		phase = "open"
	}
	changed, err := store.Write(ctx, controlplane.ScopeKey, controlplane.Change{
		ExpectedRevision: record.revision, Phase: phase, Data: data,
		Step: step, Cause: cause, RecordEvent: cause != "",
	})
	if changed {
		record.revision++
	}
	return err
}

func hasControlMarker(issue github.Issue) bool {
	key, ok := issues.MarkerKey(issue.Body, prefix, controlKind)
	return ok && key == controlKey
}

func (record controlRecord) skipsNumber(number int) bool {
	return number == int(record.Issue.ObjectID) || record.Strays[number] != nil
}

func (record controlRecord) skipsIssue(issue github.Issue, app int64) bool {
	return record.skipsNumber(issue.Number) || hasControlMarker(issue) && (app == 0 || issue.Author.ID == app)
}

// stepControl returns the numbers seen during the keyed lookup so they can be
// retired as duplicates once a checkpoint exists.
func (r reconciler) stepControl(ctx context.Context, record *controlRecord, now time.Time) (github.Progress, []int, error) {
	create := record.Issue
	var seen []int
	progress, err := create.Step(ctx, now, controlKind, controlKey, github.Scope{
		Repeat: true,
		Lookup: func(ctx context.Context) ([]github.Keyed, error) {
			found, err := r.github.AppIssuesSince(ctx, create.IssueLookupSince())
			if err != nil {
				return nil, fmt.Errorf("look up control issue: %w", err)
			}
			var objects []github.Keyed
			for _, issue := range found {
				if hasControlMarker(issue) {
					seen = append(seen, issue.Number)
					objects = append(objects, github.Keyed{ID: int64(issue.Number), Kind: controlKind, Key: controlKey})
				}
			}
			return objects, nil
		},
		Create: func(ctx context.Context) (int64, error) {
			// The fixed marker lets a lookup find a create whose response was lost.
			return r.github.CreateIssue(ctx, controlTitle, controlBody+"\n\n"+issues.Marker(prefix, controlKind, controlKey), nil)
		},
		Save: func(ctx context.Context) error {
			previous := record.Issue
			delayRefusal(&create, now)
			var cause string
			switch {
			case create.ObjectID != 0 && previous.ObjectID == 0:
				cause = fmt.Sprintf("control issue #%d checkpointed", create.ObjectID)
			case create.Unknown && !previous.Unknown:
				cause = "control issue create outcome unknown"
			case !create.RepeatedAt.Equal(previous.RepeatedAt):
				cause = "control issue create repeated"
			case previous.IntentAt.IsZero():
				cause = "control issue create started"
			}
			record.Issue = create
			if err := record.save(ctx, r.store, "", cause); err != nil {
				record.Issue = previous
				return err
			}
			return nil
		},
	})
	return progress, seen, err
}

// A save enqueues Scope immediately. Persist the refusal delay so the queued
// pass can observe it without sending the same request at once.
func delayRefusal(create *github.KeyedCreate, now time.Time) {
	if create.Refused {
		create.NextAt = now.Add(interval)
	}
}

func (r reconciler) retireStrays(ctx context.Context, record *controlRecord, now time.Time, seen []int, open []github.Issue, app int64) (time.Duration, error) {
	for _, issue := range open {
		if app != 0 && issue.Author.ID == app && hasControlMarker(issue) {
			seen = append(seen, issue.Number)
		}
	}
	discovered := false
	for _, n := range seen {
		if record.skipsNumber(n) {
			continue
		}
		if record.Strays == nil {
			record.Strays = make(map[int]*strayRecord)
		}
		record.Strays[n] = &strayRecord{}
		discovered = true
	}
	// Keep a discovered stray even if a close with a lost response makes it
	// disappear from the open list before we can confirm the close.
	if discovered {
		if err := record.save(ctx, r.store, "", ""); err != nil {
			return interval, err
		}
	}

	after := interval
	var failures error
	for _, n := range slices.Sorted(maps.Keys(record.Strays)) {
		if wait, err := r.retireStray(ctx, record, now, n, app); err != nil {
			failures = errors.Join(failures, fmt.Errorf("retire stray control issue #%d: %w", n, err))
		} else if wait > 0 {
			after = min(after, wait)
		}
	}
	return after, failures
}

func (r reconciler) retireStray(ctx context.Context, record *controlRecord, now time.Time, n int, app int64) (time.Duration, error) {
	stray := record.Strays[n]
	if !stray.Closed {
		// Read current state to detect a close whose response was lost.
		issue, err := r.source.RefreshIssue(ctx, n)
		missing := errors.Is(err, github.ErrNotFound)
		if err != nil && !missing {
			return 0, err
		}
		control := int(record.Issue.ObjectID)
		if !missing && issue.State == "OPEN" {
			if err := r.github.CloseIssueAsDuplicate(ctx, n, control); err != nil {
				return 0, err
			}
		}
		stray.Closed, stray.Missing = true, missing
		step := fmt.Sprintf("retire:%d:%d", control, n)
		cause := fmt.Sprintf("stray control issue #%d retired %s after intent", n, now.Sub(record.Issue.IntentAt))
		if err := record.save(ctx, r.store, step, cause); err != nil {
			stray.Closed, stray.Missing = false, false
			return 0, err
		}
	}
	if stray.Missing || stray.Notice.ObjectID != 0 {
		return 0, nil
	}
	return r.postStrayNotice(ctx, record, now, n, app)
}

func (r reconciler) postStrayNotice(ctx context.Context, record *controlRecord, now time.Time, n int, app int64) (time.Duration, error) {
	stray := record.Strays[n]
	notice := stray.Notice
	key := strconv.Itoa(n)
	progress, err := notice.Step(ctx, now, strayNoticeKind, key, github.Scope{
		Repeat: true,
		// Deliberate duplication: github.MarkedComments, decisions.post and
		// filing.lookupComments also look up keyed comment footers. Share the
		// lookup when #745 moves the callers and preserves their respective scopes.
		Lookup: func(ctx context.Context) ([]github.Keyed, error) {
			comments, err := r.github.IssueComments(ctx, n)
			if err != nil {
				return nil, err
			}
			var found []github.Keyed
			for _, comment := range comments {
				if marker, ok := issues.MarkerKey(comment.Body, prefix, strayNoticeKind); ok && app != 0 && comment.Author.ID == app {
					found = append(found, github.Keyed{ID: comment.ID, Kind: strayNoticeKind, Key: marker})
				}
			}
			return found, nil
		},
		Create: func(ctx context.Context) (int64, error) {
			// On a lost response the lookup checks App-authored comments for this marker.
			body := fmt.Sprintf("This issue is a duplicate of the control issue #%d. A hold here has no effect. "+
				"Use the control issue to pause new work and releases.\n\n%s",
				record.Issue.ObjectID, issues.Marker(prefix, strayNoticeKind, key))
			return r.github.CreateComment(ctx, n, body)
		},
		Save: func(ctx context.Context) error {
			previous := stray.Notice
			delayRefusal(&notice, now)
			stray.Notice = notice
			if err := record.save(ctx, r.store, "", ""); err != nil {
				stray.Notice = previous
				return err
			}
			return nil
		},
	})
	var status *github.StatusError
	if errors.Is(err, github.ErrNotFound) || errors.As(err, &status) && status.Status == http.StatusNotFound {
		stray.Missing = true
		if err := record.save(ctx, r.store, "", ""); err != nil {
			stray.Missing = false
			return 0, err
		}
		return 0, nil
	}
	return progress.After, err
}

// controlAllowsWork reads steering only from the issue named in the store.
func controlAllowsWork(ctx context.Context, store *controlplane.Store, source issueSource, reopen func(context.Context, int) error, trusted func(context.Context, int64) (bool, error)) (bool, error) {
	record, err := readControl(ctx, store)
	if err != nil || record.Issue.ObjectID == 0 {
		return false, err
	}
	n := int(record.Issue.ObjectID)
	issue, err := source.Issue(ctx, n)
	if err != nil {
		return false, fmt.Errorf("read control issue #%d: %w", n, err)
	}
	if issue.State == "CLOSED" {
		// A cached close can outlive a reopen whose response was lost. Read
		// the current state before replaying the write.
		fresh, err := source.RefreshIssue(ctx, n)
		if err != nil {
			return false, fmt.Errorf("refresh closed control issue #%d: %w", n, err)
		}
		if fresh.State == "CLOSED" {
			if err := reopen(ctx, n); err != nil {
				return false, fmt.Errorf("reopen control issue #%d: %w", n, err)
			}
		}
		source.InvalidateIssue(n)
		return false, nil
	}
	for label, attribution := range issue.Labels {
		if issues.SameLabel(label, actionNeeded) {
			ok, err := trusted(ctx, attribution.Actor.ID)
			if err != nil {
				return false, fmt.Errorf("attribute hold on control issue #%d: %w", n, err)
			}
			if ok {
				return false, nil
			}
		}
	}
	return issue.State == "OPEN", nil
}
