package workitem

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/heads"
	"github.com/katl-dev/orchestrator/controlplane/logread"
	"github.com/katl-dev/orchestrator/internal/apiserver"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/apitransport/apitest"
	"github.com/katl-dev/orchestrator/review"
)

const ciConfig = `
[gates.ci]
checks = [{base = "*", name = "CI"}]
timeout = "1h"
`

func (f *fixture) openCIHead() {
	f.reconciler.now = func() time.Time { return f.now }
	f.repo.prs = []github.PR{{Number: 24, State: "OPEN", HeadOID: "ci-head", BaseRef: "main", Author: github.Actor{ID: botAccount}}}
}

func (f *fixture) approveCIHead() {
	f.t.Helper()
	if err := RecordReview(f.t.Context(), f.store, issueNumber, Review{Generation: 1, Head: f.repo.prs[0].HeadOID, Verdict: review.Approve}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) ciFacts(item itemRecord) Facts {
	f.t.Helper()
	cfg, _, _ := f.store.Target()
	facts, err := f.observe(f.t.Context(), f.key, item, cfg, false)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.observeChecks(f.t.Context(), f.key, cfg, Branch(item.Issue), item.Checks, &facts); err != nil {
		f.t.Fatal(err)
	}
	return facts
}

// An approval must wait for CI. After CI passes, only verified nits hold
// readiness, even when the review has follow-ups or refuted findings.
func TestCIGateApprovalNitSettlement(t *testing.T) {
	for _, tc := range []struct {
		name, found, checks string
		phase               Phase
		pr                  int
		head                string
	}{
		{name: "no findings", phase: ReadyToMerge, pr: 42, head: "head"},
		{name: "follow-up only", found: foundDefect, checks: confirmedDefect, phase: ReadyToMerge, pr: 42, head: "head"},
		{name: "refuted only", found: foundDefect, checks: `{"checks":[` + refutedDefect + `]}`, phase: ReadyToMerge, pr: 42, head: "head"},
		{name: "verified nit", found: foundNit, checks: `{"checks":[` + confirmedNit + `]}`, phase: MakeNits},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupReview(t, ciConfig)
			f.repo.checkRuns = []github.MergeCheckRun{{ID: 7, Name: "CI", AppSlug: "github-actions", Status: "queued"}}
			if tc.found == "" {
				f.approveHead()
			} else {
				_, c := f.beginRound(1, tc.found)
				f.endReview(c, tc.checks)
				f.reviewPass()
			}
			f.pass()
			f.requireMergeState(WaitChecks, 0, "")

			f.repo.checkRuns[0].Status = "completed"
			f.repo.checkRuns[0].Conclusion = "success"
			f.pass()
			f.requireMergeState(tc.phase, tc.pr, tc.head)
		})
	}
}

