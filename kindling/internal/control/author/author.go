// Package author is how a role that changes code works: its turns, the checks
// between them, the commit and what it says of the result. It is a library of
// the jobs that change code. Which of them runs, and what is filed or pushed
// from what it returns, are not its decisions.
//
// Briefs writes what those roles are asked.
//
// It imports no job, nothing of the loop and never control: only control/jobs
// and packages that import no part of the loop.
package author

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/proc"
)

// Author runs the issue's authoring role on a prepared worktree, with
// check-and-fix rounds, and turns a checked result into a delivery.
type Author struct {
	Config    func() *config.Config
	Base      func() string
	CanResume func(profile string) bool
	Log       *slog.Logger
	Mechanic  *Mechanic // the fixer of a design that fails its checks
	Met       *MetChecker
	Git       interface {
		ownershipTree
		Restore(ctx context.Context, dir string, n int) (applied bool, patch string, err error)
		Keep(ctx context.Context, dir string, n int, parent string) error
		KeepTree(ctx context.Context, dir string, n int, tree, parent string) error
		SetKept(ctx context.Context, n int, commit string) error
		Commit(ctx context.Context, work, message string) (string, error)
		CommitEmpty(ctx context.Context, work, message string) (string, error)
		CommitMessage(ctx context.Context, work, head string) (string, error)
		ChangedFrom(ctx context.Context, work, base, pattern string) ([]string, error)
		Outside(ctx context.Context, dir string, patterns []string) ([]string, error)
	}
	Drafts interface {
		CheckResultDrafts(ctx context.Context, n int, role string, drafts []issue.Draft, limit int, kept []issue.Draft) (string, error)
	}
	Text interface {
		CheckFixBrief(ctx context.Context, o issue.Snapshot, failure string) (string, error)
		WriteLastReport(n int, report string)
	}
}

// Delivery is one author attempt on a prepared worktree. A resumed attempt
// takes all but the profile and session from what its predecessor saved.
type Delivery struct {
	Dependants []int
	Work       jobs.Work // already at the attempt's starting point
	Expected   string    // the branch's commit the push must replace; "" when it must not exist
	Profile    string
	Resume     string
	Brief      string
	// Conflicted lists files that held conflict markers when the attempt
	// started; a marker left in one fails the checks.
	Conflicted []string
	Files      map[string]string // extra files for the launch folder
}

const deliveryKey = "delivery"

// deliveryState is what a suspended delivery leaves its successor. brief is the
// first turn's whole text, which the delivery's own brief is only part of.
type deliveryState struct {
	Expected        string              `json:"expected,omitempty"`
	Brief           string              `json:"brief,omitempty"`
	Conflicted      []string            `json:"conflicted,omitempty"`
	Files           map[string]string   `json:"files,omitempty"`
	Dependants      []int               `json:"dependants,omitempty"`
	OwnershipSource string              `json:"ownership_source,omitempty"`
	StartingTree    string              `json:"starting_tree,omitempty"`
	DesignFix       *suspendedDesignFix `json:"design_fix,omitempty"`
}

// Resuming reports whether the run continues a suspended delivery.
func Resuming(c jobs.Context) bool {
	_, resuming := resumedDelivery(c)
	return resuming
}

// resumedDelivery returns what a suspended delivery left. A job can be resumed
// from before its delivery began, which leaves nothing for it here.
func resumedDelivery(c jobs.Context) (*deliveryState, bool) {
	st := new(deliveryState)
	resumed := c.Resume(deliveryKey, st)
	return st, resumed && st.Brief != ""
}

// The designer's failed check has handed the worktree to the embedded fixer.
type suspendedDesignFix struct {
	Brief  string `json:"brief"`
	Report string `json:"report"`
}

// authorship is one delivery in progress.
type authorship struct {
	*Author
	c        jobs.Context
	o        issue.Snapshot
	d        Delivery
	state    *deliveryState
	resuming bool

	res           RoundsResult
	investigation InvestigatorResult
	reportPath    string           // a spike's report
	embedded      []ledger.Attempt // the finished attempts of the design's fixer
}

