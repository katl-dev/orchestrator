package release

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/internal/githubtest"
	"github.com/katl-dev/orchestrator/controlplane/judge"
	"github.com/katl-dev/orchestrator/controlplane/logread"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
)

const (
	failedHead  = "abcdef0123456789abcdef0123456789abcdef0123"
	failedJobID = 41
	failedRunID = 20
)

type recordBlocker func(Blocker) BlockerResult

func (f recordBlocker) FileReleaseBlocker(_ context.Context, b Blocker) (BlockerResult, time.Duration, error) {
	return f(b), 0, nil
}

func (f recordBlocker) OriginSource(github.Issue, int64) int { return 0 }

func failedDispatch(step DispatchStep, job string) Dispatch {
	d := finalIntent()
	d.Step, d.Head, d.RunHead = step, failedHead, failedHead
	d.Create.ObjectID, d.Completed, d.Conclusion = failedRunID, true, "failure"
	d.Jobs = []github.WorkflowJob{{
		ID:         failedJobID,
		Name:       job,
		Conclusion: "failure",
		Steps:      []github.WorkflowStep{{Name: "Publish output", Conclusion: "failure"}},
	}}
	return d
}

func (f *fixture) enableJudge() {
	f.t.Helper()
	f.enableRoleLeases(judge.Role, logread.Role)
	f.api.BranchHeads[runRef] = failedHead
}

func (f *fixture) enableRoleLeases(roles ...string) {
	f.t.Helper()
	profile, err := agent.ParseProfile("fake/model/default")
	if err != nil {
		f.t.Fatal(err)
	}
	profiles := make(map[string][]agent.Profile, len(roles))
	for _, role := range roles {
		profiles[role] = []agent.Profile{profile}
	}
	f.budget, err = budget.New(f.store, &agent.Config{
		Roles:  profiles,
		Models: map[string]string{"fake/model": "model-id"},
		Prices: map[string]agent.Price{"model-id": {Input: 2}},
	}, nil, budget.Config{})
	if err != nil {
		f.t.Fatal(err)
	}
	f.leases = controlplane.NewLeases(f.store, controlplane.LeaseConfig{Now: func() time.Time { return f.now() }})
	f.prepared = &preparedJob{}
}

