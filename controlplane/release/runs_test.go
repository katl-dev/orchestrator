package release

import (
	"maps"
	"net/url"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/internal/githubtest"
)

const (
	runReleaseIssue = 8
	runVersion      = "2026.12.1"
	runHead         = "expected-head"
	runWorkflow     = ".github/workflows/release.yml"
	runRef          = "release/" + runVersion
)

func seedDispatches(t *testing.T, dispatches ...Dispatch) (*fixture, controlplane.Key) {
	t.Helper()
	f := setup(t)
	f.checkpointControl()
	f.api.Milestones = []githubtest.TestMilestone{{Number: 1, Title: milestoneTitle}}
	f.api.Issues = append(f.api.Issues, releaseIssue(runReleaseIssue, 1, "1-0", githubtest.AppID, ""))
	rec := storedRelease{Record: Record{
		Key:        "1-0",
		Milestone:  1,
		Issue:      github.KeyedCreate{ObjectID: runReleaseIssue},
		Plan:       []int{},
		Dispatches: dispatches,
	}}
	if err := rec.save(t.Context(), f.store, Working, "seed release"); err != nil {
		t.Fatal(err)
	}
	return f, rec.key()
}

// Reject taking the waiting releases from InWork after the next release opens.
func TestRequeueRunsWakesCutRelease(t *testing.T) {
	f, cut := seedDispatches(t, finalIntent())
	f.changeRelease(cut, func(rec *Record) { rec.Version = runVersion })
	next := storedRelease{Record: Record{Key: "2-0", Milestone: 2, Dispatches: []Dispatch{{Completed: true}}}}
	if err := next.save(t.Context(), f.store, Planning, "seed planning release"); err != nil {
		t.Fatal(err)
	}
	if rec := f.release(Planning); rec.Key != "2-0" {
		t.Fatalf("release in work = %+v", rec)
	}
	var queued []controlplane.Key
	unsubscribe := f.store.Subscribe(func(key controlplane.Key) { queued = append(queued, key) })
	defer unsubscribe()
	if err := RequeueRuns(t.Context(), f.store); err != nil || !slices.Equal(queued, []controlplane.Key{cut}) {
		t.Fatalf("workflow run requeued %v, %v, want %v", queued, err, cut)
	}
	f.changeRelease(cut, func(rec *Record) { rec.Version = "" })
	if _, _, err := InWork(t.Context(), f.store); err == nil {
		t.Fatal("accepted two releases in work")
	}
}

func finalIntent() Dispatch {
	return Dispatch{
		Workflow: runWorkflow,
		Ref:      runRef,
		Version:  runVersion,
		Head:     runHead,
		Step:     FinalStep,
		Inputs:   map[string]string{"retry": "temporary build failure"},
	}
}

func appRun(id int64, created time.Time) github.WorkflowRun {
	run := github.WorkflowRun{
		ID:         id,
		Path:       runWorkflow + "@" + runRef,
		Event:      "workflow_dispatch",
		HeadBranch: runRef,
		HeadSHA:    runHead,
		Status:     "queued",
		CreatedAt:  created,
	}
	run.TriggeringActor.ID = githubtest.AppID
	return run
}

func (f *fixture) workflowCounts() (posts, lookups, runs, jobs int) {
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	return len(f.api.Dispatches), len(f.api.RunLookups), len(f.api.RunReads), len(f.api.JobReads)
}

// Reject posting before the store contains the complete intent.
func TestReleaseDispatchCheckpoints(t *testing.T) {
	want := finalIntent()
	f, key := seedDispatches(t, want)
	f.api.AfterWrite = func(write string) {
		if write != "dispatch" {
			return
		}
		rec, err := read(t.Context(), f.store, key)
		if err != nil || len(rec.Dispatches) != 1 {
			t.Errorf("read intent during POST: %+v, %v", rec.Dispatches, err)
			return
		}
		got := rec.Dispatches[0]
		if !got.Create.IntentAt.Equal(f.now()) || got.Create.ObjectID != 0 ||
			got.Workflow != want.Workflow || got.Ref != want.Ref || got.Version != want.Version ||
			got.Head != want.Head || got.Step != want.Step || !maps.Equal(got.Inputs, want.Inputs) {
			t.Errorf("intent during POST = %+v, want %+v with an intent time and no run ID", got, want)
		}
	}
	f.pass(key)
	got := f.release(Working).Dispatches[0]
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	if got.Create.ObjectID != 101 || len(f.api.Dispatches) != 1 {
		t.Fatalf("run checkpoint = %+v, POSTs = %+v", got.Create, f.api.Dispatches)
	}
	if post := f.api.Dispatches[0]; post.Workflow != "release.yml" || post.Ref != want.Ref ||
		!post.ReturnRunDetails || !maps.Equal(post.Inputs, want.Inputs) {
		t.Fatalf("dispatch POST = %+v", post)
	}
}

