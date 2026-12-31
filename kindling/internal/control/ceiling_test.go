package control

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// A failed preparation consumes the one replacement even though it grants no
// model turn. Reconciliation after restart must not launch preparation again.
func TestCeilingReplacementPrepareFails(t *testing.T) {
	f, h := replanFixture(t, nil)
	f.s.config().Limits = decidetest.SpendLimits()
	f.s.config().Limits.AttemptTimeout.Duration = time.Minute
	f.s.config().Self.Sources = []string{"kindling/"}
	f.s.config().Self.Rebuild = []string{"rebuild"}
	counter := filepath.Join(t.TempDir(), "prepare")
	f.s.config().Commands.Prepare = []string{"bash", "-ec", `echo prepare >> "$1"; exit 1`, "prepare", counter}
	f.edit(func(st *githubtest.State) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelNoPlan})
	})

	at := time.Now().Add(-time.Hour)
	var attempts []ledger.Attempt
	for range f.s.config().Limits.Attempts {
		attempts = append(attempts, decidetest.FailedRow(config.RoleImplementer, "Author failed", decidetest.WithStarted(at), decidetest.WithCost(2)))
		at = at.Add(time.Second)
	}
	stop := attempts[len(attempts)-1].Started
	diagnosis := &ledger.CeilingDiagnosis{
		Role:     config.RoleImplementer,
		Stop:     stop,
		Affected: []time.Time{stop},
		Blocked:  "Author attempts exhausted",
		Cause:    "Author fault",
	}
	attempts = append(attempts,
		ledger.Attempt{
			Role:             config.RoleDiagnoser,
			Outcome:          ledger.OutcomeDone,
			Started:          at,
			Purpose:          ledger.PurposeCeilingDiagnosis,
			CeilingDiagnosis: diagnosis,
			Triage:           &ledger.Triage{Action: ledger.TriageExisting, Reason: diagnosis.Cause, BlockedBy: []int{41}},
		},
		ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Started: at.Add(time.Second), Blockers: []int{41}, CeilingDiagnosis: diagnosis},
	)
	f.record(attempts...)
	f.add(github.Issue{Number: 41, Title: "Correct author fault", State: "closed", StateReason: "completed"})
	merged := f.repo.Commit("main", map[string]string{"kindling/fix.go": "package main\n"}, "correct the author fault")
	f.edit(func(st *githubtest.State) {
		fix := githubtest.OpenPR(merged, false)
		fix.Head.Ref, fix.State = issue.BranchName(41), "closed"
		fix.Merged, fix.MergeCommitSHA = true, merged
		st.OtherPRs = []github.PR{*fix}
	})
	f.s.setBuildCommit(merged)
	if next := f.next(); next.Kind != decide.ActImplement || !next.Recovery {
		t.Fatalf("next = %+v, want replacement author attempt", next)
	}
	for range 4 {
		f.must()
		f.s.inflight.Wait()
		f.restartReplan()
		f.s.setBuildCommit(merged)
	}

	data, err := os.ReadFile(counter)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "prepare\n" || len(h.specs) != 0 {
		t.Fatalf("preparation runs = %q, model calls = %d", data, len(h.specs))
	}
	var failures []ledger.Attempt
	for _, a := range f.ledger()[len(attempts):] {
		if a.FailedPreparation() {
			failures = append(failures, a)
		}
	}
	if len(failures) != 1 || failures[0].Purpose != ledger.PurposeCeilingRecovery {
		t.Fatalf("preparation failures = %+v", failures)
	}
	assertHeld(t, f)
	statements := f.statements()
	if len(statements) != 1 || !strings.Contains(statements[0], "The replacement step failed.") {
		t.Fatalf("hold statements = %q", statements)
	}
}

// Reject granting a review on the old build, rescoping the PR, losing the
// earlier capped finding, or buying another recovery with the same deferral.
func TestCeilingDiagnosedReview(t *testing.T) {
	raw := jobstest.ReviewResultJSON(ledger.OutcomeChanges, jobstest.BlockingAt("a.go", 9, issue.GroundRule, 1))
	h := &scriptedReviewer{results: []string{raw, jobstest.ConfirmReview(raw)}}
	f, head := reviewFixture(t, h, false, "")
	f.s.config().Limits = decidetest.SpendLimits()
	f.s.config().Limits.FiledDrafts = 20
	f.s.config().Limits.AttemptTimeout.Duration = time.Minute
	f.s.setSlots(1)
	f.s.config().Self.Sources = []string{"kindling/"}
	f.s.config().Self.Rebuild = []string{"rebuild"}
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	f.s.config().Roles[config.RoleReviewer] = config.RoleSpec{Profiles: []string{"two/c/low", "two/d/low"}}
	for name, model := range f.s.config().Models {
		model.Price.Input = 1e5
		f.s.config().Models[name] = model
	}
	prior := jobstest.FollowUpAt("a.go", 9, filingtest.TableDraft())
	prior.Disposition, prior.Capped = reviewpolicy.FollowUp, true
	f.seedReview(issue.Review{Head: head, Verdict: ledger.OutcomeApprove, Profile: "two/c/low", Summary: "Earlier approval", Findings: []issue.Finding{prior}})
	block := jobstest.BlockingAt("a.go", 9, issue.GroundRule, 1)
	block.Disposition = reviewpolicy.Block
	f.seedReview(issue.Review{Head: head, Verdict: ledger.OutcomeChanges, Profile: "two/c/low", Summary: "False rejection", Findings: []issue.Finding{block}})
	at := time.Now().Add(-time.Hour)
	var attempts []ledger.Attempt
	for range f.s.config().Limits.ReviewRounds {
		attempts = append(attempts, decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead(head), decidetest.WithStarted(at), decidetest.WithCost(2)))
		at = at.Add(time.Second)
		attempts = append(attempts, ledger.Attempt{Role: config.RoleReviewer, Head: head, Outcome: ledger.OutcomeChanges, Started: at, Cost: 1})
		at = at.Add(time.Second)
	}
	f.add(github.Issue{Number: 41, Title: "Correct disposition", Labels: []github.Label{{Name: "bug"}}})
	old := f.repo.Run(f.repo.Origin, "rev-parse", "main")
	f.s.setBuildCommit(old)
	f.s.config().Roles[config.RoleDiagnoser] = config.RoleSpec{Profiles: []string{"two/c/low", "two/d/low"}}
	// All rejections may be affected by the defect, but citing all of them
	// must not replenish the whole review cycle.
	var affected []time.Time
	for _, a := range attempts {
		if ledger.Reviews(a.Role) {
			affected = append(affected, a.Started)
		}
	}
	h.results = append([]string{fmt.Sprintf(`{"action":"seter","reason":"The cap promotes follow-ups","blocked_by":[41],"affected_attempts":%s,"fix_action":"existing","component":"control-plane","scope_verdict":"unknown","scope_reason":"The small diff is known, but the checked finding identities are missing and the spend does not establish a division."}`, marshal(t, affected))}, h.results...)
	f.record(attempts...)
	f.replanStep(decide.ActDiagnose)
	f.restartReplan()
	f.s.setBuildCommit(old)
	f.replanStep(decide.ActUnblock)
	f.restartReplan()
	f.s.setBuildCommit(old)
	briefHas(t, h.specs[0].Brief, []string{"Issue ceiling diagnosis", "Recorded charges", "False rejection", "9.00"}, nil)
	before := f.document().RecordedSpend()
	f.replanStep(decide.ActWait)
	f.restartReplan()
	f.s.setBuildCommit(old)
	merged := mergeCeilingFix(f, "new")
	if next := f.next(); next.Kind != decide.ActWait || next.WaitStage != "Waiting for build" {
		t.Fatalf("next = %+v", next)
	}
	f.restartReplan()
	f.s.setBuildCommit(merged)
	f.edit(func(st *githubtest.State) { st.TrackPR = true })
	if next := f.next(); next.Kind != decide.ActRebase || next.Recovery {
		t.Fatalf("next = %+v, want ordinary prerequisite rebase", next)
	}
	f.replanStep(decide.ActRebase)
	reviewHead := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
	if reviewHead == head {
		t.Fatal("rebase did not move the head")
	}
	f.replanStep(decide.ActReview)
	f.restartReplan()
	f.s.setBuildCommit(merged)
	d := f.document()
	if len(h.specs) != 3 || d.RecordedSpend() <= before || decide.AttemptAllowance(d.Ledger, config.RoleImplementer, 3, nil) != 3 {
		t.Fatalf("calls %d, spend %f, ledger %+v", len(h.specs), d.RecordedSpend(), d.Ledger)
	}
	if rounds, _ := d.Ledger.Rejections(time.Time{}, config.RoleImplementer); rounds != f.s.config().Limits.ReviewRounds-1 {
		t.Fatalf("review recovery returned more than one round: %d rejections", rounds)
	}
	briefHas(t, h.specs[1].Brief, []string{"Earlier approval"}, []string{"False rejection"})
	if got := f.postedReviews(); len(got) != 3 || got[2].Verdict != ledger.OutcomeApprove || got[2].Head != reviewHead {
		t.Fatalf("reviews %+v, repair brief %s", got, h.specs[2].Brief)
	}
	if last := d.Ledger.Last(); last.Purpose != ledger.PurposeCeilingRecovery {
		t.Fatalf("purpose %+v", last)
	}
	if f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7)) != reviewHead || f.state().PR.State != "open" {
		t.Fatal("recovery changed the PR")
	}
	f.edit(func(st *githubtest.State) { st.CIStatus = "in_progress" })
	if next := f.next(); next.Kind != decide.ActWait || next.WaitStage != "Running CI" {
		t.Fatalf("recovery bypassed required checks: %+v", next)
	}
	f.edit(func(st *githubtest.State) { st.CIStatus, st.CIConclusion = "completed", "success" })
	if next := f.next(); next.Kind == decide.ActDiagnose || next.Kind == decide.ActTriage || next.Kind == decide.ActReview || strings.Contains(next.Reason, "scope") {
		t.Fatalf("repeated recovery %+v", next)
	}
}

