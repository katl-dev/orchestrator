package release

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/control"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
)

const (
	interval   = time.Minute
	issueTitle = "Next release"
)

type reconciler struct {
	store    *controlplane.Store
	cache    *github.Cache
	client   *github.Client
	admitter *admission.Admitter
	holds    *decisions.Decisions
	leases   *controlplane.Leases
	budget   *budget.Budget
	filer    issueFiler
	prepared *preparedJob
	branch   func(int) string
	now      func() time.Time
}

// NewController creates the release controller. It waits for release
// configuration and the control issue before opening the first release.
func NewController(store *controlplane.Store, cache *github.Cache, client *github.Client, admitter *admission.Admitter, holds *decisions.Decisions, leases *controlplane.Leases, pacing *budget.Budget, filer issueFiler, branch func(int) string) (*controlplane.Controller, error) {
	r := reconciler{
		store:    store,
		cache:    cache,
		client:   client,
		admitter: admitter,
		holds:    holds,
		branch:   branch,
		now:      time.Now,
		leases:   leases,
		budget:   pacing,
		filer:    filer,
		prepared: &preparedJob{},
	}
	return controlplane.NewController(store, controlplane.Release, interval, r.reconcile)
}

func (r reconciler) reconcile(ctx context.Context, key controlplane.Key) (time.Duration, error) {
	cfg, head, ok := r.store.Target()
	configured := ok && cfg.ReleaseCycle()
	if configured && versionMilestone.MatchString(cfg.Scope.Milestone) {
		return 0, fmt.Errorf("scope.milestone %q matches a release version", cfg.Scope.Milestone)
	}
	if key == controlplane.ReleaseKey {
		if !configured {
			return 0, nil
		}
		return 0, r.open(ctx, cfg.Scope.Milestone, cfg.Release.Cadence.Duration)
	}

	rec, err := read(ctx, r.store, key)
	if err != nil || rec.row.Revision == 0 {
		return 0, err
	}
	var attempt controlplane.AttemptRecord
	var proposal *planProposal
	plannerPending := rec.Plan == nil && rec.Round > 0
	if plannerPending {
		if !configured {
			r.withdrawPlanner(rec)
		}
		attempt, proposal, err = r.settlePlanner(ctx, rec)
		if err != nil {
			return 0, err
		}
	}
	if !configured {
		return 0, nil
	}
	if rec.Issue.Unconfirmed {
		// The control issue can be held by this very escalation.
		return r.stepHold(ctx, &rec, cfg.Scope.Milestone)
	}
	if rec.Issue.ObjectID == 0 {
		allowed, err := r.allowsWork(ctx)
		if err != nil || !allowed {
			return 0, err
		}
	}
	after, err := r.stepIssue(ctx, &rec)
	if err != nil || rec.Issue.ObjectID == 0 {
		return after, err
	}

	n := int(rec.Issue.ObjectID)
	issue, err := r.cache.RefreshIssue(ctx, n)
	missing := errors.Is(err, github.ErrNotFound)
	if err != nil && (!missing || rec.Version == "") {
		return after, fmt.Errorf("read release issue #%d: %w", n, err)
	}
	held, err := control.Held(ctx, issue, r.admitter.TrustedAccount)
	if err != nil {
		return after, fmt.Errorf("attribute hold on release issue #%d: %w", n, err)
	}
	ended := missing || issue.State == "CLOSED"
	paused := held || issue.State != "OPEN" || rec.Abandonment != nil
	if paused && plannerPending {
		r.withdrawPlanner(rec)
	}
	var milestone github.Milestone
	var milestones []github.Milestone
	var cutErr error
	if rec.Version != "" && (!paused || (ended && rec.Abandonment == nil)) {
		// An unsent dispatch can already be checkpointed, including in a
		// store that predates the rename. A closed issue still leaves the
		// cut's milestone to rename so the next release can open.
		milestone, _, cutErr = r.releaseMilestone(ctx, rec.Milestone)
		if cutErr == nil && (rec.CutRevision != "" || ended) {
			cutErr = r.recordCutOnGitHub(ctx, cfg.Scope.Milestone, &rec, issue, milestone)
		}
	}
	runDelay, runErr := r.stepRuns(ctx, &rec, paused || cutErr != nil)
	after = controlplane.Sooner(after, runDelay)
	if cutErr != nil || missing {
		return after, errors.Join(runErr, cutErr)
	}
	if rec.Version == "" {
		milestone, milestones, err = r.releaseMilestone(ctx, rec.Milestone)
		if err != nil {
			return after, errors.Join(runErr, err)
		}
		restored, err := r.recoverMilestoneVersion(ctx, &rec, milestone.Title)
		if err != nil {
			return after, errors.Join(runErr, err)
		}
		if restored && plannerPending {
			r.withdrawPlanner(rec)
		}
	}
	judgeDelay, judgeErr := r.stepRunFailures(ctx, cfg, &rec, issue, paused)
	after = controlplane.Sooner(after, judgeDelay)
	runErr = errors.Join(runErr, judgeErr)
	if rec.Abandonment != nil && judgeErr == nil {
		delay, err := r.stepAbandonment(ctx, &rec, issue, held)
		return controlplane.Sooner(after, delay), errors.Join(runErr, err)
	}
	if phase := phaseFor(rec.Record, held); string(phase) != rec.row.Phase {
		if err := rec.save(ctx, r.store, phase, "release issue or plan changed"); err != nil {
			return after, errors.Join(runErr, err)
		}
	}
	moveDelay, moveErr := r.postCutMoves(ctx, &rec)
	after = controlplane.Sooner(after, moveDelay)
	runErr = errors.Join(runErr, moveErr)
	if paused {
		return after, runErr
	}
	if rec.Plan != nil || rec.Version != "" {
		return after, errors.Join(runErr, r.cut(ctx, cfg, &rec, milestone, milestones))
	}
	if !r.cache.HasResynced() {
		return after, runErr
	}
	if _, err := cfg.Priority.CheckFields(r.cache.IssueFields()); err != nil {
		return after, errors.Join(runErr, err)
	}
	if done, err := r.moveCutIssues(ctx, cfg.Priority, rec.Milestone); err != nil || !done {
		return after, errors.Join(runErr, err)
	}
	return after, errors.Join(runErr, r.stepPlanner(ctx, cfg, head, &rec, issue.CreatedAt, attempt, proposal))
}

