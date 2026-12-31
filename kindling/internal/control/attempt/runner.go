package attempt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/proc"
	"github.com/katl-dev/orchestrator/kindling/internal/sandbox"
)

// Result is one harness process, already classified.
type Result struct {
	Outcome        string // "" when it ended with a valid result, else failed or timeout
	Detail         string
	Session        string // reported by the harness
	Resume         string // session requested for this run, if any
	Result         json.RawMessage
	SessionUsage   []agent.Usage        // cumulative for the session
	Usage          []ledger.ModelUsage  // priced deltas for this run
	Cost           float64              // of this run alone
	CostIncomplete bool                 // no complete usage observation for this launch
	Other          []string             // models used besides the profile's
	Progress       *issue.RoundProgress // restored when resuming a suspended round
	Compactions    int
	Turns          []ledger.ExecutionEvidence
	// Tools holds reduced activity observed for this launch, when available.
	Tools *agent.ToolObservations
}

// AddRun accumulates the runs billed to one ledger line. Its baseline follows
// the latest session, while its usage and cost include every run on the line.
func AddRun(a *ledger.Attempt, run Result) {
	a.Turns = append(a.Turns, run.Turns...)
	if a.Requirement != nil {
		a.Requirement.Compactions += run.Compactions
	}
	a.Session, a.SessionUsage = run.Session, run.SessionUsage
	if a.Session == "" {
		a.Session = run.Resume
	}
	a.Cost += run.Cost
	a.CostIncomplete = a.CostIncomplete || run.CostIncomplete || len(run.Usage) == 0
	for _, model := range run.Other {
		if !slices.Contains(a.OtherModels, model) {
			a.OtherModels = append(a.OtherModels, model)
		}
	}
	for _, u := range run.Usage {
		i := slices.IndexFunc(a.Usage, func(entry ledger.ModelUsage) bool { return entry.Tokens.Model == u.Tokens.Model })
		if i < 0 {
			a.Usage = append(a.Usage, u)
			continue
		}
		// The configuration is fixed across all runs of this attempt.
		ledger.AddTokens(&a.Usage[i].Tokens, u.Tokens)
	}
}

// RunAgent continues a launch interrupted for a slot in the same logical
// round, keeping recorded spend and starting a fresh session.
// A Once turn returns the interruption to the job.
// A killed stream may report usage, but its session is unsafe to resume. An
// interrupted launch keeps its round progress across a suspension and
// relaunches using the stored fresh-session brief.
func (s *Runner) RunAgent(ctx context.Context, j *Job, rec *ledger.Attempt, env sandbox.Env, work string,
	turn jobs.Turn,
) (Result, error) {
	n := j.Issue
	saved, interrupted := j.adoptRun(rec)
	if saved != nil && !saved.Interrupted {
		rec.EnvID = env.ID
		err := s.ledgerOf(j).Save(*rec, nil)
		return Result{
			Outcome:      saved.Outcome,
			Detail:       saved.Detail,
			Session:      saved.Session,
			Resume:       saved.Resume,
			Result:       saved.Result,
			SessionUsage: saved.SessionUsage,
			Progress:     saved.Progress,
		}, err
	}
	var restored *issue.RoundProgress
	if saved != nil {
		interrupted = true
		restored = saved.Progress
		turn.Progress = restored
	}
	fresh := turn.Fresh
	if fresh == "" {
		fresh = turn.Text
	}
	if saved != nil && saved.Brief != "" {
		fresh = saved.Brief
	}
	for {
		if interrupted {
			turn.Text = fresh + "\n\nThe previous launch was interrupted. Inspect the retained worktree and continue the same task from the work already there."
			turn.Session, turn.Baseline = "", nil
		}
		if err := s.Slots.BeginTurn(ctx, n, nil); err != nil {
			return Result{}, err
		}
		run, err := s.runTurn(ctx, j, rec, env, work, turn)
		if turn.Once && sched.Interrupted(err) {
			// The job decides whether an interruption spends this grant.
			return run, err
		}
		if !sched.Interrupted(err) {
			if err == nil {
				if restored != nil {
					run.Progress = restored
				}
				result := run.Result
				if run.Outcome != "" {
					result = nil
				}
				j.noteRun(rec.Started, &issue.StoredRun{
					Outcome:      run.Outcome,
					Detail:       run.Detail,
					Session:      run.Session,
					Resume:       run.Resume,
					Result:       result,
					SessionUsage: run.SessionUsage,
					Progress:     turn.Progress,
				})
			}
			return run, err
		}
		j.noteRun(rec.Started, &issue.StoredRun{Interrupted: true, Brief: fresh, Progress: turn.Progress})
		interrupted = true
	}
}

