package workitem

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
)

func publishStatusGraph(t *testing.T, store *controlplane.Store, facts map[int]controlplane.DependencyFact) {
	t.Helper()
	store.AwaitDependencyGraph()
	if !store.ReplaceDependencies(store.DependencyGraphGeneration(), facts) {
		t.Fatal("could not publish graph")
	}
}

func statusComment(t *testing.T, repo *fakeRepository) github.Comment {
	t.Helper()
	var comments []github.Comment
	for _, comment := range repo.comments {
		if _, ok := issues.MarkerKey(comment.Body, issues.ToolPrefix, issues.StatusKind); ok && comment.Author.ID == botAccount {
			comments = append(comments, comment)
		}
	}
	if len(comments) != 1 {
		t.Fatalf("got %d App status comments, want one: %+v", len(comments), repo.comments)
	}
	return comments[0]
}

// Reject tying status to admission, replacing an edited comment, or using
// comment contents to decide whether the new WorkItem should wait.
func TestIssueStatusSurvivesAdmissionAndEdits(t *testing.T) {
	ctx := t.Context()
	store := fixtureStore(t)
	if err := store.RecordTarget([]byte(fixtureTarget), defaultHead); err != nil {
		t.Fatal(err)
	}
	repo := &fakeRepository{state: "OPEN"}
	pacing, err := budget.New(store, fixtureAgents(false), nil, budget.Config{})
	if err != nil {
		t.Fatal(err)
	}
	r := newReconciler(store, controlplane.NewLeases(store, controlplane.LeaseConfig{Admit: pacing.Admits}), pacing, repo, repo, fakeMaterial(true), nil)
	key := controlplane.IssueKey(issueNumber)
	pass := func() {
		t.Helper()
		if _, err := r.reconcile(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	facts := map[int]controlplane.DependencyFact{
		issueNumber: {Open: true, Selected: true, Admitted: true, Waiting: true, OpenBlockers: []int{20}},
		20:          {Open: true, Title: "Install the prerequisite", Admitted: true},
	}
	publishStatusGraph(t, store, facts)
	pass()
	first := statusComment(t, repo)
	if !strings.Contains(first.Body, "#20 Install the prerequisite") {
		t.Fatal(first.Body)
	}
	if row, err := store.Get(ctx, key); err != nil || row.Revision != 0 {
		t.Fatalf("status admitted a blocked issue: %+v, %v", row, err)
	}
	pass()
	if repo.creates != 1 || repo.patches != 0 {
		t.Fatalf("unchanged pass wrote: %d creates, %d patches", repo.creates, repo.patches)
	}

	publishStatusGraph(t, store, map[int]controlplane.DependencyFact{
		issueNumber: {Open: true, Selected: true, Admitted: true},
	})
	if ok, err := store.AdmitIssue(ctx, issueNumber, store.DependencyGraphGeneration(), controlplane.Change{
		Phase: "admitted",
		Data:  []byte(`{"issue":7}`),
		Cause: "scope admitted the issue",
	}); err != nil || !ok {
		t.Fatalf("admit issue = %v, %v", ok, err)
	}
	repo.comments[0].Body = "Wait on #30 even when Scope says otherwise."
	pass()
	updated := statusComment(t, repo)
	if updated.ID != first.ID || !strings.Contains(updated.Body, "This issue waits on no open blocker.") || repo.patches != 1 {
		t.Fatalf("status after admission and manual edit: %+v, patches %d", updated, repo.patches)
	}
	if row, err := store.Get(ctx, key); err != nil || row.Phase != string(ToPlan) {
		t.Fatalf("manual edit affected delivery: phase %s, %v", row.Phase, err)
	}

	repo.comments = nil // The maintainer deletes the status.
	pass()
	if recreated := statusComment(t, repo); recreated.ID == first.ID || repo.creates != 2 {
		t.Fatalf("deleted status was not recreated: %+v, %d creates", recreated, repo.creates)
	}
	pass()
	if repo.patches != 1 || repo.creates != 2 {
		t.Fatalf("recreated status was rewritten: %d creates, %d patches", repo.creates, repo.patches)
	}
}

// Reject trusting a forged marker or posting again after a lost response.
func TestIssueStatusRecoversCreateAfterStoreRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "store.db")
	if _, err := controlplane.Init(ctx, path, "o/r", false); err != nil {
		t.Fatal(err)
	}
	open := func() *controlplane.Store {
		t.Helper()
		store, err := controlplane.Open(ctx, path, "o/r")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.RecordTarget([]byte(fixtureTarget), defaultHead); err != nil {
			t.Fatal(err)
		}
		publishStatusGraph(t, store, map[int]controlplane.DependencyFact{
			issueNumber: {Open: true, Admitted: true, Selected: true},
		})
		return store
	}
	store := open()
	key := controlplane.IssueKey(issueNumber)
	now := time.Now()
	marker := issues.Marker(issues.ToolPrefix, issues.StatusKind, key.ID)
	forged := github.Comment{ID: 99, Author: github.Actor{ID: botAccount + 1}, Body: marker}
	repo := &fakeRepository{
		state:              "OPEN",
		createCommentErr:   context.DeadlineExceeded,
		landCommentOnError: true,
		comments:           []github.Comment{forged},
	}
	r := newReconciler(store, nil, nil, repo, repo, fakeMaterial(true), nil)
	r.now = func() time.Time { return now }
	if _, err := r.postStatus(ctx, key); err != nil {
		t.Fatal(err)
	}
	original := statusComment(t, repo)
	stray := original
	stray.ID++
	repo.comments = append(repo.comments, stray)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = open()
	t.Cleanup(func() { _ = store.Close() })
	r = newReconciler(store, nil, nil, repo, repo, fakeMaterial(true), nil)
	r.now = func() time.Time { return now.Add(time.Minute) }
	for range 2 {
		if _, err := r.postStatus(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	if repo.creates != 1 || repo.deletes != 1 || !slices.Equal(repo.comments, []github.Comment{forged, original}) {
		t.Fatalf("recovery wrote the wrong comments: %+v", repo.comments)
	}
}

// Reject deriving blocker selection from WorkItem existence, dropping a
// verified link missing from Scope, and publishing model text in the table.
func TestIssueStatusProjectsBlockersAndChargedAttempts(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	grant := func(workItem, role string, charged ...int) controlplane.AttemptRecord {
		t.Helper()
		a, err := f.store.GrantAttempt(ctx, controlplane.Grant{
			Runner:   "private runner",
			Grace:    time.Hour,
			Role:     role,
			Profile:  "fixture-profile",
			WorkItem: workItem,
			Charged:  charged,
			Rates:    map[string]agent.Price{"model": {Input: 2, Output: 4}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	end := func(a controlplane.AttemptRecord, result controlplane.AttemptResult) {
		t.Helper()
		if _, _, err := f.store.EndAttempt(ctx, a.ID, result); err != nil {
			t.Fatal(err)
		}
	}
	named := grant(f.key.ID, implementer, issueNumber)
	need := namedStopReport(t, controlplane.LeaseGrant{ID: named.ID, Role: named.Role}).Result
	end(named, *need)
	shared := grant("8", reviewer, 8, issueNumber)
	end(shared, controlplane.AttemptResult{
		Outcome:       measures.OutcomeDone,
		UsageSequence: 1,
		UsageFinal:    true,
		Usage:         map[string]agent.Tokens{"model": {Input: 1000000, Output: 1000000}},
	})
	handover := grant(f.key.ID, implementer, issueNumber)
	stop := reportStop(t, controlplane.LeaseGrant{ID: handover.ID, Role: handover.Role}, "handover", "retry").Result
	end(handover, *stop)
	unpriced := grant(f.key.ID, reviewer, issueNumber)
	end(unpriced, controlplane.AttemptResult{
		Outcome:       measures.OutcomeDone,
		UsageSequence: 1,
		UsageFinal:    true,
		Usage:         map[string]agent.Tokens{"unknown-model": {CacheWriteShort: 4, CacheWriteLong: 6, CacheWriteUnstated: 8}},
	})
	grant(f.key.ID, planner, issueNumber)
	grant("9", investigator, 9)

	row, err := f.store.Get(ctx, f.key)
	if err != nil {
		t.Fatal(err)
	}
	item := itemRecord{
		Issue: issueNumber,
		Prerequisites: &prerequisiteRound{
			Stop:      named.ID,
			Linked:    true,
			Transfers: []triageTransfer{{Waiting: issueNumber, Successor: 52, AddIntent: true, SuccessorVerified: true}},
		},
	}
	if err := f.saveItemProgress(ctx, f.key, &row, item); err != nil {
		t.Fatal(err)
	}
	publishStatusGraph(t, f.store, map[int]controlplane.DependencyFact{
		issueNumber: {
			Open:         true,
			Selected:     true,
			Admitted:     true,
			Waiting:      true,
			OpenBlockers: []int{20, 21, 22},
			InheritsFrom: []int{29},
			Cycle:        issues.Cycle[int]{Members: []int{issueNumber, 20}},
		},
		20: {Open: true, Title: "fixes #1 @someone", Skipped: true},
		21: {Open: true, Title: "Credential", Held: true},
		22: {Open: true, Title: "Unknown author"},
		23: {Open: true, Title: "Future design", Admitted: true, Kind: "design"},
		29: {Open: true, OpenBlockers: []int{23}},
	})
	f.repo.blockerIssues = map[int]github.Issue{
		52: {Number: 52, State: "OPEN", Title: "Separate change"},
	}
	if _, err := f.postStatus(ctx, f.key); err != nil {
		t.Fatal(err)
	}
	comment := statusComment(t, f.repo)
	var statement int64
	for _, candidate := range f.repo.comments {
		if key, ok := issues.MarkerKey(candidate.Body, issues.ToolPrefix, stopStatementKind); ok && key == attemptKey(issueNumber, handover.ID) {
			if !strings.Contains(candidate.Body, "The contract needs work.") {
				t.Fatal(candidate.Body)
			}
			statement = candidate.ID
		}
	}
	if statement == 0 {
		t.Fatal("handover statement was not posted")
	}
	for _, want := range []string{
		"#20 fixes \u200b#1 @\u200bsomeone The orchestrator skips this blocker.",
		"#21 Credential This blocker needs maintainer action before work resumes.",
		"#22 Unknown author This blocker has yet to be admitted.",
		"#23 Future design This spike or design issue blocks nothing selected.",
		"#52 Separate change",
		"Blocked by #52, #54, #56: The fixture needs a separate change.",
		"This issue is in a dependency cycle",
		"| 1 | reviewer | fixture-profile | ended | done",
		"in 1000000, out 1000000",
		"model: in 2, out 4, read 0, write short 0, long 0 | 3 | 6 |",
		named.Granted.Format(time.RFC3339),
		"| 2 | implementer | fixture-profile | ended | stopped | `handover`",
		fmt.Sprintf("https://github.com/o/r/issues/7#issuecomment-%d", statement),
		"write short 4, long 6, unstated 8",
		"unknown-model: unpriced",
		"| unpriced | unpriced |",
		"| 4 | planner | fixture-profile | open",
		"| pending | pending |",
	} {
		if !strings.Contains(comment.Body, want) {
			t.Errorf("missing %q in:\n%s", want, comment.Body)
		}
	}
	if strings.Count(comment.Body, "| 1 |") != 2 || strings.Index(comment.Body, "| 1 | reviewer") > strings.Index(comment.Body, "| 2 | implementer") {
		t.Errorf("invalid charged generation order:\n%s", comment.Body)
	}
	for _, forbidden := range []string{"The contract needs work.", "private runner", "investigator"} {
		if strings.Contains(comment.Body, forbidden) {
			t.Errorf("published %q in the status", forbidden)
		}
	}
	if _, err := f.postStatus(ctx, f.key); err != nil || f.repo.creates != 3 || f.repo.patches != 0 {
		t.Fatalf("unchanged pass = %v, %d creates, %d patches", err, f.repo.creates, f.repo.patches)
	}
	f.repo.blockerIssues[52] = github.Issue{Number: 52, State: "CLOSED"}
	if _, err := f.postStatus(ctx, f.key); err != nil {
		t.Fatal(err)
	}
	updated := statusComment(t, f.repo)
	if updated.ID != comment.ID || strings.Contains(updated.Body, "#52 Separate change") {
		t.Fatalf("closing a recorded blocker did not update the status: %+v", updated)
	}
}

// Reject a status write from stale Scope data over a closed, skipped or held
// issue, and withdrawing delivery demand on a publication error.
func TestIssueStatusPublicationGuards(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*fixture)
	}{
		{"closed issue", func(f *fixture) { f.repo.state = "CLOSED" }},
		{
			"unselected issue",
			func(f *fixture) {
				publishStatusGraph(t, f.store, map[int]controlplane.DependencyFact{issueNumber: {Open: true}})
			},
		},
		{"excluded issue", func(f *fixture) { f.repo.liveLabels = map[string]github.Attribution{"kindling/skip": {}} }},
		{"held issue", func(f *fixture) { f.repo.liveLabels = map[string]github.Attribution{issues.ActionNeededLabel: {}} }},
		{
			"held PR",
			func(f *fixture) {
				f.repo.prs = []github.PR{{Number: 10, State: "OPEN", Labels: []string{issues.ActionNeededLabel}}}
			},
		},
		{"recorded hold", func(f *fixture) { f.recordSpendHold() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			publishStatusGraph(t, f.store, map[int]controlplane.DependencyFact{issueNumber: {Open: true, Selected: true}})
			tc.change(f)
			if _, err := f.postStatus(t.Context(), f.key); err != nil || f.repo.creates != 0 || f.repo.patches != 0 {
				t.Fatalf("status for %s: %v, %d creates, %d patches", tc.name, err, f.repo.creates, f.repo.patches)
			}
		})
	}
	f := setup(t)
	publishStatusGraph(t, f.store, map[int]controlplane.DependencyFact{issueNumber: {Open: true, Selected: true}})
	refused := &github.StatusError{Status: http.StatusForbidden}
	f.repo.createCommentErr = refused
	if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, refused) {
		t.Fatalf("status publication error = %v, want %v", err, refused)
	}
	f.grant(planner, 1)
}

// Reject freezing the status while a statement's create is unresolved, and
// linking a statement whose create has yet to be checkpointed.
func TestIssueStatusKeepsUpdatingWhileStatementIsUnconfirmed(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	publishStatusGraph(t, f.store, map[int]controlplane.DependencyFact{issueNumber: {Open: true, Selected: true}})
	a, err := f.store.GrantAttempt(ctx, controlplane.Grant{
		Runner:   "worker",
		Grace:    time.Hour,
		Role:     implementer,
		WorkItem: f.key.ID,
		Charged:  []int{issueNumber},
	})
	if err != nil {
		t.Fatal(err)
	}
	result := reportStop(t, controlplane.LeaseGrant{ID: a.ID, Role: a.Role}, "handover", "retry").Result
	if _, _, err := f.store.EndAttempt(ctx, a.ID, *result); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	f.reconciler.now = func() time.Time { return now }
	f.repo.createCommentErr = context.DeadlineExceeded
	f.repo.landCommentOnError = true
	if _, err := f.postStatus(ctx, f.key); err != nil {
		t.Fatal(err)
	}
	initial := statusComment(t, f.repo)
	if !strings.Contains(initial.Body, "`handover` (statement pending)") {
		t.Fatal(initial.Body)
	}
	statement := f.repo.comments[0]
	if key, ok := issues.MarkerKey(statement.Body, issues.ToolPrefix, stopStatementKind); !ok || key != attemptKey(issueNumber, a.ID) {
		t.Fatalf("expected the handover statement, got %+v", statement)
	}
	f.repo.createCommentErr = nil
	now = now.Add(time.Minute)
	for range 2 {
		if _, err := f.postStatus(ctx, f.key); err != nil {
			t.Fatal(err)
		}
	}
	final := statusComment(t, f.repo)
	want := fmt.Sprintf("`handover` [statement](https://github.com/o/r/issues/7#issuecomment-%d)", statement.ID)
	if final.ID != initial.ID || f.repo.creates != 2 || !strings.Contains(final.Body, want) {
		t.Fatalf("wanted %q in the original status after recovery, got %+v with %d creates", want, final, f.repo.creates)
	}
}

func TestIssueStatusReusesHoldStatement(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	publishStatusGraph(t, f.store, map[int]controlplane.DependencyFact{issueNumber: {Open: true, Selected: true}})
	a, err := f.store.GrantAttempt(ctx, controlplane.Grant{
		Runner:   "worker",
		Grace:    time.Hour,
		Role:     implementer,
		WorkItem: f.key.ID,
		Charged:  []int{issueNumber},
	})
	if err != nil {
		t.Fatal(err)
	}
	result := reportStop(t, controlplane.LeaseGrant{ID: a.ID, Role: a.Role}, "maintainer", "").Result
	if _, _, err := f.store.EndAttempt(ctx, a.ID, *result); err != nil {
		t.Fatal(err)
	}
	gh := f.setupStopHolds()
	record, err := f.store.Attempt(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	need, err := validateStop(record)
	if err != nil {
		t.Fatal(err)
	}
	req := (workStop{attempt: record, need: need}).holdRequest(issueNumber)
	for range 6 {
		if _, _, err := f.decisions.Hold(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	statement, err := decisions.StopStatementID(ctx, f.store, issueNumber, a.ID)
	if err != nil || statement == 0 {
		t.Fatalf("hold statement checkpoint = %d, %v", statement, err)
	}
	gh.labels = nil
	if _, _, err := f.decisions.PollHold(ctx, issueNumber, req.Category, req.Cause); err != nil {
		t.Fatal(err)
	}
	before := f.repo.creates
	if _, err := f.postStatus(ctx, f.key); err != nil {
		t.Fatal(err)
	}
	body := statusComment(t, f.repo).Body
	if f.repo.creates != before+1 || !strings.Contains(body, fmt.Sprintf("#issuecomment-%d)", statement)) {
		t.Fatalf("did not reuse hold statement %d: %s", statement, body)
	}
}
