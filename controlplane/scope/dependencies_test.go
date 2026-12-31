package scope

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/internal/holdtest"
	"github.com/katl-dev/orchestrator/controlplane/selection"
	"github.com/katl-dev/orchestrator/issues"
)

type resyncDuringRead struct {
	*fakeSource
	onRead func(int)
}

func (s resyncDuringRead) Issue(ctx context.Context, n int) (github.Issue, error) {
	s.onRead(n)
	return s.fakeSource.Issue(ctx, n)
}

type resyncDuringMaterial struct {
	*fakeAdmitter
	onRead func(int)
}

// Reject publishing an order from a generation superseded after the graph
// was published, while checking a blocker outside the open-issue snapshot.
func TestScopeKeepsOrderWhenResyncSupersedesIt(t *testing.T) {
	store := recordedStore(t, "")
	source := &fakeSource{open: []github.Issue{{Number: 10}}}
	r := setupScope(store, source, &fakeAdmitter{})
	pass(t, r)
	want := []controlplane.Ranked{{Number: 10, Place: 1}}
	checkPublishedOrder(t, store, want)

	source.open = []github.Issue{
		{Number: 20, BlockedBy: []github.IssueRef{{Number: 21, Repository: repository}}},
		{Number: 10},
	}
	source.byNumber[21] = github.Issue{Number: 21, State: "CLOSED", StateReason: "COMPLETED"}
	resynced := false
	r.source = resyncDuringRead{
		fakeSource: source,
		onRead: func(n int) {
			if n == 21 {
				resynced = true
				store.AwaitDependencyGraph()
			}
		},
	}
	pass(t, r)
	if !resynced || workItem(t, store, 20).Revision != 0 {
		t.Fatal("overlapping resync did not prevent admission")
	}
	checkPublishedOrder(t, store, want)
}

func (a resyncDuringMaterial) IssueMaterial(ctx context.Context, n int, readyLabel string) (admission.Material, error) {
	material, err := a.fakeAdmitter.IssueMaterial(ctx, n, readyLabel)
	a.onRead(n)
	return material, err
}

// Reject deriving projection facts only for admitted WorkItems or stopping
// the ancestry walk at a task that sits between a follow-up and its epic.
func TestScopeQueuesStatusFactsBeforeAdmission(t *testing.T) {
	store := recordedStore(t, "")
	ref := func(n int) github.IssueRef { return github.IssueRef{Number: n, Repository: repository} }
	source := &fakeSource{open: []github.Issue{
		{Number: 10, Parent: ref(11), BlockedBy: []github.IssueRef{ref(13)}},
		{Number: 11, Parent: ref(12), BlockedBy: []github.IssueRef{ref(14)}},
		{Number: 12, Type: issues.EpicType, BlockedBy: []github.IssueRef{ref(15)}},
		{Number: 13, Title: "Skipped", Labels: map[string]github.Attribution{selection.SkipLabel: {}}},
		{Number: 14, Title: "Unadmitted"},
		{Number: 15, Title: "Held design", Labels: map[string]github.Attribution{"design": {}}},
	}}
	r := setupScope(store, source, &fakeAdmitter{cachedDenied: map[int]bool{14: true}})
	source.prs = []github.PR{{HeadRef: r.branch(15), Labels: []string{issues.ActionNeededLabel}}}
	var keys []controlplane.Key
	unsubscribe := store.Subscribe(func(key controlplane.Key) { keys = append(keys, key) })
	defer unsubscribe()
	pass(t, r)
	if got := workItem(t, store, 10); got.Revision != 0 {
		t.Fatalf("admitted waiting issue: %+v", got)
	}
	child := store.Dependencies(10)
	if !slices.Contains(keys, controlplane.IssueKey(10)) || !child.Selected || !child.Admitted ||
		!slices.Equal(child.OpenBlockers, []int{13}) || !slices.Equal(child.InheritsFrom, []int{12}) {
		t.Fatalf("waiting issue facts = %+v, enqueued keys = %v", child, keys)
	}
	if epic := store.Dependencies(12); !slices.Equal(epic.OpenBlockers, []int{15}) {
		t.Fatalf("epic facts = %+v", epic)
	}
	skipped, unadmitted, held := store.Dependencies(13), store.Dependencies(14), store.Dependencies(15)
	if !skipped.Skipped || !unadmitted.Open || unadmitted.Admitted ||
		!held.Held || held.Kind != "design" || held.Title != "Held design" {
		t.Fatalf("blocker facts = %+v, %+v, %+v", skipped, unadmitted, held)
	}
}

