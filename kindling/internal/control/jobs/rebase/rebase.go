// Package rebase brings a pull request onto its base, with a model resolving
// what conflicts and repairing what then fails the checks. When a pull request
// is rebased and how the result is pushed are not its decisions.
//
// It imports no other job, nothing of the loop and never control: only
// control/jobs, control/author, control/answers and packages that import no
// part of the loop.
package rebase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/proc"
)

// Job brings a PR onto its base without changing what it does, and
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
type Job struct {
	cfg       func() *config.Config
	base      func() string
	canResume func(profile string) bool
	log       *slog.Logger
	mechanic  *author.Mechanic
	author    *author.Author
	git       tree
	text      issueText
}

// tree is the Git that the rebase reads and writes.
type tree interface {
	Git(ctx context.Context, dir string, stdin []byte, args ...string) (string, error)
	Rebase(ctx context.Context, dir, onto string) (bool, error)
	Diff(ctx context.Context, dir, base string) (string, error)
	Checkout(ctx context.Context, n int, rev string) (string, error)
	Replay(ctx context.Context, dir, commit string) ([]string, error)
	Contains(ctx context.Context, dir, head, commit string) (bool, error)
	Mirror() string
	Head(ctx context.Context, work string) (string, error)
	CommitMessage(ctx context.Context, work, head string) (string, error)
	Commit(ctx context.Context, work, message string) (string, error)
	Uncommit(ctx context.Context, work, commit string) error
	WorktreeTree(ctx context.Context, work string) (string, error)
	Discard(ctx context.Context, dir string) error
	Amend(ctx context.Context, dir string) (string, error)
}

// issueText is what the briefs take from the loop's view of the issue.
type issueText interface {
	IssueText(ctx context.Context, o issue.Snapshot) (string, error)
	InvestigateBrief(ctx context.Context, o issue.Snapshot, fix *issue.Fix, profile string) (string, []int, error)
	WriteCarriedGroupFailures(ctx context.Context, b *brief.Brief, jobs []github.Job)
}

// New returns the rebase. base names the ref a change is rebased onto.
func New(
	cfg func() *config.Config, base func() string, canResume func(profile string) bool, log *slog.Logger,
	mechanic *author.Mechanic, author *author.Author, git tree, text issueText,
) *Job {
	return &Job{cfg: cfg, base: base, canResume: canResume, log: log, mechanic: mechanic, author: author, git: git, text: text}
}

const stateKey = "rebase"

// Once the resolver has committed, the fixer must continue from that commit
// without replaying the resolution. Its original tree detects fixer edits.
type state struct {
	Job         ledger.RebaseJob  `json:"job"`
	Clean       bool              `json:"clean"`
	Escalated   bool              `json:"escalated"`
	GroupFailed []github.Job      `json:"group_failed,omitempty"`
	Conflicted  []string          `json:"conflicted,omitempty"`
	Brief       string            `json:"brief,omitempty"`
	Files       map[string]string `json:"files,omitempty"`
	Resolved    *ledger.Attempt   `json:"resolved,omitempty"`
	FixerBrief  string            `json:"fixer_brief,omitempty"`
	FixerTree   string            `json:"fixer_tree,omitempty"`
}

// purpose is the grant purpose that the rebase's own attempts must carry, or ""
// to leave it to the loop. A clean rebase never reaches the author, so its
// turns must leave the author's ceiling replacement available.
func (st *state) purpose(o issue.Snapshot) string {
	switch {
	case !st.Clean || !st.Escalated:
		return ""
	case o.Ledger.CeilingRemainder() != nil:
		return ledger.PurposeCeilingRemainder
	}
	return ledger.GrantPurpose(ledger.Attempt{Role: config.RoleFixer})
}

// rebasing is one run of the rebase.
type rebasing struct {
	*Job
	c    jobs.Context
	o    issue.Snapshot
	work jobs.Work
	st   *state

	recs    []ledger.Attempt // what models did, which every way out records
	rebased string           // the head of the rebase, before any fix
}

