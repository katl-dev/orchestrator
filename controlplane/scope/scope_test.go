package scope

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/control"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/release"
	"github.com/katl-dev/orchestrator/controlplane/selection"
	"github.com/katl-dev/orchestrator/controlplane/workitem"
	"github.com/katl-dev/orchestrator/issues"
)

const repository = "o/r"

const testConfig = `[commands]
check = ["test"]
timeout = "1m"
[work]
ready_label = "vouched"
[priority]
field = "Urgency"
options = ["p0", "p1", "p2", "p3"]
pull_request_labels = ["priority/p0", "priority/p1", "priority/p2", "priority/p3"]
[labels]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
area_prefix = "area/"
exclude = ["excluded"]
`

type fakeSource struct {
	fields      []issues.SingleSelectField
	fieldsRead  bool
	open        []github.Issue
	prs         []github.PR
	byNumber    map[int]github.Issue
	readErrors  map[int]error
	reads       []int
	refreshed   []int
	invalidated []int
}

func (f *fakeSource) OpenIssues() []github.Issue { return f.open }
func (f *fakeSource) OpenPRs() []github.PR       { return f.prs }
func (f *fakeSource) HasResynced() bool          { return true }

func (f *fakeSource) IssueFields() ([]issues.SingleSelectField, bool) {
	return f.fields, f.fieldsRead
}

