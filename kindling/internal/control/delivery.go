package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// implementJob implements the issue, or fixes what CI or the review reported on
// the PR head.
func (s *Kindling) implementJob(ctx context.Context, j *job, o observed, act action) error {
	profile, resume := chooseAuthor(o.ledger, o.authorRole(), s.config().Roles[o.authorRole()].Profiles, s.canResume)
	_, resuming := j.resumedWork()
	if act.freshAuthor || o.suspended != nil && !resuming {
		// The observation predates settlement of the suspended attempt.
		// Its earlier successful session is no longer safe to resume.
		resume = ""
	}
	base, expected := s.defaultRef(), o.branchHead
	if act.fix != nil {
		base, expected = act.fix.head, act.fix.head
	} else {
		resume = "" // fresh work has nothing to continue
		if o.applyingPlan() && o.pr != nil {
			base, expected = o.pr.Head.SHA, o.pr.Head.SHA
		}
	}
	work, err := s.jobCheckout(ctx, j, base)
	if err != nil {
		return err
	}
	d := delivery{work: work, expected: expected, profile: profile, resume: resume}
	if resuming {
		return s.deliver(ctx, j, o, d)
	}
	if o.spike() {
		d.brief, d.dependants, err = s.investigateBrief(ctx, o, act.fix, profile)
	} else {
		if o.plan != nil && o.plan.Base != "" {
			head, err := s.ws.Head(ctx, work)
			if err != nil {
				s.log.Warn("read checkout head for plan history", "issue", o.issue.Number, "base", o.plan.Base, "err", err)
			} else {
				o.planHistory = s.planHistory(ctx, o.issue.Number, o.plan, head)
			}
		}
		d.brief, err = s.implementBrief(ctx, o, act.fix)
	}
	if err != nil {
		return err
	}
	return s.deliver(ctx, j, o, d)
}

// delivery is one author attempt on a prepared worktree.
type delivery struct {
	dependants []int
	work       string // the worktree, already at the attempt's starting point
	expected   string // the branch's commit the push must replace; "" when it must not exist
	profile    string
	resume     string
	brief      string
	// conflicted lists files that held conflict markers when the attempt
	// started; a marker left in one fails the checks.
	conflicted []string
	files      map[string]string // extra files for the launch folder
}

