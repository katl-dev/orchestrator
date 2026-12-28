package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/sandbox"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

// reviewJob reviews the pull request head and posts the verdict.
func (s *Kindling) reviewJob(ctx context.Context, o observed, profile, checkerProfile string) error {
	n, head := o.issue.Number, o.pr.Head.SHA
	if last := o.ledger.incompleteArchitecture(head, o.planScope()); last != nil {
		if err := s.recordArchitecture(ctx, n, o.pr.Number, *last); err != nil {
			return err
		}
	}
	started := time.Now()

	work, env, diff, err := s.readOnlyCheckout(ctx, n, head)
	if err != nil {
		return err
	}
	files := map[string]string{"diff.patch": diff}
	fileFollowUps := !o.spike() && !o.design()
	var archDrafts []draft
	if fileFollowUps {
		archDrafts, err = s.architectureDraftsForHead(ctx, &o)
		if err != nil {
			return fmt.Errorf("preview architectural follow-ups: %w", err)
		}
	}
	haveChanges := false
	var added map[string]map[int]bool
	if o.review != nil {
		changes, err := s.ws.changesSince(ctx, work, o.review.Head)
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			s.log.Warn("read the changes since the earlier review without capping findings", "issue", n, "from", o.review.Head, "err", err)
		} else {
			files["changes.patch"] = changes
			haveChanges = true
			added = addedLines(changes)
		}
	}
	brief, err := s.reviewBrief(ctx, o, haveChanges)
	if err != nil {
		return err
	}
	rec := Attempt{
		Role: o.reviewRole(), Profile: profile, Head: head, EnvID: env.ID, Started: started,
		PlanStarted: o.planScope(),
	}
	var schema []json.RawMessage
	if o.returnable() {
		extended, err := withLowRisk(s.config().Templates[rec.Role].Schema())
		if err != nil {
			return err
		}
		schema = append(schema, extended)
	}
	counts := headLines{ws: s.ws, ctx: ctx, rev: head, counts: map[string]int{}, contents: map[string][]string{}}
	validation := reviewContext(o.review)
	validation.HeadLine = counts.headLine
	var result reviewerResult
	// read takes the run's result into rec and returns what makes it unusable.
	read := func(run agentRun) ([]string, error) {
		if run.outcome != "" {
			rec.Outcome, rec.Detail = run.outcome, run.detail
			return nil, nil
		}
		raw := run.result
		var reason string
		if o.returnable() {
			var problems []string
			raw, reason, problems = splitLowRisk(raw)
			if len(problems) > 0 {
				return problems, nil
			}
		}
		var problems []string
		result, problems = decodeReviewer(s.config().Templates[rec.Role], raw, validation)
		if counts.err != nil {
			return nil, counts.err
		}
		if len(problems) > 0 {
			return problems, nil
		}
		if reason != "" {
			if len(result.Findings) > 0 || result.OpenDecision {
				return []string{lowRiskField + ": use null when you return findings or an open decision"}, nil
			}
			rec.Outcome, rec.Detail = outcomeLowRisk, reason
			return nil, nil
		}
		return s.reviewRefusals(ctx, o, result.Findings)
	}
	if err := s.runWithRepair(ctx, n, &rec, env, work, brief, files, read, schema...); err != nil {
		return s.recordRepairError(ctx, n, rec, err)
	}
	if rec.Outcome != "" {
		return s.appendAttempt(ctx, n, rec)
	}

	var review Review
	var checker Attempt
	checked := len(result.Findings) > 0
	if checked {
		// Keep the finder's spend in its checkpoint while the checker runs.
		if err := s.store.saveRunning(n, rec); err != nil {
			return err
		}
		checker = Attempt{
			Role: config.RoleChecker, Profile: checkerProfile, Head: head, EnvID: env.ID, Started: time.Now(),
			PlanStarted: o.planScope(),
		}
		checkBrief, err := s.checkerBrief(ctx, o, result.Findings, haveChanges)
		if err != nil {
			return err
		}
		c := reviewContext(o.review)
		for _, f := range result.Findings {
			c.Elsewhere = append(c.Elsewhere, f.Facts.Elsewhere)
		}
		for _, d := range o.headFollowUps {
			c.FollowUpKeys = append(c.FollowUpKeys, d.Key)
		}
		readChecks := func(run agentRun) ([]string, error) {
			checker.Outcome, checker.Detail = run.outcome, run.detail
			if run.outcome != "" {
				return nil, nil
			}
			checks, problems := decodeChecker(s.config().Templates[config.RoleChecker], run.result, c)
			if len(problems) > 0 {
				return problems, nil
			}
			review = judgeReview(result, checks, o.review, added, fileFollowUps, o.headFollowUps)
			for _, d := range followUpDrafts(review.Findings) {
				if len(d.Body) > maxDraftBody {
					problems = append(problems, fmt.Sprintf("%s: use separate group keys or null so the sites and Done-when fit in each draft", d.Key))
				}
			}
			return problems, nil
		}
		err = s.runWithRepair(ctx, n, &checker, env, work, checkBrief, files, readChecks)
		if stopping(ctx, err) {
			return errors.Join(err, ctx.Err())
		}
		if err != nil || checker.Outcome != "" {
			rec.Outcome, rec.Detail = outcomeFailed, checkerFailedDetail
			if err != nil {
				checker.Outcome, checker.Detail = outcomeFailed, err.Error()
			}
			return errors.Join(err, s.appendAttempt(ctx, n, rec), s.appendAttempt(ctx, n, checker))
		}
	} else {
		review = judgeReview(result, nil, o.review, added, fileFollowUps, o.headFollowUps)
	}

	if review.Verdict == outcomeApprove && slices.ContainsFunc(review.Findings, func(f Finding) bool { return f.Disposition == reviewpolicy.Nit }) {
		review.Nits.Status = nitPending
	}
	review.Head, review.Profile, review.PlanStarted = head, rec.Profile, o.planScope()
	_, review.RequirementRevision = o.ledger.requirementDirection()
	review.ReviewerRole = rec.Role
	review.Risky = rec.Role == config.RoleRiskyReviewer
	review.Family, review.Author = s.familyRelation(o.ledger.writer(head), rec.Profile)
	if checked {
		if family, author := s.familyRelation(o.ledger.writer(head), checker.Profile); family == "same" {
			review.CheckerSameFamily, review.Author = true, author
		}
	}
	if fileFollowUps {
		// Surface the combined filing limit before merge. It does not decide
		// the verdict, and filing checks it again against the merged batch.
		count := len(o.headFollowUps) + len(followUpDrafts(review.Findings)) + len(archDrafts)
		if err := s.checkDraftCount(count); err != nil {
			review.FilingWarning = err.Error()
		}
	}
	rec.Outcome = review.Verdict
	if rec.Purpose == purposeCeilingRecovery {
		attempts := []Attempt{rec}
		if checked {
			checker.Outcome = outcomeVerified
			attempts = append(attempts, checker)
		}
		return s.recordReview(ctx, n, o.pr.Number, review, attempts...)
	}

	// The ledger is written first: a crash before the review is recorded costs a
	// repeated review, never an unrecorded spend.
	err = s.appendAttempt(ctx, n, rec)
	if checked {
		checker.Outcome = outcomeVerified
		err = errors.Join(err, s.appendAttempt(ctx, n, checker))
	}
	if err != nil {
		return err
	}
	return s.recordReview(ctx, n, o.pr.Number, review)
}

