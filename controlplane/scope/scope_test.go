package scope

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/github"
)

const repository = "o/r"

const testConfig = `[commands]
check = ["test"]
timeout = "1m"
[work]
ready_label = "vouched"
[labels]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
priorities = ["p0", "p1"]
area_prefix = "area/"
exclude = ["excluded"]
`

type fakeSource struct {
	open        []github.Issue
	byNumber    map[int]github.Issue
	readErrors  map[int]error
	reads       []int
	refreshed   []int
	invalidated []int
}

func (f *fakeSource) OpenIssues() []github.Issue { return f.open }

func (f *fakeSource) Issue(_ context.Context, n int) (github.Issue, error) {
	f.reads = append(f.reads, n)
	return f.find(n)
}

func (f *fakeSource) RefreshIssue(_ context.Context, n int) (github.Issue, error) {
	f.refreshed = append(f.refreshed, n)
	return f.find(n)
}

func (f *fakeSource) InvalidateIssue(n int) { f.invalidated = append(f.invalidated, n) }

func (f *fakeSource) find(n int) (github.Issue, error) {
	if err := f.readErrors[n]; err != nil {
		return github.Issue{}, err
	}
	if issue, ok := f.byNumber[n]; ok {
		return issue, nil
	}
	for _, issue := range f.open {
		if issue.Number == n {
			issue.State = "OPEN"
			return issue, nil
		}
	}
	return github.Issue{}, github.ErrNotFound
}

type fakeAdmitter struct {
	cachedDenied, freshDenied map[int]bool
	freshErrors               map[int]error
	freshReads                []int
}

func (*fakeAdmitter) TrustedAccount(_ context.Context, id int64) (bool, error) {
	return id == maintainerID || id == appID, nil
}

func (f *fakeAdmitter) IssueAdmitted(_ context.Context, issue github.Issue, readyLabel string) (bool, error) {
	return readyLabel == "vouched" && !f.cachedDenied[issue.Number], nil
}

func (f *fakeAdmitter) IssueMaterial(_ context.Context, n int, readyLabel string) (admission.Material, error) {
	f.freshReads = append(f.freshReads, n)
	return admission.Material{Admitted: readyLabel == "vouched" && !f.freshDenied[n]}, f.freshErrors[n]
}

func openStore(t *testing.T) *controlplane.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "store.db")
	if _, err := controlplane.Init(t.Context(), path, repository, false); err != nil {
		t.Fatal(err)
	}
	store, err := controlplane.Open(t.Context(), path, repository)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func recordedStore(t *testing.T, extra string) *controlplane.Store {
	t.Helper()
	store := configuredStore(t, extra)
	record := controlRecord{Issue: github.KeyedCreate{ObjectID: controlNumber, IntentAt: testNow}}
	if err := record.save(t.Context(), store, "", "control issue checkpointed"); err != nil {
		t.Fatal(err)
	}
	return store
}

func configuredStore(t *testing.T, extra string) *controlplane.Store {
	t.Helper()
	store := openStore(t)
	if err := store.RecordTarget([]byte(testConfig+extra), "config"); err != nil {
		t.Fatal(err)
	}
	return store
}

func setupScope(store *controlplane.Store, source *fakeSource, admitter *fakeAdmitter) reconciler {
	if source.byNumber == nil {
		source.byNumber = make(map[int]github.Issue)
	}
	source.byNumber[controlNumber] = markedIssue(controlNumber)
	return reconciler{
		store: store, source: source, admitter: admitter,
		github: &fakeControlGitHub{source: source}, now: func() time.Time { return testNow },
	}
}

func pass(t *testing.T, r reconciler) {
	t.Helper()
	if after, err := r.reconcile(t.Context(), controlplane.ScopeKey); err != nil || after != time.Minute {
		t.Fatalf("reconcile = (%v, %v), want a retry in one minute", after, err)
	}
}

func workItem(t *testing.T, store *controlplane.Store, n int) controlplane.Resource {
	t.Helper()
	item, err := store.Get(t.Context(), controlplane.IssueKey(n))
	if err != nil {
		t.Fatal(err)
	}
	return item
}

