package release

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/control"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/heads"
	"github.com/katl-dev/orchestrator/controlplane/internal/githubtest"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/roles"
)

const (
	repository     = "o/r"
	milestoneTitle = "next-release"
	controlNumber  = 7
	maintainer     = 16
)

const baseConfig = `
[commands]
check = ["test"]
timeout = "1m"
[priority]
field = "Priority"
options = ["p0"]
[labels]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
area_prefix = "area/"
[scope]
milestone = "next-release"
`

const releaseConfig = `
[release]
scheme = "calendar"
branch = "release/{version}"
environment = "release"
cadence = "3d"
[release.cut]
workflow = ".github/workflows/cut.yml"
ref = "main"
inputs = { version = "{version}", revision = "{revision}" }
[release.publish]
workflow = ".github/workflows/release.yml"
retry_input = "retry"
decide_job = "Decide"
[[release.credential]]
workflow = ".github/workflows/credential.yml"
[gates.ci]
checks = [{base = "main", name = "CI"}]
app = "github-actions"
paths = ["src/**"]
timeout = "1h"
`

type fixture struct {
	t    *testing.T
	api  *githubtest.Server
	path string
	reconciler
}

func setup(t *testing.T) *fixture {
	t.Helper()
	api, client := githubtest.New(t)
	api.BranchHeads["main"] = "root"
	api.CommitParents["root"] = nil
	api.Issues = []githubtest.TestIssue{{
		PostedIssue: githubtest.PostedIssue{Number: controlNumber}, AuthorID: githubtest.AppID, State: "OPEN",
	}}
	f := &fixture{t: t, api: api, reconciler: reconciler{client: client, branch: func(n int) string { return fmt.Sprintf("issue-%d", n) }}}
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	f.now = func() time.Time { return now }
	f.api.Now = func() time.Time { return f.now() }
	f.replaceStore()
	return f
}

func (f *fixture) replaceStore() {
	f.t.Helper()
	ctx := f.t.Context()
	path := filepath.Join(f.t.TempDir(), "store.db")
	if _, err := controlplane.Init(ctx, path, repository, false); err != nil {
		f.t.Fatal(err)
	}
	f.path = path
	f.openStore()
	f.target(true)
}

func (f *fixture) openStore() {
	f.t.Helper()
	store, err := controlplane.Open(f.t.Context(), f.path, repository)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = store.Close() })
	f.store = store
	f.cache = github.NewCache(f.client, nil, nil)
	f.admitter = admission.New(f.cache, f.client, heads.New(store, f.client), []int64{maintainer})
	f.holds, err = decisions.New(store, decisions.NewAppGitHub(f.client, f.branch),
		nil, decisions.Config{Prefix: issues.ToolPrefix, Now: func() time.Time { return f.now() }})
	if err != nil {
		f.t.Fatal(err)
	}
	profile := agent.Profile{Harness: "fake", Model: "model", Effort: "medium"}
	f.pacing, err = budget.New(store, &agent.Config{
		Roles:  map[string][]agent.Profile{roles.ReleasePlannerRole: {profile}},
		Models: map[string]string{"fake/model": "model-id"},
		Prices: map[string]agent.Price{"model-id": {Input: 2}},
	}, nil, budget.Config{})
	if err != nil {
		f.t.Fatal(err)
	}
	f.leases = controlplane.NewLeases(store, controlplane.LeaseConfig{Now: func() time.Time { return f.now() }, Admit: f.pacing.Admits})
	f.timelines = make(map[int]timelineSnapshot)
}

func (f *fixture) target(on bool) {
	f.t.Helper()
	config := baseConfig
	if on {
		config += releaseConfig
	}
	if err := f.store.RecordTarget([]byte(config), "config"); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) checkpointControl() {
	f.t.Helper()
	rec := control.Record{Issue: github.KeyedCreate{ObjectID: controlNumber}}
	if err := rec.Save(f.t.Context(), f.store, "", "control issue checkpointed"); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) label(number, who int) {
	f.t.Helper()
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	if who == 0 {
		delete(f.api.Labels, number)
	} else {
		f.api.Labels[number] = issues.ActionNeededLabel
		f.api.LabelActors[number] = who
	}
	f.cache.InvalidateIssue(number)
}

func (f *fixture) pass(key controlplane.Key) time.Duration {
	f.t.Helper()
	after, err := f.reconcile(f.t.Context(), key)
	if err != nil {
		f.t.Fatal(err)
	}
	return after
}

func (f *fixture) release(want Phase) *Record {
	f.t.Helper()
	rec, got, err := InWork(f.t.Context(), f.store)
	if err != nil || got != want || (rec == nil) != (want == "") {
		f.t.Fatalf("InWork = %+v, %q, %v, want phase %q", rec, got, err, want)
	}
	return rec
}