// Rejects accepting another App's result, taking an older failure over a
// queued rerun, holding review, and refusing a success after the timeout.
func TestCIGateWaitsWithoutHoldingReview(t *testing.T) {
	f := setup(t, ciConfig)
	f.openCIHead()
	f.repo.checkRuns = []github.MergeCheckRun{
		{ID: 41, Name: "CI", AppSlug: "github-actions", Conclusion: "failure"},
		{ID: 44, Name: "CI", AppSlug: "impostor", Conclusion: "failure"},
		{ID: 42, Name: "CI", AppSlug: "github-actions", Status: "queued"},
		{ID: 43, Name: "CI", AppSlug: "impostor", Conclusion: "success"},
	}
	wait, err := f.reconcile(t.Context(), f.key)
	if err != nil || wait <= 0 {
		t.Fatalf("requeue delay = %s, error %v", wait, err)
	}
	before := f.repo.checkReads
	if _, _, err := f.mergeReady(t.Context(), f.key); err != nil || f.repo.checkReads != before {
		t.Fatalf("merge readiness read an unapproved head's checks: %v", err)
	}
	f.approveCIHead()
	f.pass()
	f.noGrant()
	waiting, item := f.phase(WaitChecks)
	if len(item.Checks.Gates) != 1 || item.Checks.Gates[0].RunID != 42 || item.Checks.Gates[0].Result != ciWait {
		t.Fatalf("check wait = %+v", item.Checks)
	}
	attempts, err := f.store.WorkItemAttempts(t.Context(), f.key.ID)
	if err != nil || len(attempts) != 0 {
		t.Fatalf("attempts while waiting = %+v, %v", attempts, err)
	}
	holds, err := decisions.ListHolds(t.Context(), f.store)
	if err != nil || len(holds) != 0 {
		t.Fatalf("holds while waiting = %+v, %v", holds, err)
	}
	asks, err := decisions.ListDecisions(t.Context(), f.store)
	if err != nil || len(asks) != 0 {
		t.Fatalf("decisions while waiting = %+v, %v", asks, err)
	}
	f.pass()
	unchanged, _ := f.phase(WaitChecks)
	if unchanged.Revision != waiting.Revision {
		t.Fatal("unchanged check wait wrote a new revision")
	}

	f.repo.checkRuns[2].Conclusion = "cancelled"
	f.pass()
	f.phase(WaitChecks)
	f.noGrant()

	// A resync after a missed webhook sees the late success and the same
	// approval, so the head becomes ready.
	f.now = f.now.Add(2 * time.Hour)
	activityReads := f.repo.activityReads
	f.repo.checkRuns = append(f.repo.checkRuns, github.MergeCheckRun{
		ID:         45,
		Name:       "CI",
		AppSlug:    "github-actions",
		Conclusion: "success",
		URL:        "https://example.test/check/45",
	})
	f.pass()
	_, item = f.phase(ReadyToMerge)
	f.noGrant()
	if f.repo.activityReads != activityReads {
		t.Fatal("concluded check depended on the activity feed")
	}
	if len(item.Checks.Gates) != 1 || item.Checks.Gates[0].URL != "https://example.test/check/45" || item.Checks.Gates[0].Result != ciPass {
		t.Fatalf("head evidence = %+v", item.Checks)
	}
	if pr, head, err := f.mergeReady(t.Context(), f.key); err != nil || pr != 24 || head != "ci-head" {
		t.Fatalf("merge readiness = %d %q, %v", pr, head, err)
	}

	// The merge path repeats the read instead of taking the stored pass.
	before = f.repo.checkReads
	f.repo.checkRuns[4].Conclusion = "cancelled"
	f.repo.checkErr = errors.New("checks read failed")
	if _, _, err := f.mergeReady(t.Context(), f.key); err == nil || f.repo.checkReads != before+1 {
		t.Fatalf("merge readiness did not propagate the live check read: %v", err)
	}

	t.Run("readiness sees stored runner pass without admission", func(t *testing.T) {
		f := setupRunnerGate(t, runnerGatePaths, "shell")
		ctx := t.Context()
		if err := RecordReview(ctx, f.store, issueNumber, Review{Generation: 1, Head: initialGateHead, Verdict: review.Approve}); err != nil {
			t.Fatal(err)
		}
		f.run(initialGateHead, "vm", "pass")
		r := reconciler{store: f.store, repo: f.client, issues: &fakeRepository{state: "OPEN"}, now: time.Now}
		if pr, head, err := r.mergeReady(ctx, f.key); err != nil || pr != f.api.pr || head != initialGateHead {
			t.Fatalf("merge readiness = %d %q, %v, want %d %q", pr, head, err, f.api.pr, initialGateHead)
		}
	})
}