// Access is what the investigator's sandbox gets beyond its own harness.
type Access struct {
	Mounts      []agent.Mount
	Closure     []string
	Executables map[string]string
}

// InvestigatorAccess discovers the mounts and executables of the harnesses
// other than primary, and the scratch tokens.
func (s *Runner) InvestigatorAccess(primary string) (Access, error) {
	cfg := s.Config()
	tmp, err := os.MkdirTemp("", "kindling-investigator-")
	if err != nil {
		return Access{}, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	access := Access{Executables: make(map[string]string)}
	for _, name := range cfg.UsedHarnesses() {
		if name == primary {
			continue
		}
		launch, err := s.Harnesses[name].Prepare(agent.Spec{Profile: agent.Profile{Harness: name}, LaunchHostDir: tmp})
		if err != nil {
			return Access{}, fmt.Errorf("discover sandbox access for %s: %w", name, err)
		}
		access.Closure = append(access.Closure, launch.Needs.Closure...)
		if launch.Executable != "" {
			access.Executables[name] = launch.Executable
		}
		for _, mount := range launch.Needs.Mounts {
			mount.Write = false
			access.Mounts = append(access.Mounts, mount)
		}
	}
	for name, token := range cfg.Scratch.Tokens {
		access.Mounts = append(access.Mounts, agent.Mount{Host: token, Sandbox: path.Join("/scratch", name+".token")})
	}
	slices.SortStableFunc(access.Mounts, func(a, b agent.Mount) int { return strings.Compare(a.Sandbox, b.Sandbox) })
	return access, nil
}

// runTurn waits for the harness child. The baseline holds cumulative
// usage before this launch so a resumed turn pays only for its own tokens.
func (s *Runner) runTurn(ctx context.Context, j *Job, rec *ledger.Attempt, env sandbox.Env, work string,
	turn jobs.Turn,
) (Result, error) {
	role, profile := rec.Role, rec.Profile
	cfg := s.Config()
	n := j.Issue
	record := s.ledgerOf(j)
	pending := *rec
	j.StampPurpose(&pending)
	rec.Purpose = pending.Purpose
	facts, err := s.grantFacts(ctx, j, record, &pending)
	if err != nil {
		return Result{}, err
	}
	if err := record.Admit(rec.Started, cfg.Limits, facts.Risky); err != nil {
		return Result{}, err
	}
	p, model := cfg.Profile(profile)
	brief, resume := turn.Text, turn.Session
	h := s.Harnesses[p.Harness]
	dir := s.Workspace.IssueDir(n)
	reports := filepath.Join(dir, "reports")
	launches := filepath.Join(dir, "launch")
	if err := os.MkdirAll(launches, 0o755); err != nil {
		return Result{}, err
	}
	launch, err := os.MkdirTemp(launches, role+"-"+ledger.TimeKey(time.Now())+"-")
	if err != nil {
		return Result{}, err
	}
	id := filepath.Base(launch)
	if err := os.MkdirAll(reports, 0o755); err != nil {
		return Result{}, err
	}
	for name, content := range turn.Files {
		if err := os.WriteFile(filepath.Join(launch, name), []byte(content), 0o644); err != nil {
			return Result{}, err
		}
	}

	writable := ledger.Writes(role)
	if turn.Schema != nil {
		writable = false
	}
	schema, err := s.ResultSchema(cfg, role, turn.Schema)
	if err != nil {
		return Result{}, err
	}
	instructions, web := cfg.Instructions[role], cfg.Roles[role].Web
	if turn.Instructions != nil {
		instructions, web = turn.Instructions.Text, turn.Instructions.Web
	}
	l, err := h.Prepare(agent.Spec{
		Profile:       p,
		ModelID:       model.ID,
		Instructions:  instructions,
		Brief:         brief,
		ResultSchema:  schema,
		Resume:        resume,
		LaunchHostDir: launch,
		Web:           web,
		MCP:           s.Tracker(),
	})
	if err != nil {
		return Result{}, err
	}
	box, cache, err := s.box(n, env, work, writable, l.Needs.Network)
	if err != nil {
		return Result{}, err
	}
	box.Harness = l.Needs.Closure
	box.Launch = launch
	box.Mounts = append(box.Mounts, l.Needs.Mounts...)
	if role == config.RoleInvestigator {
		access, err := s.InvestigatorAccess(p.Harness)
		if err != nil {
			return Result{}, err
		}
		box.Harness = append(slices.Clone(box.Harness), access.Closure...)
		for _, mount := range access.Mounts {
			if !slices.ContainsFunc(box.Mounts, func(existing agent.Mount) bool { return existing.Sandbox == mount.Sandbox }) {
				box.Mounts = append(box.Mounts, mount)
			}
		}
	}
	if readsReferences(role) {
		references := s.Config().References
		for _, name := range slices.Sorted(maps.Keys(references)) {
			box.Mounts = append(box.Mounts, agent.Mount{
				Host:    references[name],
				Sandbox: path.Join(agent.ReferencesDir, name),
			})
		}
	}
	box.ExtraEnv = append(box.ExtraEnv, l.Env...)

	evidencePath := filepath.Join(reports, id+".environment.json")
	evidenceCtx, stopEvidence := context.WithTimeout(ctx, s.Config().Limits.AttemptTimeout.Duration)
	restore := j.ShowStep("launching the agent")
	evidence, err := s.recordExecution(evidenceCtx, env, work, cache, evidencePath, l.Executable, l.Version)
	restore()
	stopEvidence()
	if err != nil {
		return Result{}, err
	}

	streamPath := filepath.Join(reports, id+".jsonl")
	stream, err := os.Create(streamPath)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = stream.Close() }()
	// An interrupt can only cancel the harness child. The evidence commands
	// have finished before the slot can be taken from this launch.
	hard := jobs.HardContext(ctx)
	child, interrupt := context.WithCancelCause(hard)
	defer interrupt(nil)
	if err := s.Slots.BeginTurn(ctx, n, interrupt); err != nil {
		return Result{}, err
	}
	timeout := turn.Timeout
	if timeout == 0 {
		timeout = cfg.Limits.AttemptTimeout.Duration
	}
	runCtx, cancel := context.WithTimeout(child, timeout)
	defer cancel()
	cmd, closeFiles, err := box.Command(runCtx, l.Argv)
	if err != nil {
		s.Slots.EndTurn(n)
		if cause := context.Cause(child); sched.Interrupted(cause) {
			return Result{}, cause
		}
		return Result{}, err
	}
	defer closeFiles()

	var stderr bytes.Buffer
	cmd.Stdin = bytes.NewReader(l.Stdin)
	cmd.Stdout = stream
	cmd.Stderr = &stderr
	if err := ctx.Err(); err != nil {
		s.Slots.EndTurn(n)
		return Result{}, err
	}
	rec.EnvID = env.ID
	checkpoint := pending
	checkpoint.EnvID = rec.EnvID
	// Keep the pending launch's evidence on disk across a crash. The next
	// checkpoint replaces it with the evidence and usage from observed runs.
	checkpoint.Turns = append(slices.Clone(rec.Turns), evidence)
	checkpoint.CostIncomplete = true
	if err := s.grantRunning(j, record, rec, checkpoint, facts); err != nil {
		s.Slots.EndTurn(n)
		j.NoteAttempt(nil)
		if !errors.Is(err, jobs.ErrSpendCap) {
			s.Log.Error("record attempt start", "issue", n, "role", role, "err", err)
		}
		return Result{}, err
	}
	type decodedTurn struct {
		run       Result
		completed bool
		message   string
		err       error
	}
	decode := func(reader io.Reader, onCompaction func(int)) decodedTurn {
		run, completed, message, err := decodeRun(h, reader, model.ID, resume, turn.Baseline, cfg.Price, s.Log, onCompaction)
		return decodedTurn{run, completed, message, err}
	}
	var live chan decodedTurn
	var events *io.PipeWriter
	compacted := 0
	if rec.Requirement != nil {
		compacted = rec.Requirement.Compactions
	}
	if turn.Compactions != nil {
		// Keep the normal stream report while observing compactions on the
		// running process. A reported crossing stops the process itself.
		reader, writer := io.Pipe()
		events = writer
		cmd.Stdout = io.MultiWriter(stream, writer)
		live = make(chan decodedTurn, 1)
		limit := turn.Compactions
		left := limit.Max - compacted
		go func() {
			defer func() { _ = reader.Close() }()
			report := decode(reader, func(count int) {
				if count > left {
					interrupt(limit.Exceeded)
				}
			})
			// A decoder may return before the stream ends. Drain so the
			// subprocess can finish and the complete report stays on disk.
			_, _ = io.Copy(io.Discard, reader)
			live <- report
		}()
	}
	runErr := s.Slots.Launch(ctx, cmd.Start)
	if runErr == nil {
		j.noteRecorded(rec.Started)
		s.Log.Info("attempt started", "issue", n, "role", role, "profile", profile, "resume", resume, "stream", streamPath)
		runErr = cmd.Wait()
	}
	if events != nil {
		_ = events.Close()
	}
	s.Slots.EndTurn(n)
	cause := context.Cause(runCtx)
	cancel()
	j.NoteAttempt(nil)
	if cmd.Process == nil && errors.Is(runErr, context.Canceled) && !sched.Interrupted(cause) {
		return Result{}, errors.Join(runErr, record.Save(*rec, nil))
	}
	_ = os.WriteFile(filepath.Join(reports, id+".stderr"), stderr.Bytes(), 0o644)

	var turns []ledger.ExecutionEvidence
	if cmd.Process != nil {
		turns = []ledger.ExecutionEvidence{evidence}
	}
	var decoded decodedTurn
	if live != nil {
		decoded = <-live
	} else {
		if _, err := stream.Seek(0, io.SeekStart); err != nil {
			return Result{Resume: resume, Turns: turns}, err
		}
		decoded = decode(stream, nil)
	}
	run, completed, message, decodeErr := decoded.run, decoded.completed, decoded.message, decoded.err
	run.Turns = turns
	AddRun(rec, run)
	var result json.RawMessage
	if completed && decodeErr == nil && !errors.Is(cause, context.DeadlineExceeded) {
		result = run.Result
	}
	checkpointErr := record.Save(*rec, result)
	if checkpointErr != nil {
		s.Log.Error("checkpoint attempt", "issue", n, "role", role, "err", checkpointErr)
		return run, checkpointErr
	}
	switch {
	case hard.Err() != nil:
		return run, hard.Err()
	case sched.Interrupted(cause):
		if !completed {
			return run, cause
		}
	case errors.Is(cause, context.DeadlineExceeded):
		run.Outcome, run.Detail = ledger.OutcomeTimeout, "runtime limit "+timeout.String()
	case turn.Compactions != nil && (errors.Is(cause, turn.Compactions.Exceeded) || compacted+run.Compactions > turn.Compactions.Max):
		run.Outcome, run.Detail = ledger.OutcomeFailed, turn.Compactions.Exceeded.Error()
	case decodeErr != nil:
		return run, decodeErr
	case !completed:
		run.Outcome = ledger.OutcomeFailed
		run.Detail = message
		if run.Detail == "" {
			run.Detail = fmt.Sprintf("no result (exit: %v): %s", runErr, proc.LastLines(stderr.String(), 5))
		}
	}
	s.Log.Info("attempt ended", "issue", n, "role", role, "profile", profile, "outcome", run.Outcome, "cost", fmt.Sprintf("%.4f", run.Cost))
	return run, nil
}