func events(t *testing.T, store *controlplane.Store) []controlplane.Event {
	t.Helper()
	got, err := store.EventsAfter(t.Context(), controlplane.WorkItem, "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// Reject treating blockers absent from the open snapshot as complete, and
// admitting after seeing only one of two completed blockers.
func TestScopeWaitsForEveryBlocker(t *testing.T) {
	store := recordedStore(t, "")
	dependent := github.Issue{Number: 1, BlockedBy: []github.IssueRef{
		{Number: 2, Repository: repository}, {Number: 3, Repository: "O/R"},
	}}
	source := &fakeSource{
		open: []github.Issue{dependent},
		byNumber: map[int]github.Issue{
			2: {Number: 2, State: "CLOSED", StateReason: "COMPLETED"},
		},
	}
	r := setupScope(store, source, &fakeAdmitter{})
	for _, tc := range []struct{ state, reason string }{
		{"", ""}, // not found
		{"OPEN", ""},
		{"CLOSED", "NOT_PLANNED"},
	} {
		if tc.state != "" {
			source.byNumber[3] = github.Issue{Number: 3, State: tc.state, StateReason: tc.reason}
		}
		pass(t, r)
		if got := workItem(t, store, 1); got.Revision != 0 {
			t.Fatalf("admitted with blocker state %q, reason %q: %+v", tc.state, tc.reason, got)
		}
	}

	source.byNumber[3] = github.Issue{Number: 3, State: "CLOSED", StateReason: "COMPLETED"}
	source.open[0].BlockedBy[1].Repository = "other/r"
	pass(t, r)
	if got := workItem(t, store, 1); got.Revision != 0 {
		t.Fatalf("admitted with a cross-repository blocker: %+v", got)
	}
	source.open[0].BlockedBy[1].Repository = repository
	pass(t, r)
	if got := workItem(t, store, 1); got.Revision != 1 || got.Phase != "admitted" || string(got.Data) != `{"issue":1}` {
		t.Fatalf("WorkItem after both blockers completed = %+v", got)
	}
}

// Reject swallowing an indeterminate blocker read and admitting other work
// from a pass that could not determine readiness.
func TestScopeRetriesBlockerReadFailure(t *testing.T) {
	store := recordedStore(t, "")
	readErr := errors.New("GitHub unavailable")
	source := &fakeSource{
		open:       []github.Issue{{Number: 1}, {Number: 2, BlockedBy: []github.IssueRef{{Number: 3, Repository: repository}}}},
		readErrors: map[int]error{3: readErr},
	}
	r := setupScope(store, source, &fakeAdmitter{})
	if _, err := r.reconcile(t.Context(), controlplane.ScopeKey); !errors.Is(err, readErr) {
		t.Fatalf("reconcile error = %v, want blocker read failure", err)
	}
	if got := events(t, store); len(got) != 0 {
		t.Fatalf("admitted after a failed blocker read: %+v", got)
	}
}

// Reject admitting from a list snapshot whose dependency links were invalidated.
func TestScopeReadsUpdatedLinks(t *testing.T) {
	store := recordedStore(t, "")
	source := &fakeSource{
		open: []github.Issue{{Number: 1}},
		byNumber: map[int]github.Issue{
			1: {Number: 1, State: "OPEN", BlockedBy: []github.IssueRef{{Number: 2, Repository: repository}}},
			2: {Number: 2, State: "OPEN"},
		},
	}
	pass(t, setupScope(store, source, &fakeAdmitter{}))
	if got := events(t, store); len(got) != 0 {
		t.Fatalf("admitted an issue with a newly added blocker: %+v", got)
	}
}

// Reject admitting by issue number or leaving priority out of WorkOrder.
func TestScopeAdmitsTopPriorityFirst(t *testing.T) {
	store := recordedStore(t, "")
	source := &fakeSource{open: []github.Issue{
		{Number: 3},
		{Number: 9, Labels: map[string]github.Attribution{"p0": {}}},
	}}
	r := setupScope(store, source, &fakeAdmitter{})
	controller, err := newController(store, source, r.admitter, r.github, r.now)
	if err != nil {
		t.Fatal(err)
	}
	writes := make(chan controlplane.Key, len(source.open))
	unsubscribe := store.Subscribe(func(key controlplane.Key) {
		if key.Kind == controlplane.WorkItem {
			writes <- key
		}
	})
	defer unsubscribe()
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
	for range source.open {
		select {
		case <-writes:
		case <-ctx.Done():
			t.Fatal("Scope did not admit both issues during startup resync")
		}
	}
	if got := events(t, store); len(got) != 2 || got[0].ResourceID != "9" || got[0].Cause != "admitted at place 1" ||
		got[1].ResourceID != "3" || got[1].Cause != "admitted at place 2" {
		t.Fatalf("admission events = %+v, want #9 at place 1 then #3 at place 2", got)
	}
}

// Reject treating the cached check as decisive or bypassing it for a freshly
// admitted issue. A fresh error for the highest-ranked issue must stop the pass.
func TestScopeRequiresBothAdmissionChecks(t *testing.T) {
	store := recordedStore(t, "")
	source := &fakeSource{open: []github.Issue{
		{Number: 1, Labels: map[string]github.Attribution{"p0": {}}}, {Number: 2}, {Number: 3}, {Number: 4},
	}}
	refreshErr := errors.New("refresh failed")
	admitter := &fakeAdmitter{
		cachedDenied: map[int]bool{2: true}, freshDenied: map[int]bool{3: true}, freshErrors: map[int]error{1: refreshErr},
	}
	r := setupScope(store, source, admitter)
	if _, err := r.reconcile(t.Context(), controlplane.ScopeKey); !errors.Is(err, refreshErr) {
		t.Fatalf("reconcile error = %v, want refresh failure", err)
	}
	if !slices.Equal(admitter.freshReads, []int{1}) || len(events(t, store)) != 0 {
		t.Fatalf("admission continued after a failed refresh: read %v", admitter.freshReads)
	}
	delete(admitter.freshErrors, 1)
	admitter.freshReads = nil
	pass(t, r)
	if got := events(t, store); len(got) != 2 || got[0].ResourceID != "1" || got[1].ResourceID != "4" {
		t.Fatalf("admission events = %+v, want only #1 and #4", got)
	}
	if !slices.Equal(admitter.freshReads, []int{1, 3, 4}) {
		t.Fatalf("fresh reads = %v, want #1, #3 and #4", admitter.freshReads)
	}
}

// Reject overwriting a pre-existing WorkItem or rewriting an admitted row on
// replay, including a silent rewrite that leaves no new phase event.
func TestScopeDoesNotAdmitTwice(t *testing.T) {
	store := recordedStore(t, "")
	if changed, err := store.Write(t.Context(), controlplane.IssueKey(2), controlplane.Change{
		Phase: "working", Data: []byte(`{"issue":2}`), Cause: "work started",
	}); err != nil || !changed {
		t.Fatalf("seed WorkItem = (%v, %v)", changed, err)
	}
	admitter := &fakeAdmitter{}
	r := setupScope(store, &fakeSource{open: []github.Issue{{Number: 1}, {Number: 2}}}, admitter)
	pass(t, r)
	pass(t, r)
	if got := events(t, store); len(got) != 2 || got[0].ResourceID != "2" || got[1].ResourceID != "1" {
		t.Fatalf("phase events = %+v, want one event per issue", got)
	}
	if got := workItem(t, store, 1); got.Revision != 1 || got.Phase != "admitted" {
		t.Fatalf("repeated pass changed the admitted WorkItem: %+v", got)
	}
	if got := workItem(t, store, 2); got.Revision != 1 || got.Phase != "working" {
		t.Fatalf("repeated pass changed the existing WorkItem: %+v", got)
	}
	if !slices.Equal(admitter.freshReads, []int{1}) {
		t.Fatalf("fresh reads = %v, want only #1 once", admitter.freshReads)
	}
}

// Reject running admission under assumed defaults before a target is recorded.
func TestScopeAwaitsTarget(t *testing.T) {
	store := openStore(t)
	pass(t, reconciler{store: store})
	if got := events(t, store); len(got) != 0 {
		t.Fatalf("admitted without a target configuration: %+v", got)
	}
}
