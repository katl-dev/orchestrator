package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/sandbox"
)

// Result schemas. Every property is required and no other is allowed, which is
// what the strictest structured-output mode among the harnesses demands.
var (
	implementerSchema = json.RawMessage(`{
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
	reviewerSchema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["verdict", "summary", "findings"],
  "properties": {
    "verdict": {"type": "string", "enum": ["approve", "changes"]},
    "summary": {"type": "string"},
    "findings": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["path", "line", "severity", "body"],
        "properties": {
          "path": {"type": "string"},
          "line": {"type": "integer"},
          "severity": {"type": "string", "enum": ["blocking", "nit"]},
          "body": {"type": "string"}
        }
      }
    }
  }
}`)
)

type implementerResult struct {
	Status        string `json:"status"`
	Summary       string `json:"summary"`
	CommitSubject string `json:"commit_subject"`
	CommitBody    string `json:"commit_body"`
	Question      string `json:"question"`
}

type reviewerResult struct {
	Verdict  string    `json:"verdict"`
	Summary  string    `json:"summary"`
	Findings []Finding `json:"findings"`
}

// agentRun is one harness process, already classified.
type agentRun struct {
	outcome string // "" when it ended with a valid result, else failed or timeout
	detail  string
	session string
	result  json.RawMessage
	usage   []agent.Usage // cumulative for the session
	cost    float64       // of this run alone
	other   []string      // models used besides the profile's
}

