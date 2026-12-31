package author

import (
	"context"
	"encoding/json"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Mechanic makes one agent attempt at a mechanical change and checks it. A
// need that kindling can act on sends ordinary work to the implementer and
// drops a nit edit.
type Mechanic struct {
	Config    func() *config.Config
	Base      func() string
	Git       ownershipTree
	CanResume func(profile string) bool
	Drafts    interface {
		CheckResultDrafts(ctx context.Context, n int, role string, drafts []issue.Draft, limit int, kept []issue.Draft) (string, error)
	}
	Text interface{}
}

type Task struct {
	Role  string
	From  string // the head the attempt rewrites
	Brief string
	Nit   bool
	Files map[string]string
	Check func() (bool, string, error)
	// Purpose overrides the grant Purpose the loop would give the attempt.
	Purpose   string
	RebaseJob *ledger.RebaseJob
	// Ownership is the resolver's checked account when this fix follows it
	// before the rebase has been recorded.
	Ownership *ledger.OwnershipAccount
}

// Attempt returns the Attempt's ledger entry, with outcome done only when the
// task's check passed, and the follow-ups it drafted.
func (m *Mechanic) Attempt(ctx context.Context, slot jobs.Slot, o issue.Snapshot, w jobs.Work, t Task) (ledger.Attempt, []issue.Draft, error) {
	cfg := m.Config()
	n, role, nit := o.Issue.Number, t.Role, t.Nit
	profiles := cfg.Roles[role].Profiles
	profile := profiles[0]
	if !nit {
		profile = jobs.Escalate(o.Ledger, role, profiles, 0)
	}
	rec := ledger.Attempt{Role: role, Profile: profile, From: t.From, EnvID: w.EnvID(), Started: time.Now(), Nit: nit, Purpose: t.Purpose}
	if t.RebaseJob != nil && !t.RebaseJob.Started.IsZero() {
		job := *t.RebaseJob
		rec.RebaseJob = &job
	}
	if nit {
		rec.PlanStarted = o.PlanScope()
		rec.PR = o.PR.Number
	}
	r := Rounds{
		Max:       1,
		Role:      role,
		CanResume: m.CanResume,
		Reloads:   cfg.Limits.Reloads,
		Reload: func(tools []string) (string, error) {
			return reloadEnvironment(ctx, w, tools)
		},
		Attempt: func(rec *ledger.Attempt, turn jobs.Turn) (jobs.Reply, error) {
			turn.Files = t.Files
			run, err := slot.Ask(ctx, w, rec, turn)
			if err == nil && run.Progress != nil && run.Progress.ReloadedResult != nil {
				// The replay returns the saved report. Restore the shell the
				// next turn will use, since this process started from HEAD.
				if _, loadErr := w.Shell(ctx, true); loadErr != nil {
					return run, loadErr
				}
			}
			return run, err
		},
		Check: t.Check,
	}
	if nit {
		r.Reloads = 0
	}
	if role == config.RoleImplementer {
		template := cfg.Templates[role]
		r.Decode = func(raw json.RawMessage) (ImplementerResult, []string) {
			return DecodeImplementer(template, raw, nil)
		}
		r.RefusalRound = true
	}
	// Only the fixer for an ordinary issue can add follow-ups. They
	// join those in force, so a key in force may not be reused.
	keeps := !nit && role == config.RoleFixer && !o.Design() && !o.Spike()
	if keeps {
		r.RefusalRound = true
		r.Validate = func(res ImplementerResult, _ json.RawMessage) (string, error) {
			return m.Drafts.CheckResultDrafts(ctx, n, role, res.Drafts, cfg.Limits.AuthorFollowUps, o.FollowUps)
		}
	}
	carried := t.Ownership
	if carried == nil && o.PR != nil {
		carried = o.Ledger.Ownership(o.PR.Head.SHA)
	}
	check := ownershipCheck{
		git:     m.Git,
		cfg:     cfg.Architecture,
		work:    w.Dir(),
		role:    role,
		active:  !nit && !o.Design() && !o.Spike(),
		carried: carried,
		from:    t.From,
	}
	if check.active {
		check.baseRef = m.Base()
	}
	if err := check.attach(ctx, &r); err != nil {
		return rec, nil, err
	}
	res, err := r.Run(rec, t.Brief, "")
	rec = res.Record
	if (rec.Outcome == ledger.OutcomeStopped && rec.Need != nil && (nit || rec.Need.Kind != ledger.NeedMaintainer)) ||
		(nit && rec.Outcome == ledger.OutcomeMet) {
		rec.Outcome = ledger.OutcomeNotMechanical
	}
	if err != nil && !jobs.Stopping(ctx, err) {
		rec.Outcome, rec.Detail = ledger.OutcomeFailed, err.Error()
	}
	if role == config.RoleImplementer && rec.Outcome == ledger.OutcomeDone {
		rec.Decisions = res.Result.Decisions
	}
	var drafts []issue.Draft
	if keeps && rec.Outcome == ledger.OutcomeDone {
		drafts = res.Result.Drafts
	}
	return rec, drafts, err
}

// RecheckOwnership verifies an already committed resolution against the
// current worktree after the rebase's check commands have run.
func (m *Mechanic) RecheckOwnership(ctx context.Context, work string, account *ledger.OwnershipAccount) (*ledger.OwnershipAccount, string, error) {
	check := ownershipCheck{
		git:     m.Git,
		baseRef: m.Base(),
		cfg:     m.Config().Architecture,
		work:    work,
		role:    config.RoleResolver,
		active:  true,
		carried: account,
	}
	if account != nil {
		check.reported = account.Reported()
	}
	problems, err := check.settle(ctx)
	if err != nil {
		return nil, "", err
	}
	if len(problems) > 0 {
		return nil, ownershipReport(problems), nil
	}
	return check.account, "", nil
}