// Reject losing a successful replacement's grant on restart, or holding a
// recovery whose fix can be installed by self-update while another job runs.
func TestCeilingDiagnosedAuthorRecovery(t *testing.T) {
	f, h := diagnosisFixture(t, planResult(t))
	f.s.config().Limits = decidetest.SpendLimits()
	f.s.config().Limits.FiledDrafts = 20
	f.s.config().Limits.AttemptTimeout.Duration = time.Minute
	f.s.config().Self.Sources = []string{"kindling/"}
	f.s.config().Self.Update = true
	limit := f.s.config().Limits.Attempts
	at := time.Now().Add(-time.Hour)
	var attempts []ledger.Attempt
	for range limit {
		attempts = append(attempts, decidetest.FailedRow(config.RolePlanner, "Orchestrator fault", decidetest.WithStarted(at), decidetest.WithCost(2)))
		at = at.Add(time.Second)
	}
	attempts = append(attempts,
		ledger.Attempt{
			Role:      config.RoleDiagnoser,
			Outcome:   ledger.OutcomeDone,
			Started:   at,
			Statement: &ledger.Statement{Cause: ledger.CauseBudget, Blocks: "Attempts did not converge"},
			Triage:    &ledger.Triage{Action: ledger.TriageExisting, Reason: "Correct the orchestrator fault", BlockedBy: []int{41}},
		},
		ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Started: at.Add(time.Second), Blockers: []int{41}},
	)
	f.record(attempts...)
	f.add(github.Issue{Number: 41, Title: "Correct orchestrator fault", Labels: []github.Label{{Name: "bug"}}})
	old := f.repo.Run(f.repo.Origin, "rev-parse", "main")
	f.s.setBuildCommit(old)

	f.replanStep(decide.ActWait)
	f.restartReplan()
	f.s.setBuildCommit(old)
	if next := f.next(); next.Kind != decide.ActWait || !strings.Contains(next.Reason, "#41") {
		t.Fatalf("waiting on fix: %+v", next)
	}
	merged := mergeCeilingFix(f, "legacy")
	if next := f.next(); next.Kind != decide.ActWait || next.WaitStage != "Waiting for build" {
		t.Fatalf("next = %+v", next)
	}
	f.replanStep(decide.ActWait)
	assertNotHeld(t, f)
	assertNoStatements(t, f)
	if !f.s.life.awaitingBuild[7] {
		t.Fatal("the recovery wait did not make the update due")
	}
	f.s.running[8] = &attempt.Job{Kind: "implement"}
	f.s.updates.Builder = func(_ context.Context, commit string) (string, error) {
		return updateBinary(commit), nil
	}
	f.checkBuild()
	f.s.inflight.Wait()
	if got := f.s.Next(); got != updateBinary(merged) {
		t.Fatalf("next binary = %q, want the build containing the fix while another job runs", got)
	}

	f.restartReplan()
	f.s.setBuildCommit(merged)
	f.replanStep(decide.ActPlan)
	f.restartReplan()
	f.s.setBuildCommit(merged)
	if next := f.next(); next.Kind != decide.ActImplement {
		t.Fatalf("after replacement next = %s (%s), want implementation", next.Kind, next.Reason)
	}
	assertNotHeld(t, f)

	d := f.document()
	if last := d.Ledger.Last(); len(h.specs) != 1 || last.Role != config.RolePlanner || last.Purpose != ledger.PurposeCeilingRecovery {
		t.Fatalf("calls %d, ledger %+v", len(h.specs), d.Ledger)
	}
	if spent := d.Ledger.SpentAttempts(config.RolePlanner); spent != limit {
		t.Fatalf("spent attempts = %d, want %d", spent, limit)
	}
	if allowance := decide.AttemptAllowance(d.Ledger, config.RolePlanner, limit, nil); allowance != limit {
		t.Fatalf("allowance = %d, want %d", allowance, limit)
	}
	if (observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Ledger: d.Ledger}}}).ReplacesRole(config.RolePlanner) {
		t.Fatal("replacement bypass is still available")
	}
}

func diagnosedBuildFixture(t *testing.T) *fixture {
	t.Helper()
	f, _ := diagnosisFixture(t)
	f.s.config().Limits = decidetest.SpendLimits()
	f.s.config().Self.Sources = []string{"kindling/"}
	f.s.config().Self.Update = true
	f.s.setBuildCommit(f.repo.Run(f.repo.Origin, "rev-parse", "main"))
	at := time.Now().Add(-time.Hour)
	f.record(
		decidetest.FailedRow(config.RolePlanner, "Orchestrator fault", decidetest.WithStarted(at), decidetest.WithCost(8)),
		ledger.Attempt{
			Role:             ledger.RoleKindling,
			Outcome:          ledger.OutcomeDeferred,
			Started:          at.Add(time.Second),
			Blockers:         []int{41},
			CeilingDiagnosis: &ledger.CeilingDiagnosis{Role: config.RolePlanner, Stop: at, Affected: []time.Time{at}, Cause: "Orchestrator fault"},
		},
	)
	f.add(github.Issue{Number: 41, Title: "Correct orchestrator fault"})
	return f
}

