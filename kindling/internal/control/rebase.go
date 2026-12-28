package control

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/sandbox"
)

// rebaseJob brings a PR onto its base without changing what it does, and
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
func (s *Kindling) rebaseJob(ctx context.Context, o observed, act action) error {
	n, from, base := o.issue.Number, o.pr.Head.SHA, s.defaultRef()
	work, err := s.jobCheckout(ctx, n, from)
	if err != nil {
		return err
	}
	sj, resuming := s.resumedWork(n)
	phase := suspendedRebase{Escalated: act.escalated}
	var conflicted []string
	var brief string
	var files map[string]string
	var env sandbox.Env
	if resuming {
		phase = *sj.Rebase
		conflicted, brief, files = sj.Conflicted, phase.Brief, phase.Files
	} else {
		restore := s.step(n, "rebasing")
		phase.Clean, err = s.ws.rebase(ctx, work, base)
		restore()
		if err != nil {
			return err
		}
		if !phase.Clean {
			patch, err := s.ws.diff(ctx, work, base)
			if err != nil {
				return err
			}
			if work, err = s.ws.checkout(ctx, n, base); err != nil {
				return err
			}
			if conflicted, err = s.ws.replay(ctx, work, from); err != nil {
				return err
			}
			// The replay starts on the default branch, so the author's brief
			// names prerequisites present in that checkout.
			if phase.Escalated {
				o.prerequisites = slices.Clone(o.prerequisites)
				for i := range o.prerequisites {
					if o.prerequisites[i].inHead, err = s.ws.contains(ctx, s.ws.mirror(), base, o.prerequisites[i].commit); err != nil {
						return err
					}
				}
			}
			if brief, err = s.conflictBrief(ctx, o, conflicted, phase.Escalated); err != nil {
				return err
			}
			files = map[string]string{"pr.patch": patch}
		}
	}
	clean := phase.Clean
	phase.Brief, phase.Files = brief, files
	s.mu.Lock()
	if j := s.running[n]; j != nil {
		j.snapshot.Work, j.snapshot.Rebase, j.snapshot.Conflicted = work, &phase, conflicted
		// A clean rebase never reaches the author, so its mechanical turns
		// must leave the author's replacement available.
		if phase.Clean && phase.Escalated {
			j.recovery = false
		}
	}
	s.mu.Unlock()
	if !clean && phase.Escalated {
		profile, _ := chooseAuthor(o.ledger, o.authorRole(), s.config().Roles[o.authorRole()].Profiles, s.canResume)
		d := delivery{work: work, expected: from, profile: profile, brief: brief, conflicted: conflicted, files: files}
		if o.spike() && !resuming {
			d.brief, d.dependants, err = s.investigateBrief(ctx, o, &fixInput{head: from, conflict: true, conflicted: conflicted}, profile)
			if err != nil {
				return err
			}
		}
		return s.withSlot(ctx, n, func() error { return s.deliver(ctx, o, d) })
	}

	// A conflicted tree is prepared only once it is resolved, because the
	// prepare command cannot parse a file that holds conflict markers.
	var unloadable string
	if clean || phase.Resolved != nil {
		env, unloadable, err = s.prepareJobWork(ctx, n, work)
	} else {
		// Conflict markers may prevent the changed shell from loading.
		env, _, err = s.loadEnv(ctx, n, work, false)
	}
	if err != nil {
		return err
	}
	// Once a model has run, every way out records it, so its spend counts.
	var recs []Attempt
	var rebased string
	record := func(err error) error {
		if stopping(ctx, err) {
			return err // shutting down; the next run starts from the store and GitHub
		}
		for _, r := range recs {
			if r.rewrote() {
				r.Head = ""
			}
			err = errors.Join(err, s.appendAttempt(ctx, n, r))
		}
		return err
	}

	if phase.Resolved != nil {
		recs = append(recs, *phase.Resolved)
		rebased = phase.Resolved.Head
	} else if !clean {
		message, err := s.ws.git(ctx, work, nil, "log", "-1", "--format=%B", from)
		if err != nil {
			return err
		}
		var rec Attempt
		err = s.withSlot(ctx, n, func() (err error) {
			rec, _, err = s.mechanical(ctx, o, config.RoleResolver, from, env, work, brief, false, files, func() (bool, string, error) {
				markers, err := conflictMarkers(work, conflicted)
				if err != nil || len(markers) == 0 {
					return err == nil, "", err
				}
				return false, "Conflict markers remain at:\n\n" + strings.Join(markers, "\n"), nil
			})
			return err
		})
		if err == nil && rec.Outcome == outcomeDone {
			if rec.Head, err = s.ws.commit(ctx, work, message); err == nil && rec.Head == "" {
				rec.Outcome, rec.Detail = outcomeFailed, "resolved without changing any file"
			}
		}
		// A resolution that cannot be prepared is the resolver's failure, so it
		// is recorded and the conflict goes to the implementer.
		if err == nil && rec.Outcome == outcomeDone {
			var report string
			if env, report, err = s.prepare(ctx, n, work); err == nil && report != "" {
				err = errors.New(report)
			}
		}
		if err != nil {
			if stopping(ctx, err) {
				return err
			}
			rec.Outcome, rec.Detail, rec.Head = outcomeFailed, err.Error(), ""
		}
		recs = append(recs, rec)
		// A resolution without a head sends the conflict to the implementer.
		if rec.Outcome != outcomeDone {
			return record(err)
		}
		rebased = rec.Head
		phase.Resolved = &rec
	} else {
		rebased, err = s.ws.head(ctx, work)
		if err != nil {
			return record(err)
		}
	}

	// A shell that does not load fails the checks the way a failing check does:
	// the fixer repairs it in the base's shell.
	passed, report := false, unloadable
	if phase.FixerTree == "" && unloadable == "" {
		passed, report, err = s.checkWork(ctx, n, &env, work, nil)
		if err != nil {
			return record(err)
		}
	}
	fixerWrote := false
	var followUps []draft
	if !passed {
		if phase.FixerTree == "" {
			phase.FixerBrief, err = s.rebaseFixBrief(ctx, o, clean, report)
			if err != nil {
				return record(err)
			}
			phase.FixerTree, err = s.ws.worktreeTree(ctx, work)
			if err != nil {
				return record(err)
			}
		}

		var rec Attempt
		var fixerChanged bool
		err = s.withSlot(ctx, n, func() (err error) {
			rec, followUps, err = s.mechanical(ctx, o, config.RoleFixer, rebased, env, work, phase.FixerBrief, false, nil, func() (bool, string, error) {
				// Only changes between the model's start and end count as
				// its work. Either check can also change the worktree.
				after, err := s.ws.worktreeTree(ctx, work)
				if err != nil {
					return false, "", err
				}
				fixerChanged = phase.FixerTree != after
				return s.checkReloaded(ctx, n, &env, work, nil)
			})
			return err
		})
		if err == nil && rec.Outcome != outcomeDone {
			err = s.ws.discard(ctx, work)
		}
		recs = append(recs, rec)
		if err != nil {
			return record(err)
		}
		fixerWrote = rec.Outcome == outcomeDone && fixerChanged
	}
	// What the fix commands or the fixer changed belongs to the PR's last
	// commit, whose message the merge takes.
	head, err := s.ws.amend(ctx, work)
	if err != nil {
		return record(err)
	}
	if clean {
		rebase := Attempt{Role: roleKindling, Outcome: outcomeRebased, Head: rebased, From: from, Started: time.Now()}
		if writer := o.ledger.writer(from); writer != nil {
			rebase.Profile = *writer
		}
		recs = append([]Attempt{rebase}, recs...)
	}
	final := 0
	// Identify the failed repair inside this batch before staging the push.
	// A zero identity distinguishes a delivery without a failed repair from
	// older records and prevents a later standalone fixer from matching it.
	recs[0].RebaseRepair = new(time.Time)
	if len(recs) > 1 && recs[1].Outcome != outcomeDone {
		recs[0].RebaseRepair = &recs[1].Started
	}
	if fixerWrote && head != rebased {
		final = len(recs) - 1
	} else {
		// Follow-ups belong to the fixer's change when it supplies the head.
		followUps = nil
	}
	recs[final].Head = head
	if err := s.pushDelivery(ctx, n, work, from, recs, final, followUps, nil); err != nil {
		return err
	}
	// Record the rebase before carrying the review. A stop between the two
	// leaves the author known and the review can be redone.
	s.log.Info("rebased", "issue", n, "from", shortSHA(from), "to", shortSHA(head), "resolved", !clean, "checks_passed", passed)
	if o.rereview || !clean || head != rebased || o.review == nil || o.review.Head != from {
		return nil
	}
	return s.carryReview(ctx, n, o.pr.Number, *o.review, head, "kindling rebased it onto the base without conflicts.")
}