// The fake API refuses check writes while the controller records the link.
func TestCIGateRecordsGitHubEvidenceWithoutWritingACheck(t *testing.T) {
	f := setup(t, ciConfig)
	f.openCIHead()
	f.approveCIHead()
	const link = "https://example.test/runs/45"
	api := &gateAPI{
		issue: issueNumber,
		pr:    f.repo.prs[0].Number,
		t:     t,
		state: "OPEN",
		base:  "main",
		head:  f.repo.prs[0].HeadOID,
		checkRuns: []map[string]any{{
			"id":         45,
			"name":       "CI",
			"html_url":   link,
			"conclusion": "success",
			"app":        map[string]any{"slug": "github-actions"},
		}},
	}
	f.reconciler = newReconciler(f.store, f.leases, f.budget, newGateClient(t, api), f.repo, fakeMaterial(true), nil)
	f.pass()
	_, item := f.phase(ReadyToMerge)
	if item.Checks.Head != api.head || len(item.Checks.Gates) != 1 || item.Checks.Gates[0].URL != link {
		t.Fatalf("head evidence = %+v", item.Checks)
	}
	assertPublished := func(link string) {
		api.mu.Lock()
		defer api.mu.Unlock()
		if len(api.comments) != 1 || !strings.Contains(api.comments[0]["body"].(string), "[check run]("+link+")") {
			t.Fatalf("published evidence = %+v", api.comments)
		}
	}
	assertPublished(link)
	const updatedLink = "https://example.test/runs/46"
	api.mu.Lock()
	api.checkRuns[0]["html_url"] = updatedLink
	api.mu.Unlock()
	f.pass()
	assertPublished(updatedLink)
}

// Rejects treating an action-required conclusion as a pending job.
func TestCIGateActionRequiredErrorsImmediately(t *testing.T) {
	f := setup(t, ciConfig)
	f.openCIHead()
	f.repo.checkRuns = []github.MergeCheckRun{{ID: 1, Name: "CI", AppSlug: "github-actions", Conclusion: "action_required"}}
	f.pass()
	f.phase(ToFix)
	grant := f.grant(implementer, 1)
	if !strings.Contains(grant.Brief, "Check concluded action_required.") || len(grant.Files) != 0 {
		t.Fatalf("action-required brief = %q, files = %d", grant.Brief, len(grant.Files))
	}
}

// Rejects using the first observation or an unrelated activity entry as the
// push time, including after downtime with a check already overdue.
func TestCIGateTimesOutOnFirstObservationAfterPushDeadline(t *testing.T) {
	f := setup(t, ciConfig)
	f.openCIHead()
	head := f.repo.prs[0].HeadOID
	ref := "refs/heads/" + Branch(issueNumber)
	pushedAt := f.now.Add(-2 * time.Hour).UTC()
	api := &gateAPI{
		issue: issueNumber,
		pr:    f.repo.prs[0].Number,
		t:     t,
		state: "OPEN",
		base:  "main",
		head:  head,
		checkRuns: []map[string]any{{
			"id":     45,
			"name":   "CI",
			"status": "queued",
			"app":    map[string]any{"slug": "github-actions"},
		}},
		activity: []map[string]any{
			{"ref": "refs/heads/other", "after": head, "activity_type": "push", "timestamp": f.now},
			{"ref": ref, "after": head, "activity_type": "pr_merge", "timestamp": f.now},
			{"ref": ref, "after": head, "activity_type": "force_push", "timestamp": pushedAt},
		},
	}
	f.reconciler = newReconciler(f.store, f.leases, f.budget, newGateClient(t, api), f.repo, fakeMaterial(true), nil)
	f.reconciler.now = func() time.Time { return f.now }
	f.pass()
	_, item := f.phase(ToFix)
	const problem = "No concluded check within 1h0m0s of the head's push."
	if !item.Checks.PushedAt.Equal(pushedAt) || len(item.Checks.Gates) != 1 ||
		item.Checks.Gates[0].Result != ciError || item.Checks.Gates[0].Problem != problem {
		t.Fatalf("timed-out check = %+v", item.Checks)
	}
	grant := f.grant(implementer, 1)
	if !strings.Contains(grant.Brief, problem) || len(grant.Files) != 0 {
		t.Fatalf("timeout brief = %q, files = %d", grant.Brief, len(grant.Files))
	}
}