// Reject an observation that adopts a run outside the intent's scope or
// reuses an already recorded run. Across pages, the earliest eligible run wins.
func TestReleaseDispatchLooksUpAppRun(t *testing.T) {
	old := finalIntent()
	old.Create.ObjectID = 20
	old.Completed = true
	f, key := seedDispatches(t, old, finalIntent())
	f.api.DispatchOutcomes = []string{"missing"}
	f.pass(key)

	now := f.now()
	maintainerRun, otherBranch, push, otherWorkflow, tooOld := appRun(10, now), appRun(11, now), appRun(12, now), appRun(13, now), appRun(14, now.Add(-6*time.Minute))
	maintainerRun.TriggeringActor.ID = maintainer
	otherBranch.HeadBranch = "main"
	push.Event = "push"
	otherWorkflow.Path = ".github/workflows/other.yml@" + runRef
	f.api.Mu.Lock()
	f.api.WorkflowRuns = []github.WorkflowRun{
		maintainerRun,
		otherBranch,
		push,
		otherWorkflow,
		tooOld,
		appRun(20, now.Add(-2*time.Minute)),
	}
	f.api.Mu.Unlock()
	f.advance(f.pass(key))
	f.pass(key)
	intent := f.release(Working).Dispatches[1].Create
	if !intent.Unknown || intent.ObjectID != 0 || intent.EmptyLookups != 1 {
		t.Fatalf("intent after ineligible runs = %+v", intent)
	}

	f.api.Mu.Lock()
	f.api.PageSize = 2
	f.api.WorkflowRuns = append(f.api.WorkflowRuns, appRun(22, now), appRun(21, now.Add(-time.Second)))
	f.api.Mu.Unlock()
	f.advance(intent.NextAt.Sub(f.now()))
	f.pass(key)
	if got := f.release(Working).Dispatches[1].Create.ObjectID; got != 21 {
		t.Fatalf("adopted run %d, want 21", got)
	}
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	if len(f.api.Dispatches) != 1 {
		t.Fatalf("POSTed %d times after adopting a run", len(f.api.Dispatches))
	}
	query, err := url.ParseRequestURI(f.api.RunLookups[0])
	if err != nil || query.Path != "/repos/o/r/actions/workflows/release.yml/runs" ||
		query.Query().Get("event") != "workflow_dispatch" || query.Query().Get("branch") != runRef ||
		query.Query().Get("created") != ">="+intent.LookupSince().Format(time.RFC3339) {
		t.Fatalf("lookup request = %q, %v", f.api.RunLookups[0], err)
	}
}

// A lost reply for the next cut must resolve to its own run even while the
// previous cut's run is within the lookup's clock-skew window.
func TestReleaseDispatchSkipsRunOwnedByPreviousCut(t *testing.T) {
	f, first := cutFixture(t)
	f.resync()
	f.pass(first)
	f.pass(first)
	f.pass(first)
	if got := f.releaseRow(first, Cutting).Dispatches[0].Create.ObjectID; got != 101 {
		t.Fatalf("first cut run = %d, want 101", got)
	}
	f.api.WorkflowRuns[0].CreatedAt = f.now()
	f.issue(runReleaseIssue).State = "CLOSED"
	f.pass(controlplane.ReleaseKey)
	f.rowPass()
	second := controlplane.Key{Kind: controlplane.Release, ID: "2-0"}
	f.changeRelease(second, func(rec *Record) { rec.Plan = []int{} })
	f.pass(second)
	f.pass(second)
	f.api.DispatchOutcomes = []string{"empty"}
	delay := f.pass(second)
	if len(f.api.WorkflowRuns) != 2 || delay <= 0 {
		t.Fatalf("second dispatch after losing its response: %d runs, retry %v", len(f.api.WorkflowRuns), delay)
	}
	f.api.WorkflowRuns[1].CreatedAt = f.now()
	f.advance(delay)
	f.pass(second)
	if got := f.releaseRow(second, Cutting).Dispatches[0].Create.ObjectID; got != 102 {
		t.Fatalf("second cut run = %d, want 102", got)
	}
	if posts, _, _, _ := f.workflowCounts(); posts != 2 {
		t.Fatalf("workflow POSTs = %d, want 2", posts)
	}
}

