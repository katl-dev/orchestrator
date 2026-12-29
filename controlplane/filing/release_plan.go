package filing

import (
	"context"
	"errors"
	"time"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/release"
)

// FileReleasePlan uses ordinary found-work intake. The attempt scopes the
// checkpoints and origin markers, so a repeated round recovers its own writes.
func (f *Filer) FileReleasePlan(ctx context.Context, source int, attempt string, drafts []release.PlanDraft) ([]int, bool, time.Duration, error) {
	cfg, _, ok := f.store.Target()
	if !ok {
		return nil, false, 0, errors.New("release plan filing requires an active target configuration")
	}
	batch := Batch{Source: source, Home: source, Found: true, Batch: attempt}
	for _, draft := range drafts {
		input, err := NewDraft(draft.Key, draft.Kind, draft.Title, draft.Body, draft.Workflow)
		if err != nil {
			return nil, false, 0, err
		}
		input.NoPlan = draft.Mode == "direct"
		input.Priority = cfg.Priority.FoundWorkOption()
		batch.Drafts = append(batch.Drafts, input)
	}
	result, after, err := f.File(ctx, batch)
	return result.Issues, result.State == Filed || result.State == Refused, after, err
}

// OriginSource returns the source issue named by a valid App filing marker.
func (f *Filer) OriginSource(issue github.Issue, app int64) int {
	key, _ := LoopOrigin(issue, app)
	_, _, source, _ := parseOriginMarkerKey(key)
	return source
}
