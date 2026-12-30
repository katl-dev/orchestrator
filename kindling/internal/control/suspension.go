package control

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

var errCeilingReobserve = errors.New("observe settled suspended work before another ceiling grant")

const switchStopDetail = "kindling stopped to switch to a newer build"

// predatesState reports a suspended author or rebase recorded before these jobs
// kept their inputs in State. It cannot be continued, only settled.
func predatesState(sj issue.SuspendedJob) bool {
	return sj.State == nil && (sj.Kind == actImplement.String() || sj.Kind == actRebase.String())
}

// Moving the owned checkpoints out of Running makes a repeated suspension a no-op.
func (s *issueStore) suspend(n int, owned []time.Time, sj issue.SuspendedJob, runs map[time.Time]*issue.StoredRun) error {
	_, err := s.update(n, func(d *issue.Document) bool {
		sj.Attempts = nil
		d.Running = slices.DeleteFunc(d.Running, func(a issue.Attempt) bool {
			if !slices.ContainsFunc(owned, a.Started.Equal) {
				return false
			}
			sj.Attempts = append(sj.Attempts, issue.SuspendedAttempt{Attempt: a, Run: runs[a.Started.UTC()]})
			return true
		})
		if len(sj.Attempts) == 0 {
			return false
		}
		d.Suspended = &sj
		return true
	})
	return err
}

// Both dispositions consume the suspended record atomically. A repeat finds no record.
func (s *issueStore) takeSuspended(n int, resume bool) (*issue.SuspendedJob, error) {
	var sj *issue.SuspendedJob
	_, err := s.update(n, func(d *issue.Document) bool {
		sj = d.Suspended
		if sj == nil {
			return false
		}
		d.Suspended = nil
		for _, entry := range sj.Attempts {
			d.Running = append(d.Running, entry.Attempt)
		}
		if !resume {
			owned := make([]time.Time, 0, len(sj.Attempts))
			for _, entry := range sj.Attempts {
				owned = append(owned, entry.Attempt.Started)
			}
			d.Settle(n, owned, issue.OutcomeStopped, switchStopDetail)
		}
		return true
	})
	return sj, err
}

func (s *issueStore) interruptedIssues(ctx context.Context) ([]int, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if s.db == nil {
		return nil, errors.New("kindling store is closed")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT number FROM issues
		WHERE json_type(document, '$.suspended') = 'object' OR json_type(document, '$.completing') = 'object'`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var issues []int
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		issues = append(issues, n)
	}
	return issues, rows.Err()
}

func (s *Kindling) suspendJob(ctx context.Context, j *job) error {
	sj, attempts, runs, err := j.handover()
	if err != nil {
		return err
	}
	if sj.Work == "" {
		return errors.New("job has no worktree")
	}
	head, err := s.ws.Head(ctx, sj.Work)
	if err != nil {
		return err
	}
	sj.Head = head
	return s.store.suspend(j.issue, attempts, sj, runs)
}

func (s *Kindling) restoreSuspended(ctx context.Context, j *job, sj *issue.SuspendedJob) error {
	if sj == nil {
		return nil
	}
	resume := j.continues(sj)
	if resume {
		head, err := s.ws.Head(ctx, sj.Work)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		resume = err == nil && head == sj.Head
	}
	sj, err := s.store.takeSuspended(j.issue, resume)
	if err != nil {
		return err
	}
	if j.atCeiling && !resume {
		// The retired checkpoint may consume the one diagnosis or recovery.
		// Observe its settlement before proceeding with another grant.
		return errCeilingReobserve
	}
	if !resume || sj == nil {
		return nil
	}
	j.adopt(sj)
	return nil
}

// jobCheckout leaves the retained worktree untouched when a job resumes.
func (s *Kindling) jobCheckout(ctx context.Context, j *job, rev string) (string, error) {
	if sj, ok := j.resumedWork(); ok {
		return sj.Work, nil
	}
	defer j.showStep("checking out the worktree")()
	if err := s.ws.Sync(ctx); err != nil {
		return "", err
	}
	work, err := s.ws.Checkout(ctx, j.issue, rev)
	if err == nil {
		j.noteWork(work)
	}
	return work, err
}
