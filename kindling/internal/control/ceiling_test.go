package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// A failed preparation consumes the one replacement even though it grants no
// model turn. Reconciliation after restart must not launch preparation again.
func TestCeilingReplacementPrepareFails(t *testing.T) {
	f, h := replanFixture(t, nil)
	f.s.config().Limits = spendLimits()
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
		attempts = append(attempts, failedRow(config.RoleImplementer, "Author failed", withStarted(at), withCost(2)))
		at = at.Add(time.Second)
	}
	stop := attempts[len(attempts)-1].Started
	diagnosis := &ledger.CeilingDiagnosis{
		Role: config.RoleImplementer, Stop: stop, Affected: []time.Time{stop},
		Blocked: "Author attempts exhausted", Cause: "Author fault",
	}
	attempts = append(attempts,
		ledger.Attempt{
			Role: config.RoleDiagnoser, Outcome: ledger.OutcomeDone, Started: at, Purpose: ledger.PurposeCeilingDiagnosis,
			CeilingDiagnosis: diagnosis, Triage: &ledger.Triage{Action: ledger.TriageExisting, Reason: diagnosis.Cause, BlockedBy: []int{41}},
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
	if next := f.next(); next.Kind != ActImplement || !next.Recovery {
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

// The same spend crossing must not grant ordinary author work, or another
// diagnosis if the result does not establish a fault on this issue.
func TestCeilingDiagnosisResults(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name, result    string
		disabled, spent bool
		calls           int
		scope           bool
	}{
		{"scope", `{"action":"scope","reason":"The work has two independent outcomes","affected_attempts":[]}`, false, false, 2, true},
		{"unrelated attempt", `{"action":"existing","reason":"Fix a bug","blocked_by":[41],"affected_attempts":["2000-01-01T00:00:00Z"]}`, false, false, 1, false},
		{"disabled", "", true, false, 0, false},
		{"already diagnosed", "", false, true, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := diagnosisFixture(t, tc.result)
			f.s.config().Limits = spendLimits()
			f.s.config().Limits.FiledDrafts = 20
			f.s.config().Limits.AttemptTimeout.Duration = time.Minute
			f.record(doneRow(config.RolePlanner, withStarted(at), withCost(6)))
			if tc.disabled {
				delete(f.s.config().Roles, config.RoleDiagnoser)
			}
			if tc.spent {
				f.seed(func(d *issue.Document) {
					d.Ledger.Attempts = append(d.Ledger.Attempts, failedRow(config.RoleDiagnoser, "No decision"))
				})
			}
			for range 4 {
				f.must()
				f.s.inflight.Wait()
				f.restartReplan()
			}
			assertHeld(t, f)
			// The loop holds in place of a diagnosis it cannot run.
			if tc.disabled && !strings.Contains(strings.Join(f.statements(), "\n"), "The diagnoser is disabled.") {
				t.Fatalf("hold does not say the diagnoser is disabled: %q", f.statements())
			}
			if len(h.specs) != tc.calls || (f.document().Ledger.ScopeDiagnosis() != nil) != tc.scope {
				t.Fatalf("calls %d, ledger %+v", len(h.specs), f.ledger())
			}
			if tc.scope {
				// Check the launched schema for the ceiling field and action choices.
				var schema struct {
					Required   []string
					Properties map[string]struct {
						Type  string
						Items struct{ Type string }
						Enum  []string
					}
				}
				if err := json.Unmarshal(h.specs[0].ResultSchema, &schema); err != nil {
					t.Fatal(err)
				}
				affected, ok := schema.Properties["affected_attempts"]
				if !ok || affected.Type != "array" || affected.Items.Type != "string" {
					t.Errorf("affected_attempts property = %+v (present: %t), want an array of strings", affected, ok)
				}
				if len(schema.Required) != len(schema.Properties) || !slices.Contains(schema.Required, "affected_attempts") {
					t.Errorf("required = %q for %d properties, want one entry per property including affected_attempts", schema.Required, len(schema.Properties))
				}
				want := []string{"scope", "existing", "task", "design", "maintainer"}
				if got := schema.Properties["action"].Enum; !slices.Equal(got, want) {
					t.Errorf("action enum = %q, want %q", got, want)
				}
			}
		})
	}
}

// Reject granting a review on the old build, rescoping the PR, losing the
// earlier capped finding, or buying another recovery with the same deferral.
func TestCeilingDiagnosedReview(t *testing.T) {
	for _, mode := range []string{"legacy", "new", "handmade", "unlinked", "unrelated", "unverified", "failed recovery"} {
		t.Run(mode, func(t *testing.T) {
			testCeilingDiagnosedReview(t, mode)
		})
	}
}

func testCeilingDiagnosedReview(t *testing.T, mode string) {
	raw := reviewResultJSON(ledger.OutcomeChanges, blockingAt("a.go", 9, issue.GroundRule, 1))
	h := &scriptedReviewer{results: []string{raw, confirmReview(raw)}}
	f, head := reviewFixture(t, h, false, "")
	f.s.config().Limits = spendLimits()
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
	if mode == "failed recovery" {
		h.results = []string{"{}", "{}"}
	}
	prior := followUpAt("a.go", 9, filingtest.TableDraft())
	prior.Disposition, prior.Capped = reviewpolicy.FollowUp, true
	f.seedReview(issue.Review{Head: head, Verdict: ledger.OutcomeApprove, Profile: "two/c/low", Summary: "Earlier approval", Findings: []issue.Finding{prior}})
	block := blockingAt("a.go", 9, issue.GroundRule, 1)
	block.Disposition = reviewpolicy.Block
	f.seedReview(issue.Review{Head: head, Verdict: ledger.OutcomeChanges, Profile: "two/c/low", Summary: "False rejection", Findings: []issue.Finding{block}})
	at := time.Now().Add(-time.Hour)
	var attempts []ledger.Attempt
	for range f.s.config().Limits.ReviewRounds {
		attempts = append(attempts, doneRow(config.RoleImplementer, withHead(head), withStarted(at), withCost(2)))
		at = at.Add(time.Second)
		attempts = append(attempts, ledger.Attempt{Role: config.RoleReviewer, Head: head, Outcome: ledger.OutcomeChanges, Started: at, Cost: 1})
		at = at.Add(time.Second)
	}
	f.add(github.Issue{Number: 41, Title: "Correct disposition", Labels: []github.Label{{Name: "bug"}}})
	old := f.repo.Run(f.repo.Origin, "rev-parse", "main")
	f.s.setBuildCommit(old)
	calls := 2
	if mode == "new" {
		f.s.config().Roles[config.RoleDiagnoser] = config.RoleSpec{Profiles: []string{"two/c/low", "two/d/low"}}
		// All rejections may be affected by the defect, but citing all of
		// them must not replenish the whole review cycle.
		var affected []time.Time
		for _, a := range attempts {
			if ledger.Reviews(a.Role) {
				affected = append(affected, a.Started)
			}
		}
		h.results = append([]string{fmt.Sprintf(`{"action":"existing","reason":"The cap promotes follow-ups","blocked_by":[41],"affected_attempts":%s}`, marshal(t, affected))}, h.results...)
		f.record(attempts...)
		f.replanStep(ActDiagnose)
		f.restartReplan()
		f.s.setBuildCommit(old)
		f.replanStep(ActUnblock)
		f.restartReplan()
		f.s.setBuildCommit(old)
		calls++
		briefHas(t, h.specs[0].Brief, []string{"Issue ceiling diagnosis", "Recorded charges", "False rejection", "9.00"}, nil)
	} else {
		attempts = append(attempts, ledger.Attempt{
			Role: config.RoleDiagnoser, Outcome: ledger.OutcomeDone, Started: at,
			Statement: &ledger.Statement{Cause: ledger.CauseBudget, Blocks: "Reviews did not converge"}, Triage: &ledger.Triage{Action: ledger.TriageExisting, Reason: "The cap promotes follow-ups", BlockedBy: []int{41}},
		})
		if mode == "unrelated" {
			// This deferral was applied for an ordinary triage decision,
			// not for the recorded diagnosis.
			at = at.Add(time.Second)
			attempts = append(attempts, ledger.Attempt{Role: config.RoleTriager, Outcome: ledger.OutcomeDone, Started: at, Triage: &ledger.Triage{Action: ledger.TriageExisting, BlockedBy: []int{41}}})
		}
		attempts = append(attempts, ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Started: at.Add(time.Second), Blockers: []int{41}})
		f.record(attempts...)
	}
	before := f.document().RecordedSpend()
	f.replanStep(ActWait)
	f.restartReplan()
	f.s.setBuildCommit(old)
	merged := mergeCeilingFix(f, mode)
	if mode == "unlinked" {
		// A mere cross-reference to a merged PR is insufficient evidence.
		f.s.setBuildCommit(merged)
		f.replanStep(ActEscalate)
		assertHeld(t, f)
		if len(h.specs) != 0 || f.document().RecordedSpend() != before {
			t.Fatal("unlinked merge granted work or changed spend")
		}
		return
	}
	if next := f.next(); next.Kind != ActWait || next.WaitStage != "Waiting for build" {
		t.Fatalf("next = %+v", next)
	}
	f.restartReplan()
	f.s.setBuildCommit(merged)
	if mode == "unverified" {
		f.s.setBuildCommit("")
		f.replanStep(ActEscalate)
		assertHeld(t, f)
		if len(h.specs) != 0 || f.document().RecordedSpend() != before {
			t.Fatal("unverified build granted work or changed spend")
		}
		return
	}
	if mode == "unrelated" {
		f.replanStep(ActEscalate)
		assertHeld(t, f)
		if len(h.specs) != 0 || f.document().RecordedSpend() != before {
			t.Fatalf("unrelated deferral granted work or changed spend")
		}
		return
	}
	reviewHead := head
	if mode != "handmade" {
		f.edit(func(st *githubtest.State) { st.TrackPR = true })
		if next := f.next(); next.Kind != ActRebase || next.Recovery {
			t.Fatalf("next = %+v, want ordinary prerequisite rebase", next)
		}
		f.replanStep(ActRebase)
		reviewHead = f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
		if reviewHead == head {
			t.Fatal("rebase did not move the head")
		}
	}
	f.replanStep(ActReview)
	f.restartReplan()
	f.s.setBuildCommit(merged)
	d := f.document()
	if mode == "failed recovery" {
		f.replanStep(ActEscalate)
		assertHeld(t, f)
		if len(h.specs) != 2 || d.RecordedSpend() <= before {
			t.Fatal("recovery was repeated or its spend lost")
		}
		return
	}
	if len(h.specs) != calls || d.RecordedSpend() <= before || attemptAllowance(d.Ledger, config.RoleImplementer, 3, nil) != 3 {
		t.Fatalf("calls %d, spend %f, ledger %+v", len(h.specs), d.RecordedSpend(), d.Ledger)
	}
	if rounds, _ := d.Ledger.Rejections(time.Time{}, config.RoleImplementer); rounds != f.s.config().Limits.ReviewRounds-1 {
		t.Fatalf("review recovery returned more than one round: %d rejections", rounds)
	}
	briefHas(t, h.specs[calls-2].Brief, []string{"Earlier approval"}, []string{"False rejection"})
	if got := f.postedReviews(); len(got) != 3 || got[2].Verdict != ledger.OutcomeApprove || got[2].Head != reviewHead {
		t.Fatalf("reviews %+v, repair brief %s", got, h.specs[calls-1].Brief)
	}
	if last := d.Ledger.Last(); last.Purpose != ledger.PurposeCeilingRecovery {
		t.Fatalf("purpose %+v", last)
	}
	if f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7)) != reviewHead || f.state().PR.State != "open" {
		t.Fatal("recovery changed the PR")
	}
	f.edit(func(st *githubtest.State) { st.CIStatus = "in_progress" })
	if next := f.next(); next.Kind != ActWait || next.WaitStage != "Running CI" {
		t.Fatalf("recovery bypassed required checks: %+v", next)
	}
	f.edit(func(st *githubtest.State) { st.CIStatus, st.CIConclusion = "completed", "success" })
	if next := f.next(); next.Kind == ActDiagnose || next.Kind == ActTriage || next.Kind == ActReview || strings.Contains(next.Reason, "scope") {
		t.Fatalf("repeated recovery %+v", next)
	}
}