// Reject recording a stale installation hold after a successful build, even
// when the build does not start a switch. Other holds must still be raised.
func TestCeilingDiagnosedUpdateSucceedsBeforeHold(t *testing.T) {
	for _, tc := range []struct {
		name        string
		deferSwitch bool
	}{
		{name: "switches"},
		{name: "switch deferred", deferSwitch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := diagnosedBuildFixture(t)
			merged := mergeCeilingFix(f, "legacy")
			builds, now := 0, time.Now()
			var at time.Time // when the build in hand is recorded as failing
			f.s.updates.Builder = func(context.Context, string) (string, error) {
				builds++
				f.s.updates.Now = func() time.Time { return at }
				return "", errors.New("start-up check: unknown settings")
			}
			for i, age := range []time.Duration{4 * time.Hour, 0} {
				at = now.Add(-age)
				// The retry delay has passed since any earlier failure.
				f.s.updates.Now = func() time.Time { return now.Add(30 * time.Minute) }
				f.checkBuild()
				f.s.inflight.Wait()
				if builds != i+1 || !f.s.updates.Failing() {
					t.Fatal("checkBuild did not record the failed update")
				}
			}

			ctx := context.Background()
			o, err := f.s.reader.Read(ctx, 7)
			if err != nil {
				t.Fatal(err)
			}
			act := deriveUnder(f.s, o, f.s.config().Limits)
			if act.Kind != decide.ActEscalate || !errors.Is(o.RecoveryProblem, decide.ErrRecoveryUpdateFailed) || act.Statement.Category != ledger.CategoryInstallation {
				t.Fatalf("next = %+v, recovery problem = %v, want an installation hold for failed updates", act, o.RecoveryProblem)
			}
			f.s.updates.Now = func() time.Time { return now.Add(30 * time.Minute) }

			f.s.updates.Builder = func(_ context.Context, commit string) (string, error) {
				if tc.deferSwitch {
					f.s.mu.Lock()
					f.s.running[8] = &attempt.Job{Kind: "implement"}
					f.s.mu.Unlock()
				}
				return updateBinary(commit), nil
			}
			f.checkBuild()
			f.s.inflight.Wait()
			wantNext := updateBinary(merged)
			if tc.deferSwitch {
				wantNext = ""
			}
			if next, draining := f.s.Next(), f.s.snapshot().Draining; next != wantNext || draining != !tc.deferSwitch {
				t.Fatalf("next binary = %q, draining = %t, want %q and %t", next, draining, wantNext, !tc.deferSwitch)
			}

			if f.s.queued(7) {
				t.Fatal("issue was already queued before the hold")
			}
			rows := len(f.ledger())
			if err := f.s.handOver(ctx, o, *act.Statement); err != nil {
				t.Fatal(err)
			}
			assertNotHeld(t, f)
			assertNoStatements(t, f)
			if got := len(f.ledger()); got != rows {
				t.Fatalf("ledger rows = %d, want %d", got, rows)
			}
			if !f.s.queued(7) {
				t.Fatal("issue was not queued for another pass")
			}
			if tc.deferSwitch {
				f.replanStep(decide.ActWait)
				if !f.s.life.awaitingBuild[7] {
					t.Fatal("the recovery wait did not make the update due")
				}
			}

			other := decide.CeilingHold(o.Facts, "The restricted triage is spent.")
			if err := f.s.handOver(ctx, o, *other.Statement); err != nil {
				t.Fatal(err)
			}
			assertHeld(t, f)
		})
	}
}

// Reject replacing the diagnosed rebase repair without its evidence, rewriting
// what was recorded, or bypassing checks and review afterwards.
func TestCeilingDiagnosedRebaseRepairRecovery(t *testing.T) {
	f, h := replanFixture(t, []string{replanDelivery}, ": > repaired")
	f.s.config().Limits = decidetest.SpendLimits()
	f.s.config().Limits.AttemptTimeout.Duration = time.Minute
	f.s.config().Self.Sources = []string{"kindling/"}
	f.s.config().Self.Rebuild = []string{"rebuild"}
	for name, model := range f.s.config().Models {
		model.Price.Input = 1e5
		f.s.config().Models[name] = model
	}
	old := f.seedReplan(ledger.OutcomeApprove, ledger.Attempt{})
	head := f.repo.Commit(issue.BranchName(7), map[string]string{"base.txt": "rebased\n"}, "Rebase")
	f.edit(func(st *githubtest.State) {
		st.Behind, st.CIConclusion = 1, "failure"
		st.MainSHA, st.MainLog = head, "integration mismatch"
		st.MainJobs = []github.Job{{ID: 42, Name: "Integration", Status: "completed", Conclusion: "failure"}}
	})
	at := time.Now().Add(-time.Hour)
	attempts := []ledger.Attempt{decidetest.Planned()}
	limit := f.s.config().Limits.Attempts
	for range limit {
		attempts = append(attempts, decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead(old), decidetest.WithStarted(at), decidetest.WithCost(2)))
		at = at.Add(time.Second)
	}
	unrelated := at
	attempts = append(attempts, decidetest.EndedRow(config.RoleFixer, ledger.OutcomeChecksFailed, decidetest.WithFrom("other-head"), decidetest.WithStarted(unrelated), decidetest.WithCost(1)))
	at = at.Add(time.Second)
	delivery := decidetest.RebasedRow(old, head, decidetest.WithStarted(at))
	at = at.Add(time.Second)
	stop := at
	// A legacy clean delivery is constructed after its fixer.
	delivery.Started = stop.Add(time.Second)
	attempts = append(attempts, delivery)
	attempts = append(attempts, decidetest.EndedRow(config.RoleFixer, ledger.OutcomeChecksFailed, decidetest.WithFrom(head), decidetest.WithStarted(stop), decidetest.WithCost(1), decidetest.WithDetail("mechanical repair failed")))
	at = at.Add(2 * time.Second)
	diagnosis := &ledger.CeilingDiagnosis{
		Role:    config.RoleFixer,
		Head:    head,
		Stop:    stop,
		Blocked: "Repeated rebase repairs",
		Cause:   "Correct the repair handover",
	}
	diagnoser := ledger.Attempt{
		Role:             config.RoleDiagnoser,
		Outcome:          ledger.OutcomeDone,
		Started:          at,
		Cost:             1,
		Purpose:          ledger.PurposeCeilingDiagnosis,
		CeilingDiagnosis: diagnosis,
		Statement:        &ledger.Statement{Cause: ledger.CauseBudget, Blocks: diagnosis.Blocked},
		Triage:           &ledger.Triage{Action: ledger.TriageExisting, Reason: diagnosis.Cause, BlockedBy: []int{41}},
	}
	deferral := ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Started: at.Add(time.Second), Blockers: []int{41}, CeilingDiagnosis: diagnosis}
	diagnoser.Purpose, diagnoser.CeilingDiagnosis, deferral.CeilingDiagnosis = "", nil, nil
	f.record(append(attempts, diagnoser, deferral)...)
	before := float64(2*limit + 3)
	prior := f.document()
	f.add(github.Issue{Number: 41, Title: "Correct the repair handover", Labels: []github.Label{{Name: "bug"}}})
	build := f.repo.Run(f.repo.Origin, "rev-parse", "main")
	f.s.setBuildCommit(build)
	f.replanStep(decide.ActWait)
	f.restartReplan()
	f.s.setBuildCommit(build)
	installed := mergeCeilingFix(f, "handmade")
	if next := f.next(); next.Kind != decide.ActWait || next.WaitStage != "Waiting for build" {
		t.Fatalf("before installation: %+v", next)
	}
	f.restartReplan()
	f.s.setBuildCommit(installed)
	if spend := f.document().RecordedSpend(); spend != before {
		t.Fatalf("spend before replacement = %f, want %f", spend, before)
	}
	next := f.next()
	if next.Kind != decide.ActImplement || !next.Recovery || decidetest.FixOf(next.Job).Repair == nil {
		t.Fatalf("next = %+v, want the replacement author", next)
	}
	f.replanStep(decide.ActImplement)
	f.restartReplan()
	f.s.setBuildCommit(installed)
	d := f.document()
	replacements := 0
	var replacementCost float64
	for _, a := range d.Ledger.Attempts {
		if a.Role == config.RoleImplementer && a.Purpose == ledger.PurposeCeilingRecovery {
			replacements++
			replacementCost += a.Cost
		}
	}
	if replacements != 1 || len(h.specs) != 1 || replacementCost <= 0 || d.RecordedSpend() != before+replacementCost ||
		d.Ledger.SpentAttempts(config.RoleImplementer) != limit ||
		!reflect.DeepEqual(d.Ledger.Attempts[:len(attempts)], prior.Ledger.Attempts[:len(attempts)]) ||
		!reflect.DeepEqual(d.LatestPlan(), prior.LatestPlan()) {
		t.Fatalf("replacement calls %d, spend %f, ledger %q", len(h.specs), d.RecordedSpend(), f.outcomes())
	}
	briefHas(t, h.specs[0].Brief, []string{"Integration: failure", "integration mismatch", "mechanical repair failed"}, nil)
	if pr := f.state().PR; pr.Number != 70 || pr.State != "open" || githubtest.MergeRequested(f.state()) {
		t.Fatalf("replacement changed PR disposition: %+v", pr)
	}
	f.edit(func(st *githubtest.State) { st.CIStatus = "in_progress" })
	if next := f.next(); next.Kind != decide.ActWait || next.WaitStage != "Running CI" {
		t.Fatalf("replacement bypassed CI: %+v", next)
	}
	f.edit(func(st *githubtest.State) { st.CIStatus, st.CIConclusion = "completed", "success" })
	if next := f.next(); next.Kind != decide.ActReview || next.Recovery {
		t.Fatalf("replacement bypassed normal review: %+v", next)
	}
}