// Run rebases the head of o's pull request and returns the push of what results.
func (j *Job) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	from := o.PR.Head.SHA
	work, err := c.Checkout(ctx, from, false)
	if err != nil {
		return nil, err
	}
	// The loop sends a conflict the resolver gave up on to the author.
	r := &rebasing{Job: j, c: c, o: o, work: work, st: &state{Escalated: o.Ledger.ResolverGaveUp(from)}}
	if !c.Resume(stateKey, r.st) {
		r.st.GroupFailed = o.RealGroupFailures
		if err := r.replay(ctx); err != nil {
			return nil, err
		}
	}
	c.Save(stateKey, r.st)
	if !r.st.Clean && r.st.Escalated {
		return r.escalate(ctx)
	}

	// A conflicted tree is prepared only once it is resolved, because the
	// prepare command cannot parse a file that holds conflict markers.
	var unloadable string
	if r.st.Clean || r.st.Resolved != nil {
		unloadable, err = work.Prepare(ctx)
	} else {
		// Conflict markers may prevent the changed shell from loading.
		_, err = work.Shell(ctx, false)
	}
	if err != nil {
		return nil, err
	}
	switch {
	case r.st.Resolved != nil:
		r.recs, r.rebased = []ledger.Attempt{*r.st.Resolved}, r.st.Resolved.Head
	case !r.st.Clean:
		if resolved, err := r.resolve(ctx); !resolved {
			return r.spent(ctx, err)
		}
	default:
		if r.rebased, err = j.git.Head(ctx, work.Dir()); err != nil {
			return nil, err
		}
	}
	return r.deliver(ctx, unloadable)
}

// replay rebases the head onto the base, or leaves its whole change on the base
// with conflict markers for a model to resolve.
func (r *rebasing) replay(ctx context.Context) (err error) {
	n, from, work := r.o.Issue.Number, r.o.PR.Head.SHA, r.work.Dir()
	base, err := r.git.Git(ctx, work, nil, "rev-parse", r.base()+"^{commit}")
	if err != nil {
		return err
	}
	r.st.Job = ledger.RebaseJob{Started: time.Now(), PR: r.o.PR.Number, From: from, Base: base}
	if r.st.Clean, err = r.git.Rebase(ctx, work, base); err != nil || r.st.Clean {
		return err
	}
	patch, err := r.git.Diff(ctx, work, base)
	if err != nil {
		return err
	}
	// The issue's worktree is replaced where it stands.
	if _, err = r.git.Checkout(ctx, n, base); err != nil {
		return err
	}
	if r.st.Conflicted, err = r.git.Replay(ctx, work, from); err != nil {
		return err
	}
	if r.st.Brief, err = r.conflictBrief(ctx); err != nil {
		return err
	}
	r.st.Files = map[string]string{"pr.patch": patch}
	return nil
}

// escalate has the author resolve the conflict the resolver could not.
func (r *rebasing) escalate(ctx context.Context) (issue.Update, error) {
	o, from := r.o, r.o.PR.Head.SHA
	profile, _ := author.Choose(o.Ledger, o.AuthorRole(), r.cfg().Roles[o.AuthorRole()].Profiles, r.canResume)
	d := author.Delivery{Work: r.work, Expected: from, Profile: profile, Brief: r.st.Brief, Conflicted: r.st.Conflicted, Files: r.st.Files}
	if o.Spike() && !author.Resuming(r.c) {
		if err := r.spikeBrief(ctx, &d); err != nil {
			return nil, err
		}
	}
	var update issue.Update
	err := r.c.WithSlot(ctx, func(slot jobs.Slot) (err error) {
		update, err = r.author.Deliver(ctx, r.c, slot, o, d)
		return err
	})
	return update, err
}

// spent records what models did when the rebase delivers no head.
func (r *rebasing) spent(ctx context.Context, err error) (issue.Update, error) {
	if jobs.Stopping(ctx, err) || len(r.recs) == 0 {
		return nil, err // the next run starts from the store and GitHub
	}
	rows := slices.Clone(r.recs)
	for i := range rows {
		if rows[i].Rewrote() {
			rows[i].Head = ""
		}
	}
	return issue.Completed(rows), err
}