func (r reconciler) allowsWork(ctx context.Context) (bool, error) {
	return control.AllowsWork(ctx, r.store, r.cache, r.client.ReopenIssue, r.admitter.TrustedAccount)
}

func (r reconciler) open(ctx context.Context, title string, cadence time.Duration) error {
	releases, err := listReleases(ctx, r.store)
	if err != nil {
		return err
	}
	if len(releases) == 0 {
		allowed, err := r.allowsWork(ctx)
		if err != nil || !allowed {
			return err
		}
	}
	now := r.now()
	milestone, err := r.milestone(ctx, title, now.Add(cadence))
	if err != nil {
		return err
	}
	if milestone <= 0 {
		return fmt.Errorf("GitHub returned no number for milestone %q", title)
	}
	current, err := inWork(releases)
	if err != nil || current != nil || slices.ContainsFunc(releases, func(rec storedRelease) bool { return rec.Milestone == milestone }) {
		return err
	}
	if len(releases) != 0 {
		allowed, err := r.allowsWork(ctx)
		if err != nil || !allowed {
			return err
		}
	}
	found, err := r.client.AppIssuesInMilestone(ctx, milestone)
	if err != nil {
		return fmt.Errorf("read App issues in milestone %d: %w", milestone, err)
	}

	count := 0
	for _, issue := range found {
		if _, marked := issueMarker(issue); marked && issue.State == "CLOSED" && issue.StateReason == "NOT_PLANNED" {
			count++
		}
	}
	rec := storedRelease{Record: Record{Key: fmt.Sprintf("%d-%d", milestone, count), Milestone: milestone}}
	checkpointExistingReleaseIssue(found, rec.Key, &rec.Issue, now)
	// The write enqueues the row. Its fresh intent only creates after the
	// milestone lookup has checked for an issue left by a previous store.
	return rec.save(ctx, r.store, phaseFor(rec.Record, false), "release milestone selected")
}

