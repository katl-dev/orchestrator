package control

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/sandbox"
)

// modelJob is one bounded piece of work on an issue that needs a model. It
// decides and the loop acts: run writes nothing durable itself and returns the
// change to store. The loop applies a non-nil update even beside an error,
// because it is what finished before the failure. When stopping reports true
// for an error, run returns it with a nil update.
type modelJob interface {
	run(ctx context.Context, c jobContext, o observed) (jobUpdate, error)
}

// jobContext is what the loop lends a running job.
type jobContext interface {
	// open checks out rev for the job, or returns the worktree a suspended
	// predecessor left. A head whose shell does not load gets the base's.
	open(ctx context.Context, rev string) (workTree, error)
	// withSlot calls fn while the job holds a slot, waiting for one if the
	// job was admitted without.
	withSlot(ctx context.Context, fn func(jobSlot) error) error
}

// jobSlot is a held slot, valid until the function it was passed to returns.
type jobSlot interface {
	// ask runs one agent turn and adds its spend to rec. It records the launch
	// before the agent starts and the spend before it returns.
	ask(ctx context.Context, w workTree, rec *Attempt, t jobTurn) (jobReply, error)
}

// workTree is a checkout and the development shell its agents run in.
type workTree struct {
	dir string
	env sandbox.Env
}

type jobTurn struct {
	text    string
	session string            // continue this session, from an earlier reply
	fresh   string            // the whole brief, for when session cannot be continued
	files   map[string]string // placed in /launch
	schema  json.RawMessage   // nil for the role's own; a turn with one is read-only
}

type jobReply struct {
	outcome string // "" when the agent returned a result, else failed or timeout
	detail  string
	result  json.RawMessage
	session string // "" when the session cannot be continued
}

// jobUpdate is what a job decided, as a change to its issue's document. apply
// runs inside a store transaction, so it does no I/O.
type jobUpdate interface {
	apply(n int, d *issueDocument)
}

// completed stores attempts that produced no other record.
type completed []Attempt

func (c completed) apply(n int, d *issueDocument) {
	for _, a := range c {
		d.completeAttempt(n, a)
	}
}

// failedRepair is what a job returns when askChecked fails. A repair turn that
// could not run has failed its attempt; the loop settles any other error.
func failedRepair(ctx context.Context, rec Attempt, err error) (jobUpdate, error) {
	if !stopping(ctx, err) && rec.Outcome == outcomeFailed {
		return completed{rec}, err
	}
	return nil, err
}

// askChecked asks once and gives a result that read refuses one repair turn.
// read takes the reply into the caller's record and returns what makes the
// result unusable. A second refusal fails rec.
func askChecked(ctx context.Context, slot jobSlot, w workTree, rec *Attempt, t jobTurn, read func(jobReply) ([]string, error)) error {
	reply, err := slot.ask(ctx, w, rec, t)
	if err != nil {
		return err
	}
	problems, err := read(reply)
	if err != nil {
		return err
	}
	return askRepair(ctx, slot, w, rec, t, "review", reply, problems, read)
}

// askRepair gives the refused reply to t one correction turn and reads it again.
func askRepair(ctx context.Context, slot jobSlot, w workTree, rec *Attempt, t jobTurn, what string,
	reply jobReply, problems []string, read func(jobReply) ([]string, error),
) error {
	if len(problems) == 0 {
		return nil
	}
	refused := "result refused"
	if what == "result" {
		refused = "need refused"
	}
	// The requirement judge gets a fresh format repair without resuming even
	// its own session.
	fresh := rec.Role == config.RoleRequirementJudge
	if !fresh && reply.session == "" {
		rec.Outcome, rec.Detail = outcomeFailed, refused+", and the session cannot be resumed to repair it: "+strings.Join(problems, "; ")
		rec.Refused = true
		return nil
	}

	repair := t
	repair.text, repair.session = repairBrief(problems, what), reply.session
	repair.fresh = t.text + "\n\n## Result to repair\n\n" + string(reply.result) + "\n\n" + repair.text
	if fresh {
		repair.text, repair.session = repair.fresh, ""
	}
	reply, err := slot.ask(ctx, w, rec, repair)
	if err != nil {
		if !stopping(ctx, err) {
			rec.Outcome, rec.Detail = outcomeFailed, err.Error()
		}
		return err
	}
	problems, err = read(reply)
	if err == nil && len(problems) > 0 {
		rec.Outcome, rec.Detail = outcomeFailed, refused+" again after the repair turn: "+strings.Join(problems, "; ")
		rec.Refused = true
	}
	return err
}

// perform returns the job function that runs m and stores what it decided.
func (s *Kindling) perform(m modelJob, o observed) func(context.Context, *job) error {
	return func(ctx context.Context, j *job) error {
		update, err := m.run(ctx, jobRun{s: s, j: j}, o)
		if update == nil {
			return err
		}
		return errors.Join(err, s.storeUpdate(ctx, j, update))
	}
}

// storeUpdate applies a job's update in one transaction, then carries out what
// the document has pending: the staged push, then the displays. A repeat finds
// the attempts already completed, repeats a push only under its lease and finds
// each published display by its marker.
func (s *Kindling) storeUpdate(ctx context.Context, j *job, update jobUpdate) error {
	if err := s.store.edit(j.issue, func(d *issueDocument) { update.apply(j.issue, d) }); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.pushPending(ctx, j, j.issue); err != nil {
		return err
	}
	defer j.showStep(updatingGitHub)()
	return s.publishPending(ctx, j.issue)
}

// jobRun lends the loop's services to one running job.
type jobRun struct {
	s *Kindling
	j *job
}

func (r jobRun) open(ctx context.Context, rev string) (workTree, error) {
	dir, err := r.s.jobCheckout(ctx, r.j, rev)
	if err != nil {
		return workTree{}, err
	}
	env, _, err := r.s.loadEnv(ctx, r.j, dir, false)
	return workTree{dir: dir, env: env}, err
}

func (r jobRun) withSlot(ctx context.Context, fn func(jobSlot) error) error {
	held := func() error {
		slot := &heldSlot{s: r.s, j: r.j}
		defer func() { slot.released = true }()
		return fn(slot)
	}
	if r.j.slotted {
		return held()
	}
	return r.s.withSlot(ctx, r.j.issue, held)
}

var errSlotReleased = errors.New("the job no longer holds the slot it asks an agent with")

type heldSlot struct {
	s        *Kindling
	j        *job
	released bool
}

func (h *heldSlot) ask(ctx context.Context, w workTree, rec *Attempt, t jobTurn) (jobReply, error) {
	if h.released {
		return jobReply{}, errSlotReleased
	}
	turn := agentTurn{text: t.text, resume: t.session, freshBrief: t.fresh}
	// A resumed session reports its usage from the start, so the turn is
	// charged only for what it adds to what rec already holds.
	baseline := slices.Clone(rec.SessionUsage)
	if t.session == "" {
		baseline = nil
	}
	var schema []json.RawMessage
	if t.schema != nil {
		schema = append(schema, t.schema)
	}

	run, err := h.s.runAgent(ctx, h.j, rec, w.env, w.dir, turn, baseline, t.files, schema...)
	reply := jobReply{outcome: run.outcome, detail: run.detail, result: run.result, session: run.session}
	if reply.session != "" && !h.s.canResume(rec.Profile) {
		reply.session = ""
	}
	return reply, err
}
