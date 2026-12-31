package release

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/internal/githubtest"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

const (
	cutWorkflow        = ".github/workflows/cut.yml"
	credentialWorkflow = ".github/workflows/credential.yml"
)

func cutFixture(t *testing.T) (*fixture, controlplane.Key) {
	t.Helper()
	f, key := seedDispatches(t)
	f.api.Milestones[0].Due = f.now().Add(time.Hour)
	f.api.CheckRuns["root"] = []githubtest.TestCheckRun{ciRun(1, "github-actions", "success")}
	return f, key
}

func ciRun(id int64, app, conclusion string) githubtest.TestCheckRun {
	return githubtest.TestCheckRun{ID: id, Name: "CI", AppSlug: app, Conclusion: conclusion}
}

func (f *fixture) changeRelease(key controlplane.Key, change func(*Record)) {
	f.t.Helper()
	rec, err := read(f.t.Context(), f.store, key)
	if err != nil {
		f.t.Fatal(err)
	}
	change(&rec.Record)
	if err := rec.save(f.t.Context(), f.store, phaseFor(rec.Record, false), "seed release checkpoint"); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) completeRun(id int64, conclusion, head string) {
	f.t.Helper()
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	for i, run := range f.api.WorkflowRuns {
		if run.ID == id {
			run.Status, run.Conclusion, run.HeadSHA = "completed", conclusion, head
			f.api.WorkflowRuns[i] = run
			return
		}
	}
	f.t.Fatalf("workflow run %d not found", id)
}

// Reject counting the release issue itself, using a stale issue snapshot, or
// cutting with unfinished work before the date or top-priority work after it.
func TestReleaseCutRule(t *testing.T) {
	for _, tt := range []struct {
		name       string
		open       bool
		openedLate bool
		priority   string
		due        string
		hold       int
		closeIssue bool
		wantCut    bool
	}{
		{name: "all closed early", wantCut: true},
		{name: "all closed without a date", due: "absent", wantCut: true},
		{name: "closed since resync", open: true, closeIssue: true, wantCut: true},
		{name: "work before date", open: true},
		{name: "work without a date", open: true, due: "absent"},
		{name: "due with lower priority work", open: true, priority: "p1", due: "passed", wantCut: true},
		{name: "due with top priority work", open: true, priority: "p0", due: "passed"},
		{name: "due with top priority opened since resync", openedLate: true, priority: "p0", due: "passed"},
		{name: "release held", hold: runReleaseIssue},
		{name: "control held", hold: controlNumber},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, key := cutFixture(t)
			cfg := strings.Replace(baseConfig, `options = ["p0"]`, `options = ["p0", "p1"]`, 1) + releaseConfig
			if err := f.store.RecordTarget([]byte(cfg), "two-priorities"); err != nil {
				t.Fatal(err)
			}
			switch tt.due {
			case "absent":
				f.api.Milestones[0].Due = time.Time{}
			case "passed":
				f.api.Milestones[0].Due = f.now().Add(-time.Hour)
			}
			if tt.open {
				f.addCandidate(10, 1, tt.priority)
			}
			if tt.hold != 0 {
				f.label(tt.hold, maintainer)
			}
			f.resync()
			if tt.openedLate {
				f.addCandidate(10, 1, tt.priority)
				f.cache.InvalidateIssue(10)
			}
			if tt.closeIssue {
				f.issue(10).State = "CLOSED"
				f.cache.InvalidateIssue(10)
			}
			f.pass(key)
			phase := Working
			if tt.wantCut {
				phase = Cutting
			} else if tt.hold == runReleaseIssue {
				phase = Held
			}
			got := f.releaseRow(key, phase)
			if (got.Version != "" && got.CutRevision == "root") != tt.wantCut {
				t.Fatalf("release after cut rule = %+v, want cut %v", got, tt.wantCut)
			}
		})
	}
}