// runAgent runs one harness process in a sandbox and waits for it. baseline is
// the session's cumulative usage before this run, so a resumed run is priced
// for its own tokens only.
func (s *Kindling) runAgent(ctx context.Context, n int, role, profile string, env sandbox.Env, work string,
	brief, resume string, baseline []agent.Usage, files map[string]string,
) (agentRun, error) {
	p, model := s.cfg.Profile(profile)
	h := s.harnesses[p.Harness]
	id := fmt.Sprintf("%s-%s", role, time.Now().UTC().Format("20060102T150405.000"))
	reports := filepath.Join(s.ws.issueDir(n), "reports")
	launch := filepath.Join(s.ws.issueDir(n), "launch", id)
	if err := os.MkdirAll(launch, 0o755); err != nil {
		return agentRun{}, err
	}
	if err := os.MkdirAll(reports, 0o755); err != nil {
		return agentRun{}, err
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(launch, name), []byte(content), 0o644); err != nil {
			return agentRun{}, err
		}
	}

	schema := implementerSchema
	if role == config.RoleReviewer {
		schema = reviewerSchema
	}
	l, err := h.Prepare(agent.Spec{
		Profile: p, ModelID: model.ID,
		Instructions: s.cfg.Instructions[role], Brief: brief,
		ResultSchema: schema, Resume: resume, LaunchHostDir: launch,
	})
	if err != nil {
		return agentRun{}, err
	}
	box := s.box(env, work, role == config.RoleImplementer, l.Needs.Network)
	box.Launch = launch
	box.Mounts = append(box.Mounts, l.Needs.Mounts...)
	box.ExtraEnv = append(box.ExtraEnv, l.Env...)

	runCtx, cancel := context.WithTimeout(ctx, s.cfg.Limits.AttemptTimeout.Duration)
	defer cancel()
	cmd, err := box.Command(runCtx, l.Argv)
	if err != nil {
		return agentRun{}, err
	}
	streamPath := filepath.Join(reports, id+".jsonl")
	stream, err := os.Create(streamPath)
	if err != nil {
		return agentRun{}, err
	}
	defer func() { _ = stream.Close() }()
	var stderr bytes.Buffer
	cmd.Stdin = bytes.NewReader(l.Stdin)
	cmd.Stdout = stream
	cmd.Stderr = &stderr
	s.log.Info("attempt started", "issue", n, "role", role, "profile", profile, "resume", resume, "stream", streamPath)
	runErr := cmd.Run()
	_ = os.WriteFile(filepath.Join(reports, id+".stderr"), stderr.Bytes(), 0o644)

	run := agentRun{}
	var ended, failed bool
	var message string
	if _, err := stream.Seek(0, 0); err != nil {
		return agentRun{}, err
	}
	if err := h.Decode(stream, func(e agent.Event) error {
		switch e.Kind {
		case agent.EventSession:
			run.session = e.Session
		case agent.EventUsage:
			if e.Usage.Model == "" {
				e.Usage.Model = model.ID
			}
			run.usage = append(run.usage, e.Usage)
		case agent.EventResult:
			run.result = e.Result
		case agent.EventEnd:
			ended, failed, message = true, e.Failed, e.Message
		}
		return nil
	}); err != nil {
		return agentRun{}, err
	}
	run.cost, run.other = s.price(run.usage, baseline, model.ID)

	switch {
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		run.outcome, run.detail = outcomeTimeout, "runtime limit "+s.cfg.Limits.AttemptTimeout.String()
	case ctx.Err() != nil:
		return run, ctx.Err()
	case !ended || failed || run.result == nil:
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
func (s *Kindling) price(usage, baseline []agent.Usage, profileModel string) (float64, []string) {
	var cost float64
	var other []string
	for _, u := range usage {
		for _, b := range baseline {
			if b.Model == u.Model {
				u = u.Sub(b)
			}
		}
		if u.Model != profileModel {
			other = append(other, u.Model)
		}
		price, ok := s.cfg.Price(u.Model)
		if !ok {
			price, _ = s.cfg.Price(profileModel)
			s.log.Warn("no price for model; priced as the profile's", "model", u.Model, "profile_model", profileModel)
		}
		cost += price.Cost(u)
	}
	return cost, other
}

// box returns the sandbox shared by every command on a work item: the commit's
// environment, the worktree and the Go caches.
func (s *Kindling) box(env sandbox.Env, work string, write, network bool) sandbox.Box {
	cache := filepath.Join(s.cfg.StateDir, "cache")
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
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Limits.AttemptTimeout.Duration)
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

// rounds is the inner loop of one implementer attempt: the agent works, the
// kindling runs the checks, and a failure goes back to the same session.
type rounds struct {
	max       int
	attempt   func(brief, resume string) (agentRun, error)
	check     func() (bool, string, error)
	canResume bool
}

type roundsResult struct {
	outcome string
	detail  string
	rounds  int
	run     agentRun // the last run
	result  implementerResult
	cost    float64
	report  string // the last failing check report
}

func (r rounds) run(brief, resume string) (roundsResult, error) {
	var res roundsResult
	var prevReport string
	firstBrief := brief
	for res.rounds = 1; ; res.rounds++ {
		run, err := r.attempt(brief, resume)
		if err != nil {
			return res, err
		}
		res.run = run
		res.cost += run.cost
		if run.outcome != "" {
			res.outcome, res.detail = run.outcome, run.detail
			return res, nil
		}
		if err := json.Unmarshal(run.result, &res.result); err != nil {
			res.outcome, res.detail = outcomeFailed, "result does not match the schema: "+err.Error()
			return res, nil
		}
		if res.result.Status == "blocked" {
			res.outcome, res.detail = outcomeBlocked, res.result.Question
			return res, nil
		}

		passed, report, err := r.check()
		if err != nil {
			return res, err
		}
		res.report = report
		switch {
		case passed:
			res.outcome = outcomeDone
			return res, nil
		case report == prevReport:
			res.outcome, res.detail = outcomeNoProgress, "the same check failure twice in a row"
			return res, nil
		case res.rounds >= r.max:
			res.outcome, res.detail = outcomeChecksFailed, fmt.Sprintf("checks still failing after %d rounds", res.rounds)
			return res, nil
		}
		prevReport = report
		fix := "The checks failed after your last turn.\n\n" + report + "\n\nFix the cause, then end your turn with the result again."
		if r.canResume && run.session != "" {
			brief, resume = fix, run.session
		} else {
			brief, resume = firstBrief+"\n\n## Previous round\n\n"+fix, ""
		}
	}
}

// implementJob implements the issue, or fixes what CI or the review reported on
// the PR head.
func (s *Kindling) implementJob(ctx context.Context, o observed, act action) error {
	profile, resume := chooseImplementer(o.ledger, s.cfg.Roles[config.RoleImplementer].Profiles, s.canResume)
	base, expected := "origin/"+s.defaultBranch, o.branchHead
	if act.fix != nil {
		base, expected = act.fix.head, act.fix.head
	} else {
		resume = "" // fresh work has nothing to continue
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

// rebaseJob brings a conflicting PR onto its base. A clean rebase is the
// kindling's own step and keeps the review, because the change is the same. A
// conflict goes to the implementer, whose result is a new change to review.
func (s *Kindling) rebaseJob(ctx context.Context, o observed) error {
	n, head, base := o.issue.Number, o.pr.Head.SHA, "origin/"+s.defaultBranch
	if err := s.ws.sync(ctx); err != nil {
		return err
	}
	work, err := s.ws.checkout(ctx, n, head)
	if err != nil {
		return err
	}
	clean, err := s.ws.rebase(ctx, work, base)
	if err != nil {
		return err
	}
	if clean {
		return s.finishCleanRebase(ctx, o, work)
	}

	patch, err := s.ws.diff(ctx, work, base)
	if err != nil {
		return err
	}
	if work, err = s.ws.checkout(ctx, n, base); err != nil {
		return err
	}
	conflicted, err := s.ws.replay(ctx, work, head)
	if err != nil {
		return err
	}
	brief, err := s.conflictBrief(ctx, o, conflicted)
	if err != nil {
		return err
	}
	profile, _ := chooseImplementer(o.ledger, s.cfg.Roles[config.RoleImplementer].Profiles, s.canResume)
	return s.deliver(ctx, o, delivery{
		work: work, expected: head, profile: profile, brief: brief,
		conflicted: conflicted, files: map[string]string{"pr.patch": patch},
	})
}

// finishCleanRebase pushes a rebase that needed no resolution. The ledger
// records it before the review moves, so a crash in between leaves a head
// whose author is still known and whose review is simply redone.
func (s *Kindling) finishCleanRebase(ctx context.Context, o observed, work string) error {
	n, from := o.issue.Number, o.pr.Head.SHA
	head, err := s.ws.git(ctx, work, nil, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if err := s.ws.push(ctx, work, branchName(n), from); err != nil {
		return err
	}
	if err := s.appendAttempt(ctx, n, Attempt{Role: "kindling", Outcome: outcomeRebased, Head: head, From: from, Started: time.Now()}); err != nil {
		return err
	}
	s.log.Info("rebased without conflicts", "issue", n, "from", shortSHA(from), "to", shortSHA(head))
	if o.review == nil || o.review.Head != from {
		return nil
	}
	r := *o.review
	r.Head = head
	r.Summary = fmt.Sprintf("Carried over from %s, which kindling rebased onto the base without conflicts.\n\n%s", shortSHA(from), r.Summary)
	body, err := renderReview(r)
	if err != nil {
		return err
	}
	return s.gh.UpsertComment(ctx, o.pr.Number, s.self, markerPrefix(kindReview), body)
}

// delivery is one implementer attempt on a prepared worktree.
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

// deliver runs the implementer with check-and-fix rounds and, if the checks
// pass, commits, pushes and opens or updates the pull request.
func (s *Kindling) deliver(ctx context.Context, o observed, d delivery) error {
	n := o.issue.Number
	started := time.Now()
	env, err := sandbox.LoadEnv(ctx, d.work)
	if err != nil {
		return err
	}
	if len(s.cfg.Commands.Prepare) > 0 {
		ok, report, err := s.runCommand(ctx, n, "prepare", s.cfg.Commands.Prepare, env, d.work, true)
		if err != nil {
			return err
		}
		if !ok {
			return s.appendAttempt(ctx, n, Attempt{
				Role: config.RoleImplementer, Profile: d.profile, Outcome: outcomeFailed,
				Detail: "prepare failed: " + lastLines(report, 3), EnvID: env.ID, Started: started,
			})
		}
	}

	baseline := o.ledger.sessionBaseline(d.resume)
	p, _ := s.cfg.Profile(d.profile)
	res, err := rounds{
		max: s.cfg.Limits.Rounds,
		attempt: func(brief, resume string) (agentRun, error) {
			run, err := s.runAgent(ctx, n, config.RoleImplementer, d.profile, env, d.work, brief, resume, baseline, d.files)
			baseline = run.usage
			return run, err
		},
		check: func() (bool, string, error) {
			markers, err := conflictMarkers(d.work, d.conflicted)
			if err != nil {
				return false, "", err
			}
			if len(markers) > 0 {
				return false, "Conflict markers remain at:\n\n" + strings.Join(markers, "\n"), nil
			}
			for _, fix := range s.cfg.Commands.Fix {
				ok, report, err := s.runCommand(ctx, n, "fix", fix, env, d.work, false)
				if err != nil {
					return false, "", err
				}
				if !ok {
					s.log.Info("fix command failed; the check reports it", "issue", n, "command", strings.Join(fix, " "), "report", lastLines(report, 3))
				}
			}
			return s.runCommand(ctx, n, "check", s.cfg.Commands.Check, env, d.work, false)
		},
		canResume: s.harnesses[p.Harness].Capabilities().Resume,
	}.run(d.brief, d.resume)

	rec := Attempt{
		Role: config.RoleImplementer, Profile: d.profile, Session: res.run.session,
		Outcome: res.outcome, Detail: res.detail, Rounds: res.rounds, EnvID: env.ID,
		Cost: res.cost, Started: started, SessionUsage: res.run.usage, OtherModels: res.run.other,
	}
	// Once a model has run, every way out records the attempt, so its spend
	// counts and the attempt limit holds even when kindling's own step fails.
	fail := func(err error) error {
		if ctx.Err() != nil {
			return err // shutting down; the next run starts over from GitHub
		}
		rec.Outcome, rec.Detail = outcomeFailed, err.Error()
		return errors.Join(err, s.appendAttempt(ctx, n, rec))
	}
	if err != nil {
		return fail(err)
	}
	if res.outcome != outcomeDone {
		s.writeHandback(n, res)
		return s.appendAttempt(ctx, n, rec)
	}

	msg, err := commitMessage(ctx, res.result.CommitSubject, res.result.CommitBody, n)
	if err != nil {
		return fail(err)
	}
	head, err := s.ws.commit(ctx, d.work, msg)
	if err != nil {
		return fail(err)
	}
	if head == "" {
		rec.Outcome, rec.Detail = outcomeNoChanges, "reported done without changing any file"
		return s.appendAttempt(ctx, n, rec)
	}
	if err := s.ws.push(ctx, d.work, branchName(n), d.expected); err != nil {
		return fail(err)
	}
	// The ledger names the pushed head before the pull request exists, so a
	// crash in between is resumed by actOpenPR instead of a new attempt.
	rec.Head = head
	if err := s.appendAttempt(ctx, n, rec); err != nil {
		return err
	}
	return s.ensurePR(ctx, o.issue, res.result.Summary)
}

// reviewJob reviews the pull request head and posts the verdict.
func (s *Kindling) reviewJob(ctx context.Context, o observed) error {
	n, head := o.issue.Number, o.pr.Head.SHA
	authorFamily := ""
	if a := o.ledger.author(head); a != nil {
		_, m := s.cfg.Profile(a.Profile)
		authorFamily = m.Family
	}
	profile := chooseReviewer(s.cfg.Roles[config.RoleReviewer].Profiles, authorFamily, func(p string) string {
		_, m := s.cfg.Profile(p)
		return m.Family
	})
	started := time.Now()

	if err := s.ws.sync(ctx); err != nil {
		return err
	}
	work, err := s.ws.checkout(ctx, n, head)
	if err != nil {
		return err
	}
	diff, err := s.ws.diff(ctx, work, "origin/"+s.defaultBranch)
	if err != nil {
		return err
	}
	env, err := sandbox.LoadEnv(ctx, work)
	if err != nil {
		return err
	}
	files := map[string]string{"diff.patch": diff}
	haveChanges := false
	if o.review != nil {
		changes, ok, err := s.ws.changesSince(ctx, work, o.review.Head)
		if err != nil {
			return err
		}
		if haveChanges = ok; ok {
			files["changes.patch"] = changes
		}
	}
	brief, err := s.reviewBrief(ctx, o, haveChanges)
	if err != nil {
		return err
	}
	run, err := s.runAgent(ctx, n, config.RoleReviewer, profile, env, work, brief, "", nil, files)
	if err != nil {
		return err
	}

	rec := Attempt{
		Role: config.RoleReviewer, Profile: profile, Session: run.session, Outcome: run.outcome, Detail: run.detail,
		Head: head, EnvID: env.ID, Cost: run.cost, Started: started, SessionUsage: run.usage, OtherModels: run.other,
	}
	var result reviewerResult
	if run.outcome == "" {
		if err := json.Unmarshal(run.result, &result); err != nil {
			rec.Outcome, rec.Detail = outcomeFailed, "result does not match the schema: "+err.Error()
		} else {
			rec.Outcome = result.Verdict
		}
	}
	if rec.Outcome != outcomeApprove && rec.Outcome != outcomeChanges {
		return s.appendAttempt(ctx, n, rec)
	}
	// The ledger is written first: a crash before the review comment costs a
	// repeated review, never an unrecorded spend.
	if err := s.appendAttempt(ctx, n, rec); err != nil {
		return err
	}
	body, err := renderReview(Review{Head: head, Verdict: result.Verdict, Summary: result.Summary, Findings: result.Findings, Profile: profile})
	if err != nil {
		return err
	}
	return s.gh.UpsertComment(ctx, o.pr.Number, s.self, markerPrefix(kindReview), body)
}

// ensurePR opens the branch's pull request as a draft, or updates the open one.
// It looks the pull request up by branch first, so a repeat finds it.
func (s *Kindling) ensurePR(ctx context.Context, issue github.Issue, summary string) error {
	title := issue.Title
	body := fmt.Sprintf("Closes #%d.\n\n%s\n\n_Opened by kindling. The ledger of attempts is on the issue._\n", issue.Number, neutralise(summary))
	pr, err := s.gh.PRForBranch(ctx, branchName(issue.Number))
	if err != nil {
		return err
	}
	if pr != nil && pr.State == "open" {
		return s.gh.EditPR(ctx, pr.Number, title, body)
	}
	_, err = s.gh.CreatePR(ctx, branchName(issue.Number), s.defaultBranch, title, body, true)
	return err
}

func (s *Kindling) canResume(profile string) bool {
	p, _ := s.cfg.Profile(profile)
	return s.harnesses[p.Harness].Capabilities().Resume
}

// writeHandback keeps what a failed attempt learned for the next one. It lives
// on this machine only: losing it costs the next attempt context, not work.
func (s *Kindling) writeHandback(n int, res roundsResult) {
	text := fmt.Sprintf("The previous attempt ended %s after %d rounds: %s\n", res.outcome, res.rounds, res.detail)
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
