package scope_test

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/heads"
	"github.com/katl-dev/orchestrator/controlplane/internal/holdtest"
	"github.com/katl-dev/orchestrator/controlplane/scope"
	"github.com/katl-dev/orchestrator/controlplane/workitem"
	"github.com/katl-dev/orchestrator/issues"
)

// Reject relying on an admitted WorkItem, per-issue notifications or Scope's
// periodic interval to discover a cycle on a repository resync.
func TestScopeWakesWorkItemForCycleHoldsBeforeAdmission(t *testing.T) {
	store := scope.RecordedStore(t, "")
	var actor atomic.Int64
	var newCycle atomic.Bool
	vertex := func(n int, label string, blockers ...int) string {
		var labels, links []string
		if label != "" {
			labels = append(labels, fmt.Sprintf(`{"name":%q}`, label))
		}
		for _, b := range blockers {
			links = append(links, fmt.Sprintf(`{"number":%d,"repository":{"nameWithOwner":%q}}`, b, scope.TestRepository))
		}
		return fmt.Sprintf(`{"number":%d,"state":"OPEN","author":{"__typename":"User","databaseId":%d},"issueFieldValues":{"nodes":[]},"labels":{"nodes":[%s]},"blockedBy":{"nodes":[%s]}}`,
			n, scope.TestMaintainerID, strings.Join(labels, ","), strings.Join(links, ","))
	}
	client := holdClient(t, &actor, func(query string) (string, bool) {
		switch {
		case strings.HasPrefix(query, "query Issues("):
			nodes := []string{
				vertex(1, "excluded", 2),
				vertex(2, "", 1),
				vertex(3, "design", 4),
				vertex(4, "spike", 3),
				vertex(5, "", 5),
				vertex(6, "kindling/skip", 7),
				vertex(7, "design", 6),
				vertex(8, "", 2, 3),
			}
			if newCycle.Load() {
				nodes = append(nodes, vertex(9, "", 9))
			}
			return `"issues":{"nodes":[` + strings.Join(nodes, ",") + `]}`, true
		case strings.HasPrefix(query, "query PRs("):
			return `"pullRequests":{"nodes":[]}`, true
		case strings.HasPrefix(query, "query TargetConfig("):
			return `"issueFields":{"nodes":[{"__typename":"IssueFieldSingleSelect","name":"Urgency","options":[{"name":"p0"},{"name":"p1"},{"name":"p2"},{"name":"p3"}]}]}`, true
		default:
			return "", false
		}
	})
	cache := github.NewCache(client, nil, nil)
	admitter := admission.New(cache, client, heads.New(store, client), []int64{scope.TestMaintainerID})
	gh := holdtest.NewGitHub()
	holds, err := decisions.New(store, gh, nil, decisions.Config{Prefix: issues.ToolPrefix})
	if err != nil {
		t.Fatal(err)
	}
	scopeController, err := scope.NewController(store, cache, admitter, client, workitem.Branch)
	if err != nil {
		t.Fatal(err)
	}
	controller, err := workitem.NewController(store, controlplane.NewLeases(store, controlplane.LeaseConfig{}), nil, client, cache, admitter, holds, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	var workers sync.WaitGroup
	for _, c := range []*controlplane.Controller{scopeController, controller} {
		workers.Go(func() { c.Run(ctx) })
	}
	defer func() {
		cancel()
		workers.Wait()
	}()
	startCache := func() func() {
		runCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			cache.Run(runCtx, slog.Default())
		}()
		return func() {
			stop()
			<-done
		}
	}
	waitHolds := func(count int) {
		t.Helper()
		deadline, stop := context.WithTimeout(ctx, 5*time.Second)
		defer stop()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			views, err := decisions.ListHolds(deadline, store)
			if err != nil {
				t.Fatal(err)
			}
			if len(views) == count && !slices.ContainsFunc(views, func(h decisions.HoldView) bool { return h.Phase != "open" }) {
				return
			}
			select {
			case <-tick.C:
			case <-deadline.Done():
				t.Fatalf("cycle holds did not open: %v", views)
			}
		}
	}

	stopCache := startCache()
	waitHolds(3)
	stopCache()

	// Issue 8 only leads into a cycle. Its notification on a second scan
	// demonstrates that Scope walked even though the cache content is unchanged.
	walked := make(chan struct{}, 1)
	unsubscribe := store.Subscribe(func(key controlplane.Key) {
		if key == controlplane.IssueKey(8) {
			select {
			case walked <- struct{}{}:
			default:
			}
		}
	})
	defer unsubscribe()
	stopCache = startCache()
	select {
	case <-walked:
	case <-time.After(5 * time.Second):
		t.Fatal("unchanged resync did not publish dependency facts")
	}
	waitHolds(3)
	stopCache()

	newCycle.Store(true)
	stopCache = startCache()
	waitHolds(4)
	stopCache()
	cancel()
	workers.Wait()

	for n, want := range map[int][]string{
		2: {"#1 is blocked by #2", "#2 is blocked by #1"},
		3: {"#3 is blocked by #4", "#4 is blocked by #3"},
		5: {"#5 is blocked by #5"},
		9: {"#9 is blocked by #9"},
	} {
		comments := gh.Posted[n]
		if len(comments) != 1 || !slices.Equal(gh.IssueLabels[n], []string{issues.ActionNeededLabel}) {
			t.Fatalf("#%d comments = %v, labels = %v", n, comments, gh.IssueLabels[n])
		}
		for _, link := range want {
			if !strings.Contains(comments[0].Body, link) {
				t.Fatalf("#%d statement missing %q", n, link)
			}
		}
	}
	if gh.LabelAdds != 4 || len(gh.Posted) != 4 {
		t.Fatalf("extra cycle escalations: %v", gh.Posted)
	}
	if keys, err := store.List(t.Context(), controlplane.WorkItem); err != nil || len(keys) != 0 {
		t.Fatalf("blocked work admitted: %v, %v", keys, err)
	}
}