// Reject repeated replacement grants, counting a replacement against the
// ordinary allowance, losing a successful planner's grant on restart, or
// holding a recovery whose fix can be installed by self-update.
func TestCeilingDiagnosedAuthorRecovery(t *testing.T) {
	// An invalid author result earns a schema repair within the same
	// attempt. Use a valid handover to end the replacement in one turn.
	handover := templated(t, author.ImplementerResult{Status: ledger.OutcomeStopped, Need: ledger.Need{
		Kind: ledger.NeedHandover, Summary: "The attempt failed", What: "Tried to implement the plan",
		Why: "The work still fails", State: "The change is incomplete", Suggest: "retry",
	}})
	for _, tc := range []struct {
		name, role, result string
		grant, after       ActionKind
		update             bool
	}{
		{"planner failed", config.RolePlanner, "{}", ActPlan, ActEscalate, false},
		{"planner done", config.RolePlanner, planResult(t), ActPlan, ActImplement, false},
		{"author failed", config.RoleImplementer, handover, ActImplement, ActEscalate, false},
		{"self-update", config.RolePlanner, planResult(t), ActPlan, ActImplement, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := diagnosisFixture(t, tc.result)
			f.s.config().Limits = spendLimits()
			f.s.config().Limits.FiledDrafts = 20
			f.s.config().Limits.AttemptTimeout.Duration = time.Minute
			f.s.config().Self.Sources = []string{"kindling/"}
			f.s.config().Self.Update = tc.update
			if !tc.update {
				f.s.config().Self.Rebuild = []string{"rebuild"}
			}
			limit := f.s.config().Limits.Attempts
			at := time.Now().Add(-time.Hour)
			var attempts []ledger.Attempt
			if tc.role == config.RoleImplementer {
				attempts = append(attempts, doneRow(config.RolePlanner, withStarted(at)))
				value := issue.Plan{Started: at, Text: priorPlanText}
				f.seed(func(d *issue.Document) {
					issue.AddRecord(&d.Plans, value, 7, issue.KeyMarker(issue.KindPlan, ledger.TimeKey(at)), renderPlan(value))
				})
				at = at.Add(time.Second)
			}
			for range limit {
				attempts = append(attempts, failedRow(tc.role, "Orchestrator fault", withStarted(at), withCost(2)))
				at = at.Add(time.Second)
			}
			attempts = append(attempts,
				ledger.Attempt{
					Role: config.RoleDiagnoser, Outcome: ledger.OutcomeDone, Started: at,
					Statement: &ledger.Statement{Cause: ledger.CauseBudget, Blocks: "Attempts did not converge"},
					Triage:    &ledger.Triage{Action: ledger.TriageExisting, Reason: "Correct the orchestrator fault", BlockedBy: []int{41}},
				},
				ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Started: at.Add(time.Second), Blockers: []int{41}},
			)
			f.record(attempts...)
			f.add(github.Issue{Number: 41, Title: "Correct orchestrator fault", Labels: []github.Label{{Name: "bug"}}})
			old := f.repo.Run(f.repo.Origin, "rev-parse", "main")
			f.s.setBuildCommit(old)

			f.replanStep(ActWait)
			f.restartReplan()
			f.s.setBuildCommit(old)
			if next := f.next(); next.Kind != ActWait || !strings.Contains(next.Reason, "#41") {
				t.Fatalf("waiting on fix: %+v", next)
			}
			merged := mergeCeilingFix(f, "legacy")
			if next := f.next(); next.Kind != ActWait || next.WaitStage != "Waiting for build" {
				t.Fatalf("next = %+v", next)
			}
			if tc.update {
				f.replanStep(ActWait)
				assertNotHeld(t, f)
				assertNoStatements(t, f)
				if !f.s.awaitingBuild[7] {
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
			}
			f.restartReplan()
			f.s.setBuildCommit(merged)
			f.replanStep(tc.grant)
			f.restartReplan()
			f.s.setBuildCommit(merged)

			if next := f.next(); next.Kind != tc.after {
				t.Fatalf("after replacement next = %s (%s), want %s", next.Kind, next.Reason, tc.after)
			}
			if tc.after == ActEscalate {
				f.replanStep(ActEscalate)
				assertHeld(t, f)
				heldLedger, heldStatements := f.ledger(), f.statements()
				f.restartReplan()
				f.s.setBuildCommit(merged)
				f.must()
				f.s.inflight.Wait()
				assertHeld(t, f)
				if !reflect.DeepEqual(f.ledger(), heldLedger) || !reflect.DeepEqual(f.statements(), heldStatements) {
					t.Fatal("restart changed the held issue's ledger or statements")
				}
			} else {
				assertNotHeld(t, f)
			}

			d := f.document()
			replacements := 0
			for _, a := range d.Ledger.Attempts {
				if a.Role == tc.role && a.Purpose == ledger.PurposeCeilingRecovery {
					replacements++
				}
			}
			if len(h.specs) != 1 || replacements != 1 {
				t.Fatalf("calls %d, replacements %d, ledger %+v", len(h.specs), replacements, d.Ledger)
			}
			if spent := d.Ledger.SpentAttempts(tc.role); spent != limit {
				t.Fatalf("spent attempts = %d, want %d", spent, limit)
			}
			if allowance := attemptAllowance(d.Ledger, tc.role, limit, nil); allowance != limit {
				t.Fatalf("allowance = %d, want %d", allowance, limit)
			}
			if (Observation{Facts: Facts{Snapshot: issue.Snapshot{Ledger: d.Ledger}}}).ReplacesRole(tc.role) {
				t.Fatal("replacement bypass is still available")
			}
		})
	}
}

func diagnosedBuildFixture(t *testing.T) *fixture {
	t.Helper()
	f, _ := diagnosisFixture(t)
	f.s.config().Limits = spendLimits()
	f.s.config().Self.Sources = []string{"kindling/"}
	f.s.config().Self.Update = true
	f.s.setBuildCommit(f.repo.Run(f.repo.Origin, "rev-parse", "main"))
	at := time.Now().Add(-time.Hour)
	f.record(
		failedRow(config.RolePlanner, "Orchestrator fault", withStarted(at), withCost(8)),
		ledger.Attempt{
			Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Started: at.Add(time.Second), Blockers: []int{41},
			CeilingDiagnosis: &ledger.CeilingDiagnosis{Role: config.RolePlanner, Stop: at, Affected: []time.Time{at}, Cause: "Orchestrator fault"},
		},
	)
	f.add(github.Issue{Number: 41, Title: "Correct orchestrator fault"})
	return f
}

// Reject waiting for a build when the source paths, the running build's
// identity, or a way to obtain a corrected build is missing.
func TestCeilingDiagnosedBuildInstallationHold(t *testing.T) {
	for _, tc := range []struct {
		name    string
		disable func(*Kindling)
	}{
		{"no sources", func(s *Kindling) { s.config().Self.Sources = nil }},
		{"no build identity", func(s *Kindling) { s.setBuildCommit("") }},
		{"no update or rebuild", func(s *Kindling) { s.config().Self.Update = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := diagnosedBuildFixture(t)
			mergeCeilingFix(f, "legacy")
			tc.disable(f.s)

			f.replanStep(ActEscalate)
			assertHeld(t, f)
			statements := f.statements()
			if len(statements) != 1 {
				t.Fatalf("statements = %q, want one installation hold", statements)
			}
			briefHas(t, statements[0], []string{
				"Installation: ", "no running build or rebuild procedure can be identified",
				"Install a build with an identifiable commit containing the linked fix, then release the issue.",
			}, nil)
		})
	}
}

// Reject waiting for a self-update that can only build the default branch
// when the diagnosed fix was merged to a maintenance branch.
func TestCeilingDiagnosedFixOffDefaultBranch(t *testing.T) {
	f := diagnosedBuildFixture(t)
	mergeCeilingFix(f, "maintenance")

	f.replanStep(ActEscalate)
	assertHeld(t, f)
	statements := f.statements()
	if len(statements) != 1 {
		t.Fatalf("statements = %q, want one installation hold", statements)
	}
	briefHas(t, statements[0], []string{
		"Installation: ", "the default branch does not contain the merge for #41",
		"Bring the linked fix's merge commit into the default branch", "Then release the issue.",
	}, nil)
}

// Reject using elapsed time since a lone failure or failed builds from
// before the fix as evidence that the corrected build keeps failing.
// Reject letting a fence in the diagnostic swallow the release instructions
// or rewriting the diagnostic to avoid that.
// Reject restarting the failure clock on a new head or requiring manual
// rebuild steps for the self-update hold.
func TestCeilingDiagnosedUpdateFailures(t *testing.T) {
	const output = "\n```\n## Build details"
	for _, tc := range []struct {
		name          string
		before, after []time.Duration
		hold          bool
		noRebuild     bool
		advanceHead   bool
	}{
		{name: "one failure", after: []time.Duration{5 * time.Hour}},
		{name: "failures short of the bound", after: []time.Duration{3*time.Hour + 59*time.Minute, 0}},
		{name: "failures containing the fix", before: []time.Duration{6 * time.Hour}, after: []time.Duration{4 * time.Hour, 0}, hold: true},
		{name: "failures before the fix", before: []time.Duration{6 * time.Hour, 5 * time.Hour}, after: []time.Duration{0}},
		{name: "successive heads without rebuild steps", after: []time.Duration{4 * time.Hour, 2 * time.Hour, 0}, hold: true, noRebuild: true, advanceHead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := diagnosedBuildFixture(t)
			if !tc.noRebuild {
				// Self-update governs the hold even when manual steps are configured.
				f.s.config().Self.Rebuild = []string{"rebuild"}
			}
			builds, building, now := 0, "", time.Now()
			var at time.Time // when the build in hand is recorded as failing
			f.s.updates.Builder = func(_ context.Context, commit string) (string, error) {
				builds++
				building = commit
				f.s.updates.Now = func() time.Time { return at }
				return "", fmt.Errorf("start-up check %d: unknown settings%s", builds, output)
			}
			fail := func(age time.Duration) {
				t.Helper()
				before := builds
				at = now.Add(-age)
				// The retry delay has passed since any earlier failure.
				f.s.updates.Now = func() time.Time { return now.Add(30 * time.Minute) }
				f.checkBuild()
				f.s.inflight.Wait()
				if builds != before+1 || !f.s.updates.Failing() {
					t.Fatal("checkBuild did not record the failed update")
				}
			}
			if len(tc.before) > 0 {
				f.repo.Commit("main", map[string]string{"kindling/before.go": "package main\n"}, "change kindling before the fix")
				for _, age := range tc.before {
					fail(age)
				}
			}
			mergeCeilingFix(f, "legacy")
			head := f.repo.Commit("main", map[string]string{"kindling/later.go": "package main\n"}, "change kindling after the fix")
			for i, age := range tc.after {
				if tc.advanceHead && i > 0 {
					path := fmt.Sprintf("kindling/later%d.go", i)
					head = f.repo.Commit("main", map[string]string{path: "package main\n"}, "advance kindling after the fix")
				}
				fail(age)
				if tc.advanceHead {
					if building != head {
						t.Fatalf("failed update %d built commit %s, want %s", i+1, building, head)
					}
				}
			}

			if !tc.hold {
				if next := f.next(); next.Kind != ActWait || next.WaitStage != "Waiting for build" {
					t.Fatalf("next = %+v, want to wait for the build", next)
				}
				f.replanStep(ActWait)
				assertNotHeld(t, f)
				assertNoStatements(t, f)
				return
			}
			f.replanStep(ActEscalate)
			assertHeld(t, f)
			statements := f.statements()
			if len(statements) != 1 {
				t.Fatalf("statements = %q, want one installation hold", statements)
			}
			briefHas(t, statements[0], []string{
				"Installation: ", "Kindling's own update keeps failing", "start-up check 3: unknown settings",
				"Correct the cause of the update error", "Then release the issue.",
			}, []string{"no running build or rebuild procedure can be identified"})

			wantDiagnostic := fmt.Sprintf("the update to %s failed and is retried after %s: start-up check 3: unknown settings%s\n", issue.ShortSHA(head), 30*time.Minute, output)
			var block strings.Builder
			var prose []string
			foundDiagnostic := false
			for line := range field.MarkdownLines(statements[0]) {
				switch {
				case line.Fence == "":
					prose = append(prose, line.Text)
				case line.Opener:
					block.Reset()
				case line.Closer:
					if block.String() == wantDiagnostic {
						foundDiagnostic = true
					}
				default:
					block.WriteString(line.Text)
				}
			}
			if !foundDiagnostic {
				t.Errorf("statement has no fenced block containing the literal diagnostic %q:\n%s", wantDiagnostic, statements[0])
			}
			for _, prefix := range []string{"**Why the orchestrator cannot resolve it.**", "**What to do.**", "**Then** remove"} {
				if !slices.ContainsFunc(prose, func(line string) bool { return strings.HasPrefix(line, prefix) }) {
					t.Errorf("statement has no unfenced line beginning with %q:\n%s", prefix, statements[0])
				}
			}
		})
	}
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
			o, err := f.s.observe(ctx, 7)
			if err != nil {
				t.Fatal(err)
			}
			act := deriveUnder(f.s, o, f.s.config().Limits)
			if act.Kind != ActEscalate || !errors.Is(o.RecoveryProblem, ErrRecoveryUpdateFailed) || act.Statement.Category != ledger.CategoryInstallation {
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
				f.replanStep(ActWait)
				if !f.s.awaitingBuild[7] {
					t.Fatal("the recovery wait did not make the update due")
				}
			}

			other := CeilingHold(o.Facts, "The restricted triage is spent.")
			if err := f.s.handOver(ctx, o, *other.Statement); err != nil {
				t.Fatal(err)
			}
			assertHeld(t, f)
		})
	}
}

