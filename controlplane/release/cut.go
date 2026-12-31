package release

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/target"
)

func (r reconciler) cut(ctx context.Context, cfg target.Config, rec *storedRelease, milestone github.Milestone, milestones []github.Milestone) error {
	if rec.Version == "" {
		if milestone.State == "closed" {
			return fmt.Errorf("open release milestone %d not found", rec.Milestone)
		}
		revision, err := r.evaluateCut(ctx, cfg, rec, milestone)
		if err != nil || revision == "" {
			return err
		}
		return r.takeVersion(ctx, rec, cfg.Release.Branch, milestones, revision)
	}
	if rec.CutRevision == "" {
		return r.checkpointCut(ctx, cfg, rec)
	}
	if !rec.CutVerified {
		return r.followCut(ctx, cfg.Release, rec)
	}
	return r.checkCredentials(ctx, cfg.Release, rec)
}

func (r reconciler) recordCutOnGitHub(ctx context.Context, workTitle string, rec *storedRelease, issue github.Issue, milestone github.Milestone) error {
	versionTitle := "v" + rec.Version
	if milestone.Title != versionTitle {
		if err := r.renameCutMilestone(ctx, workTitle, rec, milestone, versionTitle); err != nil {
			return err
		}
	}
	if issue.Number == 0 {
		return nil
	}
	title := "Release " + versionTitle
	key, version, hasMarker := parseIssueMarker(issue)
	if issue.Title == title && key == rec.Key && version == rec.Version {
		return nil
	}
	body := issue.Body
	footer := releaseIssueMarker(rec.Key, rec.Version)
	if hasMarker {
		trimmed := strings.TrimRight(body, "\r\n \t")
		body = body[:strings.LastIndexByte(trimmed, '\n')+1] + footer + body[len(trimmed):]
	} else if body == "" {
		body = footer
	} else {
		body += "\n\n" + footer
	}
	err := r.client.EditIssueTitleAndBody(ctx, issue.Number, title, body)
	r.cache.InvalidateIssue(issue.Number)
	if err != nil {
		return fmt.Errorf("retitle release issue #%d: %w", issue.Number, err)
	}
	return nil
}

func (r reconciler) renameCutMilestone(ctx context.Context, workTitle string, rec *storedRelease, milestone github.Milestone, versionTitle string) error {
	if rec.enrollCutMoves(milestone.Title == workTitle) {
		if err := rec.save(ctx, r.store, Cutting, "release moves enabled before rename"); err != nil {
			rec.CutMoves = nil
			return err
		}
	}
	err := r.client.RenameMilestone(ctx, milestone.Number, versionTitle)
	for _, snapshot := range r.cache.OpenIssues() {
		if snapshot.Milestone.Number == milestone.Number {
			r.cache.InvalidateIssue(snapshot.Number)
		}
	}
	r.store.Requeue(controlplane.ReleaseKey)
	if err != nil {
		return fmt.Errorf("rename release milestone %d to %s: %w", milestone.Number, versionTitle, err)
	}
	return nil
}

func (r reconciler) evaluateCut(ctx context.Context, cfg target.Config, rec *storedRelease, milestone github.Milestone) (string, error) {
	if open, err := r.hasOpenCut(ctx, rec.Key); err != nil || open {
		return "", err
	}
	if !r.cache.HasResynced() {
		return "", nil
	}
	if _, err := cfg.Priority.CheckFields(r.cache.IssueFields()); err != nil {
		return "", err
	}
	allowed, err := r.allowsWork(ctx)
	if err != nil || !allowed {
		return "", err
	}

	now := r.now()
	duePassed := !milestone.Due.IsZero() && now.After(milestone.Due)
	open, err := r.openMilestoneWork(ctx, rec)
	if err != nil {
		return "", err
	}
	if len(open) != 0 && !duePassed {
		return "", nil
	}
	branch, head, base, err := r.cutHistory(ctx)
	if err != nil {
		return "", err
	}
	if head == base {
		if duePassed {
			return "", r.deferDue(ctx, rec, milestone.Due, now, cfg.Release.Cadence.Duration)
		}
		return "", nil
	}
	if slices.ContainsFunc(open, func(issue github.Issue) bool { return atTopPriority(cfg.Priority, issue) }) {
		return "", nil
	}
	return r.greenCut(ctx, cfg, rec, branch, head, base)
}

