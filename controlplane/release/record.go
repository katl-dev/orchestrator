// Package release reconciles the target repository's releases.
package release

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

// Phase describes the current step of a release.
type Phase string

const (
	Opening   Phase = "opening"
	Held      Phase = "held"
	Planning  Phase = "planning"
	Working   Phase = "working"
	Cutting   Phase = "cutting"
	Abandoned Phase = "abandoned"
)

const issueKind = "release-issue"

// Record is the store's checkpoint for a release.
type Record struct {
	Key             string             `json:"key"`
	Milestone       int                `json:"milestone"`
	Version         string             `json:"version,omitempty"`
	CutRevision     string             `json:"cut_revision,omitempty"`
	CutVerified     bool               `json:"cut_verified,omitempty"`
	CutBranch       string             `json:"cut_branch,omitempty"`
	DueDeferral     *dueDeferral       `json:"due_deferral,omitempty"`
	CutWait         *cutWait           `json:"cut_wait,omitempty"`
	CutMoves        *cutMoves          `json:"cut_moves,omitempty"`
	Issue           github.KeyedCreate `json:"issue"`
	Plan            []int              `json:"plan"` // An empty plan still records a decision.
	Round           int                `json:"round,omitempty"`
	CommentsThrough int64              `json:"comments_through,omitempty"`
	HoldSequence    int                `json:"hold_sequence,omitempty"`
	WindowClosed    time.Time          `json:"window_closed,omitzero"`
	Dispatches      []Dispatch         `json:"dispatches,omitempty"`
	Abandonment     *Abandonment       `json:"abandonment,omitempty"`
}

type Abandonment struct {
	Version string             `json:"version"`
	Reason  string             `json:"reason"`
	Comment github.KeyedCreate `json:"comment"`
	Closed  bool               `json:"closed,omitempty"`
}

type storedRelease struct {
	Record
	row controlplane.Resource
}

func read(ctx context.Context, store *controlplane.Store, key controlplane.Key) (storedRelease, error) {
	row, err := store.Get(ctx, key)
	rec := storedRelease{row: row}
	if err == nil && row.Revision != 0 {
		if decodeErr := json.Unmarshal(row.Data, &rec.Record); decodeErr != nil {
			err = fmt.Errorf("decode release %q: %w", key.ID, decodeErr)
		}
	}
	return rec, err
}

func (rec storedRelease) key() controlplane.Key {
	return controlplane.Key{Kind: controlplane.Release, ID: rec.Key}
}

func (rec *storedRelease) save(ctx context.Context, store *controlplane.Store, phase Phase, cause string) error {
	data, err := json.Marshal(rec.Record)
	if err != nil {
		return err
	}
	changed, err := store.Write(ctx, rec.key(), controlplane.Change{
		ExpectedRevision: rec.row.Revision,
		Phase:            string(phase),
		Data:             data,
		Cause:            cause,
		RecordEvent:      cause != "",
	})
	if changed {
		rec.row.Revision++
		rec.row.Phase = string(phase)
	}
	return err
}

// InWork returns the unversioned release and its last observed phase.
func InWork(ctx context.Context, store *controlplane.Store) (*Record, Phase, error) {
	releases, err := listReleases(ctx, store)
	if err != nil {
		return nil, "", err
	}
	rec, err := inWork(releases)
	if err != nil || rec == nil {
		return nil, "", err
	}
	return &rec.Record, Phase(rec.row.Phase), nil
}

func inWork(releases []storedRelease) (*storedRelease, error) {
	var current *storedRelease
	for i := range releases {
		rec := &releases[i]
		if rec.Version != "" {
			continue
		}
		if current != nil {
			return nil, fmt.Errorf("releases %s and %s are both in work", current.Key, rec.Key)
		}
		current = rec
	}
	return current, nil
}

func phaseFor(rec Record, issueHeld bool) Phase {
	switch {
	case rec.Abandonment != nil:
		return Abandoned
	case rec.Issue.ObjectID == 0:
		return Opening
	case issueHeld:
		return Held
	case rec.Plan == nil && rec.Version == "":
		return Planning
	case rec.Version == "":
		return Working
	default:
		return Cutting
	}
}

func issueMarker(issue github.Issue) (string, bool) {
	key, _, ok := parseIssueMarker(issue)
	return key, ok
}

func releaseIssueMarker(key, version string) string {
	if version != "" {
		key += " v" + version
	}
	return issues.Marker(issues.ToolPrefix, issueKind, key)
}

func parseIssueMarker(issue github.Issue) (key, version string, ok bool) {
	key, ok = issues.MarkerKey(issue.Body, issues.ToolPrefix, issueKind)
	if bare, title, found := strings.Cut(key, " "); found && versionMilestone.MatchString(title) {
		return bare, strings.TrimPrefix(title, "v"), ok
	}
	return key, "", ok
}

// IssueSkipper identifies checkpointed release issues even after a body edit
// and identifies marked issues even when their checkpoints have been lost.
func IssueSkipper(ctx context.Context, store *controlplane.Store, app int64) (func(github.Issue) bool, error) {
	releases, err := listReleases(ctx, store)
	if err != nil {
		return nil, err
	}
	return issueSkipper(releases, app), nil
}

func listReleases(ctx context.Context, store *controlplane.Store) ([]storedRelease, error) {
	keys, err := store.List(ctx, controlplane.Release)
	if err != nil {
		return nil, err
	}
	releases := make([]storedRelease, 0, len(keys))
	for _, key := range keys {
		rec, err := read(ctx, store, key)
		if err != nil {
			return nil, err
		}
		releases = append(releases, rec)
	}
	return releases, nil
}

func issueSkipper(releases []storedRelease, app int64) func(github.Issue) bool {
	checkpoints := make(map[int]bool, len(releases))
	for _, rec := range releases {
		if rec.Issue.ObjectID != 0 {
			checkpoints[int(rec.Issue.ObjectID)] = true
		}
	}
	return func(issue github.Issue) bool {
		_, marked := issueMarker(issue)
		return checkpoints[issue.Number] || marked && (app == 0 || issue.Author.ID == app)
	}
}