// Rejects waiting indefinitely for an unavailable activity entry, resetting
// the fallback clock on restart, or leaving it attached to a superseded head.
func TestCIGateTimeoutSurvivesReconcilerRestart(t *testing.T) {
	for _, conclusion := range []string{"", "cancelled"} {
		t.Run("conclusion="+conclusion, func(t *testing.T) {
			f := setup(t, ciConfig)
			f.openCIHead()
			start := f.now
			if conclusion != "" {
				f.repo.checkRuns = []github.MergeCheckRun{{ID: 2, Name: "CI", AppSlug: "github-actions", Conclusion: conclusion}}
			}
			f.pass()
			_, item := f.phase(WaitChecks)
			if !item.Checks.FirstObservedAt.Equal(start) || !item.Checks.PushedAt.IsZero() {
				t.Fatalf("fallback clock = %+v, want first observation %v", item.Checks, start)
			}
			f.noGrant()
			f.now = f.now.Add(time.Hour)
			f.reconciler = newReconciler(f.store, f.newLeases(), f.budget, f.repo, f.repo, fakeMaterial(true), nil)
			f.reconciler.now = func() time.Time { return f.now }
			f.pass()
			_, item = f.phase(ToFix)
			if !item.Checks.FirstObservedAt.Equal(start) || !item.Checks.PushedAt.IsZero() || item.Checks.Gates[0].Result != ciError {
				t.Fatalf("timed-out check = %+v", item.Checks)
			}
			grant := f.grant(implementer, 1)
			for _, want := range []string{"## Failed checks", "CI gate", "could not run", "No concluded check within 1h0m0s of first observing this head."} {
				if !strings.Contains(grant.Brief, want) {
					t.Errorf("fix brief missing %q: %s", want, grant.Brief)
				}
			}
			if len(grant.Files) != 0 {
				t.Fatal("timeout lease carried a log")
			}

			f.now = f.now.Add(time.Minute)
			f.repo.prs[0].HeadOID = "next-head"
			f.pass()
			_, item = f.phase(AtWork)
			if item.Checks.Head != "next-head" || !item.Checks.FirstObservedAt.Equal(f.now) ||
				!item.Checks.PushedAt.IsZero() || len(item.Checks.Gates) != 0 {
				t.Fatalf("busy item preserved old head clock or evidence: %+v", item.Checks)
			}
		})
	}
}

// Rejects using an older push when the branch returns to a previously
// observed commit and the activity feed has yet to show the return.
func TestCIGateTimeoutOnRepushedHead(t *testing.T) {
	for _, showInterveningPush := range []bool{true, false} {
		name := "activity includes intervening push"
		if !showInterveningPush {
			name = "activity omits intervening push"
		}
		t.Run(name, func(t *testing.T) {
			f := setup(t, ciConfig)
			f.openCIHead()
			pr := &f.repo.prs[0]
			original := pr.HeadOID
			ref := "refs/heads/" + Branch(issueNumber)
			oldPush := github.Activity{Ref: ref, After: original, Type: controlplane.ActivityPush, Timestamp: f.now}
			f.repo.checkRuns = []github.MergeCheckRun{{ID: 1, Name: "CI", AppSlug: "github-actions", Conclusion: "success"}}
			f.pass()

			f.now = f.now.Add(2 * time.Hour)
			pr.HeadOID = "intervening-head"
			f.pass()
			f.repo.activity = []github.Activity{oldPush}
			if showInterveningPush {
				intervening := github.Activity{Ref: ref, After: pr.HeadOID, Type: controlplane.ActivityPush, Timestamp: f.now}
				f.repo.activity = append([]github.Activity{intervening}, oldPush)
			}

			f.now = f.now.Add(2 * time.Minute)
			pushedAt := f.now.Add(-time.Minute)
			pr.HeadOID = original
			f.repo.checkRuns = append(f.repo.checkRuns, github.MergeCheckRun{ID: 2, Name: "CI", AppSlug: "github-actions", Status: "queued"})
			f.pass()
			_, item := f.phase(WaitChecks)
			if !item.Checks.PushedAt.IsZero() || !item.Checks.FirstObservedAt.Equal(f.now) {
				t.Fatalf("head clock from stale activity = %+v", item.Checks)
			}
			f.noGrant()

			f.repo.activity = append([]github.Activity{{
				Ref:       ref,
				After:     original,
				Type:      controlplane.ActivityForcePush,
				Timestamp: pushedAt,
			}}, f.repo.activity...)
			f.pass()
			_, item = f.phase(WaitChecks)
			if !item.Checks.PushedAt.Equal(pushedAt) {
				t.Fatalf("head clock after activity caught up = %+v", item.Checks)
			}
			f.now = pushedAt.Add(time.Hour)
			f.pass()
			f.phase(ToFix)
			grant := f.grant(implementer, 1)
			if !strings.Contains(grant.Brief, "No concluded check within 1h0m0s of the head's push.") {
				t.Fatalf("timeout brief = %q", grant.Brief)
			}
		})
	}
}