// Reject an unfenced Write and a generation read after refreshing material.
func TestScopeDoesNotAdmitFromSupersededGraph(t *testing.T) {
	for _, tc := range []struct {
		name, blockerRepo string
		publishGraph      bool
	}{
		{name: "local blocker", blockerRepo: repository},
		{name: "foreign blocker", blockerRepo: "elsewhere/repo", publishGraph: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := recordedStore(t, "")
			const issue, blocker = 10, 11
			source := &fakeSource{open: []github.Issue{
				{Number: issue},
				{Number: blocker, Labels: map[string]github.Attribution{"excluded": {}}},
			}}
			admitter := &fakeAdmitter{}
			r := setupScope(store, source, admitter)
			resynced := false
			r.admitter = resyncDuringMaterial{
				fakeAdmitter: admitter,
				onRead: func(n int) {
					if n != issue || resynced {
						return
					}
					resynced = true
					store.AwaitDependencyGraph()
					source.open[0].BlockedBy = []github.IssueRef{{Number: blocker, Repository: tc.blockerRepo}}
					// A complete graph has no waiting fact for a foreign blocker.
					// With pending cleared, the generation check must reject the old view.
					if tc.publishGraph && !store.ReplaceDependencies(store.DependencyGraphGeneration(), nil) {
						t.Fatal("could not publish the newer graph")
					}
				},
			}
			pass(t, r)
			if item := workItem(t, store, issue); !resynced || item.Revision != 0 {
				t.Fatalf("overlapping resync ran = %t, WorkItem = %+v", resynced, item)
			}
			pass(t, r)
			if item := workItem(t, store, issue); item.Revision != 0 {
				t.Fatalf("admitted with blocker still present: %+v", item)
			}
			store.AwaitDependencyGraph()
			source.open[0].BlockedBy = nil
			pass(t, r)
			if item := workItem(t, store, issue); item.Revision != 1 || item.Phase != "admitted" {
				t.Fatalf("WorkItem after link removal = %+v, want admitted at revision 1", item)
			}
		})
	}
}

// Reject clearing the pending flag with a walk that overlapped a more recent
// resync or with a walk that could not read an invalidated vertex.
func TestScopeKeepsGraphPendingUntilCurrentWalkCompletes(t *testing.T) {
	store := recordedStore(t, "")
	link := github.IssueRef{Number: 11, Repository: repository}
	source := &fakeSource{open: []github.Issue{{Number: 10}, {Number: 11}}}
	r := setupScope(store, source, &fakeAdmitter{})
	pass(t, r)
	store.AwaitDependencyGraph()
	resynced := false
	r.source = resyncDuringRead{
		fakeSource: source,
		onRead: func(n int) {
			if n == 11 && !resynced {
				resynced = true
				store.AwaitDependencyGraph()
				source.open[0].BlockedBy = []github.IssueRef{link}
			}
		},
	}
	pass(t, r)
	if !resynced || !store.DependencyGraphPending() || store.Dependencies(10).Waiting {
		t.Fatal("overlapping walk published a graph for the newer resync")
	}

	readErr := errors.New("vertex read failed")
	source.readErrors = map[int]error{11: readErr}
	if _, err := r.reconcile(t.Context(), controlplane.ScopeKey); !errors.Is(err, readErr) {
		t.Fatalf("reconcile error = %v, want %v", err, readErr)
	}
	if !store.DependencyGraphPending() {
		t.Fatal("failed vertex read cleared the pending graph")
	}
	delete(source.readErrors, 11)
	pass(t, r)
	if store.DependencyGraphPending() || !store.Dependencies(10).Waiting {
		t.Fatal("a complete current walk did not publish the blocker")
	}
}

