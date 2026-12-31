package scope

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/control"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/workitem"
	"github.com/katl-dev/orchestrator/issues"
)

const (
	controlNumber = 90
	maintainerID  = 7
	appID         = 99
)

var testNow = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func markedIssue(n int) github.Issue {
	return github.Issue{
		Number: n,
		State:  "OPEN",
		Author: github.Actor{ID: appID, Bot: true},
		Body:   issues.Marker(prefix, control.IssueKind, control.IssueMarkerKey),
	}
}

type fakeControlGitHub struct {
	source           *fakeSource
	created          []github.Issue
	firstCreateError error
	since            []time.Time
	lookup           []github.Issue
	lookupError      error
	closes           [][2]int
	closeError       error
	reopened         []int
	posted           []github.Comment
	commentError     error
}

func (*fakeControlGitHub) AppAccountID(context.Context) (int64, error) { return appID, nil }

func (f *fakeControlGitHub) AppIssuesSince(_ context.Context, since time.Time) ([]github.Issue, error) {
	f.since = append(f.since, since)
	return f.lookup, f.lookupError
}

func (f *fakeControlGitHub) CreateIssue(_ context.Context, title, body string, _ int, _ []string, _ []github.IssueFieldValue) (int64, error) {
	n := controlNumber + len(f.created)
	issue := markedIssue(n)
	issue.Title, issue.Body = title, body
	f.created = append(f.created, issue)
	if len(f.created) == 1 && f.firstCreateError != nil {
		return 0, f.firstCreateError
	}
	f.source.byNumber[n] = issue
	f.source.open = append(f.source.open, issue)
	return int64(n), nil
}

func (f *fakeControlGitHub) CloseIssueAsDuplicate(_ context.Context, n, of int) error {
	f.closes = append(f.closes, [2]int{n, of})
	if f.closeError != nil && !errors.Is(f.closeError, context.DeadlineExceeded) {
		return f.closeError
	}
	issue, err := f.source.find(n)
	if err != nil {
		return err
	}
	issue.State, issue.StateReason = "CLOSED", "DUPLICATE"
	f.source.byNumber[n] = issue
	return f.closeError
}

func (f *fakeControlGitHub) ReopenIssue(_ context.Context, n int) error {
	f.reopened = append(f.reopened, n)
	issue := f.source.byNumber[n]
	issue.State = "OPEN"
	f.source.byNumber[n] = issue
	return nil
}

func (f *fakeControlGitHub) IssueComments(context.Context, int) ([]github.Comment, error) {
	return f.posted, nil
}

func (f *fakeControlGitHub) CreateComment(_ context.Context, _ int, body string) (int64, error) {
	if f.commentError != nil && !errors.Is(f.commentError, context.DeadlineExceeded) {
		return 0, f.commentError
	}
	id := int64(len(f.posted) + 1)
	f.posted = append(f.posted, github.Comment{ID: id, Body: body, Author: github.Actor{ID: appID}})
	return id, f.commentError
}

