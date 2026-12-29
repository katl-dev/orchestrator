package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/sandbox"
	"github.com/katl-dev/orchestrator/review/spread"
)

// rounds is the inner loop of one author attempt: the agent works, the
// kindling runs the checks, and a failure goes back to the same session.
type rounds struct {
	role     string
	reloads  int
	reload   func(tools []string) (report string, err error)
	handover func(*Attempt) (Need, bool, error)
	max      int
	attempt  func(*Attempt, agentTurn) (agentRun, error)
	// validate, when set, judges a done result before the checks run. A non-empty
	// report fails the round as a failed check would, and the checks do not run.
	validate     func(implementerResult, json.RawMessage) (string, error)
	check        func() (bool, string, error)
	decisionWork string // worktree to capture author locations before checks
	halt         func() error
	canResume    func(profile string) bool
	// giveUp, when set, is asked after a failed check; a non-empty answer ends
	// the attempt as checks_failed with it as the detail, so the agent is not
	// given the failure to fix.
	giveUp func() string
	// refusalRound grants one round beyond max for a refused result, so its
	// author can correct it and keep the work.
	refusalRound bool
	// decode, when set, reads the agent's result in place of json.Unmarshal. A
	// problem it returns refuses the result: the agent is asked for the whole
	// result again, and the checks do not run.
	decode func(json.RawMessage) (implementerResult, []string)
}

type roundProgress struct {
	PreviousReport     string                  `json:"previous_report,omitempty"`
	LastReload         string                  `json:"last_reload,omitempty"`
	UsedReloads        int                     `json:"used_reloads,omitempty"`
	RepairedLegacyNeed bool                    `json:"repaired_legacy_need,omitempty"`
	PreviousRefused    bool                    `json:"previous_refused,omitempty"`
	Max                int                     `json:"max"`
	RefusalRound       bool                    `json:"refusal_round,omitempty"`
	ReloadLimit        int                     `json:"reload_limit,omitempty"`
	ReloadedResult     *string                 `json:"reloaded_result,omitempty"`
	DecisionAccount    *spread.DecisionAccount `json:"decision_account,omitempty"`
}

type roundsResult struct {
	record Attempt
	result implementerResult
	raw    json.RawMessage
	report string // the last failing check report
}