// Reject replacing an unrelated fixer, buying a second author grant after a
// failed replacement, or bypassing checks and review after a successful one.
func TestCeilingDiagnosedRebaseRepairRecovery(t *testing.T) {
	handover := templated(t, author.ImplementerResult{Status: ledger.OutcomeStopped, Need: ledger.Need{
		Kind: ledger.NeedHandover, Summary: "The attempt failed", What: "Tried to repair the change",
		Why: "The work still fails", State: "The change is incomplete", Suggest: "retry",
	}})
	for _, mode := range []string{"legacy", "legacy amended head", "legacy rejected review", "stopping attempt", "affected attempt", "unrelated fixer", "undelivered fixer", "rejected review", "failed replacement"} {
		t.Run(mode, func(t *testing.T) {
			result := replanDelivery
			if mode == "failed replacement" {
				result = handover
			}
			f, h := replanFixture(t, []string{result}, ": > repaired")
			f.s.config().Limits = spendLimits()
			f.s.config().Limits.AttemptTimeout.Duration = time.Minute
			f.s.config().Self.Sources = []string{"kindling/"}
			f.s.config().Self.Rebuild = []string{"rebuild"}
			for name, model := range f.s.config().Models {
				model.Price.Input = 1e5
				f.s.config().Models[name] = model
			}
			old := f.seedReplan(ledger.OutcomeApprove, ledger.Attempt{})
			if mode == "rejected review" || mode == "legacy rejected review" {
				f.seedReview(issue.Review{Head: old, Verdict: ledger.OutcomeChanges, Summary: "Outstanding rejection", Profile: "two/d/low"})
			}
			head := f.repo.Commit(issue.BranchName(7), map[string]string{"base.txt": "rebased\n"}, "Rebase")
			f.edit(func(st *githubtest.State) {
				st.Behind, st.CIConclusion = 1, "failure"
				st.MainSHA, st.MainLog = head, "integration mismatch"
				st.MainJobs = []github.Job{{ID: 42, Name: "Integration", Status: "completed", Conclusion: "failure"}}
			})
			at := time.Now().Add(-time.Hour)
			attempts := []ledger.Attempt{planned()}
			limit := f.s.config().Limits.Attempts
			for range limit {
				attempts = append(attempts, doneRow(config.RoleImplementer, withHead(old), withStarted(at), withCost(2)))
				at = at.Add(time.Second)
			}
			if mode == "rejected review" || mode == "legacy rejected review" {
				attempts = append(attempts, reviewRow(config.RoleReviewer, ledger.OutcomeChanges, old, withStarted(at)))
				at = at.Add(time.Second)
			}
			unrelated := at
			attempts = append(attempts, endedRow(config.RoleFixer, ledger.OutcomeChecksFailed, withFrom("other-head"), withStarted(unrelated), withCost(1)))
			at = at.Add(time.Second)
			delivery := rebasedRow(old, head, withStarted(at))
			at = at.Add(time.Second)
			stop := at
			from := head
			if mode == "legacy amended head" {
				from = "head-before-amend"
			}
			if mode == "undelivered fixer" {
				from = "another-rebase"
			} else {
				// A legacy clean delivery is constructed after its fixer.
				delivery.Started = stop.Add(time.Second)
			}
			attempts = append(attempts, delivery)
			attempts = append(attempts, endedRow(config.RoleFixer, ledger.OutcomeChecksFailed, withFrom(from), withStarted(stop), withCost(1), withDetail("mechanical repair failed")))
			at = at.Add(2 * time.Second)
			diagnosis := &ledger.CeilingDiagnosis{
				Role: config.RoleFixer, Head: head, Stop: stop,
				Blocked: "Repeated rebase repairs", Cause: "Correct the repair handover",
			}
			if mode == "affected attempt" || mode == "unrelated fixer" {
				diagnosis.Stop = unrelated
				if mode == "affected attempt" {
					diagnosis.Affected = []time.Time{stop}
				}
			}
			diagnoser := ledger.Attempt{
				Role: config.RoleDiagnoser, Outcome: ledger.OutcomeDone, Started: at, Cost: 1,
				Purpose: ledger.PurposeCeilingDiagnosis, CeilingDiagnosis: diagnosis,
				Statement: &ledger.Statement{Cause: ledger.CauseBudget, Blocks: diagnosis.Blocked},
				Triage:    &ledger.Triage{Action: ledger.TriageExisting, Reason: diagnosis.Cause, BlockedBy: []int{41}},
			}
			deferral := ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Started: at.Add(time.Second), Blockers: []int{41}, CeilingDiagnosis: diagnosis}
			if strings.HasPrefix(mode, "legacy") {
				diagnoser.Purpose, diagnoser.CeilingDiagnosis, deferral.CeilingDiagnosis = "", nil, nil
			}
			f.record(append(attempts, diagnoser, deferral)...)
			before := float64(2*limit + 3)
			prior := f.document()
			f.add(github.Issue{Number: 41, Title: "Correct the repair handover", Labels: []github.Label{{Name: "bug"}}})
			build := f.repo.Run(f.repo.Origin, "rev-parse", "main")
			f.s.setBuildCommit(build)
			f.replanStep(ActWait)
			f.restartReplan()
			f.s.setBuildCommit(build)
			installed := mergeCeilingFix(f, "handmade")
			if next := f.next(); next.Kind != ActWait || next.WaitStage != "Waiting for build" {
				t.Fatalf("before installation: %+v", next)
			}
			f.restartReplan()
			f.s.setBuildCommit(installed)
			if spend := f.document().RecordedSpend(); spend != before {
				t.Fatalf("spend before replacement = %f, want %f", spend, before)
			}
			if mode == "undelivered fixer" {
				f.replanStep(ActRebase)
				if rebased := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7)); rebased == head {
					t.Fatal("rebase did not move the head")
				}
				f.edit(func(st *githubtest.State) { st.Behind = 0 })
			}
			next := f.next()
			if mode == "unrelated fixer" || mode == "undelivered fixer" {
				if next.Kind != ActEscalate || !strings.Contains(next.Reason, "does not explain the next step") || len(h.specs) != 0 {
					t.Fatalf("unrelated fault: %+v, calls %d", next, len(h.specs))
				}
				f.replanStep(ActEscalate)
				assertHeld(t, f)
				return
			}
			if next.Kind != ActImplement || !next.Recovery || fixOf(next).Repair == nil {
				t.Fatalf("next = %+v, want the replacement author", next)
			}
			f.replanStep(ActImplement)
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
			if mode == "rejected review" || mode == "legacy rejected review" {
				briefHas(t, h.specs[0].Brief, []string{"Outstanding rejection", "## Review findings"}, nil)
			}
			if mode == "failed replacement" {
				if next := f.next(); next.Kind != ActEscalate || !strings.Contains(next.Reason, "The replacement step failed.") {
					t.Fatalf("failed replacement: %+v", next)
				}
				f.replanStep(ActEscalate)
				f.restartReplan()
				f.s.setBuildCommit(installed)
				f.must()
				f.s.inflight.Wait()
				assertHeld(t, f)
				if len(h.specs) != 1 {
					t.Fatal("restart granted another replacement")
				}
				return
			}
			if pr := f.state().PR; pr.Number != 70 || pr.State != "open" || githubtest.MergeRequested(f.state()) {
				t.Fatalf("replacement changed PR disposition: %+v", pr)
			}
			f.edit(func(st *githubtest.State) { st.CIStatus = "in_progress" })
			if next := f.next(); next.Kind != ActWait || next.WaitStage != "Running CI" {
				t.Fatalf("replacement bypassed CI: %+v", next)
			}
			f.edit(func(st *githubtest.State) { st.CIStatus, st.CIConclusion = "completed", "success" })
			if next := f.next(); next.Kind != ActReview || next.Recovery {
				t.Fatalf("replacement bypassed normal review: %+v", next)
			}
		})
	}
}

// Reject spending the replacement on mechanical turns, forgetting the
// verified rewrite on restart, or holding when CI leaves new judgments to do.
func TestCeilingRecoveryRebasesBeforeReplacing(t *testing.T) {
	for _, mode := range []string{"conflicting", "base moves after selection"} {
		t.Run(mode, func(t *testing.T) {
			const done = `{"status":"done","drafts":[]}`
			late := mode == "base moves after selection"
			results := []string{done, done}
			scripts := []string{"printf 'resolved\n' > old-pr.txt", "touch repaired"}
			fixMode := "legacy"
			if late {
				fixMode = "handmade"
				raw := reviewResultJSON(ledger.OutcomeChanges, blockingAt("old-pr.txt", 1, issue.GroundRegression, 0))
				results = append(results, ordinaryVerdict, raw, confirmReview(raw))
				scripts = append(scripts, "", "", "")
			}
			f, h, head, build := ceilingRebaseFixture(t, config.RoleImplementer, fixMode,
				append(results, replanDelivery), append(scripts, "touch replacement")...)
			f.s.config().Commands.Check = []string{"bash", "-ec", "test -f repaired"}
			if late {
				f.s.config().Roles[config.RoleRiskJudge] = config.RoleSpec{Profiles: []string{"two/c/low"}}
				if next := f.next(); next.Kind != ActImplement || !next.Recovery || fixOf(next).Head != head {
					t.Fatalf("before the base moved = %+v, want author recovery on %s", next, head)
				}
			}
			before := f.document().RecordedSpend()
			conflictCeilingBase(f)
			if next := f.next(); next.Kind != ActRebase || next.Recovery || next.Escalated {
				t.Fatalf("next = %+v, want ordinary rebase", next)
			}
			f.replanStep(ActRebase)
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
				if late {
					st.CIConclusion = "success"
				}
			})
			if late {
				f.replanStep(ActJudgeRisk)
				f.replanStep(ActReview)
				if judge, reviewer := f.lastAttempt(config.RoleRiskJudge), f.lastAttempt(config.RoleReviewer); judge.Head != rebased ||
					judge.Purpose != "ordinary" || reviewer.Purpose != "ordinary" || reviewer.Outcome != ledger.OutcomeChanges {
					t.Fatalf("expected ordinary judgment and rejection on the rebase, got %+v and %+v", judge, reviewer)
				}
			}
			if next := f.next(); next.Kind != ActImplement || !next.Recovery || fixOf(next).Head != rebased {
				t.Fatalf("after rebase = %+v, want author recovery on %s", next, rebased)
			}
			f.replanStep(ActImplement)
			assertNotHeld(t, f)
			assertNoStatements(t, f)
			f.edit(func(st *githubtest.State) { st.CIConclusion = "failure" })
			f.replanStep(ActEscalate)
			assertVerifiedRecoveryHold(t, f, "The replacement step has already been granted.")
			fault, grants := f.document().Ledger.CeilingFault()
			if fault == nil || fault.CeilingDiagnosis.Head != head || !oneCeilingReplacement(grants, config.RoleImplementer) || len(h.specs) != len(h.results) {
				t.Fatalf("expected one author replacement anchored to %s, got %d launches and ledger %q", head, len(h.specs), f.outcomes())
			}
		})
	}
}

// Reject replacing a suspended author job with a resolver or discarding a
// suspended author rebase when the conflict clears. A foreign head still holds.
func TestCeilingRecoveryResumesAfterBuildSwitch(t *testing.T) {
	for _, tc := range []struct {
		name        string
		kind        ActionKind
		below       bool
		foreignHead bool
	}{
		{name: "author at ceiling", kind: ActImplement},
		{name: "author below ceiling", kind: ActImplement, below: true},
		{name: "escalated rebase with conflict gone", kind: ActRebase},
		{name: "foreign head", kind: ActImplement, foreignHead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const role = config.RoleImplementer
			results := []string{replanDelivery}
			scripts := []string{"printf finished > replacement.txt\n" + holdChild}
			if tc.kind == ActRebase {
				unresolved := marshal(t, author.ImplementerResult{Status: ledger.OutcomeStopped, Need: ledger.Need{
					Kind: ledger.NeedDesign, Summary: "Requires judgment", What: "The edits conflict.", Why: "The author must reconcile their meaning.",
				}})
				results = append([]string{unresolved}, results...)
				scripts = []string{"", "printf resolved > old-pr.txt\n" + scripts[0]}
			}
			f, h, head, build := ceilingRebaseFixture(t, role, "legacy", results, scripts...)
			h.reported = []int{len(results) - 1}
			f.s.config().Commands.Check = []string{"bash", "-ec", "test -f replacement.txt"}
			t.Cleanup(f.s.inflight.Wait)
			if tc.kind == ActRebase {
				conflictCeilingBase(f)
				f.replanStep(ActRebase)
			}
			if next := f.next(); next.Kind != tc.kind || !next.Recovery || next.Escalated != (tc.kind == ActRebase) {
				t.Fatalf("before switch = %+v, want recovery %s", next, tc.kind)
			}
			before := f.document().Ledger
			f.must()
			work := f.s.ws.IssueWorktree(7)
			waitSwitchMarker(t, work, "ready")
			f.s.drainForSwitch()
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
			if tc.kind == ActRebase {
				f.repo.Run(f.repo.Origin, "revert", "--no-edit", "HEAD")
				f.edit(func(st *githubtest.State) {
					st.Behind, st.PR.Mergeable, st.PR.MergeableState = 2, new(true), "clean"
					st.CIConclusion = "success"
				})
			} else {
				conflictCeilingBase(f)
			}
			if tc.foreignHead {
				f.repo.Commit(issue.BranchName(7), map[string]string{"foreign.txt": "foreign edit\n"}, "advance the PR head")
				f.replanStep(ActEscalate)
				assertVerifiedRecoveryHold(t, f, "The interrupted head or plan changed before recovery.")
				if len(h.specs) != len(results) {
					t.Fatalf("foreign head launched another turn: %d launches", len(h.specs))
				}
				return
			}

			if next := f.next(); next.Kind != tc.kind || !next.Recovery || next.Escalated != (tc.kind == ActRebase) {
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
			if tc.kind == ActImplement {
				if next := f.next(); next.Kind != ActRebase || next.Recovery || next.Escalated {
					t.Fatalf("after delivery = %+v, want ordinary rebase", next)
				}
			}
		})
	}
}

// Reject rebuilding the fix brief from observations after a base move. The
// first switch saves a completed result, so only the job checkpoint can carry
// the original CI evidence into the reload turn that the second switch interrupts.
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

			if next := f.next(); next.Kind != ActFix || !next.Recovery {
				t.Fatalf("before switch = %+v, want recovery fix", next)
			}
			before := f.document().Ledger
			t.Cleanup(f.s.inflight.Wait)
			f.must()
			waitSwitchMarker(t, firstGate, "ready")
			f.s.drainForSwitch()
			releaseSwitchChild(t, firstGate)
			f.s.inflight.Wait()
			entry := assertSuspended(t, f, before)

			f.restartReplan()
			f.s.setBuildCommit(build)
			conflictCeilingBase(f)
			if next := f.next(); next.Kind != ActFix || !next.Recovery {
				t.Fatalf("after base move = %+v, want suspended recovery fix", next)
			}
			t.Cleanup(f.s.inflight.Wait)
			f.must()
			waitSwitchMarker(t, secondGate, "ready")
			f.s.drainForSwitch()
			f.s.inflight.Wait()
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
			f.replanStep(ActFix)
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

// Reject accepting a foreign push even after Kindling delivered a rebase,
// or treating nits alone as evidence of a recovery rebase.
func TestCeilingRecoveryHoldsUnrelatedHead(t *testing.T) {
	for _, mode := range []string{"foreign push", "foreign push after rebase", "nit edit without rebase"} {
		t.Run(mode, func(t *testing.T) {
			f, h, _, _ := ceilingRebaseFixture(t, config.RoleImplementer, "handmade",
				[]string{`{"status":"done","drafts":[]}`}, "printf 'resolved\n' > old-pr.txt")
			wantLaunches := 0
			if mode == "foreign push after rebase" {
				conflictCeilingBase(f)
				f.replanStep(ActRebase)
				wantLaunches = 1
			}
			from := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
			head := f.repo.Commit(issue.BranchName(7), map[string]string{"change.txt": "new edit\n"}, mode)
			if mode == "nit edit without rebase" {
				nit := doneRow(config.RoleFixer, withFrom(from), withHead(head), withStarted(time.Now()))
				nit.Nit = true
				f.record(append(f.ledger(), nit)...)
			}
			f.edit(func(st *githubtest.State) {
				st.Behind, st.PR.Mergeable, st.PR.MergeableState = 0, nil, ""
				st.CIStatus = "in_progress"
			})
			f.replanStep(ActEscalate)
			assertVerifiedRecoveryHold(t, f, "The interrupted head or plan changed before recovery.")
			if len(h.specs) != wantLaunches {
				t.Fatalf("got %d launches, want %d", len(h.specs), wantLaunches)
			}
			f.removeLabel(issue.LabelActionNeeded)
			f.replanStep(ActNone)
			f.removePRLabel(issue.LabelActionNeeded)
			f.replanStep(ActRelease)
			f.edit(func(st *githubtest.State) { st.CIStatus, st.CIConclusion = "completed", "success" })
			requireNext(t, f, ActReview)
		})
	}
}