// deliver runs the issue's author with check-and-fix rounds and, if the checks
// pass, commits, pushes and opens or updates the pull request.
func (s *Kindling) deliver(ctx context.Context, j *job, o observed, d delivery) error {
	n := o.issue.Number
	started := time.Now()
	sj, resuming := j.resumedWork()
	first := d.brief
	var applied bool
	var startingTree string
	if resuming {
		first, d.conflicted, d.files, d.dependants = sj.Brief, sj.Conflicted, sj.Files, sj.Dependants
		d.expected, startingTree = sj.Expected, sj.StartingTree
	} else {
		var patch string
		var err error
		applied, patch, err = s.ws.Restore(ctx, d.work, n)
		if err != nil {
			s.log.Warn("restore kept work", "issue", n, "err", err)
		}
		if applied {
			first += "\n\nThe previous attempt's work is applied to /work, uncommitted; keep or revert any of it, guided by the handovers above."
		} else if patch != "" {
			d.files = maps.Clone(d.files)
			if d.files == nil {
				d.files = make(map[string]string)
			}
			d.files["kept.patch"] = patch
			first += "\n\nThe previous attempt's work did not apply to this starting point; it is in /launch/kept.patch."
			startingTree, err = s.ws.WorktreeTree(ctx, d.work)
			if err != nil {
				s.log.Warn("record starting tree for kept work", "issue", n, "err", err)
			}
		}
	}

	// A resumed worktree can already hold edits when cancellation arrives.
	startingCommit, err := s.ws.Head(context.WithoutCancel(ctx), d.work)
	if err != nil {
		s.log.Warn("record starting commit for kept work", "issue", n, "err", err)
		startingCommit = "HEAD"
	}
	var unpublished string
	pushed := false
	var res roundsResult
	defer func() {
		// A met result carries evidence only. Leave any prior snapshot intact.
		// A checked commit is kept before its push, and settlement then owns
		// the ref: writing it here could restore work that already landed.
		if pushed || unpublished != "" || res.record.Outcome == outcomeMet {
			return
		}
		// Give large snapshots time to finish even after the attempt is cancelled.
		keepCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
		defer cancel()
		var err error
		if startingTree == "" {
			err = s.ws.Keep(keepCtx, d.work, n, startingCommit)
		} else {
			var tree string
			tree, err = s.ws.WorktreeTree(keepCtx, d.work)
			// When the prior work was available only as a patch, an unchanged
			// checkout has nothing to replace that snapshot with.
			if err == nil && tree != startingTree {
				err = s.ws.KeepTree(keepCtx, d.work, n, tree, startingCommit)
			}
		}
		if err != nil {
			s.log.Warn("keep work", "issue", n, "err", err)
		}
	}()
	env, unloadable, err := s.loadEnv(ctx, j, d.work, resuming || applied || len(d.conflicted) != 0)
	if err != nil {
		return err
	}
	if !resuming && unloadable != "" {
		// Conflict markers can keep a tree's declarations from loading; the
		// implementer is there to remove them.
		if len(d.conflicted) == 0 {
			first += "\n\n" + unloadable + "\n\nYour tools come from the default branch's shell until the declarations load."
		} else {
			s.log.Info("conflicted tree does not load; starting in the base's environment", "issue", n)
		}
	}
	if !resuming && len(s.config().Commands.Prepare) > 0 && unloadable == "" {
		ok, report, err := s.runCommand(ctx, j, "prepare", s.config().Commands.Prepare, env, d.work, true)
		if err != nil {
			return err
		}
		// Conflict markers can break the prepare command; the implementer is
		// there to remove them, and the refresh command fetches afterwards.
		if !ok {
			if len(d.conflicted) == 0 {
				rec := Attempt{
					Role: o.authorRole(), Profile: d.profile, Outcome: outcomeFailed,
					Detail: prepareFailedPrefix + lastLines(report, 3), EnvID: env.ID, Started: started, Resumed: d.resume != "",
				}
				j.stampPurpose(&rec)
				return s.appendAttempt(ctx, j, n, rec)
			}
			s.log.Info("prepare failed on the conflicted tree", "issue", n, "report", lastLines(report, 3))
		}
	}

	j.noteDelivery(d, first, startingTree)

	var fixerFailure, reportPath string
	var investigation investigatorResult
	var priorInvestigation *Attempt
	if o.spike() && o.pr != nil {
		priorInvestigation = o.ledger.author(o.pr.Head.SHA, config.RoleInvestigator)
	}
	baseline := o.ledger.sessionBaseline(d.resume)
	designFix := sj.DesignFix
	noteDesignFix := func(phase *suspendedDesignFix) {
		designFix = phase
		j.noteDesignFix(phase)
	}
	runDesignFix := func() (bool, string, error) {
		phase := designFix
		rec, _, err := s.mechanical(ctx, j, o, config.RoleFixer, "", env, d.work, phase.Brief, false, nil, func() (bool, string, error) {
			if report, err := s.outsidePaths(ctx, d.work, o.authorRole()); err != nil || report != "" {
				return false, report, err
			}
			return s.checkReloaded(ctx, j, &env, d.work, d.conflicted)
		})
		// The embedded fixer has finished even if the designer is interrupted later.
		if err == nil || !stopping(ctx, err) {
			err = errors.Join(err, s.appendAttempt(ctx, j, n, rec))
		}
		if err == nil && rec.Outcome != outcomeDone {
			fixerFailure = fmt.Sprintf("the fixer could not make the checks pass: %s", lastLines(rec.Detail, 3))
		}
		if !errors.Is(err, errSwitching) {
			noteDesignFix(nil)
		}
		return rec.Outcome == outcomeDone, phase.Report, err
	}

	r := rounds{
		max:     s.config().Limits.Rounds,
		role:    o.authorRole(),
		reloads: s.config().Limits.Reloads,
		reload: func(tools []string) (string, error) {
			return s.reloadEnvironment(ctx, j, d.work, &env, tools)
		},
		attempt: func(rec *Attempt, turn agentTurn) (agentRun, error) {
			run, err := s.runAgent(ctx, j, rec, env, d.work, turn, baseline, d.files)
			baseline = run.sessionUsage
			return run, err
		},
		halt: s.switchHalt,
		check: func() (bool, string, error) {
			if designFix != nil {
				return runDesignFix()
			}
			// The turn may have declared a tool or a dependency: the checks,
			// and the next turn, get the environment the worktree now declares.
			report, err := s.refresh(ctx, j, &env, d.work, true)
			if err != nil || report != "" {
				return false, report, err
			}
			// A change outside the role's paths is a judgment error, so it goes
			// back to the author like any other failed round.
			if report, err := s.outsidePaths(ctx, d.work, o.authorRole()); err != nil || report != "" {
				return false, report, err
			}
			if o.spike() {
				var report string
				reportPath, report, err = s.spikeReport(ctx, d.work, n)
				if err != nil || report != "" {
					return false, report, err
				}
				if priorInvestigation != nil && !slices.EqualFunc(priorInvestigation.Followups, investigation.Followups, func(a, b Followup) bool {
					return a.Key == b.Key && a.Kind == b.Kind && a.Title == b.Title && a.Body == b.Body &&
						slices.Equal(a.Blocks, b.Blocks) && slices.Equal(a.After, b.After)
				}) {
					// Review is keyed to the commit. A revised filing must be visible in the report diff.
					changed, err := s.ws.ChangedFrom(ctx, d.work, "HEAD", ":(literal)"+reportPath)
					if err != nil {
						return false, "", err
					}
					if len(changed) == 0 {
						return false, spikeFollowupReportInstruction, nil
					}
				}
			}
			passed, report, err := s.checkWork(ctx, j, &env, d.work, d.conflicted)
			if passed || err != nil || !o.design() {
				return passed, report, err
			}
			// A design's failed check is mechanical, such as a broken link, so
			// the fixer gets it once; the designer never does.
			brief, err := s.checkFixBrief(ctx, o, report)
			if err != nil {
				return false, "", err
			}
			noteDesignFix(&suspendedDesignFix{Brief: brief, Report: report})
			return runDesignFix()
		},
		giveUp:    func() string { return fixerFailure },
		canResume: s.canResume,
	}
	limit := s.config().Limits.AuthorFollowUps
	if o.design() {
		limit = s.config().Limits.FiledDrafts
	}
	r.validate = func(res implementerResult, _ json.RawMessage) (string, error) {
		return s.checkResultDrafts(ctx, n, o.authorRole(), res.Drafts, limit, nil)
	}
	if o.spike() {
		r.refusalRound = true
		r.validate = func(_ implementerResult, raw json.RawMessage) (string, error) {
			investigation = investigatorResult{}
			if err := json.Unmarshal(raw, &investigation); err != nil {
				return fmt.Sprintf("Your result's follow-ups cannot be filed: %s. Correct them and end your turn with the result again.", err), nil
			}
			problems := validateFollowups(o.spawned, d.dependants, investigation.Followups)
			if field.HasClosingReference(investigation.CommitSubject) || field.HasClosingReference(investigation.CommitBody) {
				problems = append(problems, "the commit message must refer to issues without closing them")
			}
			if investigation.Answer != "answered" && investigation.Answer != "inconclusive" {
				problems = append(problems, "answer must be answered or inconclusive")
			}
			if len(problems) > 0 {
				return fmt.Sprintf("Your result's follow-ups cannot be filed: %s. Correct them and end your turn with the result again.", strings.Join(problems, "; ")), nil
			}
			drafts := make([]draft, len(investigation.Followups))
			for i, f := range investigation.Followups {
				drafts[i] = followupDraft(f, nil, f.Blocks)
			}
			report, err := s.checkResultDrafts(ctx, n, o.authorRole(), drafts, 5, nil)
			return strings.ReplaceAll(report, "drafts", "follow-ups"), err
		}
	}
	if o.authorRole() == config.RoleImplementer {
		r.decisionWork = d.work
		template := s.config().Templates[config.RoleImplementer]
		// A result that breaks the template goes back for one repair, as one
		// that breaks the drafts rules does.
		r.decode = func(raw json.RawMessage) (implementerResult, []string) {
			return decodeImplementer(template, raw, o.authorDrafts())
		}
		r.refusalRound = true
		r.handover = func(rec *Attempt) (Need, bool, error) {
			// Checkpoint directly into the attempt that will be completed,
			// including usage from any interrupted handover launch.
			turn := agentTurn{text: handoverBrief, resume: rec.Session, timeout: s.config().Limits.HandoverTimeout.Duration}
			run, err := s.runAgent(ctx, j, rec, env, d.work, turn, baseline, d.files, template.Schema())
			if errors.Is(err, errSwitching) {
				return Need{}, false, err
			}
			if err != nil || run.outcome != "" {
				return Need{}, false, nil
			}
			result, problems := decodeImplementer(template, run.result, nil)
			if len(problems) > 0 {
				return Need{}, false, nil
			}
			return result.Need, result.Status == outcomeStopped && result.Need.Kind == needHandover &&
				len(validateNeed(r.role, result.Need)) == 0, nil
		}
	}
	res, err = r.run(Attempt{
		Role: o.authorRole(), Profile: d.profile, EnvID: env.ID, Started: started, PlanStarted: o.planScope(), Resumed: d.resume != "",
		ContinuesCodeHead: o.pr != nil && !o.spike() && !o.designReview(),
	}, first, d.resume)
	rec := res.record
	// Once a model has run, every way out records the attempt, so its spend
	// counts and the attempt limit holds even when kindling's own step fails.
	record := func(err error) error {
		if stopping(ctx, err) {
			if errors.Is(err, errSwitching) && res.report != "" {
				s.writeLastReport(n, res.report)
			}
			return err
		}
		if err != nil {
			rec.Outcome, rec.Detail = outcomeFailed, err.Error()
		}
		s.writeLastReport(n, res.report)
		return errors.Join(err, s.appendAttempt(ctx, j, n, rec))
	}
	if err != nil {
		return record(err)
	}
	if rec.Outcome == outcomeMet {
		if err := s.checkMet(ctx, d.work, res.result.Met, &rec); err != nil {
			return record(err)
		}
		return record(nil)
	}
	if rec.Outcome != outcomeDone {
		return record(nil)
	}

	msg, err := commitMessage(ctx, res.result.CommitSubject, res.result.CommitBody, n)
	if err != nil {
		return record(err)
	}
	unpublished, err = s.ws.Commit(ctx, d.work, msg)
	drafts := res.result.Drafts
	if err == nil && unpublished == "" && o.design() && o.pr != nil &&
		renderDrafts(rec.Role, attemptDrafts{Drafts: drafts}) != renderDrafts(rec.Role, attemptDrafts{Drafts: o.authorDrafts()}) {
		unpublished, err = s.ws.CommitEmpty(ctx, d.work, msg)
	}
	if err != nil {
		return record(err)
	}
	if unpublished != "" {
		// Settlement drops kept work only when the ref names the pushed commit.
		if err := s.ws.SetKept(context.WithoutCancel(ctx), n, unpublished); err != nil {
			s.log.Warn("keep work", "issue", n, "err", err)
		}
	}
	head := unpublished
	kept := o.applyingPlan() && o.pr != nil
	if head == "" {
		if !kept || res.result.Status != "done" {
			rec.Outcome, rec.Detail = outcomeNoChanges, "reported done without changing any file"
			return record(nil)
		}
		head, rec.Unchanged = d.expected, true
	}
	message, err := s.ws.CommitMessage(ctx, d.work, head)
	if err != nil {
		return record(err)
	}
	title := deliveryPRTitle(message)
	// The ledger records delivery before opening or updating the PR, so
	// reconcile can finish that write without running the author again.
	rec.Head = head
	if rec.Role == config.RoleImplementer {
		rec.Decisions = res.result.Decisions
		rec.Consolidated = res.result.Consolidated
	}
	if o.spike() {
		rec.Answer, rec.Followups = investigation.Answer, investigation.Followups
		rec.Dependants, rec.Report = d.dependants, reportPath
		rec.Detail = res.result.Summary
		drafts = nil
	}
	open := &pullRequestText{Title: title, Summary: res.result.Summary}
	if err := s.pushDelivery(ctx, j, d.expected, []Attempt{rec}, 0, drafts, nil, open); err != nil {
		return err
	}
	pushed = true
	if err := s.ws.Drop(ctx, n); err != nil {
		s.log.Warn("drop kept work", "issue", n, "err", err)
	}
	if kept {
		return s.ensurePR(ctx, j, o, title, res.result.Summary, head)
	}
	return s.ensurePR(ctx, j, o, title, res.result.Summary, "")
}