func (r reconciler) hasOpenCut(ctx context.Context, current string) (bool, error) {
	releases, err := listReleases(ctx, r.store)
	if err != nil {
		return false, err
	}
	for _, rec := range releases {
		if rec.Key == current || rec.Version == "" || rec.Issue.ObjectID == 0 {
			continue
		}
		n := int(rec.Issue.ObjectID)
		issue, err := r.cache.RefreshIssue(ctx, n)
		if errors.Is(err, github.ErrNotFound) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("read cut release issue #%d: %w", n, err)
		}
		if issue.State == "OPEN" {
			return true, nil
		}
	}
	return false, nil
}

type dueDeferral struct {
	From      time.Time
	To        time.Time
	RevisitAt time.Time
}

func (r reconciler) deferDue(ctx context.Context, rec *storedRelease, due, now time.Time, cadence time.Duration) error {
	deferral := rec.DueDeferral
	if deferral != nil && due.Equal(deferral.To) && now.Before(deferral.RevisitAt) {
		// The write is visible, even if GitHub lost its response.
		return nil
	}
	if deferral == nil || !due.Equal(deferral.From) {
		next := due.Add(cadence).Truncate(time.Second)
		revisit := next
		if !next.After(now) {
			// A date overdue by more than one cadence still moves only once
			// this cadence, even though its new date is already past.
			revisit = now.Add(cadence)
		}
		deferral = &dueDeferral{From: due, To: next, RevisitAt: revisit}
		rec.DueDeferral = deferral
		if err := rec.save(ctx, r.store, Working, "release due date deferral recorded"); err != nil {
			return err
		}
	}
	if err := r.client.SetMilestoneDue(ctx, rec.Milestone, deferral.To); err != nil {
		return fmt.Errorf("defer release milestone %d to %s: %w", rec.Milestone, deferral.To, err)
	}
	return nil
}

func (r reconciler) cutHistory(ctx context.Context) (branch, head, base string, err error) {
	branch, err = r.client.DefaultBranch(ctx)
	if err != nil {
		return "", "", "", fmt.Errorf("read release default branch: %w", err)
	}
	head, err = r.client.BranchHead(ctx, branch)
	if err != nil {
		return "", "", "", fmt.Errorf("read default branch %q for the cut: %w", branch, err)
	}
	if head == "" {
		return "", "", "", fmt.Errorf("default branch %q has no head for the cut", branch)
	}
	tags, err := r.client.PublishedFinalTags(ctx)
	if err != nil {
		return "", "", "", fmt.Errorf("list published release tags: %w", err)
	}
	if tag := latestFinalTag(tags); tag != "" {
		_, base, err = r.client.Compare(ctx, tag, head)
		if err != nil {
			return "", "", "", fmt.Errorf("compare previous final %s with default branch head %s: %w", tag, head, err)
		}
	}
	return branch, head, base, nil
}

type cutWait struct {
	Head      string
	RevisitAt time.Time
}

// cutRecheck picks up checks on older commits that finish or rerun without a head change.
const cutRecheck = 15 * time.Minute

