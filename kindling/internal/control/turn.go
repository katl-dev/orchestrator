package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/sandbox"
	"github.com/katl-dev/orchestrator/roles"
)

var errRequirementCompactions = errors.New("requirement judge exceeded the compaction limit")

// agentRun is one harness process, already classified.
type agentRun struct {
	outcome        string // "" when it ended with a valid result, else failed or timeout
	detail         string
	session        string // reported by the harness
	resume         string // session requested for this run, if any
	result         json.RawMessage
	sessionUsage   []agent.Usage  // cumulative for the session
	usage          []modelUsage   // priced deltas for this run
	cost           float64        // of this run alone
	costIncomplete bool           // no complete usage observation for this launch
	other          []string       // models used besides the profile's
	progress       *roundProgress // restored when resuming a suspended round
	compactions    int
	turns          []executionEvidence
}

// addRun accumulates the runs billed to one ledger line. Its baseline follows
// the latest session, while its usage and cost include every run on the line.
func (a *Attempt) addRun(run agentRun) {
	a.Turns = append(a.Turns, run.turns...)
	a.Session, a.SessionUsage = run.session, run.sessionUsage
	if a.Session == "" {
		a.Session = run.resume
	}
	a.Cost += run.cost
	a.CostIncomplete = a.CostIncomplete || run.costIncomplete || len(run.usage) == 0
	for _, model := range run.other {
		if !slices.Contains(a.OtherModels, model) {
			a.OtherModels = append(a.OtherModels, model)
		}
	}
	for _, u := range run.usage {
		i := slices.IndexFunc(a.Usage, func(entry modelUsage) bool { return entry.Tokens.Model == u.Tokens.Model })
		if i < 0 {
			a.Usage = append(a.Usage, u)
			continue
		}
		// The configuration is fixed across all runs of this attempt.
		addTokens(&a.Usage[i].Tokens, u.Tokens)
	}
}

// agentTurn carries the full brief for a fresh session when text relies on
// context from a resumed session.
type agentTurn struct {
	text, resume, freshBrief string
	timeout                  time.Duration
	progress                 *roundProgress
}

// runAgent continues a launch interrupted for a slot or a switch in the same
// logical round, keeping recorded spend and starting a fresh session. During
// a switch, beginTurn suspends the round until the next process adopts it.
// A killed stream may report usage, but its session is unsafe to resume. An
// interrupted launch keeps its round progress across a suspension and
// relaunches using the stored fresh-session brief.
func (s *Kindling) runAgent(ctx context.Context, n int, rec *Attempt, env sandbox.Env, work string,
	turn agentTurn, baseline []agent.Usage, files map[string]string, readOnlySchema ...json.RawMessage,
) (agentRun, error) {
	saved, interrupted := s.adoptRun(n, rec)
	if saved != nil && !saved.Interrupted {
		rec.EnvID = env.ID
		err := s.store.saveRunning(n, *rec)
		return agentRun{
			outcome: saved.Outcome, detail: saved.Detail, session: saved.Session,
			resume: saved.Resume, result: saved.Result, sessionUsage: saved.SessionUsage, progress: saved.Progress,
		}, err
	}
	var restored *roundProgress
	if saved != nil {
		interrupted = true
		restored = saved.Progress
		turn.progress = restored
	}
	fresh := turn.freshBrief
	if fresh == "" {
		fresh = turn.text
	}
	if saved != nil && saved.Brief != "" {
		fresh = saved.Brief
	}
	for {
		if interrupted {
			turn.text = fresh + "\n\nThe previous launch was interrupted. Inspect the retained worktree and continue the same task from the work already there."
			turn.resume, baseline = "", nil
		}
		if err := s.beginTurn(ctx, n, nil, false); err != nil {
			return agentRun{}, err
		}
		run, err := s.runAgentTurn(ctx, n, rec, env, work, turn, baseline, files, readOnlySchema...)
		if (n == windowJob || rec.Role == config.RoleRequirementJudge) && interruptedCause(err) {
			// A window or requirement judgment spends its grant even when interrupted.
			return run, err
		}
		if !interruptedCause(err) {
			if err == nil {
				if restored != nil {
					run.progress = restored
				}
				result := run.result
				if run.outcome != "" {
					result = nil
				}
				s.noteRun(n, rec.Started, &storedRun{
					Outcome: run.outcome, Detail: run.detail, Session: run.session,
					Resume: run.resume, Result: result, SessionUsage: run.sessionUsage, Progress: turn.progress,
				})
			}
			return run, err
		}
		s.noteRun(n, rec.Started, &storedRun{Interrupted: true, Brief: fresh, Progress: turn.progress})
		interrupted = true
	}
}