func spikeReportPattern(n int) string {
	return fmt.Sprintf(":(glob)docs/spikes/%d-*.md", n)
}

func (s *Kindling) spikeReport(ctx context.Context, work string, n int) (path, report string, err error) {
	paths, err := s.ws.ChangedFrom(ctx, work, s.defaultRef(), spikeReportPattern(n))
	if err != nil {
		return "", "", err
	}
	if len(paths) != 1 {
		return "", fmt.Sprintf("Add or change exactly one report at docs/spikes/%d-<slug>.md. Found %d matching files: %q.", n, len(paths), paths), nil
	}
	return paths[0], "", nil
}

// stagedDelivery stages a checked batch, including the author's complete
// decision account, for a leased push of the head its final row names. The
// pass settles that row from the observed branch or PR head, retrying an
// interrupted push if its lease still holds. An unchanged kept PR pushes
// nothing and only needs the durable plan application before its PR edit.
type stagedDelivery struct {
	batch    []Attempt
	final    int    // index of the row that carries the head
	expected string // the branch's commit the push must replace
	drafts   []draft
	carry    *pushReview
	open     *pullRequestText // nil when the delivery opens no pull request
}

func (t stagedDelivery) apply(n int, d *issueDocument) {
	a := t.batch[t.final]
	if a.Role == config.RoleDesigner || len(t.drafts) > 0 {
		d.addAttemptDrafts(n, a, t.drafts)
	}
	// Once staged, push recovery owns these records, including on restart.
	for _, rec := range t.batch {
		d.removeRunning(rec.Started)
	}
	start := len(d.Ledger.Attempts)
	d.Ledger.Attempts = append(d.Ledger.Attempts, t.batch...)
	if a.Unchanged {
		t.open.record(&d.Ledger.Attempts[start+t.final])
		d.showLedger(n)
		return
	}
	d.Push = &pendingPush{Start: start, End: start + len(t.batch), Attempt: start + t.final, Outcome: a.Outcome, Expected: t.expected, Carry: t.carry, Open: t.open}
	d.Ledger.Attempts[d.Push.Attempt].Outcome = outcomePushing
}

