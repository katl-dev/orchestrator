package control

import (
	"context"
	"errors"
	"slices"

	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

var errCeilingReobserve = errors.New("observe settled suspended work before another ceiling grant")

func (s *Kindling) suspendJob(ctx context.Context, j *attempt.Job) error {
	sj, attempts, runs, err := j.Handover()
	if err != nil {
		return err
	}
	doc, err := s.store.Load(j.Issue)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(doc.Running, func(a ledger.Attempt) bool {
		return slices.ContainsFunc(attempts, a.Started.Equal)
	}) {
		return nil
	}
	if sj.Work == "" {
		return errors.New("job has no worktree")
	}
	head, err := s.ws.Head(ctx, sj.Work)
	if err != nil {
		return err
	}
	sj.Head = head
	_, err = s.store.Update(j.Issue, func(d *issue.Document) bool { return d.Suspend(attempts, sj, runs) })
	return err
}

func (s *Kindling) restoreSuspended(ctx context.Context, j *attempt.Job, sj *issue.SuspendedJob) error {
	if sj == nil {
		return nil
	}
	resume := !sj.PredatesState() && j.Continues(sj)
	if resume {
		head, err := s.ws.Head(ctx, sj.Work)
		resume = err == nil && head == sj.Head
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sj, err := s.takeSuspended(j.Issue, resume)
	if err != nil {
		return err
	}
	if j.AtCeiling && !resume {
		// The retired checkpoint may consume the one diagnosis or recovery.
		// Observe its settlement before proceeding with another grant.
		return errCeilingReobserve
	}
	if !resume || sj == nil {
		return nil
	}
	j.Adopt(sj)
	return nil
}

// takeSuspended consumes issue n's suspended record in one transaction.
func (s *Kindling) takeSuspended(n int, resume bool) (*issue.SuspendedJob, error) {
	var sj *issue.SuspendedJob
	_, err := s.store.Update(n, func(d *issue.Document) bool {
		sj = d.TakeSuspended(n, resume)
		return sj != nil
	})
	return sj, err
}