func (f *fixture) syncReleaseRunner() []controlplane.LeaseGrant {
	f.t.Helper()
	answer, err := f.leases.Sync(f.t.Context(), "runner", controlplane.SyncReport{
		Labels:    []string{"fake"},
		FreeSlots: map[string]int{"agent": 1},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return answer.Granted
}

func (f *fixture) judgeGrant(role string) controlplane.LeaseGrant {
	f.t.Helper()
	grants := f.syncReleaseRunner()
	if len(grants) != 1 || grants[0].Role != role || grants[0].WorkItem != "release-1-0" || grants[0].StartHead != failedHead {
		f.t.Fatalf("expected %s grant for the release head, got %+v", role, grants)
	}
	return grants[0]
}

func (f *fixture) judgeResult(grant controlplane.LeaseGrant, outcome measures.Outcome, result string) {
	f.t.Helper()
	if err := f.leases.RecordResult(f.t.Context(), "runner", grant.ID, grant.Generation, controlplane.AttemptResult{
		Kind:    controlplane.KindRole,
		Outcome: outcome,
		Body:    []byte(result),
	}); err != nil {
		f.t.Fatal(err)
	}
}

func verdict(answer string) string {
	return fmt.Sprintf(`{"judgements":[{"surprise":"1","answer":%q,"reason":"The publication step failed.","calls":[]}],"cause":null}`, answer)
}

func (f *fixture) judgePass(key controlplane.Key) {
	f.pass(key)
	// Rebuild the controller's private prepared state after each checkpoint.
	f.prepared = &preparedJob{}
}

func (f *fixture) registerBlocker(t *testing.T) *int {
	calls := 0
	f.filer = recordBlocker(func(b Blocker) BlockerResult {
		calls++
		if b.Source != runReleaseIssue || b.Priority != "p0" || !strings.HasSuffix(b.Key, failedHead[:40]) ||
			!strings.Contains(b.Body.Markdown(), "Publish output") || !strings.Contains(b.Body.Markdown(), "**Done when:**") {
			t.Errorf("blocker = %+v, body %q", b, b.Body.Markdown())
		}
		return BlockerResult{Issue: 32}
	})
	f.api.Issues = append(f.api.Issues, githubtest.TestIssue{
		PostedIssue: githubtest.PostedIssue{Number: 32},
		State:       "OPEN",
		AuthorID:    githubtest.AppID,
	})
	return &calls
}

// Reject retries without the build reason, carrying a refusal's old input,
// classifying a retry again, and counting retries separately per step.
func TestReleaseFailureRetries(t *testing.T) {
	for _, tc := range []struct {
		name, job, answer, input string
		extraFinal               bool
	}{
		{name: "build", job: "Build", answer: "flake", input: "The publication step failed."},
		{name: "refusal", job: "Decide", answer: "environment"},
		{name: "candidate and final share a retry", job: "Build", answer: "flake", input: "The publication step failed.", extraFinal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := failedDispatch(CandidateStep, tc.job)
			f, key := seedDispatches(t, d)
			f.enableJudge()
			blockers := f.registerBlocker(t)
			f.judgePass(key) // Missing log falls back to the recorded job.
			f.judgePass(key)
			grant := f.judgeGrant(judge.Role)
			if grant.ResultContext == nil || grant.ResultContext.Refusal != (tc.job == "Decide") {
				t.Fatalf("refusal context = %+v", grant.ResultContext)
			}
			attempt, err := f.store.Attempt(t.Context(), grant.ID)
			if err != nil || !slices.Equal(attempt.Charged, []int{runReleaseIssue}) {
				t.Fatalf("attempt charges = %v, %v", attempt.Charged, err)
			}
			f.judgeResult(grant, measures.OutcomeDone, verdict(tc.answer))
			f.leases = controlplane.NewLeases(f.store, controlplane.LeaseConfig{Now: f.now})
			f.judgePass(key)
			f.judgePass(key)
			f.judgePass(key)
			if posts := f.api.Dispatches; len(posts) != 1 || posts[0].Inputs["retry"] != tc.input {
				t.Fatalf("dispatches = %+v, want one with retry input %q", posts, tc.input)
			} else if tc.input == "" {
				if _, ok := posts[0].Inputs["retry"]; ok {
					t.Fatalf("refusal carried a retry input: %+v", posts[0])
				}
			}

			var blockerIndex int
			if tc.extraFinal {
				final := failedDispatch(FinalStep, "Build")
				final.Create.ObjectID = 102
				rec, err := read(t.Context(), f.store, key)
				if err != nil {
					t.Fatal(err)
				}
				rec.Dispatches = append(rec.Dispatches, final)
				if err := rec.save(t.Context(), f.store, Working, "final dispatched"); err != nil {
					t.Fatal(err)
				}
				blockerIndex = 2
				f.judgePass(key)
				f.judgePass(key)
				f.judgeResult(f.judgeGrant(judge.Role), measures.OutcomeDone, verdict("environment"))
			} else if tc.job != "Decide" {
				f.api.WorkflowRuns[0].HeadSHA = failedHead
				f.api.WorkflowRuns[0].Status, f.api.WorkflowRuns[0].Conclusion = "completed", "failure"
				f.api.WorkflowJobs[101] = d.Jobs
				blockerIndex = 1
			}
			for range 6 {
				f.judgePass(key)
				if grants := f.syncReleaseRunner(); len(grants) != 0 {
					t.Fatalf("repeated run granted a lease: %+v", grants)
				}
			}
			if tc.job != "Decide" {
				d := f.release(Working).Dispatches[blockerIndex]
				if *blockers != 1 || d.Judgement.Blocker != 32 || d.Judgement.Followed != followedBlocker {
					t.Fatalf("blocker not recorded once: %+v, calls %d", d.Judgement, *blockers)
				}
			}
			if posts := f.api.Dispatches; len(posts) != 1 {
				t.Fatalf("repeatedly dispatched: %+v", posts)
			}
		})
	}
}

// Reject a stored spent verdict under an empty context and a second comment or
// close when the first response is lost. An observed close permits reopening.
func TestReleaseRefusalAbandonsOnce(t *testing.T) {
	f, key := seedDispatches(t, failedDispatch(FinalStep, "Decide"))
	f.enableJudge()
	f.judgePass(key)
	f.judgePass(key)
	f.api.LoseCommentResponse = true
	f.api.LosePatchResponse = runReleaseIssue
	f.judgeResult(f.judgeGrant(judge.Role), measures.OutcomeDone, verdict("spent"))
	f.advance(f.pass(key))
	f.prepared = &preparedJob{}
	if _, err := f.reconcile(t.Context(), key); err == nil {
		t.Fatal("expected the lost close response")
	}
	f.judgePass(key)
	rec := f.release(Abandoned)
	if rec.Abandonment == nil || !rec.Abandonment.Closed || rec.Abandonment.Version != runVersion {
		t.Fatalf("abandonment = %+v", rec.Abandonment)
	}
	if issue := f.api.Issues[1]; issue.State != "CLOSED" || issue.StateReason != "not_planned" {
		t.Fatalf("release issue state = %s, reason %s", issue.State, issue.StateReason)
	}
	f.api.Issues[1].State = "OPEN"
	f.judgePass(key)
	if comments := f.api.Comments[runReleaseIssue]; len(comments) != 1 || !strings.Contains(comments[0].Body, "The publication step failed.") {
		t.Fatalf("closing comments = %+v", comments)
	}
	count := 0
	for _, write := range f.api.Writes {
		if write == fmt.Sprintf("close-%d", runReleaseIssue) {
			count++
		}
	}
	if count != 1 || f.api.Issues[1].State != "OPEN" {
		t.Fatalf("close count %d, state %s", count, f.api.Issues[1].State)
	}
}

// Reject waiting forever for a comment that was never posted, or leaving
// a second comment when an earlier POST becomes visible after the close.
func TestReleaseAbandonmentRecoversBeforeCommentPost(t *testing.T) {
	f, key := seedDispatches(t)
	rec, err := read(t.Context(), f.store, key)
	if err != nil {
		t.Fatal(err)
	}
	rec.Abandonment = &Abandonment{Version: runVersion, Reason: "The tag is already taken."}
	if err := rec.save(t.Context(), f.store, Abandoned, "version abandoned"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	unsubscribe := f.store.Subscribe(func(saved controlplane.Key) {
		if saved == key {
			cancel()
		}
	})
	_, err = f.reconcile(ctx, key)
	unsubscribe()
	if err == nil {
		t.Fatal("expected interruption before posting the comment")
	}
	a := f.release(Abandoned).Abandonment
	if a.Comment.IntentAt.IsZero() || a.Comment.ObjectID != 0 || a.Closed || len(f.api.Writes) != 0 {
		t.Fatalf("state after interruption = %+v, writes %v", a, f.api.Writes)
	}
	for range 8 {
		f.advance(f.pass(key))
		a = f.release(Abandoned).Abandonment
		if a.Closed {
			break
		}
	}
	if !a.Closed || a.Comment.ObjectID == 0 || !slices.Equal(f.api.Writes, []string{"comment-8", "close-8"}) {
		t.Fatalf("abandonment after restart = %+v, writes %v", a, f.api.Writes)
	}
	comments := f.api.Comments[runReleaseIssue]
	stray := comments[0]
	stray.ID++
	f.api.Comments[runReleaseIssue] = append(comments, stray)
	f.pass(key)
	if comments := f.api.Comments[runReleaseIssue]; len(comments) != 1 || comments[0].ID != a.Comment.ObjectID {
		t.Fatalf("closing comments after the watch = %+v", comments)
	}
}

func TestReleaseInvalidOrStoppedJudgeFilesBlocker(t *testing.T) {
	for _, tc := range []struct {
		name, job, result string
		outcome           measures.Outcome
	}{
		{"spent on a build", "Build", verdict("spent"), measures.OutcomeDone},
		{"stopped", "Build", "", measures.OutcomeStopped},
		{"empty retry reason", "Build", strings.Replace(verdict("flake"), "The publication step failed.", "", 1), measures.OutcomeDone},
		{"blank abandonment reason", "Decide", strings.Replace(verdict("spent"), "The publication step failed.", ` \t \n `, 1), measures.OutcomeDone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, key := seedDispatches(t, failedDispatch(CandidateStep, tc.job))
			f.enableJudge()
			blockers := f.registerBlocker(t)
			f.judgePass(key)
			f.judgePass(key)
			f.judgeResult(f.judgeGrant(judge.Role), tc.outcome, tc.result)
			for range 6 {
				f.judgePass(key)
			}
			j := f.release(Working).Dispatches[0].Judgement
			if *blockers != 1 || j.Answer != "real" || j.Reason != judge.InvalidVerdict || j.Followed != followedBlocker || len(f.api.Dispatches) != 0 {
				t.Fatalf("invalid or stopped judgement: %+v, calls %d", j, *blockers)
			}
		})
	}
}

// Reject caching a spent profile with the numbered log or the judge brief.
func TestReleaseQueuedJudgementRefreshesProfile(t *testing.T) {
	for _, role := range []string{logread.Role, judge.Role} {
		t.Run(role, func(t *testing.T) {
			f, key := seedDispatches(t, failedDispatch(CandidateStep, "Build"))
			f.enableJudge()
			if role == logread.Role {
				f.api.JobLogs[failedJobID] = "failure from the log"
			}
			primary := agent.Profile{Harness: "fake", Model: "model", Effort: "default"}
			alternate := agent.Profile{Harness: "alternate", Model: "model", Effort: "default"}
			now := f.now()
			pacing, err := budget.New(f.store, &agent.Config{
				Roles:  map[string][]agent.Profile{role: {primary, alternate}},
				Models: map[string]string{"fake/model": "primary-model", "alternate/model": "alternate-model"},
				Prices: map[string]agent.Price{"primary-model": {Input: 2}, "alternate-model": {Input: 7}},
				Pools: map[string]agent.Pool{
					"primary": {Harness: primary.Harness, Limits: []agent.Limit{{Window: "session", Length: time.Hour, Anchor: now, Target: 90}}},
				},
			}, nil, budget.Config{Now: f.now})
			if err != nil {
				t.Fatal(err)
			}
			f.budget = pacing
			f.leases = controlplane.NewLeases(f.store, controlplane.LeaseConfig{Now: f.now, Admit: pacing.Admits})
			f.pass(key)
			if role == judge.Role {
				f.pass(key)
			}
			if f.prepared.job.Profile != primary.String() {
				t.Fatalf("prepared profile = %q, want %q", f.prepared.job.Profile, primary.String())
			}
			f.api.ListStatus[fmt.Sprintf("/repos/o/r/actions/runs/%d/artifacts", failedRunID)] = 503
			if err := pacing.RecordReading(t.Context(), "primary", now, agent.PlanUsage{
				Limits: []agent.LimitRow{{Window: "session", Used: 100, ResetsAt: now.Add(time.Hour)}},
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := pacing.Pass(t.Context()); err != nil {
				t.Fatal(err)
			}
			f.pass(key)
			answer, err := f.leases.Sync(t.Context(), "runner", controlplane.SyncReport{
				Labels:    []string{primary.Harness, alternate.Harness},
				FreeSlots: map[string]int{"agent": 1},
			})
			if err != nil || len(answer.Granted) != 1 {
				t.Fatalf("grants = %+v, %v", answer.Granted, err)
			}
			grant := answer.Granted[0]
			attempt, err := f.store.Attempt(t.Context(), grant.ID)
			if err != nil || grant.Role != role || grant.Profile != alternate.String() ||
				attempt.Rates["alternate-model"].Input != 7 || len(attempt.Rates) != 1 {
				t.Fatalf("grant profile = %q, rates %v, err %v", grant.Profile, attempt.Rates, err)
			}
			if role == logread.Role && len(f.api.LogReads) != 1 ||
				role == judge.Role && !strings.Contains(grant.Brief, "The run kept no artifacts.") {
				t.Fatalf("queued job reread evidence, brief %q, log reads %v", grant.Brief, f.api.LogReads)
			}
		})
	}
}

// Reject a brief too large to grant, even when all listed artifacts are expired.
func TestReleaseJudgeBoundsArtifactInventory(t *testing.T) {
	f, key := seedDispatches(t, failedDispatch(CandidateStep, "Build"))
	f.enableJudge()
	for i := range 5000 {
		f.api.WorkflowArtifacts[failedRunID] = append(f.api.WorkflowArtifacts[failedRunID], github.WorkflowArtifact{
			ID:      int64(i + 1),
			Name:    fmt.Sprintf("artifact-%04d-%s", i, strings.Repeat("a", 220)),
			Expired: true,
		})
	}
	f.api.PageSize = 100
	f.pass(key)
	f.pass(key)
	grant := f.judgeGrant(judge.Role)
	if len(grant.Brief)+apitransport.LeaseFilesSize(grant.Files) >= apitransport.MaxMessageSize ||
		!strings.Contains(grant.Brief, "artifact-0000-") || !strings.Contains(grant.Brief, "more artifacts omitted to fit the brief") ||
		strings.Contains(grant.Brief, "artifact-4999-") {
		t.Fatalf("artifact inventory was not bounded with an omission note, brief has %d bytes", len(grant.Brief))
	}
}

func TestReleaseFailureDoesNotRetryMovedBranch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		queued bool
	}{{name: "before queuing"}, {name: "after queuing", queued: true}} {
		t.Run(tc.name, func(t *testing.T) {
			f, key := seedDispatches(t, failedDispatch(CandidateStep, "Build"))
			f.enableJudge()
			f.judgePass(key)
			f.judgePass(key)
			f.judgeResult(f.judgeGrant(judge.Role), measures.OutcomeDone, verdict("flake"))
			wantDispatches := 1
			if tc.queued {
				f.judgePass(key)
				wantDispatches++
			}
			f.api.BranchHeads[runRef] = "moved"
			f.judgePass(key)
			f.judgePass(key)
			rec := f.release(Working)
			if len(rec.Dispatches) != wantDispatches || rec.Dispatches[wantDispatches-1].Judgement.Followed != followedSuperseded ||
				len(f.api.Dispatches) != 0 {
				t.Fatalf("moved branch outcome = %+v, posts %v", rec.Dispatches, f.api.Dispatches)
			}
		})
	}
}

func TestReleaseCutDecideJobIsNotARefusal(t *testing.T) {
	f, key := seedDispatches(t, failedDispatch(CutStep, "Decide"))
	f.enableJudge()
	f.judgePass(key)
	if grants := f.syncReleaseRunner(); len(grants) != 0 {
		t.Fatalf("release publish loop judged a cut: %+v", grants)
	}
	cfg, _, _ := f.store.Target()
	rec, err := read(t.Context(), f.store, key)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := f.stepRunJudgement(t.Context(), cfg, &rec, 0, false, true); err != nil {
			t.Fatal(err)
		}
	}
	grant := f.judgeGrant(judge.Role)
	if grant.ResultContext == nil || grant.ResultContext.Refusal {
		t.Fatalf("cut judgement context = %+v", grant.ResultContext)
	}
	f.judgeResult(grant, measures.OutcomeDone, verdict("spent"))
	if _, err := f.stepRunJudgement(t.Context(), cfg, &rec, 0, false, true); err != nil {
		t.Fatal(err)
	}
	if judgement := rec.Dispatches[0].Judgement; judgement.Answer != "real" || judgement.Followed != "" {
		t.Fatalf("cut judgement = %+v", judgement)
	}
}