// Reject selecting the latest success regardless of later runs, accepting
// another App, walking a merge's second parent, and requiring a scoped gate
// for an unrelated change.
func TestReleaseChoosesNewestGreenFirstParent(t *testing.T) {
	f, key := cutFixture(t)
	f.api.BranchHeads["main"] = "pending"
	f.api.CommitParents["pending"] = []string{"wrong-app", "side"}
	f.api.CommitParents["wrong-app"] = []string{"red"}
	f.api.CommitParents["red"] = []string{"unscoped"}
	f.api.CommitParents["unscoped"] = []string{"root"}
	f.api.CommitParents["side"] = []string{"root"}
	f.api.Comparisons["wrong-app...pending"] = githubtest.TestComparison{Paths: []string{"src/pending.go"}}
	f.api.Comparisons["red...wrong-app"] = githubtest.TestComparison{Paths: []string{"src/wrong.go"}}
	f.api.Comparisons["unscoped...red"] = githubtest.TestComparison{Paths: []string{"src/red.go"}}
	f.api.Comparisons["root...unscoped"] = githubtest.TestComparison{Paths: []string{"README.md"}}
	f.api.CheckRuns["pending"] = []githubtest.TestCheckRun{
		ciRun(4, "github-actions", ""),
		ciRun(1, "github-actions", "success"),
	}
	f.api.CheckRuns["wrong-app"] = []githubtest.TestCheckRun{ciRun(2, "another-app", "success")}
	f.api.CheckRuns["red"] = []githubtest.TestCheckRun{ciRun(3, "github-actions", "failure")}
	f.api.CheckRuns["side"] = []githubtest.TestCheckRun{ciRun(5, "github-actions", "success")}
	f.resync()
	f.pass(key)
	if got := f.releaseRow(key, Cutting).CutRevision; got != "unscoped" {
		t.Fatalf("cut revision = %q, want unscoped", got)
	}
	if want := []string{"pending", "wrong-app", "red", "unscoped"}; !slices.Equal(f.api.CommitReads, want) {
		t.Fatalf("history visited %v, want %v", f.api.CommitReads, want)
	}
}

func TestReleaseDoesNotSpendVersionWithoutGreenHead(t *testing.T) {
	for _, limit := range []bool{false, true} {
		t.Run(fmt.Sprintf("history limit %v", limit), func(t *testing.T) {
			f, key := cutFixture(t)
			if limit {
				parent := "root"
				for i := range 31 {
					head := fmt.Sprintf("head-%d", i)
					f.api.CommitParents[head] = []string{parent}
					f.api.Comparisons[parent+"..."+head] = githubtest.TestComparison{Paths: []string{"src/red.go"}}
					parent = head
				}
				f.api.BranchHeads["main"] = parent
			} else {
				f.api.BranchHeads["main"] = "red"
				f.api.CommitParents["red"] = []string{"root"}
				f.api.Comparisons["root...red"] = githubtest.TestComparison{Paths: []string{"src/red.go"}}
				f.api.Releases = []githubtest.TestRelease{{Tag: "v2026.11.9"}}
				f.api.Comparisons["v2026.11.9...red"] = githubtest.TestComparison{MergeBase: "root"}
			}
			f.resync()
			f.pass(key)
			if rec := f.release(Working); rec.Version != "" || rec.CutRevision != "" || len(rec.Dispatches) != 0 {
				t.Fatalf("spent a version without a green cut revision: %+v", rec)
			}
			wantReads := 1
			if limit {
				wantReads = 30
			}
			if len(f.api.CommitReads) != wantReads {
				t.Fatalf("read %d commits, want %d", len(f.api.CommitReads), wantReads)
			}
		})
	}
}

const cutWaitEvent = "release cut waiting for a green head"

func redCutFixture(t *testing.T) (*fixture, controlplane.Key) {
	t.Helper()
	f, key := cutFixture(t)
	f.api.CheckRuns["root"] = []githubtest.TestCheckRun{ciRun(1, "github-actions", "failure")}
	f.addRedCutHead("older", "root")
	f.addRedCutHead("tip", "older")
	return f, key
}

func (f *fixture) addRedCutHead(head, parent string) {
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	f.api.BranchHeads["main"] = head
	f.api.CommitParents[head] = []string{parent}
	f.api.Comparisons[parent+"..."+head] = githubtest.TestComparison{Paths: []string{"src/red.go"}}
	f.api.CheckRuns[head] = []githubtest.TestCheckRun{ciRun(1, "github-actions", "failure")}
}