func (f *fixture) rowPass() time.Duration {
	f.t.Helper()
	rec, _, err := InWork(f.t.Context(), f.store)
	if err != nil || rec == nil {
		f.t.Fatalf("read release for row pass: %+v, %v", rec, err)
	}
	return f.pass(controlplane.Key{Kind: controlplane.Release, ID: rec.Key})
}

func (f *fixture) advance(delay time.Duration) {
	now := f.now().Add(delay)
	f.now = func() time.Time { return now }
}

func releaseIssue(number, milestone int, key string, author int, reason string) githubtest.TestIssue {
	state := "OPEN"
	if reason != "" {
		state = "CLOSED"
	}
	return githubtest.TestIssue{
		PostedIssue: githubtest.PostedIssue{
			Number: number, Title: issueTitle, Milestone: milestone,
			Body: issues.Marker(issues.ToolPrefix, issueKind, key),
		},
		AuthorID: author, State: state, StateReason: reason,
	}
}

// Reject a controller that only resyncs existing Release rows or starts
// another release on later passes.
func TestReleaseStartsWithoutRows(t *testing.T) {
	f := setup(t)
	f.checkpointControl()
	controller, err := NewController(f.store, f.cache, f.client, f.admitter, f.holds, f.branch, f.filer, f.leases, f.pacing)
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
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		rec, phase, err := InWork(ctx, f.store)
		if err != nil {
			t.Fatal(err)
		}
		if phase == Planning && rec.Issue.ObjectID != 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("the controller did not open a release from its startup resync")
		case <-tick.C:
		}
	}
	cancel()
	<-done
	for range 3 {
		f.pass(controlplane.ReleaseKey)
		f.rowPass()
	}
	if rec := f.release(Planning); rec.Key != "1-0" || rec.Milestone != 1 || rec.Plan != nil {
		t.Fatalf("new release = %+v", rec)
	}
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	if !slices.Equal(f.api.Writes, []string{"milestone", "issue"}) {
		t.Fatalf("GitHub writes = %v", f.api.Writes)
	}
	m := f.api.Milestones[0]
	if want := time.Now().Add(72 * time.Hour); m.Title != milestoneTitle || m.Due.Sub(want).Abs() > time.Minute {
		t.Fatalf("new milestone = %+v, want %q due near %s", m, milestoneTitle, want)
	}
	opened := f.api.Created[0]
	if opened.Title != issueTitle || opened.Milestone != m.Number ||
		opened.Body != issues.Marker(issues.ToolPrefix, issueKind, "1-0") {
		t.Fatalf("created issue = %+v", opened)
	}
}

// Reject choosing by first page, trusting a copied marker, or adopting a
// duplicate-closed issue with a lower number after store replacement.
func TestReleaseAdoptsMilestoneAndRecoversCheckpoint(t *testing.T) {
	f := setup(t)
	f.checkpointControl()
	f.api.PageSize = 1
	f.api.Milestones = []githubtest.TestMilestone{
		{Number: 4, Title: "earlier", Due: f.now()},
		{Number: 9, Title: milestoneTitle, Due: f.now().Add(time.Hour)},
	}
	f.api.Issues = append(f.api.Issues, releaseIssue(8, 9, "9-0", maintainer, ""))
	f.pass(controlplane.ReleaseKey)
	f.rowPass()
	first := f.release(Planning).Issue.ObjectID
	if first <= 8 || !slices.Equal(f.api.Writes, []string{"issue"}) ||
		f.api.Created[0].Milestone != 9 || f.api.Milestones[1].Due != f.now().Add(time.Hour) {
		t.Fatalf("opening changed the milestone or adopted the copied marker: #%d, writes %v", first, f.api.Writes)
	}
	f.api.Issues = append(f.api.Issues,
		releaseIssue(10, 9, "9-0", githubtest.AppID, "duplicate"),
		releaseIssue(int(first)+1, 9, "9-0", githubtest.AppID, ""),
	)
	f.replaceStore()
	f.checkpointControl()
	f.pass(controlplane.ReleaseKey)
	f.rowPass()
	if got := f.release(Planning).Issue.ObjectID; got != first || !slices.Equal(f.api.Writes, []string{"issue"}) {
		t.Fatalf("recovery picked #%d, want #%d, writes %v", got, first, f.api.Writes)
	}
}

