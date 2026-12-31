package workitem

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	journeyjudge "github.com/katl-dev/orchestrator/controlplane/judge"
	"github.com/katl-dev/orchestrator/controlplane/logread"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/queue"
)

const removalHead = "removed-head"

func newRemoval(t *testing.T, reason string, checks ...FailedCheck) *fixture {
	t.Helper()
	f := setup(t)
	f.repo.prs = []github.PR{{Number: 42, HeadOID: removalHead, State: "OPEN", Author: github.Actor{ID: botAccount}}}
	f.addRemoval(MergeRemoval{
		PR:           42,
		Head:         removalHead,
		Base:         "base",
		Checks:       checks,
		RemovalEvent: queue.RemovalEvent{ID: "opaque/Removal-1", Reason: reason, Group: "group"},
	})
	return f
}

func (f *fixture) addRemoval(removal MergeRemoval) {
	f.t.Helper()
	ctx := f.t.Context()
	record, row, err := LoadMerge(ctx, f.store, f.key)
	if err != nil {
		f.t.Fatal(err)
	}
	record.PR, record.Head = removal.PR, removal.Head
	record.Removals = append(record.Removals, removal)
	if err := WriteMerge(ctx, f.store, f.key, row, record, MergeRemoved, "", "record queue removal"); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) recordedRemoval(index int) MergeRemoval {
	f.t.Helper()
	record, _, err := LoadMerge(f.t.Context(), f.store, f.key)
	if err != nil {
		f.t.Fatal(err)
	}
	return record.Removals[index]
}

func (f *fixture) restartRemoval() {
	f.leases = f.newLeases()
	f.reconciler = newReconciler(f.store, f.leases, f.budget, f.repo, f.repo, f.material, f.decisions)
}

func (f *fixture) reportRemoval(grant controlplane.LeaseGrant, result *controlplane.AttemptResult) {
	f.t.Helper()
	f.sync(controlplane.AttemptReport{ID: grant.ID, Generation: grant.Generation, Result: result})
	f.pass()
	f.restartRemoval()
	f.pass()
}

