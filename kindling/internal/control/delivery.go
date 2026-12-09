package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/sandbox"
)

// draftItemSchema is the schema of one draft, shared by every result that
// carries drafts so that they cannot drift.
const draftItemSchema = `{
          "type": "object",
          "additionalProperties": false,
          "required": ["key", "title", "body", "kind", "areas", "parent", "parent_draft", "accepts", "after", "blocked_by", "blocks", "kindling_change"],
          "properties": {
            "key": {"type": "string"},
            "title": {"type": "string"},
            "body": {"type": "string"},
            "kind": {"type": "string", "enum": [KINDS]},
            "areas": {"type": "array", "items": {"type": "string"}},
            "parent": {"type": "integer"},
            "parent_draft": {"type": "integer"},
            "accepts": {"type": "boolean"},
            "after": {"type": "array", "items": {"type": "integer"}},
            "blocked_by": {"type": "array", "items": {"type": "integer"}},
            "blocks": {"type": "array", "items": {"type": "integer"}},
            "kindling_change": {"type": "boolean"}
          }
        }`

// Result schemas. Every property is required and no other is allowed, which is
// what the strictest structured-output mode among the harnesses demands.
var (
	// resolverSchema is the result of a role that only resolves markers.
	resolverSchema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["status", "summary", "commit_subject", "commit_body", "question"],
  "properties": {
    "status": {"type": "string", "enum": ["done", "blocked"]},
    "summary": {"type": "string"},
    "commit_subject": {"type": "string"},
    "commit_body": {"type": "string"},
    "question": {"type": "string"}
  }
}`)
	// draftingSchema is the resolver's with drafts: the issues a design creates,
	// or the follow-ups of an implementer or a fixer.
	draftingSchema = json.RawMessage(strings.ReplaceAll(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["status", "summary", "commit_subject", "commit_body", "question", "drafts"],
  "properties": {
    "status": {"type": "string", "enum": ["done", "blocked"]},
    "summary": {"type": "string"},
    "commit_subject": {"type": "string"},
    "commit_body": {"type": "string"},
    "question": {"type": "string"},
    "drafts": {
      "type": "array",
      "items": DRAFT_ITEM
    }
  }
}`, "DRAFT_ITEM", draftItem(`"task", "design", "spike", "epic"`)))
	reviewerSchema = json.RawMessage(strings.ReplaceAll(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["verdict", "summary", "findings"],
  "properties": {
    "verdict": {"type": "string", "enum": ["approve", "changes", "design"]},
    "summary": {"type": "string"},
    "findings": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["path", "line", "severity", "ground", "carries", "body", "draft"],
        "properties": {
          "path": {"type": "string"},
          "line": {"type": "integer"},
          "severity": {"type": "string", "enum": ["blocking", "nit", "follow-up"]},
          "ground": {"type": "string", "enum": ["done_when", "regression", "rule", "none"]},
          "carries": {"type": "integer"},
          "body": {"type": "string"},
          "draft": DRAFT_ITEM
        }
      }
    }
  }
}`, "DRAFT_ITEM", draftItem(`"task", "design", "spike", ""`)))

	plannerSchema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["status", "plan", "question", "risk"],
  "properties": {
    "status": {"type": "string", "enum": ["plan", "blocked"]},
    "plan": {"type": "string"},
    "question": {"type": "string"},
    "risk": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["category", "reason"],
        "properties": {
          "category": {"type": "string", "enum": ["boot", "disk", "update", "security", "trust"]},
          "reason": {"type": "string"}
        }
      }
    }
  }
}`)

	recheckerSchema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["verdict", "summary"],
  "properties": {
    "verdict": {"type": "string", "enum": ["holds", "stale"]},
    "summary": {"type": "string"}
  }
}`)

	triagerSchema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["action", "reason", "issue", "title", "body", "defect", "guidance", "replacement_body", "pr_disposition", "evidence", "kindling_change"],
  "properties": {
    "action": {"type": "string", "enum": ["retry", "existing", "task", "design", "maintainer", "change", "redo", "split", "close_issue"]},
    "reason": {"type": "string"},
    "evidence": {"type": "string"},
    "issue": {"type": "integer"},
    "title": {"type": "string"},
    "body": {"type": "string"},
    "defect": {"type": "string", "enum": ["none", "merged", "fails_check"]},
    "guidance": {"type": "string"},
    "replacement_body": {"type": "string"},
    "pr_disposition": {"type": "string", "enum": ["", "keep", "close"]},
    "kindling_change": {"type": "boolean"}
  }
}`)
)

type recheckerResult struct {
	Verdict string `json:"verdict"`
	Summary string `json:"summary"`
}

type plannerResult struct {
	Status   string     `json:"status"`
	Plan     string     `json:"plan"`
	Question string     `json:"question"`
	Risk     []riskMark `json:"risk"`
}

type implementerResult struct {
	Status        string `json:"status"`
	Summary       string `json:"summary"`
	CommitSubject string `json:"commit_subject"`
	CommitBody    string `json:"commit_body"`
	Question      string `json:"question"`
	// Drafts is what the drafting schema adds: the designer's issues, or the
	// follow-ups of an implementer or a fixer.
	Drafts []draft `json:"drafts,omitempty"`
}

type reviewerResult struct {
	Verdict  string    `json:"verdict"`
	Summary  string    `json:"summary"`
	Findings []Finding `json:"findings"`
}

// agentRun is one harness process, already classified.
type agentRun struct {
	outcome      string // "" when it ended with a valid result, else failed or timeout
	detail       string
	session      string // reported by the harness
	resume       string // session requested for this run, if any
	result       json.RawMessage
	sessionUsage []agent.Usage // cumulative for the session
	usage        []modelUsage  // priced deltas for this run
	cost         float64       // of this run alone
	other        []string      // models used besides the profile's
}