// Reject counting completed, other-milestone or non-App issues as discarded
// plans. The same milestone gets the next release key.
func TestReleaseKeyCountsAppIssuesClosedNotPlanned(t *testing.T) {
	f := setup(t)
	f.checkpointControl()
	f.api.Milestones = []githubtest.TestMilestone{{Number: 5, Title: milestoneTitle}}
	f.api.Issues = append(f.api.Issues,
		releaseIssue(11, 5, "5-0", githubtest.AppID, "not_planned"),
		releaseIssue(12, 5, "5-0", githubtest.AppID, "completed"),
		releaseIssue(13, 5, "5-1", maintainer, "not_planned"),
		releaseIssue(14, 6, "6-0", githubtest.AppID, "not_planned"),
	)
	f.pass(controlplane.ReleaseKey)
	f.rowPass()
	rec := f.release(Planning)
	if rec.Key != "5-1" || len(f.api.Created) != 1 ||
		f.api.Created[0].Body != issues.Marker(issues.ToolPrefix, issueKind, "5-1") {
		t.Fatalf("release key = %q, creates = %+v", rec.Key, f.api.Created)
	}
}

// Reject opening on a missing or held control issue, including the interval
// between writing a row and issuing its first POST. An off target does no writes.
func TestReleaseOpeningGates(t *testing.T) {
	f := setup(t)
	f.pass(controlplane.ReleaseKey)
	f.release("")
	f.checkpointControl()
	f.label(controlNumber, maintainer)
	f.pass(controlplane.ReleaseKey)
	f.release("")
	f.label(controlNumber, 0)
	f.target(false)
	f.pass(controlplane.ReleaseKey)
	f.release("")
	if len(f.api.Writes) > 0 {
		t.Fatalf("GitHub writes across closed opening gates = %v", f.api.Writes)
	}
	f.target(true)
	f.pass(controlplane.ReleaseKey)
	f.release(Opening)
	f.label(controlNumber, maintainer)
	f.rowPass()
	f.label(controlNumber, 0)
	f.target(false)
	f.rowPass()
	if !slices.Equal(f.api.Writes, []string{"milestone"}) {
		t.Fatalf("GitHub writes across closed row gates = %v", f.api.Writes)
	}
}

// Reject attributing holds to untrusted users or treating an empty recorded
// plan like an absent plan after the record is decoded again.
func TestReleasePhasesUseTrustedHoldAndRecordedPlan(t *testing.T) {
	f := setup(t)
	f.checkpointControl()
	f.pass(controlplane.ReleaseKey)
	f.rowPass()
	issue := int(f.release(Planning).Issue.ObjectID)
	for _, tt := range []struct {
		actor int
		phase Phase
	}{
		{88, Planning}, {maintainer, Held}, {githubtest.AppID, Held}, {0, Planning},
	} {
		f.label(issue, tt.actor)
		f.rowPass()
		f.release(tt.phase)
	}
	rec, err := read(t.Context(), f.store, controlplane.Key{Kind: controlplane.Release, ID: "1-0"})
	if err != nil {
		t.Fatal(err)
	}
	rec.Plan = []int{}
	if err := rec.save(t.Context(), f.store, Planning, "plan recorded"); err != nil {
		t.Fatal(err)
	}
	f.rowPass()
	if plan := f.release(Working).Plan; plan == nil || len(plan) != 0 {
		t.Fatalf("reloaded plan = %#v, want recorded empty plan", plan)
	}
}

// Reject another immediate attempt from the same row write after a refusal.
func TestReleaseRefusedCreateWaits(t *testing.T) {
	f := setup(t)
	f.checkpointControl()
	f.api.IssueOutcomes = []string{"refused"}
	f.pass(controlplane.ReleaseKey)
	key := controlplane.Key{Kind: controlplane.Release, ID: "1-0"}
	if _, err := f.reconcile(t.Context(), key); err == nil {
		t.Fatal("refused create returned no error")
	}
	f.advance(interval - time.Second)
	f.rowPass()
	if len(f.api.Created) != 1 {
		t.Fatalf("create retried before delay: %+v", f.api.Created)
	}
	f.advance(time.Second)
	f.rowPass()
	if len(f.api.Created) != 2 {
		t.Fatalf("create did not retry after delay: %+v", f.api.Created)
	}
	f.release(Planning)
}

func (f *fixture) finishWindow() *Record {
	f.t.Helper()
	for range 5 {
		rec := f.release(Opening)
		f.advance(rec.Issue.NextAt.Sub(f.now()))
		f.rowPass()
	}
	rec := f.release(Opening)
	if !rec.Issue.Unconfirmed || rec.Issue.EmptyLookups != 5 {
		f.t.Fatalf("release issue after five empty lookups = %+v", rec.Issue)
	}
	return rec
}

func (f *fixture) waitForStatement(count int) string {
	f.t.Helper()
	for range 8 {
		wait := f.rowPass()
		if f.api.Labels[controlNumber] == issues.ActionNeededLabel {
			comments := f.api.Comments[controlNumber]
			if len(comments) != count {
				f.t.Fatalf("got %d statements, want %d", len(comments), count)
			}
			return comments[len(comments)-1].Body
		}
		f.advance(wait)
	}
	f.t.Fatal("the control issue was never held")
	return ""
}

