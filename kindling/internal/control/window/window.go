// Package window is the repository's spread review over windows of first-parent
// commits. It owns the cursor, the pending review and its stages (reserved,
// asked, validated, filed), what each window measured and cost, whether its
// findings were corrected, the schema of the document that holds these and what
// status reports of it. The loop decides when it runs and lends it a slot and a
// checkout, filing files its drafts and control/spreadissue
// renders them. The loop picks no issue for it, so it is no jobs.Job.
//
// It never imports control or a job package.
package window

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

const windowDispatchLimit = 3

const windowInterruptionLimit = 3

// Controller reviews the default branch over windows of first-parent commits.
// It borrows a jobs.Context to run the review.
type Controller struct {
	cfg     func() *config.Config
	base    func() string
	branch  func() string
	repo    string
	log     *slog.Logger
	mirror  mirror
	store   Store
	records records
	tracker tracker
	trusts  func(login string) bool
	filing  filer
	borrow  Borrow
}

type mirror interface {
	Sync(ctx context.Context) error
	Mirror() string
	GitOutput(ctx context.Context, dir, index string, stdin []byte, args ...string) ([]byte, error)
}

// records reads what the issues' documents hold of merged work.
type records interface {
	Load(n int) (issue.Document, error)
	FiledMerges() ([]store.FiledMerges, error)
}

type tracker interface {
	Items(ctx context.Context, since time.Time) ([]github.Issue, error)
	Issue(ctx context.Context, n int) (github.Issue, error)
	PR(ctx context.Context, n int) (*github.PR, error)
	MergedPRs(ctx context.Context) ([]github.PR, error)
	MergedClosingPRs(ctx context.Context, n int) ([]github.PR, error)
}

type filer interface {
	File(ctx context.Context, source, home int, note string, drafts []issue.Draft, hooks ...filing.Hooks) ([]filing.Standing, error)
	OpenIssue(ctx context.Context, n int) (github.Issue, string, error)
}

// Borrow publishes a review to status and lends it the loop's services until
// done is called.
type Borrow func() (c jobs.Context, showStep func(string) func(), done func())

// Deps is what a Controller is built from. Every field must be set.
type Deps struct {
	Config  func() *config.Config
	Base    func() string // the ref of the default branch
	Branch  func() string // the name of the default branch
	Repo    string        // owner/name
	Log     *slog.Logger
	Mirror  mirror
	Store   Store
	Records records
	Tracker tracker
	Trusts  func(login string) bool
	Filing  filer
	Borrow  Borrow
}

// New returns the window review.
func New(d Deps) *Controller {
	return &Controller{
		cfg:     d.Config,
		base:    d.Base,
		branch:  d.Branch,
		repo:    d.Repo,
		log:     d.Log,
		mirror:  d.Mirror,
		store:   d.Store,
		records: d.Records,
		tracker: d.Tracker,
		trusts:  d.Trusts,
		filing:  d.Filing,
		borrow:  d.Borrow,
	}
}

// windowLevels drops the support, which is rebuilt from the pinned history.
func windowLevels(signals []spread.Signal) []spread.Signal {
	levels := slices.Clone(signals)
	for i := range levels {
		levels[i].Support, levels[i].Groups = nil, nil
	}
	return levels
}

// nextWindowEnd uses first-parent order, ignoring branch commits and refusing
// to advance a cursor until a complete evaluation can be checkpointed.
func nextWindowEnd(history []string, doc Document, settings spread.Settings) (end string, steps int, gap bool) {
	if len(history) <= settings.Window {
		return "", 0, false
	}
	if doc.Cursor == "" {
		return history[0], settings.Window, false
	}
	at := slices.Index(history, doc.Cursor)
	if at < 0 {
		return history[0], settings.Stride, true
	}
	// A larger configured window may need more history than existed at the
	// next stride. Start at the first stride that can supply a full window.
	steps = settings.Stride
	for len(history)-1-at+steps < settings.Window {
		steps += settings.Stride
	}
	if at < steps {
		return "", 0, false
	}
	return history[at-steps], steps, false
}

