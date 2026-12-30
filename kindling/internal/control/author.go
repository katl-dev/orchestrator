package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/proc"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// author runs the issue's authoring role on a prepared worktree, with
// check-and-fix rounds, and turns a checked result into a delivery.
type author struct {
	cfg       func() *config.Config
	base      func() string
	canResume func(profile string) bool
	halt      func() error
	log       *slog.Logger
	mechanic  *mechanic // the fixer of a design that fails its checks
	met       *metChecker
	git       interface {
		Restore(ctx context.Context, dir string, n int) (applied bool, patch string, err error)
		WorktreeTree(ctx context.Context, work string) (string, error)
		Head(ctx context.Context, work string) (string, error)
		Keep(ctx context.Context, dir string, n int, parent string) error
		KeepTree(ctx context.Context, dir string, n int, tree, parent string) error
		SetKept(ctx context.Context, n int, commit string) error
		Commit(ctx context.Context, work, message string) (string, error)
		CommitEmpty(ctx context.Context, work, message string) (string, error)
		CommitMessage(ctx context.Context, work, head string) (string, error)
		ChangedFrom(ctx context.Context, work, base, pattern string) ([]string, error)
	}
	text interface {
		outsidePaths(ctx context.Context, work, role string) (string, error)
		checkFixBrief(ctx context.Context, o issue.Snapshot, failure string) (string, error)
		checkResultDrafts(ctx context.Context, n int, role string, drafts []issue.Draft, limit int, kept []issue.Draft) (string, error)
		writeLastReport(n int, report string)
	}
}

// delivery is one author attempt on a prepared worktree. A resumed attempt
// takes all but the profile and session from what its predecessor saved.
type delivery struct {
	dependants []int
	work       jobs.Work // already at the attempt's starting point
	expected   string    // the branch's commit the push must replace; "" when it must not exist
	profile    string
	resume     string
	brief      string
	// conflicted lists files that held conflict markers when the attempt
	// started; a marker left in one fails the checks.
	conflicted []string
	files      map[string]string // extra files for the launch folder
}

const deliveryKey = "delivery"

// deliveryState is what a suspended delivery leaves its successor. brief is the
// first turn's whole text, which the delivery's own brief is only part of.
type deliveryState struct {
	Expected     string              `json:"expected,omitempty"`
	Brief        string              `json:"brief,omitempty"`
	Conflicted   []string            `json:"conflicted,omitempty"`
	Files        map[string]string   `json:"files,omitempty"`
	Dependants   []int               `json:"dependants,omitempty"`
	StartingTree string              `json:"starting_tree,omitempty"`
	DesignFix    *suspendedDesignFix `json:"design_fix,omitempty"`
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
	*author
	c        jobs.Context
	o        issue.Snapshot
	d        delivery
	state    *deliveryState
	resuming bool

	res           roundsResult
	investigation investigatorResult
	reportPath    string          // a spike's report
	embedded      []issue.Attempt // the finished attempts of the design's fixer
}

// deliver runs the issue's author and, if the checks pass, commits and returns
// the delivery for the loop to push and open or update the pull request with.
// Work that is not delivered is kept for the next attempt.
func (a *author) deliver(ctx context.Context, c jobs.Context, slot jobs.Slot, o issue.Snapshot, d delivery) (issue.Update, error) {
	n := o.Issue.Number
	started := time.Now()
	r := &authorship{author: a, c: c, o: o, d: d}
	r.state, r.resuming = resumedDelivery(c)
	applied := false
	if !r.resuming {
		*r.state = deliveryState{
			Expected: d.expected, Brief: d.brief, Conflicted: d.conflicted, Files: d.files, Dependants: d.dependants,
		}
		applied = r.startFromKeptWork(ctx)
	}

	// A resumed worktree can already hold edits when cancellation arrives.
	startingCommit, err := a.git.Head(context.WithoutCancel(ctx), d.work.Dir())
	if err != nil {
		a.log.Warn("record starting commit for kept work", "issue", n, "err", err)
		startingCommit = "HEAD"
	}
	// A checked commit is kept before its push, and settlement then owns the
	// ref: writing it again could restore work that already landed. A delivery
	// without a commit has nothing to keep, and a met result carries evidence
	// only, which leaves any prior snapshot intact.
	settled := false
	defer func() {
		if !settled && r.res.record.Outcome != issue.OutcomeMet {
			r.keepWork(ctx, startingCommit)
		}
	}()

	if update, err := r.prepare(ctx, started, applied); update != nil || err != nil {
		return update, err
	}
	c.Save(deliveryKey, r.state)
	if err := r.runRounds(ctx, slot, started); err != nil {
		return r.record(ctx, r.res.record, err)
	}
	update, committed, err := r.result(ctx)
	settled = committed
	return update, err
}

