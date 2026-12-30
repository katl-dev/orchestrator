package attempt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Context returns what a job that runs as j is lent.
func (s *Runner) Context(j *Job) jobs.Context { return jobRun{s: s, j: j} }

// jobRun lends the runner's services to one running job.
type jobRun struct {
	s *Runner
	j *Job
}

func (r jobRun) Open(ctx context.Context, rev string) (jobs.Work, error) {
	tree, err := r.Checkout(ctx, rev, false)
	if err != nil {
		return nil, err
	}
	_, err = tree.Shell(ctx, false)
	return tree, err
}

func (r jobRun) Checkout(ctx context.Context, rev string, side bool) (jobs.Work, error) {
	var dir string
	var err error
	if side {
		if err = r.s.Workspace.Sync(ctx); err == nil {
			dir, err = r.s.Workspace.CheckoutBase(ctx, r.j.Issue, rev)
		}
	} else {
		dir, err = r.s.jobCheckout(ctx, r.j, rev)
	}
	if err != nil {
		return nil, err
	}
	return &Tree{s: r.s, j: r.j, path: dir}, nil
}

func (r jobRun) Resume(key string, state any) bool {
	sj, ok := r.j.ResumedWork()
	if !ok || state == nil {
		return ok
	}
	raw := sj.State[key]
	if brief, isText := state.(*string); raw == nil && key == issue.BriefState && isText {
		*brief = sj.Brief
	}
	if raw != nil {
		if err := json.Unmarshal(raw, state); err != nil {
			r.s.Log.Warn("read suspended state", "issue", r.j.Issue, "key", key, "err", err)
		}
	}
	return true
}

func (r jobRun) Save(key string, state any) { r.j.save(key, state) }

func (r jobRun) Stamp(rec *ledger.Attempt) { r.j.StampPurpose(rec) }

func (r jobRun) WithSlot(ctx context.Context, fn func(jobs.Slot) error) error {
	held := func() error {
		slot := &heldSlot{s: r.s, j: r.j}
		defer func() { slot.released = true }()
		return fn(slot)
	}
	if r.j.Slotted {
		return held()
	}
	return r.s.Slots.WithSlot(ctx, r.j.Issue, held)
}

// ErrSlotReleased refuses a turn asked with a slot kept after its call.
var ErrSlotReleased = errors.New("the job no longer holds the slot it asks an agent with")

type heldSlot struct {
	s        *Runner
	j        *Job
	released bool
}

func (h *heldSlot) Ask(ctx context.Context, w jobs.Work, rec *ledger.Attempt, t jobs.Turn) (jobs.Reply, error) {
	if h.released {
		return jobs.Reply{}, ErrSlotReleased
	}
	tree, ok := w.(*Tree)
	if !ok {
		return jobs.Reply{}, fmt.Errorf("no agent can run in a %T", w)
	}
	// A resumed session reports its usage from the start, so the turn is
	// charged only for what it adds to what rec already holds.
	var baseline []agent.Usage
	switch {
	case t.Session == "":
	case rec.Session == "":
		baseline = t.Baseline
	default:
		baseline = slices.Clone(rec.SessionUsage)
	}
	t.Baseline = baseline

	run, err := h.s.RunAgent(ctx, h.j, rec, tree.env, tree.path, t)
	reply := jobs.Reply{Outcome: run.Outcome, Detail: run.Detail, Result: run.Result, Session: run.Session, Progress: run.Progress, Launched: h.j.recorded(rec.Started)}
	if reply.Session == "" {
		reply.Session = run.Resume
	}
	if reply.Session != "" && !h.s.CanResume(rec.Profile) {
		reply.Session = ""
	}
	return reply, err
}

// jobCheckout leaves the retained worktree untouched when a job resumes.
func (s *Runner) jobCheckout(ctx context.Context, j *Job, rev string) (string, error) {
	if sj, ok := j.ResumedWork(); ok {
		return sj.Work, nil
	}
	defer j.ShowStep("checking out the worktree")()
	if err := s.Workspace.Sync(ctx); err != nil {
		return "", err
	}
	work, err := s.Workspace.Checkout(ctx, j.Issue, rev)
	if err == nil {
		j.noteWork(work)
	}
	return work, err
}