// Deliver runs the issue's author and, if the checks pass, commits and returns
// the delivery for the loop to push and open or update the pull request with.
// Work that is not delivered is kept for the next attempt.
func (a *Author) Deliver(ctx context.Context, c jobs.Context, slot jobs.Slot, o issue.Snapshot, d Delivery) (issue.Update, error) {
	n := o.Issue.Number
	started := time.Now()
	r := &authorship{Author: a, c: c, o: o, d: d}
	r.state, r.resuming = resumedDelivery(c)
	applied := false
	if !r.resuming {
		*r.state = deliveryState{
			Expected:   d.Expected,
			Brief:      d.Brief,
			Conflicted: d.Conflicted,
			Files:      d.Files,
			Dependants: d.Dependants,
		}
		applied = r.startFromKeptWork(ctx)
	}

	startingCommit, err := a.Git.Head(ctx, d.Work.Dir())
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		a.Log.Warn("record starting commit for kept work", "issue", n, "err", err)
		startingCommit = "HEAD"
	}
	// A checked commit is kept before its push, and settlement then owns the
	// ref: writing it again could restore work that already landed. A delivery
	// without a commit has nothing to keep, and a met result carries evidence
	// only, which leaves any prior snapshot intact.
	settled := false
	defer func() {
		if !settled && r.res.Record.Outcome != ledger.OutcomeMet {
			r.keepWork(ctx, startingCommit)
		}
	}()

	if update, err := r.prepare(ctx, started, applied); update != nil || err != nil {
		return update, err
	}
	if applied {
		// A kept patch can already contain the completed repair. Its source
		// is the commit before the patch was applied.
		r.state.OwnershipSource = startingCommit
	}
	c.Save(deliveryKey, r.state)
	if err := r.runRounds(ctx, slot, started); err != nil {
		return r.record(ctx, r.res.Record, err)
	}
	update, committed, err := r.result(ctx)
	settled = committed
	return update, err
}

// startFromKeptWork gives the attempt what an unfinished predecessor left, and
// reports whether that was applied to the worktree.
func (r *authorship) startFromKeptWork(ctx context.Context) bool {
	n, dir := r.o.Issue.Number, r.d.Work.Dir()
	applied, patch, err := r.Git.Restore(ctx, dir, n)
	if err != nil {
		r.Log.Warn("restore kept work", "issue", n, "err", err)
	}
	if applied {
		r.state.Brief += "\n\nThe previous attempt's work is applied to /work, uncommitted; keep or revert any of it, guided by the handovers above."
	} else if patch != "" {
		r.state.Files = maps.Clone(r.state.Files)
		if r.state.Files == nil {
			r.state.Files = make(map[string]string)
		}
		r.state.Files["kept.patch"] = patch
		r.state.Brief += "\n\nThe previous attempt's work did not apply to this starting point; it is in /launch/kept.patch."
		r.state.StartingTree, err = r.Git.WorktreeTree(ctx, dir)
		if err != nil {
			r.Log.Warn("record starting tree for kept work", "issue", n, "err", err)
		}
	}
	return applied
}

func (r *authorship) keepWork(ctx context.Context, startingCommit string) {
	n, dir, startingTree := r.o.Issue.Number, r.d.Work.Dir(), r.state.StartingTree
	// Save a recoverable snapshot after cancellation. A service hard stop
	// still bounds this checkpoint during a drain.
	save := context.WithoutCancel(ctx)
	if jobs.Draining(ctx) {
		save = jobs.HardContext(ctx)
	}
	ctx, cancel := context.WithTimeout(save, 5*time.Minute)
	defer cancel()
	var err error
	if startingTree == "" {
		err = r.Git.Keep(ctx, dir, n, startingCommit)
	} else {
		var tree string
		tree, err = r.Git.WorktreeTree(ctx, dir)
		// When the prior work was available only as a patch, an unchanged
		// checkout has nothing to replace that snapshot with.
		if err == nil && tree != startingTree {
			err = r.Git.KeepTree(ctx, dir, n, tree, startingCommit)
		}
	}
	if err != nil {
		r.Log.Warn("keep work", "issue", n, "err", err)
	}
}