// record puts the pull request's text on the delivered row, from which a
// later pass can open or edit the pull request.
func (t *pullRequestText) record(a *Attempt) {
	if t == nil {
		return
	}
	summary := t.Summary
	a.KeptPRTitle, a.KeptPRSummary = t.Title, &summary
}

// pushDelivery stages a delivery and carries it out.
func (s *Kindling) pushDelivery(ctx context.Context, j *job, expected string, batch []Attempt, final int, drafts []draft, carry *pushReview, open *pullRequestText) error {
	return s.storeUpdate(ctx, j, stagedDelivery{batch: batch, final: final, expected: expected, drafts: drafts, carry: carry, open: open})
}

// pushPending makes the leased push that issue n's document has staged and
// settles it as landed. It does nothing without a staged push, or with one
// that has a saved error. It saves a push error only while ctx is live: a
// cancelled or timed-out push leaves no error, so a later pass may repeat it. A
// saved error means Git or GitHub answered, and the next pass settles from a
// fresh observation instead of repeating. The push is made from the mirror,
// which holds the commits of every worktree and outlives them.
func (s *Kindling) pushPending(ctx context.Context, j *job, n int) error {
	doc, err := s.store.load(n)
	if err != nil {
		return err
	}
	head, pending := doc.pendingHead()
	if !pending || doc.Push.Error != "" {
		return nil
	}
	restore := j.showStep("pushing")
	err = s.ws.Push(ctx, s.ws.Mirror(), branchName(n), doc.Push.Expected, head)
	restore()
	if err != nil {
		if ctx.Err() == nil {
			// Repeating this write only overwrites the pending push's error field.
			if storeErr := s.store.edit(n, func(d *issueDocument) {
				if d.Push != nil {
					d.Push.Error = truncateBytes(err.Error(), 2000)
				}
			}); storeErr != nil {
				s.log.Error("record push error", "issue", n, "err", storeErr)
			}
		}
		return err
	}
	return s.settlePush(ctx, n, true)
}