// addRun accumulates the runs billed to one ledger line. Its baseline follows
// the latest session, while its usage and cost include every run on the line.
func (a *Attempt) addRun(run agentRun) {
	a.Session, a.SessionUsage = run.session, run.sessionUsage
	if a.Session == "" {
		a.Session = run.resume
	}
	a.Cost += run.cost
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

var errSlotInterrupted = errors.New("slot needed by " + labelP0)

// agentTurn carries the full brief for a fresh session when text relies on
// context from a resumed session.
type agentTurn struct {
	text, resume, freshBrief string
}

// runAgent retries a launch interrupted for a slot in the same logical round.
// The retry keeps the recorded spend and starts a fresh session. A killed
// stream may report usage, but its session is unsafe to resume.
func (s *Kindling) runAgent(ctx context.Context, n int, rec *Attempt, env sandbox.Env, work string,
	turn agentTurn, baseline []agent.Usage, files map[string]string, readOnlySchema ...json.RawMessage,
) (agentRun, error) {
	fresh := turn.freshBrief
	if fresh == "" {
		fresh = turn.text
	}
	for {
		if err := s.beginTurn(ctx, n, nil); err != nil {
			return agentRun{}, err
		}
		run, err := s.runAgentTurn(ctx, n, rec, env, work, turn.text, turn.resume, baseline, files, readOnlySchema...)
		if !errors.Is(err, errSlotInterrupted) {
			return run, err
		}
		turn.text = fresh + "\n\nThe previous launch was interrupted. Inspect the retained worktree and continue the same task from the work already there."
		turn.resume, baseline = "", nil
	}
}

// runAgentTurn waits for the harness child. The baseline holds cumulative
// usage before this launch so a resumed turn pays only for its own tokens.
func (s *Kindling) runAgentTurn(ctx context.Context, n int, rec *Attempt, env sandbox.Env, work string,
	brief, resume string, baseline []agent.Usage, files map[string]string, readOnlySchema ...json.RawMessage,
) (agentRun, error) {
	role, profile := rec.Role, rec.Profile
	p, model := s.config().Profile(profile)
	h := s.harnesses[p.Harness]
	dir := s.ws.issueDir(n)
	reports := filepath.Join(dir, "reports")
	launches := filepath.Join(dir, "launch")
	if err := os.MkdirAll(launches, 0o755); err != nil {
		return agentRun{}, err
	}
	launch, err := os.MkdirTemp(launches, role+"-"+time.Now().UTC().Format("20060102T150405.000")+"-")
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

	schema := map[string]json.RawMessage{
		config.RoleImplementer:   draftingSchema,
		config.RoleReviewer:      reviewerSchema,
		config.RoleRiskyReviewer: reviewerSchema,
		config.RolePlanner:       plannerSchema,
		config.RoleResolver:      resolverSchema,
		config.RoleFixer:         draftingSchema,
		config.RoleRechecker:     recheckerSchema,
		config.RoleDesigner:      draftingSchema,
		config.RoleTriager:       triagerSchema,
	}[role]
	writable := writes(role)
	if len(readOnlySchema) > 0 {
		schema, writable = readOnlySchema[0], false
	}
	l, err := h.Prepare(agent.Spec{
		Profile: p, ModelID: model.ID,
		Instructions: s.config().Instructions[role], Brief: brief,
		ResultSchema: schema, Resume: resume, LaunchHostDir: launch,
		Web: writes(role) || role == config.RolePlanner,
		MCP: &agent.MCPServer{Name: "tracker", URL: s.tracker.URL(), Token: s.tracker.Token()},
	})
	if err != nil {
		return agentRun{}, err
	}
	box := s.box(env, work, writable, l.Needs.Network)
	box.Launch = launch
	box.Mounts = append(box.Mounts, l.Needs.Mounts...)
	if readsReferences(role) {
		references := s.config().References
		for _, name := range slices.Sorted(maps.Keys(references)) {
			box.Mounts = append(box.Mounts, agent.Mount{
				Host: references[name], Sandbox: path.Join(agent.ReferencesDir, name),
			})
		}
	}
	box.ExtraEnv = append(box.ExtraEnv, l.Env...)

	child, interrupt := context.WithCancelCause(ctx)
	defer interrupt(nil)
	if err := s.beginTurn(ctx, n, interrupt); err != nil {
		return agentRun{}, err
	}
	runCtx, cancel := context.WithTimeout(child, s.config().Limits.AttemptTimeout.Duration)
	defer cancel()
	cmd, err := box.Command(runCtx, l.Argv)
	if err != nil {
		s.endTurn(n)
		return agentRun{}, err
	}
	streamPath := filepath.Join(reports, id+".jsonl")
	stream, err := os.Create(streamPath)
	if err != nil {
		s.endTurn(n)
		return agentRun{}, err
	}
	defer func() { _ = stream.Close() }()
	var stderr bytes.Buffer
	cmd.Stdin = bytes.NewReader(l.Stdin)
	cmd.Stdout = stream
	cmd.Stderr = &stderr
	if err := ctx.Err(); err != nil {
		s.endTurn(n)
		return agentRun{}, err
	}
	rec.EnvID = env.ID
	// A replacement can reach disk before reporting a sync error. The job
	// owns this identity even if that write returns an error.
	s.noteAttempt(n, rec)
	if err := s.store.saveRunning(n, *rec); err != nil {
		s.endTurn(n)
		s.noteAttempt(n, nil)
		s.log.Error("record attempt start", "issue", n, "role", role, "err", err)
		return agentRun{}, err
	}
	s.log.Info("attempt started", "issue", n, "role", role, "profile", profile, "resume", resume, "stream", streamPath)
	runErr := cmd.Run()
	s.endTurn(n)
	cause := context.Cause(runCtx)
	cancel()
	s.noteAttempt(n, nil)
	_ = os.WriteFile(filepath.Join(reports, id+".stderr"), stderr.Bytes(), 0o644)

	run := agentRun{resume: resume}
	reported := map[string]agent.Usage{}
	var ended, failed bool
	var message string
	if _, err := stream.Seek(0, 0); err != nil {
		return agentRun{}, err
	}
	decodeErr := h.Decode(stream, func(e agent.Event) error {
		switch e.Kind {
		case agent.EventSession:
			run.session = e.Session
		case agent.EventUsage:
			if e.Usage.Model == "" {
				e.Usage.Model = model.ID
			}
			reported[e.Usage.Model] = e.Usage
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
	run.usage, run.cost, run.other = s.price(reported, cumulative, model.ID)
	// A resumed report can omit models last seen in an earlier turn.
	maps.Copy(cumulative, reported)
	for _, model := range slices.Sorted(maps.Keys(cumulative)) {
		run.sessionUsage = append(run.sessionUsage, cumulative[model])
	}

	rec.addRun(run)
	if err := s.store.saveRunning(n, *rec); err != nil {
		s.log.Error("checkpoint attempt", "issue", n, "role", role, "err", err)
		return run, err
	}
	completed := ended && !failed && json.Valid(run.result)
	switch {
	case ctx.Err() != nil:
		return run, ctx.Err()
	case errors.Is(cause, errSlotInterrupted):
		if !completed {
			return run, errSlotInterrupted
		}
	case errors.Is(cause, context.DeadlineExceeded):
		run.outcome, run.detail = outcomeTimeout, "runtime limit "+s.config().Limits.AttemptTimeout.String()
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

// price prices usage beyond baseline. A model other than the profile's is a
// policy violation, recorded and priced at its own rate when configured.
func (s *Kindling) price(usage, baseline map[string]agent.Usage, profileModel string) ([]modelUsage, float64, []string) {
	var entries []modelUsage
	var cost float64
	var other []string
	for _, model := range slices.Sorted(maps.Keys(usage)) {
		entry := modelUsage{Tokens: usage[model].Sub(baseline[model])}
		if model != profileModel {
			other = append(other, model)
		}
		price, ok := s.config().Price(model)
		if !ok {
			price, _ = s.config().Price(profileModel)
			entry.FallbackModel = profileModel
			s.log.Warn("no price for model; priced as the profile's", "model", model, "profile_model", profileModel)
		}
		entry.Price = price
		cost += price.Cost(entry.Tokens)
		entries = append(entries, entry)
	}
	return entries, cost, other
}

// box returns the sandbox shared by every command on a work item: the commit's
// environment, the worktree and the Go caches.
func (s *Kindling) box(env sandbox.Env, work string, write, network bool) sandbox.Box {
	cache := filepath.Join(s.config().StateDir, "cache")
	return sandbox.Box{
		Env: env, Work: work, WorkWrite: write, Network: network,
		Mounts: []agent.Mount{{Host: cache, Sandbox: "/cache", Write: true}},
		ExtraEnv: []string{
			"GOCACHE=/cache/go-build", "GOMODCACHE=/cache/gomod",
			"XDG_CACHE_HOME=/cache/xdg",
			// The worktree's .git names a host path that the box cannot see.
			"GOFLAGS=-buildvcs=false",
		},
	}
}

// runCommand runs one of the target repository's commands in its environment
// and returns whether it passed and a capped report of its output.
func (s *Kindling) runCommand(ctx context.Context, n int, name string, argv []string, env sandbox.Env, work string, network bool) (bool, string, error) {
	ctx, cancel := context.WithTimeout(ctx, s.config().Limits.AttemptTimeout.Duration)
	defer cancel()
	cmd, err := s.box(env, work, true, network).Command(ctx, argv)
	if err != nil {
		return false, "", err
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	runErr := cmd.Run()
	reports := filepath.Join(s.ws.issueDir(n), "reports")
	if err := os.MkdirAll(reports, 0o755); err != nil {
		return false, "", err
	}
	logPath := filepath.Join(reports, fmt.Sprintf("%s-%s.log", name, time.Now().UTC().Format("20060102T150405")))
	if err := os.WriteFile(logPath, out.Bytes(), 0o644); err != nil {
		return false, "", err
	}
	var exit *exec.ExitError
	if runErr != nil && !errors.As(runErr, &exit) {
		return false, "", fmt.Errorf("%s: %w", name, runErr)
	}
	if runErr == nil {
		return true, "", nil
	}
	return false, fmt.Sprintf("`%s` failed (%v). Last lines of its output:\n\n```\n%s\n```", strings.Join(argv, " "), runErr, lastLines(out.String(), 40)), nil
}

// rounds is the inner loop of one author attempt: the agent works, the
// kindling runs the checks, and a failure goes back to the same session.
type rounds struct {
	max     int
	attempt func(*Attempt, agentTurn) (agentRun, error)
	// validate, when set, judges a done result before the checks run. A non-empty
	// report fails the round as a failed check would, and the checks do not run.
	validate  func(implementerResult) (string, error)
	check     func() (bool, string, error)
	canResume bool
	// giveUp, when set, is asked after a failed check; a non-empty answer ends
	// the attempt as checks_failed with it as the detail, so the agent is not
	// given the failure to fix.
	giveUp func() string
	// refusalRound grants one round beyond max when validate refuses a result, so
	// a result that only needs its drafts corrected does not lose its work.
	refusalRound bool
}

type roundsResult struct {
	record Attempt
	result implementerResult
	report string // the last failing check report
}

func (r rounds) run(rec Attempt, brief, resume string) (roundsResult, error) {
	res := roundsResult{record: rec}
	var prevReport string
	turn := agentTurn{text: brief, resume: resume}
	for res.record.Rounds = 1; ; res.record.Rounds++ {
		run, err := r.attempt(&res.record, turn)
		if err != nil {
			return res, err
		}
		if run.outcome != "" {
			res.record.Outcome, res.record.Detail = run.outcome, run.detail
			return res, nil
		}
		res.result = implementerResult{}
		if err := json.Unmarshal(run.result, &res.result); err != nil {
			res.record.Outcome, res.record.Detail = outcomeFailed, "result does not match the schema: "+err.Error()
			return res, nil
		}
		if res.result.Status == "blocked" {
			res.record.Outcome, res.record.Detail = outcomeBlocked, res.result.Question
			return res, nil
		}

		var passed bool
		var report string
		if r.validate != nil {
			if report, err = r.validate(res.result); err != nil {
				return res, err
			}
			if report != "" && r.refusalRound {
				r.refusalRound = false
				r.max++
			}
		}
		if report == "" {
			if passed, report, err = r.check(); err != nil {
				return res, err
			}
		}
		res.report = report
		switch {
		case passed:
			res.record.Outcome = outcomeDone
			return res, nil
		case r.giveUp != nil && r.giveUp() != "":
			res.record.Outcome, res.record.Detail = outcomeChecksFailed, r.giveUp()
			return res, nil
		case report == prevReport:
			res.record.Outcome, res.record.Detail = outcomeNoProgress, "the same check failure twice in a row"
			return res, nil
		case res.record.Rounds >= r.max:
			res.record.Outcome, res.record.Detail = outcomeChecksFailed, fmt.Sprintf("checks still failing after %d rounds", res.record.Rounds)
			return res, nil
		}
		prevReport = report
		fix := "The checks failed after your last turn.\n\n" + report + "\n\nFix the cause, then end your turn with the result again."
		fresh := brief + "\n\n## Previous round\n\n" + fix
		if r.canResume && run.session != "" {
			fresh += "\n\n## Previous result\n\n" + string(run.result)
			turn = agentTurn{text: fix, resume: run.session, freshBrief: fresh}
		} else {
			turn = agentTurn{text: fresh}
		}
	}
}

// implementJob implements the issue, or fixes what CI or the review reported on
// the PR head.
func (s *Kindling) implementJob(ctx context.Context, o observed, act action) error {
	profile, resume := chooseAuthor(o.ledger, o.authorRole(), s.config().Roles[o.authorRole()].Profiles, s.canResume)
	base, expected := "origin/"+s.defaultBranch, o.branchHead
	if act.fix != nil {
		base, expected = act.fix.head, act.fix.head
	} else {
		resume = "" // fresh work has nothing to continue
		if o.applyingPlan() && o.pr != nil {
			base, expected = o.pr.Head.SHA, o.pr.Head.SHA
		}
	}
	if err := s.ws.sync(ctx); err != nil {
		return err
	}
	work, err := s.ws.checkout(ctx, o.issue.Number, base)
	if err != nil {
		return err
	}
	brief, err := s.implementBrief(ctx, o, act.fix)
	if err != nil {
		return err
	}
	return s.deliver(ctx, o, delivery{work: work, expected: expected, profile: profile, resume: resume, brief: brief})
}

// rebaseJob brings a PR onto its base without changing what it does, and
// checks the result before pushing it. A clean rebase is kindling's own step. A
// conflict goes to the resolver, a cheap model that resolves it mechanically;
// only one it cannot resolve goes to the implementer, as an attempt. A rebase
// that fails the checks gets one fix from the fixer, a lower-tier model; if
// that fails too, kindling pushes the rebase as it is, and the implementer
// fixes the failure CI reports, as any other.
//
// The mechanical roles keep the PR's commit message, because the change it
// describes is the same. Only a clean rebase that needed no fix keeps the
// review.
func (s *Kindling) rebaseJob(ctx context.Context, o observed, act action) error {
	n, from, base := o.issue.Number, o.pr.Head.SHA, "origin/"+s.defaultBranch
	if err := s.ws.sync(ctx); err != nil {
		return err
	}
	work, err := s.ws.checkout(ctx, n, from)
	if err != nil {
		return err
	}
	clean, err := s.ws.rebase(ctx, work, base)
	if err != nil {
		return err
	}
	var conflicted []string
	var brief string
	var files map[string]string
	var env sandbox.Env
	if !clean {
		patch, err := s.ws.diff(ctx, work, base)
		if err != nil {
			return err
		}
		if work, err = s.ws.checkout(ctx, n, base); err != nil {
			return err
		}
		// The resolver gets the base's environment: conflict markers can keep
		// the replayed tree's own declarations from loading.
		if env, _, err = s.loadEnv(ctx, n, work); err != nil {
			return err
		}
		if conflicted, err = s.ws.replay(ctx, work, from); err != nil {
			return err
		}
		if brief, err = s.conflictBrief(ctx, o, conflicted); err != nil {
			return err
		}
		files = map[string]string{"pr.patch": patch}
		if act.escalated {
			profile, _ := chooseAuthor(o.ledger, o.authorRole(), s.config().Roles[o.authorRole()].Profiles, s.canResume)
			return s.withSlot(ctx, n, func() error {
				return s.deliver(ctx, o, delivery{
					work: work, expected: from, profile: profile, brief: brief,
					conflicted: conflicted, files: files,
				})
			})
		}
	}

	// A conflicted tree is prepared only once it is resolved, because the
	// prepare command cannot parse a file that holds conflict markers.
	var unloadable string
	if clean {
		if env, unloadable, err = s.prepare(ctx, n, work); err != nil {
			return err
		}
	}
	// Once a model has run, every way out records it, so its spend counts.
	var recs []Attempt
	var rebased string
	record := func(err error) error {
		if ctx.Err() != nil {
			return err // shutting down; the next run starts from the store and GitHub
		}
		for _, r := range recs {
			if r.rewrote() {
				r.Head = ""
			}
			err = errors.Join(err, s.appendAttempt(ctx, n, r))
		}
		return err
	}

	if !clean {
		message, err := s.ws.git(ctx, work, nil, "log", "-1", "--format=%B", from)
		if err != nil {
			return err
		}
		var rec Attempt
		err = s.withSlot(ctx, n, func() (err error) {
			rec, _, err = s.mechanical(ctx, o, config.RoleResolver, from, env, work, brief, files, func() (bool, string, error) {
				markers, err := conflictMarkers(work, conflicted)
				if err != nil || len(markers) == 0 {
					return err == nil, "", err
				}
				return false, "Conflict markers remain at:\n\n" + strings.Join(markers, "\n"), nil
			})
			return err
		})
		if err == nil && rec.Outcome == outcomeDone {
			if rec.Head, err = s.ws.commit(ctx, work, message); err == nil && rec.Head == "" {
				rec.Outcome, rec.Detail = outcomeFailed, "resolved without changing any file"
			}
		}
		// A resolution that cannot be prepared is the resolver's failure, so it
		// is recorded and the conflict goes to the implementer.
		if err == nil && rec.Outcome == outcomeDone {
			var report string
			if env, report, err = s.prepare(ctx, n, work); err == nil && report != "" {
				err = errors.New(report)
			}
		}
		if err != nil {
			rec.Outcome, rec.Detail, rec.Head = outcomeFailed, err.Error(), ""
		}
		recs = append(recs, rec)
		// A resolution without a head sends the conflict to the implementer.
		if rec.Outcome != outcomeDone {
			return record(err)
		}
		rebased = rec.Head
	} else {
		rebased, err = s.ws.git(ctx, work, nil, "rev-parse", "HEAD")
		if err != nil {
			return record(err)
		}
	}

	// A shell that does not load fails the checks the way a failing check does:
	// the fixer repairs it in the base's shell.
	passed, report := false, unloadable
	if unloadable == "" {
		passed, report, err = s.checkWork(ctx, n, env, work, nil)
		if err != nil {
			return record(err)
		}
	}
	fixerWrote := false
	var followUps []draft
	if !passed {
		fixBrief, err := s.rebaseFixBrief(ctx, o, clean, report)
		if err != nil {
			return record(err)
		}
		before, err := s.ws.worktreeTree(ctx, work)
		if err != nil {
			return record(err)
		}
		var rec Attempt
		var fixerChanged bool
		err = s.withSlot(ctx, n, func() (err error) {
			rec, followUps, err = s.mechanical(ctx, o, config.RoleFixer, rebased, env, work, fixBrief, nil, func() (bool, string, error) {
				// Only changes between the model's start and end count as
				// its work. Either check can also change the worktree.
				after, err := s.ws.worktreeTree(ctx, work)
				if err != nil {
					return false, "", err
				}
				fixerChanged = before != after
				return s.checkReloaded(ctx, n, &env, work, nil)
			})
			return err
		})
		if err == nil && rec.Outcome != outcomeDone {
			err = s.ws.discard(ctx, work)
		}
		recs = append(recs, rec)
		if err != nil {
			return record(err)
		}
		fixerWrote = rec.Outcome == outcomeDone && fixerChanged
	}
	// What the fix commands or the fixer changed belongs to the PR's last
	// commit, whose message the merge takes.
	head, err := s.ws.amend(ctx, work)
	if err != nil {
		return record(err)
	}
	if clean {
		rebase := Attempt{Role: roleKindling, Outcome: outcomeRebased, Head: rebased, From: from, Started: time.Now()}
		if writer := o.ledger.writer(from); writer != nil {
			rebase.Profile = *writer
		}
		recs = append([]Attempt{rebase}, recs...)
	}
	final := 0
	if fixerWrote && head != rebased {
		final = len(recs) - 1
	} else {
		// Follow-ups belong to the fixer's change when it supplies the head.
		followUps = nil
	}
	recs[final].Head = head
	if err := s.pushDelivery(ctx, n, work, from, recs, final, followUps); err != nil {
		return err
	}
	// Record the rebase before carrying the review. A stop between the two
	// leaves the author known and the review can be redone.
	s.log.Info("rebased", "issue", n, "from", shortSHA(from), "to", shortSHA(head), "resolved", !clean, "checks_passed", passed)
	if !clean || head != rebased || o.review == nil || o.review.Head != from {
		return nil
	}
	r := *o.review
	r.Head = head
	r.Summary = fmt.Sprintf("Carried over from %s, which kindling rebased onto the base without conflicts.\n\n%s", shortSHA(from), r.Summary)
	return s.recordReview(ctx, n, o.pr.Number, r)
}

// mechanical runs a cheap role once on work and then check, and returns its
// ledger entry, with outcome done only when check passed. A question from it is
// never for the maintainer: it means the work needs the implementer.
func (s *Kindling) mechanical(ctx context.Context, o observed, role, from string, env sandbox.Env, work, brief string,
	files map[string]string, check func() (bool, string, error),
) (Attempt, []draft, error) {
	n := o.issue.Number
	profile := escalate(o.ledger, role, s.config().Roles[role].Profiles)
	rec := Attempt{Role: role, Profile: profile, From: from, EnvID: env.ID, Started: time.Now()}
	r := rounds{
		max: 1,
		attempt: func(rec *Attempt, turn agentTurn) (agentRun, error) {
			return s.runAgent(ctx, n, rec, env, work, turn, nil, files)
		},
		check: check,
	}
	// Only a fixer's follow-ups on an issue that is not a design are kept. They
	// join those in force, so a key in force may not be reused.
	keeps := role == config.RoleFixer && !o.design()
	if keeps {
		r.refusalRound = true
		r.validate = func(res implementerResult) (string, error) {
			return s.checkResultDrafts(ctx, n, role, res.Drafts, s.config().Limits.AuthorFollowUps, o.followUps)
		}
	}
	res, err := r.run(rec, brief, "")
	rec = res.record
	if rec.Outcome == outcomeBlocked {
		rec.Outcome = outcomeNotMechanical
	}
	if err != nil {
		rec.Outcome, rec.Detail = outcomeFailed, err.Error()
	}
	var drafts []draft
	if keeps && rec.Outcome == outcomeDone {
		drafts = res.result.Drafts
	}
	return rec, drafts, err
}

// loadEnv loads the development shell of work, and every load of a worktree's
// shell goes through it. A shell that does not load is a defect of the change
// in work, not a failure of the job: failing the job would repeat it at every
// resync, and the roles that can repair the declaration need a shell to start
// in. The environment is then the default branch's, and the report says why
// work's own does not load. Only a default branch whose shell does not load
// fails the job.
func (s *Kindling) loadEnv(ctx context.Context, n int, work string) (env sandbox.Env, report string, err error) {
	env, err = sandbox.LoadEnv(ctx, work)
	if err == nil || ctx.Err() != nil {
		return env, "", err
	}
	report = "The development shell no longer loads:\n\n" + err.Error()
	base, err := s.ws.checkoutBase(ctx, n, "origin/"+s.defaultBranch)
	if err != nil {
		return env, "", err
	}
	env, err = sandbox.LoadEnv(ctx, base)
	if err != nil {
		return env, "", fmt.Errorf("the default branch's development shell: %w", err)
	}
	return env, report, nil
}

// prepare loads the worktree's environment and runs the prepare command in it,
// with network, so the checks that follow can run without it. A non-empty
// report says why the worktree's shell does not load; the prepare command is
// then not run. No model may have run on a failure the caller returns as the
// job's: the issue then retries at the next resync.
func (s *Kindling) prepare(ctx context.Context, n int, work string) (env sandbox.Env, report string, err error) {
	env, report, err = s.loadEnv(ctx, n, work)
	if err != nil || report != "" || len(s.config().Commands.Prepare) == 0 {
		return env, report, err
	}
	ok, out, err := s.runCommand(ctx, n, "prepare", s.config().Commands.Prepare, env, work, true)
	if err == nil && !ok {
		err = fmt.Errorf("prepare failed: %s", lastLines(out, 3))
	}
	return env, "", err
}

// refresh loads the worktree's development shell and fetches what it declares.
// A non-empty report says why the worktree's own declarations do not work,
// which is for the agent to fix.
func (s *Kindling) refresh(ctx context.Context, n int, work string) (sandbox.Env, string, error) {
	env, report, err := s.loadEnv(ctx, n, work)
	if err != nil || report != "" || len(s.config().Commands.Refresh) == 0 {
		return env, report, err
	}
	_, report, err = s.runCommand(ctx, n, "refresh", s.config().Commands.Refresh, env, work, true)
	return env, report, err
}

// checkReloaded loads the shell work declares now, which a fixer may have
// repaired or broken, and checks work in it. env is left at the last shell that
// loaded.
func (s *Kindling) checkReloaded(ctx context.Context, n int, env *sandbox.Env, work string, conflicted []string) (bool, string, error) {
	next, report, err := s.loadEnv(ctx, n, work)
	if err != nil || report != "" {
		return false, report, err
	}
	*env = next
	return s.checkWork(ctx, n, next, work, conflicted)
}

// checkWork fails on any conflict marker left in conflicted, then runs the fix
// commands and the check on work.
func (s *Kindling) checkWork(ctx context.Context, n int, env sandbox.Env, work string, conflicted []string) (bool, string, error) {
	markers, err := conflictMarkers(work, conflicted)
	if err != nil {
		return false, "", err
	}
	if len(markers) > 0 {
		return false, "Conflict markers remain at:\n\n" + strings.Join(markers, "\n"), nil
	}
	for _, fix := range s.config().Commands.Fix {
		ok, report, err := s.runCommand(ctx, n, "fix", fix, env, work, false)
		if err != nil {
			return false, "", err
		}
		if !ok {
			s.log.Info("fix command failed; the check reports it", "issue", n, "command", strings.Join(fix, " "), "report", lastLines(report, 3))
		}
	}
	return s.runCommand(ctx, n, "check", s.config().Commands.Check, env, work, false)
}

// delivery is one author attempt on a prepared worktree.
type delivery struct {
	work     string // the worktree, already at the attempt's starting point
	expected string // the branch's commit the push must replace; "" when it must not exist
	profile  string
	resume   string
	brief    string
	// conflicted lists files that held conflict markers when the attempt
	// started; a marker left in one fails the checks.
	conflicted []string
	files      map[string]string // extra files for the launch folder
}

// deliver runs the issue's author with check-and-fix rounds and, if the checks
// pass, commits, pushes and opens or updates the pull request.
func (s *Kindling) deliver(ctx context.Context, o observed, d delivery) error {
	n := o.issue.Number
	started := time.Now()
	env, unloadable, err := s.loadEnv(ctx, n, d.work)
	if err != nil {
		return err
	}
	first := d.brief
	if unloadable != "" {
		// Conflict markers can keep a tree's declarations from loading; the
		// implementer is there to remove them.
		if len(d.conflicted) == 0 {
			first += "\n\n" + unloadable + "\n\nYour tools come from the default branch's shell until the declarations load."
		} else {
			s.log.Info("conflicted tree does not load; starting in the base's environment", "issue", n)
		}
	}
	if len(s.config().Commands.Prepare) > 0 && unloadable == "" {
		ok, report, err := s.runCommand(ctx, n, "prepare", s.config().Commands.Prepare, env, d.work, true)
		if err != nil {
			return err
		}
		// Conflict markers can break the prepare command; the implementer is
		// there to remove them, and the refresh command fetches afterwards.
		if !ok {
			if len(d.conflicted) == 0 {
				return s.appendAttempt(ctx, n, Attempt{
					Role: o.authorRole(), Profile: d.profile, Outcome: outcomeFailed,
					Detail: "prepare failed: " + lastLines(report, 3), EnvID: env.ID, Started: started,
				})
			}
			s.log.Info("prepare failed on the conflicted tree", "issue", n, "report", lastLines(report, 3))
		}
	}

	var fixerFailure string
	baseline := o.ledger.sessionBaseline(d.resume)
	p, _ := s.config().Profile(d.profile)
	r := rounds{
		max: s.config().Limits.Rounds,
		attempt: func(rec *Attempt, turn agentTurn) (agentRun, error) {
			run, err := s.runAgent(ctx, n, rec, env, d.work, turn, baseline, d.files)
			baseline = run.sessionUsage
			return run, err
		},
		check: func() (bool, string, error) {
			// The turn may have declared a tool or a dependency: the checks,
			// and the next turn, get the environment the worktree now declares.
			next, report, err := s.refresh(ctx, n, d.work)
			if err != nil || report != "" {
				return false, report, err
			}
			env = next
			// A change outside the role's paths is a judgment error, so it goes
			// back to the author like any other failed round.
			if report, err := s.outsidePaths(ctx, d.work, o.authorRole()); err != nil || report != "" {
				return false, report, err
			}
			passed, report, err := s.checkWork(ctx, n, env, d.work, d.conflicted)
			if passed || err != nil || !o.design() {
				return passed, report, err
			}
			// A design's failed check is mechanical, such as a broken link, so
			// the fixer gets it once; the designer never does.
			brief, err := s.checkFixBrief(ctx, o, report)
			if err != nil {
				return false, "", err
			}
			rec, _, err := s.mechanical(ctx, o, config.RoleFixer, "", env, d.work, brief, nil, func() (bool, string, error) {
				if report, err := s.outsidePaths(ctx, d.work, o.authorRole()); err != nil || report != "" {
					return false, report, err
				}
				return s.checkWork(ctx, n, env, d.work, d.conflicted)
			})
			// The embedded fixer has finished even if the designer is interrupted later.
			if err == nil || ctx.Err() == nil {
				err = errors.Join(err, s.appendAttempt(ctx, n, rec))
			}
			if err == nil && rec.Outcome != outcomeDone {
				fixerFailure = fmt.Sprintf("the fixer could not make the checks pass: %s", lastLines(rec.Detail, 3))
			}
			return rec.Outcome == outcomeDone, report, err
		},
		giveUp:    func() string { return fixerFailure },
		canResume: s.harnesses[p.Harness].Capabilities().Resume,
	}
	limit := s.config().Limits.AuthorFollowUps
	if o.design() {
		limit = s.config().Limits.FiledDrafts
	}
	r.validate = func(res implementerResult) (string, error) {
		return s.checkResultDrafts(ctx, n, o.authorRole(), res.Drafts, limit, nil)
	}
	res, err := r.run(Attempt{
		Role: o.authorRole(), Profile: d.profile, EnvID: env.ID, Started: started, PlanStarted: o.planScope(),
	}, first, d.resume)
	rec := res.record
	// Once a model has run, every way out records the attempt, so its spend
	// counts and the attempt limit holds even when kindling's own step fails.
	record := func(err error) error {
		if ctx.Err() != nil {
			return err
		}
		if err != nil {
			rec.Outcome, rec.Detail = outcomeFailed, err.Error()
		}
		return errors.Join(err, s.appendAttempt(ctx, n, rec))
	}
	if err != nil {
		return record(err)
	}
	if rec.Outcome != outcomeDone {
		s.writeHandback(n, res)
		return record(nil)
	}

	msg, err := commitMessage(ctx, res.result.CommitSubject, res.result.CommitBody, n)
	if err != nil {
		return record(err)
	}
	head, err := s.ws.commit(ctx, d.work, msg)
	if err != nil {
		return record(err)
	}
	kept := o.applyingPlan() && o.pr != nil
	if head == "" {
		if !kept || res.result.Status != "done" {
			rec.Outcome, rec.Detail = outcomeNoChanges, "reported done without changing any file"
			return record(nil)
		}
		head, rec.Unchanged = d.expected, true
	}
	if kept {
		rec.KeptPRSummary = &res.result.Summary
	}
	// The ledger records delivery before opening or updating the PR, so
	// reconcile can finish that write without running the author again.
	rec.Head = head
	if err := s.pushDelivery(ctx, n, d.work, d.expected, []Attempt{rec}, 0, res.result.Drafts); err != nil {
		return err
	}
	if kept {
		return s.ensurePR(ctx, o, res.result.Summary, head)
	}
	return s.ensurePR(ctx, o, res.result.Summary, "")
}

// pushDelivery records the checked batch before its leased push. A repeat
// settles the original row from GitHub's exact branch or PR head. An unchanged
// kept PR only needs the durable plan application before its PR edit.
func (s *Kindling) pushDelivery(ctx context.Context, n int, work, expected string, batch []Attempt, final int, drafts []draft) error {
	a := batch[final]
	if err := s.store.edit(n, func(d *issueDocument) {
		if a.Role == config.RoleDesigner || len(drafts) > 0 {
			d.addAttemptDrafts(n, a, drafts)
		}
		// Once staged, push recovery owns these records, including on restart.
		for _, rec := range batch {
			d.removeRunning(rec.Started)
		}
		start := len(d.Ledger.Attempts)
		d.Ledger.Attempts = append(d.Ledger.Attempts, batch...)
		if a.Unchanged {
			d.showLedger(n)
			return
		}
		d.Push = &pendingPush{Start: start, End: start + len(batch), Attempt: start + final, Outcome: a.Outcome}
		d.Ledger.Attempts[d.Push.Attempt].Outcome = outcomePushing
	}); err != nil {
		return err
	}
	if !a.Unchanged {
		if err := s.ws.push(ctx, work, branchName(n), expected, a.Head); err != nil {
			return err
		}
		if err := s.settlePush(n, true); err != nil {
			return err
		}
	}
	return s.publishPending(ctx, n)
}

func (s *Kindling) settlePush(n int, landed bool) error {
	return s.store.edit(n, func(d *issueDocument) {
		p := d.Push
		if p == nil {
			return
		}
		if landed {
			d.Ledger.Attempts[p.Attempt].Outcome = p.Outcome
		} else {
			for i := p.Start; i < p.End; i++ {
				a := &d.Ledger.Attempts[i]
				switch {
				case i == p.Attempt:
					a.Outcome, a.Detail = outcomeFailed, "attempted head was not observed on the branch or pull request"
				case a.rewrote():
					// Intermediate heads in a missed push never became rewrite edges.
					a.Head = ""
				}
			}
		}
		d.Push = nil
		d.showLedger(n)
	})
}

// reviewJob reviews the pull request head and posts the verdict.
func (s *Kindling) reviewJob(ctx context.Context, o observed, profile string) error {
	n, head := o.issue.Number, o.pr.Head.SHA
	started := time.Now()

	work, env, diff, err := s.readOnlyCheckout(ctx, n, head)
	if err != nil {
		return err
	}
	files := map[string]string{"diff.patch": diff}
	haveChanges := false
	var added map[string]map[int]bool
	if o.review != nil {
		changes, err := s.ws.changesSince(ctx, work, o.review.Head)
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			s.log.Warn("read the changes since the earlier review; demoting nothing", "issue", n, "from", o.review.Head, "err", err)
		} else {
			files["changes.patch"] = changes
			haveChanges = true
			added = addedLines(changes)
		}
	}
	brief, err := s.reviewBrief(ctx, o, haveChanges)
	if err != nil {
		return err
	}
	rec := Attempt{
		Role: o.reviewRole(), Profile: profile, Head: head, EnvID: env.ID, Started: started,
		PlanStarted: o.planScope(),
	}
	run, err := s.runAgent(ctx, n, &rec, env, work, agentTurn{text: brief}, nil, files)
	if err != nil {
		return err
	}

	var result reviewerResult
	// read takes the run's result into rec and returns what makes it unusable.
	read := func(run agentRun) ([]string, error) {
		if run.outcome != "" {
			rec.Outcome, rec.Detail = run.outcome, run.detail
			return nil, nil
		}
		result = reviewerResult{}
		if err := json.Unmarshal(run.result, &result); err != nil {
			rec.Outcome, rec.Detail = outcomeFailed, "result does not match the schema: "+err.Error()
			return nil, nil
		}
		rec.Outcome = result.Verdict
		return s.reviewRefusals(ctx, o, result.Findings)
	}
	problems, err := read(run)
	if err != nil {
		return err
	}
	if len(problems) > 0 && (run.session == "" || !s.canResume(profile)) {
		rec.Outcome, rec.Detail = outcomeFailed, "result refused, and the session cannot be resumed to repair it: "+strings.Join(problems, "; ")
	} else if len(problems) > 0 {
		// One repair turn in the same session, priced against the first run's usage.
		fix := repairBrief(problems)
		turn := agentTurn{
			text: fix, resume: run.session,
			freshBrief: brief + "\n\n## Review to repair\n\n" + string(run.result) + "\n\n" + fix,
		}
		repair, err := s.runAgent(ctx, n, &rec, env, work, turn, run.sessionUsage, files)
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			rec.Outcome, rec.Detail = outcomeFailed, err.Error()
			return errors.Join(err, s.appendAttempt(ctx, n, rec))
		}
		if problems, err = read(repair); err != nil {
			return err
		} else if len(problems) > 0 {
			rec.Outcome, rec.Detail = outcomeFailed, "result refused again after the repair turn: "+strings.Join(problems, "; ")
		}
	}
	if rec.Outcome != outcomeApprove && rec.Outcome != outcomeChanges && rec.Outcome != outcomeDesign {
		return s.appendAttempt(ctx, n, rec)
	}

	// A later round only shrinks: blocking findings outside the lines added since
	// the earlier review, and carrying none of its findings, become nits.
	review := settle(result, o.review, added)
	review.Head, review.Profile, review.PlanStarted = head, profile, o.planScope()
	review.Risky = rec.Role == config.RoleRiskyReviewer
	rec.Outcome = review.Verdict

	// The ledger is written first: a crash before the review is recorded costs a
	// repeated review, never an unrecorded spend.
	if err := s.appendAttempt(ctx, n, rec); err != nil {
		return err
	}
	return s.recordReview(ctx, n, o.pr.Number, review)
}

// planJob asks the planner for an initial or replacement plan. The ledger
// records the attempt before the plan itself. A stop between those records
// costs a repeated plan, and a missing display is retried from its record.
func (s *Kindling) planJob(ctx context.Context, o observed) error {
	n := o.issue.Number
	profile := escalate(o.ledger, config.RolePlanner, s.config().Roles[config.RolePlanner].Profiles)
	started := time.Now()
	work, env, _, err := s.readOnlyCheckout(ctx, n, "origin/"+s.defaultBranch)
	if err != nil {
		return err
	}
	brief, err := s.planBrief(ctx, o)
	if err != nil {
		return err
	}
	rec := Attempt{Role: config.RolePlanner, Profile: profile, EnvID: env.ID, Started: started}
	run, err := s.runAgent(ctx, n, &rec, env, work, agentTurn{text: brief}, nil, nil)
	if err != nil {
		return err
	}

	rec.Outcome, rec.Detail = run.outcome, run.detail
	var result plannerResult
	if run.outcome == "" {
		switch err := json.Unmarshal(run.result, &result); {
		case err != nil:
			rec.Outcome, rec.Detail = outcomeFailed, "result does not match the schema: "+err.Error()
		case result.Status == "blocked":
			rec.Outcome, rec.Detail = outcomeBlocked, result.Question
		case strings.TrimSpace(result.Plan) == "":
			rec.Outcome, rec.Detail = outcomeFailed, "returned an empty plan"
		default:
			rec.Outcome = outcomePlanned
		}
	}
	if err := s.appendAttempt(ctx, n, rec); err != nil {
		return err
	}
	if rec.Outcome != outcomePlanned {
		return nil
	}
	plan := Plan{Started: started, Profile: profile, Text: result.Plan, Risk: result.Risk}
	return s.recordDisplay(ctx, n, func(d *issueDocument) {
		addRecord(&d.Plans, plan, n, keyMarker(kindPlan, timeKey(started)), renderPlan(plan))
	})
}

// recheckJob asks a cheap model whether the review of a head still holds for
// the head a mechanical rebase made from it, by comparing the change as
// reviewed with the change now. A review that holds is carried over;
// otherwise the ledger records why and the head gets a full review. The ledger
// is written first, so an interrupted recording can cost a repeated recheck.
func (s *Kindling) recheckJob(ctx context.Context, o observed, profile string) error {
	n, head, reviewed := o.issue.Number, o.pr.Head.SHA, o.review.Head
	started := time.Now()
	work, env, current, err := s.readOnlyCheckout(ctx, n, head)
	if err != nil {
		return err
	}
	rec := Attempt{Role: config.RoleRechecker, Profile: profile, Head: head, EnvID: env.ID, Started: started, PlanStarted: o.planScope()}
	before, err := s.ws.git(ctx, work, nil, "diff", "origin/"+s.defaultBranch+"..."+reviewed)
	if err != nil {
		// Without the reviewed change there is nothing to compare: review in full.
		rec.Outcome, rec.Detail = outcomeFailed, "reviewed head unavailable: "+err.Error()
		return s.appendAttempt(ctx, n, rec)
	}
	changes, err := s.ws.interdiff(ctx, work, "origin/"+s.defaultBranch, reviewed, head)
	if err != nil {
		return err
	}
	var result recheckerResult
	if changes == "" {
		// Nothing differs between the reviewed change and the rebased one, so
		// there is nothing for a model to judge. A repeat after an interrupted
		// recording appends another identical entry, as a repeated model run does.
		result.Summary = "No model was asked: the interdiff was empty."
		rec.Outcome, rec.Detail = outcomeHolds, result.Summary
	} else {
		brief, err := s.recheckBrief(ctx, o)
		if err != nil {
			return err
		}
		files := map[string]string{"reviewed.patch": before, "current.patch": current, "interdiff.patch": changes}
		run, err := s.runAgent(ctx, n, &rec, env, work, agentTurn{text: brief}, nil, files)
		if err != nil {
			return err
		}

		rec.Outcome, rec.Detail = run.outcome, run.detail
		if run.outcome == "" {
			if err := json.Unmarshal(run.result, &result); err != nil {
				rec.Outcome, rec.Detail = outcomeFailed, "result does not match the schema: "+err.Error()
			} else {
				rec.Outcome, rec.Detail = result.Verdict, result.Summary
			}
		}
	}
	if err := s.appendAttempt(ctx, n, rec); err != nil {
		return err
	}
	if rec.Outcome != outcomeHolds {
		return nil
	}
	finding := fmt.Sprintf("`%s` found that kindling's rebase onto the base kept the change.", profile)
	if changes == "" {
		finding = "The interdiff was empty, so kindling's rebase onto the base kept the change."
	}
	r := *o.review
	r.Head = head
	r.Summary = fmt.Sprintf("Carried over from %s: %s %s\n\n%s", shortSHA(reviewed), finding, result.Summary, r.Summary)
	return s.recordReview(ctx, n, o.pr.Number, r)
}

// readOnlyCheckout prepares a worktree at head for an agent that only reads
// it, with the change against the default branch.
func (s *Kindling) readOnlyCheckout(ctx context.Context, n int, head string) (work string, env sandbox.Env, diff string, err error) {
	if err = s.ws.sync(ctx); err != nil {
		return
	}
	if work, err = s.ws.checkout(ctx, n, head); err != nil {
		return
	}
	if diff, err = s.ws.diff(ctx, work, "origin/"+s.defaultBranch); err != nil {
		return
	}
	// A head whose shell does not load is judged in the base's: the diff shows why.
	env, _, err = s.loadEnv(ctx, n, work)
	return
}

// family returns the model family of a configured profile.
func (s *Kindling) family(profile string) string {
	_, m := s.config().Profile(profile)
	return m.Family
}

// deliveryPRBody is the body of kindling's pull request for issue n. The
// trailer names the issue without closing it, since kindling closes it once the
// drafts the change leaves are filed. phase.go compares an observed body with
// this text, so both must use it.
func deliveryPRBody(n int, summary string) string {
	return fmt.Sprintf("%s\n\n_Opened by kindling. The ledger of attempts is on the issue. Kindling closes #%d after the merge, once the issues this change drafts are filed._\n\n%s\n", neutralise(summary), n, issueTrailer(n))
}

// ensurePR opens the branch's pull request as a draft, or updates the open one.
// It looks the pull request up by branch first, so a repeat finds it. When
// applying a plan to a kept PR, the checked head and PR number must still
// match. Its body is observed again before a future reconcile can review or
// merge the checked head.
func (s *Kindling) ensurePR(ctx context.Context, o observed, summary, keptHead string) error {
	n, title := o.issue.Number, o.issue.Title
	body := deliveryPRBody(n, summary)
	pr, err := s.gh.PRForBranch(ctx, branchName(n))
	if err != nil {
		return err
	}
	if keptHead != "" {
		if pr == nil || pr.State != "open" || pr.Number != o.pr.Number || pr.Head.SHA != keptHead {
			return fmt.Errorf("PR #%d is not open at the checked replacement head %s", o.pr.Number, shortSHA(keptHead))
		}
		if strings.TrimSpace(pr.Body) == strings.TrimSpace(body) {
			return nil
		}
	}
	if pr != nil && pr.State == "open" {
		return s.gh.EditPR(ctx, pr.Number, title, body)
	}
	_, err = s.gh.CreatePR(ctx, branchName(n), s.defaultBranch, title, body, true)
	return err
}

func (s *Kindling) canResume(profile string) bool {
	p, _ := s.config().Profile(profile)
	return s.harnesses[p.Harness].Capabilities().Resume
}

// writeHandback keeps what a failed attempt learned for the next one. It lives
// on this machine only: losing it costs the next attempt context, not work.
func (s *Kindling) writeHandback(n int, res roundsResult) {
	text := fmt.Sprintf("The previous attempt ended %s after %d rounds: %s\n", res.record.Outcome, res.record.Rounds, res.record.Detail)
	if res.result.Summary != "" {
		text += "\nIts summary: " + res.result.Summary + "\n"
	}
	if res.report != "" {
		text += "\nIts last check report:\n\n" + res.report + "\n"
	}
	if err := os.WriteFile(filepath.Join(s.ws.issueDir(n), "handback.md"), []byte(text), 0o644); err != nil {
		s.log.Warn("write hand-back", "issue", n, "err", err)
	}
}

func branchName(n int) string { return fmt.Sprintf("kindling/issue-%d", n) }

// branchIssue is the inverse of branchName.
func branchIssue(branch string) (int, bool) {
	var n int
	if _, err := fmt.Sscanf(branch, "kindling/issue-%d", &n); err != nil || branchName(n) != branch {
		return 0, false
	}
	return n, true
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	out := strings.Join(lines, "\n")
	if len(out) > 4000 {
		out = "…" + out[len(out)-4000:]
	}
	return out
}

// outsidePaths fails a change that touches a path outside the patterns of
// role's configuration, with a report naming the paths. It runs where the
// commit is made, before the checks, so the agent cannot skip it.
func (s *Kindling) outsidePaths(ctx context.Context, work, role string) (string, error) {
	paths, err := s.ws.outside(ctx, work, s.config().Roles[role].Paths)
	if err != nil || len(paths) == 0 {
		return "", err
	}
	return fmt.Sprintf("The %s may change only files matching %s. Your change also touches:\n\n- %s\n\nRevert those paths.",
		role, strings.Join(s.config().Roles[role].Paths, ", "), strings.Join(paths, "\n- ")), nil
}

// fixChecksJob has the fixer make a design head that fails CI pass again, and
// pushes the result as the head's replacement. A repeat after a lost push finds
// the branch moved and fails the lease; the ledger then lacks the fixer's
// attempt, which only costs the attempt limit one spare.
func (s *Kindling) fixChecksJob(ctx context.Context, o observed, act action) error {
	n, head := o.issue.Number, act.fix.head
	if err := s.ws.sync(ctx); err != nil {
		return err
	}
	work, err := s.ws.checkout(ctx, n, head)
	if err != nil {
		return err
	}
	env, unloadable, err := s.prepare(ctx, n, work)
	if err != nil {
		return err
	}
	var failures strings.Builder
	for _, job := range act.fix.ci {
		fmt.Fprintf(&failures, "### %s: %s\n\n%s\n\n", job.Name, job.Conclusion, s.ciExcerpt(ctx, job.ID))
	}
	if unloadable != "" {
		failures.WriteString(unloadable + "\n\n")
	}
	brief, err := s.checkFixBrief(ctx, o, failures.String())
	if err != nil {
		return err
	}
	rec, drafts, err := s.mechanical(ctx, o, config.RoleFixer, head, env, work, brief, nil, func() (bool, string, error) {
		if report, err := s.outsidePaths(ctx, work, o.authorRole()); err != nil || report != "" {
			return false, report, err
		}
		return s.checkReloaded(ctx, n, &env, work, nil)
	})
	if err == nil && rec.Outcome == outcomeDone {
		// The fix belongs to the head's commit, whose message the merge takes.
		var fixed string
		if fixed, err = s.ws.amend(ctx, work); err == nil && fixed == head {
			rec.Outcome, rec.Detail = outcomeNoChanges, "reported done without changing any file"
		} else if err == nil {
			rec.Head = fixed
			return s.pushDelivery(ctx, n, work, head, []Attempt{rec}, 0, drafts)
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		rec.Outcome, rec.Detail = outcomeFailed, err.Error()
	}
	return errors.Join(err, s.appendAttempt(ctx, n, rec))
}

// draftItem is draftItemSchema with the kinds a draft may have. A finding's
// draft also allows the empty kind, because every property of a result is
// required, so a finding that files nothing returns an empty draft.
func draftItem(kinds string) string {
	return strings.ReplaceAll(draftItemSchema, "KINDS", kinds)
}

// reviewRefusals lists what makes a reviewer's findings unusable: the grounds
// and carries refusals lists, and a follow-up draft that cannot be filed or
// reuses the key of an author's follow-up in force. The drafts are checked
// alone and in order, as they are filed.
func (s *Kindling) reviewRefusals(ctx context.Context, o observed, findings []Finding) ([]string, error) {
	limit := s.config().Limits.ReviewFollowUps
	problems := refusals(findings, o.review, limit)
	drafts := followUpDrafts(findings)
	if len(drafts) == 0 || len(drafts) > limit {
		return problems, nil
	}
	if _, err := s.checkDrafts(ctx, o.issue.Number, drafts); err != nil {
		var r refusal
		if !errors.As(err, &r) {
			return nil, err
		}
		problems = append(problems, "follow-up drafts cannot be filed: "+r.Error())
	}
	if key, ok := reusedKey(drafts, o.followUps); ok {
		problems = append(problems, fmt.Sprintf("follow-up draft %q reuses the key of an author's follow-up in force; do not repeat it", key))
	}
	return problems, nil
}