// Reject spending the replacement on mechanical turns, forgetting the
// verified rewrite on restart, or holding when CI leaves new judgments to do.
func TestCeilingRecoveryRebasesBeforeReplacing(t *testing.T) {
	const done = `{"status":"done","drafts":[]}`
	f, h, head, build := ceilingRebaseFixture(t, config.RoleImplementer, "legacy",
		[]string{done, done, replanDelivery}, "printf 'resolved\\n' > old-pr.txt", "touch repaired", "touch replacement")
	f.s.config().Commands.Check = []string{"bash", "-ec", "test -f repaired"}
	before := f.document().RecordedSpend()
	conflictCeilingBase(f)
	if next := f.next(); next.Kind != decide.ActRebase || next.Recovery || next.Escalated {
		t.Fatalf("next = %+v, want ordinary rebase", next)
	}
	f.replanStep(decide.ActRebase)
	rebased := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
	resolver, fixer := f.lastAttempt(config.RoleResolver), f.lastAttempt(config.RoleFixer)
	if rebased == head || fixer.Head != rebased || resolver.Outcome != ledger.OutcomeDone || fixer.Outcome != ledger.OutcomeDone ||
		resolver.Purpose != "ordinary" || fixer.Purpose != "ordinary" || resolver.Cost <= 0 || fixer.Cost <= 0 ||
		f.document().RecordedSpend() != before+resolver.Cost+fixer.Cost {
		t.Fatalf("rebase to %s, spend %f, resolver %+v, fixer %+v", rebased, f.document().RecordedSpend(), resolver, fixer)
	}
	f.restartReplan()
	f.s.setBuildCommit(build)
	f.edit(func(st *githubtest.State) {
		st.Behind, st.PR.Mergeable, st.PR.MergeableState = 0, nil, ""
	})
	if next := f.next(); next.Kind != decide.ActImplement || !next.Recovery || decidetest.FixOf(next.Job).Head != rebased {
		t.Fatalf("after rebase = %+v, want author recovery on %s", next, rebased)
	}
	f.replanStep(decide.ActImplement)
	assertNotHeld(t, f)
	assertNoStatements(t, f)
	f.edit(func(st *githubtest.State) { st.CIConclusion = "failure" })
	f.replanStep(decide.ActEscalate)
	assertVerifiedRecoveryHold(t, f, "The replacement step has already been granted.")
	fault, grants := f.document().Ledger.CeilingFault()
	if fault == nil || fault.CeilingDiagnosis.Head != head || !oneCeilingReplacement(grants, config.RoleImplementer) || len(h.specs) != len(h.results) {
		t.Fatalf("expected one author replacement anchored to %s, got %d launches and ledger %q", head, len(h.specs), f.outcomes())
	}
}

// Reject replacing a suspended author job with a resolver or discarding a
// suspended author rebase when the conflict clears.
func TestCeilingRecoveryResumesAfterBuildSwitch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kind  decide.ActionKind
		below bool
	}{
		{name: "author at ceiling", kind: decide.ActImplement},
		{name: "author below ceiling", kind: decide.ActImplement, below: true},
		{name: "escalated rebase with conflict gone", kind: decide.ActRebase},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const role = config.RoleImplementer
			results := []string{replanDelivery}
			scripts := []string{"printf finished > replacement.txt\n" + holdChild}
			if tc.kind == decide.ActRebase {
				unresolved := marshal(t, author.ImplementerResult{
					Status: ledger.OutcomeStopped,
					Need: ledger.Need{
						Kind:    ledger.NeedDesign,
						Summary: "Requires judgment",
						What:    "The edits conflict.",
						Why:     "The author must reconcile their meaning.",
					},
				})
				results = append([]string{unresolved}, results...)
				scripts = []string{"", "printf resolved > old-pr.txt\n" + scripts[0]}
			}
			f, h, head, build := ceilingRebaseFixture(t, role, "legacy", results, scripts...)
			h.reported = []int{len(results) - 1}
			f.s.config().Commands.Check = []string{"bash", "-ec", "test -f replacement.txt"}
			t.Cleanup(f.s.inflight.Wait)
			if tc.kind == decide.ActRebase {
				conflictCeilingBase(f)
				f.replanStep(decide.ActRebase)
			}
			if next := f.next(); next.Kind != tc.kind || !next.Recovery || next.Escalated != (tc.kind == decide.ActRebase) {
				t.Fatalf("before switch = %+v, want recovery %s", next, tc.kind)
			}
			before := f.document().Ledger
			f.drainWork()
			f.must()
			work := f.s.ws.IssueWorktree(7)
			waitSwitchMarker(t, work, "ready")
			f.s.Drain()
			releaseSwitchChild(t, work)
			f.s.inflight.Wait()
			entry := assertSuspended(t, f, before)

			f.restartReplan()
			t.Cleanup(f.s.inflight.Wait)
			f.s.setBuildCommit(build)
			if tc.below {
				f.seed(func(d *issue.Document) {
					d.Ledger.Ceiling = &ledger.Ceiling{Dollars: d.RecordedSpend() + 1}
				})
			}
			if tc.kind == decide.ActRebase {
				f.repo.Run(f.repo.Origin, "revert", "--no-edit", "HEAD")
				f.edit(func(st *githubtest.State) {
					st.Behind, st.PR.Mergeable, st.PR.MergeableState = 2, new(true), "clean"
					st.CIConclusion = "success"
				})
			} else {
				conflictCeilingBase(f)
			}
			if next := f.next(); next.Kind != tc.kind || !next.Recovery || next.Escalated != (tc.kind == decide.ActRebase) {
				t.Fatalf("after base move = %+v, want suspended recovery %s", next, tc.kind)
			}
			f.must()
			f.s.inflight.Wait()
			doc := f.document()
			pushed := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
			settled := 0
			for _, a := range doc.Ledger.Attempts {
				if a.Started.Equal(entry.Attempt.Started) {
					settled++
					if a.Outcome != ledger.OutcomeDone || a.Head != pushed || pushed == head {
						t.Fatalf("suspended attempt = %+v, want delivery to the new head %s", a, pushed)
					}
				}
			}
			_, grants := doc.Ledger.CeilingFault()
			if settled != 1 || doc.Suspended != nil || !oneCeilingReplacement(grants, role) || len(h.specs) != len(results) {
				t.Fatalf("expected one completed replacement and %d launches, got %d settlements, %d launches and ledger %q",
					len(results), settled, len(h.specs), f.outcomes())
			}
			assertNotHeld(t, f)
			assertNoStatements(t, f)
			if tc.kind == decide.ActImplement {
				if next := f.next(); next.Kind != decide.ActRebase || next.Recovery || next.Escalated {
					t.Fatalf("after delivery = %+v, want ordinary rebase", next)
				}
			}
		})
	}
}

