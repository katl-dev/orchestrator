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
)

// reviewJob reviews the pull request head and posts the verdict.
func (s *Kindling) reviewJob(ctx context.Context, o observed, profile string) error {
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
	haveChanges := false
	var added map[string]map[int]bool
	if o.review != nil {
		changes, err := s.ws.changesSince(ctx, work, o.review.Head)
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			s.log.Warn("read the changes since the earlier review; demoting nothing", "issue", n, "from", o.review.Head, "err", err)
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
	var result reviewerResult
	// read takes the run's result into rec and returns what makes it unusable.
	read := func(run agentRun) ([]string, error) {
		if run.outcome != "" {
			rec.Outcome, rec.Detail = run.outcome, run.detail
			return nil, nil
		}
		raw := run.result
		if o.returnable() {
			rest, reason, problems := splitLowRisk(raw)
			if len(problems) > 0 {
				return problems, nil
			}
			raw = rest
			if reason != "" {
				var left struct {
					Findings  []json.RawMessage `json:"findings"`
					FollowUps []json.RawMessage `json:"follow_ups"`
				}
				if err := json.Unmarshal(rest, &left); err != nil {
					return []string{"$: " + err.Error()}, nil
				}
				if len(left.Findings)+len(left.FollowUps) > 0 {
					return []string{lowRiskField + ": use null when you return findings or follow-ups, because handing the change back drops them"}, nil
				}
				// decodeReviewer reads a result without findings as an
				// approval, and this change has had no review.
				rec.Outcome, rec.Detail = outcomeLowRisk, reason
				return nil, nil
			}
		}
		var problems []string
		result, problems = decodeReviewer(s.config().Templates[o.reviewRole()], raw, o.review)
		if len(problems) > 0 {
			return problems, nil
		}
		rec.Outcome = result.Verdict
		return s.reviewRefusals(ctx, o, result.Findings)
	}
	if err := s.runWithRepair(ctx, n, &rec, env, work, brief, files, read, schema...); err != nil {
		return err
	}
	if rec.Outcome != outcomeApprove && rec.Outcome != outcomeChanges && rec.Outcome != outcomeDesign {
		return s.appendAttempt(ctx, n, rec)
	}

	// A later round only shrinks: blocking findings outside the lines added since
	// the earlier review, and carrying none of its findings, become nits.
	review := settle(result, o.review, added)
	review.Head, review.Profile, review.PlanStarted = head, profile, o.planScope()
	review.Risky = rec.Role == config.RoleRiskyReviewer
	review.Family, review.Author = s.familyRelation(o, profile)
	rec.Outcome = review.Verdict

	// The ledger is written first: a crash before the review is recorded costs a
	// repeated review, never an unrecorded spend.
	if err := s.appendAttempt(ctx, n, rec); err != nil {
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
	before, err := s.ws.git(ctx, work, nil, "diff", "origin/"+s.defaultBranch+"..."+reviewed)
	if err != nil {
		// Without the reviewed change there is nothing to compare: review in full.
		rec.Outcome, rec.Detail = outcomeFailed, "reviewed head unavailable: "+err.Error()
		return s.appendAttempt(ctx, n, rec)
	}
	changes, err := s.ws.interdiff(ctx, work, "origin/"+s.defaultBranch, reviewed, head)
	if err != nil {
		return err
	}
	var result recheckerResult
	if changes == "" {
		// Nothing differs between the reviewed change and the rebased one, so
		// there is nothing for a model to judge. A repeat after an interrupted
		// recording appends another identical entry, as a repeated model run does.
		result.Summary = "No model was asked: the interdiff was empty."
		rec.Outcome, rec.Detail = outcomeHolds, result.Summary
	} else {
		brief, err := s.recheckBrief(ctx, o)
		if err != nil {
			return err
		}
		files := map[string]string{"reviewed.patch": before, "current.patch": current, "interdiff.patch": changes}
		run, err := s.runAgent(ctx, n, &rec, env, work, agentTurn{text: brief}, nil, files)
		if err != nil {
			return err
		}

		rec.Outcome, rec.Detail = run.outcome, run.detail
		if run.outcome == "" {
			if err := json.Unmarshal(run.result, &result); err != nil {
				rec.Outcome, rec.Detail = outcomeFailed, "result does not match the schema: "+err.Error()
			} else {
				rec.Outcome, rec.Detail = result.Verdict, result.Summary
			}
		}
	}
	if err := s.appendAttempt(ctx, n, rec); err != nil {
		return err
	}
	if rec.Outcome != outcomeHolds {
		return nil
	}
	// carryReview copies the source review, so the family relation of this
	// head's author goes on the copy, not on the original review.
	src := *o.review
	finding := fmt.Sprintf("`%s` found that kindling's rebase onto the base kept the change.", profile)
	if changes == "" {
		finding = "The interdiff was empty, so kindling's rebase onto the base kept the change."
	} else {
		src.Family, src.Author = s.familyRelation(o, profile)
	}
	note := fmt.Sprintf("%s %s", finding, result.Summary)
	return s.carryReview(ctx, n, o.pr.Number, src, head, note)
}

// readOnlyCheckout prepares a worktree at head for an agent that only reads
// it, with the change against the default branch.
func (s *Kindling) readOnlyCheckout(ctx context.Context, n int, head string) (work string, env sandbox.Env, diff string, err error) {
	if err = s.ws.sync(ctx); err != nil {
		return
	}
	if work, err = s.ws.checkout(ctx, n, head); err != nil {
		return
	}
	if diff, err = s.ws.diff(ctx, work, "origin/"+s.defaultBranch); err != nil {
		return
	}
	// A head whose shell does not load is judged in the base's: the diff shows why.
	env, _, err = s.loadEnv(ctx, n, work, false)
	return
}

// family returns the model family of a configured profile.
func (s *Kindling) family(profile string) string {
	_, m := s.config().Profile(profile)
	return m.Family
}

// reviewRefusals checks the follow-up limit, whether the drafts can be filed
// in order, and whether a draft reuses the key of an author's follow-up.
func (s *Kindling) reviewRefusals(ctx context.Context, o observed, findings []Finding) ([]string, error) {
	limit := s.config().Limits.ReviewFollowUps
	problems := refusals(findings, limit)
	drafts := followUpDrafts(findings)
	if o.spike() {
		for i := range drafts {
			problems = append(problems, fmt.Sprintf("follow_ups[%d]: a spike's review asks for a missing follow-up as a blocking finding; it files nothing itself", i))
		}
		return problems, nil
	}
	if len(drafts) == 0 || len(drafts) > limit {
		return problems, nil
	}
	if _, err := s.checkDrafts(ctx, o.issue.Number, drafts); err != nil {
		var r refusal
		if !errors.As(err, &r) {
			return nil, err
		}
		problems = append(problems, "follow_ups: drafts cannot be filed: "+r.Error())
	}
	if key, ok := reusedKey(drafts, o.followUps); ok {
		problems = append(problems, fmt.Sprintf("follow_ups: draft %q reuses the key of an author's follow-up in force; do not repeat it", key))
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
	added, err := s.ws.changeAdded(ctx, work, "origin/"+s.defaultBranch)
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
		return validateCandidates(counts.counts, added, docs, result.Candidates), counts.err
	}
	if err := s.runWithRepair(ctx, n, &rec, env, work, brief, files, read); err != nil {
		return err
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
	moreAllowed := !o.scoutRan(head, scoutMore)
	files := map[string]string{"diff.patch": diff}
	added, err := s.ws.changeAdded(ctx, work, "origin/"+s.defaultBranch)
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
		if result.Status == "judged" && len(problems) == 0 && counts.err == nil {
			judgedLines = make([]string, len(result.Instances))
			for i, in := range result.Instances {
				judgedLines[i] = strings.TrimSpace(counts.contents[in.Added.Path][in.Added.Line-1])
			}
		}
		return problems, counts.err
	}
	if err := s.runWithRepair(ctx, n, &rec, env, work, brief, files, read); err != nil {
		return err
	}
	if rec.Outcome != "" {
		return s.appendAttempt(ctx, n, rec)
	}

	if result.Status == outcomeMore {
		rec.Outcome, rec.Detail = outcomeMore, result.More
	} else {
		rec.Outcome, rec.Detail, rec.Instances = outcomeStructured, result.Summary, result.Instances
		rec.JudgedLines = judgedLines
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
	contents map[string][]string // retained for judgments whose lines must survive a rebase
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
