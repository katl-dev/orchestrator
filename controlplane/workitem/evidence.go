package workitem

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

type evidencePublication struct {
	Evidence  github.KeyedCreate `json:"evidence,omitzero"`
	Published string             `json:"published,omitempty"`
}

func (checks *headChecks) eligibleForPublication() bool {
	return checks != nil && checks.PR != 0 && slices.ContainsFunc(checks.Gates, func(gate ciGateResult) bool {
		return gate.Check != ""
	})
}

func (previous previousEvidence) eligibleForPublication() bool {
	return previous.Body != ""
}

// evidencePending reports whether publication still needs to run after closure.
func (item itemRecord) evidencePending(now time.Time) bool {
	if checks := item.Checks; checks.eligibleForPublication() &&
		(checks.Evidence.Watching(now) || checks.Published != evidenceDigest(renderEvidence(*checks))) {
		return true
	}
	for _, previous := range item.PreviousEvidence {
		if previous.eligibleForPublication() {
			return true
		}
	}
	return false
}

func (r reconciler) publishEvidence(ctx context.Context, key controlplane.Key) (time.Duration, error) {
	row, err := r.store.Get(ctx, key)
	if err != nil || row.Revision == 0 {
		return 0, err
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return 0, fmt.Errorf("read WorkItem %s for head evidence: %w", key.ID, err)
	}
	save := func(ctx context.Context) error {
		return r.saveItemProgress(ctx, key, &row, item)
	}
	var after time.Duration
	if checks := item.Checks; checks.eligibleForPublication() {
		after, err = r.stepEvidence(ctx, key, &item, &checks.evidencePublication, checks.PR, evidenceKey(*checks), renderEvidence(*checks), save)
	}
	for _, markerKey := range slices.Sorted(maps.Keys(item.PreviousEvidence)) {
		if err != nil {
			break
		}
		previous := item.PreviousEvidence[markerKey]
		if !previous.eligibleForPublication() {
			continue
		}
		savePrevious := func(ctx context.Context) error {
			item.PreviousEvidence[markerKey] = previous
			return save(ctx)
		}
		var next time.Duration
		next, err = r.stepEvidence(ctx, key, &item, &previous.evidencePublication, previous.PR, markerKey, previous.Body, savePrevious)
		after = controlplane.Sooner(after, next)
		if err == nil && previous.Evidence.ObjectID != 0 && !previous.Evidence.Watching(r.now()) && previous.Published == evidenceDigest(previous.Body) {
			// Retain the checkpoint for other lookups and a returning head.
			previous.Body = ""
			err = savePrevious(ctx)
		}
	}
	if errors.Is(err, controlplane.ErrConflict) {
		r.store.Requeue(key)
		return 0, nil
	}
	return after, err
}

func evidenceDigest(body string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
}

func (r reconciler) stepEvidence(ctx context.Context, key controlplane.Key, item *itemRecord, pub *evidencePublication, pr int, markerKey, body string, save func(context.Context) error) (time.Duration, error) {
	digest := evidenceDigest(body)
	now := r.now()
	progress, err := pub.Evidence.Step(ctx, now, evidenceKind, markerKey, github.Scope{
		Repeat: true,
		Lookup: func(ctx context.Context) ([]github.Keyed, error) {
			return github.MarkedPRComments(ctx, r.repo, pr, issues.ToolPrefix, evidenceKind)
		},
		Create: func(ctx context.Context) (int64, error) {
			// An unresolved intent looks up the App-authored marker before creating again.
			id, err := r.repo.CreateComment(ctx, pr, body)
			if err == nil {
				pub.Published = digest
			}
			return id, err
		},
		Delete: r.repo.DeleteComment,
		Checkpointed: func(_ context.Context, _, markerKey string) (int64, time.Time, bool, error) {
			post := item.PreviousEvidence[markerKey].Evidence
			if item.Checks != nil && markerKey == evidenceKey(*item.Checks) {
				post = item.Checks.Evidence
			}
			return post.ObjectID, post.IntentAt, post.ObjectID != 0, nil
		},
		Retired: func(ctx context.Context, _, _ string, id int64, delay time.Duration) error {
			return r.store.RecordEvent(ctx, key, fmt.Sprintf("stray evidence comment %d retired %s after intent", id, delay))
		},
		Save: func(ctx context.Context) error {
			if pub.Evidence.Refused {
				// The intent write wakes the controller. Delay a refused create
				// even if this wakeup arrives before error backoff.
				pub.Evidence.NextAt = now.Add(interval)
			}
			return save(ctx)
		},
	})
	if err == nil && progress.Done && pub.Published != digest {
		// A matching hash skips the write. If the response or save was lost,
		// repeating the same body on the checkpointed comment is safe.
		err = r.repo.UpdateComment(ctx, pub.Evidence.ObjectID, body)
		var status *github.StatusError
		switch {
		case err == nil:
			pub.Published = digest
			err = save(ctx)
		case errors.As(err, &status) && status.Status == http.StatusNotFound:
			pub.Evidence = github.KeyedCreate{}
			pub.Published = ""
			err = save(ctx)
		}
	}
	return progress.After, err
}