// recheckJob asks a cheap model whether the review of a head still holds for
// the head a mechanical rebase made from it, by comparing the change as
// reviewed with the change now. A review that holds is carried over;
// otherwise the ledger records why and the head gets a full review. The ledger
// is written first, so an interrupted recording can cost a repeated recheck.
func (s *Kindling) recheckJob(ctx context.Context, o observed, profile string) error {
	n, head, reviewed := o.issue.Number, o.pr.Head.SHA, o.review.Head
	started := time.Now()
	work, env, current, err := s.readOnlyCheckout(ctx, n, head)
	if err != nil {
		return err
	}
	rec := Attempt{Role: config.RoleRechecker, Profile: profile, Head: head, EnvID: env.ID, Started: started, PlanStarted: o.planScope()}
	before, err := s.ws.git(ctx, work, nil, "diff", s.defaultRef()+"..."+reviewed)
	if err != nil {
		// Without the reviewed change there is nothing to compare: review in full.
		rec.Outcome, rec.Detail = outcomeFailed, "reviewed head unavailable: "+err.Error()
		return s.appendAttempt(ctx, n, rec)
	}
	changes, err := s.ws.interdiff(ctx, work, s.defaultRef(), reviewed, head)
	if err != nil {
		return err
	}
	if changes == "" {
		if o.replacesRole(config.RoleReviewer) {
			rec.Purpose = purposeCeilingRecovery
		}
		// Nothing differs between the reviewed change and the rebased one, so
		// there is nothing for a model to judge. A repeat after an interrupted
		// recording appends another identical entry, as a repeated model run does.
		rec.Outcome, rec.Detail = outcomeHolds, "No model was asked: the interdiff was empty."
	} else {
		brief, err := s.recheckBrief(ctx, o)
		if err != nil {
			return err
		}
		files := map[string]string{"reviewed.patch": before, "current.patch": current, "interdiff.patch": changes}
		if err := s.runRechecker(ctx, n, &rec, env, work, brief, files); err != nil {
			return err
		}
	}
	if rec.Outcome != outcomeHolds || rec.Purpose != purposeCeilingRecovery {
		if err := s.appendAttempt(ctx, n, rec); err != nil {
			return err
		}
	}
	if rec.Outcome != outcomeHolds {
		return nil
	}
	// carryReview copies the source review, so the family relation of this
	// head's author goes on the copy, not on the original review.
	src := *o.review
	finding := fmt.Sprintf("`%s` found that kindling's rebase onto the base kept the change.", rec.Profile)
	if changes == "" {
		finding = "The interdiff was empty, so kindling's rebase onto the base kept the change."
	} else {
		src.Family, src.Author = s.familyRelation(o.ledger.writer(head), rec.Profile)
	}
	note := fmt.Sprintf("%s %s", finding, rec.Detail)
	if rec.Purpose == purposeCeilingRecovery {
		return s.carryReview(ctx, n, o.pr.Number, src, head, note, rec)
	}
	return s.carryReview(ctx, n, o.pr.Number, src, head, note)
}