// Reject rebuilding the fix brief from observations after a base move. The
// first switch saves a completed result, so only the job checkpoint can carry
// the original CI evidence into the reload turn that p0 interrupts.
func TestCeilingRecoveryFixKeepsCIEvidenceAcrossBuildSwitches(t *testing.T) {
	const logLine = "integration mismatch in the original CI run"
	environment := marshal(t, author.ImplementerResult{Status: ledger.OutcomeStopped, Need: environmentNeed()})
	for _, tc := range []struct {
		name  string
		group bool
	}{
		{name: "head CI"},
		{name: "merge group", group: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			firstGate, secondGate := t.TempDir(), t.TempDir()
			f, h, head, build := ceilingRebaseFixture(t, config.RoleFixer, "legacy",
				[]string{environment, "", `{"status":"done","drafts":[]}`},
				"cd '"+firstGate+"'\n"+holdChild,
				"cd '"+secondGate+"'\n"+holdChild,
				"printf fixed > repair.md")
			h.reported, h.unfinished = []int{0}, []int{1}
			cfg := f.s.config()
			cfg.Limits.Reloads = 1
			designer := cfg.Roles[config.RoleDesigner]
			designer.Paths = []string{"*.md"}
			cfg.Roles[config.RoleDesigner] = designer
			cfg.Commands.Check = []string{"bash", "-ec", "test -f repair.md"}
			cfg.Merge.Queue = tc.group
			f.edit(func(st *githubtest.State) {
				st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: "kind/design"})
				st.MainLog = logLine
				if tc.group {
					st.CIConclusion = "success"
					// The pull request for the installed fix has its own queue identity.
					st.OtherPRs[0].Number = 71
					removedWithMergeGroup(st, "failure")
					st.BehindHeads = map[string]int{st.MergeGroupRuns[0].HeadSHA: 0}
				} else {
					st.MainSHA = head
					st.MainJobs = []github.Job{{ID: 42, Name: "Head integration", Status: "completed", Conclusion: "failure"}}
				}
			})

			if next := f.next(); next.Kind != decide.ActFix || !next.Recovery {
				t.Fatalf("before switch = %+v, want recovery fix", next)
			}
			before := f.document().Ledger
			t.Cleanup(f.s.inflight.Wait)
			f.drainWork()
			f.must()
			waitSwitchMarker(t, firstGate, "ready")
			f.s.Drain()
			releaseSwitchChild(t, firstGate)
			f.s.inflight.Wait()
			entry := assertSuspended(t, f, before)

			f.restartReplan()
			f.s.setBuildCommit(build)
			conflictCeilingBase(f)
			if next := f.next(); next.Kind != decide.ActFix || !next.Recovery {
				t.Fatalf("after base move = %+v, want suspended recovery fix", next)
			}
			t.Cleanup(f.s.inflight.Wait)
			f.drainWork()
			f.must()
			waitSwitchMarker(t, secondGate, "ready")
			s := f.s
			s.rankBy(map[int]backlog.Key{8: {Number: 8, Priority: backlog.P0}})
			if s.sched.Start(8, true) {
				t.Fatal("p0 unexpectedly found a free slot")
			}
			eventually(t, "interrupted reload waiting for slot", func() bool { return s.claimCount() == 1 })
			s.Drain()
			s.inflight.Wait()
			if len(h.specs) != 2 || h.specs[1].Resume != "s1" {
				t.Fatalf("reload did not resume the original session: %+v", h.specs)
			}
			checkpoint := f.document().Suspended
			if checkpoint == nil || len(checkpoint.Attempts) != 1 ||
				checkpoint.Attempts[0].Run == nil || !checkpoint.Attempts[0].Run.Interrupted {
				t.Fatalf("second switch did not checkpoint the interrupted reload turn: %+v", checkpoint)
			}

			f.restartReplan()
			f.s.setBuildCommit(build)
			f.replanStep(decide.ActFix)
			if len(h.specs) != 3 || h.specs[2].Resume != "" {
				t.Fatalf("interrupted reload did not start a fresh session: %+v", h.specs)
			}
			want := []string{logLine, "## Development shell reload", "The previous launch was interrupted."}
			if tc.group {
				want = append(want, issue.MergeGroupEvidence, "Group integration: failure")
			} else {
				want = append(want, "Head integration: failure")
			}
			briefHas(t, h.specs[2].Brief, want, nil)

			doc := f.document()
			_, grants := doc.Ledger.CeilingFault()
			pushed := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
			settled := doc.Ledger.Last()
			if doc.Suspended != nil || !oneCeilingReplacement(grants, config.RoleFixer) ||
				settled == nil || !settled.Started.Equal(entry.Attempt.Started) ||
				settled.Outcome != ledger.OutcomeDone || settled.Head != pushed || pushed == head {
				t.Fatalf("original fixer did not settle as one completed replacement at new head %s: %+v", pushed, doc)
			}
		})
	}
}