type investigatorAccess struct {
	mounts      []agent.Mount
	closure     []string
	executables map[string]string
}

func (s *Kindling) investigatorAccess(primary string) (investigatorAccess, error) {
	cfg := s.config()
	tmp, err := os.MkdirTemp("", "kindling-investigator-")
	if err != nil {
		return investigatorAccess{}, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	access := investigatorAccess{executables: make(map[string]string)}
	for _, name := range cfg.UsedHarnesses() {
		if name == primary {
			continue
		}
		launch, err := s.harnesses[name].Prepare(agent.Spec{Profile: agent.Profile{Harness: name}, LaunchHostDir: tmp})
		if err != nil {
			return investigatorAccess{}, fmt.Errorf("discover sandbox access for %s: %w", name, err)
		}
		access.closure = append(access.closure, launch.Needs.Closure...)
		if launch.Executable != "" {
			access.executables[name] = launch.Executable
		}
		for _, mount := range launch.Needs.Mounts {
			mount.Write = false
			access.mounts = append(access.mounts, mount)
		}
	}
	for name, token := range cfg.Scratch.Tokens {
		access.mounts = append(access.mounts, agent.Mount{Host: token, Sandbox: path.Join("/scratch", name+".token")})
	}
	slices.SortStableFunc(access.mounts, func(a, b agent.Mount) int { return strings.Compare(a.Sandbox, b.Sandbox) })
	return access, nil
}

// resultSchemas holds the schemas for roles that do not run on a template.
var resultSchemas = map[string]json.RawMessage{
	"scout":        scoutSchema,
	"architecture": architectureSchema,
	"planner":      plannerSchema,
	"resolver":     resolverSchema,
	"drafting":     draftingSchema,
	"rechecker":    recheckerSchema,
	"risk-judge":   riskJudgeSchema,
	"investigator": investigatorSchema,
	"triager":      triagerSchema,
	"diagnoser":    diagnoserSchema,
}

// runAgentTurn waits for the harness child. The baseline holds cumulative
// usage before this launch so a resumed turn pays only for its own tokens.
func (s *Kindling) runAgentTurn(ctx context.Context, n int, rec *Attempt, env sandbox.Env, work string,
	turn agentTurn, baseline []agent.Usage, files map[string]string, readOnlySchema ...json.RawMessage,
) (agentRun, error) {
	role, profile := rec.Role, rec.Profile
	cfg := s.config()
	s.mu.Lock()
	j := s.running[n]
	risky := j != nil && j.risky
	s.mu.Unlock()
	if n != windowJob {
		// The window job has no issue ledger, so issue spend admission does not apply.
		doc, err := s.store.load(n)
		if err != nil {
			return agentRun{}, err
		}
		if !doc.admitsAttempt(rec.Started, cfg.Limits, risky) {
			return agentRun{}, errSpendCap
		}
	}
	p, model := cfg.Profile(profile)
	brief, resume := turn.text, turn.resume
	h := s.harnesses[p.Harness]
	dir := s.ws.IssueDir(n)
	reports := filepath.Join(dir, "reports")
	launches := filepath.Join(dir, "launch")
	if err := os.MkdirAll(launches, 0o755); err != nil {
		return agentRun{}, err
	}
	launch, err := os.MkdirTemp(launches, role+"-"+timeKey(time.Now())+"-")
	if err != nil {
		return agentRun{}, err
	}
	id := filepath.Base(launch)
	if err := os.MkdirAll(reports, 0o755); err != nil {
		return agentRun{}, err
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(launch, name), []byte(content), 0o644); err != nil {
			return agentRun{}, err
		}
	}

	schema := resultSchemas[config.Declared(role).Schema]
	if template := cfg.Templates[role]; template != nil {
		schema = template.Schema()
		if role == config.RoleRequirementJudge {
			if limit := template.Limits.TurnRuntime; cfg.Limits.AttemptTimeout.Duration <= 0 || limit < cfg.Limits.AttemptTimeout.Duration {
				turn.timeout = limit
			}
		}
	}
	writable := writes(role)

	if len(readOnlySchema) > 0 {
		schema, writable = readOnlySchema[0], false
	}
	if role == config.RoleImplementer {
		extended, err := withConsolidated(schema)
		if err != nil {
			return agentRun{}, fmt.Errorf("implementer schema: %w", err)
		}
		schema = extended
	}
	instructions, web := cfg.Instructions[role], cfg.Roles[role].Web
	if n == windowJob {
		instructions, web = windowInstructions, false
	}
	if rec.Purpose == purposeEpicSplit {
		template, err := roles.Load("designer-split")
		if err != nil {
			return agentRun{}, err
		}
		instructions, web = template.CommonBody+"\n\n"+template.Body, template.Web
		if limit := template.Limits.TurnRuntime; limit > 0 && (cfg.Limits.AttemptTimeout.Duration <= 0 || limit < cfg.Limits.AttemptTimeout.Duration) {
			turn.timeout = limit
		}
	}
	l, err := h.Prepare(agent.Spec{
		Profile: p, ModelID: model.ID,
		Instructions: instructions, Brief: brief,
		ResultSchema: schema, Resume: resume, LaunchHostDir: launch,
		Web: web,
		MCP: &agent.MCPServer{Name: "tracker", URL: s.tracker.URL(), Token: s.tracker.Token()},
	})
	if err != nil {
		return agentRun{}, err
	}
	box, cache, err := s.box(n, env, work, writable, l.Needs.Network)
	if err != nil {
		return agentRun{}, err
	}
	box.Harness = l.Needs.Closure
	box.Launch = launch
	box.Mounts = append(box.Mounts, l.Needs.Mounts...)
	if role == config.RoleInvestigator {
		access, err := s.investigatorAccess(p.Harness)
		if err != nil {
			return agentRun{}, err
		}
		box.Harness = append(slices.Clone(box.Harness), access.closure...)
		for _, mount := range access.mounts {
			if !slices.ContainsFunc(box.Mounts, func(existing agent.Mount) bool { return existing.Sandbox == mount.Sandbox }) {
				box.Mounts = append(box.Mounts, mount)
			}
		}
	}
	if readsReferences(role) {
		references := s.config().References
		for _, name := range slices.Sorted(maps.Keys(references)) {
			box.Mounts = append(box.Mounts, agent.Mount{
				Host: references[name], Sandbox: path.Join(agent.ReferencesDir, name),
			})
		}
	}
	box.ExtraEnv = append(box.ExtraEnv, l.Env...)

	evidencePath := filepath.Join(reports, id+".environment.json")
	evidenceCtx, stopEvidence := context.WithTimeout(ctx, s.config().Limits.AttemptTimeout.Duration)
	restore := s.step(n, "launching the agent")
	evidence, err := s.recordExecution(evidenceCtx, env, work, cache, evidencePath, l.Executable, l.Version)
	restore()
	stopEvidence()
	if err != nil {
		return agentRun{}, err
	}

	streamPath := filepath.Join(reports, id+".jsonl")
	stream, err := os.Create(streamPath)
	if err != nil {
		return agentRun{}, err
	}
	defer func() { _ = stream.Close() }()
	// An interrupt can only cancel the harness child. The evidence commands
	// have finished before the slot can be taken from this launch.
	child, interrupt := context.WithCancelCause(ctx)
	defer interrupt(nil)
	if err := s.beginTurn(ctx, n, interrupt, writable && !rec.SwitchInterrupted); err != nil {
		return agentRun{}, err
	}
	timeout := turn.timeout
	if timeout == 0 {
		timeout = cfg.Limits.AttemptTimeout.Duration
	}
	runCtx, cancel := context.WithTimeout(child, timeout)
	defer cancel()
	cmd, closeFiles, err := box.Command(runCtx, l.Argv)
	if err != nil {
		s.endTurn(n)
		if cause := context.Cause(child); interruptedCause(cause) {
			return agentRun{}, cause
		}
		return agentRun{}, err
	}
	defer closeFiles()

	var stderr bytes.Buffer
	cmd.Stdin = bytes.NewReader(l.Stdin)
	cmd.Stdout = stream
	cmd.Stderr = &stderr
	if err := ctx.Err(); err != nil {
		s.endTurn(n)
		return agentRun{}, err
	}
	rec.EnvID = env.ID
	s.stampPurpose(n, rec)
	// A replacement can reach disk before reporting a sync error. The job
	// owns this identity even if that write returns an error.
	s.noteAttempt(n, rec)
	checkpoint := *rec
	// Keep the pending launch's evidence on disk across a crash. The next
	// checkpoint replaces it with the evidence and usage from observed runs.
	checkpoint.Turns = append(slices.Clone(rec.Turns), evidence)
	checkpoint.CostIncomplete = true
	if err := s.store.grantRunning(n, checkpoint, s.config().Limits, risky); err != nil {
		s.endTurn(n)
		s.noteAttempt(n, nil)
		if !errors.Is(err, errSpendCap) {
			s.log.Error("record attempt start", "issue", n, "role", role, "err", err)
		}
		return agentRun{}, err
	}
	s.log.Info("attempt started", "issue", n, "role", role, "profile", profile, "resume", resume, "stream", streamPath)
	type decodedTurn struct {
		run       agentRun
		completed bool
		message   string
		err       error
	}
	decode := func(reader io.Reader, onCompaction func(int)) decodedTurn {
		run, completed, message, err := decodeAgentRun(h, reader, model.ID, resume, baseline, cfg.Price, s.log, onCompaction)
		return decodedTurn{run, completed, message, err}
	}
	var live chan decodedTurn
	var events *io.PipeWriter
	if rec.Requirement != nil {
		// Keep the normal stream report while observing compactions on the
		// running process. A reported crossing stops the process itself.
		reader, writer := io.Pipe()
		events = writer
		cmd.Stdout = io.MultiWriter(stream, writer)
		live = make(chan decodedTurn, 1)
		left := cfg.Templates[role].Limits.Compactions - rec.Requirement.Compactions
		go func() {
			defer func() { _ = reader.Close() }()
			report := decode(reader, func(count int) {
				if count > left {
					interrupt(errRequirementCompactions)
				}
			})
			// A decoder may return before the stream ends. Drain so the
			// subprocess can finish and the complete report stays on disk.
			_, _ = io.Copy(io.Discard, reader)
			live <- report
		}()
	}
	runErr := cmd.Run()
	if events != nil {
		_ = events.Close()
	}
	s.endTurn(n)
	cause := context.Cause(runCtx)
	cancel()
	s.noteAttempt(n, nil)
	_ = os.WriteFile(filepath.Join(reports, id+".stderr"), stderr.Bytes(), 0o644)

	var turns []executionEvidence
	if cmd.Process != nil {
		turns = []executionEvidence{evidence}
	}
	var decoded decodedTurn
	if live != nil {
		decoded = <-live
	} else {
		if _, err := stream.Seek(0, io.SeekStart); err != nil {
			return agentRun{resume: resume, turns: turns}, err
		}
		decoded = decode(stream, nil)
	}
	run, completed, message, decodeErr := decoded.run, decoded.completed, decoded.message, decoded.err
	run.turns = turns
	rec.addRun(run)
	if rec.Requirement != nil {
		rec.Requirement.Compactions += run.compactions
	}
	if errors.Is(cause, errSwitchInterrupted) && !completed {
		rec.SwitchInterrupted = true
	}
	var checkpointErr error
	if n == windowJob && completed && decodeErr == nil && !errors.Is(cause, context.DeadlineExceeded) {
		// Commit usage and the completed result together. A restart can
		// validate it against the reserved evidence IDs without relaunching.
		checkpointErr = s.store.editSpread(func(doc *spreadDocument) {
			doc.Pending.Attempt = rec
			doc.Pending.Raw = run.result
		})
	} else {
		checkpointErr = s.store.saveRunning(n, *rec)
	}
	if checkpointErr != nil {
		s.log.Error("checkpoint attempt", "issue", n, "role", role, "err", checkpointErr)
		return run, checkpointErr
	}
	switch {
	case ctx.Err() != nil:
		return run, ctx.Err()
	case interruptedCause(cause):
		if !completed {
			return run, cause
		}
	case errors.Is(cause, context.DeadlineExceeded):
		run.outcome, run.detail = outcomeTimeout, "runtime limit "+timeout.String()
	case errors.Is(cause, errRequirementCompactions) ||
		rec.Requirement != nil && rec.Requirement.Compactions > cfg.Templates[role].Limits.Compactions:
		run.outcome, run.detail = outcomeFailed, errRequirementCompactions.Error()
	case decodeErr != nil:
		return run, decodeErr
	case !completed:
		run.outcome = outcomeFailed
		run.detail = message
		if run.detail == "" {
			run.detail = fmt.Sprintf("no result (exit: %v): %s", runErr, lastLines(stderr.String(), 5))
		}
	}
	s.log.Info("attempt ended", "issue", n, "role", role, "profile", profile, "outcome", run.outcome, "cost", fmt.Sprintf("%.4f", run.cost))
	return run, nil
}

