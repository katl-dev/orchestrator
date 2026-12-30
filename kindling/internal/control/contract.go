package control

import (
	"context"
	"errors"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// boundedTurn is the timeout of a turn whose own limit is below the attempt's,
// and zero for the attempt's.
//
// Deliberate duplication: control/jobs/requirement's boundedTurn bounds the
// judge's turn the same way. Join them in a shared package once more jobs bound
// a turn.
func boundedTurn(limit, attempt time.Duration) time.Duration {
	if limit > 0 && (attempt <= 0 || limit < attempt) {
		return limit
	}
	return 0
}

const updatingGitHub = "updating GitHub"

// perform returns the job function that runs m and stores what it decided.
func (s *Kindling) perform(m jobs.Job, o observed) func(context.Context, *attempt.Job) error {
	return func(ctx context.Context, j *attempt.Job) error {
		update, err := m.Run(ctx, s.attempts.Context(j), o.Snapshot)
		if update == nil {
			return err
		}
		return errors.Join(err, s.storeUpdate(ctx, j, update))
	}
}

// storeUpdate applies a job's update in one transaction, then carries out what
// the document has pending: the staged push, then the displays, and for an
// author's delivery the pull request. A repeat finds
// the attempts already completed, repeats a push only under its lease and finds
// each published display by its marker.
func (s *Kindling) storeUpdate(ctx context.Context, j *attempt.Job, update issue.Update) error {
	var refused error
	if _, err := s.store.Update(j.Issue, func(d *issue.Document) bool {
		refused = update.Apply(j.Issue, d)
		return refused == nil
	}); err != nil {
		return err
	}
	if refused != nil {
		return refused
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.pushPending(ctx, j, j.Issue); err != nil {
		return err
	}
	restore := j.ShowStep(updatingGitHub)
	err := s.publishPending(ctx, j.Issue)
	restore()
	if err != nil {
		return err
	}
	delivered, ok := update.(pullRequestUpdate)
	if !ok {
		return nil
	}
	pr, ok := delivered.PullRequest()
	if !ok {
		return nil
	}
	// The delivery supersedes whatever an unfinished attempt left.
	if err := s.ws.Drop(ctx, j.Issue); err != nil {
		s.log.Warn("drop kept work", "issue", j.Issue, "err", err)
	}
	return s.ensurePR(ctx, j, j.Issue, pr.Text.Title, pr.Text.Summary, pr.Kept)
}