// Reject restoring the provisional replacement, or losing the ceiling, when a
// clean escalated rebase resumes after a build switch.
func TestCeilingRecoveryCleanEscalatedRebaseKeepsReplacement(t *testing.T) {
	const role = config.RoleImplementer
	const done = `{"status":"done","drafts":[]}`
	unresolved := marshal(t, author.ImplementerResult{
		Status: ledger.OutcomeStopped,
		Need: ledger.Need{
			Kind:    ledger.NeedDesign,
			Summary: "Requires judgment",
			What:    "The edits conflict.",
			Why:     "The author must reconcile their meaning.",
		},
	})
	f, h, head, build := ceilingRebaseFixture(t, role, "legacy", []string{unresolved, done, replanDelivery}, "", "touch repaired\n"+holdChild, "touch replacement")
	check := []string{"bash", "-ec", "test -f repaired"}
	f.s.config().Commands.Check = check
	conflictCeilingBase(f)
	f.replanStep(decide.ActRebase)
	f.repo.Run(f.repo.Origin, "rm", "old-pr.txt")
	f.repo.Commit("main", nil, "remove conflicting addition from the base")
	f.edit(func(st *githubtest.State) {
		st.Behind, st.PR.Mergeable, st.PR.MergeableState = 1, new(true), "clean"
	})
	if next := f.next(); next.Kind != decide.ActRebase || !next.Escalated || !next.Recovery {
		t.Fatalf("next = %+v, want escalated rebase with provisional author recovery", next)
	}

	var suspended issue.SuspendedAttempt
	h.reported = []int{1}
	before := f.document().Ledger
	f.drainWork()
	f.must()
	work := f.s.ws.IssueWorktree(7)
	waitSwitchMarker(t, work, "ready")
	f.s.Drain()
	releaseSwitchChild(t, work)
	f.s.inflight.Wait()
	suspended = assertSuspended(t, f, before)

	f.restartReplan()
	t.Cleanup(f.s.inflight.Wait)
	f.s.setBuildCommit(build)
	if next := f.next(); next.Kind != decide.ActRebase || !next.Escalated || !next.Recovery {
		t.Fatalf("after switch = %+v, want escalated rebase with provisional author recovery", next)
	}
	checkHold := strings.NewReplacer("ready", "check-ready", "release", "check-release").Replace(holdChild)
	f.s.config().Commands.Check = []string{"bash", "-ec", check[2] + "\n" + checkHold}
	f.must()
	waitSwitchMarker(t, work, "check-ready")
	// Observe the job during the pending check.
	f.s.mu.Lock()
	job := f.s.running[7]
	retained := job != nil && job.AtCeiling
	f.s.mu.Unlock()
	if err := os.WriteFile(filepath.Join(work, "check-release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.s.inflight.Wait()
	if !retained {
		t.Error("resumed clean rebase must retain the ceiling")
	}
	f.s.config().Commands.Check = check

	rebased := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
	fixer := f.lastAttempt(config.RoleFixer)
	if rebased == head || fixer.Outcome != ledger.OutcomeDone || fixer.Purpose != "ordinary" || !slices.ContainsFunc(f.ledger(), func(a ledger.Attempt) bool {
		return a.Outcome == ledger.OutcomeRebased && a.From == head && a.Head != head
	}) {
		t.Fatalf("expected a rewrite of %s and an ordinary fixer that passed, got head %s, fixer %+v, ledger %q",
			head, rebased, fixer, f.outcomes())
	}
	if !fixer.Started.Equal(suspended.Attempt.Started) || f.document().Suspended != nil {
		t.Fatalf("fixer did not finish the suspended attempt: %+v", fixer)
	}
	assertNotHeld(t, f)

	f.restartReplan()
	f.s.setBuildCommit(build)
	f.edit(func(st *githubtest.State) { st.Behind = 0 })
	if next := f.next(); next.Kind != decide.ActImplement || !next.Recovery || decidetest.FixOf(next.Job) == nil || decidetest.FixOf(next.Job).Head != rebased {
		t.Fatalf("after rebase = %+v, want author replacement on %s", next, rebased)
	}
	f.replanStep(decide.ActImplement)
	assertNotHeld(t, f)
	assertNoStatements(t, f)
	_, grants := f.document().Ledger.CeilingFault()
	if !oneCeilingReplacement(grants, role) || f.lastAttempt(role).Outcome != ledger.OutcomeDone || len(h.specs) != len(h.results) {
		t.Fatalf("expected one successful author replacement and %d launches, got %d launches and ledger %q",
			len(h.results), len(h.specs), f.outcomes())
	}
}

// Reject dropping the installed fix or replacing the resolver's requested
// maintainer action with the generic recovery instructions.
func TestCeilingRecoveryResolverMaintainerHold(t *testing.T) {
	need := ledger.Need{
		Kind:     ledger.NeedMaintainer,
		Category: "access",
		Summary:  "Grant access to the migration record",
		What:     "The conflicting edits refer to a restricted migration record.",
		Why:      "Only the maintainer can grant access to the record.",
		Do:       "Grant the resolver read access to the migration record.",
	}
	stopped := marshal(t, author.ImplementerResult{Status: ledger.OutcomeStopped, Need: need})
	f, h, _, _ := ceilingRebaseFixture(t, config.RoleImplementer, "legacy", []string{stopped})
	conflictCeilingBase(f)
	f.replanStep(decide.ActRebase)
	f.replanStep(decide.ActEscalate)

	assertHeld(t, f)
	statements := f.statements()
	if len(statements) != 1 {
		t.Fatalf("statements = %q, want one hold", statements)
	}
	briefHas(t, statements[0], []string{
		need.Summary,
		need.What + "\n\nThe running build contains the diagnosed fix from #41.",
		need.Why,
		need.Do,
		"remove the `kindling/action-needed` label from this issue and from #70.",
	}, []string{"Check what stopped recovery"})
	if st := f.document().Ledger.Last().Statement; st == nil || st.Cause != ledger.CauseNeed || st.Category != need.Category {
		t.Errorf("held for %+v, want cause %q and category %q", st, ledger.CauseNeed, need.Category)
	}
	if resolver := f.lastAttempt(config.RoleResolver); len(h.specs) != 1 || resolver.Outcome != ledger.OutcomeStopped {
		t.Errorf("got %d launches and resolver outcome %q, want only the stopped resolver", len(h.specs), resolver.Outcome)
	}
	for _, a := range f.ledger() {
		if a.Purpose == ledger.PurposeCeilingRecovery {
			t.Errorf("unexpected replacement grant for %s", a.Role)
		}
	}
}

func ceilingRebaseFixture(t *testing.T, role, fixMode string, results []string, scripts ...string) (*fixture, *scriptedReviewer, string, string) {
	t.Helper()
	f, h := replanFixture(t, results, scripts...)
	f.s.config().Limits = decidetest.SpendLimits()
	f.s.config().Limits.Attempts = 1
	f.s.config().Limits.FiledDrafts = 20
	f.s.config().Limits.AttemptTimeout.Duration = time.Minute
	f.s.config().Self.Sources = []string{"kindling/"}
	f.s.config().Self.Rebuild = []string{"rebuild"}
	f.s.config().Roles[config.RoleResolver] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.s.config().Roles[config.RoleFixer] = config.RoleSpec{Profiles: []string{"two/d/low"}}
	for name, model := range f.s.config().Models {
		model.Price.Input = 125000
		f.s.config().Models[name] = model
	}
	head := f.seedReplan(ledger.OutcomeApprove, ledger.Attempt{})
	f.clearReviews()
	f.edit(func(st *githubtest.State) { st.CIConclusion = "failure" })
	at := time.Now().Add(-time.Hour)
	stop := decidetest.FailedRow(role, "Orchestrator fault", decidetest.WithHead(head), decidetest.WithStarted(at), decidetest.WithCost(8))
	diagnosis := &ledger.CeilingDiagnosis{Role: role, Head: head, Stop: at, Affected: []time.Time{at}, Cause: "Correct the stalled attempt"}
	f.record(append(f.ledger()[:1], stop, ledger.Attempt{
		Role:             ledger.RoleKindling,
		Outcome:          ledger.OutcomeDeferred,
		Started:          at.Add(time.Second),
		Blockers:         []int{41},
		CeilingDiagnosis: diagnosis,
	})...)
	f.add(github.Issue{Number: 41, Title: "Correct the stalled attempt", Labels: []github.Label{{Name: "bug"}}})
	build := mergeCeilingFix(f, fixMode)
	f.s.setBuildCommit(build)
	return f, h, head, build
}

func conflictCeilingBase(f *fixture) {
	f.t.Helper()
	f.repo.Commit("main", map[string]string{"old-pr.txt": "changed on the base\n"}, "advance base into conflict")
	f.edit(func(st *githubtest.State) {
		st.Behind, st.PR.Mergeable, st.PR.MergeableState = 1, new(false), "dirty"
	})
}

func oneCeilingReplacement(grants []ledger.Attempt, role string) bool {
	count := 0
	for _, a := range grants {
		if a.Purpose == ledger.PurposeCeilingRecovery {
			if a.Role != role {
				return false
			}
			count++
		}
	}
	return count == 1
}

func assertVerifiedRecoveryHold(t *testing.T, f *fixture, reasons ...string) {
	t.Helper()
	assertHeld(t, f)
	statements := f.statements()
	if len(statements) != 1 {
		t.Fatalf("statements = %q, want one hold", statements)
	}
	briefHas(t, statements[0], append(reasons,
		"The running build contains the diagnosed fix from #41.", "Releasing the issue continues the work.",
		"remove the `kindling/action-needed` label from this issue and from #70."),
		[]string{"reached", "resolve the cause described above"})
}

func mergeCeilingFix(f *fixture, mode string) string {
	base := "main"
	if mode == "maintenance" {
		base = "maintenance"
	}
	merged := f.repo.Commit(base, map[string]string{"kindling/fix.go": "package main\n"}, "correct the cap")
	f.edit(func(st *githubtest.State) {
		st.Update(41, func(i *github.Issue) { i.State, i.StateReason = "closed", "completed" })
		fix := githubtest.OpenPR(merged, false)
		fix.Base.Ref = base
		fix.Head.Ref, fix.State = issue.BranchName(41), "closed"
		fix.Merged, fix.MergeCommitSHA = true, merged
		if mode == "handmade" || mode == "unlinked" {
			fix.Number, fix.Head.Ref = 71, "maintainer-fix"
			ref := map[string]any{"number": 71, "repository": map[string]string{"nameWithOwner": "o/r"}}
			st.RenderedWork = map[string]any{
				"timelineItems": map[string]any{"nodes": []any{map[string]any{"source": ref}}},
			}
			if mode == "handmade" {
				st.RenderedWork["closedByPullRequestsReferences"] = map[string]any{"nodes": []any{ref}}
			}
		}
		st.OtherPRs = []github.PR{*fix}
	})
	return merged
}

func ceilingSplitFixture(t *testing.T, withPR bool, plans ...string) (*fixture, *scriptedReviewer) {
	t.Helper()
	f, h := setupCeilingSplitFixture(t, withPR, plans...)
	f.replanStep(decide.ActDiagnose)
	f.replanStep(decide.ActTriage)
	return f, h
}

// setupCeilingSplitFixture leaves the replan steps to the caller.
func setupCeilingSplitFixture(t *testing.T, withPR bool, plans ...string) (*fixture, *scriptedReviewer) {
	t.Helper()
	return ceilingSplitFixtureWithSetup(t, withPR, nil, plans...)
}

func ceilingSplitFixtureWithSetup(t *testing.T, withPR bool, setup func(*fixture), plans ...string) (*fixture, *scriptedReviewer) {
	t.Helper()
	disposition := ""
	verdict := ""
	if withPR {
		disposition, verdict = ledger.PrClose, ledger.OutcomeDesign
	}
	decision := replanDecision(ledger.TriageSplit, disposition)
	decision.MovedOutcome = "malformed leases are rejected."
	f, h := diagnosisFixture(t, append([]string{`{"action":"scope","reason":"Two independent outcomes","affected_attempts":[]}`, marshal(t, decision)}, plans...)...)
	f.s.config().Limits = decidetest.SpendLimits()
	f.s.config().Limits.FiledDrafts = 20
	f.s.config().Limits.AttemptTimeout.Duration = time.Minute
	if head := f.seedReplan(verdict, decidetest.AttemptRow("")); head != "" {
		scriptReviewedCeilingScope(f, h, head)
	}
	f.edit(func(st *githubtest.State) {
		st.Issue.Body = filingtest.FormBody("Read leases and expire them.", decision.MovedOutcome+" the queue expires leases.")
	})
	if setup != nil {
		setup(f)
	}
	f.seed(func(d *issue.Document) { d.Ledger.Attempts[0].Cost = 6 })
	return f, h
}

// The restricted-triage fixtures start after review. Give their scripted
// diagnosis a checked blocker and a diff from that same delivery to cite.
func scriptReviewedCeilingScope(f *fixture, h *scriptedReviewer, head string) {
	at := time.Now().Add(-time.Minute)
	f.seed(func(d *issue.Document) {
		review := &d.Ledger.Attempts[len(d.Ledger.Attempts)-1]
		review.Started, review.PR = at, 70
		d.EditPR(70, func(p *issue.PullRequestRecords) {
			r := &p.Reviews[len(p.Reviews)-1].Value
			r.Started = at
			r.Findings = []issue.Finding{{
				Location:    ledger.Location{Path: "old-pr.txt", Line: 1},
				Number:      1,
				Severity:    issue.SeverityBlocking,
				Disposition: reviewpolicy.Block,
				Verified:    &issue.VerifiedFinding{},
				Body:        "Parsing a malformed lease and expiring a stored lease are independent behaviours.",
			}}
		})
	})
	h.results[0] = fmt.Sprintf(`{"action":"scope","reason":"Two independent outcomes","affected_attempts":[],"scope_verdict":"divide","scope_reason":"The diff couples parsing to expiry, and the checked blocker identifies why parsing needs separate tests. Review spend alone gives no boundary.","scope_outcomes":["Parse leases","Expire stored leases"],"scope_findings":[%q],"scope_diff":%q}`, at.Format(time.RFC3339Nano)+"/1", head)
}

// A spent restricted triage must still allow grouping. Dropping the
// reservation or skipping placement would leave the filing unfinished.
func TestCeilingSplitGroupsFullEpic(t *testing.T) {
	f, h := setupCeilingSplitFixture(t, true, splitResult(t, 1000, 1001))
	f.fillEpic(30)
	f.replanStep(decide.ActDiagnose)
	f.replanStep(decide.ActTriage)

	createdIssue := func(title string) int {
		t.Helper()
		for _, ghIssue := range f.created() {
			if ghIssue.Title == title {
				return ghIssue.Number
			}
		}
		t.Fatalf("issue %q was not created", title)
		return 0
	}

	requireNext(t, f, decide.ActUnblock)
	if err := f.reconcile(); !errors.Is(err, filing.ErrSplitPending) {
		t.Fatalf("first filing = %v, want pending placement", err)
	}
	part := createdIssue(replanDecision(ledger.TriageSplit, ledger.PrClose).Title)
	st := f.state()
	if st.ParentOf(part) != 0 || len(st.Edges[7]) != 0 || st.PR.State != "open" || f.splitPlan() == nil {
		t.Fatalf("filing did not pause with the part unattached and the PR open: %v", st.Writes)
	}

	f.restartReplan()
	f.waitForSplitReservation()
	f.replanStep(decide.ActAssessEpicSplit)
	f.replanStep(decide.ActUnblock)
	f.assertSplitWaiterQueued()
	if next := f.next(); next.Kind != decide.ActWait || next.Reason != fmt.Sprintf("waiting for ceiling split part #%d", part) {
		t.Fatalf("next = %s (%s), want to wait for part #%d", next.Kind, next.Reason, part)
	}
	f.replanStep(decide.ActWait)

	group := createdIssue("Related completed work")
	st = f.state()
	if st.ParentOf(part) != 30 || st.ParentOf(group) != 30 || st.ParentOf(1000) != group || st.ParentOf(1001) != group {
		t.Fatalf("part #%d and group #%d are misplaced: %v", part, group, st.Parents)
	}
	if !slices.Equal(st.Edges[7], []int{part}) {
		t.Fatalf("source blockers = %v, want only #%d", st.Edges[7], part)
	}
	doc := f.document()
	if doc.EpicSplit != nil || len(doc.CompletedEpicSplits) != 1 || doc.CompletedEpicSplits[0].Refused {
		t.Fatalf("expected one completed grouping and no pending placement: %+v, %+v", doc.CompletedEpicSplits, doc.EpicSplit)
	}
	completions := 0
	for _, a := range doc.Ledger.Attempts {
		if a.Replan != nil {
			completions++
			if a.Replan.SplitPart != part {
				t.Fatalf("recorded split part = #%d, want #%d", a.Replan.SplitPart, part)
			}
		}
	}
	if completions != 1 || st.PR.State != "closed" || len(h.specs) != 3 {
		t.Fatalf("got %d completions, PR %s, and %d model calls, want 1, closed, and 3", completions, st.PR.State, len(h.specs))
	}
	assertNotHeld(t, f)
}

// Reject abandoning the pending split after grouping or replaying it again
// after its completion.
func TestCeilingSplitResumesAfterReleaseAndEpicGrouping(t *testing.T) {
	f, h := ceilingSplitFixtureWithSetup(t, false, func(f *fixture) { f.fillEpic(30) }, splitResult(t, 1000, 1001))
	f.replanStep(decide.ActDiagnose)
	f.replanStep(decide.ActTriage)
	history := f.document().Ledger
	decision := history.CeilingTriage()
	if decision == nil || decision.Triage == nil {
		t.Fatal("missing ceiling split decision")
	}
	if err := f.reconcile(); !errors.Is(err, filing.ErrSplitPending) {
		t.Fatalf("first split reconcile = %v, want %v", err, filing.ErrSplitPending)
	}
	// The fake GitHub numbers the first filed issue 100.
	const part = 100
	st := f.state()
	if _, ok := st.Find(part); !ok || st.ParentOf(part) != 0 || slices.Contains(st.Edges[7], part) {
		t.Fatalf("expected an unplaced and unlinked part, parent = %d, blockers = %v, writes = %v", st.ParentOf(part), st.Edges[7], st.Writes)
	}

	f.edit(func(st *githubtest.State) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelActionNeeded})
	})
	f.replanStep(decide.ActRecordHold)
	f.edit(func(st *githubtest.State) {
		st.Issue.Labels = slices.DeleteFunc(st.Issue.Labels, func(l github.Label) bool { return l.Name == issue.LabelActionNeeded })
	})
	f.replanStep(decide.ActRelease)
	f.restartReplan()
	f.replanStep(decide.ActAssessEpicSplit)
	if !strings.Contains(f.state().Issue.Body, issue.MarkerPrefix(issue.KindSplit)) {
		t.Fatal("pending split marker disappeared during grouping")
	}
	f.restartReplan()
	f.replanStep(decide.ActUnblock)
	if body, want := f.state().Issue.Body, strings.TrimSpace(decision.Triage.ReplacementBody); body != want {
		t.Fatalf("source body after split = %q, want %q", body, want)
	}
	f.replanStep(decide.ActWait)
	f.restartReplan()
	f.replanStep(decide.ActWait)

	completions := 0
	for _, a := range f.document().Ledger.Attempts {
		if a.Replan == nil {
			continue
		}
		completions++
		if a.Outcome != ledger.OutcomeReplanned || a.Purpose != ledger.PurposeCeilingTriage ||
			!a.Replan.TriageStarted.Equal(decision.Started) || a.Replan.SplitPart != part {
			t.Fatalf("wrong split completion: outcome = %q, purpose = %q, replan = %+v", a.Outcome, a.Purpose, a.Replan)
		}
	}
	if completions != 1 {
		t.Fatalf("replan completions = %d, want 1", completions)
	}
	st = f.state()
	if st.ParentOf(part) != 30 || !slices.Equal(st.Edges[7], []int{part}) {
		t.Fatalf("part parent = %d, source blockers = %v", st.ParentOf(part), st.Edges[7])
	}
	if writes, calls := f.writes("POST issues"), len(h.specs); writes != 2 || calls != 3 {
		t.Fatalf("issue creates = %d, model calls = %d, want 2 creates and 3 calls", writes, calls)
	}
}