// Reconcile resumes the pending review, or advances the cursor and reviews
// what that reserves. Repeating it is safe: each stage is stored before the
// next one starts. Calls must not overlap.
func (r *Controller) Reconcile(ctx context.Context) error {
	doc, err := r.store.Load()
	if err != nil {
		return err
	}
	// The cursor stays at a pending review's end until it settles. A delayed
	// answer therefore applies to the keys it was asked about, and the next
	// advance carries the result over any later moves.
	if doc.Pending != nil {
		return r.resume(ctx, doc)
	}
	if err := r.Reserve(ctx); err != nil {
		return err
	}
	doc, err = r.store.Load()
	if err != nil || doc.Pending == nil {
		return err
	}
	return r.resume(ctx, doc)
}

// Reserve advances the cursor and reserves the review of what now ends there,
// without dispatching it. It does nothing while a review is pending.
func (r *Controller) Reserve(ctx context.Context) error {
	doc, err := r.store.Load()
	if err != nil || doc.Pending != nil {
		return err
	}
	cfg := r.cfg()
	if err := cfg.Spread.Validate(); err != nil {
		return err
	}
	// Read the mirror outside the issue resync lock.
	syncCtx, cancel := context.WithTimeout(ctx, time.Minute)
	err = r.mirror.Sync(syncCtx)
	cancel()
	if err != nil {
		return err
	}
	git := r.historyGit(ctx)
	if err := gitdiff.RequireFullHistory(git); err != nil {
		return err
	}
	raw, err := git("rev-list", "--first-parent", r.base())
	if err != nil {
		return err
	}
	history := strings.Fields(string(raw))
	end, steps, gap := nextWindowEnd(history, doc, cfg.Spread)
	paths := windowPaths(cfg.Architecture)
	if len(history) == 0 {
		return nil
	}
	if err := r.scanCorrections(ctx, &doc, history, cmp.Or(end, history[0]), cfg.Spread, paths); err != nil {
		return err
	}
	// Only the window worker writes corrections and dispositions. Keep the
	// observation and crossing changes in the same checkpoint as the cursor.
	saveCorrections := func(d *Document) {
		d.Corrections, d.Dispositions = doc.Corrections, doc.Dispositions
		d.ImportedWindowCorrections = doc.ImportedWindowCorrections
	}
	if end == "" {
		return r.store.Edit(func(d *Document) {
			saveCorrections(d)
			d.settleCorrections(true)
		})
	}
	if gap {
		r.log.Warn("spread history lost its cursor", "cursor", doc.Cursor, "end", end)
	}
	if _, seen := doc.Summaries[end]; seen {
		names, err := r.translation(ctx, doc, end, steps, gap, paths, nil)
		if err != nil {
			return err
		}
		return r.store.Edit(func(d *Document) {
			saveCorrections(d)
			d.advance(end, steps, names)
			d.settleCorrections(true)
			if gap {
				summary := d.Summaries[end]
				summary.Gap = true
				d.Summaries[end] = summary
			}
		})
	}
	w, err := r.measureHistory(ctx, end, cfg.Spread, paths)
	if err != nil {
		return err
	}
	names, err := r.translation(ctx, doc, end, steps, gap, paths, w.Changes)
	if err != nil {
		return err
	}
	all, err := r.tracker.Items(ctx, time.Time{})
	if err != nil {
		return err
	}
	open := map[int]bool{}
	for _, i := range all {
		open[i.Number] = i.State == "open" && i.PullRequest == nil
	}
	// The cursor, the names relative to it and the selection become visible
	// atomically before dispatch.
	return r.store.Edit(func(d *Document) {
		reset := d.Settings.Window != cfg.Spread.Window || !samePathClasses(d.Paths, paths)
		saveCorrections(d)
		d.advance(end, steps, names)
		d.Settings, d.Paths = cfg.Spread, paths
		if reset {
			for id, k := range d.Dispositions {
				// The issue link survives the change in measurement basis.
				if k.Key.Active() {
					k.Disposition = spread.Disposition{Issue: k.Issue}
					d.Dispositions[id] = k
				}
			}
		}
		d.settleCorrections(false)
		state := map[spread.Key]spread.Disposition{}
		for _, k := range d.Dispositions {
			if k.Key.Active() && k.Correction != "" {
				open[k.Issue] = true
			}
			state[k.Key] = k.Disposition
		}
		selected, deferred := spread.SelectCrossings(w.Signals, state, func(n int) bool { return open[n] }, d.Sequence)
		for key, disposition := range state {
			id := ID(key)
			k := d.Dispositions[id]
			k.Key, k.Disposition = key, disposition
			d.Dispositions[id] = k
		}
		d.settleCorrections(true)
		whole := w.Summary()
		summary := Summary{Sequence: d.Sequence, Settings: cfg.Spread, Paths: paths, Deferred: deferred, Gap: gap, Files: whole.Files, Coverage: &whole.Cost}
		for _, change := range w.Changes {
			if row, ok := change.Movement(); ok {
				summary.Movement = append(summary.Movement, row)
			}
		}
		summary.Selected = windowLevels(selected)
		summary.Qualifying = map[spread.Measure]int{}
		if len(selected) != 0 {
			summary.Findings = map[string]spread.Finding{}
			for _, signal := range selected {
				summary.Findings[ID(signal.Key)] = w.Finding(signal)
				summary.Measurements = append(summary.Measurements, measurementRow(w, signal))
			}
		}
		for _, signal := range w.Signals {
			summary.Qualifying[signal.Key.Measure]++
			if signal.Key.Unit || signal.Key.Measure == spread.GainSet {
				if _, selected := summary.Findings[ID(signal.Key)]; !selected {
					summary.Measurements = append(summary.Measurements, measurementRow(w, signal))
				}
			}
			if signal.Key.Unit {
				signal.Support, signal.Groups = nil, nil
				summary.Units = append(summary.Units, signal)
			}
		}
		if d.Summaries == nil {
			d.Summaries = map[string]Summary{}
		}
		d.Summaries[end] = summary
		if len(selected) > 0 {
			d.Pending = &Review{End: end, Selected: summary.Selected}
		}
	})
}

