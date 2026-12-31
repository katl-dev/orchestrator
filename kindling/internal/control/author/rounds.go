package author

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Rounds is the inner loop of one author attempt: the agent works, the
// kindling runs the checks, and a failure goes back to the same session.
type Rounds struct {
	Role     string
	Reloads  int
	Reload   func(tools []string) (report string, err error)
	Handover func(*ledger.Attempt) (ledger.Need, bool, error)
	Max      int
	Attempt  func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error)
	// Validate, when set, judges a done result before the checks run. A non-empty
	// report fails the round as a failed check would, and the checks do not run.
	Validate     func(ImplementerResult, json.RawMessage) (string, error)
	ownership    *ownershipCheck
	recheck      func() (string, error)
	Check        func() (bool, string, error)
	DecisionWork string // worktree to capture author locations before checks
	Halt         func() error
	CanResume    func(profile string) bool
	// GiveUp, when set, is asked after a failed check; a non-empty answer ends
	// the attempt as checks_failed with it as the detail, so the agent is not
	// given the failure to fix.
	GiveUp func() string
	// RefusalRound grants one round beyond max for a refused result, so its
	// author can correct it and keep the work.
	RefusalRound bool
	// Decode, when set, reads the agent's result in place of json.Unmarshal. A
	// problem it returns refuses the result: the agent is asked for the whole
	// result again, and the checks do not run.
	Decode func(json.RawMessage) (ImplementerResult, []string)
}

type RoundsResult struct {
	Record ledger.Attempt
	Result ImplementerResult
	Raw    json.RawMessage
	Report string // the last failing check report
}