// Reject dropping the source from resync once the split is recorded and only
// its marker is left, or applying the split again.
func TestCeilingSplitLostWrites(t *testing.T) {
	f, h := ceilingSplitFixture(t, true)
	before := f.ledger()
	for i, failure := range []string{"POST issues/7/dependencies/blocked_by", "PATCH issues/7", "PATCH issues/7"} {
		// The last failure is not applied, so the split marker stays.
		f.edit(func(st *githubtest.State) { st.Lost, st.FailOn = i < 2, failure })
		if err := f.reconcile(); err == nil || f.state().FailOn != "" {
			t.Fatalf("expected an error from %s: %v, writes %v", failure, err, f.state().Writes)
		}
		f.restartReplan()
	}
	if len(f.ledger()) != len(before)+1 || !strings.Contains(f.state().Issue.Body, issue.MarkerPrefix(issue.KindSplit)) {
		t.Fatalf("expected a recorded completion with its split marker still present: body %q, ledger %s", f.state().Issue.Body, f.outcomes())
	}
	if !f.resyncReplanScheduled() {
		t.Fatal("resync dropped the source before finishing the split")
	}
	f.replanStep(decide.ActWait)

	if got := len(f.ledger()); got != len(before)+1 || len(f.created()) != 1 || len(h.specs) != 2 {
		t.Fatalf("expected one completion, one part and two model calls, got %d rows, %d calls", got, len(h.specs))
	}
	if strings.Contains(f.state().Issue.Body, issue.MarkerPrefix(issue.KindSplit)) {
		t.Fatalf("split marker remains after completion: %q", f.state().Issue.Body)
	}
}

