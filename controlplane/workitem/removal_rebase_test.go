package workitem

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/measures"
)

func (f *fixture) rebaseGrants() []controlplane.LeaseGrant {
	f.t.Helper()
	return f.syncReport(controlplane.SyncReport{
		Labels:    []string{"fixture"},
		FreeSlots: map[string]int{"build": 1, "agent": 1},
	}).Granted
}

func (f *fixture) grantRebase() controlplane.LeaseGrant {
	f.t.Helper()
	grants := f.rebaseGrants()
	if len(grants) != 1 {
		f.t.Fatalf("grants = %+v, want one rebase", grants)
	}
	grant := grants[0]
	rebase, ok := grant.Inputs.(controlplane.RebaseInputs)
	if !ok || grant.Role != controlplane.RebaseRole || grant.Generation != 1 ||
		grant.StartHead != removalHead || rebase.Onto != defaultHead ||
		grant.Brief != "" || grant.Profile != "" ||
		len(rebase.Turns) != 2 || rebase.Turns[0].Role != resolver || rebase.Turns[1].Role != fixer ||
		rebase.Turns[0].Profile != "fixture/plan/low" || rebase.Turns[0].Rates["plan-model"].Input != 1 ||
		rebase.Turns[1].Profile != "fixture/write/low" || rebase.Turns[1].Rates["write-model"].Input != 2 {
		f.t.Fatalf("rebase lease = %+v", grant)
	}
	records, err := f.store.WorkItemAttempts(f.t.Context(), f.key.ID)
	if err != nil || len(records) != 1 || !slices.Equal(records[0].Charged, []int{issueNumber}) {
		f.t.Fatalf("rebase charge = %+v (%v)", records, err)
	}
	return grant
}

func (f *fixture) noRebaseOrModelGrant() {
	f.t.Helper()
	if grants := f.rebaseGrants(); len(grants) != 0 {
		f.t.Fatalf("unexpected grants: %+v", grants)
	}
}

// Rejects choosing a generation per pass, settling on the attempt's end alone,
// or starting a second job after the branch moved but before settlement.
func TestRebaseRemovalWaitsForMovedPush(t *testing.T) {
	f := newRemoval(t, "merge_conflict")
	ctx := t.Context()
	f.pass()
	f.phase(SettleRemoval)
	if removal := f.recordedRemoval(0); removal.RebaseGeneration != 1 || removal.Settled != "" {
		t.Fatalf("intent = %+v", removal)
	}
	f.restartRemoval()
	f.pass()
	rebase := f.grantRebase()
	f.restartRemoval()
	f.pass()
	f.phase(AtWork)
	f.noRebaseOrModelGrant()

	const rebased = "rebased-head"
	push := controlplane.Push{AttemptID: rebase.ID, Number: 1, Commit: rebased, Replaces: removalHead, Kind: controlplane.PushPassing}
	if outcome, move, err := f.store.RecordPush(ctx, push); err != nil || !move || outcome != controlplane.PushPending {
		t.Fatalf("push = %s/%t (%v)", outcome, move, err)
	}
	result := &controlplane.AttemptResult{Outcome: measures.OutcomeDone, Rebase: &controlplane.RebaseResult{Status: "pushed", Commit: rebased}}
	// Sync normally defers the result until the push is resolved. Exercise
	// settlement against the durable ended/pending state directly.
	if _, apply, err := f.store.EndAttempt(ctx, rebase.ID, *result); err != nil || !apply {
		t.Fatalf("end attempt = %t (%v)", apply, err)
	}
	f.restartRemoval()
	// The branch mover has not recorded the outcome yet.
	f.moveBranch = func(context.Context, controlplane.Key) (time.Duration, error) { return 0, nil }
	f.pass()
	f.phase(AtWork)
	if removal := f.recordedRemoval(0); removal.Settled != "" {
		t.Fatalf("settled before the branch move: %+v", removal)
	}
	f.noRebaseOrModelGrant()

	f.repo.prs[0].HeadOID = rebased
	f.repo.branch = rebased
	if err := f.store.RecordPushOutcome(ctx, rebase.ID, push.Number, controlplane.PushMoved); err != nil {
		t.Fatal(err)
	}
	f.restartRemoval()
	f.pass()
	if removal := f.recordedRemoval(0); removal.Settled != "rebased" {
		t.Fatalf("settlement = %+v", removal)
	}
	f.restartRemoval()
	f.sync(controlplane.AttemptReport{ID: rebase.ID, Generation: rebase.Generation, Result: result})
	f.pass()
	f.phase(WaitChecks)
	f.noRebaseOrModelGrant()
	merge, _, err := LoadMerge(ctx, f.store, f.key)
	if err != nil || merge.HasUnsettledRemoval(42, rebased) || merge.HasUnsettledRemoval(42, removalHead) {
		t.Fatalf("merge = %+v (%v)", merge, err)
	}
	attempts, err := f.store.WorkItemAttempts(ctx, f.key.ID)
	if err != nil || len(attempts) != 1 || attempts[0].State != measures.StateSettled {
		t.Fatalf("attempts = %+v (%v)", attempts, err)
	}
	if outcome, move, err := f.store.RecordPush(ctx, push); err != nil || move || outcome != controlplane.PushMoved {
		t.Fatalf("replayed push = %s/%t (%v)", outcome, move, err)
	}
	pushes, err := f.store.Pushes(ctx, rebase.ID)
	if err != nil || len(pushes) != 1 || pushes[0].Outcome != controlplane.PushMoved || f.repo.moves != 0 {
		t.Fatalf("pushes = %+v (%v), extra branch moves = %d", pushes, err, f.repo.moves)
	}
}