func (s *Kindling) runRechecker(ctx context.Context, n int, rec *Attempt, env sandbox.Env, work, brief string, files map[string]string) error {
	run, err := s.runAgent(ctx, n, rec, env, work, agentTurn{text: brief}, nil, files)
	if err != nil {
		return err
	}
	rec.Outcome, rec.Detail = run.outcome, run.detail
	if run.outcome == "" {
		var result recheckerResult
		if err := json.Unmarshal(run.result, &result); err != nil {
			rec.Outcome, rec.Detail = outcomeFailed, "result does not match the schema: "+err.Error()
		} else {
			rec.Outcome, rec.Detail = result.Verdict, result.Summary
		}
	}
	return nil
}

// readOnlyCheckout prepares a worktree at head for an agent that only reads
// it, with the change against the default branch.
func (s *Kindling) readOnlyCheckout(ctx context.Context, n int, head string) (work string, env sandbox.Env, diff string, err error) {
	if work, err = s.jobCheckout(ctx, n, head); err != nil {
		return
	}
	if n != windowJob {
		if diff, err = s.ws.diff(ctx, work, s.defaultRef()); err != nil {
			return
		}
	}
	// A head whose shell does not load is judged in the base's: the diff shows why.
	var report string
	env, report, err = s.loadEnv(ctx, n, work, false)
	if err == nil && n == windowJob && report != "" {
		err = fmt.Errorf("window shell: %s", report)
	}
	return
}

// family returns the model family of a configured profile.
func (s *Kindling) family(profile string) string {
	_, m := s.config().Profile(profile)
	return m.Family
}

// reviewRefusals checks every finding's draft before the checker runs, since
// any of the findings could become a follow-up.
func (s *Kindling) reviewRefusals(ctx context.Context, o observed, findings []finderFinding) ([]string, error) {
	var problems []string
	for i, f := range findings {
		path := fmt.Sprintf("findings[%d]", i)
		d, _ := findingDraft(draftFinding{number: i + 1, finding: f.templateFinding, elsewhere: f.Elsewhere})
		drafts := []draft{d}
		if strings.TrimSpace(f.DoneWhen) == "" {
			problems = append(problems, path+".done_when: state the observable behaviour the follow-up requires")
		}
		if len(d.Body) > maxDraftBody {
			problems = append(problems, path+": the sites and Done-when exceed the filing size limit")
		}
		if _, err := s.checkDrafts(ctx, o.issue.Number, drafts); err != nil {
			var r refusal
			if !errors.As(err, &r) {
				return nil, err
			}
			problems = append(problems, path+": draft cannot be filed: "+r.Error())
		}
	}
	return problems, nil
}