// Reject binding recovery to a failed intermediate head through either the
// resolver's or clean rebase's row, including through an earlier delivery.
func TestCeilingRecoveryHoldsUndeliveredRebaseHead(t *testing.T) {
	for _, tc := range []struct {
		name          string
		conflict      bool
		priorDelivery bool
	}{
		{name: "resolved conflict", conflict: true},
		{name: "clean rebase"},
		{name: "after a delivered rebase", priorDelivery: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const done = `{"status":"done","drafts":[]}`
			results, scripts := []string{done}, []string{"touch repaired"}
			if tc.conflict {
				results = append(results, done)
				scripts = append([]string{"printf 'resolved\n' > old-pr.txt"}, scripts...)
			}
			f, h, original, _ := ceilingRebaseFixture(t, config.RoleImplementer, "legacy", results, scripts...)
			f.s.config().Commands.Check = []string{"bash", "-ec", "test -f repaired"}
			if tc.conflict {
				conflictCeilingBase(f)
			} else {
				f.edit(func(st *githubtest.State) {
					st.Behind, st.PR.Mergeable, st.PR.MergeableState = 1, new(true), "clean"
				})
			}
			branch := issue.BranchName(7)
			if tc.priorDelivery {
				passingBase := f.repo.Commit("main", map[string]string{"repaired": ""}, "advance base with passing checks")
				f.replanStep(ActRebase)
				if first := f.repo.Run(f.repo.Origin, "rev-parse", branch); first == original || len(h.specs) != 0 {
					t.Fatalf("first rebase head = %s after %d launches, want a clean delivery from %s", first, len(h.specs), original)
				}
				f.repo.Run(f.repo.Origin, "revert", "--no-edit", passingBase)
			}
			f.replanStep(ActRebase)
			pushed := f.repo.Run(f.repo.Origin, "rev-parse", branch)
			fixer := f.lastAttempt(config.RoleFixer)
			if fixer.Head != pushed || fixer.From == "" || fixer.From == pushed {
				t.Fatalf("fixer = %+v, want a rewrite from the intermediate commit to %s", fixer, pushed)
			}
			f.edit(func(st *githubtest.State) {
				st.Behind, st.PR.Mergeable, st.PR.MergeableState = 0, nil, ""
				st.CIStatus = "in_progress"
			})
			if next := f.next(); next.Kind != ActWait || next.WaitStage != "Running CI" {
				t.Fatalf("next on delivered head = %+v, want to wait for CI", next)
			}

			// The intermediate commit exists in the mirror but was never pushed.
			f.repo.Run(f.s.ws.Mirror(), "push", "--force", f.repo.Origin, fixer.From+":refs/heads/"+branch)
			f.replanStep(ActEscalate)
			assertVerifiedRecoveryHold(t, f, "The interrupted head or plan changed before recovery.")
			if len(h.specs) != len(results) {
				t.Fatalf("got %d launches, want %d", len(h.specs), len(results))
			}
		})
	}
}

// Reject holding the head Kindling just edited, or skipping restoration
// when the nit edit fails CI after a recovery rebase cleared the failure.
func TestCeilingRecoverySettlesNitsAfterRebase(t *testing.T) {
	for _, ci := range []string{"success", "failure"} {
		t.Run(ci, func(t *testing.T) {
			f, h, head, build := ceilingRebaseFixture(t, config.RoleImplementer, "legacy",
				[]string{doneResult(t)}, "printf 'Changed\n' > old-pr.txt")
			finding := nitAt("old-pr.txt", 1)
			finding.Disposition = reviewpolicy.Nit
			f.seedReview(issue.Review{
				Head: head, Verdict: ledger.OutcomeApprove, Profile: "two/d/low",
				Findings: []issue.Finding{finding}, Nits: issue.ReviewNits{Status: issue.NitPending},
			})
			f.edit(func(st *githubtest.State) { st.Behind = 1 })
			f.replanStep(ActRebase)
			rebased := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
			f.edit(func(st *githubtest.State) { st.Behind, st.CIConclusion = 0, "success" })
			f.replanStep(ActNits)
			edit := f.lastAttempt(config.RoleImplementer)
			if !edit.Nit || edit.From != rebased || edit.Head == "" || edit.Head == rebased || edit.Purpose != "ordinary" {
				t.Fatalf("expected an ordinary nit edit from %s, got %+v", rebased, edit)
			}

			f.restartReplan()
			f.s.setBuildCommit(build)
			f.edit(func(st *githubtest.State) { st.CIStatus = "in_progress" })
			f.replanStep(ActWait)
			f.edit(func(st *githubtest.State) { st.CIStatus, st.CIConclusion = "completed", ci })
			want := edit.Head
			if ci == "failure" {
				f.replanStep(ActRestoreNits)
				requireDroppedNit(t, f, rebased, "Required CI failed")
				f.edit(func(st *githubtest.State) { st.CIConclusion = "success" })
				want = rebased
			}
			f.replanStep(ActMerge)
			if f.mergedHead() != want || len(h.specs) != 1 {
				t.Fatalf("merged %s after %d launches, want %s after one nit attempt", f.mergedHead(), len(h.specs), want)
			}
			assertNotHeld(t, f)
			assertNoStatements(t, f)
		})
	}
}

// Reject giving the author a replacement for another role's diagnosed fault.
func TestCeilingRecoveryRebaseHandsOffToAuthor(t *testing.T) {
	for _, role := range []string{config.RoleImplementer, config.RoleReviewer} {
		t.Run(role, func(t *testing.T) {
			unresolved := marshal(t, author.ImplementerResult{Status: ledger.OutcomeStopped, Need: ledger.Need{
				Kind: ledger.NeedDesign, Summary: "Requires judgment", What: "The edits conflict.", Why: "The author must reconcile their meaning.",
			}})
			f, h, _, _ := ceilingRebaseFixture(t, role, "legacy", []string{unresolved, replanDelivery},
				"", "printf 'resolved by the author\n' > old-pr.txt")
			conflictCeilingBase(f)
			f.replanStep(ActRebase)
			if resolver := f.lastAttempt(config.RoleResolver); resolver.Purpose != "ordinary" || resolver.Outcome == ledger.OutcomeDone {
				t.Fatalf("expected an ordinary failed resolver, got %+v", resolver)
			}
			if role == config.RoleImplementer {
				if next := f.next(); next.Kind != ActRebase || !next.Escalated || !next.Recovery {
					t.Fatalf("next = %+v, want author replacement in the conflicting worktree", next)
				}
				f.replanStep(ActRebase)
				_, grants := f.document().Ledger.CeilingFault()
				if len(h.specs) != 2 || !oneCeilingReplacement(grants, role) || f.lastAttempt(role).Outcome != ledger.OutcomeDone {
					t.Fatalf("expected one successful replacement, got %d launches and ledger %q", len(h.specs), f.outcomes())
				}
				assertNotHeld(t, f)
				assertNoStatements(t, f)
				return
			}
			f.replanStep(ActEscalate)
			assertVerifiedRecoveryHold(t, f, "The rebase before recovery failed and needs the author.", role, "the resolver could not resolve it")
			if len(h.specs) != 1 {
				t.Fatalf("got %d launches, want only the resolver", len(h.specs))
			}
		})
	}
}

// Reject spending the author's replacement on either outcome of a mechanical
// fix, or restoring the provisional replacement when a clean rebase resumes.
func TestCeilingRecoveryCleanEscalatedRebaseKeepsReplacement(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outcome string
		resume  bool
	}{
		{name: "fixer passes", outcome: ledger.OutcomeDone},
		{name: "fixer fails", outcome: ledger.OutcomeChecksFailed},
		{name: "fixer resumes", outcome: ledger.OutcomeDone, resume: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const role = config.RoleImplementer
			const done = `{"status":"done","drafts":[]}`
			unresolved := marshal(t, author.ImplementerResult{Status: ledger.OutcomeStopped, Need: ledger.Need{
				Kind: ledger.NeedDesign, Summary: "Requires judgment", What: "The edits conflict.", Why: "The author must reconcile their meaning.",
			}})
			fixerScript, authorScript := "touch repaired", "touch replacement"
			if tc.outcome == ledger.OutcomeChecksFailed {
				fixerScript, authorScript = "touch discarded", "touch repaired replacement"
			}
			if tc.resume {
				fixerScript += "\n" + holdChild
			}
			f, h, head, build := ceilingRebaseFixture(t, role, "legacy", []string{unresolved, done, replanDelivery}, "", fixerScript, authorScript)
			check := []string{"bash", "-ec", "test -f repaired"}
			f.s.config().Commands.Check = check
			conflictCeilingBase(f)
			f.replanStep(ActRebase)
			f.repo.Run(f.repo.Origin, "rm", "old-pr.txt")
			f.repo.Commit("main", nil, "remove conflicting addition from the base")
			f.edit(func(st *githubtest.State) {
				st.Behind, st.PR.Mergeable, st.PR.MergeableState = 1, new(true), "clean"
			})
			if next := f.next(); next.Kind != ActRebase || !next.Escalated || !next.Recovery {
				t.Fatalf("next = %+v, want escalated rebase with provisional author recovery", next)
			}

			var suspended issue.SuspendedAttempt
			if tc.resume {
				h.reported = []int{1}
				before := f.document().Ledger
				f.must()
				work := f.s.ws.IssueWorktree(7)
				waitSwitchMarker(t, work, "ready")
				f.s.drainForSwitch()
				releaseSwitchChild(t, work)
				f.s.inflight.Wait()
				suspended = assertSuspended(t, f, before)

				f.restartReplan()
				t.Cleanup(f.s.inflight.Wait)
				f.s.setBuildCommit(build)
				if next := f.next(); next.Kind != ActRebase || !next.Escalated || !next.Recovery {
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
			} else {
				f.replanStep(ActRebase)
			}

			rebased := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
			fixer := f.lastAttempt(config.RoleFixer)
			if rebased == head || fixer.Outcome != tc.outcome || fixer.Purpose != "ordinary" || !slices.ContainsFunc(f.ledger(), func(a ledger.Attempt) bool {
				return a.Outcome == ledger.OutcomeRebased && a.From == head && a.Head != head
			}) {
				t.Fatalf("expected a rewrite of %s and an ordinary fixer with outcome %s, got head %s, fixer %+v, ledger %q",
					head, tc.outcome, rebased, fixer, f.outcomes())
			}
			if tc.resume && (!fixer.Started.Equal(suspended.Attempt.Started) || f.document().Suspended != nil) {
				t.Fatalf("fixer did not finish the suspended attempt: %+v", fixer)
			}
			assertNotHeld(t, f)

			f.restartReplan()
			f.s.setBuildCommit(build)
			f.edit(func(st *githubtest.State) { st.Behind = 0 })
			if next := f.next(); next.Kind != ActImplement || !next.Recovery || fixOf(next) == nil || fixOf(next).Head != rebased ||
				tc.outcome == ledger.OutcomeChecksFailed && fixOf(next).Repair == nil {
				t.Fatalf("after rebase = %+v, want author replacement on %s", next, rebased)
			}
			f.replanStep(ActImplement)
			assertNotHeld(t, f)
			assertNoStatements(t, f)
			_, grants := f.document().Ledger.CeilingFault()
			if !oneCeilingReplacement(grants, role) || f.lastAttempt(role).Outcome != ledger.OutcomeDone || len(h.specs) != len(h.results) {
				t.Fatalf("expected one successful author replacement and %d launches, got %d launches and ledger %q",
					len(h.results), len(h.specs), f.outcomes())
			}
		})
	}
}

