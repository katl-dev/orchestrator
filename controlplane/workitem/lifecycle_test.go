package workitem

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
)

// Reject losing the session at settlement, duplicate dispatch or GitHub
// writes after restart, and merging a head whose check or review is stale.
func TestWorkItemFailedCheckLifecycle(t *testing.T) {
	f := setup(t, journeyLabels, ciConfig, "\n[scope]\nmilestone = \"release\"\n")
	f.repo.liveLabels = map[string]github.Attribution{"workflow": {}}
	f.repo.milestone = github.Milestone{Number: 1, Title: "release"}
	ctx := t.Context()
	restart := func() {
		restartPlanController(f)
		f.pass()
	}
	replay := func() {
		t.Helper()
		creates, deletes := f.repo.creates, f.repo.deletes
		restart()
		if f.repo.creates != creates || f.repo.deletes != deletes {
			t.Fatalf("replay made %d comment creates and %d deletes", f.repo.creates-creates, f.repo.deletes-deletes)
		}
	}
	restart()
	plan := f.grant(planner, 1)
	restart()
	f.noGrant()
	reportPlan(f, plan, planText)
	restart()
	replay()
	f.phase(ToImplement)
	author := f.grant(implementer, 2)
	if !strings.Contains(author.Brief, planText) || len(f.repo.comments) != 1 {
		t.Fatalf("plan was not recorded and posted once: %+v", f.repo.comments)
	}
	planComment := f.repo.comments[0]
	assertPlanComment(t, planComment, plan, planText)
	restart()
	f.noGrant()

	deliver := func(grant controlplane.LeaseGrant, head string) controlplane.AttemptReport {
		t.Helper()
		push := controlplane.PushReport{
			Generation: grant.Generation,
			Push:       controlplane.Push{AttemptID: grant.ID, Number: 1, Kind: controlplane.PushPassing, Commit: head, Replaces: grant.StartHead},
		}
		syncPush := func() controlplane.SyncAnswer {
			return f.syncReport(controlplane.SyncReport{Pushes: []controlplane.PushReport{push}})
		}
		syncPush()
		restart()
		replay()
		if answer := syncPush(); len(answer.PushAcks) != 1 || !answer.PushAcks[0].Moved || f.repo.branch != head {
			t.Fatalf("push acknowledgements = %+v, branch = %q", answer.PushAcks, f.repo.branch)
		}
		document := implementerResult(deliverySummary, deliveryRisk)
		if head == deliveryHead {
			document = withJourney(document, deliveredJourney)
		}
		result := harnessResult(t, document, "holder-session")
		report := controlplane.AttemptReport{ID: grant.ID, Generation: grant.Generation, Result: result}
		f.sync(report)
		restart()
		f.deliveryState(grant.ID, measures.StateSettled, measures.OutcomeDone)
		return report
	}
	authored := deliver(author, deliveryHead)
	if f.repo.prCreates != 1 || len(f.repo.prs) != 1 {
		t.Fatalf("delivery opened %d pull requests", f.repo.prCreates)
	}
	f.repo.checkRuns = []github.MergeCheckRun{{ID: 1, Name: "CI", AppSlug: "github-actions", Conclusion: "failure", Title: "Unit tests failed"}}
	f.repo.jobLogs = map[int64][]byte{1: []byte("assertion failed")}
	if err := RecordReview(ctx, f.store, issueNumber, Review{Generation: 1, Head: deliveryHead, Verdict: review.Approve, Risky: true}); err != nil {
		t.Fatal(err)
	}
	restart()
	replay()
	f.phase(ToFix)
	other, err := f.leases.Sync(ctx, "other", controlplane.SyncReport{
		Labels:    []string{"fixture"},
		FreeSlots: map[string]int{"agent": 1},
	})
	if err != nil || len(other.Granted) != 0 {
		t.Fatalf("other runner during session wait: %+v, error %v", other.Granted, err)
	}
	fix := f.grant(implementer, 3)
	if fix.Resume != authored.Result.Session || !strings.Contains(fix.ResumeBrief, "assertion failed") ||
		!strings.Contains(fix.ResumeBrief, "Both nodes recover") ||
		!strings.Contains(fix.Brief, planText) || len(fix.Files) != 1 {
		t.Fatalf("fix = %+v", fix)
	}
	restart()
	f.noGrant()
	const fixedHead = firstGateHead
	fixed := deliver(fix, fixedHead)
	f.repo.checkRuns = []github.MergeCheckRun{{ID: 2, Name: "CI", AppSlug: "github-actions", Conclusion: "success"}}
	restart()
	f.phase(WaitChecks)
	f.noGrant()
	if err := RecordReview(ctx, f.store, issueNumber, Review{Generation: 2, Head: fixedHead, Verdict: review.Approve, Risky: true}); err != nil {
		t.Fatal(err)
	}
	restart()
	row, item := f.phase(MakeNits)
	facts := f.ciFacts(item)
	// The Review controller owns nit settlement. Seed it with the approval.
	facts.NitsSettled = true
	if pr, head := readyHead(facts); pr != f.repo.prs[0].Number || head != fixedHead {
		t.Fatalf("ready head = %d %q, want %d %q", pr, head, f.repo.prs[0].Number, fixedHead)
	}
	cfg, commit, _ := f.store.Target()
	if _, err := f.advance(ctx, f.key, row, item, facts, cfg, commit, nil); err != nil {
		t.Fatal(err)
	}
	f.phase(ReadyToMerge)
	f.noGrant()
	f.repo.prs[0].State = "MERGED"
	restart()
	replay()
	f.phase(Done)
	f.noGrant()
	if f.repo.closes != 1 || f.repo.prCreates != 1 || f.repo.prEdits != 0 || f.repo.moves != 2 {
		t.Fatalf("writes: %d closes, %d PRs, %d edits, %d branch moves", f.repo.closes, f.repo.prCreates, f.repo.prEdits, f.repo.moves)
	}
	// The issue's plan is distinct from head evidence posted on the PR.
	if len(f.repo.comments) != 1 || f.repo.comments[0] != planComment {
		t.Fatalf("issue comments after closure = %+v, want the original plan", f.repo.comments)
	}
	creates, deletes := f.repo.creates, f.repo.deletes
	replay()
	f.sync(controlplane.AttemptReport{ID: plan.ID, Generation: plan.Generation, Result: harnessResult(t, planResult)}, authored, fixed)
	f.pass()
	f.noGrant()
	attempts, err := f.store.WorkItemAttempts(ctx, f.key.ID)
	if err != nil || len(attempts) != 3 || f.repo.closes != 1 || f.repo.prCreates != 1 || f.repo.creates != creates || f.repo.deletes != deletes || f.repo.prEdits != 0 || f.repo.moves != 2 {
		t.Fatalf("replay: %d attempts, %d closes, %d PR creates, %d new comments, %d deleted comments, %d edits, error %v",
			len(attempts), f.repo.closes, f.repo.prCreates, f.repo.creates-creates, f.repo.deletes-deletes, f.repo.prEdits, err)
	}
}