func (f *fixture) succeedCutCheck(commit string) {
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	f.api.CheckRuns[commit] = []githubtest.TestCheckRun{ciRun(2, "github-actions", "success")}
}

func (f *fixture) passCheckingCutCommits(key controlplane.Key, want ...string) {
	f.t.Helper()
	before := len(f.api.CommitReads)
	f.pass(key)
	if got := f.api.CommitReads[before:]; !slices.Equal(got, want) {
		f.t.Fatalf("history visited %v, want %v", got, want)
	}
}

// Reject repeating the full walk every pass or recording an event per walk or head.
func TestReleaseBoundsRepeatedCutWaits(t *testing.T) {
	f, key := redCutFixture(t)
	f.resync()
	f.passCheckingCutCommits(key, "tip", "older", "root")
	f.assertRunEvent(key, cutWaitEvent, `branch "main" at tip. No first-parent commit passed its CI gates (3 checked)`)
	for range 3 {
		f.advance(time.Minute)
		f.passCheckingCutCommits(key, "tip")
	}
	f.addRedCutHead("new-tip", "tip")
	f.passCheckingCutCommits(key, "new-tip", "tip", "older", "root")
	f.advance(12 * time.Minute)
	f.passCheckingCutCommits(key, "new-tip")
	f.advance(3 * time.Minute)
	f.passCheckingCutCommits(key, "new-tip", "tip", "older", "root")
	f.advance(time.Minute)
	f.passCheckingCutCommits(key, "new-tip")
	f.assertRunEvent(key, cutWaitEvent, "")
	if rec := f.release(Working); rec.Version != "" || rec.CutRevision != "" {
		t.Fatalf("spent a version while waiting for a green head: %+v", rec)
	}
}

// Reject skipping new check results on an unchanged head during the wait.
func TestReleaseCutsWhenWaitingHeadTurnsGreen(t *testing.T) {
	f, key := redCutFixture(t)
	f.resync()
	f.passCheckingCutCommits(key, "tip", "older", "root")
	f.succeedCutCheck("tip")
	f.advance(time.Minute)
	f.passCheckingCutCommits(key, "tip")
	if rec := f.releaseRow(key, Cutting); rec.CutRevision != "tip" || rec.CutWait != nil {
		t.Fatalf("release after the head passed = %+v, want cut at tip with no wait", rec)
	}
}

// Reject letting head-only passes push the full recheck further into the future.
func TestReleaseRechecksOlderCutCommitsOnSchedule(t *testing.T) {
	f, key := redCutFixture(t)
	f.resync()
	f.passCheckingCutCommits(key, "tip", "older", "root")
	f.succeedCutCheck("older")
	for range 14 {
		f.advance(time.Minute)
		f.passCheckingCutCommits(key, "tip")
		if rec := f.release(Working); rec.Version != "" || rec.CutRevision != "" {
			t.Fatalf("cut before the recheck: %+v", rec)
		}
	}
	f.advance(time.Minute)
	f.passCheckingCutCommits(key, "tip", "older")
	if got := f.releaseRow(key, Cutting).CutRevision; got != "older" {
		t.Fatalf("cut revision = %q, want older", got)
	}
}

// Reject waiting for the full recheck interval after the default head moves.
func TestReleaseRechecksOlderCutCommitsWhenHeadMoves(t *testing.T) {
	f, key := redCutFixture(t)
	f.resync()
	f.passCheckingCutCommits(key, "tip", "older", "root")
	f.succeedCutCheck("older")
	f.addRedCutHead("new-tip", "tip")
	f.advance(time.Minute)
	f.passCheckingCutCommits(key, "new-tip", "tip", "older")
	if got := f.releaseRow(key, Cutting).CutRevision; got != "older" {
		t.Fatalf("cut revision = %q, want older", got)
	}
}