func TestCeilingClosureStands(t *testing.T) {
	f, h := diagnosisFixture(t, `{"action":"scope","reason":"Scope may be obsolete","affected_attempts":[]}`, closeFinding(t),
		marshal(t, issue.ClosureResult{Verdict: issue.ClosureStands, Reason: "The issue still needs work."}))
	f.s.config().Limits = decidetest.SpendLimits()
	f.s.config().Limits.AttemptTimeout.Duration = time.Minute
	scriptReviewedCeilingScope(f, h, f.seedReplan(ledger.OutcomeDesign, decidetest.AttemptRow("")))
	f.edit(func(st *githubtest.State) { st.Issue.Body = closureSource })
	f.seed(func(d *issue.Document) { d.Ledger.Attempts[0].Cost = 6 })
	f.replanStep(decide.ActDiagnose)
	f.replanStep(decide.ActTriage)
	f.replanStep(decide.ActAssessClosure)
	f.restartReplan()
	f.replanStep(decide.ActEscalate)
	assertHeld(t, f)
	if len(h.specs) != 3 || f.state().PR.State != "open" || !branchPushed(f) {
		t.Fatalf("closure disagreement changed work: %v", f.state().Writes)
	}
}

// The replacement must be authored from the default branch and independently
// reviewed. The ordinary review cycle must allow the second author grant
// to answer a rejection, but a second rejection must not buy a third grant.
func TestCeilingRemainderReview(t *testing.T) {
	approval := jobstest.ReviewResultJSON(ledger.OutcomeApprove)
	results := []string{
		marshal(t, plannerResult{DecisionOwners: mechanicalOwners, Status: "plan", Plan: newPlanText, ExcludedOutcome: "malformed leases are rejected."}),
		replanDelivery,
	}
	raw := jobstest.ReviewResultJSON(ledger.OutcomeChanges, jobstest.BlockingAt("replacement.txt", 1, issue.GroundDoneWhen, 0))
	results = append(results, raw, jobstest.ConfirmReview(raw), replanDelivery, approval)
	f, h := ceilingSplitFixture(t, true, results...)
	h.scripts = []string{"", "", "", "test ! -e old-pr.txt\nprintf 'replacement\\n' > replacement.txt", "", "", "printf 'fixed\\n' > replacement.txt"}
	f.s.config().Limits.ReviewRounds = 3
	f.replanStep(decide.ActUnblock)
	part := f.created()[0].Number
	f.edit(func(st *githubtest.State) {
		st.Update(part, func(i *github.Issue) { i.State, i.StateReason = "closed", "completed" })
	})
	f.replanStep(decide.ActPlan)
	f.replanStep(decide.ActImplement)
	briefHas(t, h.specs[3].Brief, []string{newPlanText}, []string{priorPlanText, priorReviewText})
	if h.specs[3].Resume != "" || f.state().PR.Number == 70 {
		t.Fatal("remainder reused the original session or pull request")
	}
	f.replanStep(decide.ActReview)
	f.restartReplan()
	firstHead := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
	f.replanStep(decide.ActImplement)
	briefHas(t, h.specs[6].Brief, []string{"Review findings", "defect at replacement.txt:1"}, []string{priorReviewText})
	if f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7)) == firstHead {
		t.Fatal("the second author grant did not deliver a new head")
	}
	f.replanStep(decide.ActReview)
	f.restartReplan()
	f.edit(func(st *githubtest.State) { st.Update(part, func(i *github.Issue) { i.State = "open" }) })
	f.replanStep(decide.ActWait)
	if f.entry(7).InLane || f.entry(7).Owned {
		t.Fatal("the remainder's approved PR blocked other deliveries while its part was open")
	}
	f.edit(func(st *githubtest.State) {
		st.Update(part, func(i *github.Issue) { i.State, i.StateReason = "closed", "completed" })
	})
	f.replanStep(decide.ActMerge)
	head := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
	if st := f.state(); st.MergedSHA != head || len(h.specs) != len(results)+2 {
		t.Fatal("approved remainder did not merge mechanically")
	}
}