// prepare loads the shell and, for a fresh attempt, runs the prepare command.
// An update says that the attempt ended here.
func (r *authorship) prepare(ctx context.Context, started time.Time, applied bool) (issue.Update, error) {
	n, work, conflicted := r.o.Issue.Number, r.d.Work, r.state.Conflicted
	unloadable, err := work.Shell(ctx, r.resuming || applied || len(conflicted) != 0)
	if err != nil || r.resuming {
		return nil, err
	}
	if unloadable != "" {
		// Conflict markers can keep a tree's declarations from loading; the
		// implementer is there to remove them.
		if len(conflicted) == 0 {
			r.state.Brief += "\n\n" + unloadable + "\n\nYour tools come from the default branch's shell until the declarations load."
		} else {
			r.Log.Info("conflicted tree does not load; starting in the base's environment", "issue", n)
		}
		return nil, nil
	}
	failure, err := work.Install(ctx)
	if err != nil || failure == "" {
		return nil, err
	}
	// Conflict markers can break the prepare command; the implementer is there
	// to remove them, and the refresh command fetches afterwards.
	if len(conflicted) != 0 {
		r.Log.Info("prepare failed on the conflicted tree", "issue", n, "report", proc.LastLines(failure, 3))
		return nil, nil
	}
	rec := ledger.Attempt{
		Role:    r.o.AuthorRole(),
		Profile: r.d.Profile,
		Outcome: ledger.OutcomeFailed,
		Detail:  ledger.PrepareFailedPrefix + proc.LastLines(failure, 3),
		EnvID:   work.EnvID(),
		Started: started,
		Resumed: r.d.Resume != "",
	}
	r.c.Stamp(&rec)
	return issue.Completed{rec}, nil
}