// Reject keeping the wait only in Working or losing it when the cut resumes.
func TestReleaseResumesCutWaitingForGreenHead(t *testing.T) {
	f, key := redCutFixture(t)
	f.changeRelease(key, func(rec *Record) { rec.Version = runVersion })
	f.passCheckingCutCommits(key, "tip", "older", "root")
	f.assertRunEvent(key, cutWaitEvent, "")
	for range 3 {
		f.advance(time.Minute)
		f.passCheckingCutCommits(key, "tip")
		if rec := f.releaseRow(key, Cutting); rec.Version != runVersion || rec.CutRevision != "" {
			t.Fatalf("release while waiting = %+v, want version %s without a revision", rec, runVersion)
		}
	}
	f.succeedCutCheck("tip")
	f.advance(time.Minute)
	f.passCheckingCutCommits(key, "tip")
	if rec := f.releaseRow(key, Cutting); rec.Version != runVersion || rec.CutRevision != "tip" || rec.CutWait != nil {
		t.Fatalf("resumed release = %+v, want version %s at tip with no wait", rec, runVersion)
	}
	f.assertRunEvent(key, cutWaitEvent, "")
}

// Reject picking the latest final by text, accepting draft and pre-release
// tags, moving an early due date, and moving a past date again on replay.
func TestReleaseDefersOnlyPassedDueWithoutNewChanges(t *testing.T) {
	for _, tt := range []struct {
		name         string
		dueOffset    time.Duration
		loseResponse bool
	}{
		{name: "early close", dueOffset: time.Hour},
		{name: "past due", dueOffset: -time.Hour},
		{name: "lost write response", dueOffset: -time.Hour, loseResponse: true},
		{name: "many cadences overdue and lost response", dueOffset: -20 * 24 * time.Hour, loseResponse: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, key := cutFixture(t)
			due := f.now().Add(tt.dueOffset)
			f.api.Milestones[0].Due = due
			f.api.LoseMilestonePatch = tt.loseResponse
			f.api.Releases = []githubtest.TestRelease{
				{Tag: "v2026.12.9"},
				{Tag: "v2027.1.30", Prerelease: true},
				{Tag: "latest"},
				{Tag: "v2026.12.10"},
				{Tag: "v2027.2.0", Draft: true},
			}
			f.api.Comparisons["v2026.12.10...root"] = githubtest.TestComparison{MergeBase: "root"}
			if due.Before(f.now()) {
				// The due date still rolls when the top priority holds the cut.
				f.addCandidate(10, 1, "p0")
			}
			f.resync()
			if _, err := f.reconcile(t.Context(), key); (err != nil) != tt.loseResponse {
				t.Fatalf("first pass error = %v, lost response = %v", err, tt.loseResponse)
			}
			f.pass(key)
			f.pass(key)
			want, writes := due, 0
			if tt.dueOffset < 0 {
				want, writes = due.Add(3*24*time.Hour), 1
			}
			if got := f.api.Milestones[0].Due; !got.Equal(want) || len(f.api.Writes) != writes {
				t.Fatalf("due = %v with writes %v, want %v and %d writes", got, f.api.Writes, want, writes)
			}
			if rec := f.release(Working); rec.Version != "" || len(rec.Dispatches) != 0 {
				t.Fatalf("cut with no new changes: %+v", rec)
			}
		})
	}
}