// A successful POST with an unusable response may have created a run.
func TestReleaseDispatchAdoptsRunWithUnusableResponse(t *testing.T) {
	for _, outcome := range []string{"empty", "malformed"} {
		t.Run(outcome, func(t *testing.T) {
			f, key := seedDispatches(t, finalIntent())
			f.api.DispatchOutcomes = []string{outcome}
			delay := f.pass(key)
			f.api.Mu.Lock()
			for i := range f.api.WorkflowRuns {
				f.api.WorkflowRuns[i].CreatedAt = f.now()
			}
			f.api.Mu.Unlock()
			f.advance(delay)
			f.pass(key)
			posts, _, _, _ := f.workflowCounts()
			if run := f.release(Working).Dispatches[0].Create.ObjectID; run != 101 || posts != 1 {
				t.Fatalf("run = %d after %d POSTs, want 101 after one", run, posts)
			}
		})
	}
}

// Reject a second POST within the observation window or another POST
// after the repeat names a run.
func TestReleaseDispatchRepeatsAfterEmptyWindow(t *testing.T) {
	f, key := seedDispatches(t, finalIntent())
	f.api.DispatchOutcomes = []string{"missing"}
	intentAt := f.now()
	delay := f.pass(key)
	for lookups := 0; lookups < 5; lookups++ {
		posts, listed, _, _ := f.workflowCounts()
		if posts != 1 || listed != lookups || delay <= 0 {
			t.Fatalf("before lookup %d: %d POSTs, %d lists, delay %v", lookups+1, posts, listed, delay)
		}
		f.advance(delay)
		delay = f.pass(key)
	}
	got := f.release(Working).Dispatches[0].Create
	if !got.IntentAt.Equal(intentAt) || !got.RepeatedAt.Equal(f.now()) || got.ObjectID != 102 {
		t.Fatalf("repeated intent = %+v", got)
	}
	f.advance(time.Minute)
	f.pass(key)
	f.pass(key)
	if posts, listed, _, _ := f.workflowCounts(); posts != 2 || listed != 5 {
		t.Fatalf("after recovery: %d POSTs, %d lists, want 2 POSTs and 5 lists", posts, listed)
	}
}

// Reject a third POST or stopping observation while the repeated run is hidden.
func TestReleaseDispatchRecoversAfterSecondObservationWindow(t *testing.T) {
	f, key := seedDispatches(t, finalIntent())
	f.api.DispatchOutcomes = []string{"missing", "missing"}
	delay := f.pass(key)
	for range 10 {
		if delay <= 0 {
			t.Fatalf("no scheduled lookup after a lost response: delay %v", delay)
		}
		f.advance(delay)
		delay = f.pass(key)
	}
	for range 5 {
		f.advance(5 * time.Minute)
		f.pass(key)
	}
	late := appRun(102, f.release(Working).Dispatches[0].Create.RepeatedAt)
	late.Status, late.Conclusion = "completed", "failure"
	f.api.Mu.Lock()
	f.api.WorkflowRuns = []github.WorkflowRun{late}
	f.api.WorkflowJobs[late.ID] = []github.WorkflowJob{{Name: "Publish", Conclusion: "failure"}}
	f.api.Mu.Unlock()
	f.advance(5 * time.Minute)
	f.pass(key)
	f.pass(key)
	posts, listed, _, _ := f.workflowCounts()
	got := f.release(Working).Dispatches[0]
	if posts != 2 || listed <= 10 || got.Create.ObjectID != late.ID || !got.Completed || got.Conclusion != late.Conclusion {
		t.Fatalf("late recovery after %d POSTs and %d lookups: %+v", posts, listed, got)
	}
}

// Reject repeating an unresolved dispatch after the maintainer abandons the release.
func TestReleaseDispatchDoesNotRepeatAfterAbandonment(t *testing.T) {
	f, key := seedDispatches(t, finalIntent())
	f.api.DispatchOutcomes = []string{"missing"}
	delay := f.pass(key)
	for range 4 {
		f.advance(delay)
		delay = f.pass(key)
	}
	f.api.Mu.Lock()
	for i := range f.api.Issues {
		if f.api.Issues[i].Number == runReleaseIssue {
			f.api.Issues[i].State = "CLOSED"
			f.api.Issues[i].StateReason = "NOT_PLANNED"
		}
	}
	f.api.Mu.Unlock()
	f.advance(delay)
	f.pass(key)
	if posts, _, _, _ := f.workflowCounts(); posts != 1 {
		t.Fatalf("abandoned release made %d POSTs, want only the original POST", posts)
	}
}