// Reject choosing the lowest vertex irrespective of selection, treating a
// foreign number as local, or treating every vertex reached from a cycle as
// cyclic. Design issues and spikes selected through dependencies can represent
// a component, even without a WorkItem.
func TestScopePublishesOpenDependencyCycles(t *testing.T) {
	store := recordedStore(t, "")
	link := func(n int) github.IssueRef { return github.IssueRef{Number: n, Repository: repository} }
	source := &fakeSource{open: []github.Issue{
		{Number: 1, Labels: map[string]github.Attribution{"excluded": {}}, BlockedBy: []github.IssueRef{link(2)}},
		{Number: 2, BlockedBy: []github.IssueRef{link(1)}},
		{Number: 3, Labels: map[string]github.Attribution{"design": {}}, BlockedBy: []github.IssueRef{link(4)}},
		{Number: 4, Labels: map[string]github.Attribution{"spike": {}}, BlockedBy: []github.IssueRef{link(3)}},
		{Number: 5, BlockedBy: []github.IssueRef{link(5)}},
		{Number: 6, Labels: map[string]github.Attribution{selection.SkipLabel: {}}, BlockedBy: []github.IssueRef{link(7)}},
		{Number: 7, Labels: map[string]github.Attribution{"design": {}}, BlockedBy: []github.IssueRef{link(6)}},
		{Number: 8, BlockedBy: []github.IssueRef{link(3), link(2)}},
		{Number: 9, BlockedBy: []github.IssueRef{{Number: 9, Repository: "elsewhere/repo"}}},
	}}
	r := setupScope(store, source, &fakeAdmitter{})
	pass(t, r)
	want := map[int][][2]int{
		1: {{1, 2}, {2, 1}},
		2: {{1, 2}, {2, 1}},
		3: {{3, 4}, {4, 3}},
		4: {{3, 4}, {4, 3}},
		5: {{5, 5}},
		6: {{6, 7}, {7, 6}},
		7: {{6, 7}, {7, 6}},
	}
	raises := map[int]string{}
	for n := 1; n <= 9; n++ {
		fact := store.Dependencies(n)
		if fact.Waiting != (n != 9) || !slices.Equal(fact.Cycle.Edges, want[n]) {
			t.Fatalf("#%d dependency fact = %+v", n, fact)
		}
		if fact.Raise != "" {
			raises[n] = fact.Raise
		}
		if workItem(t, store, n).Revision != 0 {
			t.Fatalf("waiting issue #%d admitted", n)
		}
	}
	if len(raises) != 3 || raises[2] == "" || raises[3] == "" || raises[5] == "" {
		t.Fatalf("cycle representatives = %v", raises)
	}
	slices.Reverse(source.open)
	pass(t, r)
	for n, cause := range raises {
		if store.Dependencies(n).Raise != cause {
			t.Fatalf("reordering changed the identity for #%d", n)
		}
	}
	// The next pass excludes a closed vertex and clears an erased self-link.
	source.byNumber[1] = github.Issue{Number: 1, State: "CLOSED", StateReason: "COMPLETED"}
	source.byNumber[5] = github.Issue{Number: 5, State: "OPEN"}
	pass(t, r)
	for _, n := range []int{1, 2, 5} {
		if fact := store.Dependencies(n); fact.Waiting || len(fact.Cycle.Members) != 0 || fact.Raise != "" {
			t.Fatalf("stale dependency fact for #%d: %+v", n, fact)
		}
	}
	for _, n := range []int{2, 5} {
		if item := workItem(t, store, n); item.Phase != "admitted" {
			t.Fatalf("ready issue #%d = %+v", n, item)
		}
	}
	if keys, err := store.List(t.Context(), controlplane.Decision); err != nil || len(keys) != 0 {
		t.Fatalf("Scope wrote hold checkpoints: %v, %v", keys, err)
	}
}