// Rejects losing the intent across restart, starting judges before all logs
// have settled, or fixing the new head for the old group's failure.
func TestRemovalJudgesFailedAndTimedOutGroups(t *testing.T) {
	for _, reason := range []string{"failed_checks", "checks_timed_out"} {
		t.Run(reason, func(t *testing.T) {
			f := newRemoval(t, reason,
				FailedCheck{ID: 11, Name: "compiler", URL: "https://example.test/11", Conclusion: "failure"},
				FailedCheck{ID: 12, Name: "integration", URL: "https://example.test/12", Conclusion: "timed_out"})
			f.repo.jobLogs = map[int64][]byte{11: []byte("setup\ncompile error\nend\n"), 12: []byte("running\ntimed out\n")}
			f.repo.checkRuns = []github.MergeCheckRun{{Name: "compiler", Conclusion: "failure"}}
			otherKey := controlplane.IssueKey(8)
			other := MergeRecord{Removals: []MergeRemoval{
				{RemovalEvent: queue.RemovalEvent{Group: "other-group"}, Checks: []FailedCheck{{Name: "compiler"}}},
				{RemovalEvent: queue.RemovalEvent{Group: "group"}, Checks: []FailedCheck{{Name: "integration"}}},
			}}
			if err := WriteMerge(t.Context(), f.store, otherKey, controlplane.Resource{}, other, MergeRemoved, "", "other group history"); err != nil {
				t.Fatal(err)
			}

			f.pass()
			f.phase(SettleRemoval)
			if got := f.recordedRemoval(0).Cuts; len(got) != 1 || got[0].Generation != 1 {
				t.Fatalf("log intent = %+v", got)
			}
			f.restartRemoval()
			f.pass()
			first := f.grant(logread.Role, 1)
			f.pass()
			f.noGrant()
			if got := string(first.Files["log.txt"]); !strings.Contains(got, "2: compile error") {
				t.Fatalf("first log = %q", got)
			}
			f.reportRemoval(first, harnessResult(t, `{"lines":["2"]}`))
			if got := f.recordedRemoval(0).Cuts[1].Generation; got != 2 {
				t.Fatalf("second log intent = %d", got)
			}
			f.restartRemoval()
			f.pass()
			second := f.grant(logread.Role, 2)
			f.reportRemoval(second, &controlplane.AttemptResult{Outcome: measures.OutcomeFailed})

			removal := f.recordedRemoval(0)
			if removal.JudgeGeneration != 3 || !removal.Cuts[0].Done || removal.Cuts[0].Fallback ||
				!slices.Equal(removal.Cuts[0].Lines, []string{"compile error"}) ||
				!removal.Cuts[1].Done || !removal.Cuts[1].Fallback ||
				!slices.Equal(removal.Cuts[1].Lines, []string{"running", "timed out"}) {
				t.Fatalf("recorded cuts or judge intent = %+v", removal)
			}
			f.restartRemoval()
			f.pass()
			judge := f.grant(journeyjudge.Role, 3)
			for _, want := range []string{
				reason,
				"compile error",
				"timed out",
				"ahead Queued change",
				"Failed in another recorded group: true. On base: failed.",
				"Failed in another recorded group: false. On base: did not run.",
				"https://example.test/12",
			} {
				if !strings.Contains(judge.Brief, want) {
					t.Fatalf("judge brief lacks %q: %s", want, judge.Brief)
				}
			}
			if got := string(judge.Files["change.diff"]); got != "+change" {
				t.Fatalf("change diff = %q", got)
			}
			f.reportRemoval(judge, harnessResult(t, `{"judgements":[{"surprise":"1","answer":"real","reason":"Compiler regression","calls":[]},{"surprise":"2","answer":"environment","reason":"CI unavailable","calls":[]}],"cause":null}`))
			if got := f.recordedRemoval(0); got.Verdict != "real" || got.Settled != "real" {
				t.Fatalf("recorded verdict = %+v", got)
			}
			f.phase(ToFix)
			fix := f.grant(implementer, 4)
			for _, want := range []string{"## Merge queue removal", "Compiler regression", "compile error", "timed out"} {
				if !strings.Contains(fix.Brief, want) {
					t.Fatalf("fix brief lacks %q: %s", want, fix.Brief)
				}
			}
			f.sync(controlplane.AttemptReport{ID: fix.ID, Generation: fix.Generation, Result: &controlplane.AttemptResult{Outcome: measures.OutcomeDone}})
			f.repo.prs[0].HeadOID = "repaired"
			f.pass()
			f.pass()
			f.phase(WaitChecks)
			f.noGrant()
		})
	}
}