// Reject dropping the installed fix or replacing the resolver's requested
// maintainer action with the generic recovery instructions.
func TestCeilingRecoveryResolverMaintainerHold(t *testing.T) {
	need := ledger.Need{
		Kind: ledger.NeedMaintainer, Category: "access",
		Summary: "Grant access to the migration record",
		What:    "The conflicting edits refer to a restricted migration record.",
		Why:     "Only the maintainer can grant access to the record.",
		Do:      "Grant the resolver read access to the migration record.",
	}
	stopped := marshal(t, author.ImplementerResult{Status: ledger.OutcomeStopped, Need: need})
	f, h, _, _ := ceilingRebaseFixture(t, config.RoleImplementer, "legacy", []string{stopped})
	conflictCeilingBase(f)
	f.replanStep(ActRebase)
	f.replanStep(ActEscalate)

	assertHeld(t, f)
	statements := f.statements()
	if len(statements) != 1 {
		t.Fatalf("statements = %q, want one hold", statements)
	}
	briefHas(t, statements[0], []string{
		need.Summary, need.What + "\n\nThe running build contains the diagnosed fix from #41.", need.Why, need.Do,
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

// Reject treating a failed fixer as an unexplained step once its rebase
// has been delivered and CI asks the author to repair it.
func TestCeilingRecoveryFailedRepairHoldsForReviewer(t *testing.T) {
	const done = `{"status":"done","drafts":[]}`
	f, h, _, _ := ceilingRebaseFixture(t, config.RoleReviewer, "legacy", []string{done, done},
		"printf 'resolved\n' > old-pr.txt", "touch discarded")
	f.s.config().Commands.Check = []string{"false"}
	conflictCeilingBase(f)
	f.replanStep(ActRebase)
	head := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
	if repair := f.document().Ledger.FailedRebaseRepair(head); repair == nil || repair.Purpose != "ordinary" {
		t.Fatalf("expected ordinary failed repair on %s, got %+v", head, repair)
	}
	f.edit(func(st *githubtest.State) { st.Behind, st.PR.Mergeable, st.PR.MergeableState = 0, nil, "" })
	f.replanStep(ActEscalate)
	assertVerifiedRecoveryHold(t, f, "The rebase before recovery failed and needs the author.", config.RoleReviewer, "CI failed on "+issue.ShortSHA(head))
	if len(h.specs) != 2 {
		t.Fatalf("got %d launches, want only resolver and fixer", len(h.specs))
	}
}

func ceilingRebaseFixture(t *testing.T, role, fixMode string, results []string, scripts ...string) (*fixture, *scriptedReviewer, string, string) {
	t.Helper()
	f, h := replanFixture(t, results, scripts...)
	f.s.config().Limits = spendLimits()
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
	stop := failedRow(role, "Orchestrator fault", withHead(head), withStarted(at), withCost(8))
	diagnosis := &ledger.CeilingDiagnosis{Role: role, Head: head, Stop: at, Affected: []time.Time{at}, Cause: "Correct the stalled attempt"}
	f.record(append(f.ledger()[:1], stop, ledger.Attempt{
		Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Started: at.Add(time.Second), Blockers: []int{41}, CeilingDiagnosis: diagnosis,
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

// A normal planner grant below the lower limit does not pay for diagnosis.
func TestCeilingBelowLimit(t *testing.T) {
	f, h := diagnosisFixture(t, planResult(t))
	f.s.config().Limits = spendLimits()
	f.s.config().Limits.AttemptTimeout.Duration = time.Minute
	f.record(failedRow(config.RolePlanner, "Earlier plan failed", withCost(4)))
	f.replanStep(ActPlan)
	if len(h.specs) != 1 || f.document().Ledger.Last().Role != config.RolePlanner {
		t.Fatalf("below the ceiling: %d calls, ledger %q", len(h.specs), f.outcomes())
	}
}

// Direct holds take precedence over the queue wait. Escalations that would
// lead to ceiling diagnosis wait for the queue to dispose of the entry first.
func TestCeilingActionOwnsPath(t *testing.T) {
	o := Observation{
		Facts: Facts{
			Snapshot: issue.Snapshot{
				Issue: openIssue(),
				PR:    githubtest.OpenPR("h1", false),
			},
			MergeQueue: github.MergeQueueState{Queued: true},
		},
	}
	o.Spend.Outcome = issues.AtCeiling
	for _, cause := range []string{ledger.CauseNeed, ledger.CauseParent, ledger.CauseUnassignedDrafts, ledger.CauseSpend, ledger.CauseCeiling, ledger.CauseHarness} {
		act := Action{Kind: ActEscalate, Reason: "original stop", Statement: &ledger.Statement{Cause: cause}}
		if got := ceilingAction(o, act, spendLimits()); got != act {
			t.Errorf("ceilingAction for %q = %+v, want unchanged escalation", cause, got)
		}
	}
	for _, cause := range []string{ledger.CauseRefused, ledger.CauseDelivery} {
		act := Action{Kind: ActEscalate, Reason: "original stop", Statement: &ledger.Statement{Cause: cause}}
		if got := ceilingAction(o, act, spendLimits()); got.Kind != ActWait || got.WaitStage != "Queued" {
			t.Errorf("ceilingAction for %q = %+v, want a queue wait", cause, got)
		}
	}
	o.MergeQueue.Queued = false
	act := Action{Kind: ActEscalate, Reason: "original stop", Statement: &ledger.Statement{Cause: ledger.CauseBudget}}
	if got := ceilingAction(o, act, spendLimits()); got.Kind != ActDiagnose {
		t.Errorf("ceilingAction for %q = %+v, want diagnosis", ledger.CauseBudget, got)
	}
}

// Reject claiming an unverified fix is installed, annotating another hold
// cause, or changing the supplied maintainer need in place.
func TestCeilingActionMaintainerNeed(t *testing.T) {
	history := ledger.Ledger{Attempts: []ledger.Attempt{{
		Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Blockers: []int{41},
		CeilingDiagnosis: &ledger.CeilingDiagnosis{Role: config.RoleImplementer},
	}}}
	for _, tc := range []struct {
		name     string
		cause    string
		observed Observation
		annotate bool
	}{
		{name: "verified", cause: ledger.CauseNeed, annotate: true},
		{name: "verification failed", cause: ledger.CauseNeed, observed: Observation{Facts: Facts{RecoveryProblem: ErrRecoveryInstallation}}},
		{name: "waiting for build", cause: ledger.CauseNeed, observed: Observation{Facts: Facts{NeedsBuild: &RebuildNeed{Blocker: 41}}}},
		{name: "blocker open", cause: ledger.CauseNeed, observed: Observation{Facts: Facts{BlockedBy: []int{41}}}},
		{name: "parent hold", cause: ledger.CauseParent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := tc.observed
			o.Issue, o.Ledger = openIssue(), history
			original := ledger.Statement{
				Summary: "Grant access", Blocks: "The migration record is restricted.",
				Why: "The maintainer owns the record.", Do: "Grant read access to the record.",
				Category: "access", Cause: tc.cause, Raised: time.Unix(1, 0), URL: "https://example.com/hold",
			}
			input, want := original, original
			act := Action{Kind: ActEscalate, Reason: "original stop", Statement: &input}
			wantAct := act
			wantAct.Statement = &want
			if tc.annotate {
				want.Blocks += "\n\nThe running build contains the diagnosed fix from #41."
			}
			got := ceilingAction(o, act, spendLimits())
			if !reflect.DeepEqual(got, wantAct) {
				t.Errorf("action = %+v with statement %+v, want %+v with statement %+v", got, got.Statement, wantAct, want)
			}
			if input != original {
				t.Errorf("input statement changed to %+v, want %+v", input, original)
			}
		})
	}
}

// Reject re-planning the original scope, giving the source a split credit,
// or launching the new planner before a successfully completed part. Also
// reject a comparison that only trims the planner's echo, or accepts it but
// stores that echo instead of the recorded outcome.
func TestCeilingRemainder(t *testing.T) {
	// A verbatim quote must survive validation even when publication escapes it.
	const moved = "The parser recognizes `<!--` and `@lease`."
	const wrapped = "The parser recognizes\n  `<!--` and `@lease`."
	const published = "The parser recognizes `&lt;!--` and `@\u200blease`."
	decision := replanDecision(ledger.TriageSplit, "")
	decision.MovedOutcome = wrapped
	decision.Body = filingtest.FormBody("Read lease files.", moved)
	f, h := diagnosisFixture(t,
		`{"action":"scope","reason":"Two independent outcomes","affected_attempts":[]}`,
		marshal(t, decision),
		marshal(t, plannerResult{Status: "plan", Plan: newPlanText, ExcludedOutcome: moved}),
	)
	f.s.config().Limits = spendLimits()
	f.s.config().Limits.FiledDrafts = 20
	f.s.config().Limits.AttemptTimeout.Duration = time.Minute
	f.edit(func(st *githubtest.State) {
		st.Issue.Body = filingtest.FormBody("Read leases and expire them.", moved+" the queue expires leases.")
	})
	f.record(doneRow(config.RolePlanner, withCost(6)))
	f.replanStep(ActDiagnose)
	f.replanStep(ActTriage)
	briefHas(t, h.specs[1].Brief, []string{"One ceiling decision", "close_issue or maintainer", "moved_outcome", moved}, []string{"Choose from retry", "choose redo"})
	f.restartReplan()
	f.replanStep(ActUnblock)
	f.restartReplan()
	f.replanStep(ActWait)
	filed := f.created()
	if len(filed) != 1 || len(f.document().Ledger.SplitParts()) != 0 {
		t.Fatalf("filed %+v, credited parts %v", filed, f.document().Ledger.SplitParts())
	}
	if !strings.Contains(filed[0].Body, published) {
		t.Fatalf("filed part does not contain the neutralised outcome: %q", filed[0].Body)
	}
	part := filed[0].Number
	f.edit(func(st *githubtest.State) {
		st.Update(part, func(i *github.Issue) { i.State, i.StateReason = "closed", "completed" })
	})
	f.replanStep(ActPlan)
	briefHas(t, h.specs[2].Brief, []string{"excluded_outcome", wrapped, "the queue expires leases."}, []string{priorPlanText})
	if next := f.next(); next.Kind != ActImplement {
		t.Fatalf("next = %+v, want implementation", next)
	}
	if plan := f.document().LatestPlan(); plan == nil || plan.ExcludedOutcome != decision.MovedOutcome {
		t.Fatalf("stored plan = %+v, want exclusion %q", plan, decision.MovedOutcome)
	}
	f.edit(func(st *githubtest.State) { st.Update(part, func(i *github.Issue) { i.State = "open" }) })
	f.replanStep(ActWait)
	f.edit(func(st *githubtest.State) {
		st.Update(part, func(i *github.Issue) { i.State, i.StateReason = "closed", "not_planned" })
	})
	f.replanStep(ActEscalate)
	assertHeld(t, f)
	if len(h.specs) != 3 {
		t.Fatalf("got %d model calls", len(h.specs))
	}
}

// Reject losing the typed need to a diagnosis or earlier refusal, repeating the
// need, and hiding the diagnosis from History while looking up the stop.
func TestCeilingTriageBriefKeepsOriginalNeed(t *testing.T) {
	const reason = "Two independent outcomes"
	need := plannerSplitNeed()
	for _, tc := range []struct {
		name    string
		refused bool
	}{
		{name: "planner stop"},
		{name: "refused ordinary triage", refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := diagnosisFixture(t,
				`{"action":"scope","reason":"`+reason+`","affected_attempts":[]}`,
				marshal(t, ledger.Triage{Action: ledger.TriageMaintainer}),
			)
			f.s.config().Limits = spendLimits()
			f.s.config().Limits.FiledDrafts = 20
			f.s.config().Limits.AttemptTimeout.Duration = time.Minute
			started := time.Now().Add(-3 * time.Minute)
			attempts := []ledger.Attempt{stoppedRow(config.RolePlanner, need, withCost(6), withStarted(started))}
			if tc.refused {
				attempts = append(attempts,
					triageRow(ledger.Triage{Action: ledger.TriageExisting, Issue: 9}, withStarted(started.Add(time.Minute))),
					kindlingRow(ledger.OutcomeRefused, withDetail("#9 is not an open issue"), withStarted(started.Add(2*time.Minute))),
				)
			}
			f.record(attempts...)

			f.replanStep(ActDiagnose)
			f.replanStep(ActTriage)
			if len(h.specs) != 2 {
				t.Fatalf("got %d model calls, want diagnosis and restricted triage", len(h.specs))
			}
			brief := h.specs[1].Brief
			briefHas(t, brief, []string{"One ceiling decision", need.Summary, need.What, need.Why, "**Remains.** " + need.State}, nil)
			if count := strings.Count(brief, "**Need.** split"); count != 1 {
				t.Errorf("got %d split needs in the brief, want one", count)
			}
			_, history, found := strings.Cut(brief, "\n## History\n\n")
			if !found {
				t.Fatalf("restricted triage brief has no History section:\n%s", brief)
			}
			history, _, _ = strings.Cut(history, "\n\n")
			briefHas(t, history, []string{"scope: " + reason}, nil)
		})
	}
}

// A refused decision holds the issue with its work untouched, and the loop
// offers no split once filing is exhausted. jobs/triage covers which decisions
// the ceiling refuses.
func TestCeilingRefusesUnavailableDecisions(t *testing.T) {
	for _, name := range []string{ledger.TriageRetry, "no filing", "generation"} {
		t.Run(name, func(t *testing.T) {
			decision := replanDecision(ledger.TriageSplit, ledger.PrClose)
			decision.MovedOutcome = "malformed leases are rejected."
			source := filingtest.FormBody("Read leases and expire them.", decision.MovedOutcome+" the queue expires leases.")
			if name == ledger.TriageRetry {
				decision.Action = name
			}
			f, h := diagnosisFixture(t, `{"action":"scope","reason":"Two independent outcomes","affected_attempts":[]}`, marshal(t, decision))
			f.s.config().Limits = spendLimits()
			f.s.config().Limits.FiledDrafts = 20
			f.s.config().Limits.AttemptTimeout.Duration = time.Minute
			head := f.seedReplan(ledger.OutcomeDesign, attemptRow(""))
			f.edit(func(st *githubtest.State) { st.Issue.Body = source })
			f.seed(func(d *issue.Document) { d.Ledger.Attempts[0].Cost = 6 })
			if name == "no filing" {
				f.s.config().Limits.Triages = 0
			}
			if name == "generation" {
				f.markOrigin(issue.Origin{For: 9, Key: "lease-format", Generation: MaxTriageGeneration})
			}
			f.replanStep(ActDiagnose)
			next := f.next()
			if !next.Restricted || triageOf(next).AllowFiling == (name == "no filing" || name == "generation") {
				t.Fatalf("wrong choices: %+v", next)
			}
			f.replanStep(ActTriage)
			f.restartReplan()
			f.replanStep(ActEscalate)
			assertHeld(t, f)
			if len(h.specs) != 2 || len(f.created()) != 0 || f.state().PR.State != "open" || f.state().PR.Head.SHA != head || !branchPushed(f) {
				t.Fatalf("invalid decision changed work: %v", f.state().Writes)
			}
		})
	}
}

func ceilingSplitFixture(t *testing.T, withPR bool, plans ...string) (*fixture, *scriptedReviewer) {
	t.Helper()
	f, h := setupCeilingSplitFixture(t, withPR, plans...)
	f.replanStep(ActDiagnose)
	f.replanStep(ActTriage)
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
	f.s.config().Limits = spendLimits()
	f.s.config().Limits.FiledDrafts = 20
	f.s.config().Limits.AttemptTimeout.Duration = time.Minute
	f.seedReplan(verdict, attemptRow(""))
	f.edit(func(st *githubtest.State) {
		st.Issue.Body = filingtest.FormBody("Read leases and expire them.", decision.MovedOutcome+" the queue expires leases.")
	})
	if setup != nil {
		setup(f)
	}
	f.seed(func(d *issue.Document) { d.Ledger.Attempts[0].Cost = 6 })
	return f, h
}

// A spent restricted triage must still allow grouping. Dropping the
// reservation or skipping placement would leave the filing unfinished.
func TestCeilingSplitGroupsFullEpic(t *testing.T) {
	f, h := setupCeilingSplitFixture(t, true, splitResult(t, 1000, 1001))
	f.fillEpic(30)
	f.replanStep(ActDiagnose)
	f.replanStep(ActTriage)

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

	requireNext(t, f, ActUnblock)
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
	f.replanStep(ActAssessEpicSplit)
	f.replanStep(ActUnblock)
	f.assertSplitWaiterQueued()
	if next := f.next(); next.Kind != ActWait || next.Reason != fmt.Sprintf("waiting for ceiling split part #%d", part) {
		t.Fatalf("next = %s (%s), want to wait for part #%d", next.Kind, next.Reason, part)
	}
	f.replanStep(ActWait)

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

// Grouping requires a new model grant and must still stop at the outer cap.
func TestCeilingSplitGroupingHonorsSpendCap(t *testing.T) {
	o := Observation{
		Facts: Facts{
			Snapshot: issue.Snapshot{
				Issue:     openIssue(),
				EpicSplit: &issue.EpicSplit{},
				Spend:     issue.Spend{Outcome: issues.AtCap},
			},
		},
	}
	if next := derive(o, spendLimits()); next.Kind != ActEscalate || next.Statement == nil || next.Statement.Cause != ledger.CauseSpend {
		t.Fatalf("next = %s (%s), want a spend hold", next.Kind, next.Reason)
	}
}

// Reject abandoning the pending split after grouping or replaying it again
// after its completion.
func TestCeilingSplitResumesAfterReleaseAndEpicGrouping(t *testing.T) {
	f, h := ceilingSplitFixtureWithSetup(t, false, func(f *fixture) { f.fillEpic(30) }, splitResult(t, 1000, 1001))
	f.replanStep(ActDiagnose)
	f.replanStep(ActTriage)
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
	f.replanStep(ActRecordHold)
	f.edit(func(st *githubtest.State) {
		st.Issue.Labels = slices.DeleteFunc(st.Issue.Labels, func(l github.Label) bool { return l.Name == issue.LabelActionNeeded })
	})
	f.replanStep(ActRelease)
	f.restartReplan()
	f.replanStep(ActAssessEpicSplit)
	if !strings.Contains(f.state().Issue.Body, issue.MarkerPrefix(issue.KindSplit)) {
		t.Fatal("pending split marker disappeared during grouping")
	}
	f.restartReplan()
	f.replanStep(ActUnblock)
	if body, want := f.state().Issue.Body, strings.TrimSpace(decision.Triage.ReplacementBody); body != want {
		t.Fatalf("source body after split = %q, want %q", body, want)
	}
	f.replanStep(ActWait)
	f.restartReplan()
	f.replanStep(ActWait)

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

// A guard only on diagnosis would still let a recorded split dispose of a
// queued pull request.
func TestCeilingSplitWaitsForQueue(t *testing.T) {
	f, h := ceilingSplitFixture(t, true)
	f.s.config().Merge.Queue = true
	f.edit(func(st *githubtest.State) {
		st.MergeQueueOn, st.Queued = true, true
		st.CIConclusion = "failure"
	})

	f.replanStep(ActWait)
	if len(f.created()) != 0 || len(h.specs) != 2 || f.state().PR.State != "open" || !branchPushed(f) {
		t.Fatalf("queued split changed work: %d harness calls, writes %v", len(h.specs), f.state().Writes)
	}

	f.edit(func(st *githubtest.State) { st.Queued = false })
	f.replanStep(ActUnblock)
	if len(f.created()) != 1 || f.state().PR.State != "closed" || branchPushed(f) {
		t.Fatalf("split did not settle after queue removal: %v", f.state().Writes)
	}
}

// Restart at each split boundary with the same origin key, including after
// recording completion when the split marker cleanup never took effect.
func TestCeilingSplitLostWrites(t *testing.T) {
	for _, tc := range []struct {
		name         string
		failures     []string
		lastLost     bool
		checkReached func(*testing.T, *fixture, int)
		next         ActionKind
	}{
		{"PATCH issues/7", []string{"PATCH issues/7"}, true, nil, ActUnblock},
		{"POST issues", []string{"POST issues"}, true, nil, ActUnblock},
		{"POST issues/7/dependencies/blocked_by", []string{"POST issues/7/dependencies/blocked_by"}, true, nil, ActUnblock},
		{"PATCH pulls/70", []string{"PATCH pulls/70"}, true, nil, ActUnblock},
		{
			name:     "after rewrite",
			failures: []string{"POST issues/7/dependencies/blocked_by", "PATCH issues/7"},
			lastLost: true,
			checkReached: func(t *testing.T, f *fixture, priorAttempts int) {
				st := f.state()
				if !strings.Contains(st.Issue.Body, "The issue now covers the queue.") ||
					!strings.Contains(st.Issue.Body, issue.MarkerPrefix(issue.KindSplit)) {
					t.Fatalf("expected the replacement body with a pending split marker, got %q", st.Issue.Body)
				}
				if st.PR.State != "open" || f.writes("PATCH pulls/70") != 0 || !branchPushed(f) || len(f.ledger()) != priorAttempts {
					t.Fatalf("interruption did not land before disposal and completion: writes %v, ledger %s", st.Writes, f.outcomes())
				}
			},
			next: ActUnblock,
		},
		{
			name:     "after branch deletion",
			failures: []string{"POST issues/7/comments"}, // blocked display follows disposal
			lastLost: true,
			checkReached: func(t *testing.T, f *fixture, priorAttempts int) {
				st := f.state()
				if st.PR.State != "closed" || branchPushed(f) || len(f.ledger()) != priorAttempts ||
					!strings.Contains(st.Issue.Body, issue.MarkerPrefix(issue.KindSplit)) {
					t.Fatalf("expected disposal with the split still pending: body %q, writes %v, ledger %s", st.Issue.Body, st.Writes, f.outcomes())
				}
			},
			next: ActUnblock,
		},
		{
			name:     "after completion",
			failures: []string{"POST issues/7/dependencies/blocked_by", "PATCH issues/7", "PATCH issues/7"},
			lastLost: false, // the failed cleanup must leave the split marker in place
			checkReached: func(t *testing.T, f *fixture, priorAttempts int) {
				st, attempts := f.state(), f.ledger()
				if len(attempts) != priorAttempts+1 || attempts[priorAttempts].Replan == nil ||
					!strings.Contains(st.Issue.Body, issue.MarkerPrefix(issue.KindSplit)) {
					t.Fatalf("expected a recorded completion with its split marker still present: body %q, ledger %s", st.Issue.Body, f.outcomes())
				}
			},
			next: ActWait,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := ceilingSplitFixture(t, true)
			before := f.ledger()
			triageStarted := before[len(before)-1].Started
			for i, failure := range tc.failures {
				last := i == len(tc.failures)-1
				f.edit(func(st *githubtest.State) { st.Lost, st.FailOn = !last || tc.lastLost, failure })
				if err := f.reconcile(); err == nil || f.state().FailOn != "" {
					t.Fatalf("expected an error from %s: %v, writes %v", failure, err, f.state().Writes)
				}
				if last && tc.checkReached != nil {
					tc.checkReached(t, f, len(before))
				}
				f.restartReplan()
			}
			if !f.resyncReplanScheduled() {
				t.Fatal("resync dropped the source before finishing the split")
			}
			f.replanStep(tc.next)
			if tc.next == ActUnblock {
				f.replanStep(ActWait)
			}

			st, created := f.state(), f.created()
			if len(created) != 1 || f.writes("POST issues") != 1 {
				t.Fatalf("expected one part created, got %d, writes %v", len(created), st.Writes)
			}
			part := created[0].Number
			if !slices.Equal(st.Edges[7], []int{part}) {
				t.Fatalf("source dependencies %v, want only #%d", st.Edges[7], part)
			}
			d := f.document()
			attempts := d.Ledger.Attempts
			if len(attempts) != len(before)+1 || !reflect.DeepEqual(before, attempts[:len(before)]) {
				t.Fatalf("expected the original ledger plus one completion, got %s", f.outcomes())
			}
			completion := attempts[len(before)]
			if completion.Outcome != ledger.OutcomeReplanned || completion.Purpose != ledger.PurposeCeilingTriage || completion.Replan == nil ||
				completion.Replan.SplitPart != part || !completion.Replan.TriageStarted.Equal(triageStarted) {
				t.Fatalf("expected the ceiling split completion for #%d and triage %v, got %+v", part, triageStarted, completion)
			}
			if len(h.specs) != 2 {
				t.Fatalf("expected only the diagnosis and triage grants, got %d model calls", len(h.specs))
			}
			if st.PR.State != "closed" || f.writes("PATCH pulls/70") != 1 || branchPushed(f) ||
				len(f.commentsOn(70, issue.MarkerPrefix(issue.KindPRClose))) != 1 || len(f.commentsOn(7, issue.MarkerPrefix(issue.KindBlocked))) != 1 {
				t.Fatalf("expected one closure, branch deletion, and blocked comment: writes %v", st.Writes)
			}
			if strings.Contains(st.Issue.Body, issue.MarkerPrefix(issue.KindSplit)) {
				t.Fatalf("split marker remains after completion: %q", st.Issue.Body)
			}
		})
	}
}

// A refused split leaves the target intact and publishes both the decision
// and the specific refusal in the visible hold statement.
func TestCeilingSplitRefusesChangedTarget(t *testing.T) {
	for _, tc := range []struct {
		name, refusal string
	}{
		{"head", "The pull request or its head changed after triage."},
		{"scope", "The source scope changed after ceiling triage."},
		{"stacked PR", "Open PR #71 still uses the issue's branch as its base. Restack it before continuing."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := ceilingSplitFixture(t, true)
			switch tc.name {
			case "head":
				f.repo.Commit(issue.BranchName(7), map[string]string{"elsewhere.txt": "updated"}, "another push")
				f.repo.Run(f.repo.Origin, "checkout", "-q", "main")
			case "scope":
				f.edit(func(st *githubtest.State) {
					st.Issue.Body = filingtest.FormBody("Third version.", "A different outcome.")
				})
			case "stacked PR":
				f.edit(func(st *githubtest.State) {
					p := github.PR{Number: 71, State: "open"}
					p.Base.Ref = issue.BranchName(7)
					st.OtherPRs = []github.PR{p}
				})
			}
			f.replanStep(ActUnblock)
			f.restartReplan()
			f.replanStep(ActEscalate)
			assertHeld(t, f)
			statements := f.statements()
			if len(statements) != 1 {
				t.Fatalf("got %d hold statements, want 1", len(statements))
			}
			visible, _, _ := strings.Cut(statements[0], "<details><summary>Evidence</summary>")
			for _, want := range []string{"The restricted triage is spent. split: " + replanReason, "Kindling could not carry it out: " + tc.refusal} {
				if !strings.Contains(visible, want) {
					t.Errorf("hold statement is missing %q before evidence:\n%s", want, visible)
				}
			}
			if len(f.created()) != 0 || f.state().PR.State != "open" || !branchPushed(f) {
				t.Fatalf("refused split changed work: %v", f.state().Writes)
			}
		})
	}
}

// Reject a split that rewrites a third body, skips the live body check on
// replay, or cleans up from the old body after a refusal or completion.
func TestCeilingSplitPreservesEditsDuringWrites(t *testing.T) {
	for _, tc := range []struct {
		name, trigger string
		parts         int
		replay        bool
		completed     bool
	}{
		{name: "before marker", trigger: "GET issues?state=all"},
		{name: "before replacement", trigger: "POST issues", parts: 1},
		{name: "replaying replacement", trigger: "GET issues?state=all", parts: 1, replay: true},
		{name: "before cleanup", trigger: "POST issues/7/comments", parts: 1, completed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := ceilingSplitFixture(t, true)
			pending := f.document().Ledger.PendingCeilingSplit()
			marker, err := issue.EncodeMarker(issue.KindSplit, pending.Started)
			if err != nil {
				t.Fatal(err)
			}
			editOnRequest := func(trigger string, edit func(*githubtest.State)) {
				t.Helper()
				transport := &splitEditGitHub{
					GitHub:  githubtest.GitHub{File: f.file, Origin: f.repo.Origin},
					trigger: trigger,
					edit:    edit,
				}
				f.transport.use(transport)
			}
			if tc.replay {
				// Arm the failure after the marker write so the response
				// lost is the replacement's.
				editOnRequest("POST issues", func(st *githubtest.State) {
					st.Lost, st.FailOn = true, "PATCH issues/7"
				})
				if err := f.reconcile(); err == nil {
					t.Fatal("expected a lost replacement response")
				}
				want := issue.ReplacementScope(pending.Triage.ReplacementBody) + "\n\n" + marker
				if st := f.state(); st.Issue.Body != want || st.PR.State != "open" {
					t.Fatalf("lost response did not leave the replacement and open PR: %v", st.Writes)
				}
				f.restartReplan()
			}
			edited := filingtest.FormBody("Third version.", "A different outcome.")
			editOnRequest(tc.trigger, func(st *githubtest.State) {
				hasMarker := strings.Contains(st.Issue.Body, marker)
				if hasMarker != (tc.parts > 0) {
					t.Errorf("split marker present at edit = %t", hasMarker)
				}
				st.Issue.Body = edited
				if hasMarker {
					st.Issue.Body += "\n\n" + marker
				}
			})

			checkBody := func() {
				t.Helper()
				if got := f.state().Issue.Body; got != edited {
					t.Fatalf("source body = %q, want %q", got, edited)
				}
			}
			f.replanStep(ActUnblock)
			checkBody()
			parts := f.created()
			if len(parts) != tc.parts || f.writes("POST issues") != tc.parts {
				t.Fatalf("filed %v, want %d parts filed once", parts, tc.parts)
			}
			if len(parts) > 0 && !slices.Contains(f.state().Edges[7], parts[0].Number) {
				t.Fatal("filed part does not block the source")
			}
			completions := 0
			for _, a := range f.document().Ledger.Attempts {
				if a.Replan != nil {
					completions++
				}
			}
			f.restartReplan()
			if tc.completed {
				if completions != 1 || f.state().PR.State != "closed" || branchPushed(f) {
					t.Fatalf("split did not settle: %v, ledger %s", f.state().Writes, f.outcomes())
				}
				f.replanStep(ActWait)
				f.edit(func(st *githubtest.State) {
					st.Update(parts[0].Number, func(i *github.Issue) { i.State, i.StateReason = "closed", "completed" })
				})
			} else if completions != 0 || f.state().PR.State != "open" || !branchPushed(f) {
				t.Fatalf("refused split disposed of work: %v, ledger %s", f.state().Writes, f.outcomes())
			}
			f.replanStep(ActEscalate)
			assertHeld(t, f)
			checkBody()
			if tc.completed && len(f.commentsOn(7, "The recorded remainder scope changed.")) == 0 {
				t.Fatal("hold did not explain the changed remainder")
			}
			if len(h.specs) != 2 {
				t.Fatalf("got %d model calls, want only diagnosis and triage", len(h.specs))
			}
		})
	}
}

type splitEditGitHub struct {
	githubtest.GitHub
	trigger string
	edit    func(*githubtest.State)
	once    sync.Once
}

func (g *splitEditGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	route := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/repos/o/r/")
	if state := r.URL.Query().Get("state"); state != "" {
		route += "?state=" + state
	}
	if route == g.trigger {
		g.once.Do(func() {
			lock, _ := githubtest.Locks.LoadOrStore(g.File, new(sync.Mutex))
			mu := lock.(*sync.Mutex)
			mu.Lock()
			defer mu.Unlock()
			st := githubtest.LoadState(g.File)
			g.edit(st)
			st.Save(g.File)
		})
	}
	return g.GitHub.RoundTrip(r)
}

// Reject accepting an edited replacement on either path, including a title
// change missed by the body check or an extra marker missed by the scope check.
func TestCeilingSplitRefusesEditedReplacement(t *testing.T) {
	rewrittenBody := issue.ReplacementScope(replanDecision(ledger.TriageSplit, "").ReplacementBody)
	marker, err := issue.EncodeMarker(issue.KindStatement, ledger.Statement{Summary: "Unrelated statement."})
	if err != nil {
		t.Fatal(err)
	}
	edits := []struct {
		name  string
		apply func(*github.Issue)
	}{
		{"body text", func(i *github.Issue) {
			editedBody := issue.ReplacementScope(filingtest.FormBody("Third version.", "A different outcome."))
			i.Body = strings.Replace(i.Body, rewrittenBody, editedBody, 1)
		}},
		{"title only", func(i *github.Issue) { i.Title += " (edited)" }},
		{"marker only", func(i *github.Issue) { i.Body += "\n\n" + marker }},
	}
	for _, caller := range []string{"replay", "remainder"} {
		for _, edit := range edits {
			t.Run(caller+"/"+edit.name, func(t *testing.T) {
				replay := caller == "replay"
				f, h := ceilingSplitFixture(t, replay)
				if replay {
					f.edit(func(st *githubtest.State) { st.Lost, st.FailOn = true, "PATCH pulls/70" })
					if err := f.reconcile(); err == nil {
						t.Fatal("expected a lost write response")
					}
				} else {
					f.replanStep(ActUnblock)
					filed := f.created()
					if len(filed) != 1 {
						t.Fatalf("filed %d parts, want one", len(filed))
					}
					f.edit(func(st *githubtest.State) {
						st.Update(filed[0].Number, func(i *github.Issue) { i.State, i.StateReason = "closed", "completed" })
					})
				}
				if body := f.issue(7).Body; issue.StripMarkers(body) != rewrittenBody {
					t.Fatalf("issue body before edit = %q, want rewritten body %q", body, rewrittenBody)
				}
				f.edit(func(st *githubtest.State) { edit.apply(&st.Issue) })
				if replay {
					f.restartReplan()
					f.replanStep(ActUnblock)
					d := f.document()
					if last := d.Ledger.Last(); last == nil || last.Outcome != ledger.OutcomeRefused || last.Detail != "The source scope changed after ceiling triage." {
						t.Fatalf("last attempt = %+v, want changed-scope refusal", last)
					}
					if d.Ledger.CeilingRemainder() != nil {
						t.Fatal("replay recorded a remainder completion after the edit")
					}
				}
				f.replanStep(ActEscalate)
				assertHeld(t, f)
				if !replay {
					if statements := f.statements(); len(statements) != 1 || !strings.Contains(statements[0], "The recorded remainder scope changed.") {
						t.Fatalf("statements = %q, want changed-scope hold", statements)
					}
				}
				if len(h.specs) != 2 {
					t.Fatalf("model calls = %d, want only diagnosis and triage", len(h.specs))
				}
			})
		}
	}
}

func TestCeilingClosureStands(t *testing.T) {
	f, h := diagnosisFixture(t, `{"action":"scope","reason":"Scope may be obsolete","affected_attempts":[]}`, closeFinding(t),
		marshal(t, issue.ClosureResult{Verdict: issue.ClosureStands, Reason: "The issue still needs work."}))
	f.s.config().Limits = spendLimits()
	f.s.config().Limits.AttemptTimeout.Duration = time.Minute
	f.seedReplan(ledger.OutcomeDesign, attemptRow(""))
	f.edit(func(st *githubtest.State) { st.Issue.Body = closureSource })
	f.seed(func(d *issue.Document) { d.Ledger.Attempts[0].Cost = 6 })
	f.replanStep(ActDiagnose)
	f.replanStep(ActTriage)
	f.replanStep(ActAssessClosure)
	f.restartReplan()
	f.replanStep(ActEscalate)
	assertHeld(t, f)
	if len(h.specs) != 3 || f.state().PR.State != "open" || !branchPushed(f) {
		t.Fatalf("closure disagreement changed work: %v", f.state().Writes)
	}
}

// Rejects a second triage at the spend ceiling when the issue changes after the
// one it was granted, and a hold that does not say what changed.
func TestCeilingClosureOfAChangedIssueHolds(t *testing.T) {
	f, h := diagnosisFixture(t, `{"action":"scope","reason":"Scope may be obsolete","affected_attempts":[]}`, closeFinding(t))
	f.s.config().Limits = spendLimits()
	f.s.config().Limits.AttemptTimeout.Duration = time.Minute
	f.seedReplan(ledger.OutcomeDesign, attemptRow(""))
	f.edit(func(st *githubtest.State) { st.Issue.Body = closureSource })
	f.seed(func(d *issue.Document) { d.Ledger.Attempts[0].Cost = 6 })
	f.replanStep(ActDiagnose)
	f.replanStep(ActTriage)

	f.edit(func(st *githubtest.State) { st.Issue.Body = closureSource + "\nchanged" })
	f.replanStep(ActAssessClosure)
	f.replanStep(ActEscalate)

	assertHeld(t, f)
	if statements := f.statements(); len(statements) != 1 || !strings.Contains(statements[0], "The source issue scope changed after triage.") {
		t.Fatalf("statements = %q, want the change named", statements)
	}
	if len(h.specs) != 2 {
		t.Fatalf("runs = %d, want the diagnosis and one triage", len(h.specs))
	}
}

func TestCeilingReadyPR(t *testing.T) {
	f, h := diagnosisFixture(t)
	f.s.config().Limits = spendLimits()
	f.approvedPR(write(t, "ready.txt"))
	f.seed(func(d *issue.Document) { d.Ledger.Attempts[0].Cost = 6 })
	f.replanStep(ActMerge)
	if len(h.specs) != 0 || !githubtest.MergeRequested(f.state()) {
		t.Fatalf("ready PR did not merge mechanically: %v", f.state().Writes)
	}
}

// Failed head CI must neither hide a live queue entry nor keep the issue
// waiting after GitHub removes the entry.
func TestCeilingQueuedPRWithFailedCI(t *testing.T) {
	for _, tt := range []struct {
		name   string
		behind int
	}{
		{name: "up to date"},
		{name: "behind", behind: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, h := diagnosisFixture(t)
			f.s.config().Limits = spendLimits()
			f.s.config().Merge.Queue = true
			f.approvedPR(write(t, "ready.txt"))
			f.seed(func(d *issue.Document) { d.Ledger.Attempts[0].Cost = 6 })
			f.edit(func(st *githubtest.State) {
				st.MergeQueueOn, st.Queued = true, true
				st.CIConclusion, st.Behind = "failure", tt.behind
			})
			attempts := len(f.ledger())

			f.must()
			f.s.inflight.Wait()
			if status := f.s.status[7]; status.Action != "wait" || status.Reason != "PR #70 is in the merge queue" {
				t.Errorf("status = %+v, want a wait in the merge queue", status)
			}
			if len(h.specs) != 0 || len(f.ledger()) != attempts {
				t.Errorf("queued PR consumed an attempt: %d harness calls, ledger %q", len(h.specs), f.outcomes())
			}
			if f.state().PR.State != "open" || !branchPushed(f) {
				t.Errorf("queued PR or branch was disposed of: %v", f.state().Writes)
			}

			f.edit(func(st *githubtest.State) { st.Queued = false })
			if got := f.next(); got.Kind != ActDiagnose {
				t.Errorf("after queue removal: next = %s (%s), want diagnosis", got.Kind, got.Reason)
			}
		})
	}
}

// A missing exclusion cannot purchase the old plan again. A completed part
// buys precisely the remainder's two author grants even if prior attempts
// used the normal allowance.
func TestCeilingRemainderBounds(t *testing.T) {
	for _, mode := range []string{"stale plan", "missing part", "two authors", "second split", "prerequisite"} {
		t.Run(mode, func(t *testing.T) {
			result := plannerResult{Status: "plan", Plan: newPlanText, ExcludedOutcome: "malformed leases are rejected."}
			if mode == "stale plan" {
				result.ExcludedOutcome = ""
			}
			stop := ledger.Need{Kind: ledger.NeedHandover, Summary: "Need another attempt", What: "Tried the queue.", Why: "One check still fails.", Suggest: "retry", State: "One check fails."}
			// The normal author result validator needs a complete handover.
			if mode == "second split" {
				stop = ledger.Need{Kind: ledger.NeedDesign, Summary: "The scope needs another split", What: "Another part is independent.", Why: "The contract is unclear."}
			}
			if mode == "prerequisite" {
				stop = ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "Need another issue", What: "The queue needs a new interface.", Why: "The interface is absent.", Issue: 42}
			}
			f, h := ceilingSplitFixture(t, false, marshal(t, result), mustTemplated(author.ImplementerResult{Status: ledger.OutcomeStopped, Need: stop}), mustTemplated(author.ImplementerResult{Status: ledger.OutcomeStopped, Need: stop}))
			f.add(github.Issue{Number: 42, Title: "Another interface"})
			f.replanStep(ActUnblock)
			part := f.created()[0].Number
			f.edit(func(st *githubtest.State) {
				if mode == "missing part" {
					delete(st.Others, part)
				} else {
					st.Update(part, func(i *github.Issue) { i.State, i.StateReason = "closed", "completed" })
				}
			})
			if mode != "missing part" {
				f.replanStep(ActPlan)
			}
			calls := 3
			switch mode {
			case "missing part":
				calls = 2
			case "two authors":
				f.replanStep(ActImplement)
				f.replanStep(ActImplement)
				calls = 5
			case "second split", "prerequisite":
				f.replanStep(ActImplement)
				calls = 4
			}
			f.restartReplan()
			f.replanStep(ActEscalate)
			assertHeld(t, f)
			f.restartReplan()
			f.must()
			if len(f.commentsOn(7, issue.MarkerPrefix(issue.KindStatement))) != 1 {
				t.Fatal("the stopped remainder published more than one hold")
			}
			if mode == "prerequisite" && f.writes("POST issues/7/dependencies/blocked_by") != 1 {
				t.Fatal("the remainder linked a further prerequisite")
			}
			if len(h.specs) != calls || len(f.created()) != 1 && mode != "missing part" {
				t.Fatalf("calls %d, ledger %s", len(h.specs), f.outcomes())
			}
		})
	}
}

// Reject a second read of the ceiling part that discards or contradicts the first.
func TestCeilingRemainderObservation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		atLimit bool
		missing bool
	}{
		{name: "completed below the triage limit"},
		{name: "completed at the triage limit", atLimit: true},
		{name: "missing below the triage limit", missing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := ceilingSplitFixture(t, false)
			f.replanStep(ActUnblock)
			part := f.created()[0].Number
			if tc.atLimit {
				f.s.config().Limits.Triages = 1
			}
			f.edit(func(st *githubtest.State) {
				if tc.missing {
					delete(st.Others, part)
				} else {
					st.Update(part, func(i *github.Issue) { i.State, i.StateReason = "closed", "completed" })
				}
			})

			var reads int
			partNumber := fmt.Sprint(part)
			transport := drainGitHub{
				GitHub: githubtest.GitHub{File: f.file, Origin: f.repo.Origin},
				readIssue: func(n string) {
					if n != partNumber {
						return
					}
					reads++
					if reads >= 2 {
						f.edit(func(st *githubtest.State) { st.FailOn = "GET issues/" + partNumber })
					}
				},
			}
			f.transport.use(transport)

			o, err := f.s.observe(t.Context(), 7)
			if err != nil {
				t.Fatalf("observe after %d part reads: %v", reads, err)
			}
			if reads != 1 {
				t.Errorf("read part #%d %d times, want once", part, reads)
			}
			if tc.missing {
				if !reflect.DeepEqual(o.RemainderPart, github.Issue{}) {
					t.Errorf("remainder part = %+v, want zero issue", o.RemainderPart)
				}
			} else if got := o.RemainderPart; got.Number != part || got.State != "closed" || got.StateReason != "completed" {
				t.Errorf("remainder part = #%d %s/%s, want #%d closed/completed", got.Number, got.State, got.StateReason, part)
			}
			if len(o.BlockedBy) != 0 {
				t.Errorf("blockers = %v, want none", o.BlockedBy)
			}
			if tc.atLimit && o.LandedSplits != 0 {
				t.Errorf("landed splits = %d, want no credit for a ceiling split", o.LandedSplits)
			}
		})
	}
}