// Reject resuming a previous profile when budget chooses a different one.
func TestCIGateFixStartsFreshAfterProfileChange(t *testing.T) {
	agents := fixtureAgents(true)
	agents.Roles[implementer] = append(agents.Roles[implementer], agent.Profile{Harness: "alternate", Model: "plan", Effort: "low"})
	f := setupWithAgents(t, agents, ciConfig)
	f.openCIHead()
	ctx := t.Context()
	attempt, err := f.store.GrantAttempt(ctx, controlplane.Grant{
		WorkItem: f.key.ID,
		Role:     implementer,
		Profile:  "fixture/write/medium",
		Runner:   "worker",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, applied, err := f.store.EndAttempt(ctx, attempt.ID, controlplane.AttemptResult{Outcome: measures.OutcomeDone, Session: "old-session"}); err != nil || !applied {
		t.Fatalf("end author: %t, %v", applied, err)
	}
	if _, err := f.store.SettleApplied(ctx, attempt.ID); err != nil {
		t.Fatal(err)
	}
	f.repo.checkRuns = []github.MergeCheckRun{{ID: 1, Name: "CI", AppSlug: "github-actions", Conclusion: "failure"}}
	f.pass()
	fix := f.grant(implementer, 2)
	if fix.Profile != "alternate/plan/low" || fix.Resume != "" || fix.ResumeBrief != "" || !strings.Contains(fix.Brief, "## Failed checks") {
		t.Fatalf("fix = %+v", fix)
	}
}

// Reject treating an urgent issue as ordinary work and resurrecting the
// previous session after one fix attempt reports no continuation reference.
func TestCIGateUrgentFixAndMissingSession(t *testing.T) {
	f := setup(t, ciConfig)
	f.openCIHead()
	f.repo.fieldValues = map[string]string{"Priority": "p0"}
	ctx := t.Context()
	author, err := f.store.GrantAttempt(ctx, controlplane.Grant{
		WorkItem: f.key.ID,
		Role:     implementer,
		Profile:  "fixture/write/medium",
		Runner:   "worker",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, applied, err := f.store.EndAttempt(ctx, author.ID, controlplane.AttemptResult{Outcome: measures.OutcomeDone, Session: "old-session"}); err != nil || !applied {
		t.Fatalf("end author: %t, %v", applied, err)
	}
	if _, err := f.store.SettleApplied(ctx, author.ID); err != nil {
		t.Fatal(err)
	}
	f.repo.checkRuns = []github.MergeCheckRun{{ID: 1, Name: "CI", AppSlug: "github-actions", Conclusion: "failure"}}
	f.pass()
	// A busy holder does not delay a P0 fix.
	if answer := f.syncReport(controlplane.SyncReport{}); len(answer.Granted) != 0 {
		t.Fatalf("busy holder granted %+v", answer.Granted)
	}
	free := controlplane.SyncReport{Labels: []string{"fixture"}, FreeSlots: map[string]int{"agent": 1}}
	answer, err := f.leases.Sync(ctx, "other", free)
	if err != nil || len(answer.Granted) != 1 || answer.Granted[0].Resume != "" {
		t.Fatalf("urgent fresh grant = %+v, error %v", answer.Granted, err)
	}
	fix := answer.Granted[0]
	free.Attempts = []controlplane.AttemptReport{{
		ID:         fix.ID,
		Generation: fix.Generation,
		Result:     &controlplane.AttemptResult{Outcome: measures.OutcomeFailed},
	}}
	if _, err := f.leases.Sync(ctx, "other", free); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.pass()
	next := f.grant(implementer, 3)
	if next.Resume != "" || next.ResumeBrief != "" {
		t.Fatalf("old session resurrected: %+v", next)
	}
}

// Reject using the item's own priority alone or following a dependency to a
// different repository's issue with the same number.
func TestCIGateFixInheritsWaiterPriority(t *testing.T) {
	for _, tc := range []struct {
		name        string
		blockerRepo string
		missingItem bool
		urgent      bool
	}{
		{name: "local waiter", blockerRepo: "O/R", urgent: true},
		{name: "item missing from open list", blockerRepo: "o/r", missingItem: true, urgent: true},
		{name: "foreign blocker", blockerRepo: "other/r"},
		{name: "no open waiter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, ciConfig)
			f.openCIHead()
			f.repo.cacheMissing = tc.missingItem
			if tc.blockerRepo != "" {
				f.repo.openIssues = []github.Issue{{
					Number:      issueNumber + 1,
					State:       "OPEN",
					FieldValues: map[string]string{"Priority": "p0"},
					BlockedBy:   []github.IssueRef{{Number: issueNumber, Repository: tc.blockerRepo}},
				}}
			}
			ctx := t.Context()
			author, err := f.store.GrantAttempt(ctx, controlplane.Grant{
				WorkItem: f.key.ID,
				Role:     implementer,
				Profile:  "fixture/write/medium",
				Runner:   "worker",
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, applied, err := f.store.EndAttempt(ctx, author.ID, controlplane.AttemptResult{Outcome: measures.OutcomeDone, Session: "old-session"}); err != nil || !applied {
				t.Fatalf("end author: %t, %v", applied, err)
			}
			if _, err := f.store.SettleApplied(ctx, author.ID); err != nil {
				t.Fatal(err)
			}
			f.repo.checkRuns = []github.MergeCheckRun{{ID: 1, Name: "CI", AppSlug: "github-actions", Conclusion: "failure"}}
			f.pass()
			if answer := f.syncReport(controlplane.SyncReport{}); len(answer.Granted) != 0 {
				t.Fatalf("busy holder granted %+v", answer.Granted)
			}
			answer, err := f.leases.Sync(ctx, "other", controlplane.SyncReport{
				Labels:    []string{"fixture"},
				FreeSlots: map[string]int{"agent": 1},
			})
			if err != nil {
				t.Fatal(err)
			}
			if tc.urgent {
				if len(answer.Granted) != 1 || answer.Granted[0].Resume != "" || answer.Granted[0].Role != implementer {
					t.Fatalf("urgent fresh grant = %+v", answer.Granted)
				}
			} else {
				if len(answer.Granted) != 0 {
					t.Fatalf("other runner granted during session wait: %+v", answer.Granted)
				}
				if fix := f.grant(implementer, 2); fix.Resume != "old-session" {
					t.Fatalf("holder grant = %+v, want old session", fix)
				}
			}
		})
	}
}
