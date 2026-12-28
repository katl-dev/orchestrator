package control

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
)

var errCeilingReobserve = errors.New("observe settled suspended work before another ceiling grant")

const switchStopDetail = "kindling stopped to switch to a newer build"

type suspendedJob struct {
	Kind         string              `json:"kind"`
	Work         string              `json:"work"`
	Head         string              `json:"head"`
	Expected     string              `json:"expected,omitempty"`
	Brief        string              `json:"brief,omitempty"`
	Conflicted   []string            `json:"conflicted,omitempty"`
	Files        map[string]string   `json:"files,omitempty"`
	Dependants   []int               `json:"dependants,omitempty"`
	Rebase       *suspendedRebase    `json:"rebase,omitempty"`
	StartingTree string              `json:"starting_tree,omitempty"`
	DesignFix    *suspendedDesignFix `json:"design_fix,omitempty"`
	Attempts     []suspendedAttempt  `json:"attempts"`
}

type suspendedAttempt struct {
	Attempt Attempt    `json:"attempt"`
	Run     *storedRun `json:"run,omitempty"`
}

// Spend and launch evidence belong to Attempt. Replaying a result never bills it.
type storedRun struct {
	// An interrupted launch holds no result. Progress and the fresh-session
	// Brief apply, and a resume relaunches the interrupted turn instead of
	// replaying it.
	Interrupted  bool            `json:"interrupted,omitempty"`
	Brief        string          `json:"brief,omitempty"`
	Outcome      string          `json:"outcome,omitempty"`
	Detail       string          `json:"detail,omitempty"`
	Session      string          `json:"session,omitempty"`
	Resume       string          `json:"resume,omitempty"`
	Result       json.RawMessage `json:"result,omitempty"`
	SessionUsage []agent.Usage   `json:"session_usage,omitempty"`
	Progress     *roundProgress  `json:"progress,omitempty"`
}

// Moving the owned checkpoints out of Running makes a repeated suspension a no-op.
func (s *issueStore) suspend(n int, owned []time.Time, sj suspendedJob, runs map[time.Time]*storedRun) error {
	_, err := s.update(n, func(d *issueDocument) bool {
		sj.Attempts = nil
		d.Running = slices.DeleteFunc(d.Running, func(a Attempt) bool {
			if !slices.ContainsFunc(owned, a.Started.Equal) {
				return false
			}
			sj.Attempts = append(sj.Attempts, suspendedAttempt{Attempt: a, Run: runs[a.Started.UTC()]})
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
func (s *issueStore) takeSuspended(n int, resume bool) (*suspendedJob, error) {
	var sj *suspendedJob
	_, err := s.update(n, func(d *issueDocument) bool {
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
			d.settle(n, owned, outcomeStopped, switchStopDetail)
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

func (s *Kindling) suspendJob(ctx context.Context, n int, j *job) error {
	sj := j.snapshot
	if sj.Work == "" {
		return errors.New("job has no worktree")
	}
	head, err := s.ws.head(ctx, sj.Work)
	if err != nil {
		return err
	}
	sj.Head = head
	return s.store.suspend(n, j.attempts, sj, j.runs)
}

func (s *Kindling) restoreSuspended(ctx context.Context, n int, j *job, sj *suspendedJob) error {
	if sj == nil {
		return nil
	}
	resume := sj.Kind == j.Kind && sj.Expected == j.snapshot.Expected && sj.Work != ""
	if resume {
		head, err := s.ws.head(ctx, sj.Work)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		resume = err == nil && head == sj.Head
	}
	sj, err := s.store.takeSuspended(n, resume)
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
	s.mu.Lock()
	defer s.mu.Unlock()
	j.resume, j.snapshot = sj, *sj
	j.runs = make(map[time.Time]*storedRun, len(sj.Attempts))
	j.adopted = make(map[time.Time]bool, len(sj.Attempts))
	for _, entry := range sj.Attempts {
		key := entry.Attempt.Started
		j.attempts = append(j.attempts, key)
		j.runs[key.UTC()] = entry.Run
	}
	return nil
}

func (s *Kindling) resumedWork(n int) (suspendedJob, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.running[n]; j != nil && j.resume != nil {
		return *j.resume, true
	}
	return suspendedJob{}, false
}

func (s *Kindling) noteWork(n int, work string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.running[n]; j != nil {
		j.snapshot.Work = work
	}
}

// jobCheckout leaves the retained worktree untouched when a job resumes.
func (s *Kindling) jobCheckout(ctx context.Context, n int, rev string) (string, error) {
	if sj, ok := s.resumedWork(n); ok {
		return sj.Work, nil
	}
	defer s.step(n, "checking out the worktree")()
	if err := s.ws.sync(ctx); err != nil {
		return "", err
	}
	work, err := s.ws.checkout(ctx, n, rev)
	if err == nil {
		s.noteWork(n, work)
	}
	return work, err
}

func (s *Kindling) noteRun(n int, started time.Time, run *storedRun) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.running[n]; j != nil {
		if j.runs == nil {
			j.runs = make(map[time.Time]*storedRun)
		}
		j.runs[started.UTC()] = run
	}
}

// adoptRun selects the first unadopted checkpoint for the role. Its stored
// profile wins over the profile the current job chose.
func (s *Kindling) adoptRun(n int, rec *Attempt) (*storedRun, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.running[n]; j != nil && j.resume != nil {
		for _, entry := range j.resume.Attempts {
			a := entry.Attempt
			if j.adopted[a.Started] || a.Role != rec.Role {
				continue
			}
			j.adopted[a.Started] = true
			if a.Purpose == "" {
				a.Purpose = attemptPurpose(a)
			}
			*rec = a
			return entry.Run, true
		}
	}
	return nil, false
}

// Once the resolver has committed, the fixer must continue from that commit
// without replaying the resolution. Its original tree detects fixer edits.
type suspendedRebase struct {
	Clean      bool              `json:"clean"`
	Escalated  bool              `json:"escalated,omitempty"`
	Brief      string            `json:"brief,omitempty"`
	Files      map[string]string `json:"files,omitempty"`
	Resolved   *Attempt          `json:"resolved,omitempty"`
	FixerBrief string            `json:"fixer_brief,omitempty"`
	FixerTree  string            `json:"fixer_tree,omitempty"`
}

// The designer's failed check has handed the worktree to the embedded fixer.
type suspendedDesignFix struct {
	Brief  string `json:"brief"`
	Report string `json:"report"`
}