// Rejects reporting superseded jobs or another suite, downloading logs again
// while waiting for a runner, and dropping large logs instead of their heads.
func TestCIGateFailureStartsFixWithReportAndLogs(t *testing.T) {
	f := setup(t, ciConfig)
	f.openCIHead()
	f.repo.checkRuns = []github.MergeCheckRun{
		{ID: 1, Name: "CI", AppSlug: "github-actions", SuiteID: 7, Conclusion: "failure", Title: "Tests failed"},
		{ID: 2, Name: "Build / linux", AppSlug: "github-actions", SuiteID: 7, Conclusion: "failure"},
		{ID: 3, Name: "Integration", AppSlug: "github-actions", SuiteID: 7, Conclusion: "timed_out"},
		{ID: 4, Name: "Passed on rerun", AppSlug: "github-actions", SuiteID: 7, Conclusion: "failure"},
		{ID: 5, Name: "Passed on rerun", AppSlug: "github-actions", SuiteID: 7, Conclusion: "success"},
		{ID: 6, Name: "Other suite", AppSlug: "github-actions", SuiteID: 8, Conclusion: "failure"},
		{ID: 7, Name: "Lint", AppSlug: "github-actions", SuiteID: 7, Conclusion: "failure"},
	}
	compileEnd := "compiler failure\n"
	integrationEnd := "\x1b[31mrequest timed out\x1b[0m\n"
	f.repo.jobLogs = map[int64][]byte{
		1: []byte("aggregate failure\n"),
		2: []byte(strings.Repeat("compile output\n", 50000) + compileEnd),
		3: []byte(strings.Repeat("integration output\n", 50000) + integrationEnd),
	}
	f.repo.annotations = map[int64]*github.CheckAnnotation{
		2: {Path: "src.go", Line: 18, Message: "compiler annotation"},
	}
	f.pass()
	f.pass()
	f.phase(ToFix)
	if !slices.Equal(f.repo.jobLogReads, []int64{2, 1, 3, 7}) {
		t.Fatalf("log reads = %v", f.repo.jobLogReads)
	}
	grant := f.grant(implementer, 1)
	for _, want := range []string{
		"## Failed checks",
		"Gate ci, check CI (failure)",
		"Tests failed",
		"Build / linux (src.go:18)",
		"compiler annotation",
		"request timed out",
		"Lint\nJob log unavailable.",
		"Full log: /out/ci-1-Build---linux.log, /out/ci-2-CI.log, /out/ci-3-Integration.log",
	} {
		if !strings.Contains(grant.Brief, want) {
			t.Errorf("fix brief missing %q: %s", want, grant.Brief)
		}
	}
	for _, unwanted := range []string{"Passed on rerun", "Other suite", "\x1b[31m", "compiler failure"} {
		if strings.Contains(grant.Brief, unwanted) {
			t.Errorf("fix brief contains %q: %s", unwanted, grant.Brief)
		}
	}
	if err := apitransport.ValidateLeaseFiles(grant.Files); err != nil {
		t.Fatal(err)
	}
	first, small, last := grant.Files["ci-1-Build---linux.log"], grant.Files["ci-2-CI.log"], grant.Files["ci-3-Integration.log"]
	if len(grant.Files) != 3 || !bytes.Equal(small, f.repo.jobLogs[1]) || len(first) == 0 || len(first) != len(last) ||
		!bytes.HasSuffix(first, []byte(compileEnd)) || !bytes.HasSuffix(last, []byte(integrationEnd)) {
		t.Fatalf("lease log sizes = %d, %d, %d; %d files", len(first), len(small), len(last), len(grant.Files))
	}
}