// startFromKeptWork gives the attempt what an unfinished predecessor left, and
// reports whether that was applied to the worktree.
func (r *authorship) startFromKeptWork(ctx context.Context) bool {
	n, dir := r.o.Issue.Number, r.d.work.Dir()
	applied, patch, err := r.git.Restore(ctx, dir, n)
	if err != nil {
		r.log.Warn("restore kept work", "issue", n, "err", err)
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
		r.state.StartingTree, err = r.git.WorktreeTree(ctx, dir)
		if err != nil {
			r.log.Warn("record starting tree for kept work", "issue", n, "err", err)
		}
	}
	return applied
}

func (r *authorship) keepWork(ctx context.Context, startingCommit string) {
	n, dir, startingTree := r.o.Issue.Number, r.d.work.Dir(), r.state.StartingTree
	// Give large snapshots time to finish even after the attempt is cancelled.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()
	var err error
	if startingTree == "" {
		err = r.git.Keep(ctx, dir, n, startingCommit)
	} else {
		var tree string
		tree, err = r.git.WorktreeTree(ctx, dir)
		// When the prior work was available only as a patch, an unchanged
		// checkout has nothing to replace that snapshot with.
		if err == nil && tree != startingTree {
			err = r.git.KeepTree(ctx, dir, n, tree, startingCommit)
		}
	}
	if err != nil {
		r.log.Warn("keep work", "issue", n, "err", err)
	}
}

// prepare loads the shell and, for a fresh attempt, runs the prepare command.
// An update says that the attempt ended here.
func (r *authorship) prepare(ctx context.Context, started time.Time, applied bool) (issue.Update, error) {
	n, work, conflicted := r.o.Issue.Number, r.d.work, r.state.Conflicted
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
			r.log.Info("conflicted tree does not load; starting in the base's environment", "issue", n)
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
		r.log.Info("prepare failed on the conflicted tree", "issue", n, "report", proc.LastLines(failure, 3))
		return nil, nil
	}
	rec := issue.Attempt{
		Role: r.o.AuthorRole(), Profile: r.d.profile, Outcome: issue.OutcomeFailed,
		Detail: issue.PrepareFailedPrefix + proc.LastLines(failure, 3), EnvID: work.EnvID(), Started: started, Resumed: r.d.resume != "",
	}
	r.c.Stamp(&rec)
	return issue.Completed{rec}, nil
}