// decodeAgentRun reduces and prices the stream from one launch. It returns
// partial evidence even when decoding fails. Completion describes the
// reported result; the caller also considers the child process outcome.
func decodeAgentRun(h agent.Harness, stream io.Reader, profileModel, resume string, baseline []agent.Usage,
	priceFor func(string) (agent.Price, bool), log *slog.Logger, onCompaction func(int),
) (run agentRun, completed bool, message string, err error) {
	run.resume = resume
	reported := map[string]agent.Usage{}
	var ended, failed bool
	decodeErr := h.Decode(stream, func(e agent.Event) error {
		switch e.Kind {
		case agent.EventSession:
			run.session = e.Session
		case agent.EventUsage:
			if e.Usage.Model == "" {
				e.Usage.Model = profileModel
			}
			reported[e.Usage.Model] = e.Usage
		case agent.EventCompaction:
			run.compactions++
			if onCompaction != nil {
				onCompaction(run.compactions)
			}
		case agent.EventResult:
			run.result = e.Result
		case agent.EventEnd:
			ended, failed, message = true, e.Failed, e.Message
		}
		return nil
	})
	cumulative := map[string]agent.Usage{}
	if resume != "" && (run.session == "" || run.session == resume) {
		for _, u := range baseline {
			cumulative[u.Model] = u
		}
	}
	run.usage, run.cost, run.other = price(reported, cumulative, profileModel, priceFor, log)
	run.costIncomplete = !ended || decodeErr != nil
	// A resumed report can omit models last seen in an earlier turn.
	maps.Copy(cumulative, reported)
	for _, model := range slices.Sorted(maps.Keys(cumulative)) {
		run.sessionUsage = append(run.sessionUsage, cumulative[model])
	}
	return run, ended && !failed && json.Valid(run.result), message, decodeErr
}