func (s *Kindling) scoutJob(ctx context.Context, o observed, act action) error {
	n, head := o.issue.Number, o.pr.Head.SHA
	rec := Attempt{Role: config.RoleScout, Profile: s.scoutProfile(o), Head: head, Started: time.Now(), PlanStarted: o.planScope(), Trigger: act.scout.trigger}
	work, env, diff, err := s.readOnlyCheckout(ctx, n, head)
	if err != nil {
		return err
	}
	rec.EnvID = env.ID
	files := map[string]string{"diff.patch": diff}
	if o.scout != nil {
		// The scouted head must still be an ancestor: after a rebase the
		// changes since it would mix in the default branch's work.
		descends, err := s.ws.ancestor(ctx, work, o.scout.Head, "HEAD")
		if err != nil {
			return err
		}
		if descends {
			changes, err := s.ws.changesSince(ctx, work, o.scout.Head)
			if err != nil {
				return err
			}
			files["changes.patch"] = changes
		}
	}
	marks, err := s.ws.marked(ctx, head, s.config().Architecture.Marker)
	if err != nil {
		return err
	}
	_, haveChanges := files["changes.patch"]
	brief, err := s.scoutBrief(ctx, o, *act.scout, marks, haveChanges)
	if err != nil {
		return err
	}
	added, err := s.ws.changeAdded(ctx, work, s.defaultRef())
	if err != nil {
		return err
	}
	docs, err := s.ws.matching(ctx, work, s.config().Architecture.Docs)
	if err != nil {
		return err
	}

	var result scoutResult
	read := func(run agentRun) ([]string, error) {
		result = scoutResult{}
		if !readArchitectureResult(&rec, run, &result) {
			return nil, nil
		}
		counts := headLines{ws: s.ws, ctx: ctx, rev: head, counts: map[string]int{}}
		for _, c := range result.Candidates {
			counts.read(c.Added.Path)
			for _, site := range c.Sites {
				counts.read(site.At.Path)
				for _, at := range site.Callers {
					counts.read(at.Path)
				}
			}
			for _, at := range c.Designs {
				counts.read(at.Path)
			}
		}
		rec.Outcome = outcomeDone
		kept, problems := validateCandidates(counts.counts, added, docs, result.Candidates)
		result.Candidates = kept
		return problems, counts.err
	}
	if err := s.runWithRepair(ctx, n, &rec, env, work, brief, files, read); err != nil {
		return s.recordRepairError(ctx, n, rec, err)
	}
	if rec.Outcome == outcomeDone {
		rec.Candidates = len(result.Candidates)
	}
	// The ledger accounts for the spend before publishing. Observation can
	// request a replacement report if interrupted after writing its entry.
	if err := s.appendAttempt(ctx, n, rec); err != nil {
		return err
	}
	if rec.Outcome == outcomeDone {
		report := scoutReport{Started: rec.Started, Head: head, Searched: result.Searched, Candidates: result.Candidates}
		return s.recordScout(ctx, n, o.pr.Number, report)
	}
	return nil
}

