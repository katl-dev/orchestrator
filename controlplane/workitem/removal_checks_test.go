package workitem

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/logread"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/queue"
)

const removalHead = "removed-head"

func newRemoval(t *testing.T, reason string, checks ...FailedCheck) *fixture {
	t.Helper()
	f := setup(t, "\n[intake]\nrequired_section = 'Done when'\n")
	f.repo.prs = []github.PR{{Number: 42, HeadOID: removalHead, State: "OPEN", Author: github.Actor{ID: botAccount}}}
	f.addRemoval(MergeRemoval{
		PR: 42, Head: removalHead, Base: "base", Checks: checks,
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
			judge := f.grant(journeyJudge, 3)
			for _, want := range []string{
				reason, "compile error", "timed out", "ahead Queued change",
				"Failed in another recorded group: true. On base: failed.",
				"Failed in another recorded group: false. On base: did not run.", "https://example.test/12",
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

// Rejects trusting a non-real verdict without an ordered answer and a cause,
// retrying an expired judge, or treating a stopped judge as a queue retry.
func TestRemovalJudgeDefaultsToReal(t *testing.T) {
	for _, tc := range []struct {
		name, result string
		outcome      measures.Outcome
	}{
		{"wrong surprise", `{"judgements":[{"surprise":"2","answer":"real","reason":"regression","calls":[]}],"cause":null}`, measures.OutcomeDone},
		{"missing cause", `{"judgements":[{"surprise":"1","answer":"flake","reason":"timing","calls":[]}],"cause":null}`, measures.OutcomeDone},
		{"stopped", `{}`, measures.OutcomeStopped},
		{"expired", `{}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRemoval(t, "failed_checks", FailedCheck{Name: "old check"})
			f.pass()
			f.pass()
			judge := f.grant(journeyJudge, 1)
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
		grant := f.grant(journeyJudge, int64(index+1))
		result := fmt.Sprintf(`{"judgements":[{"surprise":"1","answer":%q,"reason":"Runner outage","calls":[]}],"cause":{"title":"Restore the CI runner","body":"**Done when:** The runner accepts work."}}`, answer)
		f.reportRemoval(grant, harnessResult(t, result))
		f.restartRemoval()
		f.filer = intake
	}
	judge(0, "flake")
	f.pass()
	f.pass()
	f.phase(WaitChecks)
	if got := f.recordedRemoval(0); got.Cause != 81 || got.Settled != "retry" || got.CauseLinked {
		t.Fatalf("first removal = %+v", got)
	}

	f.addRemoval(MergeRemoval{
		PR: 42, Head: removalHead, Checks: []FailedCheck{{Name: "integration"}},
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
		Grant: controlplane.Grant{Role: logread.Role}, State: measures.StateSettled,
		Settlement: measures.SettlementApplied, Outcome: measures.OutcomeFailed,
	}
	if got := nextRole(ToFix, []controlplane.AttemptRecord{failed, failed}); got != implementer {
		t.Fatalf("fix role = %q, want %q", got, implementer)
	}
}