// runRounds has the author work until its checks pass or the attempt ends.
func (r *authorship) runRounds(ctx context.Context, slot jobs.Slot, started time.Time) error {
	cfg, o, d, st, work := r.cfg(), r.o, r.d, r.state, r.d.work
	n := o.Issue.Number

	var fixerFailure string
	var priorInvestigation *issue.Attempt
	if o.Spike() && o.PR != nil {
		priorInvestigation = o.Ledger.Author(o.PR.Head.SHA, config.RoleInvestigator)
	}
	// What a resumed session had already used when this attempt took it over.
	baseline := o.Ledger.SessionBaseline(d.resume)

	rs := rounds{
		max:     cfg.Limits.Rounds,
		role:    o.AuthorRole(),
		reloads: cfg.Limits.Reloads,
		reload: func(tools []string) (string, error) {
			return reloadEnvironment(ctx, work, tools)
		},
		attempt: func(rec *issue.Attempt, turn agentTurn) (agentRun, error) {
			reply, err := slot.Ask(ctx, work, rec, jobs.Turn{
				Text: turn.text, Session: turn.resume, Fresh: turn.freshBrief, Files: st.Files,
				Progress: turn.progress, Baseline: baseline,
			})
			return runOf(reply), err
		},
		halt: r.halt,
		check: func() (bool, string, error) {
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
			if report, err := r.text.outsidePaths(ctx, work.Dir(), o.AuthorRole()); err != nil || report != "" {
				return false, report, err
			}
			if o.Spike() {
				var report string
				r.reportPath, report, err = r.spikeReport(ctx, work.Dir(), n)
				if err != nil || report != "" {
					return false, report, err
				}
				if priorInvestigation != nil && !slices.EqualFunc(priorInvestigation.Followups, r.investigation.Followups, func(a, b issue.Followup) bool {
					return a.Key == b.Key && a.Kind == b.Kind && a.Title == b.Title && a.Body == b.Body &&
						slices.Equal(a.Blocks, b.Blocks) && slices.Equal(a.After, b.After)
				}) {
					// Review is keyed to the commit. A revised filing must be visible in the report diff.
					changed, err := r.git.ChangedFrom(ctx, work.Dir(), "HEAD", ":(literal)"+r.reportPath)
					if err != nil {
						return false, "", err
					}
					if len(changed) == 0 {
						return false, spikeFollowupReportInstruction, nil
					}
				}
			}
			passed, report, err := work.Check(ctx, st.Conflicted, false)
			if passed || err != nil || !o.Design() {
				return passed, report, err
			}
			// A design's failed check is mechanical, such as a broken link, so
			// the fixer gets it once; the designer never does.
			brief, err := r.text.checkFixBrief(ctx, o, report)
			if err != nil {
				return false, "", err
			}
			st.DesignFix = &suspendedDesignFix{Brief: brief, Report: report}
			return r.fixDesign(ctx, slot, &fixerFailure)
		},
		giveUp:    func() string { return fixerFailure },
		canResume: r.canResume,
	}
	limit := cfg.Limits.AuthorFollowUps
	if o.Design() {
		limit = cfg.Limits.FiledDrafts
	}
	rs.validate = func(res implementerResult, _ json.RawMessage) (string, error) {
		return r.text.checkResultDrafts(ctx, n, o.AuthorRole(), res.Drafts, limit, nil)
	}
	if o.Spike() {
		rs.refusalRound = true
		rs.validate = func(_ implementerResult, raw json.RawMessage) (string, error) {
			return r.validateInvestigation(ctx, raw)
		}
	}
	if o.AuthorRole() == config.RoleImplementer {
		rs.decisionWork = work.Dir()
		template := cfg.Templates[config.RoleImplementer]
		// A result that breaks the template goes back for one repair, as one
		// that breaks the drafts rules does.
		rs.decode = func(raw json.RawMessage) (implementerResult, []string) {
			return decodeImplementer(template, raw, o.AuthorDrafts())
		}
		rs.refusalRound = true
		rs.handover = func(rec *issue.Attempt) (issue.Need, bool, error) {
			// Checkpoint directly into the attempt that will be completed,
			// including usage from any interrupted handover launch.
			reply, err := slot.Ask(ctx, work, rec, jobs.Turn{
				Text: handoverBrief, Session: rec.Session, Files: st.Files, Baseline: baseline,
				Timeout: cfg.Limits.HandoverTimeout.Duration, Schema: template.Schema(),
			})
			if errors.Is(err, jobs.ErrSuspended) {
				return issue.Need{}, false, err
			}
			if err != nil || reply.Outcome != "" {
				return issue.Need{}, false, nil
			}
			result, problems := decodeImplementer(template, reply.Result, nil)
			if len(problems) > 0 {
				return issue.Need{}, false, nil
			}
			return result.Need, result.Status == issue.OutcomeStopped && result.Need.Kind == issue.NeedHandover &&
				len(validateNeed(rs.role, result.Need)) == 0, nil
		}
	}
	var err error
	r.res, err = rs.run(issue.Attempt{
		Role: o.AuthorRole(), Profile: d.profile, EnvID: work.EnvID(), Started: started, PlanStarted: o.PlanScope(), Resumed: d.resume != "",
		ContinuesCodeHead: o.PR != nil && !o.Spike() && !o.DesignReview(),
	}, st.Brief, d.resume)
	return err
}

// fixDesign runs the fixer on the failure the state holds. Its finished attempt
// is recorded with the designer's; an unfinished one is left to the loop.
func (r *authorship) fixDesign(ctx context.Context, slot jobs.Slot, failure *string) (bool, string, error) {
	o, work, phase := r.o, r.d.work, r.state.DesignFix
	rec, _, err := r.mechanic.attempt(ctx, slot, o, work, mechanicalTask{
		role: config.RoleFixer, brief: phase.Brief,
		check: func() (bool, string, error) {
			if report, err := r.text.outsidePaths(ctx, work.Dir(), o.AuthorRole()); err != nil || report != "" {
				return false, report, err
			}
			return work.Check(ctx, r.state.Conflicted, true)
		},
	})
	if err == nil || !jobs.Stopping(ctx, err) {
		r.embedded = append(r.embedded, rec)
	}
	if err == nil && rec.Outcome != issue.OutcomeDone {
		*failure = fmt.Sprintf("the fixer could not make the checks pass: %s", proc.LastLines(rec.Detail, 3))
	}
	if !errors.Is(err, jobs.ErrSuspended) {
		r.state.DesignFix = nil
	}
	return rec.Outcome == issue.OutcomeDone, phase.Report, err
}