func (r *Controller) resume(ctx context.Context, doc Document) error {
	c, showStep, done := r.borrow()
	defer done()

	p := doc.Pending
	if p.Validated {
		if err := ctx.Err(); err != nil {
			return err
		}
		return r.file(ctx, showStep, doc)
	}
	if p.Attempt != nil && p.RepairSession == "" {
		// A launch with neither a recorded result nor a recorded interruption
		// has an unknown outcome, so settle it without asking again.
		rec := *p.Attempt
		if len(p.Raw) == 0 || string(p.Raw) == "null" {
			rec.Outcome, rec.Detail, rec.Refused = ledger.OutcomeFailed, "window review started and left no recorded result", false
			return r.fail(rec)
		}
		result, drafts, problems := validateWindow(p, p.Raw)
		if len(problems) != 0 {
			rec.Outcome, rec.Detail, rec.Refused = ledger.OutcomeFailed, "window review result refused: "+strings.Join(problems, "; "), true
			return r.fail(rec)
		}
		if result.Status == "stopped" {
			rec.Stop(result.Need)
			return r.fail(rec)
		}
		rec.Outcome = ledger.OutcomeStructured
		if err := r.checkpoint(rec, result.SpreadAnswers, drafts); err != nil {
			return err
		}
	} else {
		brief, evidence, err := r.brief(ctx, doc)
		if err != nil {
			if ctx.Err() == nil {
				return r.undispatched(err)
			}
			return err
		}
		if p.RepairSession == "" {
			p.Evidence = evidence
			if err := r.store.Edit(func(d *Document) {
				d.Pending.Evidence = evidence
				d.Summaries[p.End] = doc.Summaries[p.End]
			}); err != nil {
				return err
			}
		}
		if err := c.WithSlot(ctx, func(slot jobs.Slot) error {
			return r.judge(ctx, c, slot, doc, brief)
		}); err != nil {
			slotTaken := ctx.Err() == nil && sched.Interrupted(err)
			if slotTaken || jobs.Draining(ctx) {
				if storeErr := r.recordInterruption(err); storeErr != nil {
					return errors.Join(err, storeErr)
				}
				return err
			}
			var undispatched windowUndispatched
			if ctx.Err() == nil && errors.As(err, &undispatched) {
				return r.undispatched(undispatched.err)
			}
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	doc, err := r.store.Load()
	if err != nil || doc.Pending == nil {
		return err
	}
	return r.file(ctx, showStep, doc)
}

// Moving the stored launch and clearing Attempt in one edit ensures a repeat
// sees no launch to count. The dispositions retain their age and retry time.
func (r *Controller) recordInterruption(cause error) error {
	return r.store.Edit(func(d *Document) {
		p := d.Pending
		if p == nil || p.Attempt == nil || p.RepairSession != "" {
			return
		}
		p.Interrupted, p.Attempt, p.Raw = p.Attempt, nil, nil
		p.Interrupted.Detail = "window review interrupted: " + cause.Error()
		p.Interruptions++
		if p.Interruptions >= windowInterruptionLimit {
			p.Interrupted.Outcome = ledger.OutcomeFailed
			p.Interrupted.Detail = fmt.Sprintf("window review interrupted %d times (%v). Candidates are eligible at the next window", p.Interruptions, cause)
			summary := d.Summaries[p.End]
			summary.Attempt = p.Interrupted
			d.Summaries[p.End] = summary
			d.Pending = nil
		}
	})
}

// Count failed preparation passes durably. A crash before or after this edit
// only shifts which pass reaches the limit, including a crash before fail.
func (r *Controller) undispatched(err error) error {
	var failed *ledger.Attempt
	if storeErr := r.store.Edit(func(d *Document) {
		p := d.Pending
		p.Undispatched++
		p.UndispatchedErr = err.Error()
		if p.Undispatched >= windowDispatchLimit {
			rec := ledger.Attempt{Role: config.RoleArchitecture, Head: p.End, Started: time.Now()}
			if p.RepairSession != "" {
				rec = *p.Attempt
			} else if p.Interrupted != nil {
				rec = *p.Interrupted
			} else if profiles := r.cfg().Roles[config.RoleArchitecture].Profiles; len(profiles) > 0 {
				// The role may have been disabled by a configuration reload.
				rec.Profile = profiles[0]
			}
			rec.Outcome, rec.Detail = ledger.OutcomeFailed, "window review not dispatched: "+p.UndispatchedErr
			failed = &rec
		}
	}); storeErr != nil {
		return storeErr
	}
	if failed != nil {
		return r.fail(*failed)
	}
	return err
}

type windowUndispatched struct{ err error }

func (e windowUndispatched) Error() string { return e.err.Error() }
func (e windowUndispatched) Unwrap() error { return e.err }

func (r *Controller) judge(ctx context.Context, c jobs.Context, slot jobs.Slot, doc Document, brief string) error {
	p := doc.Pending
	profiles := r.cfg().Roles[config.RoleArchitecture].Profiles
	if len(profiles) == 0 {
		return nil
	}
	setup, cancel := context.WithTimeout(ctx, r.cfg().Limits.AttemptTimeout.Duration)
	work, err := r.checkout(setup, c, p.End)
	cancel()
	if err != nil {
		return windowUndispatched{err}
	}
	rec := ledger.Attempt{Role: config.RoleArchitecture, Profile: profiles[0], Head: p.End, Started: time.Now()}
	switch {
	case p.RepairSession != "":
		// Keep the profile and cumulative session usage that priced the
		// original answer. Ask only for its correction.
		rec = *p.Attempt
	case p.Interrupted != nil:
		rec = *p.Interrupted
		rec.Profile = profiles[0]
	}
	rec.EnvID = work.EnvID()
	rec.Outcome, rec.Detail = "", ""
	var result windowResult
	var drafts []issue.Draft
	read := func(run jobs.Reply) ([]string, error) {
		rec.Outcome, rec.Detail = run.Outcome, run.Detail
		if run.Outcome != "" {
			return nil, nil
		}
		var problems []string
		result, drafts, problems = validateWindow(p, run.Result)
		return problems, nil
	}
	turn := jobs.Turn{
		Text:         brief,
		Schema:       json.RawMessage(windowSchema),
		Once:         true,
		Instructions: &jobs.Instructions{Text: windowInstructions},
	}
	reply := jobs.Reply{Result: p.Raw, Session: p.RepairSession}
	if p.RepairSession == "" {
		reply, err = slot.Ask(ctx, work, &rec, turn)
		if err != nil {
			return err
		}
	}
	problems, err := read(reply)
	if err != nil {
		return err
	}
	if err := jobs.AskRepair(ctx, slot, work, &rec, turn, "review", reply, problems, read); err != nil {
		if jobs.Draining(ctx) {
			// Launch preparation can report a command error when the drain
			// stops it. Keep the first answer even if a repair grant had
			// replaced it. The same attempt owns its spend on every repeat.
			return errors.Join(err, r.store.Edit(func(d *Document) {
				d.Pending.Attempt, d.Pending.Raw, d.Pending.RepairSession = &rec, reply.Result, reply.Session
			}))
		}
		return err
	}
	if rec.Outcome != "" || result.Status != "done" {
		if rec.Outcome == "" {
			rec.Stop(result.Need)
		}
		return r.fail(rec)
	}
	rec.Outcome = ledger.OutcomeStructured
	return r.checkpoint(rec, result.SpreadAnswers, drafts)
}

// checkout opens the window's end. Unlike a job's, its shell has no fallback:
// there is no diff for a review of the branch to explain the failure with.
func (r *Controller) checkout(ctx context.Context, c jobs.Context, rev string) (jobs.Work, error) {
	work, err := c.Checkout(ctx, rev, false)
	if err != nil {
		return nil, err
	}
	report, err := work.Shell(ctx, false)
	if err == nil && report != "" {
		err = fmt.Errorf("window shell: %s", report)
	}
	return work, err
}

func (r *Controller) checkpoint(rec ledger.Attempt, answers []roles.SpreadAnswer, drafts []issue.Draft) error {
	return r.store.Edit(func(d *Document) {
		p := d.Pending
		p.Attempt, p.Answers, p.Drafts, p.Validated, p.Raw = &rec, answers, drafts, true, nil
		p.RepairSession = ""
	})
}

func (r *Controller) fail(rec ledger.Attempt) error {
	return r.store.Edit(func(d *Document) {
		summary := d.Summaries[d.Pending.End]
		summary.Attempt = &rec
		d.Summaries[d.Pending.End] = summary
		for _, c := range d.Pending.Selected {
			id := ID(c.Key)
			k := d.Dispositions[id]
			k.Fail(c.Level(), d.Sequence, d.Settings, Reason(rec.Detail))
			d.Dispositions[id] = k
		}
		d.Pending = nil
	})
}

func (r *Controller) file(ctx context.Context, showStep func(string) func(), doc Document) error {
	defer showStep("filing the window review")()
	p := doc.Pending
	if !p.Validated {
		return nil
	}
	bindings := map[string]int{}
	unfiled := map[string]string{}
	for _, a := range p.Answers {
		if a.CoveredBy == nil {
			continue
		}
		i, problem, err := r.filing.OpenIssue(ctx, *a.CoveredBy)
		if err != nil {
			return err
		}
		key := issue.SpreadReviewKey(a, p.End)
		if problem == "" && r.trusts(i.User.Login) && !issue.IsEpic(i) {
			bindings[key] = i.Number
		} else {
			unfiled[key] = "cited coverage is no longer admitted open work"
		}
	}
	stood, err := r.filing.File(ctx, 0, 0, "_Filed by kindling from a default-branch spread review._", p.Drafts)
	var refused filing.Refusal
	if errors.As(err, &refused) {
		for _, d := range p.Drafts {
			unfiled[d.Key] = refused.Error()
		}
	} else if err != nil {
		return err
	} else {
		for i, d := range p.Drafts {
			bindings[d.Key] = stood[i].Issue.Number
		}
	}
	return r.store.Edit(func(d *Document) {
		summary := d.Summaries[p.End]
		summary.Attempt, summary.Answers, summary.Unfiled = p.Attempt, p.Answers, unfiled
		d.Summaries[p.End] = summary
		for key, number := range bindings {
			d.bind(key, number)
		}
		for _, a := range p.Answers {
			key := issue.SpreadReviewKey(a, p.End)
			for _, citation := range a.Candidates {
				k := d.Dispositions[citation.Candidate]
				for _, c := range p.Selected {
					if c.Key != k.Key {
						continue
					}
					k.Judge(c.Level(), d.Settings, a.Reason)
					k.Issue = bindings[key]
					k.Correction = ""
					if k.Issue != 0 {
						finding, ok := summary.Findings[citation.Candidate]
						if !ok {
							finding = spread.Finding{Revision: p.End, Key: c.Key}
						}
						k.Correction = CorrectionID(p.End, citation.Candidate)
						if d.Corrections == nil {
							d.Corrections = map[string]Correction{}
						}
						d.Corrections[k.Correction] = Correction{Issue: k.Issue, Finding: finding, State: CorrectionOpen}
					}
					if a.CoveredBy != nil && k.Issue == 0 {
						// Closed cited matches await the next fresh observation.
						k.Next = spread.Level{}
					}
				}
				d.Dispositions[citation.Candidate] = k
			}
		}
		d.Pending = nil
	})
}