// resolve has the resolver commit a resolution that can be prepared. Without
// one the conflict goes to the implementer.
func (r *rebasing) resolve(ctx context.Context) (bool, error) {
	from, work, conflicted := r.o.PR.Head.SHA, r.work, r.st.Conflicted
	message, err := r.git.CommitMessage(ctx, work.Dir(), from)
	if err != nil {
		return false, err
	}
	var rec ledger.Attempt
	err = r.c.WithSlot(ctx, func(slot jobs.Slot) (err error) {
		rec, _, err = r.mechanic.Attempt(ctx, slot, r.o, work, author.Task{
			Role:      config.RoleResolver,
			RebaseJob: &r.st.Job,
			From:      from,
			Brief:     r.st.Brief,
			Files:     r.st.Files,
			Check: func() (bool, string, error) {
				markers, err := gitws.ConflictMarkers(work.Dir(), conflicted)
				if err != nil || len(markers) == 0 {
					return err == nil, "", err
				}
				return false, "Conflict markers remain at:\n\n" + strings.Join(markers, "\n"), nil
			},
		})
		return err
	})
	if rec.Started.IsZero() {
		return false, err // no slot, so no attempt
	}
	rec.GroupFailed = r.st.GroupFailed
	if err == nil && rec.Outcome == ledger.OutcomeDone {
		if rec.Head, err = r.git.Commit(jobs.HardContext(ctx), work.Dir(), message); err == nil && rec.Head == "" {
			rec.Outcome, rec.Detail = ledger.OutcomeFailed, "resolved without changing any file"
		}
	}
	// A resolution that cannot be prepared is the resolver's failure.
	if err == nil && rec.Outcome == ledger.OutcomeDone {
		err = prepareResolution(ctx, work)
		if jobs.Draining(ctx) {
			// Replay the saved resolution and retry prepare from the staged edits.
			return false, errors.Join(ctx.Err(), r.git.Uncommit(jobs.HardContext(ctx), work.Dir(), rec.Head))
		}
	}
	if err != nil {
		if jobs.Stopping(ctx, err) {
			return false, err
		}
		rec.Outcome, rec.Detail, rec.Head = ledger.OutcomeFailed, err.Error(), ""
	}
	r.recs = append(r.recs, rec)
	if rec.Outcome != ledger.OutcomeDone {
		return false, err
	}
	r.rebased, r.st.Resolved = rec.Head, &rec
	return true, nil
}

// prepareResolution prepares the committed tree, even in a resumed job, and
// fails on a shell that does not load.
func prepareResolution(ctx context.Context, work jobs.Work) error {
	report, err := work.Shell(ctx, false)
	if err != nil {
		return err
	}
	if report != "" {
		return errors.New(report)
	}
	failure, err := work.Install(ctx)
	if err == nil && failure != "" {
		err = fmt.Errorf("prepare failed: %s", proc.LastLines(failure, 3))
	}
	return err
}