// stampPurpose records the job's replacement even if preparation fails before
// a model turn. An explicit purpose belongs to the attempt itself.
func (s *Kindling) stampPurpose(n int, rec *Attempt) {
	if rec.Purpose != "" {
		return
	}
	s.mu.Lock()
	if j := s.running[n]; j != nil && j.recovery {
		rec.Purpose = purposeCeilingRecovery
	} else if j != nil && j.remainder {
		rec.Purpose = purposeCeilingRemainder
	}
	s.mu.Unlock()
	if rec.Purpose == "" {
		rec.Purpose = attemptPurpose(*rec)
	}
}

// price prices usage beyond baseline. A model other than the profile's is a
// policy violation, recorded and priced at its own rate when configured.
func price(usage, baseline map[string]agent.Usage, profileModel string,
	priceFor func(string) (agent.Price, bool), log *slog.Logger,
) ([]modelUsage, float64, []string) {
	var entries []modelUsage
	var cost float64
	var other []string
	for _, model := range slices.Sorted(maps.Keys(usage)) {
		entry := modelUsage{Tokens: usage[model].Sub(baseline[model])}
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
func (s *Kindling) box(n int, env sandbox.Env, work string, write, network bool) (sandbox.Box, string, error) {
	cache := filepath.Join(s.config().StateDir, "cache", fmt.Sprintf("issue-%d", n), filepath.Base(env.ID))
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return sandbox.Box{}, "", err
	}
	b := sandbox.Box{
		Env: env, CA: s.CA, Work: work, WorkWrite: write, Network: network,
		Mounts: []agent.Mount{{Host: cache, Sandbox: "/cache", Write: true}},
	}
	if name := s.config().Environment.CacheVariable; name != "" {
		b.ExtraEnv = []string{name + "=/cache"}
	}
	return b, cache, nil
}

// runCommand runs one of the target repository's commands in its environment
// and returns whether it passed and a capped report of its output.
func (s *Kindling) runCommand(caller context.Context, n int, name string, argv []string, env sandbox.Env, work string, network bool) (bool, string, error) {
	switch name {
	case "prepare", "refresh":
		defer s.step(n, "preparing the environment")()
	case "fix":
		defer s.step(n, "running fix commands")()
	case "check":
		defer s.step(n, "running checks")()
	}
	ctx, cancel := context.WithTimeout(caller, s.config().Limits.AttemptTimeout.Duration)
	defer cancel()
	box, cache, err := s.box(n, env, work, true, network)
	if err != nil {
		return false, "", err
	}
	cmd, closeFiles, err := box.Command(ctx, argv)
	if err != nil {
		return false, "", err
	}
	defer closeFiles()
	reports := filepath.Join(s.ws.IssueDir(n), "reports")
	if err := os.MkdirAll(reports, 0o755); err != nil {
		return false, "", err
	}
	id := name + "-" + timeKey(time.Now())
	if _, err := s.recordExecution(ctx, env, work, cache, filepath.Join(reports, id+".environment.json"), "", ""); err != nil {
		return false, "", err
	}

	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	runErr := cmd.Run()
	logPath := filepath.Join(reports, id+".log")
	if err := os.WriteFile(logPath, out.Bytes(), 0o644); err != nil {
		return false, "", err
	}
	if err := caller.Err(); runErr != nil && errors.Is(err, context.Canceled) {
		return false, "", err
	}
	if _, ok := gitws.GitExit(runErr); runErr != nil && !ok {
		return false, "", fmt.Errorf("%s: %w", name, runErr)
	}
	if runErr == nil {
		return true, "", nil
	}
	return false, fmt.Sprintf("`%s` failed (%v). Last lines of its output:\n\n```\n%s\n```", strings.Join(argv, " "), runErr, lastLines(out.String(), 40)), nil
}

// repairResult gives a refused result one correction turn and reads it again.
func (s *Kindling) repairResult(ctx context.Context, n int, rec *Attempt, env sandbox.Env, work, brief, what string,
	run agentRun, files map[string]string, problems []string, read func(agentRun) ([]string, error),
	readOnlySchema ...json.RawMessage,
) error {
	if len(problems) == 0 {
		return nil
	}
	refused := "result refused"
	if what == "result" {
		refused = "need refused"
	}
	fresh := rec.Role == config.RoleRequirementJudge
	if !fresh && (run.session == "" || !s.canResume(rec.Profile)) {
		rec.Outcome, rec.Detail = outcomeFailed, refused+", and the session cannot be resumed to repair it: "+strings.Join(problems, "; ")
		rec.Refused = true
		return nil
	}
	fix := repairBrief(problems, what)
	turn := agentTurn{
		text: fix, resume: run.session,
		freshBrief: brief + "\n\n## Result to repair\n\n" + string(run.result) + "\n\n" + fix,
	}
	// The resumed report includes the first run's usage. The judge gets a
	// fresh format repair without resuming even its own session.
	baseline := run.sessionUsage
	if fresh {
		turn.text, turn.resume, baseline = turn.freshBrief, "", nil
	}
	repair, err := s.runAgent(ctx, n, rec, env, work, turn, baseline, files, readOnlySchema...)
	if err != nil {
		if stopping(ctx, err) {
			return err
		}
		rec.Outcome, rec.Detail = outcomeFailed, err.Error()
		return err
	}
	problems, err = read(repair)
	if err == nil && len(problems) > 0 {
		rec.Outcome, rec.Detail = outcomeFailed, refused+" again after the repair turn: "+strings.Join(problems, "; ")
		rec.Refused = true
	}
	return err
}

// recordRepairError completes a failed repair launch. Other errors leave
// settlement to the job, including when the operator stopped the attempt.
func (s *Kindling) recordRepairError(ctx context.Context, n int, rec Attempt, err error) error {
	if !stopping(ctx, err) && rec.Outcome == outcomeFailed {
		return errors.Join(err, s.appendAttempt(ctx, n, rec))
	}
	return err
}

// runWithRepair gives a result refused by read one format repair.
func (s *Kindling) runWithRepair(ctx context.Context, n int, rec *Attempt, env sandbox.Env, work, brief string, files map[string]string, read func(agentRun) ([]string, error), readOnlySchema ...json.RawMessage) error {
	run, err := s.runAgent(ctx, n, rec, env, work, agentTurn{text: brief}, nil, files, readOnlySchema...)
	if err != nil {
		return err
	}
	problems, err := read(run)
	if err != nil {
		return err
	}
	return s.repairResult(ctx, n, rec, env, work, brief, "review", run, files, problems, read, readOnlySchema...)
}

func (s *Kindling) canResume(profile string) bool {
	p, _ := s.config().Profile(profile)
	return s.harnesses[p.Harness].Capabilities().Resume
}