func TestReleaseJudgeEvidenceAndHold(t *testing.T) {
	earlier := failedDispatch(CandidateStep, "Build")
	earlier.Create.ObjectID, earlier.Conclusion, earlier.RunHead = 19, "success", "earlier-head"
	f, key := seedDispatches(t, earlier, failedDispatch(FinalStep, "Build"))
	f.enableJudge()
	f.api.JobLogs[failedJobID] = "first line\nselected line\n"
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	entry, err := writer.Create("lane/result.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = entry.Write([]byte("qualification output"))
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	f.api.WorkflowArtifacts[failedRunID] = []github.WorkflowArtifact{
		{ID: 1, Name: "expired", Expired: true},
		{ID: 2, Name: "build-evidence", Size: int64(archive.Len())},
	}
	f.api.ArtifactArchives[2] = archive.Bytes()
	f.api.PageSize = 1
	f.api.CheckRuns[failedHead] = []github.MergeCheckRun{{ID: failedJobID, Name: "Build", Conclusion: "success"}}
	f.api.Patches["earlier-head..."+failedHead] = []github.ComparedFile{{Filename: "release.txt", Patch: "+change"}}

	f.pass(key)
	f.pass(key)
	reader := f.judgeGrant(logread.Role)
	if len(f.api.LogReads) != 1 {
		t.Fatalf("waiting reader downloaded log %d times", len(f.api.LogReads))
	}
	f.label(runReleaseIssue, maintainer)
	f.judgeResult(reader, measures.OutcomeDone, `{"lines":["2"]}`)
	f.pass(key)
	if grants := f.syncReleaseRunner(); len(grants) != 0 {
		t.Fatalf("held release granted %+v", grants)
	}
	if cut := f.release(Held).Dispatches[1].Judgement.Cuts[0]; !slices.Equal(cut.Lines, []string{"selected line"}) {
		t.Fatalf("held release did not save finished reader: %+v", cut)
	}
	f.label(runReleaseIssue, 0)
	f.pass(key)
	f.pass(key)
	f.label(runReleaseIssue, maintainer)
	f.pass(key)
	if grants := f.syncReleaseRunner(); len(grants) != 0 {
		t.Fatalf("held release granted waiting judge demand: %+v", grants)
	}
	f.label(runReleaseIssue, 0)
	f.pass(key)
	grant := f.judgeGrant(judge.Role)
	if !strings.Contains(grant.Brief, "Same job passed elsewhere on this commit: false") ||
		!strings.Contains(grant.Brief, "selected line") || strings.Contains(grant.Brief, "first line") ||
		!strings.Contains(grant.Brief, "Publish output") || !strings.Contains(grant.Brief, "lane/result.txt") ||
		!strings.Contains(grant.Brief, "Expired.") || string(grant.Files["evidence-1.txt"]) != "qualification output" ||
		!strings.Contains(string(grant.Files["change.diff"]), "+change") ||
		!slices.Equal(f.api.ArtifactReads, []int64{2}) {
		t.Fatalf("judge brief %q, files %v, artifact reads %v", grant.Brief, grant.Files, f.api.ArtifactReads)
	}
}

// Rejects pausing a filing on the very hold the filing must resolve.
func TestReleaseBlockerContinuesWhileHeld(t *testing.T) {
	d := failedDispatch(FinalStep, "Build")
	d.Judgement = &RunJudgement{Answer: "real", Reason: "Build defect"}
	f, key := seedDispatches(t, d)
	f.enableJudge()
	calls := 0
	f.filer = recordBlocker(func(Blocker) BlockerResult {
		calls++
		if calls == 1 {
			f.label(runReleaseIssue, githubtest.AppID)
		}
		return BlockerResult{Refused: calls == 3}
	})
	f.judgePass(key)
	f.judgePass(key)
	f.judgePass(key)
	if j := f.release(Held).Dispatches[0].Judgement; calls != 2 || j.Followed != "" {
		t.Fatalf("in-progress filing: calls %d, judgement %+v", calls, j)
	}
	f.label(runReleaseIssue, 0)
	f.judgePass(key)
	f.judgePass(key)
	if j := f.release(Working).Dispatches[0].Judgement; calls != 3 || j.Followed != followedBlocker || j.Blocker != 0 {
		t.Fatalf("refused filing: calls %d, judgement %+v", calls, j)
	}
}