// Rejects moving the branch twice when the runner repeats a passing push and
// its result across restarts.
func TestRebaseRemovalMovesBranchOnce(t *testing.T) {
	f := newRemoval(t, "merge_conflict")
	if err := f.store.RecordTarget([]byte(fixtureTarget+ciConfig), defaultHead); err != nil {
		t.Fatal(err)
	}
	f.repo.branch = removalHead
	f.pass()
	rebase := f.grantRebase()
	const rebased = "rebased-head"
	push := controlplane.PushReport{
		Push:       controlplane.Push{AttemptID: rebase.ID, Number: 1, Commit: rebased, Replaces: removalHead, Kind: controlplane.PushPassing},
		Generation: rebase.Generation,
	}
	report := controlplane.SyncReport{Pushes: []controlplane.PushReport{push}}
	f.syncReport(report)
	f.restartRemoval()
	f.pass()
	if f.repo.branch != rebased || f.repo.moves != 1 {
		t.Fatalf("branch = %q after %d moves", f.repo.branch, f.repo.moves)
	}
	f.repo.prs[0].HeadOID = rebased
	result := &controlplane.AttemptResult{Outcome: measures.OutcomeDone, Rebase: &controlplane.RebaseResult{Status: "pushed", Commit: rebased}}
	report.Attempts = []controlplane.AttemptReport{{ID: rebase.ID, Generation: rebase.Generation, Result: result}}
	f.restartRemoval()
	f.syncReport(report)
	f.pass()
	f.restartRemoval()
	f.syncReport(report)
	f.pass()
	f.phase(WaitChecks)
	f.noRebaseOrModelGrant()
	if removal := f.recordedRemoval(0); removal.Settled != "rebased" || f.repo.moves != 1 {
		t.Fatalf("settlement = %+v, branch moves = %d", removal, f.repo.moves)
	}
	pushes, err := f.store.Pushes(t.Context(), rebase.ID)
	if err != nil || len(pushes) != 1 || pushes[0].Outcome != controlplane.PushMoved {
		t.Fatalf("pushes = %+v (%v)", pushes, err)
	}

	// A push without a check environment settles the rebase. Red CI on
	// that head takes the ordinary fix route with evidence from CI.
	f.repo.checkRuns = []github.MergeCheckRun{{ID: 1, Name: "CI", AppSlug: "github-actions", Conclusion: "failure"}}
	f.repo.jobLogs = map[int64][]byte{1: []byte("rebased CI compile error")}
	f.pass()
	f.phase(ToFix)
	fix := f.grant(implementer, 2)
	if fix.StartHead != rebased || !strings.Contains(fix.Brief, "## Failed checks") ||
		!strings.Contains(fix.Brief, "rebased CI compile error") {
		t.Fatalf("CI fix starts from %q with brief %q", fix.StartHead, fix.Brief)
	}
}