// Accepting stopped results in the planner is insufficient if the bounded
// route drops their details. A met claim must also pass evidence verification.
func TestCeilingRemainderPlannerResult(t *testing.T) {
	const (
		summary = "The remainder needs a decision"
		what    = "The queue contract needs clarification."
		why     = "The current design leaves retry ordering open."
		state   = "The original issue still needs to report retries."
		do      = "Choose the retry order and record it on the issue."
		account = "The default branch already reports retries."
	)
	for _, tc := range []struct {
		name string
		need ledger.Need
		ref  string
		next ActionKind
		want []string
	}{
		{name: "design", need: ledger.Need{Kind: ledger.NeedDesign}, next: ActEscalate},
		{name: "split", need: ledger.Need{Kind: ledger.NeedSplit, State: state}, next: ActEscalate, want: []string{state}},
		{name: "prerequisite", need: ledger.Need{Kind: ledger.NeedPrerequisite, Issue: 42}, next: ActEscalate, want: []string{"#42"}},
		{name: "maintainer", need: ledger.Need{Kind: ledger.NeedMaintainer, Category: "outside", Do: do}, next: ActEscalate, want: []string{do}},
		{name: "unchecked met", ref: "missing.txt", next: ActEscalate, want: []string{"could not verify path"}},
		{name: "verified met", ref: "a.txt", next: ActCloseMet},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var result plannerResult
			want := tc.want
			if tc.ref != "" {
				result = plannerResult{Status: ledger.OutcomeMet, Met: author.MetClaim{Account: account, Refs: []string{tc.ref}}}
				want = append(want, account, tc.ref)
			} else {
				need := tc.need
				need.Summary, need.What, need.Why = summary, what, why
				result = plannerResult{Status: ledger.OutcomeStopped, Need: need}
				want = append(want, summary, what, why)
			}

			f, h := ceilingSplitFixture(t, false, marshal(t, result))
			f.add(github.Issue{Number: 42, Title: "Decide retry ordering"})
			f.replanStep(ActUnblock)
			part := f.created()[0].Number
			f.edit(func(st *githubtest.State) {
				st.Update(part, func(i *github.Issue) { i.State, i.StateReason = "closed", "completed" })
			})
			f.replanStep(ActPlan)
			f.restartReplan()
			f.replanStep(tc.next)
			f.restartReplan()
			f.must()

			comments := f.statements()
			if tc.next == ActCloseMet {
				ghIssue := f.state().Issue
				if ghIssue.State != "closed" || ghIssue.StateReason != "completed" {
					t.Errorf("issue is %s as %q, want closed as completed", ghIssue.State, ghIssue.StateReason)
				}
				assertNoStatements(t, f)
				assertNotHeld(t, f)
				comments = f.closings()
			} else {
				assertHeld(t, f)
				if ghIssue := f.state().Issue; ghIssue.State != "open" {
					t.Errorf("held issue is %s, want open", ghIssue.State)
				}
			}
			if len(comments) != 1 {
				t.Fatalf("result comments = %q, want one", comments)
			}
			for _, evidence := range want {
				if !strings.Contains(comments[0], evidence) {
					t.Errorf("result comment omits %q: %s", evidence, comments[0])
				}
			}
			calls := len(h.specs)
			filed := f.writes("POST issues")
			links := f.writes("POST issues/7/dependencies/blocked_by")
			if calls != 3 || filed != 1 || links != 1 {
				t.Errorf("model calls, issue creates, and blocker links = %d, %d, %d, want 3, 1, 1", calls, filed, links)
			}
		})
	}
}