// Reject waiving an unchanged cycle after release, and admitting the issue
// when the maintainer removes an edge but has yet to release the escalation.
func TestScopeRechecksCycleAfterRelease(t *testing.T) {
	store := recordedStore(t, "")
	source := &fakeSource{open: []github.Issue{
		{Number: 1, BlockedBy: []github.IssueRef{{Number: 1, Repository: repository}}},
	}}
	r := setupScope(store, source, &fakeAdmitter{})
	pass(t, r)
	first := store.Dependencies(1).Raise
	if first == "" {
		t.Fatal("self-link has no representative")
	}
	gh := holdtest.NewGitHub()
	now := testNow
	service, err := decisions.New(store, gh, nil, decisions.Config{Prefix: issues.ToolPrefix, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	cycle := store.Dependencies(1).Cycle
	request := decisions.HoldRequest{Number: 1, Category: decisions.HoldDependencyCycle, Cause: first, Cycle: &cycle}
	holdPass := func() decisions.HoldState {
		t.Helper()
		state, after, err := service.Hold(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		now = now.Add(max(after, time.Second))
		return state
	}
	for range 12 {
		holdPass()
	}
	pass(t, r)
	if store.Dependencies(1).Raise != "" {
		t.Fatal("Scope requested another hold while the first was active")
	}
	delete(gh.IssueLabels, 1)
	if state := holdPass(); state != decisions.Released {
		t.Fatalf("state = %s after release", state)
	}
	pass(t, r)
	request.Cause = store.Dependencies(1).Raise
	if request.Cause == "" || request.Cause == first {
		t.Fatalf("still cyclic after release, cause = %q", request.Cause)
	}
	for range 12 {
		holdPass()
	}
	if len(gh.Posted[1]) != 2 {
		t.Fatalf("statements after unchanged cycle was released = %v", gh.Posted[1])
	}
	source.open[0].BlockedBy = nil
	pass(t, r)
	if fact := store.Dependencies(1); fact.Waiting || fact.Raise != "" {
		t.Fatalf("removed edge left stale membership: %+v", fact)
	}
	if workItem(t, store, 1).Revision != 0 {
		t.Fatal("admitted before release")
	}
	delete(gh.IssueLabels, 1)
	if state := holdPass(); state != decisions.Released {
		t.Fatalf("state = %s after release", state)
	}
	pass(t, r)
	if workItem(t, store, 1).Phase != "admitted" {
		t.Fatal("ready issue did not resume after release")
	}
}

// Reject using the stale list entry for a skipped control issue after a
// keyed read has observed the maintainer's dependency edit.
func TestScopeRefreshesSkippedCycleVertexAfterRelease(t *testing.T) {
	store := recordedStore(t, "")
	control := markedIssue(controlNumber)
	control.BlockedBy = []github.IssueRef{{Number: 1, Repository: repository}}
	source := &fakeSource{open: []github.Issue{
		control,
		{Number: 1, BlockedBy: []github.IssueRef{{Number: controlNumber, Repository: repository}}},
	}}
	r := setupScope(store, source, &fakeAdmitter{})
	source.byNumber[controlNumber] = control
	pass(t, r)
	fact := store.Dependencies(1)
	if fact.Raise == "" || !slices.Equal(fact.Cycle.Members, []int{1, controlNumber}) {
		t.Fatalf("cycle through control issue = %+v", fact)
	}
	gh := holdtest.NewGitHub()
	now := testNow
	service, err := decisions.New(store, gh, nil, decisions.Config{Prefix: issues.ToolPrefix, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	request := decisions.HoldRequest{Number: 1, Category: decisions.HoldDependencyCycle, Cause: fact.Raise, Cycle: &fact.Cycle}
	holdPass := func() decisions.HoldState {
		t.Helper()
		state, after, err := service.Hold(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		now = now.Add(max(after, time.Second))
		return state
	}
	for range 12 {
		holdPass()
	}
	control.BlockedBy = nil
	source.byNumber[controlNumber] = control
	delete(gh.IssueLabels, 1)
	if state := holdPass(); state != decisions.Released {
		t.Fatalf("state after release = %s", state)
	}
	pass(t, r)
	if fact := store.Dependencies(1); len(fact.Cycle.Members) != 0 || fact.Raise != "" || !fact.Waiting {
		t.Fatalf("stale cycle after link removed: %+v", fact)
	}
	if len(gh.Posted[1]) != 1 {
		t.Fatalf("statements after release = %v", gh.Posted[1])
	}
}