func (r rounds) run(rec Attempt, brief, resume string) (res roundsResult, err error) {
	res = roundsResult{record: rec}
	canResume := func() bool { return r.canResume != nil && r.canResume(res.record.Profile) }
	defer func() {
		if err != nil || r.handover == nil {
			return
		}
		a := &res.record
		switch a.Outcome {
		case outcomeTimeout, outcomeNoProgress, outcomeChecksFailed:
			if canResume() && a.Session != "" {
				need, ok, haltErr := r.handover(a)
				if haltErr != nil {
					err = haltErr
					return
				}
				if ok {
					a.Need = &need
					return
				}
			}
			state := res.report
			if state == "" {
				state = "no check ran"
			}
			a.Need = &Need{
				Kind: needHandover, Built: true, Suggest: "retry",
				Summary: oneLine("ended "+a.Outcome+": "+a.Detail, 120),
				What:    a.Detail, Why: "Kindling built this handover because it obtained none from the session.",
				State: state,
			}
		}
	}()

	progress := roundProgress{Max: r.max, RefusalRound: r.refusalRound, ReloadLimit: r.reloads}
	turn := agentTurn{text: brief, resume: resume}
	if res.record.Rounds == 0 {
		res.record.Rounds = 1
		res.record.FixRounds = new(0)
	}
	for {
		checkpoint := new(progress)
		turn.progress = checkpoint
		run, err := r.attempt(&res.record, turn)
		if err != nil {
			return res, err
		}
		if run.progress != nil {
			checkpoint = run.progress
			progress = *checkpoint
			progress.ReloadedResult = nil
			progress.DecisionAccount = nil
		}
		if run.outcome != "" {
			res.record.Outcome, res.record.Detail = run.outcome, run.detail
			return res, nil
		}
		res.raw = run.result
		res.result = implementerResult{}
		var refusal []string
		// A template result gets one repair, whatever rounds remain. A second
		// refusal in a row ends the attempt, whichever stage refuses it.
		repairing := progress.PreviousRefused
		progress.PreviousRefused = false
		if r.decode != nil {
			res.result, refusal = r.decode(run.result)
		} else if err := json.Unmarshal(run.result, &res.result); err != nil {
			res.record.Outcome, res.record.Detail = outcomeFailed, "result does not match the schema: "+err.Error()
			return res, nil
		}
		session := run.session
		if session == "" {
			session = run.resume
		}
		nextTurn := func(text, heading string) agentTurn {
			fresh := brief + "\n\n## " + heading + "\n\n" + text
			if canResume() && session != "" {
				return agentTurn{text: text, resume: session, freshBrief: fresh + "\n\n## Previous result\n\n" + string(run.result)}
			}
			return agentTurn{text: fresh}
		}
		if len(refusal) == 0 && res.result.Status == outcomeStopped {
			refusal = validateNeed(r.role, res.result.Need)
			if len(refusal) > 0 && r.decode == nil {
				// For roles using the legacy result shape, need repair only resumes
				// an existing session and does not spend a round.
				if progress.RepairedLegacyNeed || !canResume() || session == "" {
					res.record.Outcome, res.record.Detail = outcomeFailed, "need refused: "+strings.Join(refusal, "; ")
					res.record.Refused = true
					return res, nil
				}
				progress.RepairedLegacyNeed = true
				turn = nextTurn(repairBrief(refusal, "result"), "Result to repair")
				continue
			}
		}
		if len(refusal) == 0 && res.result.Status == outcomeStopped {
			need := res.result.Need
			if need.Kind != needEnvironment {
				res.record.stop(need)
				return res, nil
			}
			if progress.UsedReloads >= progress.ReloadLimit || r.reload == nil {
				tools := strings.Join(need.Tools, ", ")
				res.record.stop(Need{
					Kind:    needPrerequisite,
					Summary: oneLine("tools still missing from the development shell: "+tools, 120),
					What:    tools + "\n\n" + progress.LastReload,
					Why:     "This attempt has no development shell reloads left.",
				})
				return res, nil
			}
			progress.UsedReloads++
			if checkpoint.ReloadedResult != nil {
				progress.LastReload = *checkpoint.ReloadedResult
			} else {
				progress.LastReload, err = r.reload(need.Tools)
				if err != nil {
					return res, err
				}
				checkpoint.ReloadedResult = new(progress.LastReload)
			}
			turn = nextTurn(progress.LastReload, "Development shell reload")
			continue
		}
		switch {
		case len(refusal) > 0:
		case res.result.Status == outcomeDone:
			// The checkpoint accompanies this result through a switch.
			// A replay must use the text from before validation and checks.
			if r.decisionWork != "" && checkpoint.DecisionAccount == nil {
				account := captureDecisionAccount(r.decisionWork, res.result.Decisions)
				checkpoint.DecisionAccount = &account
			}
		case res.result.Status == outcomeMet:
			if res.record.Role == config.RoleImplementer {
				res.record.Outcome = outcomeMet
			} else {
				res.record.Outcome, res.record.Detail = outcomeFailed, "unexpected result status met"
			}
			return res, nil
		default:
			res.record.Outcome, res.record.Detail = outcomeFailed, "unexpected author result status"
			return res, nil
		}

		var passed bool
		var report string
		refused := len(refusal) > 0
		if refused {
			report = repairBrief(refusal, "result")
		} else if r.validate != nil {
			if report, err = r.validate(res.result, res.raw); err != nil {
				return res, err
			}
			refused = report != ""
		}
		progress.PreviousRefused = refused
		if refused && progress.RefusalRound {
			progress.RefusalRound = false
			progress.Max++
		}
		if report == "" {
			if r.halt != nil {
				if err := r.halt(); err != nil {
					return res, err
				}
			}
			if passed, report, err = r.check(); err != nil {
				if errors.Is(err, errSwitching) && report != "" {
					res.report = report
				}
				return res, err
			}
		}
		res.report = report
		switch {
		case passed:
			res.record.DecisionAccount = checkpoint.DecisionAccount
			res.record.Outcome = outcomeDone
			return res, nil
		case r.giveUp != nil && r.giveUp() != "":
			res.record.Outcome, res.record.Detail = outcomeChecksFailed, r.giveUp()
			return res, nil
		case report == progress.PreviousReport:
			what := "check"
			if refused {
				what = "result validation"
			}
			res.record.Outcome, res.record.Detail = outcomeNoProgress, "the same "+what+" failure twice in a row"
			return res, nil
		case res.record.Rounds >= progress.Max || (r.decode != nil && refused && repairing):
			res.record.Outcome, res.record.Detail = outcomeChecksFailed, fmt.Sprintf("checks still failing after %d rounds", res.record.Rounds)
			if refused {
				res.record.Refused = true
				res.record.Detail = fmt.Sprintf("result validation refused the result after %d rounds: %s", res.record.Rounds, oneLine(report, 300))
			}
			return res, nil
		}
		progress.PreviousReport = report
		fix := "The checks failed after your last turn.\n\n" + report + "\n\nFix the cause, then end your turn with the result again."
		if refused {
			fix = report
		}
		turn = nextTurn(fix, "Previous round")

		res.record.Rounds++
		if !refused && res.record.FixRounds != nil {
			res.record.FixRounds = new(*res.record.FixRounds + 1)
		}
	}
}