func (r reconciler) greenCut(ctx context.Context, cfg target.Config, rec *storedRelease, branch, head, base string) (string, error) {
	if head == base {
		return "", nil
	}
	const maxCutCommits = 30
	limit := maxCutCommits
	now := r.now()
	if wait := rec.CutWait; wait != nil && wait.Head == head && now.Before(wait.RevisitAt) {
		limit = 1
	}
	var revision string
	var count int
	err := r.client.WalkFirstParents(ctx, head, func(commit, parent string) (bool, error) {
		passed, err := r.cutChecksPassed(ctx, cfg, branch, commit, parent)
		if err != nil {
			return false, err
		}
		if passed {
			revision = commit
			return false, nil
		}
		count++
		return count < limit && parent != base, nil
	})
	if err != nil {
		return "", fmt.Errorf("choose cut revision from %s: %w", head, err)
	}
	if revision != "" {
		rec.CutWait = nil
		return revision, nil
	}
	if limit == maxCutCommits {
		// The wait and its event commit together. A later full walk finds
		// the checkpoint and refreshes it without another event.
		cause := ""
		if rec.CutWait == nil {
			cause = fmt.Sprintf("release cut waiting for a green head on branch %q at %s. No first-parent commit passed its CI gates (%d checked)", branch, head, count)
		}
		rec.CutWait = &cutWait{Head: head, RevisitAt: now.Add(cutRecheck)}
		return "", rec.save(ctx, r.store, Phase(rec.row.Phase), cause)
	}
	return "", nil
}

func (r reconciler) cutChecksPassed(ctx context.Context, cfg target.Config, branch, commit, parent string) (bool, error) {
	var changed github.ChangedPaths
	var runs []github.MergeCheckRun
	var readPaths, readRuns bool
	for _, gate := range cfg.Gates {
		check, applies := gate.Check(branch)
		if !applies {
			continue
		}
		if gate.Paths != nil && parent != "" {
			if !readPaths {
				var err error
				changed, err = r.client.ChangedPaths(ctx, parent, commit)
				if err != nil {
					return false, err
				}
				readPaths = true
			}
			if !changed.Matches(gate.Paths) {
				continue
			}
		}
		if !readRuns {
			var err error
			runs, err = r.client.MergeCheckRuns(ctx, commit)
			if err != nil {
				return false, fmt.Errorf("read checks for %s: %w", commit, err)
			}
			readRuns = true
		}
		if !github.CheckPassed(github.LatestCheckRun(runs, gate.App, check).Conclusion) {
			return false, nil
		}
	}
	return true, nil
}

func (r reconciler) checkpointCut(ctx context.Context, cfg target.Config, rec *storedRelease) error {
	prefix, pattern := cfg.Release.Branch.RefPattern(regexp.QuoteMeta(rec.Version))
	refs, err := r.client.MatchingRefs(ctx, "heads/"+prefix)
	if err != nil {
		return fmt.Errorf("find release branch for %s: %w", rec.Version, err)
	}
	match := regexp.MustCompile(pattern)
	for _, ref := range refs {
		branch, ok := strings.CutPrefix(ref, "refs/heads/")
		if !ok || !match.MatchString(branch) {
			continue
		}
		head, err := r.client.BranchHead(ctx, branch)
		if err != nil {
			return fmt.Errorf("recover cut of %s: %w", rec.Version, err)
		}
		if head != "" {
			rec.CutRevision, rec.CutBranch, rec.CutVerified = head, branch, true
			return rec.save(ctx, r.store, Cutting, "existing release branch verified")
		}
	}
	// The version checkpoint already started the cut. Resume without
	// requiring a fresh cache or re-evaluating the milestone's issues.
	branch, head, base, err := r.cutHistory(ctx)
	if err != nil {
		return err
	}
	revision, err := r.greenCut(ctx, cfg, rec, branch, head, base)
	if err != nil || revision == "" {
		return err
	}
	rec.CutRevision = revision
	return rec.save(ctx, r.store, Cutting, "release cut revision recorded")
}