// Reject treating a foreign reference as an admitted item's dependency wait
// or dropping the admission filter for foreign blockers.
func TestForeignBlockerOnlyGatesAdmission(t *testing.T) {
	const number = 10
	store := scope.RecordedStore(t, "")
	var actor atomic.Int64
	var stage atomic.Int64
	vertex := func(n int, labels, links string) string {
		return fmt.Sprintf(`{"number":%d,"state":"OPEN","author":{"__typename":"User","databaseId":%d},"issueFieldValues":{"nodes":[]},"labels":{"nodes":[%s]},"blockedBy":{"nodes":[%s]}}`,
			n, scope.TestMaintainerID, labels, links)
	}
	const foreign = `{"number":3,"repository":{"nameWithOwner":"other/repo"}}`
	client := holdClient(t, &actor, func(query string) (string, bool) {
		switch {
		case strings.HasPrefix(query, "query Issues("):
			links := ""
			var nodes []string
			if stage.Load() >= 1 {
				links = foreign
				nodes = append(nodes, vertex(12, "", foreign))
			}
			if stage.Load() == 2 {
				links += `,{"number":11,"repository":{"nameWithOwner":"o/r"}}`
				nodes = append(nodes, vertex(11, `{"name":"excluded"}`, ""))
			}
			nodes = append(nodes, vertex(number, "", links))
			return `"issues":{"nodes":[` + strings.Join(nodes, ",") + `]}`, true
		case strings.HasPrefix(query, "query PRs("):
			return `"pullRequests":{"nodes":[]}`, true
		case strings.HasPrefix(query, "query TargetConfig("):
			return `"issueFields":{"nodes":[{"__typename":"IssueFieldSingleSelect","name":"Urgency","options":[{"name":"p0"},{"name":"p1"},{"name":"p2"},{"name":"p3"}]}]}`, true
		default:
			return "", false
		}
	})
	cache := github.NewCache(client, nil, nil)
	admitter := admission.New(cache, client, heads.New(store, client), []int64{scope.TestMaintainerID})
	source := &openSnapshot{Cache: cache}
	pass := scope.NewTestPass(t, store, source, admitter, client)
	// Register the production resync hooks, but step Scope explicitly so the
	// test can observe the pending graph before and after each walk.
	if _, err := scope.NewController(store, cache, admitter, client, workitem.Branch); err != nil {
		t.Fatal(err)
	}
	synced := make(chan struct{}, 1)
	foreignWakes := 0
	unsubscribe := store.Subscribe(func(key controlplane.Key) {
		switch key {
		case controlplane.ScopeKey:
			select {
			case synced <- struct{}{}:
			default:
			}
		case controlplane.IssueKey(12):
			foreignWakes++
		}
	})
	defer unsubscribe()
	resync := func(next int64) {
		t.Helper()
		stage.Store(next)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		done := make(chan struct{})
		go func() {
			defer close(done)
			cache.Run(ctx, slog.Default())
		}()
		defer func() {
			cancel()
			<-done
		}()
		select {
		case <-synced:
		case <-ctx.Done():
			t.Fatal("cache did not resync")
		}
		if !store.DependencyGraphPending() {
			t.Fatal("resync left the previous dependency graph current")
		}
		source.open = cache.OpenIssues()
		pass()
		if store.DependencyGraphPending() {
			t.Fatal("complete Scope pass left the graph pending")
		}
	}
	resync(0)
	if item := scope.WorkItem(t, store, number); item.Phase != "admitted" {
		t.Fatalf("initial work item = %+v", item)
	}
	resync(1)
	if fact := store.Dependencies(number); !fact.Selected || fact.Waiting || fact.Raise != "" {
		t.Fatalf("foreign link caused a dependency wait: %+v", fact)
	}
	if item := scope.WorkItem(t, store, 12); item.Revision != 0 {
		t.Fatalf("admitted issue with a foreign blocker: %+v", item)
	}
	order, published := store.WorkOrder()
	if !published || len(order) != 1 || order[0].Number != number {
		t.Fatalf("work order = %+v, published = %t, want only admitted #%d", order, published, number)
	}
	resync(1)
	if fact := store.Dependencies(12); !fact.Selected || fact.Waiting || foreignWakes != 2 {
		t.Fatalf("pre-admission foreign selection = %+v, wake-ups = %d", fact, foreignWakes)
	}

	pacing, err := budget.New(store, &agent.Config{
		Roles:  map[string][]agent.Profile{"planner": {{Harness: "fixture", Model: "plan", Effort: "high"}}},
		Models: map[string]string{"fixture/plan": "plan-model"},
		Prices: map[string]agent.Price{"plan-model": {Input: 1}},
		Pools:  map[string]agent.Pool{"plan-pool": {Harness: "fixture"}},
	}, nil, budget.Config{})
	if err != nil {
		t.Fatal(err)
	}
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{Admit: pacing.Admits})
	gh := holdtest.NewGitHub()
	holds, err := decisions.New(store, gh, nil, decisions.Config{Prefix: issues.ToolPrefix})
	if err != nil {
		t.Fatal(err)
	}
	run := func(visit func(context.Context) bool) {
		t.Helper()
		controller, err := workitem.NewController(store, leases, pacing, client, cache, admitter, holds, nil)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		done := make(chan struct{})
		go func() {
			defer close(done)
			controller.Run(ctx)
		}()
		defer func() {
			cancel()
			<-done
		}()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for !visit(ctx) {
			select {
			case <-tick.C:
			case <-ctx.Done():
				t.Fatal("WorkItem did not reach the expected state")
			}
		}
	}
	syncRunner := func(ctx context.Context) []controlplane.LeaseGrant {
		t.Helper()
		reply, err := leases.Sync(ctx, "runner", controlplane.SyncReport{
			Labels:    []string{"fixture"},
			FreeSlots: map[string]int{"agent": 1},
		})
		if err != nil {
			t.Fatal(err)
		}
		return reply.Granted
	}
	var grant controlplane.LeaseGrant
	run(func(ctx context.Context) bool {
		grants := syncRunner(ctx)
		if len(grants) == 0 {
			return false
		}
		if len(grants) != 1 || grants[0].WorkItem != "10" || grants[0].Role != "planner" {
			t.Fatalf("grants with foreign blocker = %+v", grants)
		}
		grant = grants[0]
		return true
	})
	if expired, err := store.ExpireAttempt(t.Context(), grant.ID); err != nil || !expired {
		t.Fatalf("expire fixture lease = %t, %v", expired, err)
	}
	resync(2)
	if !store.Dependencies(number).Waiting {
		t.Fatal("open local blocker did not cause a dependency wait")
	}
	run(func(ctx context.Context) bool {
		if item := scope.WorkItem(t, store, number); item.Phase != string(workitem.WaitBlockers) {
			return false
		}
		if grants := syncRunner(ctx); len(grants) != 0 {
			t.Fatalf("granted while waiting on a local blocker: %+v", grants)
		}
		return true
	})
	if views, err := decisions.ListHolds(t.Context(), store); err != nil || len(views) != 0 || len(gh.Posted) != 0 || gh.LabelAdds != 0 {
		t.Fatalf("noncyclic blockers raised holds: %v, %v, %v", views, gh.Posted, err)
	}
}
