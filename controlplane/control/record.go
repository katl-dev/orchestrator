// Package control owns the checkpoint and steering gate of the control issue.
package control

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

const (
	IssueKind      = "control-issue"
	IssueMarkerKey = "scope"
)

// HasMarker reports whether the issue carries the control issue's marker.
func HasMarker(issue github.Issue) bool {
	key, ok := issues.MarkerKey(issue.Body, issues.ToolPrefix, IssueKind)
	return ok && key == IssueMarkerKey
}

// SkipsNumber reports whether the issue is a checkpointed control issue or stray.
func SkipsNumber(record Record, number int) bool {
	return number == int(record.Issue.ObjectID) || record.Strays[number] != nil
}

// SkipsIssue also recognizes App control issues that lost their checkpoints.
func SkipsIssue(record Record, issue github.Issue, app int64) bool {
	return SkipsNumber(record, issue.Number) || HasMarker(issue) && (app == 0 || issue.Author.ID == app)
}

// Record is the Scope row that checkpoints the control issue.
type Record struct {
	Issue  github.KeyedCreate `json:"issue"`
	Strays map[int]*Stray     `json:"strays,omitempty"`

	revision int64
}

// Stray tracks retirement of a duplicate control issue.
type Stray struct {
	Closed  bool               `json:"closed,omitempty"`
	Missing bool               `json:"missing,omitempty"`
	Notice  github.KeyedCreate `json:"notice,omitzero"`
}

// Read loads the control checkpoint from the store.
func Read(ctx context.Context, store *controlplane.Store) (Record, error) {
	row, err := store.Get(ctx, controlplane.ScopeKey)
	if err != nil {
		return Record{}, err
	}
	record := Record{revision: row.Revision}
	if row.Revision != 0 {
		if err := json.Unmarshal(row.Data, &record); err != nil {
			return Record{}, fmt.Errorf("decode Scope record: %w", err)
		}
	}
	return record, nil
}

// Save writes the control checkpoint at the revision Read observed.
func (record *Record) Save(ctx context.Context, store *controlplane.Store, step, cause string) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	phase := "opening"
	if record.Issue.ObjectID != 0 {
		phase = "open"
	}
	changed, err := store.Write(ctx, controlplane.ScopeKey, controlplane.Change{
		ExpectedRevision: record.revision,
		Phase:            phase,
		Data:             data,
		Step:             step,
		Cause:            cause,
		RecordEvent:      cause != "",
	})
	if changed {
		record.revision++
	}
	return err
}

type issueSource interface {
	Issue(context.Context, int) (github.Issue, error)
	RefreshIssue(context.Context, int) (github.Issue, error)
	InvalidateIssue(int)
}

// AllowsWork reads steering only from the issue named in the store.
func AllowsWork(ctx context.Context, store *controlplane.Store, source issueSource, reopen func(context.Context, int) error, trusted func(context.Context, int64) (bool, error)) (bool, error) {
	record, err := Read(ctx, store)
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
	held, err := Held(ctx, issue, trusted)
	if err != nil {
		return false, fmt.Errorf("attribute hold on control issue #%d: %w", n, err)
	}
	return issue.State == "OPEN" && !held, nil
}

// Held reports whether GitHub attributes the action-needed label to the App or
// a trusted account.
func Held(ctx context.Context, issue github.Issue, trusted func(context.Context, int64) (bool, error)) (bool, error) {
	for attribution := range HoldAttributions(issue) {
		ok, err := trusted(ctx, attribution.Actor.ID)
		if err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

// HoldAttributions yields the attribution of each label that names action-needed.
func HoldAttributions(issue github.Issue) iter.Seq[github.Attribution] {
	return func(yield func(github.Attribution) bool) {
		for label, attribution := range issue.Labels {
			if issues.SameLabel(label, issues.ActionNeededLabel) && !yield(attribution) {
				return
			}
		}
	}
}