// mechanical runs one agent attempt on work and then check, and returns its
// ledger entry, with outcome done only when check passed. A need that kindling
// can act on sends ordinary work to the implementer and drops a nit edit.
func (s *Kindling) mechanical(ctx context.Context, o observed, role, from string, env sandbox.Env, work, brief string,
	nit bool, files map[string]string, check func() (bool, string, error),
) (Attempt, []draft, error) {
	n := o.issue.Number
	profiles := s.config().Roles[role].Profiles
	profile := profiles[0]
	if !nit {
		profile = escalate(o.ledger, role, profiles, 0)
	}
	rec := Attempt{Role: role, Profile: profile, From: from, EnvID: env.ID, Started: time.Now(), Nit: nit}
	if nit {
		rec.PlanStarted = o.planScope()
		rec.PR = o.pr.Number
	}
	r := rounds{
		max:       1,
		role:      role,
		canResume: s.canResume,
		reloads:   s.config().Limits.Reloads,
		reload: func(tools []string) (string, error) {
			return s.reloadEnvironment(ctx, n, work, &env, tools)
		},
		attempt: func(rec *Attempt, turn agentTurn) (agentRun, error) {
			run, err := s.runAgent(ctx, n, rec, env, work, turn, rec.SessionUsage, files)
			if err == nil && run.progress != nil && run.progress.ReloadedResult != nil {
				// The replay returns the saved report. Restore the shell the
				// next turn will use, since this process started from HEAD.
				next, report, loadErr := s.loadEnv(ctx, n, work, true)
				if loadErr != nil {
					return run, loadErr
				}
				if report == "" {
					env = next
				}
			}
			return run, err
		},
		check: check,
		halt:  s.switchHalt,
	}
	if nit {
		r.reloads = 0
	}
	if role == config.RoleImplementer {
		template := s.config().Templates[role]
		r.decode = func(raw json.RawMessage) (implementerResult, []string) {
			return decodeImplementer(template, raw, nil)
		}
		r.refusalRound = true
	}
	// Only the fixer for an ordinary issue can add follow-ups. They
	// join those in force, so a key in force may not be reused.
	keeps := !nit && role == config.RoleFixer && !o.design() && !o.spike()
	if keeps {
		r.refusalRound = true
		r.validate = func(res implementerResult, _ json.RawMessage) (string, error) {
			return s.checkResultDrafts(ctx, n, role, res.Drafts, s.config().Limits.AuthorFollowUps, o.followUps)
		}
	}
	res, err := r.run(rec, brief, "")
	rec = res.record
	if (rec.Outcome == outcomeStopped && rec.Need != nil && (nit || rec.Need.Kind != needMaintainer)) ||
		(nit && rec.Outcome == outcomeMet) {
		rec.Outcome = outcomeNotMechanical
	}
	if err != nil && !stopping(ctx, err) {
		rec.Outcome, rec.Detail = outcomeFailed, err.Error()
	}
	if role == config.RoleImplementer && rec.Outcome == outcomeDone {
		rec.Decisions = res.result.Decisions
	}
	var drafts []draft
	if keeps && rec.Outcome == outcomeDone {
		drafts = res.result.Drafts
	}
	return rec, drafts, err
}