// settlePush records whether the pending push reached the branch. Kept work
// that landed is dropped first, so a failed drop leaves the push pending and
// the next pass repeats the settlement. A repeat finds no ref.
func (s *Kindling) settlePush(ctx context.Context, n int, landed bool) error {
	if landed {
		doc, err := s.store.load(n)
		if err != nil {
			return err
		}
		if head, pending := doc.pendingHead(); pending {
			// A rebase or an amendment can land while the ref holds a stopped
			// author's unfinished work, which only its own commit may clear.
			if err := s.ws.DropCommit(ctx, n, head); err != nil {
				return fmt.Errorf("drop delivered work: %w", err)
			}
		}
	}
	return s.store.edit(n, func(d *issueDocument) {
		p := d.Push
		if p == nil {
			return
		}
		a := &d.Ledger.Attempts[p.Attempt]
		if landed {
			a.Outcome = p.Outcome
			p.Open.record(a)
			if p.Carry != nil {
				d.carryReview(*p.Carry, a.Head, keyMarker(kindReview, timeKey(a.Started)))
			}
		} else {
			diagnostic := p.Error
			if diagnostic == "" {
				diagnostic = "no push error was recorded"
			}
			a.Outcome = outcomePushFailed
			a.Detail = fmt.Sprintf("Push of %s to %s (expected lease %q) did not land. %s", a.Head, branchName(n), p.Expected, diagnostic)
			if a.class().is(kindNit) && p.Carry != nil {
				d.dropNits(p.Carry.PR, p.Carry.Source, a.Detail)
			}
			for i := p.Start; i < p.End; i++ {
				if i != p.Attempt {
					// No other row in this batch records a delivered head.
					d.Ledger.Attempts[i].Head = ""
				}
			}
		}
		d.Push = nil
		d.showLedger(n)
	})
}