func (s *Runner) grantFacts(ctx context.Context, j *Job, record Ledger, pending *ledger.Attempt) (jobs.GrantFacts, error) {
	facts := jobs.GrantFacts{Risky: j.Risky}
	if j.VerifyGrant == nil || pending.DeliveryGrant == nil && pending.SpendAtGrant == nil || record.Holds(pending.Started) {
		return facts, nil
	}
	for delay := 100 * time.Millisecond; ; delay *= 2 {
		live, err := j.VerifyGrant(ctx, pending)
		live.Risky = live.Risky || facts.Risky
		// The next reconcile can retry a first grant. Give a checker or
		// rebase repair a chance to keep the grants it already ran with.
		if !errors.Is(err, jobs.ErrGrantObservation) || len(j.Checkpoints()) == 0 || delay > 400*time.Millisecond {
			return live, err
		}
		select {
		case <-ctx.Done():
			return live, ctx.Err()
		case <-time.After(delay - rand.N(delay/2)):
		}
	}
}

func (s *Runner) grantRunning(j *Job, record Ledger, rec *ledger.Attempt, checkpoint ledger.Attempt, facts jobs.GrantFacts) error {
	j.NoteAttempt(&checkpoint)
	err := record.Grant(checkpoint, s.Config().Limits, facts)
	// A write that reports an error may already be durable. An identity
	// that cannot be ruled out belongs to the job and keeps its grant.
	if err == nil || record.Holds(rec.Started) {
		rec.DeliveryGrant = checkpoint.DeliveryGrant
		j.noteRecorded(rec.Started)
	}
	return err
}