// Rejects sizing logs against just the files field, or dropping brief text,
// whole logs, or log tails to fit a production sync reply.
func TestCIGateLargeFixLeaseFitsSyncReply(t *testing.T) {
	f := setup(t, ciConfig)
	f.openCIHead()
	pr := &f.repo.prs[0]
	pr.Number = 42
	var comments []string
	for i := range 9 {
		comments = append(comments, fmt.Sprintf("Comment %d\n%s", i, strings.Repeat("context\n", 7680)))
	}
	client := materialClient(t, comments...)
	f.repo.issueAuthor = github.Actor{ID: 7}
	f.material = admission.New(github.NewCache(client, nil, nil), client, heads.New(f.store, client), []int64{7})
	if err := f.store.RecordBranchActivity(t.Context(), []controlplane.ActivityEntry{{
		ID:      1,
		ActorID: 7,
		Ref:     "refs/heads/" + Branch(issueNumber),
		After:   pr.HeadOID,
		Type:    controlplane.ActivityPush,
	}}); err != nil {
		t.Fatal(err)
	}
	f.repo.checkRuns = []github.MergeCheckRun{
		{ID: 1, Name: "CI", AppSlug: "github-actions", SuiteID: 7, Conclusion: "failure"},
		{ID: 2, Name: "Build", AppSlug: "github-actions", SuiteID: 7, Conclusion: "failure"},
		{ID: 3, Name: "Test", AppSlug: "github-actions", SuiteID: 7, Conclusion: "failure"},
	}
	history := strings.Repeat("history\n", apitransport.MaxLeaseFilesSize/4)
	f.repo.jobLogs = map[int64][]byte{
		1: []byte("aggregate failure\n"),
		2: []byte(history + "build failed\n"),
		3: []byte(history + "test failed\n"),
	}
	f.pass()
	f.phase(ToFix)

	server, err := apiserver.NewServer("maintainer-token", map[string]string{"worker": "runner-token"},
		func() (*controlplane.Store, error) { return f.store, nil }, func() *controlplane.Leases { return f.leases })
	if err != nil {
		t.Fatal(err)
	}
	api := apiv1.NewAPIClient(apitest.Connect(t, server))
	ctx := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer runner-token")
	held := strings.Repeat("closed-work", 10<<10)
	reply, err := api.Sync(ctx, &apiv1.SyncRequest{
		WorkItems: []string{held},
		Labels:    []string{"fixture"},
		FreeSlots: map[string]int32{"agent": 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(reply.GetGranted()) != 1 || !slices.Equal(reply.GetReleased(), []string{held}) || proto.Size(reply) > apitransport.MaxMessageSize {
		t.Fatalf("sync granted %d leases and released %d items in %d bytes", len(reply.GetGranted()), len(reply.GetReleased()), proto.Size(reply))
	}
	grant := reply.GetGranted()[0]
	if grant.GetRole() != implementer || grant.GetGeneration() != 1 ||
		!strings.Contains(grant.GetBrief(), "Full log: /out/ci-1-Build.log, /out/ci-2-CI.log, /out/ci-3-Test.log") {
		t.Fatalf("grant role = %s, generation = %d, or brief missing failed job log paths", grant.GetRole(), grant.GetGeneration())
	}
	for i, comment := range comments {
		if !strings.Contains(grant.GetBrief(), comment) {
			t.Errorf("grant brief lost admitted comment %d", i)
		}
	}
	files := grant.GetFiles()
	build, test := files["ci-1-Build.log"], files["ci-3-Test.log"]
	if len(files) != 3 || !bytes.Equal(files["ci-2-CI.log"], f.repo.jobLogs[1]) || len(build) != len(test) ||
		!bytes.HasSuffix(build, []byte("build failed\n")) || !bytes.HasSuffix(test, []byte("test failed\n")) {
		t.Fatalf("unexpected log tails with lengths %d, %d, %d", len(build), len(files["ci-2-CI.log"]), len(test))
	}
	files["ci-1-Build.log"], files["ci-3-Test.log"] = append(build, 'x'), append(test, 'x')
	if proto.Size(reply) <= apitransport.MaxMessageSize {
		t.Fatal("longer common log tails would still fit the sync reply")
	}
}

// Rejects retrying a fix round indefinitely when the signed log download
// times out, and giving each job download a fresh deadline.
func TestCIGateLogDeadlineStillLeasesFix(t *testing.T) {
	f := setup(t, ciConfig)
	f.openCIHead()
	f.repo.checkRuns = []github.MergeCheckRun{
		{ID: 1, Name: "CI", AppSlug: "github-actions", SuiteID: 7, Conclusion: "failure"},
		{ID: 2, Name: "Slow job", AppSlug: "github-actions", SuiteID: 7, Conclusion: "failure"},
	}
	f.repo.annotations = map[int64]*github.CheckAnnotation{
		2: {Path: "src.go", Line: 18, Message: "slow job annotation"},
	}
	var deadline time.Time
	f.repo.readJobLog = func(ctx context.Context, id int64, _ int) ([]byte, error) {
		got, ok := ctx.Deadline()
		if !ok || time.Until(got) > logread.DownloadBudget {
			t.Fatalf("download deadline = %v", got)
		}
		if id == 1 {
			deadline = got
			return []byte("finished log\n"), nil
		}
		if !got.Equal(deadline) {
			t.Fatalf("second deadline = %v, want %v", got, deadline)
		}
		return nil, context.DeadlineExceeded
	}
	f.pass()
	f.pass()
	f.phase(ToFix)
	if !slices.Equal(f.repo.jobLogReads, []int64{1, 2}) {
		t.Fatalf("log reads = %v", f.repo.jobLogReads)
	}
	grant := f.grant(implementer, 1)
	if !strings.Contains(grant.Brief, "Slow job (src.go:18)\nJob log unavailable within the download deadline. slow job annotation") ||
		!strings.Contains(grant.Brief, "Full log: /out/ci-1-CI.log") ||
		len(grant.Files) != 1 || string(grant.Files["ci-1-CI.log"]) != "finished log\n" {
		t.Fatalf("fix brief = %q, files = %v", grant.Brief, grant.Files)
	}
}

// Rejects spending the shared log download budget while reading annotations.
func TestCIGateSlowAnnotationStillLeasesLaterJobLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, ciConfig)
		f.openCIHead()
		f.repo.checkRuns = []github.MergeCheckRun{
			{ID: 1, Name: "CI", AppSlug: "github-actions", SuiteID: 7, Conclusion: "failure"},
			{ID: 2, Name: "Later job", AppSlug: "github-actions", SuiteID: 7, Conclusion: "failure"},
		}
		f.repo.readAnnotation = func(id int64) {
			if id == 1 {
				synctest.Sleep(logread.DownloadBudget + time.Second)
			}
		}
		f.repo.jobLogs = map[int64][]byte{1: []byte("first log\n"), 2: []byte("later log\n")}
		f.pass()
		grant := f.grant(implementer, 1)
		if !strings.Contains(grant.Brief, "Full log: /out/ci-1-CI.log, /out/ci-2-Later-job.log") ||
			len(grant.Files) != 2 || !bytes.Equal(grant.Files["ci-2-Later-job.log"], f.repo.jobLogs[2]) {
			t.Fatalf("fix brief = %q, files = %v", grant.Brief, grant.Files)
		}
	})
}