// runRounds has the author work until its checks pass or the attempt ends.
func (r *authorship) runRounds(ctx context.Context, slot jobs.Slot, started time.Time) error {
	cfg, o, d, st, work := r.Config(), r.o, r.d, r.state, r.d.Work
	n := o.Issue.Number

	var fixerFailure string
	var priorInvestigation *ledger.Attempt
	if o.Spike() && o.PR != nil {
		priorInvestigation = o.Ledger.Author(o.PR.Head.SHA, config.RoleInvestigator)
	}
	// What a resumed session had already used when this attempt took it over.
	baseline := o.Ledger.SessionBaseline(d.Resume)

	rs := Rounds{
		Max:     cfg.Limits.Rounds,
		Role:    o.AuthorRole(),
		Reloads: cfg.Limits.Reloads,
		Reload: func(tools []string) (string, error) {
			return reloadEnvironment(ctx, work, tools)
		},
		Attempt: func(rec *ledger.Attempt, turn jobs.Turn) (jobs.Reply, error) {
			turn.Files, turn.Baseline = st.Files, baseline
			return slot.Ask(ctx, work, rec, turn)
		},
		Check: func() (bool, string, error) {
			if st.DesignFix != nil {
				return r.fixDesign(ctx, slot, &fixerFailure)
			}
			// The turn may have declared a tool or a dependency: the checks,
			// and the next turn, get the environment the worktree now declares.
			report, err := work.Refresh(ctx)
			if err != nil || report != "" {
				return false, report, err
			}
			// A change outside the role's paths is a judgment error, so it goes
			// back to the author like any other failed round.
			if report, err := OutsidePaths(ctx, r.Git, r.Config(), work.Dir(), o.AuthorRole()); err != nil || report != "" {
				return false, report, err
			}
			if o.Spike() {
				var report string
				r.reportPath, report, err = r.spikeReport(ctx, work.Dir(), n)
				if err != nil || report != "" {
					return false, report, err
				}
				if priorInvestigation != nil && !slices.EqualFunc(priorInvestigation.Followups, r.investigation.Followups, func(a, b ledger.Followup) bool {
					return a.Key == b.Key && a.Kind == b.Kind && a.Title == b.Title && a.Body == b.Body &&
						slices.Equal(a.Blocks, b.Blocks) && slices.Equal(a.After, b.After)
				}) {
					// Review is keyed to the commit. A revised filing must be visible in the report diff.
					changed, err := r.Git.ChangedFrom(ctx, work.Dir(), "HEAD", ":(literal)"+r.reportPath)
					if err != nil {
						return false, "", err
					}
					if len(changed) == 0 {
						return false, SpikeFollowupInstruction, nil
					}
				}
			}
			passed, report, err := work.Check(ctx, st.Conflicted, false)
			if passed || err != nil || !o.Design() {
				return passed, report, err
			}
			// A design's failed check is mechanical, such as a broken link, so
			// the fixer gets it once; the designer never does.
			brief, err := r.Text.CheckFixBrief(ctx, o, report)
			if err != nil {
				return false, "", err
			}
			st.DesignFix = &suspendedDesignFix{Brief: brief, Report: report}
			return r.fixDesign(ctx, slot, &fixerFailure)
		},
		GiveUp:    func() string { return fixerFailure },
		CanResume: r.CanResume,
	}
	limit := cfg.Limits.AuthorFollowUps
	if o.Design() {
		limit = cfg.Limits.FiledDrafts
	}
	rs.Validate = func(res ImplementerResult, _ json.RawMessage) (string, error) {
		return r.Drafts.CheckResultDrafts(ctx, n, o.AuthorRole(), res.Drafts, limit, nil)
	}
	if o.Spike() {
		rs.RefusalRound = true
		rs.Validate = func(_ ImplementerResult, raw json.RawMessage) (string, error) {
			return r.validateInvestigation(ctx, raw)
		}
	}
	if o.AuthorRole() == config.RoleImplementer {
		from := st.Expected
		var carried *ledger.OwnershipAccount
		if o.PR != nil && from == o.PR.Head.SHA {
			carried = o.Ledger.Ownership(from)
		}
		check := ownershipCheck{
			git:     r.Git,
			baseRef: r.Base(),
			cfg:     cfg.Architecture,
			work:    work.Dir(),
			role:    rs.Role,
			active:  true,
			from:    from,
			carried: carried,
			source:  st.OwnershipSource,
		}
		if err := check.attach(ctx, &rs); err != nil {
			return err
		}
		rs.DecisionWork = work.Dir()
		template := cfg.Templates[config.RoleImplementer]
		// A result that breaks the template goes back for one repair, as one
		// that breaks the drafts rules does.
		rs.Decode = func(raw json.RawMessage) (ImplementerResult, []string) {
			return DecodeImplementer(template, raw, o.AuthorDrafts())
		}
		rs.RefusalRound = true
		rs.Handover = func(rec *ledger.Attempt) (ledger.Need, bool, error) {
			// Checkpoint directly into the attempt that will be completed,
			// including usage from any interrupted handover launch.
			reply, err := slot.Ask(ctx, work, rec, jobs.Turn{
				Text:     HandoverBrief,
				Session:  rec.Session,
				Files:    st.Files,
				Baseline: baseline,
				Timeout:  cfg.Limits.HandoverTimeout.Duration,
				Schema:   template.Schema(),
			})
			if jobs.Stopping(ctx, err) {
				return ledger.Need{}, false, err
			}
			if err != nil || reply.Outcome != "" {
				return ledger.Need{}, false, nil
			}
			result, problems := DecodeImplementer(template, reply.Result, nil)
			if len(problems) > 0 {
				return ledger.Need{}, false, nil
			}
			return result.Need, result.Status == ledger.OutcomeStopped && result.Need.Kind == ledger.NeedHandover &&
				len(answers.ValidateNeed(rs.Role, result.Need)) == 0, nil
		}
	}
	var err error
	r.res, err = rs.Run(ledger.Attempt{
		Role:              o.AuthorRole(),
		Profile:           d.Profile,
		EnvID:             work.EnvID(),
		Started:           started,
		PlanStarted:       o.PlanScope(),
		DeliveryScope:     issue.ClosureScope(o.Issue),
		Resumed:           d.Resume != "",
		ContinuesCodeHead: o.PR != nil && !o.Spike() && !o.DesignReview(),
	}, st.Brief, d.Resume)
	return err
}