// GrantCleanRebase records a model-free job before its checked head is staged
// for push. The same identity is removed from Running by that staging write.
func (s *Runner) GrantCleanRebase(ctx context.Context, j *Job, rec *ledger.Attempt) error {
	record := s.ledgerOf(j)
	facts, err := s.grantFacts(ctx, j, record, rec)
	if err != nil {
		return err
	}
	err = s.grantRunning(j, record, rec, *rec, facts)
	j.NoteAttempt(nil)
	return err
}

// decodeRun reduces and prices the stream from one launch. It returns
// partial evidence even when decoding fails. Completion describes the
// reported result; the caller also considers the child process outcome.
func decodeRun(h agent.Harness, stream io.Reader, profileModel, resume string, baseline []agent.Usage,
	priceFor func(string) (agent.Price, bool), log *slog.Logger, onCompaction func(int),
) (run Result, completed bool, message string, err error) {
	run.Resume = resume
	reported := map[string]agent.Usage{}
	var ended, failed bool
	decodeErr := h.Decode(stream, func(e agent.Event) error {
		switch e.Kind {
		case agent.EventSession:
			run.Session = e.Session
		case agent.EventUsage:
			if e.Usage.Model == "" {
				e.Usage.Model = profileModel
			}
			reported[e.Usage.Model] = e.Usage
		case agent.EventCompaction:
			run.Compactions++
			if onCompaction != nil {
				onCompaction(run.Compactions)
			}
		case agent.EventResult:
			run.Result = e.Result
		case agent.EventTools:
			run.Tools = e.Tools
		case agent.EventEnd:
			ended, failed, message = true, e.Failed, e.Message
		}
		return nil
	})
	cumulative := map[string]agent.Usage{}
	if resume != "" && (run.Session == "" || run.Session == resume) {
		for _, u := range baseline {
			cumulative[u.Model] = u
		}
	}
	run.Usage, run.Cost, run.Other = price(reported, cumulative, profileModel, priceFor, log)
	run.CostIncomplete = !ended || decodeErr != nil
	// A resumed report can omit models last seen in an earlier turn.
	maps.Copy(cumulative, reported)
	for _, model := range slices.Sorted(maps.Keys(cumulative)) {
		run.SessionUsage = append(run.SessionUsage, cumulative[model])
	}
	return run, ended && !failed && json.Valid(run.Result), message, decodeErr
}