// Rejects duplicating a suite's diagnostics and splitting the log budget
// between duplicate copies when two gates fail in that suite.
func TestCIGatesShareFailedSuiteEvidence(t *testing.T) {
	f := setup(t, ciConfig, `
[gates.other]
checks = [{base = "*", name = "Other CI"}]
timeout = "1h"
`)
	f.openCIHead()
	f.repo.checkRuns = []github.MergeCheckRun{
		{ID: 1, Name: "CI", AppSlug: "github-actions", SuiteID: 7, Conclusion: "failure", Title: "CI failed"},
		{ID: 2, Name: "Other CI", AppSlug: "github-actions", SuiteID: 7, Conclusion: "failure", Title: "Other gate failed"},
		{ID: 3, Name: "Build", AppSlug: "github-actions", SuiteID: 7, Conclusion: "failure"},
	}
	const lastLine = "build log ends here\n"
	f.repo.jobLogs = map[int64][]byte{3: []byte(strings.Repeat("x", apitransport.MaxLeaseFilesSize) + lastLine)}
	f.repo.annotations = map[int64]*github.CheckAnnotation{3: {Message: "build annotation"}}
	f.pass()
	grant := f.grant(implementer, 1)
	if !slices.Equal(f.repo.jobLogReads, []int64{3, 1, 2}) || len(grant.Files) != 1 {
		t.Fatalf("downloaded %v, attached %d files", f.repo.jobLogReads, len(grant.Files))
	}
	log := grant.Files["ci-1-Build.log"]
	if len(log) <= apitransport.MaxLeaseFilesSize/2 || !bytes.HasSuffix(log, []byte(lastLine)) {
		t.Fatalf("build log has %d bytes and should retain the end in a single attachment", len(log))
	}
	if !strings.Contains(grant.Brief, "Gate ci, check CI (failure): CI failed") ||
		!strings.Contains(grant.Brief, "Gate other, check Other CI (failure): Other gate failed") ||
		strings.Count(grant.Brief, "build annotation") != 1 || strings.Count(grant.Brief, "/out/ci-1-Build.log") != 1 {
		t.Fatalf("fix brief = %q", grant.Brief)
	}
}