// Reject dispatching before the revision checkpoint, reading a newer default
// head afterwards, using the run head as the cut, or counting partial evidence.
func TestReleaseCutAndCredentialDispatches(t *testing.T) {
	f, key := cutFixture(t)
	cfgText := baseConfig + releaseConfig + `
[[release.credential]]
workflow = ".github/workflows/credential.yml"
[[release.credential]]
workflow = ".github/workflows/other-credential.yml"
`
	if err := f.store.RecordTarget([]byte(cfgText), "two-credential-checks"); err != nil {
		t.Fatal(err)
	}
	cfg, _, _ := f.store.Target()
	f.resync()
	f.pass(key)
	rec := f.releaseRow(key, Cutting)
	if rec.Version == "" || rec.CutRevision != "root" || len(rec.Dispatches) != 0 || len(f.api.Dispatches) != 0 {
		t.Fatalf("first cut checkpoint = %+v, POSTs = %v", rec, f.api.Dispatches)
	}
	version := rec.Version
	f.api.BranchHeads["main"] = "new-default"
	f.cache = github.NewCache(f.client, nil, nil)
	f.pass(key)
	if len(f.api.Dispatches) != 0 {
		t.Fatal("dispatch sent before saving its intent")
	}
	f.pass(key)
	f.pass(key)
	if len(f.api.Dispatches) != 1 {
		t.Fatalf("cut workflow POSTs = %v", f.api.Dispatches)
	}
	if d := f.api.Dispatches[0]; d.Workflow != "cut.yml" || d.Ref != "main" || d.Inputs["version"] != version || d.Inputs["revision"] != "root" {
		t.Fatalf("cut workflow request = %+v, want version %s at root", d, version)
	}
	releaseBranch := "release/" + version
	f.api.BranchHeads[releaseBranch] = "root"
	f.completeRun(101, "success", "new-default")
	f.pass(key)
	rec = f.releaseRow(key, Cutting)
	if !rec.CutVerified || rec.CutRevision != "root" || rec.Dispatches[0].Outcome != dispatchPassed ||
		rec.CredentialsPassed(cfg.Release.Credential) {
		t.Fatalf("release after verifying cut = %+v", rec)
	}
	f.pass(key)
	f.pass(key)
	if len(f.api.Dispatches) != 3 {
		t.Fatalf("workflow POSTs = %v, want one cut and two credential checks", f.api.Dispatches)
	}
	for i, workflow := range []string{"credential.yml", "other-credential.yml"} {
		if d := f.api.Dispatches[i+1]; d.Ref != releaseBranch || d.Workflow != workflow {
			t.Fatalf("credential workflow request = %+v, want %s on %s", d, workflow, releaseBranch)
		}
	}
	f.completeRun(102, "success", "root")
	f.pass(key)
	if rec := f.releaseRow(key, Cutting); rec.CredentialsPassed(cfg.Release.Credential) {
		t.Fatal("credential evidence passed with one run still waiting")
	}
	f.completeRun(103, "success", "root")
	f.pass(key)
	f.pass(key)
	rec = f.releaseRow(key, Cutting)
	if !rec.CredentialsPassed(cfg.Release.Credential) || len(f.api.Dispatches) != 3 || rec.Version != version {
		t.Fatalf("credential checks after replay = %+v, POSTs = %v", rec, f.api.Dispatches)
	}
}