// deliveryPRBody is the body of kindling's pull request for issue n. The
// trailer and boilerplate refer to the issue without a GitHub closing keyword.
// Kindling closes the issue after filing the drafts. phase.go compares an
// observed body with this text, so both must use it.
func deliveryPRBody(n int, summary string) string {
	return fmt.Sprintf("%s\n\n_Opened by kindling. The ledger of attempts is on the issue. Kindling finishes the issue after the merge, once the issues this change drafts are filed._\n\n%s\n", neutralise(summary), issueTrailer(n))
}

// ensurePR opens the branch's pull request as a draft, or updates the open one.
// It looks the pull request up by branch first, so a repeat finds it. When
// applying a plan to a kept PR, the checked head and PR number must still
// match. Its title and body are observed again before a future reconcile can
// review or merge the checked head.
func (s *Kindling) ensurePR(ctx context.Context, j *job, o observed, title, summary, keptHead string) error {
	n := o.issue.Number
	defer j.showStep(updatingGitHub)()
	body := deliveryPRBody(n, summary)
	pr, err := s.gh.PRForBranch(ctx, branchName(n))
	if err != nil {
		return err
	}
	if keptHead != "" {
		if pr == nil || pr.State != "open" || pr.Number != o.pr.Number || pr.Head.SHA != keptHead {
			return fmt.Errorf("PR #%d is not open at the checked replacement head %s", o.pr.Number, shortSHA(keptHead))
		}
		if pr.Title == title && strings.TrimSpace(pr.Body) == strings.TrimSpace(body) {
			return nil
		}
	}
	if pr != nil && pr.State == "open" {
		return s.gh.EditPR(ctx, pr.Number, title, body)
	}
	_, err = s.gh.CreatePR(ctx, branchName(n), s.defaultBranch, title, body, true)
	return err
}

const lastCheckName = "last-check.md"

// writeLastReport replaces the previous report so triage sees the latest
// check failure, if any.
func (s *Kindling) writeLastReport(n int, report string) {
	if err := os.WriteFile(filepath.Join(s.ws.IssueDir(n), lastCheckName), []byte(report), 0o644); err != nil {
		s.log.Warn("write last check report", "issue", n, "err", err)
	}
}

func branchName(n int) string { return fmt.Sprintf("kindling/issue-%d", n) }

