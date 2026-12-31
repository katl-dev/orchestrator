package filing

import (
	"context"
	"time"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/release"
)

const releaseBlockerScope = "-release-blocker-"

// OriginSource identifies the source issue of an App-filed draft, when known.
func (f *Filer) OriginSource(issue github.Issue, app int64) int {
	marker, _ := LoopOrigin(issue, app)
	_, _, source, _ := parseOriginMarkerKey(marker)
	return source
}

func (f *Filer) FileReleaseBlocker(ctx context.Context, blocker release.Blocker) (release.BlockerResult, time.Duration, error) {
	result, after, err := f.File(ctx, Batch{
		Source:         blocker.Source,
		Home:           blocker.Source,
		releaseBlocker: blocker.Key,
		Drafts: []Draft{{
			Key:      blocker.Key,
			Title:    blocker.Title,
			Body:     blocker.Body,
			Kind:     "task",
			Defect:   true,
			Priority: blocker.Priority,
		}},
	})
	r := release.BlockerResult{Refused: result.State == Refused}
	if result.State == Filed && len(result.Issues) != 0 {
		r.Issue = result.Issues[0]
	}
	return r, after, err
}