// price prices usage beyond baseline. A model other than the profile's is a
// policy violation, recorded and priced at its own rate when configured.
func price(usage, baseline map[string]agent.Usage, profileModel string,
	priceFor func(string) (agent.Price, bool), log *slog.Logger,
) ([]ledger.ModelUsage, float64, []string) {
	var entries []ledger.ModelUsage
	var cost float64
	var other []string
	for _, model := range slices.Sorted(maps.Keys(usage)) {
		entry := ledger.ModelUsage{Tokens: usage[model].Sub(baseline[model])}
		if model != profileModel {
			other = append(other, model)
		}
		rate, ok := priceFor(model)
		if !ok {
			rate, _ = priceFor(profileModel)
			entry.FallbackModel = profileModel
			log.Warn("no price for model; priced as the profile's", "model", model, "profile_model", profileModel)
		}
		entry.Price = rate
		cost += rate.Cost(entry.Tokens)
		entries = append(entries, entry)
	}
	return entries, cost, other
}

// box mounts the cache belonging to the issue and the realised shell output.
func (s *Runner) box(n int, env sandbox.Env, work string, write, network bool) (sandbox.Box, string, error) {
	cache := filepath.Join(s.Config().StateDir, "cache", fmt.Sprintf("issue-%d", n), filepath.Base(env.ID))
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return sandbox.Box{}, "", err
	}
	b := sandbox.Box{
		Env:       env,
		CA:        s.CA(),
		Work:      work,
		WorkWrite: write,
		Network:   network,
		Mounts:    []agent.Mount{{Host: cache, Sandbox: "/cache", Write: true}},
	}
	if name := s.Config().Environment.CacheVariable; name != "" {
		b.ExtraEnv = []string{name + "=/cache"}
	}
	return b, cache, nil
}