// deliver checks the rebased head, has the fixer repair a failure once, and
// returns the push of what results.
func (r *rebasing) deliver(ctx context.Context, unloadable string) (issue.Update, error) {
	n, from, o, st, work := r.o.Issue.Number, r.o.PR.Head.SHA, r.o, r.st, r.work

	// A shell that does not load fails the checks the way a failing check does:
	// the fixer repairs it in the base's shell.
	passed, report := false, unloadable
	var err error
	if st.FixerTree == "" && unloadable == "" {
		if passed, report, err = work.Check(ctx, nil, false); err != nil {
			return r.spent(ctx, err)
		}
		if passed && st.Resolved != nil && !o.Design() && !o.Spike() {
			// The committed resolution is the fallback if the fixer fails.
			account, refused, err := r.mechanic.RecheckOwnership(ctx, work.Dir(), st.Resolved.Ownership)
			if err != nil {
				return r.spent(ctx, err)
			}
			if refused != "" {
				passed, report = false, refused
			} else {
				r.recs[0].Ownership = account
			}
		}
	}
	fixerWrote := false
	var followUps []issue.Draft
	if !passed {
		if st.FixerTree == "" {
			if st.FixerBrief, err = r.fixBrief(ctx, report); err != nil {
				return r.spent(ctx, err)
			}
			if st.FixerTree, err = r.git.WorktreeTree(ctx, work.Dir()); err != nil {
				return r.spent(ctx, err)
			}
		}

		var rec ledger.Attempt
		var fixerChanged bool
		err = r.c.WithSlot(ctx, func(slot jobs.Slot) (err error) {
			rec, followUps, err = r.mechanic.Attempt(ctx, slot, o, work, author.Task{
				Role:      config.RoleFixer,
				RebaseJob: &st.Job,
				From:      r.rebased,
				Brief:     st.FixerBrief,
				Purpose:   st.purpose(o),
				Ownership: r.currentOwnership(),
				Check: func() (bool, string, error) {
					// Only changes between the model's start and end count as
					// its work. Either check can also change the worktree.
					after, err := r.git.WorktreeTree(ctx, work.Dir())
					if err != nil {
						return false, "", err
					}
					fixerChanged = st.FixerTree != after
					return work.Check(ctx, nil, true)
				},
			})
			return err
		})
		if rec.Started.IsZero() {
			return r.spent(ctx, err) // no slot, so no attempt
		}
		if err == nil && rec.Outcome != ledger.OutcomeDone {
			err = r.git.Discard(ctx, work.Dir())
		}
		r.recs = append(r.recs, rec)
		if err != nil {
			return r.spent(ctx, err)
		}
		fixerWrote = rec.Outcome == ledger.OutcomeDone && fixerChanged
	}
	// What the fix commands or the fixer changed belongs to the PR's last
	// commit, whose message the merge takes.
	head, err := r.git.Amend(jobs.HardContext(ctx), work.Dir())
	if err != nil {
		return r.spent(ctx, err)
	}
	recs := r.recs
	if st.Clean {
		row := ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeRebased, Head: r.rebased, From: from, Started: time.Now(), GroupFailed: st.GroupFailed}
		if !st.Job.Started.IsZero() {
			job := st.Job
			row.RebaseJob = &job
			row.Purpose = ledger.GrantPurpose(row)
			r.c.Stamp(&row)
		}
		if writer := o.Ledger.Writer(from); writer != nil {
			row.Profile = *writer
		}
		recs = append([]ledger.Attempt{row}, recs...)
	}
	final := 0
	// Identify the failed repair inside this batch before staging the push.
	// A zero identity distinguishes a delivery without a failed repair from
	// older records and prevents a later standalone fixer from matching it.
	recs[0].RebaseRepair = new(time.Time)
	if len(recs) > 1 && recs[1].Outcome != ledger.OutcomeDone {
		recs[0].RebaseRepair = &recs[1].Started
	}
	if fixerWrote && head != r.rebased {
		final = len(recs) - 1
	} else {
		// A successful fixer can correct the account without editing the tree.
		if len(recs) > 1 && recs[1].Outcome == ledger.OutcomeDone && recs[1].Ownership != nil {
			recs[0].Ownership = recs[1].Ownership
		}
		// Follow-ups belong to the fixer's change when it supplies the head.
		followUps = nil
	}
	recs[final].Head = head
	if recs[final].RebaseJob != nil {
		recs[final].RebaseJob.Final = true
	}
	var carry *issue.PushReview
	if !o.Rereview && st.Clean && head == r.rebased && o.Review != nil && o.Review.Head == from {
		carry = &issue.PushReview{PR: o.PR.Number, Source: *o.Review, Note: "kindling rebased it onto the base without conflicts."}
	}
	r.log.Info("rebased", "issue", n, "from", issue.ShortSHA(from), "to", issue.ShortSHA(head), "resolved", !st.Clean, "checks_passed", passed)
	return issue.Delivery{Batch: recs, Final: final, Expected: from, Drafts: followUps, Carry: carry}, nil
}
