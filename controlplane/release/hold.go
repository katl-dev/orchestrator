package release

import (
	"context"
	"fmt"
	"time"

	"github.com/katl-dev/orchestrator/controlplane/control"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/field"
)

func (r reconciler) stepHold(ctx context.Context, rec *storedRelease, title string) (time.Duration, error) {
	checkpoint, err := control.Read(ctx, r.store)
	if err != nil || checkpoint.Issue.ObjectID == 0 {
		return 0, err
	}
	app, err := r.client.AppLogin(ctx)
	if err != nil {
		return 0, err
	}
	opening := rec.Issue.IntentAt
	if !rec.Issue.RepeatedAt.IsZero() {
		opening = rec.Issue.RepeatedAt
	}
	milestone := field.Neutralise(title)
	what := fmt.Sprintf("The release has its milestone, %s. Opening its release issue at %s ended without an answer from GitHub, "+
		"and %d lookups of %s's issues, open and closed, updated since %s, found none carrying its marker; the last read at %s. "+
		"Until this is settled the release takes no step and no new work is admitted.",
		milestone, opening.UTC().Format(time.RFC3339), rec.Issue.EmptyLookups, app,
		rec.Issue.IssueLookupSince().Format(time.RFC3339), rec.WindowClosed.UTC().Format(time.RFC3339))
	steps := fmt.Sprintf("Nothing needs to be found first. If a release issue titled %q by %s is in milestone %s, the next lookup finds and uses it; otherwise the orchestrator opens it. "+
		"If a second release issue for %s appears afterwards, close it as a duplicate if it is still open.",
		issueTitle, app, milestone, milestone)
	n := int(checkpoint.Issue.ObjectID)
	state, after, err := r.holds.Hold(ctx, decisions.HoldRequest{
		Number:   n,
		Category: decisions.HoldReleaseIssue,
		Cause:    fmt.Sprintf("%s-%d", rec.Key, rec.HoldSequence),
		Heading:  fmt.Sprintf("the release issue for %s could not be confirmed", milestone),
		What:     what,
		Why:      "Limits: the request may have reached GitHub and not be listed yet, and opening the issue again could leave two release issues for one release, which the App cannot delete.",
		Steps:    steps,
	})
	// Decisions may have added or observed removal of the control issue's label.
	r.cache.InvalidateIssue(n)
	if err != nil || state != decisions.Released {
		return after, err
	}
	rec.Issue.Release()
	return 0, rec.save(ctx, r.store, Opening, "release issue create hold released")
}