// branchIssue is the inverse of branchName.
func branchIssue(branch string) (int, bool) {
	var n int
	if _, err := fmt.Sscanf(branch, "kindling/issue-%d", &n); err != nil || branchName(n) != branch {
		return 0, false
	}
	return n, true
}

// prIssue identifies Kindling's work branches in the target repository.
func prIssue(pr github.PR, repo string) (int, bool) {
	if !pr.HeadIn(repo) {
		return 0, false
	}
	return branchIssue(pr.Head.Ref)
}

func openPRByIssue(prs []github.PR, repo string) map[int]*github.PR {
	byIssue := map[int]*github.PR{}
	for _, pr := range prs {
		if n, ok := prIssue(pr, repo); ok {
			p := pr
			byIssue[n] = &p
		}
	}
	return byIssue
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	out := strings.Join(lines, "\n")
	if len(out) > 4000 {
		out = "…" + out[len(out)-4000:]
	}
	return out
}

// outsidePaths fails a change that touches a path outside the patterns of
// role's configuration, with a report naming the paths. It runs where the
// commit is made, before the checks, so the agent cannot skip it.
func (s *Kindling) outsidePaths(ctx context.Context, work, role string) (string, error) {
	paths, err := s.ws.Outside(ctx, work, s.config().Roles[role].Paths)
	if err != nil || len(paths) == 0 {
		return "", err
	}
	return fmt.Sprintf("The %s may change only files matching %s. Your change also touches:\n\n- %s\n\nRevert those paths.",
		role, strings.Join(s.config().Roles[role].Paths, ", "), strings.Join(paths, "\n- ")), nil
}

// fixChecksJob has the fixer make a design head that fails CI pass again, and
// pushes the result as the head's replacement. A repeat after a lost push finds
// the branch moved and fails the lease; the ledger then lacks the fixer's
// attempt, which only costs the attempt limit one spare.
func (s *Kindling) fixChecksJob(ctx context.Context, j *job, o observed, act action) error {
	n, head := o.issue.Number, act.fix.head
	work, err := s.jobCheckout(ctx, j, head)
	if err != nil {
		return err
	}
	env, unloadable, err := s.prepareJobWork(ctx, j, work)
	if err != nil {
		return err
	}
	sj, resuming := j.resumedWork()
	brief := sj.Brief
	// A base move can hide the jobs that prompted the fix. Use their original
	// brief when the checkpoint has one, including for a fresh session.
	if !resuming || brief == "" {
		var failures strings.Builder
		if act.fix.group {
			failures.WriteString(mergeGroupEvidence + "\n\n")
		}
		for _, job := range act.fix.ci {
			fmt.Fprintf(&failures, "### %s: %s\n\n%s\n\n", job.Name, job.Conclusion, s.ciExcerpt(ctx, job.ID))
		}
		s.writeInterruptedJobs(ctx, &failures, act.fix.interrupted, math.MaxInt)
		if unloadable != "" {
			failures.WriteString(unloadable + "\n\n")
		}
		brief, err = s.checkFixBrief(ctx, o, failures.String())
		if err != nil {
			return err
		}
	}
	j.noteBrief(brief)

	rec, drafts, err := s.mechanical(ctx, j, o, config.RoleFixer, head, env, work, brief, false, nil, func() (bool, string, error) {
		if report, err := s.outsidePaths(ctx, work, o.authorRole()); err != nil || report != "" {
			return false, report, err
		}
		return s.checkReloaded(ctx, j, &env, work, nil)
	})
	if err == nil && rec.Outcome == outcomeDone {
		// The fix belongs to the head's commit, whose message the merge takes.
		var fixed string
		if fixed, err = s.ws.Amend(ctx, work); err == nil && fixed == head {
			rec.Outcome, rec.Detail = outcomeNoChanges, "reported done without changing any file"
		} else if err == nil {
			rec.Head = fixed
			return s.pushDelivery(ctx, j, head, []Attempt{rec}, 0, drafts, nil, nil)
		}
	}
	if err != nil {
		if stopping(ctx, err) {
			return err
		}
		rec.Outcome, rec.Detail = outcomeFailed, err.Error()
	}
	return errors.Join(err, s.appendAttempt(ctx, j, n, rec))
}
