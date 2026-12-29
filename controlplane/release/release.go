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
	"github.com/katl-dev/orchestrator/issues"
)

const (
	interval   = time.Minute
	issueTitle = "Next release"
)

type reconciler struct {
	store     *controlplane.Store
	cache     *github.Cache
	client    *github.Client
	admitter  *admission.Admitter
	holds     *decisions.Decisions
	branch    func(int) string
	now       func() time.Time
	leases    *controlplane.Leases
	pacing    *budget.Budget
	filer     planFiler
	timelines map[int]timelineSnapshot
}

// NewController creates the release controller. It waits for release
// configuration and the control issue before opening the first release.
func NewController(store *controlplane.Store, cache *github.Cache, client *github.Client, admitter *admission.Admitter, holds *decisions.Decisions, branch func(int) string, filer planFiler, leases *controlplane.Leases, pacing *budget.Budget) (*controlplane.Controller, error) {
	r := reconciler{store: store, cache: cache, client: client, admitter: admitter, holds: holds, branch: branch, now: time.Now, filer: filer, leases: leases, pacing: pacing, timelines: make(map[int]timelineSnapshot)}
	return controlplane.NewController(store, controlplane.Release, interval, r.reconcile)
}

func (r reconciler) reconcile(ctx context.Context, key controlplane.Key) (time.Duration, error) {
	cfg, _, ok := r.store.Target()
	if !ok || !cfg.ReleaseCycle() {
		return 0, nil
	}
	if key == controlplane.ReleaseKey {
		return 0, r.open(ctx, cfg.Scope.Milestone, cfg.Release.Cadence.Duration)
	}

	rec, err := read(ctx, r.store, key)
	if err != nil || rec.row.Revision == 0 {
		return 0, err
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
	if err != nil {
		return after, fmt.Errorf("read release issue #%d: %w", n, err)
	}
	held, err := control.Held(ctx, issue, r.admitter.TrustedAccount)
	if err != nil {
		return after, fmt.Errorf("attribute hold on release issue #%d: %w", n, err)
	}
	canPlan := issue.State == "OPEN" && !held && rec.Version == ""
	if !canPlan {
		r.leases.WithdrawRelease(rec.plannerItem())
		clear(r.timelines)
	}
	runDelay, runErr := r.stepRuns(ctx, &rec, held || issue.State != "OPEN")
	after = controlplane.Sooner(after, runDelay)
	if phase := phaseFor(rec.Record, held); string(phase) != rec.row.Phase {
		if err := rec.save(ctx, r.store, phase, "release issue or plan changed"); err != nil {
			return after, errors.Join(runErr, err)
		}
	}
	if issue.State != "OPEN" || held {
		return after, runErr
	}
	if rec.Plan != nil {
		// A recorded plan is cut when its rule holds. Until then the planner
		// still runs, so a maintainer's comment can replace the plan.
		cutErr := r.cut(ctx, cfg, &rec)
		if cutErr != nil || rec.Version != "" {
			return after, errors.Join(runErr, cutErr)
		}
	}
	if !canPlan || !r.cache.HasResynced() {
		return after, runErr
	}
	if _, err := cfg.Priority.CheckFields(r.cache.IssueFields()); err != nil {
		return after, errors.Join(runErr, err)
	}
	planDelay, planErr := r.stepPlanner(ctx, cfg, &rec, issue)
	return controlplane.Sooner(after, planDelay), errors.Join(runErr, planErr)
}

func (r reconciler) allowsWork(ctx context.Context) (bool, error) {
	return control.AllowsWork(ctx, r.store, r.cache, r.client.ReopenIssue, r.admitter.TrustedAccount)
}

func (r reconciler) open(ctx context.Context, title string, cadence time.Duration) error {
	inWork, _, err := InWork(ctx, r.store)
	if err != nil || inWork != nil {
		return err
	}
	allowed, err := r.allowsWork(ctx)
	if err != nil || !allowed {
		return err
	}
	now := r.now()
	milestone, err := r.milestone(ctx, title, now.Add(cadence))
	if err != nil {
		return err
	}
	if milestone <= 0 {
		return fmt.Errorf("GitHub returned no number for milestone %q", title)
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
	if existing := matchingIssues(found, rec.Key); len(existing) != 0 {
		rec.Issue.Checkpoint(now, existing[0].ID)
	}
	// The write enqueues the row. Its fresh intent only creates after the
	// milestone lookup has checked for an issue left by a previous store.
	return rec.save(ctx, r.store, phaseFor(rec.Record, false), "release milestone selected")
}

func (r reconciler) milestone(ctx context.Context, title string, due time.Time) (int, error) {
	open, err := r.client.OpenMilestones(ctx)
	if err != nil {
		return 0, fmt.Errorf("list open milestones: %w", err)
	}
	for _, m := range open {
		if m.Title == title {
			return m.Number, nil
		}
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

func (r reconciler) stepIssue(ctx context.Context, rec *storedRelease) (time.Duration, error) {
	now := r.now()
	intent := rec.Issue
	progress, err := intent.Step(ctx, now, issueKind, rec.Key, github.Scope{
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
			return r.client.CreateIssue(ctx, issueTitle, issues.Marker(issues.ToolPrefix, issueKind, rec.Key), rec.Milestone, nil, nil)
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
	})
	return progress.After, err
}