func (r reconciler) followCut(ctx context.Context, cfg *target.Release, rec *storedRelease) error {
	i := slices.IndexFunc(rec.Dispatches, func(d Dispatch) bool {
		return d.Step == CutStep && d.Version == rec.Version
	})
	if i < 0 {
		intent := Dispatch{
			Workflow: cfg.Cut.Workflow,
			Ref:      cfg.Cut.Ref,
			Version:  rec.Version,
			Step:     CutStep,
			Head:     rec.CutRevision,
			Inputs:   make(map[string]string, len(cfg.Cut.Inputs)),
		}
		for key, input := range cfg.Cut.Inputs {
			intent.Inputs[key] = input.Fill(rec.Version, rec.CutRevision)
		}
		if rec.appendDispatch(intent) {
			return rec.save(ctx, r.store, Cutting, "release cut dispatch recorded")
		}
		return nil
	}
	dispatch := rec.Dispatches[i]
	if !dispatch.Completed || dispatch.Outcome != "" {
		return nil
	}
	if dispatch.Conclusion != "success" {
		return r.failRun(ctx, rec, i, dispatch)
	}

	branch := cfg.Branch.Fill(rec.Version, rec.CutRevision)
	head, err := r.client.BranchHead(ctx, branch)
	if err != nil {
		return fmt.Errorf("verify release branch %q: %w", branch, err)
	}
	dispatch.FoundHead = head
	if head != rec.CutRevision {
		dispatch.Outcome = dispatchFailed
		problem := "branch head differs"
		if head == "" {
			problem = "branch is missing"
		}
		return r.saveDispatch(ctx, rec, i, dispatch, fmt.Sprintf(
			"%s workflow %s run %d failed to verify %q because the %s (wanted head %q, found %q)",
			dispatch.Step, dispatch.Workflow, dispatch.Create.ObjectID, branch, problem, dispatch.Head, head,
		))
	}
	rec.CutVerified, rec.CutBranch = true, branch
	dispatch.Outcome = dispatchPassed
	return r.saveDispatch(ctx, rec, i, dispatch, fmt.Sprintf(
		"%s workflow %s run %d verified branch %q at %s",
		dispatch.Step, dispatch.Workflow, dispatch.Create.ObjectID, branch, head,
	))
}

func (r reconciler) failRun(ctx context.Context, rec *storedRelease, i int, dispatch Dispatch) error {
	dispatch.Outcome = dispatchFailed
	return r.saveDispatch(ctx, rec, i, dispatch, fmt.Sprintf(
		"%s workflow %s run %d failed with conclusion %q",
		dispatch.Step, dispatch.Workflow, dispatch.Create.ObjectID, dispatch.Conclusion,
	))
}

func (r reconciler) checkCredentials(ctx context.Context, cfg *target.Release, rec *storedRelease) error {
	for i, dispatch := range rec.Dispatches {
		if dispatch.Step != CredentialStep || dispatch.Version != rec.Version || !dispatch.Completed || dispatch.Outcome != "" {
			continue
		}
		if dispatch.Conclusion != "success" {
			if err := r.failRun(ctx, rec, i, dispatch); err != nil {
				return err
			}
			continue
		}
		dispatch.Outcome = dispatchPassed
		if err := r.saveDispatch(ctx, rec, i, dispatch, ""); err != nil {
			return err
		}
	}

	branch := cmp.Or(rec.CutBranch, cfg.Branch.Fill(rec.Version, rec.CutRevision))
	added := false
	for _, workflow := range cfg.Credential {
		if slices.ContainsFunc(rec.Dispatches, func(d Dispatch) bool {
			return d.Step == CredentialStep && d.Version == rec.Version && d.Workflow == workflow.Workflow
		}) {
			continue
		}
		if rec.appendDispatch(Dispatch{
			Workflow: workflow.Workflow,
			Ref:      branch,
			Version:  rec.Version,
			Step:     CredentialStep,
			Head:     rec.CutRevision,
		}) {
			added = true
		}
	}
	if added {
		return rec.save(ctx, r.store, Cutting, "credential check dispatches recorded")
	}
	return nil
}
