package workitem

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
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

func (r reconciler) publishEvidence(ctx context.Context, key controlplane.Key) (time.Duration, error) {
	row, err := r.store.Get(ctx, key)
	if err != nil || row.Revision == 0 {
		return 0, err
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return 0, fmt.Errorf("read WorkItem %s for head evidence: %w", key.ID, err)
	}
	checks := item.Checks
	if checks == nil || checks.PR == 0 || !slices.ContainsFunc(checks.Gates, func(gate ciGateResult) bool { return gate.Check != "" }) {
		return 0, nil
	}
	body := renderEvidence(*checks)
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	now := r.now()
	save := func(ctx context.Context) error {
		data, err := json.Marshal(item)
		if err != nil {
			return err
		}
		// The revision fences replay against changes since this snapshot.
		written, err := r.store.Write(ctx, key, controlplane.Change{
			ExpectedRevision: row.Revision, Phase: row.Phase, Data: data,
		})
		if written {
			row.Revision++
		}
		return err
	}
	progress, err := checks.Evidence.Step(ctx, now, evidenceKind, evidenceKey(*checks), github.Scope{
		Repeat: true,
		Lookup: func(ctx context.Context) ([]github.Keyed, error) {
			// Deliberate duplication: decisions.post, filing.lookupComments, scope.postStrayNotice
			// and github.MarkedComments also look up App-authored comment markers.
			// Share the lookup across conversation types in #745.
			app, err := r.repo.AppAccountID(ctx)
			if err != nil {
				return nil, err
			}
			comments, err := r.repo.PRComments(ctx, checks.PR)
			if err != nil {
				return nil, err
			}
			return github.KeyedComments(github.AppComments(comments, app), issues.ToolPrefix, evidenceKind), nil
		},
		Create: func(ctx context.Context) (int64, error) {
			// An unresolved intent looks up the App-authored marker before creating again.
			id, err := r.repo.CreateComment(ctx, checks.PR, body)
			if err == nil {
				checks.Published = digest
			}
			return id, err
		},
		Delete: r.repo.DeleteComment,
		Checkpointed: func(_ context.Context, _, markerKey string) (int64, time.Time, bool, error) {
			post := item.PreviousEvidence[markerKey].Evidence
			return post.ObjectID, post.IntentAt, post.ObjectID != 0, nil
		},
		Retired: func(ctx context.Context, _, _ string, id int64, delay time.Duration) error {
			return r.store.RecordEvent(ctx, key, fmt.Sprintf("stray evidence comment %d retired %s after intent", id, delay))
		},
		Save: func(ctx context.Context) error {
			if checks.Evidence.Refused {
				// The intent write wakes the controller. Delay a refused create
				// even if this wakeup arrives before error backoff.
				checks.Evidence.NextAt = now.Add(interval)
			}
			return save(ctx)
		},
	})
	if err == nil && progress.Done && checks.Published != digest {
		// A matching hash skips the write. If the response or save was lost,
		// repeating the same body on the checkpointed comment is safe.
		err = r.repo.UpdateComment(ctx, checks.Evidence.ObjectID, body)
		var status *github.StatusError
		switch {
		case err == nil:
			checks.Published = digest
			err = save(ctx)
		case errors.As(err, &status) && status.Status == http.StatusNotFound:
			checks.Evidence = github.KeyedCreate{}
			checks.Published = ""
			err = save(ctx)
		}
	}
	if errors.Is(err, controlplane.ErrConflict) {
		r.store.Requeue(key)
		return 0, nil
	}
	return progress.After, err
}