// At the ordinary filing bound, a closure assessment may account for work
// already delivered or transferred to existing issues but cannot file drafts.
func TestCeilingClosureFilingBound(t *testing.T) {
	f, h := diagnosisFixture(t, `{"action":"scope","reason":"Scope may be obsolete","affected_attempts":[]}`, closeFinding(t), marshal(t, moveQueueRequirements()), marshal(t, moveQueueRequirements()))
	f.s.config().Limits = spendLimits()
	f.s.config().Limits.Triages = 0
	f.s.config().Limits.FiledDrafts = 20
	f.s.config().Limits.AttemptTimeout.Duration = time.Minute
	f.seedReplan(ledger.OutcomeDesign, attemptRow(""))
	f.edit(func(st *githubtest.State) { st.Issue.Body = closureSource })
	f.add(github.Issue{Number: 30, Body: closureDestination})
	f.seed(func(d *issue.Document) { d.Ledger.Attempts[0].Cost = 6 })
	f.replanStep(ActDiagnose)
	f.replanStep(ActTriage)
	f.replanStep(ActAssessClosure)
	briefHas(t, h.specs[2].Brief, []string{"Return no new drafts"}, nil)
	f.replanStep(ActApplyClosure)
	assertHeld(t, f)
	// The fourth run is the repair turn. The ceiling grants no second assessment.
	if len(h.specs) != 4 || len(f.created()) != 0 || f.state().PR.State != "open" || !branchPushed(f) {
		t.Fatalf("bounded assessment wrote transfers: %v", f.state().Writes)
	}
}

