package control

import (
	"context"
	"encoding/json"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// mechanic makes one agent attempt at a mechanical change and checks it. A
// need that kindling can act on sends ordinary work to the implementer and
// drops a nit edit.
type mechanic struct {
	cfg       func() *config.Config
	canResume func(profile string) bool
	halt      func() error
	text      interface {
		checkResultDrafts(ctx context.Context, n int, role string, drafts []issue.Draft, limit int, kept []issue.Draft) (string, error)
	}
}

type mechanicalTask struct {
	role  string
	from  string // the head the attempt rewrites
	brief string
	nit   bool
	files map[string]string
	check func() (bool, string, error)
	// purpose overrides the grant purpose the loop would give the attempt.
	purpose string
}

// attempt returns the attempt's ledger entry, with outcome done only when the
// task's check passed, and the follow-ups it drafted.
func (m *mechanic) attempt(ctx context.Context, slot jobs.Slot, o issue.Snapshot, w jobs.Work, t mechanicalTask) (issue.Attempt, []issue.Draft, error) {
	cfg := m.cfg()
	n, role, nit := o.Issue.Number, t.role, t.nit
	profiles := cfg.Roles[role].Profiles
	profile := profiles[0]
	if !nit {
		profile = jobs.Escalate(o.Ledger, role, profiles, 0)
	}
	rec := issue.Attempt{Role: role, Profile: profile, From: t.from, EnvID: w.EnvID(), Started: time.Now(), Nit: nit, Purpose: t.purpose}
	if nit {
		rec.PlanStarted = o.PlanScope()
		rec.PR = o.PR.Number
	}
	r := rounds{
		max:       1,
		role:      role,
		canResume: m.canResume,
		reloads:   cfg.Limits.Reloads,
		reload: func(tools []string) (string, error) {
			return reloadEnvironment(ctx, w, tools)
		},
		attempt: func(rec *issue.Attempt, turn agentTurn) (agentRun, error) {
			reply, err := slot.Ask(ctx, w, rec, jobs.Turn{
				Text: turn.text, Session: turn.resume, Fresh: turn.freshBrief, Files: t.files, Progress: turn.progress,
			})
			run := runOf(reply)
			if err == nil && run.progress != nil && run.progress.ReloadedResult != nil {
				// The replay returns the saved report. Restore the shell the
				// next turn will use, since this process started from HEAD.
				if _, loadErr := w.Shell(ctx, true); loadErr != nil {
					return run, loadErr
				}
			}
			return run, err
		},
		check: t.check,
		halt:  m.halt,
	}
	if nit {
		r.reloads = 0
	}
	if role == config.RoleImplementer {
		template := cfg.Templates[role]
		r.decode = func(raw json.RawMessage) (implementerResult, []string) {
			return decodeImplementer(template, raw, nil)
		}
		r.refusalRound = true
	}
	// Only the fixer for an ordinary issue can add follow-ups. They
	// join those in force, so a key in force may not be reused.
	keeps := !nit && role == config.RoleFixer && !o.Design() && !o.Spike()
	if keeps {
		r.refusalRound = true
		r.validate = func(res implementerResult, _ json.RawMessage) (string, error) {
			return m.text.checkResultDrafts(ctx, n, role, res.Drafts, cfg.Limits.AuthorFollowUps, o.FollowUps)
		}
	}
	res, err := r.run(rec, t.brief, "")
	rec = res.record
	if (rec.Outcome == issue.OutcomeStopped && rec.Need != nil && (nit || rec.Need.Kind != issue.NeedMaintainer)) ||
		(nit && rec.Outcome == issue.OutcomeMet) {
		rec.Outcome = issue.OutcomeNotMechanical
	}
	if err != nil && !jobs.Stopping(ctx, err) {
		rec.Outcome, rec.Detail = issue.OutcomeFailed, err.Error()
	}
	if role == config.RoleImplementer && rec.Outcome == issue.OutcomeDone {
		rec.Decisions = res.result.Decisions
	}
	var drafts []issue.Draft
	if keeps && rec.Outcome == issue.OutcomeDone {
		drafts = res.result.Drafts
	}
	return rec, drafts, err
}