// reloadEnvironment changes the shell for the next author turn without
// running any of the commands that prepare or check a delivery. The turn may
// have left uncommitted edits, so the shell loads the tree the next commit
// would contain.
func (s *Kindling) reloadEnvironment(ctx context.Context, j *job, work string, env *sandbox.Env, tools []string) (string, error) {
	next, report, err := s.loadEnv(ctx, j, work, true)
	if err != nil {
		return "", err
	}
	if report == "" {
		*env = next
	}
	var b strings.Builder
	b.WriteString("Development shell reload report:\n")
	for _, tool := range tools {
		status := "not on PATH"
		if report == "" && env.Has(tool) {
			status = "provided"
		}
		fmt.Fprintf(&b, "- %s: %s\n", tool, status)
	}
	if report != "" {
		b.WriteString("\n" + report)
	}
	return b.String(), nil
}

// prepare loads the worktree's environment and runs the prepare command in it,
// with network, so the checks that follow can run without it. A non-empty
// report says why the worktree's shell does not load; the prepare command is
// then not run. No model may have run on a failure the caller returns as the
// job's: the issue then retries at the next resync.
func (s *Kindling) prepare(ctx context.Context, j *job, work string) (env sandbox.Env, report string, err error) {
	env, report, err = s.loadEnv(ctx, j, work, false)
	if err != nil || report != "" || len(s.config().Commands.Prepare) == 0 {
		return env, report, err
	}
	ok, out, err := s.runCommand(ctx, j, "prepare", s.config().Commands.Prepare, env, work, true)
	if err == nil && !ok {
		err = fmt.Errorf("prepare failed: %s", lastLines(out, 3))
	}
	return env, "", err
}

// refresh selects and prepares the tree the next command will see. When a
// refresh changes the tree, repeat for the changed source before checking.
// Retain each usable shell as soon as it loads so a repair can use its tools
// even when dependency preparation fails.
func (s *Kindling) refresh(ctx context.Context, j *job, env *sandbox.Env, work string, force bool) (string, error) {
	reload, cancel := context.WithTimeout(ctx, s.config().Limits.AttemptTimeout.Duration)
	defer cancel()
	name, argv := "refresh", s.config().Commands.Refresh
	if len(argv) == 0 {
		name, argv = "prepare", s.config().Commands.Prepare
	}
	checkDeadline := func(report string, err error) (string, error) {
		if ctx.Err() == nil && errors.Is(reload.Err(), context.DeadlineExceeded) {
			return "Preparing the worktree's development shell exceeded the runtime limit.", nil
		}
		return report, err
	}
	for {
		next, report, err := s.loadEnv(reload, j, work, true)
		if err != nil || report != "" {
			return checkDeadline(report, err)
		}
		changed := env.Tree != next.Tree
		*env = next
		if len(argv) == 0 || (!force && !changed) {
			return "", nil
		}
		_, report, err = s.runCommand(reload, j, name, argv, next, work, true)
		if err != nil {
			return checkDeadline(report, err)
		}
		if report != "" {
			return report, nil
		}
		force = false
	}
}

// checkReloaded loads the shell work declares now, which a fixer may have
// repaired or broken, and checks work in it. env is left at the last shell that
// loaded.
func (s *Kindling) checkReloaded(ctx context.Context, j *job, env *sandbox.Env, work string, conflicted []string) (bool, string, error) {
	report, err := s.refresh(ctx, j, env, work, true)
	if err != nil || report != "" {
		return false, report, err
	}
	return s.checkWork(ctx, j, env, work, conflicted)
}

// checkWork fails on any conflict marker left in conflicted, then runs the fix
// commands and the check on work.
func (s *Kindling) checkWork(ctx context.Context, j *job, env *sandbox.Env, work string, conflicted []string) (bool, string, error) {
	markers, err := gitws.ConflictMarkers(work, conflicted)
	if err != nil {
		return false, "", err
	}
	if len(markers) > 0 {
		return false, "Conflict markers remain at:\n\n" + strings.Join(markers, "\n"), nil
	}
	for _, fix := range s.config().Commands.Fix {
		ok, report, err := s.runCommand(ctx, j, "fix", fix, *env, work, false)
		if err != nil {
			return false, "", err
		}
		if !ok {
			s.log.Info("fix command failed; the check reports it", "issue", j.issue, "command", strings.Join(fix, " "), "report", lastLines(report, 3))
		}
	}
	if report, err := s.refresh(ctx, j, env, work, false); err != nil || report != "" {
		return false, report, err
	}
	return s.runCommand(ctx, j, "check", s.config().Commands.Check, *env, work, false)
}

const handoverBrief = "Stop work here. Return stopped with a handover need. Record what you tried and how each approach failed, what you concluded, what works in the worktree and what command demonstrates it, and whether to retry, design or split. Make no further changes."
