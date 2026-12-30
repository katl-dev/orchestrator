package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// rounds is the inner loop of one author attempt: the agent works, the
// kindling runs the checks, and a failure goes back to the same session.
type rounds struct {
	role     string
	reloads  int
	reload   func(tools []string) (report string, err error)
	handover func(*issue.Attempt) (issue.Need, bool, error)
	max      int
	attempt  func(*issue.Attempt, agentTurn) (agentRun, error)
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

type roundsResult struct {
	record issue.Attempt
	result implementerResult
	raw    json.RawMessage
	report string // the last failing check report
}

func (r rounds) run(rec issue.Attempt, brief, resume string) (res roundsResult, err error) {
	res = roundsResult{record: rec}
	canResume := func() bool { return r.canResume != nil && r.canResume(res.record.Profile) }
	defer func() {
		if err != nil || r.handover == nil {
			return
		}
		a := &res.record
		switch a.Outcome {
		case issue.OutcomeTimeout, issue.OutcomeNoProgress, issue.OutcomeChecksFailed:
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
			a.Need = &issue.Need{
				Kind: issue.NeedHandover, Built: true, Suggest: "retry",
				Summary: issue.OneLine("ended "+a.Outcome+": "+a.Detail, 120),
				What:    a.Detail, Why: "Kindling built this handover because it obtained none from the session.",
				State: state,
			}
		}
	}()

	progress := issue.RoundProgress{Max: r.max, RefusalRound: r.refusalRound, ReloadLimit: r.reloads}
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
			res.record.Outcome, res.record.Detail = issue.OutcomeFailed, "result does not match the schema: "+err.Error()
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
		if len(refusal) == 0 && res.result.Status == issue.OutcomeStopped {
			refusal = validateNeed(r.role, res.result.Need)
			if len(refusal) > 0 && r.decode == nil {
				// For roles using the legacy result shape, need repair only resumes
				// an existing session and does not spend a round.
				if progress.RepairedLegacyNeed || !canResume() || session == "" {
					res.record.Outcome, res.record.Detail = issue.OutcomeFailed, "need refused: "+strings.Join(refusal, "; ")
					res.record.Refused = true
					return res, nil
				}
				progress.RepairedLegacyNeed = true
				turn = nextTurn(jobs.RepairBrief(refusal, "result"), "Result to repair")
				continue
			}
		}
		if len(refusal) == 0 && res.result.Status == issue.OutcomeStopped {
			need := res.result.Need
			if need.Kind != issue.NeedEnvironment {
				res.record.Stop(need)
				return res, nil
			}
			if progress.UsedReloads >= progress.ReloadLimit || r.reload == nil {
				tools := strings.Join(need.Tools, ", ")
				res.record.Stop(issue.Need{
					Kind:    issue.NeedPrerequisite,
					Summary: issue.OneLine("tools still missing from the development shell: "+tools, 120),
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
		case res.result.Status == issue.OutcomeDone:
			// The checkpoint accompanies this result through a switch.
			// A replay must use the text from before validation and checks.
			if r.decisionWork != "" && checkpoint.DecisionAccount == nil {
				account := captureDecisionAccount(r.decisionWork, res.result.Decisions)
				checkpoint.DecisionAccount = &account
			}
		case res.result.Status == issue.OutcomeMet:
			if res.record.Role == config.RoleImplementer {
				res.record.Outcome = issue.OutcomeMet
			} else {
				res.record.Outcome, res.record.Detail = issue.OutcomeFailed, "unexpected result status met"
			}
			return res, nil
		default:
			res.record.Outcome, res.record.Detail = issue.OutcomeFailed, "unexpected author result status"
			return res, nil
		}

		var passed bool
		var report string
		refused := len(refusal) > 0
		if refused {
			report = jobs.RepairBrief(refusal, "result")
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
				if errors.Is(err, jobs.ErrSuspended) && report != "" {
					res.report = report
				}
				return res, err
			}
		}
		res.report = report
		switch {
		case passed:
			res.record.DecisionAccount = checkpoint.DecisionAccount
			res.record.Outcome = issue.OutcomeDone
			return res, nil
		case r.giveUp != nil && r.giveUp() != "":
			res.record.Outcome, res.record.Detail = issue.OutcomeChecksFailed, r.giveUp()
			return res, nil
		case report == progress.PreviousReport:
			what := "check"
			if refused {
				what = "result validation"
			}
			res.record.Outcome, res.record.Detail = issue.OutcomeNoProgress, "the same "+what+" failure twice in a row"
			return res, nil
		case res.record.Rounds >= progress.Max || (r.decode != nil && refused && repairing):
			res.record.Outcome, res.record.Detail = issue.OutcomeChecksFailed, fmt.Sprintf("checks still failing after %d rounds", res.record.Rounds)
			if refused {
				res.record.Refused = true
				res.record.Detail = fmt.Sprintf("result validation refused the result after %d rounds: %s", res.record.Rounds, issue.OneLine(report, 300))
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
func reloadEnvironment(ctx context.Context, w jobs.Work, tools []string) (string, error) {
	report, err := w.Shell(ctx, true)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("Development shell reload report:\n")
	for _, tool := range tools {
		status := "not on PATH"
		if report == "" && w.Provides(tool) {
			status = "provided"
		}
		fmt.Fprintf(&b, "- %s: %s\n", tool, status)
	}
	if report != "" {
		b.WriteString("\n" + report)
	}
	return b.String(), nil
}

const handoverBrief = "Stop work here. Return stopped with a handover need. Record what you tried and how each approach failed, what you concluded, what works in the worktree and what command demonstrates it, and whether to retry, design or split. Make no further changes."