func scopeRecord(t *testing.T, store *controlplane.Store) control.Record {
	t.Helper()
	record, err := control.Read(t.Context(), store)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func freshScope(t *testing.T, now *time.Time) (reconciler, *fakeControlGitHub) {
	t.Helper()
	source := &fakeSource{byNumber: make(map[int]github.Issue), open: []github.Issue{{Number: 1}}}
	source.fields, source.fieldsRead = completeFields(), true
	api := &fakeControlGitHub{source: source}
	return reconciler{
		store:    configuredStore(t, ""),
		github:   api,
		source:   source,
		admitter: &fakeAdmitter{},
		branch:   workitem.Branch,
		now:      func() time.Time { return *now },
	}, api
}

// Reject opening a control issue on each pass and admitting the App's issue.
func TestScopeOpensOneControlIssue(t *testing.T) {
	now := testNow
	r, api := freshScope(t, &now)
	for range 4 {
		pass(t, r)
		now = now.Add(interval)
	}
	row, err := r.store.Get(t.Context(), controlplane.ScopeKey)
	events := events(t, r.store)
	if err != nil || row.Phase != "open" || len(api.created) != 1 ||
		len(events) != 1 || events[0].ResourceID != "1" {
		t.Fatalf("Scope phase=%q, error=%v, creates=%v, WorkItem events=%v", row.Phase, err, api.created, events)
	}
	issue := api.created[0]
	for _, text := range []string{actionNeeded, "pause new work and releases", "Work in flight finishes", "resume"} {
		if !strings.Contains(issue.Body, text) {
			t.Errorf("control issue body lacks %q: %s", text, issue.Body)
		}
	}
	if !control.HasMarker(issue) {
		t.Fatalf("control issue body has no marker footer: %s", issue.Body)
	}
}

// Leave work waiting through five empty observations before the repeated create.
func repeatControlCreate(t *testing.T, r reconciler, api *fakeControlGitHub, now *time.Time) {
	t.Helper()
	api.firstCreateError = context.DeadlineExceeded
	for i := range 5 {
		after, err := r.reconcile(t.Context(), controlplane.ScopeKey)
		if err != nil || after <= 0 || after > interval || len(api.created) != 1 || len(api.since) != i ||
			workItem(t, r.store, 1).Revision != 0 || scopeRecord(t, r.store).Issue.ObjectID != 0 {
			t.Fatalf("pending pass %d: after=%v, err=%v, creates=%d, lookups=%d", i, after, err, len(api.created), len(api.since))
		}
		*now = scopeRecord(t, r.store).Issue.NextAt
	}
	pass(t, r)
	if len(api.created) != 2 || len(api.since) != 5 || workItem(t, r.store, 1).Revision == 0 {
		t.Fatalf("after repeat: creates=%d, lookups=%d", len(api.created), len(api.since))
	}
	for _, since := range api.since {
		if want := testNow.Add(-5 * time.Minute); !since.Equal(want) {
			t.Errorf("looked up since %v, want %v", since, want)
		}
	}
	if !control.HasMarker(api.created[1]) || api.created[0].Body != api.created[1].Body {
		t.Fatal("the repeated create changed the control issue body or key")
	}
}

// Reject moving the checkpoint to the first issue when it finally appears.
func TestScopeRetiresStrayFoundDuringWatch(t *testing.T) {
	now := testNow
	r, api := freshScope(t, &now)
	repeatControlCreate(t, r, api, &now)
	canonical := controlNumber + 1
	stray := api.created[0]
	api.lookup = []github.Issue{stray}
	api.source.byNumber[stray.Number] = stray
	now = scopeRecord(t, r.store).Issue.NextAt
	pass(t, r)
	pass(t, r)
	if got := scopeRecord(t, r.store); got.Issue.ObjectID != int64(canonical) || !got.Strays[stray.Number].Closed {
		t.Fatalf("Scope checkpoint after finding the stray: %+v", got)
	}
	if len(api.created) != 2 || !slices.Equal(api.closes, [][2]int{{stray.Number, canonical}}) ||
		len(api.posted) != 1 || !strings.Contains(api.posted[0].Body, "#91") ||
		!strings.Contains(api.posted[0].Body, "hold here has no effect") {
		t.Fatalf("creates=%d, closes=%v, comments=%v", len(api.created), api.closes, api.posted)
	}
	if key, ok := issues.MarkerKey(api.posted[0].Body, prefix, strayNoticeKind); !ok || key != "90" {
		t.Fatalf("duplicate comment lacks its marker footer: %s", api.posted[0].Body)
	}
	got, err := r.store.Events(t.Context(), controlplane.ScopeKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"outcome unknown", "create repeated", "#91 checkpointed", "#90 retired"} {
		var count int
		for _, event := range got {
			if strings.Contains(event.Cause, want) {
				count++
			}
		}
		if count != 1 {
			t.Errorf("want one %q event, got %d in %v", want, count, got)
		}
	}
}

// Reject relying on the watch, closing a retired issue again, or admitting it.
func TestScopeRetiresResyncedStrayAndLeavesReopenAlone(t *testing.T) {
	now := testNow
	r, api := freshScope(t, &now)
	repeatControlCreate(t, r, api, &now)
	now = now.Add(2 * time.Hour)
	stray := api.created[0]
	api.source.open = append(api.source.open, stray)
	pass(t, r)
	if len(api.since) != 5 || !slices.Equal(api.closes, [][2]int{{controlNumber, controlNumber + 1}}) {
		t.Fatalf("after late resync: lookups=%d, closes=%v", len(api.since), api.closes)
	}
	stray.Labels = map[string]github.Attribution{actionNeeded: {Actor: github.Actor{ID: maintainerID}}}
	api.source.byNumber[stray.Number] = stray
	api.source.open = append(api.source.open, github.Issue{Number: 2})
	api.source.reads, api.source.refreshed = nil, nil
	pass(t, r)
	if len(api.closes) != 1 || !slices.Contains(api.source.reads, stray.Number) || len(api.source.refreshed) != 0 ||
		workItem(t, r.store, 2).Revision == 0 || workItem(t, r.store, stray.Number).Revision != 0 {
		t.Fatalf("after stray reopen: closes=%v, reads=%v, refreshes=%v", api.closes, api.source.reads, api.source.refreshed)
	}
}

// Reject letting an unsuccessful cleanup stop admission or admit a pending stray.
func TestScopeAdmitsDespiteStrayAndWatchFailures(t *testing.T) {
	now := testNow
	r, api := freshScope(t, &now)
	repeatControlCreate(t, r, api, &now)
	now = scopeRecord(t, r.store).Issue.NextAt
	api.lookupError, api.closeError = errors.New("watch failed"), errors.New("close failed")
	api.source.open = append(api.source.open, api.created[0], github.Issue{Number: 2})
	_, err := r.reconcile(t.Context(), controlplane.ScopeKey)
	if !errors.Is(err, api.lookupError) || !errors.Is(err, api.closeError) ||
		workItem(t, r.store, 2).Revision == 0 || workItem(t, r.store, controlNumber).Revision != 0 {
		t.Fatalf("cleanup errors = %v, WorkItem events = %v", err, events(t, r.store))
	}
}

// Reject losing the duplicate notice when an applied close vanishes from the
// open list before Scope observes its outcome.
func TestScopeRecoversStrayCloseWithoutOpenSnapshot(t *testing.T) {
	store := recordedStore(t, "")
	source := &fakeSource{open: []github.Issue{markedIssue(91)}}
	r := setupScope(store, source, &fakeAdmitter{})
	api := r.github.(*fakeControlGitHub)
	api.closeError = context.DeadlineExceeded
	if _, err := r.reconcile(t.Context(), controlplane.ScopeKey); !errors.Is(err, api.closeError) {
		t.Fatalf("lost close response = %v", err)
	}
	source.open = nil
	pass(t, r)
	if len(api.closes) != 1 || len(api.posted) != 1 || !scopeRecord(t, store).Strays[91].Closed {
		t.Fatalf("after observing lost close: closes=%v, notices=%v", api.closes, api.posted)
	}
}

// Reject creating a replacement during a loss of access to the checkpoint.
func TestScopeWaitsWhenControlIssueIsMissing(t *testing.T) {
	store := recordedStore(t, "")
	source := &fakeSource{open: []github.Issue{{Number: 1}}}
	r := setupScope(store, source, &fakeAdmitter{})
	delete(source.byNumber, controlNumber)
	if _, err := r.reconcile(t.Context(), controlplane.ScopeKey); !errors.Is(err, github.ErrNotFound) ||
		!strings.Contains(err.Error(), "#90") {
		t.Fatalf("missing control issue = %v", err)
	}
	if len(r.github.(*fakeControlGitHub).created) != 0 || workItem(t, store, 1).Revision != 0 ||
		scopeRecord(t, store).Issue.ObjectID != controlNumber {
		t.Fatal("Scope replaced its checkpoint or admitted work without reaching the control issue")
	}
}

// Reject immediately retrying a refused create after the store enqueues Scope.
func TestScopeDelaysRefusedControlCreate(t *testing.T) {
	now := testNow
	r, api := freshScope(t, &now)
	api.firstCreateError = &github.StatusError{Status: http.StatusForbidden}
	if _, err := r.reconcile(t.Context(), controlplane.ScopeKey); !errors.Is(err, api.firstCreateError) {
		t.Fatalf("refused create = %v", err)
	}
	pass(t, r)
	if len(api.created) != 1 || len(api.since) != 0 || len(events(t, r.store)) != 0 {
		t.Fatalf("after refusal: creates=%d, lookups=%d, WorkItem events=%v", len(api.created), len(api.since), events(t, r.store))
	}
	now = now.Add(interval)
	pass(t, r)
	if len(api.created) != 2 || workItem(t, r.store, 1).Revision == 0 {
		t.Fatalf("Scope did not resume at the refusal delay: creates=%d", len(api.created))
	}
}

// Reject losing a duplicate comment's intent when its response is lost.
func TestScopeRecoversDuplicateComment(t *testing.T) {
	store := recordedStore(t, "")
	source := &fakeSource{open: []github.Issue{markedIssue(91)}}
	r := setupScope(store, source, &fakeAdmitter{})
	now := testNow
	r.now = func() time.Time { return now }
	api := r.github.(*fakeControlGitHub)
	api.commentError = context.DeadlineExceeded
	if _, err := r.reconcile(t.Context(), controlplane.ScopeKey); err != nil {
		t.Fatal(err)
	}
	source.open = nil
	now = scopeRecord(t, store).Strays[91].Notice.NextAt
	pass(t, r)
	pass(t, r)
	if len(api.posted) != 1 || len(api.closes) != 1 ||
		scopeRecord(t, store).Strays[91].Notice.ObjectID != api.posted[0].ID {
		t.Fatalf("after comment lookup: posts=%v, closes=%v", api.posted, api.closes)
	}
}

// Reject trusting an arbitrary actor or treating an ordinary close as a pause.
func TestScopeIgnoresUntrustedLabelAndReopensControlIssue(t *testing.T) {
	store := recordedStore(t, "")
	source := &fakeSource{open: []github.Issue{{Number: 1}}}
	r := setupScope(store, source, &fakeAdmitter{})
	api := r.github.(*fakeControlGitHub)
	control := source.byNumber[controlNumber]
	control.State = "CLOSED"
	control.Labels = map[string]github.Attribution{actionNeeded: {Actor: github.Actor{ID: 12}}}
	source.byNumber[controlNumber] = control
	pass(t, r)
	if !slices.Equal(api.reopened, []int{controlNumber}) || !slices.Equal(source.invalidated, []int{controlNumber}) ||
		workItem(t, store, 1).Revision != 0 {
		t.Fatalf("closed control issue: reopens=%v, invalidations=%v, WorkItem events=%v", api.reopened, source.invalidated, events(t, store))
	}
	pass(t, r)
	if workItem(t, store, 1).Revision == 0 {
		t.Fatal("an untrusted actor's label paused admission")
	}
}
