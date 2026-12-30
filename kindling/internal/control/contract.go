package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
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
	// checkout is open without the shell, for a job that prepares the tree it
	// is going to change. A side checkout is a tree of its own, which leaves
	// the issue's worktree as its author left it and is never resumed.
	checkout(ctx context.Context, rev string, side bool) (workTree, error)
	// resume loads what a suspended run saved under key, leaving state as it
	// is when there is none, and reports whether this run continues one. A nil
	// state only asks.
	resume(key string, state any) bool
	// save names what to hand to the run that continues this one. The loop
	// reads state only after run has returned.
	save(key string, state any)
	// stamp marks an attempt that is recorded without a launch with the
	// purpose of the job's grant, which a launch would have given it.
	stamp(rec *Attempt)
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

type jobTurn struct {
	text    string
	session string            // continue this session, from an earlier reply
	fresh   string            // the whole brief, for when session cannot be continued
	files   map[string]string // placed in /launch
	schema  json.RawMessage   // nil for the role's own; a turn with one is read-only
	timeout time.Duration     // zero for the attempt's
	// baseline is what session had used before rec first ran it, when an
	// earlier attempt started the session.
	baseline []agent.Usage
	// once spends a turn that is interrupted for a slot or a switch instead of
	// launching it again.
	once         bool
	compactions  *compactionLimit  // nil for no limit
	instructions *turnInstructions // nil for the role's configured ones
	// progress is stored with the turn and returned when it is replayed. The
	// job may keep updating it until the next turn.
	progress *roundProgress
}

// compactionLimit fails an attempt that compacts more than max times.
type compactionLimit struct {
	max      int
	exceeded error // why the attempt failed
}

// turnInstructions replace what the role is configured with.
type turnInstructions struct {
	text string
	web  bool
}

// boundedTurn is the timeout of a turn whose own limit is below the attempt's,
// and zero for the attempt's.
func boundedTurn(limit, attempt time.Duration) time.Duration {
	if limit > 0 && (attempt <= 0 || limit < attempt) {
		return limit
	}
	return 0
}

type jobReply struct {
	outcome  string // "" when the agent returned a result, else failed or timeout
	detail   string
	result   json.RawMessage
	session  string         // "" when the session cannot be continued
	progress *roundProgress // that of the replayed or interrupted turn
	launched bool           // a launch of rec is recorded, whether or not ask failed
}

// run is the reply as rounds reads a launch.
func (r jobReply) run() agentRun {
	return agentRun{outcome: r.outcome, detail: r.detail, result: r.result, session: r.session, progress: r.progress}
}

// briefState keys the brief of a job's agent, which records written before
// keyed state hold in suspendedJob.Brief.
const briefState = "brief"

// jobUpdate is what a job decided, as a change to its issue's document. apply
// runs inside a store transaction, so it does no I/O. An error means that the
// document no longer supports the change, and nothing is stored.
type jobUpdate interface {
	apply(n int, d *issueDocument) error
}

// completed stores attempts that produced no other record.
type completed []Attempt

func (c completed) apply(n int, d *issueDocument) error {
	for _, a := range c {
		d.completeAttempt(n, a)
	}
	return nil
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
// the document has pending: the staged push, then the displays, and for an
// author's delivery the pull request. A repeat finds
// the attempts already completed, repeats a push only under its lease and finds
// each published display by its marker.
func (s *Kindling) storeUpdate(ctx context.Context, j *job, update jobUpdate) error {
	var refused error
	if _, err := s.store.update(j.issue, func(d *issueDocument) bool {
		refused = update.apply(j.issue, d)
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
	pr, ok := delivered.pullRequest()
	if !ok {
		return nil
	}
	// The delivery supersedes whatever an unfinished attempt left.
	if err := s.ws.Drop(ctx, j.issue); err != nil {
		s.log.Warn("drop kept work", "issue", j.issue, "err", err)
	}
	return s.ensurePR(ctx, j, j.issue, pr.text.Title, pr.text.Summary, pr.kept)
}

// jobRun lends the loop's services to one running job.
type jobRun struct {
	s *Kindling
	j *job
}

func (r jobRun) open(ctx context.Context, rev string) (workTree, error) {
	tree, err := r.checkout(ctx, rev, false)
	if err != nil {
		return nil, err
	}
	_, err = tree.shell(ctx, false)
	return tree, err
}

func (r jobRun) checkout(ctx context.Context, rev string, side bool) (workTree, error) {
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

func (r jobRun) resume(key string, state any) bool {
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

func (r jobRun) save(key string, state any) { r.j.save(key, state) }

func (r jobRun) stamp(rec *Attempt) { r.j.stampPurpose(rec) }

func (r jobRun) withSlot(ctx context.Context, fn func(jobSlot) error) error {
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

func (h *heldSlot) ask(ctx context.Context, w workTree, rec *Attempt, t jobTurn) (jobReply, error) {
	if h.released {
		return jobReply{}, errSlotReleased
	}
	tree, ok := w.(*issueTree)
	if !ok {
		return jobReply{}, fmt.Errorf("no agent can run in a %T", w)
	}
	turn := agentTurn{
		text: t.text, resume: t.session, freshBrief: t.fresh, progress: t.progress, timeout: t.timeout,
		once: t.once, compactions: t.compactions, instructions: t.instructions,
	}
	// A resumed session reports its usage from the start, so the turn is
	// charged only for what it adds to what rec already holds.
	var baseline []agent.Usage
	switch {
	case t.session == "":
	case rec.Session == "":
		baseline = t.baseline
	default:
		baseline = slices.Clone(rec.SessionUsage)
	}
	var schema []json.RawMessage
	if t.schema != nil {
		schema = append(schema, t.schema)
	}

	run, err := h.s.runAgent(ctx, h.j, rec, tree.env, tree.path, turn, baseline, t.files, schema...)
	reply := jobReply{outcome: run.outcome, detail: run.detail, result: run.result, session: run.session, progress: run.progress, launched: h.j.recorded(rec.Started)}
	if reply.session == "" {
		reply.session = run.resume
	}
	if reply.session != "" && !h.s.canResume(rec.Profile) {
		reply.session = ""
	}
	return reply, err
}
