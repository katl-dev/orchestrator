package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// boundedTurn is the timeout of a turn whose own limit is below the attempt's,
// and zero for the attempt's.
func boundedTurn(limit, attempt time.Duration) time.Duration {
	if limit > 0 && (attempt <= 0 || limit < attempt) {
		return limit
	}
	return 0
}

// runOf is the reply as rounds reads a launch.
func runOf(r jobs.Reply) agentRun {
	return agentRun{outcome: r.Outcome, detail: r.Detail, result: r.Result, session: r.Session, progress: r.Progress}
}

// briefState keys the brief of a job's agent, which records written before
// keyed state hold in issue.SuspendedJob.Brief.
const briefState = "brief"

// perform returns the job function that runs m and stores what it decided.
func (s *Kindling) perform(m jobs.Job, o observed) func(context.Context, *job) error {
	return func(ctx context.Context, j *job) error {
		update, err := m.Run(ctx, jobRun{s: s, j: j}, o.Snapshot)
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
func (s *Kindling) storeUpdate(ctx context.Context, j *job, update issue.Update) error {
	var refused error
	if _, err := s.store.Update(j.issue, func(d *issue.Document) bool {
		refused = update.Apply(j.issue, d)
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
	if err := s.pushPending(ctx, j, j.issue); err != nil {
		return err
	}
	restore := j.showStep(updatingGitHub)
	err := s.publishPending(ctx, j.issue)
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
	if err := s.ws.Drop(ctx, j.issue); err != nil {
		s.log.Warn("drop kept work", "issue", j.issue, "err", err)
	}
	return s.ensurePR(ctx, j, j.issue, pr.Text.Title, pr.Text.Summary, pr.Kept)
}

// jobRun lends the loop's services to one running job.
type jobRun struct {
	s *Kindling
	j *job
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
		if err = r.s.ws.Sync(ctx); err == nil {
			dir, err = r.s.ws.CheckoutBase(ctx, r.j.issue, rev)
		}
	} else {
		dir, err = r.s.jobCheckout(ctx, r.j, rev)
	}
	if err != nil {
		return nil, err
	}
	return &issueTree{s: r.s, j: r.j, path: dir}, nil
}

func (r jobRun) Resume(key string, state any) bool {
	sj, ok := r.j.resumedWork()
	if !ok || state == nil {
		return ok
	}
	raw := sj.State[key]
	if brief, isText := state.(*string); raw == nil && key == briefState && isText {
		*brief = sj.Brief
	}
	if raw != nil {
		if err := json.Unmarshal(raw, state); err != nil {
			r.s.log.Warn("read suspended state", "issue", r.j.issue, "key", key, "err", err)
		}
	}
	return true
}

func (r jobRun) Save(key string, state any) { r.j.save(key, state) }

func (r jobRun) Stamp(rec *issue.Attempt) { r.j.stampPurpose(rec) }

func (r jobRun) WithSlot(ctx context.Context, fn func(jobs.Slot) error) error {
	held := func() error {
		slot := &heldSlot{s: r.s, j: r.j}
		defer func() { slot.released = true }()
		return fn(slot)
	}
	if r.j.slotted {
		return held()
	}
	return r.s.sched.WithSlot(ctx, r.j.issue, held)
}

var errSlotReleased = errors.New("the job no longer holds the slot it asks an agent with")

type heldSlot struct {
	s        *Kindling
	j        *job
	released bool
}

func (h *heldSlot) Ask(ctx context.Context, w jobs.Work, rec *issue.Attempt, t jobs.Turn) (jobs.Reply, error) {
	if h.released {
		return jobs.Reply{}, errSlotReleased
	}
	tree, ok := w.(*issueTree)
	if !ok {
		return jobs.Reply{}, fmt.Errorf("no agent can run in a %T", w)
	}
	turn := agentTurn{
		text: t.Text, resume: t.Session, freshBrief: t.Fresh, progress: t.Progress, timeout: t.Timeout,
		once: t.Once, compactions: t.Compactions, instructions: t.Instructions,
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
	var schema []json.RawMessage
	if t.Schema != nil {
		schema = append(schema, t.Schema)
	}

	run, err := h.s.runAgent(ctx, h.j, rec, tree.env, tree.path, turn, baseline, t.Files, schema...)
	reply := jobs.Reply{Outcome: run.outcome, Detail: run.detail, Result: run.result, Session: run.session, Progress: run.progress, Launched: h.j.recorded(rec.Started)}
	if reply.Session == "" {
		reply.Session = run.resume
	}
	if reply.Session != "" && !h.s.canResume(rec.Profile) {
		reply.Session = ""
	}
	return reply, err
}