// fixDesign runs the fixer on the failure the state holds. Its finished attempt
// is recorded with the designer's; an unfinished one is left to the loop.
func (r *authorship) fixDesign(ctx context.Context, slot jobs.Slot, failure *string) (bool, string, error) {
	o, work, phase := r.o, r.d.Work, r.state.DesignFix
	rec, _, err := r.Mechanic.Attempt(ctx, slot, o, work, Task{
		Role:  config.RoleFixer,
		Brief: phase.Brief,
		Check: func() (bool, string, error) {
			if report, err := OutsidePaths(ctx, r.Git, r.Config(), work.Dir(), o.AuthorRole()); err != nil || report != "" {
				return false, report, err
			}
			return work.Check(ctx, r.state.Conflicted, true)
		},
	})
	if ctx.Err() != nil {
		return false, phase.Report, ctx.Err()
	}
	if err == nil || !jobs.Stopping(ctx, err) {
		r.embedded = append(r.embedded, rec)
	}
	if err == nil && rec.Outcome != ledger.OutcomeDone {
		*failure = fmt.Sprintf("the fixer could not make the checks pass: %s", proc.LastLines(rec.Detail, 3))
	}
	r.state.DesignFix = nil
	return rec.Outcome == ledger.OutcomeDone, phase.Report, err
}

func (r *authorship) validateInvestigation(ctx context.Context, raw json.RawMessage) (string, error) {
	r.investigation = InvestigatorResult{}
	if err := json.Unmarshal(raw, &r.investigation); err != nil {
		return fmt.Sprintf("Your result's follow-ups cannot be filed: %s. Correct them and end your turn with the result again.", err), nil
	}
	found := r.investigation
	problems := validateFollowups(r.o.Spawned, r.state.Dependants, found.Followups)
	if field.HasClosingReference(found.CommitSubject) || field.HasClosingReference(found.CommitBody) {
		problems = append(problems, "the commit message must refer to issues without closing them")
	}
	if found.Answer != "answered" && found.Answer != "inconclusive" {
		problems = append(problems, "answer must be answered or inconclusive")
	}
	if len(problems) > 0 {
		return fmt.Sprintf("Your result's follow-ups cannot be filed: %s. Correct them and end your turn with the result again.", strings.Join(problems, "; ")), nil
	}
	drafts := make([]issue.Draft, len(found.Followups))
	for i, f := range found.Followups {
		drafts[i] = issue.FollowupDraft(f, nil, f.Blocks)
	}
	report, err := r.Drafts.CheckResultDrafts(ctx, r.o.Issue.Number, r.o.AuthorRole(), drafts, 5, nil)
	return strings.ReplaceAll(report, "drafts", "follow-ups"), err
}

// record ends the attempt without a delivery. Once a model has run, every way
// out records the attempt, so its spend counts and the attempt limit holds even
// when kindling's own step fails.
func (r *authorship) record(ctx context.Context, rec ledger.Attempt, err error) (issue.Update, error) {
	n := r.o.Issue.Number
	if jobs.Stopping(ctx, err) {
		if ctx.Err() != nil && r.res.Report != "" {
			r.Text.WriteLastReport(n, r.res.Report)
		}
		return nil, err
	}
	if err != nil {
		rec.Outcome, rec.Detail = ledger.OutcomeFailed, err.Error()
	}
	r.Text.WriteLastReport(n, r.res.Report)
	return issue.Completed(append(r.embedded, rec)), err
}