// RunCommand runs one of the target repository's commands in its environment
// and returns whether it passed and a capped report of its output.
func (s *Runner) RunCommand(caller context.Context, j *Job, name string, argv []string, env sandbox.Env, work string, network bool) (bool, string, error) {
	if err := caller.Err(); err != nil {
		return false, "", err
	}
	switch name {
	case "prepare", "refresh":
		defer j.ShowStep("preparing the environment")()
	case "fix":
		defer j.ShowStep("running fix commands")()
	case "check":
		defer j.ShowStep("running checks")()
	}
	ctx, cancel := context.WithTimeout(caller, s.Config().Limits.AttemptTimeout.Duration)
	defer cancel()
	box, cache, err := s.box(j.Issue, env, work, true, network)
	if err != nil {
		return false, "", err
	}
	cmd, closeFiles, err := box.Command(ctx, argv)
	if err != nil {
		return false, "", err
	}
	defer closeFiles()
	reports := filepath.Join(s.Workspace.IssueDir(j.Issue), "reports")
	if err := os.MkdirAll(reports, 0o755); err != nil {
		return false, "", err
	}
	id := name + "-" + ledger.TimeKey(time.Now())
	if _, err := s.recordExecution(ctx, env, work, cache, filepath.Join(reports, id+".environment.json"), "", ""); err != nil {
		return false, "", err
	}

	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	runErr := cmd.Run()
	// A cancelled job has no check verdict. A command that hit its refresh
	// deadline still owes the caller its failure report and output.
	if err := caller.Err(); runErr != nil && errors.Is(err, context.Canceled) {
		return false, "", err
	}
	logPath := filepath.Join(reports, id+".log")
	if err := os.WriteFile(logPath, out.Bytes(), 0o644); err != nil {
		return false, "", err
	}
	if _, ok := gitws.GitExit(runErr); runErr != nil && !ok {
		return false, "", fmt.Errorf("%s: %w", name, runErr)
	}
	if runErr == nil {
		return true, "", nil
	}
	return false, fmt.Sprintf("`%s` failed (%v). Last lines of its output:\n\n```\n%s\n```", strings.Join(argv, " "), runErr, proc.LastLines(out.String(), 40)), nil
}

// CanResume reports whether the harness of profile can continue a session.
func (s *Runner) CanResume(profile string) bool {
	p, _ := s.Config().Profile(profile)
	return s.Harnesses[p.Harness].Capabilities().Resume
}

func (s *Runner) ledgerOf(j *Job) Ledger {
	if j.Record != nil {
		return j.Record
	}
	return s.Launches(j.Issue)
}

// readsReferences reports which roles are instructed to read another repository.
// Judging roles read the repository under review and their brief.
func readsReferences(role string) bool {
	return config.Declared(role).ReadsReferences
}