// Rejects treating an acknowledged but unsuccessful push as a moved branch.
func TestRebaseRemovalSettlesHeldPush(t *testing.T) {
	for _, outcome := range []controlplane.PushOutcome{controlplane.PushHeld, controlplane.PushCompareFailed} {
		t.Run(string(outcome), func(t *testing.T) {
			f := newRemoval(t, "merge_conflict")
			ctx := t.Context()
			f.pass()
			rebase := f.grantRebase()
			push := controlplane.Push{AttemptID: rebase.ID, Number: 1, Commit: "rebased-head", Replaces: removalHead, Kind: controlplane.PushPassing}
			if _, move, err := f.store.RecordPush(ctx, push); err != nil || !move {
				t.Fatalf("record push = %t (%v)", move, err)
			}
			result := controlplane.AttemptResult{Outcome: measures.OutcomeDone, Rebase: &controlplane.RebaseResult{Status: "pushed", Commit: push.Commit}}
			if _, apply, err := f.store.EndAttempt(ctx, rebase.ID, result); err != nil || !apply {
				t.Fatalf("end attempt = %t (%v)", apply, err)
			}
			if err := f.store.RecordPushOutcome(ctx, rebase.ID, push.Number, outcome); err != nil {
				t.Fatal(err)
			}
			f.restartRemoval()
			f.pass()
			f.pass()
			f.phase(WaitChecks)
			f.noRebaseOrModelGrant()
			if removal := f.recordedRemoval(0); removal.Settled != "rebase-held" {
				t.Fatalf("settlement = %+v", removal)
			}
		})
	}
}

// Rejects granting a replayed rebase intent after its input loses admission.
func TestRebaseRemovalRefreshesAdmission(t *testing.T) {
	for _, tc := range []struct {
		name     string
		author   int64
		material removalMaterial
	}{
		{"author", botAccount + 1, removalMaterial{fakeMaterial: true, headAdmitted: true}},
		{"head", botAccount, removalMaterial{fakeMaterial: true}},
		{"issue", botAccount, removalMaterial{headAdmitted: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRemoval(t, "merge_conflict")
			f.pass()
			f.repo.prs[0].Author.ID = tc.author
			f.material = tc.material
			f.pass()
			f.noRebaseOrModelGrant()
		})
	}
}

// Rejects retrying a failed mechanical rebase, deriving evidence from GitHub,
// or preparing the implementer in the failed rebased tree.
func TestRebaseRemovalHandsOverRecordedFailure(t *testing.T) {
	const cutNotice = "Conflict text was cut. Read this file in the worktree."
	for _, tc := range []struct {
		name   string
		result *controlplane.RebaseResult
		want   []string
	}{
		{"conflict", &controlplane.RebaseResult{Status: "conflict", Commit: "conflicted", Conflicts: []controlplane.RebaseConflict{{Path: "flake.nix", Text: "<<<<<<< HEAD\nconflicted shell\n======="}}, Omitted: 2}, []string{"flake.nix", "conflicted shell", "2 omitted"}},
		{"truncated conflict", &controlplane.RebaseResult{Status: "conflict", Commit: "conflicted", Conflicts: []controlplane.RebaseConflict{{Path: "flake.nix", Text: "partial shell patch", Truncated: true}}}, []string{"### flake.nix\n\n" + cutNotice + "\n\npartial shell patch"}},
		{"environment", &controlplane.RebaseResult{Status: "environment", Commit: "unprepared", Log: "shell does not load"}, []string{"shell does not load"}},
		{"checks", &controlplane.RebaseResult{Status: "checks", Commit: "unchecked", Report: "compile failure"}, []string{"compile failure"}},
		{"no result", nil, []string{"ended without a result"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRemoval(t, "merge_conflict")
			f.pass()
			rebase := f.grantRebase()
			result := &controlplane.AttemptResult{Outcome: measures.OutcomeDone, Rebase: tc.result}
			if tc.result == nil {
				result.Outcome = measures.OutcomeFailed
			}
			if tc.name == "conflict" {
				f.sync(controlplane.AttemptReport{
					ID:         rebase.ID,
					Generation: rebase.Generation,
					Turns: []controlplane.TurnUsage{{
						Role:  resolver,
						Final: true,
						Usage: controlplane.UsageSnapshot{
							Sequence: 1,
							Usage:    map[string]agent.Tokens{"plan-model": {Input: 17}},
						},
					}},
				})
			}
			if tc.name == "checks" {
				f.sync(controlplane.AttemptReport{
					ID:         rebase.ID,
					Generation: rebase.Generation,
					Turns: []controlplane.TurnUsage{{
						Role:  fixer,
						Final: true,
						Usage: controlplane.UsageSnapshot{
							Sequence: 1,
							Usage:    map[string]agent.Tokens{"write-model": {Input: 11}},
						},
					}},
				})
			}
			f.reportRemoval(rebase, result)
			f.phase(ToFix)
			if removal := f.recordedRemoval(0); removal.Settled != "rebase-handover" {
				t.Fatalf("settlement = %+v", removal)
			}
			f.restartRemoval()
			f.pass()
			fix := f.grant(implementer, 2)
			if fix.StartHead != removalHead {
				t.Fatalf("fix starts from %q", fix.StartHead)
			}
			for _, want := range append([]string{"## Rebase onto " + defaultHead, "Rebase the branch onto this commit."}, tc.want...) {
				if !strings.Contains(fix.Brief, want) {
					t.Fatalf("brief lacks %q: %s", want, fix.Brief)
				}
			}
			if tc.name == "conflict" && strings.Contains(fix.Brief, cutNotice) {
				t.Fatalf("brief marks complete conflict text as cut: %s", fix.Brief)
			}
			f.restartRemoval()
			f.pass()
			f.noRebaseOrModelGrant()
			if f.repo.patchReads != 0 {
				t.Fatalf("handover read %d comparisons", f.repo.patchReads)
			}
			f.sync(controlplane.AttemptReport{ID: fix.ID, Generation: fix.Generation, Result: &controlplane.AttemptResult{Outcome: measures.OutcomeFailed}})
			f.pass()
			f.pass()
			f.grant(implementer, 3)
		})
	}
}