// Rejects ignoring runner gates or resolving against the wrong base, and
// reading the same changed paths or check runs once per gate.
func TestCIGateResolvesBaseAndPaths(t *testing.T) {
	f := setup(t, `
[gates.ci]
checks = [{base = "release/*", name = "release CI"}, {base = "release/v1", name = "wrong CI"}]
paths = ["src/**"]
timeout = "1h"

[gates.other]
checks = [{base = "release/*", name = "other CI"}]
paths = ["src/**"]
timeout = "1h"

[gates.unmatched]
checks = [{base = "main", name = "main CI"}]
timeout = "1h"

[gates.runner]
command = ["test"]
paths = ["src/**"]
timeout = "1h"
`)
	f.openCIHead()
	f.repo.prs[0].BaseRef = "release/v1"
	f.approveCIHead()
	f.repo.changedPaths.Paths = []string{"docs/readme.md"}
	f.pass()
	f.phase(ReadyToMerge)
	if f.repo.diffReads != 1 || f.repo.checkReads != 0 {
		t.Fatalf("non-matching change read diff %d times, checks %d times", f.repo.diffReads, f.repo.checkReads)
	}
	f.repo.changedPaths.Paths = []string{"src/main.go"}
	f.repo.prs[0].BaseOID = "base-oid"
	f.repo.checkRuns = []github.MergeCheckRun{
		{ID: 1, Name: "release CI", AppSlug: "github-actions", Conclusion: "neutral"},
		{ID: 2, Name: "other CI", AppSlug: "github-actions", Conclusion: "skipped"},
	}
	// The runner gate shares the comparison against the base commit.
	f.pass()
	_, item := f.phase(WaitChecks)
	if f.repo.diffReads != 2 || f.repo.checkReads != 1 {
		t.Fatalf("matching change read diff %d times, checks %d times", f.repo.diffReads, f.repo.checkReads)
	}
	if len(item.Checks.Gates) != 3 || item.Checks.Gates[0].Check != "release CI" ||
		item.Checks.Gates[0].Result != ciPass || item.Checks.Gates[1].Result != ciPass ||
		item.Checks.Gates[2].Gate != "runner" || item.Checks.Gates[2].Result != ciWait {
		t.Fatalf("required gates = %+v", item.Checks.Gates)
	}
	f.repo.changedErr = errors.New("diff unavailable")
	if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, f.repo.changedErr) {
		t.Fatalf("diff error = %v", err)
	}
	f.noGrant()
}

// A failing run is readable only after the head has been admitted.
func TestCIGateWithholdsReportForUnadmittedHead(t *testing.T) {
	f := setup(t, ciConfig)
	f.openCIHead()
	f.material = fakeMaterial(false)
	f.repo.checkRuns = []github.MergeCheckRun{{ID: 1, Name: "CI", AppSlug: "github-actions", Conclusion: "failure"}}
	f.pass()
	f.phase(ToFix)
	f.noGrant()
	if len(f.repo.jobLogReads) != 0 {
		t.Fatalf("unadmitted head's logs read: %v", f.repo.jobLogReads)
	}
}