// Rejects accepting an otherwise valid non-real judgement for the wrong surprise,
// accepting a non-real judgement without a cause, retrying an expired judge,
// treating a stored spent as a flake, or treating a stopped judge as a queue retry.
func TestRemovalJudgeDefaultsToReal(t *testing.T) {
	for _, tc := range []struct {
		name, result string
		outcome      measures.Outcome
	}{
		{"wrong surprise", `{"judgements":[{"surprise":"2","answer":"flake","reason":"Runner outage","calls":[]}],"cause":{"title":"Restore the CI runner","body":"**Done when:** The runner accepts work."}}`, measures.OutcomeDone},
		{"missing cause", `{"judgements":[{"surprise":"1","answer":"flake","reason":"timing","calls":[]}],"cause":null}`, measures.OutcomeDone},
		{"spent", `{"judgements":[{"surprise":"1","answer":"spent","reason":"The version cannot be released.","calls":[]}],"cause":{"title":"Restore the CI runner","body":"**Done when:** The runner accepts work."}}`, measures.OutcomeDone},
		{"stopped", `{}`, measures.OutcomeStopped},
		{"expired", `{}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRemoval(t, "failed_checks", FailedCheck{Name: "old check"})
			f.pass()
			f.pass()
			judge := f.grant(journeyjudge.Role, 1)
			if tc.outcome == "" {
				f.now = f.now.Add(judge.TimeLeft + time.Second)
				f.sync(controlplane.AttemptReport{ID: judge.ID, Generation: judge.Generation})
			} else {
				result := harnessResult(t, tc.result)
				result.Outcome = tc.outcome
				f.sync(controlplane.AttemptReport{ID: judge.ID, Generation: judge.Generation, Result: result})
			}
			f.pass()
			f.restartRemoval()
			f.pass()
			f.phase(ToFix)
			got := f.recordedRemoval(0)
			if got.Verdict != "real" || got.Settled != "real" || !got.Cuts[0].Fallback ||
				!slices.Equal(got.Cuts[0].Lines, []string{"Job log unavailable."}) {
				t.Fatalf("default verdict or legacy log cut = %+v", got)
			}
			f.grant(implementer, 2)
		})
	}
}

type removalIntake struct {
	issueByKey map[string]int
	titles     map[string]int
	creates    int
}

func (*removalIntake) StrongOpenIssues(context.Context, filing.Batch) ([][]issues.Issue, error) {
	return nil, nil
}

func (*removalIntake) Workflows(context.Context, int) (filing.IssueWorkflows, error) {
	return filing.IssueWorkflows{}, nil
}

func (f *removalIntake) File(_ context.Context, batch filing.Batch) (filing.Result, time.Duration, error) {
	if len(batch.Drafts) != 1 || batch.Source != 42 || batch.Home != issueNumber ||
		batch.Drafts[0].Kind != "task" || !batch.Drafts[0].Defect {
		return filing.Result{}, 0, fmt.Errorf("unexpected intake batch: %+v", batch)
	}
	draft := batch.Drafts[0]
	number := f.issueByKey[draft.Key]
	if number == 0 {
		number = f.titles[draft.Title.Markdown()]
		if number == 0 {
			f.creates++
			number = 80 + f.creates
			f.titles[draft.Title.Markdown()] = number
		}
		f.issueByKey[draft.Key] = number
	}
	return filing.Result{State: filing.Filed, Issues: []int{number}}, 0, nil
}

// Rejects retrying a second non-real removal before its cause closes, or
// writing the dependency again when GitHub applied a write with no response.
func TestRemovalRetriesOnceThenWaitsForCause(t *testing.T) {
	f := newRemoval(t, "failed_checks", FailedCheck{Name: "integration"})
	intake := &removalIntake{issueByKey: map[string]int{}, titles: map[string]int{}}
	judge := func(index int, answer string) {
		f.t.Helper()
		f.pass()
		f.pass()
		grant := f.grant(journeyjudge.Role, int64(index+1))
		result := fmt.Sprintf(`{"judgements":[{"surprise":"1","answer":%q,"reason":"Runner outage","calls":[]}],"cause":{"title":"Restore the CI runner","body":"**Done when:** The runner accepts work."}}`, answer)
		f.sync(controlplane.AttemptReport{ID: grant.ID, Generation: grant.Generation, Result: harnessResult(t, result)})
		f.pass()
		if attempt, err := f.store.Attempt(t.Context(), grant.ID); err != nil || attempt.State != measures.StateEnded {
			t.Fatalf("judge acknowledged before applying cause: state = %s, error = %v", attempt.State, err)
		}
		f.restartRemoval()
		f.filer = intake
	}
	judge(0, "flake")
	f.pass()
	f.pass()
	f.pass()
	f.phase(WaitChecks)
	if got := f.recordedRemoval(0); got.Cause != 81 || got.Settled != "retry" || got.CauseLinked {
		t.Fatalf("first removal = %+v", got)
	}

	f.addRemoval(MergeRemoval{
		PR:           42,
		Head:         removalHead,
		Checks:       []FailedCheck{{Name: "integration"}},
		RemovalEvent: queue.RemovalEvent{ID: "opaque/Removal-2", Reason: "checks_timed_out"},
	})
	judge(1, "environment")
	f.repo.blockError = errors.New("lost link response")
	if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, f.repo.blockError) {
		t.Fatalf("first link result = %v", err)
	}
	f.restartRemoval()
	f.filer = intake
	f.repo.causeState = "OPEN"
	f.pass()
	f.pass()
	f.pass()
	f.phase(SettleRemoval)
	f.noGrant()
	if got := f.recordedRemoval(1); got.Verdict != "environment" || got.Cause != 81 || !got.CauseLinked || got.Settled != "" {
		t.Fatalf("second removal while blocked = %+v", got)
	}
	if intake.creates != 1 || len(intake.issueByKey) != 2 || f.repo.blockWrites != 1 {
		t.Fatalf("creates = %d, distinct drafts = %v, dependency writes = %d", intake.creates, intake.issueByKey, f.repo.blockWrites)
	}
	f.repo.causeState = "CLOSED"
	f.pass()
	f.pass()
	f.phase(WaitChecks)
	if got := f.recordedRemoval(1).Settled; got != "cause-closed" {
		t.Fatalf("settlement = %q", got)
	}
}

func TestRemovalLogFailuresDoNotChooseDebugger(t *testing.T) {
	failed := controlplane.AttemptRecord{
		Grant:      controlplane.Grant{Role: logread.Role},
		State:      measures.StateSettled,
		Settlement: measures.SettlementApplied,
		Outcome:    measures.OutcomeFailed,
	}
	if got := nextRole(ToFix, Facts{Attempts: []controlplane.AttemptRecord{failed, failed}}); got != implementer {
		t.Fatalf("fix role = %q, want %q", got, implementer)
	}
}

type removalMaterial struct {
	fakeMaterial
	headAdmitted bool
}

func (m removalMaterial) HeadAdmitted(context.Context, controlplane.Key, string, string) (bool, error) {
	return m.headAdmitted, nil
}

// Rejects retaining demand when either admission check is withdrawn.
func TestRemovalRefreshesAdmissionBeforeDemand(t *testing.T) {
	for _, tc := range []struct {
		name     string
		check    FailedCheck
		material removalMaterial
	}{
		{"log reader head", FailedCheck{ID: 11}, removalMaterial{fakeMaterial: true}},
		{"log reader issue", FailedCheck{ID: 11}, removalMaterial{headAdmitted: true}},
		{"judge head", FailedCheck{}, removalMaterial{fakeMaterial: true}},
		{"judge issue", FailedCheck{}, removalMaterial{headAdmitted: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRemoval(t, "failed_checks", tc.check)
			f.repo.jobLogs = map[int64][]byte{11: []byte("failure\n")}
			f.pass()
			if tc.check.ID == 0 {
				f.pass()
			}
			f.material = tc.material
			f.pass()
			f.noGrant()
		})
	}
}

// Rejects discarding a log or a valid selection on the first transient read.
func TestRemovalRetriesLogReadsBeforeFallingBack(t *testing.T) {
	f := newRemoval(t, "failed_checks", FailedCheck{ID: 11, Name: "CI"})
	f.repo.readJobLog = func(context.Context, int64, int) ([]byte, error) {
		if len(f.repo.jobLogReads)%2 == 1 {
			return nil, &github.StatusError{Status: http.StatusServiceUnavailable}
		}
		return []byte("setup\nselected failure\nend\n"), nil
	}
	f.pass()
	reader := f.grant(logread.Role, 1)
	f.reportRemoval(reader, harnessResult(t, `{"lines":["2"]}`))
	record := f.recordedRemoval(0)
	if !record.Cuts[0].Done || record.Cuts[0].Fallback || !slices.Equal(record.Cuts[0].Lines, []string{"selected failure"}) {
		t.Fatalf("log cut = %+v", record.Cuts[0])
	}
}

// Rejects depending on continued settlement of the original head to file
// the cause, or acknowledging the judge before filing succeeds.
func TestRemovalFilesJudgedCauseAfterHeadMoves(t *testing.T) {
	f := newRemoval(t, "failed_checks", FailedCheck{Name: "CI"})
	f.pass()
	f.pass()
	judge := f.grant(journeyjudge.Role, 1)
	f.sync(controlplane.AttemptReport{
		ID:         judge.ID,
		Generation: judge.Generation,
		Result: harnessResult(t,
			`{"judgements":[{"surprise":"1","answer":"environment","reason":"CI unavailable","calls":[]}],"cause":{"title":"Restore CI","body":"**Done when:** CI runs again."}}`),
	})
	f.pass()
	if attempt, err := f.store.Attempt(t.Context(), judge.ID); err != nil || attempt.State != measures.StateEnded {
		t.Fatalf("judge before cause filing = %+v, %v", attempt, err)
	}
	f.repo.prs[0].HeadOID = "new-head"
	f.restartRemoval()
	intake := &removalIntake{issueByKey: map[string]int{}, titles: map[string]int{}}
	f.filer = intake
	f.pass()
	f.pass()
	f.phase(WaitChecks)
	if attempt, err := f.store.Attempt(t.Context(), judge.ID); err != nil || attempt.State != measures.StateSettled || intake.creates != 1 {
		t.Fatalf("judge after cause filing = %+v, creates = %d, error = %v", attempt, intake.creates, err)
	}
}

// Rejects a cyclic write and an unconfirmed successful response.
func TestRemovalDependencyMustBeSafeAndVisible(t *testing.T) {
	f := newRemoval(t, "failed_checks")
	f.repo.blockerIssues = map[int]github.Issue{
		81: {State: "OPEN", BlockedBy: []github.IssueRef{{Number: 82, Repository: "o/r"}}},
		82: {State: "OPEN", BlockedBy: []github.IssueRef{{Number: issueNumber, Repository: "o/r"}}},
	}
	if hold, err := f.linkRemovalCause(t.Context(), issueNumber, 81); err != nil || !strings.Contains(hold, "cycle") || f.repo.blockWrites != 0 {
		t.Fatalf("cycle hold = %q, writes = %d, error = %v", hold, f.repo.blockWrites, err)
	}
	f.repo.blockerIssues[82] = github.Issue{State: "CLOSED"}
	f.repo.skipBlockWrite = true
	if hold, err := f.linkRemovalCause(t.Context(), issueNumber, 81); hold != "" || err == nil || f.repo.blockWrites != 1 {
		t.Fatalf("invisible dependency hold = %q, writes = %d, error = %v", hold, f.repo.blockWrites, err)
	}
}

// Rejects overfilling the lease with matrix job evidence or defaulting to
// real when a single root cause accounts for more than twenty jobs.
func TestRemovalCanJudgeLargeGroup(t *testing.T) {
	const jobs = 105
	f := newRemoval(t, "checks_timed_out")
	removal := f.recordedRemoval(0)
	for i := range jobs {
		removal.Checks = append(removal.Checks, FailedCheck{Name: fmt.Sprintf("matrix job %d", i+1)})
		removal.Cuts = append(removal.Cuts, logread.LogCut{Done: true, Lines: slices.Repeat([]string{strings.Repeat("x", 1000)}, 10)})
	}
	brief, _, err := f.mergeJudgeBrief(t.Context(), removal)
	if err != nil || len(brief) > removalEvidenceLimit+1024 || !strings.Contains(brief, "Surprise 105") || !strings.Contains(brief, "**Done when:**") {
		t.Fatalf("judge brief bytes = %d, includes last job = %t, error = %v", len(brief), strings.Contains(brief, "Surprise 105"), err)
	}
	body := `{"judgements":[{"surprise":"1-105","answer":"environment","reason":"CI unavailable","calls":[]}],"cause":{"title":"Restore CI","body":"**Done when:** CI runs again."}}`
	removal.applyJudgement(controlplane.AttemptRecord{State: measures.StateEnded, Outcome: measures.OutcomeDone, Result: []byte(body)})
	if removal.Verdict != "environment" || !removal.CauseFiling {
		t.Fatalf("large-group verdict = %q, filing = %t", removal.Verdict, removal.CauseFiling)
	}
}