// Rejects leaving a removal stuck after its rebase lease expires or is fenced.
func TestRebaseRemovalHandsOverExpiredLease(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fenced bool
	}{
		{"expired", false},
		{"fenced", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRemoval(t, "merge_conflict")
			f.pass()
			rebase := f.grantRebase()
			if expired, err := f.store.ExpireAttempt(t.Context(), rebase.ID); err != nil || !expired {
				t.Fatalf("expire = %t (%v)", expired, err)
			}
			if tc.fenced {
				f.sync(controlplane.AttemptReport{ID: rebase.ID, Generation: rebase.Generation, Result: &controlplane.AttemptResult{Outcome: measures.OutcomeDone}})
			}
			f.restartRemoval()
			f.pass()
			f.pass()
			f.phase(ToFix)
			fix := f.grant(implementer, 2)
			if !strings.Contains(fix.Brief, "ended without a result") {
				t.Fatalf("brief = %s", fix.Brief)
			}
		})
	}
}

// Rejects overfilling the brief or cutting a multibyte character in half.
func TestRebaseRemovalBriefFitsBudget(t *testing.T) {
	attempt := controlplane.AttemptRecord{
		Grant:        controlplane.Grant{Inputs: controlplane.LeaseInputs{KindInputs: controlplane.RebaseInputs{Onto: defaultHead}}},
		RebaseResult: &controlplane.RebaseResult{Status: "checks", Report: strings.Repeat("é", 500)},
	}
	full := rebaseBrief(attempt, 2000)
	limit := strings.Index(full, "é") + 1
	if brief := rebaseBrief(attempt, limit); len(brief) > limit || !utf8.ValidString(brief) || !strings.Contains(brief, defaultHead) {
		t.Fatalf("brief = %q, limit = %d", brief, limit)
	}
}

// A rebase with a resolver is not admitted while that resolver's pool is spent.
func TestRebaseRemovalWaitsForResolverBudget(t *testing.T) {
	f := newRemoval(t, "merge_conflict")
	ctx := t.Context()
	if err := f.budget.RecordReading(ctx, "primary", f.now, agent.PlanUsage{Limits: []agent.LimitRow{
		{Window: agent.WindowWeekly, Used: 100, ResetsAt: f.now.Add(time.Hour)},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.budget.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.noRebaseOrModelGrant()
	if removal := f.recordedRemoval(0); removal.RebaseGeneration != 0 {
		t.Fatalf("recorded rebase intent without an eligible resolver: %+v", removal)
	}
}