// Reject saving a partial outcome, stopping after the first read error,
// dispatching while held, or reading and logging a completed run again.
func TestReleaseRecordsRunAndJobsEvenWhenHeld(t *testing.T) {
	first, second := finalIntent(), finalIntent()
	first.Create.ObjectID, second.Create.ObjectID = 20, 21
	f, key := seedDispatches(t, first, second, finalIntent())
	failed, passed := appRun(20, f.now()), appRun(21, f.now())
	failed.Status, failed.Conclusion, failed.HeadSHA = "completed", "failure", "observed-head"
	passed.Status, passed.Conclusion = "completed", "success"
	f.api.WorkflowRuns = []github.WorkflowRun{failed, passed}
	jobs := []github.WorkflowJob{
		{Name: "Build", Conclusion: "success"},
		{Name: "Verify", Conclusion: "failure"},
	}
	f.api.WorkflowJobs[20] = jobs
	f.api.PageSize = 1
	f.api.FailNextJobs = true
	f.label(runReleaseIssue, maintainer)
	f.label(controlNumber, maintainer)

	if _, err := f.reconcile(t.Context(), key); err == nil {
		t.Fatal("failed jobs read returned no error")
	}
	rec := f.release(Held)
	if d := rec.Dispatches[0]; d.Completed || d.Conclusion != "" || d.RunHead != "" || len(d.Jobs) != 0 {
		t.Fatalf("partial outcome was recorded: %+v", d)
	}
	if !rec.Dispatches[1].Completed {
		t.Fatal("one failed jobs read prevented following another run")
	}
	f.pass(key)
	got := f.release(Held).Dispatches[0]
	if !got.Completed || got.Conclusion != "failure" || got.RunHead != failed.HeadSHA || !reflect.DeepEqual(got.Jobs, jobs) {
		t.Fatalf("completed outcome = %+v, want failure at %q with jobs %v", got, failed.HeadSHA, jobs)
	}
	f.pass(key)
	if posts, _, runs, jobReads := f.workflowCounts(); posts != 0 || runs != 3 || jobReads != 4 {
		t.Fatalf("held passes: %d POSTs, %d run reads, %d job reads, want 0, 3, 4", posts, runs, jobReads)
	}
	events, err := f.store.Events(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 4 || events[3].Cause != "workflow run 20 completed with failure" {
		t.Fatalf("events after completion and another pass = %+v", events)
	}
	f.label(runReleaseIssue, 0)
	f.pass(key)
	if posts, _, _, _ := f.workflowCounts(); posts != 1 {
		t.Fatalf("control issue hold stopped a publishing dispatch in flight, POSTs = %d", posts)
	}
}

// Reject using only the intended head or only a recorded ID to identify a
// final, or refusing the recorded run because a maintainer re-ran it.
func TestReleaseFinalDispatch(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	prior, final := finalIntent(), finalIntent()
	prior.Step = CandidateStep
	prior.Create = github.KeyedCreate{IntentAt: now.Add(-time.Minute), ObjectID: 20}
	final.Create.IntentAt = now
	rec := Record{Dispatches: []Dispatch{prior, final}}
	run := appRun(21, now)

	for _, stage := range []string{"unknown", "recorded", "repeated"} {
		t.Run(stage, func(t *testing.T) {
			create := &rec.Dispatches[1].Create
			check := run
			switch stage {
			case "recorded":
				create.ObjectID = run.ID
			case "repeated":
				create.RepeatedAt = now.Add(time.Minute)
				check.ID++
			}
			if got := rec.FinalDispatch(check, runVersion, runHead, githubtest.AppID); got != &rec.Dispatches[1] {
				t.Fatalf("final lookup = %+v, want current final", got)
			}
			if got := rec.FinalDispatch(check, "2026.12.2", runHead, githubtest.AppID); got != nil {
				t.Fatalf("matched final for a different version: %+v", got)
			}
			wrongHead, wrongActor, claimed := check, check, check
			wrongHead.HeadSHA = "other-head"
			wrongActor.TriggeringActor.ID = maintainer
			if stage == "recorded" {
				if got := rec.FinalDispatch(wrongActor, runVersion, runHead, githubtest.AppID); got != &rec.Dispatches[1] {
					t.Fatalf("final lookup after a maintainer's re-run = %+v, want current final", got)
				}
			}
			wrongActor.ID = 30
			claimed.ID = prior.Create.ObjectID
			for _, reject := range []github.WorkflowRun{wrongHead, wrongActor, claimed} {
				if got := rec.FinalDispatch(reject, runVersion, runHead, githubtest.AppID); got != nil {
					t.Fatalf("matched final %+v for run %+v", got, reject)
				}
			}
		})
	}
}