// result commits a finished result and returns its delivery. committed says
// that nothing is left for the worktree to keep.
func (r *authorship) result(ctx context.Context) (update issue.Update, committed bool, err error) {
	o, st, work, res := r.o, r.state, r.d.Work.Dir(), r.res
	n, rec := o.Issue.Number, res.Record
	end := func(err error) (issue.Update, bool, error) {
		update, err := r.record(ctx, rec, err)
		return update, false, err
	}
	if rec.Outcome == ledger.OutcomeMet {
		if err := r.Met.Check(ctx, work, res.Result.Met, &rec); err != nil {
			return end(err)
		}
		return end(nil)
	}
	if rec.Outcome != ledger.OutcomeDone {
		return end(nil)
	}

	save := jobs.HardContext(ctx)
	msg, err := commitMessage(save, res.Result.CommitSubject, res.Result.CommitBody, n)
	if err != nil {
		return end(err)
	}
	unpublished, err := r.Git.Commit(save, work, msg)
	drafts := res.Result.Drafts
	if err == nil && unpublished == "" && o.Design() && o.PR != nil &&
		issue.RenderDrafts(rec.Role, issue.AttemptDrafts{Drafts: drafts}) != issue.RenderDrafts(rec.Role, issue.AttemptDrafts{Drafts: o.AuthorDrafts()}) {
		unpublished, err = r.Git.CommitEmpty(save, work, msg)
	}
	if err != nil {
		return end(err)
	}
	if unpublished != "" {
		// Settlement drops kept work only when the ref names the pushed commit.
		if err := r.Git.SetKept(save, n, unpublished); err != nil {
			r.Log.Warn("keep work", "issue", n, "err", err)
		}
	}
	// failed ends an attempt whose commit is already kept.
	failed := func(err error) (issue.Update, bool, error) {
		update, _, err := end(err)
		return update, unpublished != "", err
	}
	head := unpublished
	kept := o.ApplyingPlan() && o.PR != nil
	if head == "" {
		if !kept || res.Result.Status != "done" {
			rec.Outcome, rec.Detail = ledger.OutcomeNoChanges, "reported done without changing any file"
			return failed(nil)
		}
		head, rec.Unchanged = st.Expected, true
	}
	message, err := r.Git.CommitMessage(save, work, head)
	if err != nil {
		return failed(err)
	}
	// The ledger records delivery before the pull request is opened or
	// updated, so reconcile can finish that write without running the author
	// again.
	rec.Head = head
	if o.PR != nil {
		rec.PR = o.PR.Number
	}
	if rec.Role == config.RoleImplementer {
		rec.Decisions = res.Result.Decisions
		rec.Consolidated = res.Result.Consolidated
	}
	if o.Spike() {
		rec.Answer, rec.Followups = r.investigation.Answer, r.investigation.Followups
		rec.Dependants, rec.Report = st.Dependants, r.reportPath
		rec.Detail = res.Result.Summary
		drafts = nil
	}
	staged := issue.Delivery{
		Batch:    append(r.embedded, rec),
		Final:    len(r.embedded),
		Expected: st.Expected,
		Drafts:   drafts,
		Open:     &issue.PullRequestText{Title: PRTitle(message), Summary: res.Result.Summary},
	}
	if kept {
		staged.KeptPR = o.PR.Number
	}
	return staged, true, nil
}

func SpikeReportPattern(n int) string {
	return fmt.Sprintf(":(glob)docs/spikes/%d-*.md", n)
}

func (a *Author) spikeReport(ctx context.Context, work string, n int) (path, report string, err error) {
	paths, err := a.Git.ChangedFrom(ctx, work, a.Base(), SpikeReportPattern(n))
	if err != nil {
		return "", "", err
	}
	if len(paths) != 1 {
		return "", fmt.Sprintf("Add or change exactly one report at docs/spikes/%d-<slug>.md. Found %d matching files: %q.", n, len(paths), paths), nil
	}
	return paths[0], "", nil
}

const SpikeFollowupInstruction = "Update the report's Follow-ups section to reflect every revised follow-up, including changes to which issues it blocks."