func (r reconciler) milestone(ctx context.Context, title string, due time.Time) (int, error) {
	open, err := r.client.OpenMilestone(ctx, title)
	if err != nil {
		return 0, fmt.Errorf("list open milestones: %w", err)
	}
	if open.Number != 0 {
		return open.Number, nil
	}
	// A repeat finds the title in the open list. GitHub refuses a second
	// milestone of the same title, including one that is not listed yet.
	milestone, err := r.client.CreateMilestone(ctx, title, due)
	if err != nil {
		return 0, fmt.Errorf("create milestone %q: %w", title, err)
	}
	return milestone.Number, nil
}

// matchingIssues receives only issues whose author ID the client verified.
func matchingIssues(found []github.Issue, key string) []github.Keyed {
	var matches []github.Keyed
	for _, issue := range found {
		if issue.State == "CLOSED" && issue.StateReason == "DUPLICATE" {
			continue
		}
		if marker, ok := issueMarker(issue); ok && marker == key {
			matches = append(matches, github.Keyed{ID: int64(issue.Number), Kind: issueKind, Key: marker})
		}
	}
	slices.SortFunc(matches, func(a, b github.Keyed) int { return cmp.Compare(a.ID, b.ID) })
	return matches
}

func checkpointExistingReleaseIssue(found []github.Issue, key string, intent *github.KeyedCreate, now time.Time) bool {
	matches := matchingIssues(found, key)
	if len(matches) == 0 {
		return false
	}
	intent.Checkpoint(now, matches[0].ID)
	return true
}

func (r reconciler) stepIssue(ctx context.Context, rec *storedRelease) (time.Duration, error) {
	now := r.now()
	intent := rec.Issue
	scope := github.Scope{
		Repeat: false,
		Lookup: func(ctx context.Context) ([]github.Keyed, error) {
			found, err := r.client.AppIssuesSince(ctx, intent.LookupSince())
			if err != nil {
				return nil, fmt.Errorf("look up release issue %s: %w", rec.Key, err)
			}
			return matchingIssues(found, rec.Key), nil
		},
		Create: func(ctx context.Context) (int64, error) {
			// The App-only marker lookup finds a POST whose answer was lost.
			return r.client.CreateIssue(ctx, issueTitle, releaseIssueMarker(rec.Key, rec.Version), rec.Milestone, nil, nil)
		},
		Delete: func(ctx context.Context, id int64) error {
			// A fresh state read confirms a close whose response was lost.
			issue, err := r.cache.RefreshIssue(ctx, int(id))
			if errors.Is(err, github.ErrNotFound) {
				return nil
			}
			if err != nil || issue.State != "OPEN" {
				return err
			}
			return r.client.CloseIssueAsDuplicate(ctx, int(id), int(intent.ObjectID))
		},
		Retired: func(ctx context.Context, _, _ string, id int64, delay time.Duration) error {
			_, err := r.store.RecordEventOnce(ctx, rec.key(), fmt.Sprintf("retire:%d", id),
				fmt.Sprintf("stray release issue #%d retired %s after intent", id, delay))
			return err
		},
		Save: func(ctx context.Context) error {
			intent.DelayRefusal(now, interval)
			previous := rec.Issue
			rec.Issue = intent
			phase, cause := Phase(rec.row.Phase), ""
			switch {
			case intent.Unconfirmed && !previous.Unconfirmed:
				rec.HoldSequence++
				rec.WindowClosed = now
				cause = "release issue create escalated"
			case intent.ObjectID != 0 && previous.ObjectID == 0:
				cause = fmt.Sprintf("release issue #%d checkpointed", intent.ObjectID)
				phase = phaseFor(rec.Record, false)
			}
			return rec.save(ctx, r.store, phase, cause)
		},
	}
	if intent.ObjectID == 0 && intent.IntentAt.IsZero() {
		// A backup can contain the row before its first create intent.
		// Look for the release issue even if the milestone was since renamed.
		found, err := r.client.AppIssuesInMilestone(ctx, rec.Milestone)
		if err != nil {
			return 0, fmt.Errorf("look up release issue %s: %w", rec.Key, err)
		}
		if checkpointExistingReleaseIssue(found, rec.Key, &intent, now) {
			return 0, scope.Save(ctx)
		}
	}
	progress, err := intent.Step(ctx, now, issueKind, rec.Key, scope)
	return progress.After, err
}