func completeFields() []issues.SingleSelectField {
	return []issues.SingleSelectField{{Name: "Urgency", Options: []string{"p3", "P2", "p1", "p0", "other"}}}
}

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
	record := control.Record{Issue: github.KeyedCreate{ObjectID: controlNumber, IntentAt: testNow}}
	if err := record.Save(t.Context(), store, "", "control issue checkpointed"); err != nil {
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
	source.fields, source.fieldsRead = completeFields(), true
	if source.byNumber == nil {
		source.byNumber = make(map[int]github.Issue)
	}
	source.byNumber[controlNumber] = markedIssue(controlNumber)
	return reconciler{
		store:    store,
		source:   source,
		admitter: admitter,
		github:   &fakeControlGitHub{source: source},
		branch:   workitem.Branch,
		now:      func() time.Time { return testNow },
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
	dependent := github.Issue{
		Number: 1,
		BlockedBy: []github.IssueRef{
			{Number: 2, Repository: repository},
			{Number: 3, Repository: "O/R"},
		},
	}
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

func TestScopeAdmitsBlockingSpikes(t *testing.T) {
	blockedBy := func(numbers ...int) []github.IssueRef {
		var refs []github.IssueRef
		for _, n := range numbers {
			refs = append(refs, github.IssueRef{Number: n, Repository: repository})
		}
		return refs
	}
	spike := map[string]github.Attribution{"spike": {}}
	for _, tc := range []struct {
		name         string
		config       string
		open         []github.Issue
		cachedDenied map[int]bool
		wantAdmitted []int
	}{
		{
			name: "direct blocker",
			open: []github.Issue{
				{Number: 1, BlockedBy: blockedBy(2)},
				{Number: 2, Labels: spike},
			},
			wantAdmitted: []int{2},
		},
		{
			// Reject stopping at the first hop or admitting the unprioritized design.
			name: "through design",
			open: []github.Issue{
				{Number: 1, BlockedBy: blockedBy(3)},
				{Number: 3, Labels: map[string]github.Attribution{"design": {}}, BlockedBy: blockedBy(4)},
				{Number: 4, Labels: spike},
			},
			wantAdmitted: []int{4},
		},
		{
			// Reject selecting every spike or walking from a task that cannot be selected.
			name: "unselected spikes",
			open: []github.Issue{
				{Number: 1, Labels: map[string]github.Attribution{selection.SkipLabel: {}}, BlockedBy: blockedBy(2)},
				{Number: 2, Labels: spike},
				{Number: 3, Labels: map[string]github.Attribution{"excluded": {}}, BlockedBy: blockedBy(4)},
				{Number: 4, Labels: spike},
				{Number: 5, BlockedBy: blockedBy(6)},
				{Number: 6, Labels: map[string]github.Attribution{"spike": {}, "excluded": {}}},
				{Number: 7, Labels: spike},
				{Number: 8, BlockedBy: blockedBy(9)},
				{Number: 9, Labels: spike},
			},
			cachedDenied: map[int]bool{8: true},
		},
		{
			// Reject looping on a cycle or admitting a spike with open blockers.
			name: "cycle with an eligible blocker",
			open: []github.Issue{
				{Number: 1, BlockedBy: blockedBy(6)},
				{Number: 5, Labels: spike, BlockedBy: blockedBy(6, 7)},
				{Number: 6, Labels: spike, BlockedBy: blockedBy(5)},
				{Number: 7, Labels: spike},
			},
			wantAdmitted: []int{7},
		},
		{
			// Reject requiring the blocking spike to carry the milestone itself.
			name:   "blocker outside the named milestone",
			config: "[scope]\nmilestone = \"next\"\n",
			open: []github.Issue{
				{Number: 1, BlockedBy: blockedBy(2), Milestone: github.Milestone{Number: 10, Title: "next"}},
				{Number: 2, Labels: spike},
			},
			wantAdmitted: []int{2},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := recordedStore(t, tc.config)
			source := &fakeSource{open: tc.open}
			pass(t, setupScope(store, source, &fakeAdmitter{cachedDenied: tc.cachedDenied}))
			for _, issue := range tc.open {
				item := workItem(t, store, issue.Number)
				if slices.Contains(tc.wantAdmitted, issue.Number) {
					if item.Phase != "admitted" {
						t.Errorf("issue #%d phase = %q, want admitted", issue.Number, item.Phase)
					}
				} else if item.Revision != 0 {
					t.Errorf("issue #%d unexpectedly has a WorkItem: %+v", issue.Number, item)
				}
			}
		})
	}
}

// Reject walking through an ineligible spike even if the walk leaves it unselected.
func TestScopeStopsAtIneligibleSpikeBlockers(t *testing.T) {
	for _, tc := range []struct {
		name    string
		skipped bool
		denied  bool
		named   bool
	}{
		{name: "skipped", skipped: true},
		{name: "unadmitted", denied: true},
		{name: "skipped with named milestone", skipped: true, named: true},
		{name: "unadmitted with named milestone", denied: true, named: true},
		{name: "eligible"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var config string
			task := github.Issue{Number: 1, BlockedBy: []github.IssueRef{{Number: 2, Repository: repository}}}
			if tc.named {
				config = "[scope]\nmilestone = \"next\"\n"
				task.Milestone = github.Milestone{Number: 10, Title: "next"}
			}
			labels := map[string]github.Attribution{"spike": {}}
			if tc.skipped {
				labels[selection.SkipLabel] = github.Attribution{}
			}
			store := recordedStore(t, config)
			source := &fakeSource{open: []github.Issue{
				task,
				{Number: 2, Labels: labels, BlockedBy: []github.IssueRef{{Number: 3, Repository: repository}}},
				{Number: 3, Labels: map[string]github.Attribution{"spike": {}}},
			}}
			admitter := &fakeAdmitter{cachedDenied: map[int]bool{2: tc.denied}}
			pass(t, setupScope(store, source, admitter))

			if item := workItem(t, store, 2); item.Revision != 0 {
				t.Errorf("issue #2 unexpectedly has a WorkItem: %+v", item)
			}
			item := workItem(t, store, 3)
			if !tc.skipped && !tc.denied {
				if item.Phase != "admitted" || string(item.Data) != `{"issue":3}` {
					t.Errorf("issue #3 WorkItem = %+v, want admitted with issue data", item)
				}
			} else if item.Revision != 0 {
				t.Errorf("issue #3 unexpectedly has a WorkItem: %+v", item)
			}
		})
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
		{Number: 9, FieldValues: map[string]string{"Urgency": "p0"}},
	}}
	r := setupScope(store, source, &fakeAdmitter{})
	controller, err := newController(store, source, r.admitter, r.github, r.branch, r.now)
	if err != nil {
		t.Fatal(err)
	}
	writes := make(chan struct{}, 1)
	unsubscribe := store.Subscribe(func(key controlplane.Key) {
		if key.Kind == controlplane.WorkItem {
			select {
			case writes <- struct{}{}:
			default:
			}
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
	got := events(t, store)
	for len(got) < len(source.open) {
		select {
		case <-writes:
			got = events(t, store)
		case <-ctx.Done():
			t.Fatal("Scope did not admit both issues during startup resync")
		}
	}
	if len(got) != 2 || got[0].ResourceID != "9" || got[0].Cause != "admitted at place 1" ||
		got[1].ResourceID != "3" || got[1].Cause != "admitted at place 2" {
		t.Fatalf("admission events = %+v, want #9 at place 1 then #3 at place 2", got)
	}
}

// Reject treating the cached check as decisive or bypassing it for a freshly
// admitted issue. A fresh error for the highest-ranked issue must stop the pass.
func TestScopeRequiresBothAdmissionChecks(t *testing.T) {
	store := recordedStore(t, "")
	source := &fakeSource{open: []github.Issue{
		{Number: 1, FieldValues: map[string]string{"Urgency": "p0"}},
		{Number: 2},
		{Number: 3},
		{Number: 4},
	}}
	refreshErr := errors.New("refresh failed")
	admitter := &fakeAdmitter{
		cachedDenied: map[int]bool{2: true},
		freshDenied:  map[int]bool{3: true},
		freshErrors:  map[int]error{1: refreshErr},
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
		Phase: "working",
		Data:  []byte(`{"issue":2}`),
		Cause: "work started",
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

// Reject admitting a release issue with an edited body or a marked App
// issue with no checkpoint, while still admitting another author's issue.
func TestScopeSkipsReleaseIssues(t *testing.T) {
	store := recordedStore(t, "[scope]\nmilestone = \"next-release\"\n")
	rec := release.Record{Key: "4-0", Milestone: 4, Issue: github.KeyedCreate{ObjectID: 1}}
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Write(t.Context(), controlplane.Key{Kind: controlplane.Release, ID: rec.Key}, controlplane.Change{
		Phase: string(release.Planning),
		Data:  data,
		Cause: "release issue checkpointed",
	}); err != nil {
		t.Fatal(err)
	}
	milestone := github.Milestone{Number: 4, Title: "next-release"}
	body := issues.Marker(issues.ToolPrefix, "release-issue", "4-0")
	admitter := &fakeAdmitter{}
	r := setupScope(store, &fakeSource{open: []github.Issue{
		{Number: 1, Milestone: milestone, Author: github.Actor{ID: appID}, Body: "Edited release plan."},
		{Number: 2, Milestone: milestone, Author: github.Actor{ID: appID}, Body: body},
		{Number: 3, Milestone: milestone, Author: github.Actor{ID: maintainerID}, Body: body},
	}}, admitter)
	pass(t, r)
	if !slices.Equal(admitter.freshReads, []int{3}) {
		t.Fatalf("fresh admission reads = %v, want only the maintainer's #3", admitter.freshReads)
	}
	for _, n := range []int{1, 2} {
		if item := workItem(t, store, n); item.Revision != 0 {
			t.Errorf("Scope made a WorkItem for release issue #%d: %+v", n, item)
		}
	}
	if item := workItem(t, store, 3); item.Phase != "admitted" {
		t.Errorf("Scope did not admit the maintainer's issue: %+v", item)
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

// Reject ranking by labels, assuming unknown options are faults, dropping
// the lowest priority, or failing to pass a waiting issue's rank to WorkOrder.
func TestScopeRanksFieldPriorities(t *testing.T) {
	store := recordedStore(t, "")
	source := &fakeSource{open: []github.Issue{
		{Number: 1, Labels: map[string]github.Attribution{"priority/p0": {}}},
		{Number: 2, FieldValues: map[string]string{"Urgency": "other"}},
		{Number: 3, Labels: map[string]github.Attribution{"design": {}, "priority/p0": {}}},
		{Number: 4, Labels: map[string]github.Attribution{"design": {}}, FieldValues: map[string]string{"Urgency": "p3"}},
		{Number: 5, FieldValues: map[string]string{"Urgency": "p3"}, BlockedBy: []github.IssueRef{{Number: 8, Repository: repository}}},
		{Number: 6, FieldValues: map[string]string{"Urgency": "p2"}},
		{Number: 7, FieldValues: map[string]string{"Urgency": "P1"}, Labels: map[string]github.Attribution{"priority/p0": {}}},
		{Number: 8},
		{Number: 9, FieldValues: map[string]string{"Urgency": "p0"}},
	}}
	pass(t, setupScope(store, source, &fakeAdmitter{}))
	var got []string
	for _, event := range events(t, store) {
		got = append(got, event.ResourceID)
	}
	want := []string{"9", "4", "7", "6", "8", "1", "2"}
	if !slices.Equal(got, want) {
		t.Fatalf("admission order = %v, want %v", got, want)
	}
}

// Reject ignoring either the no-plan label or the configured risk label.
func TestScopeAdmitsDirectTaskBeforePlanning(t *testing.T) {
	for _, tc := range []struct {
		name   string
		labels map[string]github.Attribution
		want   []string
	}{
		{"direct", map[string]github.Attribution{issues.NoPlanLabel: {}}, []string{"2", "1"}},
		{"risky", map[string]github.Attribution{issues.NoPlanLabel: {}, "RISK": {}}, []string{"1", "2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := recordedStore(t, "[risk]\nlabel = \"risk\"\n")
			source := &fakeSource{open: []github.Issue{
				{Number: 1, FieldValues: map[string]string{"Urgency": "p1"}},
				{Number: 2, Labels: tc.labels},
			}}
			pass(t, setupScope(store, source, &fakeAdmitter{}))
			var got []string
			for _, event := range events(t, store) {
				got = append(got, event.ResourceID)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("admission order = %v, want %v", got, tc.want)
			}
		})
	}
}

// Reject treating an unread or incomplete field list as an empty priority on
// every issue. Admission resumes when the configured field is whole again.
func TestScopeRequiresCompletePriorityField(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fields []issues.SingleSelectField
		read   bool
		fault  string
	}{
		{name: "unread", fault: "have not been read"},
		{name: "missing field", read: true, fields: []issues.SingleSelectField{}, fault: "missing from repository single-select fields"},
		{name: "missing option", read: true, fields: []issues.SingleSelectField{{Name: "Urgency", Options: []string{"p0", "p1", "p2"}}}, fault: "missing configured option \"p3\""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := recordedStore(t, "")
			source := &fakeSource{open: []github.Issue{{Number: 1}}}
			r := setupScope(store, source, &fakeAdmitter{})
			pass(t, r)
			want := []controlplane.Ranked{{Number: 1, Place: 1}}
			checkPublishedOrder(t, store, want)
			source.open = append(source.open, github.Issue{Number: 2, FieldValues: map[string]string{"Urgency": "p0"}})
			source.fields, source.fieldsRead = tc.fields, tc.read
			_, err := r.reconcile(t.Context(), controlplane.ScopeKey)
			if err == nil || !strings.Contains(err.Error(), "Urgency") || !strings.Contains(err.Error(), tc.fault) {
				t.Fatalf("reconcile error = %v, want priority fault %q", err, tc.fault)
			}
			if workItem(t, store, 1).Revision != 1 || workItem(t, store, 2).Revision != 0 {
				t.Fatal("priority fault changed admitted work or allowed new admission")
			}
			checkPublishedOrder(t, store, want)
			source.fields, source.fieldsRead = completeFields(), true
			pass(t, r)
			if workItem(t, store, 2).Revision != 1 {
				t.Fatal("admission did not resume after field recovery")
			}
		})
	}
}

// Reject blocking the control issue's own maintenance on priority data.
func TestScopeMaintainsControlIssueDuringPriorityFault(t *testing.T) {
	now := testNow
	r, api := freshScope(t, &now)
	api.source.fields, api.source.fieldsRead = nil, false
	if _, err := r.reconcile(t.Context(), controlplane.ScopeKey); err == nil || !strings.Contains(err.Error(), "have not been read") {
		t.Fatalf("reconcile error = %v, want unread field fault", err)
	}
	if len(api.created) != 1 || workItem(t, r.store, 1).Revision != 0 {
		t.Fatal("priority fault prevented keeping the control issue or allowed admission")
	}
}

// Reject letting a priority label or a lower field option admit work outside
// the named milestone under the top-priority exception.
func TestScopeAdmitsTopFieldPriorityOutsideMilestone(t *testing.T) {
	store := recordedStore(t, "[scope]\nmilestone = \"next\"\n")
	source := &fakeSource{open: []github.Issue{
		{Number: 1, Milestone: github.Milestone{Number: 10, Title: "next"}},
		{Number: 2, Labels: map[string]github.Attribution{"priority/p0": {}}},
		{Number: 3, FieldValues: map[string]string{"Urgency": "p1"}, Labels: map[string]github.Attribution{"priority/p0": {}}},
		{Number: 4, FieldValues: map[string]string{"Urgency": "p0"}},
	}}
	pass(t, setupScope(store, source, &fakeAdmitter{}))
	var got []string
	for _, event := range events(t, store) {
		got = append(got, event.ResourceID)
	}
	if !slices.Equal(got, []string{"4", "1"}) {
		t.Fatalf("admitted = %v, want only top priority #4 and milestone issue #1", got)
	}
}