// An already due independent assessment may finish at the ceiling without
// a diagnosis. The filing bound still allows transferring to existing work.
func TestCeilingClosureAlreadyDue(t *testing.T) {
	result := moveQueueRequirements()
	result.Account[3] = issue.RequirementDisposition{Quote: "Reports retries.", Disposition: "met", Evidence: "The queue already reports retries."}
	result.Drafts = nil
	f, h := closureFixture(t, result, true)
	f.s.config().Limits = spendLimits()
	f.s.config().Limits.Triages = 1
	f.s.config().Limits.FiledDrafts = 20
	f.s.config().Limits.AttemptTimeout.Duration = time.Minute
	f.replanStep(ActTriage)
	f.seed(func(d *issue.Document) { d.Ledger.Attempts[0].Cost = 6 })
	f.replanStep(ActAssessClosure)
	briefHas(t, h.specs[1].Brief, []string{"Return no new drafts"}, nil)
	f.restartReplan()
	f.replanStep(ActApplyClosure)
	st := f.state()
	destination, _ := st.Find(30)
	if len(h.specs) != 2 || len(f.created()) != 0 || destination.Body != closureIntegrated ||
		st.Issue.State != "closed" || st.PR.State != "closed" || branchPushed(f) {
		t.Fatalf("closure did not complete the existing transfer: %v", st.Writes)
	}
}

// The replacement must be authored from the default branch and independently
// reviewed. The ordinary review cycle must allow the second author grant
// to answer a rejection, but a second rejection must not buy a third grant.
func TestCeilingRemainderReview(t *testing.T) {
	for _, mode := range []string{"approve", "changes-approve", "changes-changes"} {
		t.Run(mode, func(t *testing.T) {
			approval := reviewResultJSON(ledger.OutcomeApprove)
			results := []string{
				marshal(t, plannerResult{Status: "plan", Plan: newPlanText, ExcludedOutcome: "malformed leases are rejected."}),
				replanDelivery,
			}
			if mode != "approve" {
				raw := reviewResultJSON(ledger.OutcomeChanges, blockingAt("replacement.txt", 1, issue.GroundDoneWhen, 0))
				results = append(results, raw, confirmReview(raw), replanDelivery)
				if mode == "changes-changes" {
					results = append(results, raw, confirmReview(raw))
				} else {
					results = append(results, approval)
				}
			} else {
				results = append(results, approval)
			}
			f, h := ceilingSplitFixture(t, true, results...)
			h.scripts = []string{"", "", "", "test ! -e old-pr.txt\nprintf 'replacement\\n' > replacement.txt"}
			if mode != "approve" {
				h.scripts = append(h.scripts, "", "", "printf 'fixed\\n' > replacement.txt")
			}
			f.s.config().Limits.ReviewRounds = 3
			f.replanStep(ActUnblock)
			part := f.created()[0].Number
			f.edit(func(st *githubtest.State) {
				st.Update(part, func(i *github.Issue) { i.State, i.StateReason = "closed", "completed" })
			})
			f.replanStep(ActPlan)
			f.replanStep(ActImplement)
			briefHas(t, h.specs[3].Brief, []string{newPlanText}, []string{priorPlanText, priorReviewText})
			if h.specs[3].Resume != "" || f.state().PR.Number == 70 {
				t.Fatal("remainder reused the original session or pull request")
			}
			f.replanStep(ActReview)
			f.restartReplan()
			if mode != "approve" {
				firstHead := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
				f.replanStep(ActImplement)
				briefHas(t, h.specs[6].Brief, []string{"Review findings", "defect at replacement.txt:1"}, []string{priorReviewText})
				if f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7)) == firstHead {
					t.Fatal("the second author grant did not deliver a new head")
				}
				f.replanStep(ActReview)
				f.restartReplan()
			}
			if mode != "changes-changes" {
				f.edit(func(st *githubtest.State) { st.Update(part, func(i *github.Issue) { i.State = "open" }) })
				f.replanStep(ActWait)
				if f.entry(7).InLane || f.entry(7).Owned {
					t.Fatal("the remainder's approved PR blocked other deliveries while its part was open")
				}
				f.edit(func(st *githubtest.State) {
					st.Update(part, func(i *github.Issue) { i.State, i.StateReason = "closed", "completed" })
				})
				f.replanStep(ActMerge)
				head := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
				if st := f.state(); st.MergedSHA != head || len(h.specs) != len(results)+2 {
					t.Fatal("approved remainder did not merge mechanically")
				}
			} else {
				f.replanStep(ActEscalate)
				assertHeld(t, f)
				if len(h.specs) != len(results)+2 {
					t.Fatal("a rejected remainder gained another author grant")
				}
			}
		})
	}
}

// Charging either mechanical repair to the author allowance can stop the
// remainder before its second implementation, even with a combined limit of three.
// After both grants are spent, dropping the escalation check holds a mechanical
// rebase, and requiring escalation for every action lets a third implement or fix run.
func TestCeilingRemainderRebaseRepair(t *testing.T) {
	for _, mode := range []string{"review", "CI"} {
		t.Run(mode, func(t *testing.T) {
			plan := plannerResult{Status: "plan", Plan: newPlanText, ExcludedOutcome: "malformed leases are rejected."}
			repair := `{"status":"done","commit_subject":"Repair"}`
			reject := reviewResultJSON(ledger.OutcomeChanges, blockingAt("replacement.txt", 1, issue.GroundDoneWhen, 0))
			results := []string{marshal(t, plan), replanDelivery, repair}
			scripts := []string{"", "", "", "printf 'replacement\\n' > replacement.txt", "cp base.txt repair.txt"}
			wantFixers := 1
			if mode == "CI" {
				results = append(results, repair)
				scripts = append(scripts, "printf 'partial repair\\n' > repair.txt")
				wantFixers++
			} else {
				results = append(results, reject, confirmReview(reject))
				scripts = append(scripts, "", "")
			}
			results = append(results, replanDelivery, reject, confirmReview(reject))
			scripts = append(scripts, "cp base.txt repair.txt\nprintf 'fixed\\n' > replacement.txt")
			f, h := ceilingSplitFixture(t, true, results...)
			h.scripts = scripts
			f.s.config().Limits.ReviewRounds = 3
			f.s.config().Roles[config.RoleFixer] = config.RoleSpec{Profiles: []string{"two/d/low"}}
			f.s.config().Commands.Check = []string{"bash", "-ec", "test ! -f base.txt || cmp -s base.txt repair.txt"}

			f.replanStep(ActUnblock)
			part := f.created()[0].Number
			f.edit(func(st *githubtest.State) {
				st.Update(part, func(i *github.Issue) { i.State, i.StateReason = "closed", "completed" })
			})
			f.replanStep(ActPlan)
			f.replanStep(ActImplement)

			rebase := func(base, wantOutcome string) {
				t.Helper()
				f.repo.Commit("main", map[string]string{"base.txt": base}, "advance base")
				f.edit(func(st *githubtest.State) { st.Behind, st.CIConclusion = 1, "failure" })
				f.replanStep(ActRebase)
				if fixer := f.lastAttempt(config.RoleFixer); fixer.Outcome != wantOutcome {
					t.Fatalf("fixer ended %s, want %s, ledger %q", fixer.Outcome, wantOutcome, f.outcomes())
				}
			}
			rebase("first base\n", ledger.OutcomeDone)
			if mode == "CI" {
				rebase("second base\n", ledger.OutcomeChecksFailed)
				f.edit(func(st *githubtest.State) { st.Behind = 0 })
			} else {
				f.edit(func(st *githubtest.State) { st.Behind, st.CIConclusion = 0, "success" })
				f.replanStep(ActReview)
			}
			f.restartReplan()
			before := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
			f.replanStep(ActImplement)
			after := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
			if author := f.lastAttempt(config.RoleImplementer); after == before || author.Outcome != ledger.OutcomeDone || author.Head != after {
				t.Fatalf("second author grant did not deliver a new head, ledger %q", f.outcomes())
			}

			o, err := f.s.observe(context.Background(), 7)
			if err != nil {
				t.Fatal(err)
			}
			limits := f.s.config().Limits
			for _, act := range []Action{{Kind: ActImplement}, {Kind: ActFix}, {Kind: ActRebase, Escalated: true}} {
				got := ceilingAction(o, act, limits)
				if got.Kind != ActEscalate || !strings.Contains(got.Reason, "The two remainder author grants are spent.") {
					t.Errorf("ceilingAction for %s (escalated=%t) = %s with reason %q, want author grant hold", act.Kind, act.Escalated, got.Kind, got.Reason)
				}
			}
			act := Action{Kind: ActRebase, Reason: "behind the default branch"}
			if got := ceilingAction(o, act, limits); got != act {
				t.Errorf("ceilingAction for rebase without escalation = %+v, want unchanged action", got)
			}

			f.edit(func(st *githubtest.State) { st.CIConclusion = "success" })
			f.replanStep(ActReview)
			f.replanStep(ActEscalate)
			assertHeld(t, f)
			if st := f.statements(); len(st) != 1 || !strings.Contains(st[0], "2 of 2 author") {
				t.Fatalf("hold statements = %q, want one reporting 2 of 2 author", st)
			}
			f.restartReplan()
			f.replanStep(ActNone)
			ledger := f.document().Ledger
			if ledger.RemainderRuns(config.RoleFixer) != wantFixers || ledger.RemainderRuns(config.RoleImplementer) != 2 || len(h.specs) != len(results)+2 {
				t.Fatalf("calls %d, ledger %q, want %d fixer and two implementer attempts after the split", len(h.specs), f.outcomes(), wantFixers)
			}
		})
	}
}