func (s *Kindling) archReviewJob(ctx context.Context, o observed, profile string) error {
	n, head := o.issue.Number, o.pr.Head.SHA
	rec := Attempt{Role: config.RoleArchitecture, Profile: profile, Head: head, Started: time.Now(), PlanStarted: o.planScope(), PR: o.pr.Number}
	work, env, diff, err := s.readOnlyCheckout(ctx, n, head)
	if err != nil {
		return err
	}
	rec.EnvID = env.ID
	marks, err := s.ws.marked(ctx, head, s.config().Architecture.Marker)
	if err != nil {
		return err
	}
	moreAllowed := o.scoutReport != nil && len(o.scoutReport.Candidates) > 0 && !o.scoutRan(head, scoutMore)
	if o.scoutReport == nil {
		o.scoutReport = &scoutReport{}
	}
	rec.Candidates = len(o.scoutReport.Candidates)
	rec.SpreadCandidates = o.spreadHead.Candidates
	rec.SpreadDiscarded = o.spreadHead.Discarded
	spreadText, evidence, err := s.spreadBrief(ctx, o)
	if err != nil {
		return err
	}
	files := map[string]string{"diff.patch": diff}
	added, err := s.ws.changeAdded(ctx, work, s.defaultRef())
	if err != nil {
		return err
	}
	check := instanceCheck{added: added, moreAllowed: moreAllowed}
	for _, c := range o.scoutReport.Candidates {
		for _, site := range c.Sites {
			check.sites = append(check.sites, site.At)
		}
	}
	if earlier := o.latestJudged; earlier != nil {
		if o.ledger.keptChange(head, earlier.Head) {
			check.judgedOnHead = o.judgedOnHead
		} else {
			check.earlier = slices.Clone(earlier.Instances)
			changes, err := s.ws.changesSince(ctx, work, earlier.Head)
			if err != nil {
				return err
			}
			files["changes.patch"] = changes
			check.since = addedLines(changes)

			paths := map[string]bool{}
			for _, in := range check.earlier {
				if in.Decision == decisionConsolidate {
					for _, at := range in.Existing {
						paths[at.Path] = true
					}
				}
			}
			shifts, err := s.ws.lineChanges(ctx, earlier.Head, head, slices.Sorted(maps.Keys(paths)))
			if err != nil {
				return err
			}
			for i := range check.earlier {
				in := &check.earlier[i]
				if in.Decision == decisionConsolidate {
					in.Existing = shifts.currentLocations(in.Existing)
				}
			}
		}
	}
	_, haveChanges := files["changes.patch"]
	brief, err := s.archBrief(ctx, o, marks, moreAllowed, haveChanges, check.earlier)
	if err != nil {
		return err
	}

	brief += spreadText + s.unitContext(o, len(spreadText))

	var result archResult
	var judgedLines []string
	read := func(run agentRun) ([]string, error) {
		result = archResult{}
		if !readArchitectureResult(&rec, run, &result) {
			return nil, nil
		}
		counts := headLines{ws: s.ws, ctx: ctx, rev: head, counts: map[string]int{}, contents: map[string][]string{}}
		if result.Status == "judged" {
			for _, in := range result.Instances {
				counts.read(in.Added.Path)
				for _, at := range in.Existing {
					counts.read(at.Path)
				}
			}
		}
		check.lines = counts.counts
		problems := validateInstances(check, result)
		if result.Status == outcomeMore {
			if len(result.SpreadAnswers) != 0 {
				problems = append(problems, "more requires empty spread_answers")
			}
		} else {
			problems = append(problems, spread.ValidateAnswers(evidence, result.SpreadAnswers, func(a roles.SpreadAnswer) error {
				_, err := spreadDraft(a, rec.SpreadCandidates, o.pr.Number)
				return err
			})...)
		}
		if result.Status == "judged" && len(problems) == 0 && len(rec.SpreadCandidates) > 0 {
			display := rec
			display.Outcome, display.Detail, display.Instances = outcomeStructured, result.Summary, result.Instances
			display.SpreadAnswers = result.SpreadAnswers
			if len(renderArchitecture(display)) > maxCommentBody-1024 {
				problems = append(problems, "the combined architectural judgment exceeds the comment bound; shorten the answers")
			}
		}
		if result.Status == "judged" && len(problems) == 0 && counts.err == nil {
			judgedLines = make([]string, len(result.Instances))
			for i, in := range result.Instances {
				judgedLines[i] = strings.TrimSpace(counts.contents[in.Added.Path][in.Added.Line-1])
			}
		}
		return problems, counts.err
	}
	if err := s.runWithRepair(ctx, n, &rec, env, work, brief, files, read); err != nil {
		return s.recordRepairError(ctx, n, rec, err)
	}
	if rec.Outcome != "" {
		if err := s.appendAttempt(ctx, n, rec); err != nil {
			return err
		}
		if len(rec.SpreadCandidates) > 0 {
			return s.recordArchitecture(ctx, n, o.pr.Number, rec)
		}
		return nil
	}

	if result.Status == outcomeMore {
		rec.Outcome, rec.Detail = outcomeMore, result.More
	} else {
		rec.Outcome, rec.Detail, rec.Instances = outcomeStructured, result.Summary, result.Instances
		rec.JudgedLines = judgedLines
		rec.SpreadAnswers = result.SpreadAnswers
	}
	if err := s.appendAttempt(ctx, n, rec); err != nil {
		return err
	}
	return s.recordArchitecture(ctx, n, o.pr.Number, rec)
}

func readArchitectureResult(rec *Attempt, run agentRun, result any) bool {
	rec.Outcome, rec.Detail = run.outcome, run.detail
	if rec.Outcome != "" {
		return false
	}
	if err := json.Unmarshal(run.result, result); err != nil {
		rec.Outcome, rec.Detail = outcomeFailed, "result does not match the schema: "+err.Error()
		return false
	}
	return true
}

// headLines memoizes reads during validation and retains the first git error.
type headLines struct {
	ws       *workspace
	ctx      context.Context
	rev      string
	counts   map[string]int
	contents map[string][]string // retained for decisions that validate or record line text
	err      error
}

func (h *headLines) read(path string) {
	if _, ok := h.counts[path]; ok || h.err != nil {
		return
	}
	lines, _, err := h.ws.blobLines(h.ctx, h.rev, path)
	h.err = err
	h.counts[path] = len(lines)
	if h.contents != nil {
		h.contents[path] = lines
	}
}

func (h *headLines) headLine(path string, line int) (string, bool) {
	h.read(path)
	lines := h.contents[path]
	if line < 1 || line > len(lines) {
		return "", false
	}
	return strings.TrimSuffix(lines[line-1], "\n"), true
}