func (r *authorship) validateInvestigation(ctx context.Context, raw json.RawMessage) (string, error) {
	r.investigation = investigatorResult{}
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
		drafts[i] = followupDraft(f, nil, f.Blocks)
	}
	report, err := r.text.checkResultDrafts(ctx, r.o.Issue.Number, r.o.AuthorRole(), drafts, 5, nil)
	return strings.ReplaceAll(report, "drafts", "follow-ups"), err
}

// record ends the attempt without a delivery. Once a model has run, every way
// out records the attempt, so its spend counts and the attempt limit holds even
// when kindling's own step fails.
func (r *authorship) record(ctx context.Context, rec issue.Attempt, err error) (issue.Update, error) {
	n := r.o.Issue.Number
	if jobs.Stopping(ctx, err) {
		if errors.Is(err, jobs.ErrSuspended) && r.res.report != "" {
			r.text.writeLastReport(n, r.res.report)
		}
		return nil, err
	}
	if err != nil {
		rec.Outcome, rec.Detail = issue.OutcomeFailed, err.Error()
	}
	r.text.writeLastReport(n, r.res.report)
	return issue.Completed(append(r.embedded, rec)), err
}

// result commits a finished result and returns its delivery. committed says
// that nothing is left for the worktree to keep.
func (r *authorship) result(ctx context.Context) (update issue.Update, committed bool, err error) {
	o, st, work, res := r.o, r.state, r.d.work.Dir(), r.res
	n, rec := o.Issue.Number, res.record
	end := func(err error) (issue.Update, bool, error) {
		update, err := r.record(ctx, rec, err)
		return update, false, err
	}
	if rec.Outcome == issue.OutcomeMet {
		if err := r.met.check(ctx, work, res.result.Met, &rec); err != nil {
			return end(err)
		}
		return end(nil)
	}
	if rec.Outcome != issue.OutcomeDone {
		return end(nil)
	}

	msg, err := commitMessage(ctx, res.result.CommitSubject, res.result.CommitBody, n)
	if err != nil {
		return end(err)
	}
	unpublished, err := r.git.Commit(ctx, work, msg)
	drafts := res.result.Drafts
	if err == nil && unpublished == "" && o.Design() && o.PR != nil &&
		issue.RenderDrafts(rec.Role, issue.AttemptDrafts{Drafts: drafts}) != issue.RenderDrafts(rec.Role, issue.AttemptDrafts{Drafts: o.AuthorDrafts()}) {
		unpublished, err = r.git.CommitEmpty(ctx, work, msg)
	}
	if err != nil {
		return end(err)
	}
	if unpublished != "" {
		// Settlement drops kept work only when the ref names the pushed commit.
		if err := r.git.SetKept(context.WithoutCancel(ctx), n, unpublished); err != nil {
			r.log.Warn("keep work", "issue", n, "err", err)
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
		if !kept || res.result.Status != "done" {
			rec.Outcome, rec.Detail = issue.OutcomeNoChanges, "reported done without changing any file"
			return failed(nil)
		}
		head, rec.Unchanged = st.Expected, true
	}
	message, err := r.git.CommitMessage(ctx, work, head)
	if err != nil {
		return failed(err)
	}
	// The ledger records delivery before the pull request is opened or
	// updated, so reconcile can finish that write without running the author
	// again.
	rec.Head = head
	if rec.Role == config.RoleImplementer {
		rec.Decisions = res.result.Decisions
		rec.Consolidated = res.result.Consolidated
	}
	if o.Spike() {
		rec.Answer, rec.Followups = r.investigation.Answer, r.investigation.Followups
		rec.Dependants, rec.Report = st.Dependants, r.reportPath
		rec.Detail = res.result.Summary
		drafts = nil
	}
	staged := issue.Delivery{
		Batch: append(r.embedded, rec), Final: len(r.embedded), Expected: st.Expected, Drafts: drafts,
		Open: &issue.PullRequestText{Title: deliveryPRTitle(message), Summary: res.result.Summary},
	}
	if kept {
		staged.KeptPR = o.PR.Number
	}
	return staged, true, nil
}

func spikeReportPattern(n int) string {
	return fmt.Sprintf(":(glob)docs/spikes/%d-*.md", n)
}

func (a *author) spikeReport(ctx context.Context, work string, n int) (path, report string, err error) {
	paths, err := a.git.ChangedFrom(ctx, work, a.base(), spikeReportPattern(n))
	if err != nil {
		return "", "", err
	}
	if len(paths) != 1 {
		return "", fmt.Sprintf("Add or change exactly one report at docs/spikes/%d-<slug>.md. Found %d matching files: %q.", n, len(paths), paths), nil
	}
	return paths[0], "", nil
}