// Reject resending without permission, checking the control gate before
// polling its own hold, and using the same hold after a second timeout.
func TestReleaseUnconfirmedCreate(t *testing.T) {
	for _, outcome := range []string{"found", "timeout", "success"} {
		t.Run(outcome, func(t *testing.T) {
			f := setup(t)
			f.checkpointControl()
			f.api.IssueOutcomes = []string{"timeout"}
			if outcome == "timeout" {
				f.api.IssueOutcomes = append(f.api.IssueOutcomes, "timeout")
			}
			f.pass(controlplane.ReleaseKey)
			f.rowPass()
			first := f.finishWindow()
			statement := f.waitForStatement(1)
			for _, want := range []string{
				"## Action needed: the release issue for next-release could not be confirmed",
				"Opening its release issue at " + first.Issue.IntentAt.Format(time.RFC3339),
				"5 lookups of seter[bot]'s issues", first.Issue.LookupSince().Format(time.RFC3339),
				"the last read at " + first.WindowClosed.Format(time.RFC3339),
				"**Then** remove the `kindling/action-needed` label to permit one more lookup",
			} {
				if !strings.Contains(statement, want) {
					t.Errorf("statement missing %q: %s", want, statement)
				}
			}
			f.rowPass()
			if len(f.api.Lookups) != 5 || len(f.api.Created) != 1 || f.release(Opening).Issue.ObjectID != 0 {
				t.Fatalf("held opening looked up or resent: %v, %+v", f.api.Lookups, f.api.Created)
			}
			if outcome == "found" {
				f.api.Issues = append(f.api.Issues,
					releaseIssue(19, 1, "1-0", githubtest.AppID, "duplicate"),
					releaseIssue(20, 1, "1-0", githubtest.AppID, ""),
				)
			}
			// Observe the App's hold via the normal control gate, then remove
			// it without simulating a webhook so the release must refresh it.
			if allowed, err := f.allowsWork(t.Context()); err != nil || allowed {
				t.Fatalf("App's hold did not close gate: allowed %v, err %v", allowed, err)
			}
			delete(f.api.Labels, controlNumber)
			f.rowPass()
			f.rowPass()
			wantCreates := 2
			if outcome == "found" {
				wantCreates = 1
			}
			if len(f.api.Lookups) != 6 || len(f.api.Created) != wantCreates {
				t.Fatalf("permission gave %d lookups and %d creates in total, want 6 and %d",
					len(f.api.Lookups), len(f.api.Created), wantCreates)
			}
			switch outcome {
			case "found":
				if got := f.release(Planning).Issue.ObjectID; got != 20 {
					t.Fatalf("checkpoint = %d, want the discovered issue", got)
				}
			case "timeout":
				second := f.finishWindow()
				if statement := f.waitForStatement(2); !strings.Contains(statement,
					"Opening its release issue at "+second.Issue.RepeatedAt.Format(time.RFC3339)) {
					t.Fatalf("second statement does not name the repeated create: %s", statement)
				}
				f.rowPass()
				if len(f.api.Created) != 2 || len(f.api.Lookups) != 11 {
					t.Fatalf("second hold looked up or resent: %v, %+v", f.api.Lookups, f.api.Created)
				}
			case "success":
				main := f.release(Planning)
				f.api.Issues = append(f.api.Issues, releaseIssue(20, 1, "1-0", githubtest.AppID, ""))
				f.label(20, maintainer)
				f.label(controlNumber, maintainer)
				f.advance(main.Issue.NextAt.Sub(f.now()))
				f.rowPass()
				if got := f.release(Planning).Issue.ObjectID; got != main.Issue.ObjectID ||
					!slices.Contains(f.api.Writes, fmt.Sprintf("duplicate-20-of-%d", got)) {
					t.Fatalf("late held stray was not closed against checkpoint #%d: %v", got, f.api.Writes)
				}
				events, err := f.store.Events(t.Context(), controlplane.Key{Kind: controlplane.Release, ID: main.Key})
				if err != nil || !slices.ContainsFunc(events, func(e controlplane.Event) bool {
					return strings.HasPrefix(e.Cause, "stray release issue #20 retired")
				}) {
					t.Fatalf("retirement event missing: %v, %v", events, err)
				}
				f.advance(time.Hour)
				f.api.Issues = append(f.api.Issues, releaseIssue(21, 1, "1-0", githubtest.AppID, ""))
				f.rowPass()
				if slices.Contains(f.api.Writes, fmt.Sprintf("duplicate-21-of-%d", main.Issue.ObjectID)) {
					t.Fatalf("stray closed outside the permitted window: %v", f.api.Writes)
				}
			}
		})
	}
}