func TestReleaseRecordsCutFailureOnce(t *testing.T) {
	for _, tt := range []struct {
		name, conclusion, head, event string
	}{
		{name: "missing", conclusion: "success", event: `wanted head "root", found ""`},
		{name: "wrong head despite matching run head", conclusion: "success", head: "wrong", event: `wanted head "root", found "wrong"`},
		{name: "failed run", conclusion: "failure", head: "root", event: `failed with conclusion "failure"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, key := cutFixture(t)
			f.resync()
			f.pass(key)
			branch := "release/" + f.releaseRow(key, Cutting).Version
			f.pass(key)
			f.pass(key)
			if tt.head != "" {
				f.api.BranchHeads[branch] = tt.head
			}
			f.completeRun(101, tt.conclusion, "root")
			f.pass(key)
			f.pass(key)
			rec := f.releaseRow(key, Cutting)
			d := rec.Dispatches[0]
			wantFound := tt.head
			if tt.conclusion != "success" {
				wantFound = ""
			}
			if rec.CutVerified || d.Outcome != dispatchFailed || d.FoundHead != wantFound || d.Head != "root" ||
				len(rec.Dispatches) != 1 || len(f.api.Dispatches) != 1 {
				t.Fatalf("cut failure checkpoint = %+v, POSTs = %v", rec, f.api.Dispatches)
			}
			f.assertRunEvent(key, "cut workflow "+cutWorkflow+" run 101", tt.event)
		})
	}
}

func (f *fixture) assertRunEvent(key controlplane.Key, run, detail string) {
	f.t.Helper()
	events, err := f.store.Events(f.t.Context(), key)
	if err != nil {
		f.t.Fatal(err)
	}
	count := 0
	for _, event := range events {
		if strings.Contains(event.Cause, run) && strings.Contains(event.Cause, detail) {
			count++
		}
	}
	if count != 1 {
		f.t.Fatalf("found %d events containing %q and %q in %+v", count, run, detail, events)
	}
}

func TestReleaseRetriesCutVerificationRead(t *testing.T) {
	f, key := cutFixture(t)
	f.resync()
	f.pass(key)
	branch := "release/" + f.releaseRow(key, Cutting).Version
	f.pass(key)
	f.pass(key)
	f.completeRun(101, "success", "root")
	endpoint := "/repos/o/r/git/ref/heads/" + branch
	f.api.ListStatus[endpoint] = http.StatusServiceUnavailable
	if _, err := f.reconcile(t.Context(), key); err == nil {
		t.Fatal("failed branch lookup reported no error")
	}
	if d := f.releaseRow(key, Cutting).Dispatches[0]; !d.Completed || d.Outcome != "" {
		t.Fatalf("failed branch read settled the cut: %+v", d)
	}
	delete(f.api.ListStatus, endpoint)
	f.api.BranchHeads[branch] = "root"
	f.pass(key)
	if !f.releaseRow(key, Cutting).CutVerified {
		t.Fatal("cut was not verified after the branch read recovered")
	}
}

func TestReleaseRecordsCredentialFailureOnce(t *testing.T) {
	f, key := cutFixture(t)
	f.changeRelease(key, func(rec *Record) {
		rec.Version, rec.CutRevision, rec.CutVerified = runVersion, "root", true
	})
	f.pass(key)
	f.pass(key)
	f.completeRun(101, "failure", "root")
	f.pass(key)
	f.pass(key)
	rec := f.releaseRow(key, Cutting)
	cfg, _, _ := f.store.Target()
	if rec.CredentialsPassed(cfg.Release.Credential) || rec.Dispatches[0].Outcome != dispatchFailed ||
		len(rec.Dispatches) != 1 || len(f.api.Dispatches) != 1 {
		t.Fatalf("failed credential evidence = %+v, POSTs = %v", rec, f.api.Dispatches)
	}
	f.assertRunEvent(key, "credential workflow "+credentialWorkflow+" run 101", `failed with conclusion "failure"`)
}

// Reject retaking a checkpointed version, waiting for cache resync, and
// ignoring an existing branch whose name contains a revision.
func TestReleaseResumesBetweenCutCheckpoints(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing branch %v", existing), func(t *testing.T) {
			f, key := cutFixture(t)
			cfgText := baseConfig + strings.Replace(releaseConfig, "release/{version}", "release/{version}/{revision}", 1)
			if err := f.store.RecordTarget([]byte(cfgText), "branch-with-revision"); err != nil {
				t.Fatal(err)
			}
			f.changeRelease(key, func(rec *Record) { rec.Version = runVersion })
			f.api.Refs = []string{"refs/tags/v2026.12.99"}
			branch := "release/" + runVersion + "/abc123"
			if existing {
				f.api.BranchHeads[branch] = "existing-head"
			}
			f.pass(key)
			rec := f.releaseRow(key, Cutting)
			want := "root"
			if existing {
				want = "existing-head"
			}
			if rec.Version != runVersion || rec.CutRevision != want || rec.CutVerified != existing || len(rec.Dispatches) != 0 {
				t.Fatalf("recovered checkpoint = %+v, want version %s at %s, verified %v", rec, runVersion, want, existing)
			}
			f.pass(key)
			d := f.releaseRow(key, Cutting).Dispatches[0]
			if existing && (d.Step != CredentialStep || d.Ref != branch) ||
				!existing && (d.Step != CutStep || d.Inputs["version"] != runVersion || d.Head != want) {
				t.Fatalf("resumed dispatch = %+v", d)
			}
		})
	}
}

func TestReleaseRestoresVersionFromMilestone(t *testing.T) {
	for _, planned := range []bool{false, true} {
		t.Run(fmt.Sprintf("recorded plan %v", planned), func(t *testing.T) {
			f, key := cutFixture(t)
			f.api.Milestones[0].Title = "v2026.12.1"
			f.api.BranchHeads[runRef] = "existing-head"
			f.api.Refs = []string{"refs/tags/v2026.12.99"}
			issue := f.issue(runReleaseIssue)
			body := "1. #10\n\n## Summary\n\nWhat ships.\n\n" +
				issues.Marker(issues.ToolPrefix, "release-issue", "1-0 v2026.12.1")
			issue.Body, issue.Title = body, "Release v2026.12.1"

			f.replaceStore()
			f.checkpointControl()
			rec := storedRelease{Record: Record{Key: key.ID, Milestone: 1}}
			if planned {
				rec.Plan = []int{10}
				rec.Issue = github.KeyedCreate{IntentAt: f.now().Add(-time.Minute), Unknown: true}
			}
			if err := rec.save(t.Context(), f.store, Opening, "restored backup"); err != nil {
				t.Fatal(err)
			}
			f.enableRoleLeases(roles.ReleasePlannerRole)
			f.resync()
			f.api.ListStatus["/repos/o/r"] = http.StatusServiceUnavailable
			f.pass(key)
			got := f.releaseRow(key, Cutting)
			if got.Issue.ObjectID != runReleaseIssue || got.Version != "2026.12.1" ||
				got.CutRevision != "existing-head" || !got.CutVerified || got.Round != 0 ||
				(got.Plan != nil) != planned || !slices.Equal(got.Plan, rec.Plan) {
				t.Fatalf("cut restored from milestone = %+v", got)
			}
			if issue.Body != body || len(f.api.Writes) != 0 {
				t.Fatalf("restore wrote %v with body %q", f.api.Writes, issue.Body)
			}
		})
	}
}

// Reject appending a second intent while an earlier version's run is unresolved.
func TestReleaseCutWaitsForUnresolvedWorkflowAndRef(t *testing.T) {
	f, key := cutFixture(t)
	f.changeRelease(key, func(rec *Record) {
		rec.Version, rec.CutRevision = runVersion, "root"
		rec.Dispatches = []Dispatch{{
			Workflow: cutWorkflow,
			Ref:      "main",
			Version:  "2026.11.9",
			Step:     CutStep,
			Create:   github.KeyedCreate{IntentAt: f.now()},
		}}
	})
	f.pass(key)
	rec := f.releaseRow(key, Cutting)
	if len(rec.Dispatches) != 1 || rec.Dispatches[0].Create.ObjectID != 0 {
		t.Fatalf("cut intents while run is unresolved = %+v", rec.Dispatches)
	}
	var run github.WorkflowRun
	run.ID, run.Path, run.HeadBranch, run.Event = 77, cutWorkflow, "main", "workflow_dispatch"
	run.CreatedAt, run.TriggeringActor.ID = f.now(), githubtest.AppID
	f.api.WorkflowRuns = []github.WorkflowRun{run}
	f.advance(time.Minute)
	f.pass(key)
	rec = f.releaseRow(key, Cutting)
	if len(rec.Dispatches) != 2 || rec.Dispatches[0].Create.ObjectID != 77 || rec.Dispatches[1].Version != runVersion {
		t.Fatalf("cut intents after resolving the earlier run = %+v", rec.Dispatches)
	}
}

func TestReleaseCredentialEvidenceBelongsToVerifiedVersion(t *testing.T) {
	workflows := []target.ReleaseWorkflow{{Workflow: credentialWorkflow}}
	rec := Record{
		Version:     runVersion,
		CutVerified: true,
		Dispatches: []Dispatch{{
			Version:  "2026.11.9",
			Step:     CredentialStep,
			Workflow: credentialWorkflow,
			Outcome:  dispatchPassed,
		}},
	}
	if rec.CredentialsPassed(workflows) {
		t.Fatal("credential check from another version satisfied evidence")
	}
	rec.Dispatches[0].Version = runVersion
	rec.CutVerified = false
	if rec.CredentialsPassed(workflows) {
		t.Fatal("credential check without verified cut satisfied evidence")
	}
	rec.CutVerified = true
	if !rec.CredentialsPassed(workflows) {
		t.Fatal("successful credential check for verified cut did not satisfy evidence")
	}
}