func (r Rounds) Run(rec ledger.Attempt, brief, resume string) (res RoundsResult, err error) {
	res = RoundsResult{Record: rec}
	canResume := func() bool { return r.CanResume != nil && r.CanResume(res.Record.Profile) }
	defer func() {
		if err != nil || r.Handover == nil {
			return
		}
		a := &res.Record
		switch a.Outcome {
		case ledger.OutcomeTimeout, ledger.OutcomeNoProgress, ledger.OutcomeChecksFailed:
			if canResume() && a.Session != "" {
				need, ok, haltErr := r.Handover(a)
				if haltErr != nil {
					err = haltErr
					return
				}
				if ok {
					a.Need = &need
					return
				}
			}
			state := res.Report
			if state == "" {
				state = "no check ran"
			}
			a.Need = &ledger.Need{
				Kind:    ledger.NeedHandover,
				Built:   true,
				Suggest: "retry",
				Summary: ledger.OneLine("ended "+a.Outcome+": "+a.Detail, 120),
				What:    a.Detail,
				Why:     "Kindling built this handover because it obtained none from the session.",
				State:   state,
			}
		}
	}()

	progress := issue.RoundProgress{Max: r.Max, RefusalRound: r.RefusalRound, ReloadLimit: r.Reloads}
	if r.ownership != nil {
		progress.OwnershipSource = r.ownership.source
	}
	turn := jobs.Turn{Text: brief, Session: resume}
	if res.Record.Rounds == 0 {
		res.Record.Rounds = 1
		res.Record.FixRounds = new(0)
	}
	for {
		checkpoint := new(progress)
		turn.Progress = checkpoint
		run, err := r.Attempt(&res.Record, turn)
		if err != nil {
			return res, err
		}
		if run.Progress != nil {
			checkpoint = run.Progress
			progress = *checkpoint
			progress.ReloadedResult = nil
			progress.DecisionAccount = nil
		}
		if r.ownership != nil {
			if progress.OwnershipSource != "" {
				r.ownership.source = progress.OwnershipSource
			} else {
				progress.OwnershipSource = r.ownership.source
			}
			r.ownership.reportedRepairs = progress.OwnershipRepairs
		}
		if run.Outcome != "" {
			res.Record.Outcome, res.Record.Detail = run.Outcome, run.Detail
			return res, nil
		}
		res.Raw = run.Result
		res.Result = ImplementerResult{}
		var refusal []string
		// A template result gets one repair, whatever rounds remain. A second
		// refusal in a row ends the attempt, whichever stage refuses it.
		repairing := progress.PreviousRefused
		progress.PreviousRefused = false
		if r.Decode != nil {
			res.Result, refusal = r.Decode(run.Result)
		} else if err := json.Unmarshal(run.Result, &res.Result); err != nil {
			res.Record.Outcome, res.Record.Detail = ledger.OutcomeFailed, "result does not match the schema: "+err.Error()
			return res, nil
		}
		session := run.Session
		nextTurn := func(text, heading string) jobs.Turn {
			fresh := brief + "\n\n## " + heading + "\n\n" + text
			if canResume() && session != "" {
				return jobs.Turn{Text: text, Session: session, Fresh: fresh + "\n\n## Previous result\n\n" + string(run.Result)}
			}
			return jobs.Turn{Text: fresh}
		}
		if len(refusal) == 0 && res.Result.Status == ledger.OutcomeStopped {
			refusal = answers.ValidateNeed(r.Role, res.Result.Need)
			if len(refusal) > 0 && r.Decode == nil {
				// For roles using the legacy result shape, need repair only resumes
				// an existing session and does not spend a round.
				if progress.RepairedLegacyNeed || !canResume() || session == "" {
					res.Record.Outcome, res.Record.Detail = ledger.OutcomeFailed, "need refused: "+strings.Join(refusal, "; ")
					res.Record.Refused = true
					return res, nil
				}
				progress.RepairedLegacyNeed = true
				turn = nextTurn(jobs.RepairBrief(refusal, "result"), "Result to repair")
				continue
			}
		}
		if r.Decode == nil {
			refusal = append(refusal, accountProblems(res.Result.AuthorOwnership, res.Result.Status)...)
		}
		if len(refusal) == 0 && res.Result.Status == ledger.OutcomeStopped {
			need := res.Result.Need
			if need.Kind != ledger.NeedEnvironment {
				res.Record.Stop(need)
				return res, nil
			}
			if progress.UsedReloads >= progress.ReloadLimit || r.Reload == nil {
				tools := strings.Join(need.Tools, ", ")
				res.Record.Stop(ledger.Need{
					Kind:    ledger.NeedPrerequisite,
					Summary: ledger.OneLine("tools still missing from the development shell: "+tools, 120),
					What:    tools + "\n\n" + progress.LastReload,
					Why:     "This attempt has no development shell reloads left.",
				})
				return res, nil
			}
			progress.UsedReloads++
			if checkpoint.ReloadedResult != nil {
				progress.LastReload = *checkpoint.ReloadedResult
			} else {
				progress.LastReload, err = r.Reload(need.Tools)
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
		case res.Result.Status == ledger.OutcomeDone:
			// The checkpoint accompanies this result through a switch.
			// A replay must use the text from before validation and checks.
			if r.DecisionWork != "" && checkpoint.DecisionAccount == nil {
				account := captureDecisionAccount(r.DecisionWork, res.Result.Decisions)
				checkpoint.DecisionAccount = &account
			}
		case res.Result.Status == ledger.OutcomeMet:
			if res.Record.Role == config.RoleImplementer {
				res.Record.Outcome = ledger.OutcomeMet
			} else {
				res.Record.Outcome, res.Record.Detail = ledger.OutcomeFailed, "unexpected result status met"
			}
			return res, nil
		default:
			res.Record.Outcome, res.Record.Detail = ledger.OutcomeFailed, "unexpected author result status"
			return res, nil
		}

		var passed bool
		var report string
		refused := len(refusal) > 0
		if refused {
			report = jobs.RepairBrief(refusal, "result")
		} else if r.Validate != nil {
			if report, err = r.Validate(res.Result, res.Raw); err != nil {
				return res, err
			}
			refused = report != ""
		}
		if report == "" {
			if r.Halt != nil {
				if err := r.Halt(); err != nil {
					return res, err
				}
			}
			if passed, report, err = r.Check(); err != nil {
				if errors.Is(err, jobs.ErrSuspended) && report != "" {
					res.Report = report
				}
				return res, err
			}
			if passed && r.recheck != nil {
				report, err = r.recheck()
				if err != nil {
					return res, err
				}
				refused = report != ""
				passed = !refused
			}
		}
		if r.ownership != nil {
			progress.OwnershipRepairs = r.ownership.reportedRepairs
		}
		progress.PreviousRefused = refused
		if refused && progress.RefusalRound {
			progress.RefusalRound = false
			progress.Max++
		}
		res.Report = report
		switch {
		case passed:
			res.Record.DecisionAccount = checkpoint.DecisionAccount
			if r.ownership != nil {
				res.Record.Ownership = r.ownership.account
			}
			res.Record.Outcome = ledger.OutcomeDone
			return res, nil
		case !refused && r.GiveUp != nil && r.GiveUp() != "":
			res.Record.Outcome, res.Record.Detail = ledger.OutcomeChecksFailed, r.GiveUp()
			return res, nil
		case report == progress.PreviousReport:
			what := "check"
			if refused {
				what = "result validation"
			}
			res.Record.Outcome, res.Record.Detail = ledger.OutcomeNoProgress, "the same "+what+" failure twice in a row"
			return res, nil
		case res.Record.Rounds >= progress.Max || (refused && repairing && (r.Decode != nil || r.ownership != nil)):
			res.Record.Outcome, res.Record.Detail = ledger.OutcomeChecksFailed, fmt.Sprintf("checks still failing after %d rounds", res.Record.Rounds)
			if refused {
				res.Record.Refused = true
				res.Record.Detail = fmt.Sprintf("result validation refused the result after %d rounds: %s", res.Record.Rounds, ledger.OneLine(report, 300))
			}
			return res, nil
		}
		progress.PreviousReport = report
		fix := "The checks failed after your last turn.\n\n" + report + "\n\nFix the cause, then end your turn with the result again."
		if refused {
			fix = report
		}
		turn = nextTurn(fix, "Previous round")

		res.Record.Rounds++
		if !refused && res.Record.FixRounds != nil {
			res.Record.FixRounds = new(*res.Record.FixRounds + 1)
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

const HandoverBrief = "Stop work here. Return stopped with a handover need. Record what you tried and how each approach failed, what you concluded, what works in the worktree and what command demonstrates it, and whether to retry, design or split. Make no further changes."
