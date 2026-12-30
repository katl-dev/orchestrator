package control

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func diagnosisFixture(t *testing.T, results ...string) (*fixture, *scriptedReviewer) {
	t.Helper()
	f, h := replanFixture(t, results)
	f.s.config().Roles[config.RoleDiagnoser] = config.RoleSpec{Profiles: []string{"two/c/low", "two/d/low"}}
	return f, h
}

func refusedScouts() []ledger.Attempt {
	at := time.Now().Add(-time.Hour)
	refusal := failedRow(config.RoleScout, "the site must not overlap", withProfile("two/c/low"), withStarted(at))
	refusal.Refused = true
	again := refusal
	again.Started = at.Add(time.Minute)
	return []ledger.Attempt{refusal, again}
}

// A stop kindling caused waits on the issue that fixes it, without the
// maintainer seeing it, and goes on once that closes. Reject labelling first,
// since no code may remove the label, and deriving the same stop again after
// the fix.
func TestDiagnosisFilesTheFixInsteadOfAHold(t *testing.T) {
	f, h := diagnosisFixture(t, marshal(t, ledger.Triage{
		Action: ledger.TriageTask, Reason: "The range rule refuses a function edited in part.",
		Title: "Accept a partly edited range", Body: filingtest.FormBody("The rule is too strict.", "a mixed range is accepted."),
		Defect: issue.DefectMerged, KindlingChange: true, Guidance: "Cite the whole function.",
	}))
	f.record(refusedScouts()...)
	reports := filepath.Join(f.s.ws.IssueDir(7), "reports")
	if err := os.MkdirAll(reports, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reports, "scout-1.jsonl"), []byte("{\"refused\":\"candidate\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	f.must()
	f.s.inflight.Wait()

	if len(h.specs) != 1 {
		t.Fatalf("got %d model calls, want the diagnosis; ledger %q", len(h.specs), f.outcomes())
	}
	if got := f.ledger()[2].Profile; got != "two/d/low" {
		t.Errorf("diagnosed on %s, want the family that did not stop", got)
	}
	briefHas(t, h.specs[0].Brief, []string{"the site must not overlap", "/launch/scout-1.jsonl"}, nil)
	if stream, err := os.ReadFile(filepath.Join(h.specs[0].LaunchHostDir, "scout-1.jsonl")); err != nil || !strings.Contains(string(stream), "candidate") {
		t.Errorf("stream = %q, %v", stream, err)
	}

	f.replanStep(ActUnblock)
	filed := f.created()
	if len(filed) != 1 || filed[0].Title != "Accept a partly edited range" {
		t.Fatalf("filed %+v, want the fix", filed)
	}
	githubtest.AssertPriority(t, filed[0], "p0")
	if next := f.next(); next.Kind != ActWait {
		t.Errorf("next = %s (%s), want to wait for the fix", next.Kind, next.Reason)
	}

	f.edit(func(st *githubtest.State) {
		st.Update(filed[0].Number, func(i *github.Issue) { i.State, i.StateReason = "closed", "completed" })
	})
	if next := f.next(); next.Kind != ActPlan {
		t.Errorf("after the fix next = %s (%s), want the issue's own work", next.Kind, next.Reason)
	}
	if _, decision := f.document().Ledger.Deferral(config.RoleImplementer); decision == nil || decision.Triage.Guidance != "Cite the whole function." {
		t.Errorf("the next author is given %+v, want the diagnosis's guidance", decision)
	}
	assertNoStatements(t, f)
	assertNotHeld(t, f)
}

// Whatever becomes of the diagnosis, the maintainer still gets the stop, and
// one diagnosis is all it costs. Reject a loop of diagnoses and a hold that
// loses the cause kindling recorded.
func TestDiagnosisThatSettlesNothingIsHandedOver(t *testing.T) {
	for _, tt := range []struct {
		name, result, cause, want string
	}{
		{"unreadable result", "not JSON", ledger.CauseRefused, "the site must not overlap"},
		{"unknown action", marshal(t, ledger.Triage{Action: ledger.TriageRedo, Reason: "again"}), ledger.CauseRefused, "the site must not overlap"},
		{"blocker that does not exist", marshal(t, ledger.Triage{Action: ledger.TriageExisting, Reason: "#999 fixes the rule", BlockedBy: []int{999}}), ledger.CauseRefused, "#999 does not exist"},
		{"for the maintainer", marshal(t, ledger.Triage{
			Action: ledger.TriageMaintainer, Reason: "The running build lacks the fix.", Summary: "rebuild kindling", Why: "It is installed by hand.", Do: "Run the rebuild.", Category: ledger.CategoryInstallation,
		}), ledger.CauseRefused, "Run the rebuild."},
		{"cause not found", marshal(t, ledger.Triage{Action: ledger.TriageMaintainer, Reason: "No cause found."}), ledger.CauseRefused, "correct the rule or the role's instructions"},
		{"retry that stops again", marshal(t, ledger.Triage{Action: ledger.TriageRetry, Reason: "The cause has passed."}), ledger.CauseRefused, "the site must not overlap"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, h := diagnosisFixture(t, tt.result)
			f.record(refusedScouts()...)

			for range 5 {
				if f.ledger()[len(f.ledger())-1].Outcome == ledger.OutcomeDeferred {
					f.seed(func(d *issue.Document) { d.Ledger.Attempts = append(d.Ledger.Attempts, refusedScouts()...) })
				}
				f.must()
				f.s.inflight.Wait()
			}

			if len(h.specs) != 1 {
				t.Errorf("got %d model calls, want one diagnosis", len(h.specs))
			}
			statements := f.statements()
			assertHeld(t, f)
			if len(statements) != 1 {
				t.Fatalf("labels %q, statements %q, ledger %q", f.labels(), statements, f.outcomes())
			}
			if !strings.Contains(statements[0], tt.want) || !strings.Contains(statements[0], "the site must not overlap") {
				t.Errorf("statement lacks the stop or %q:\n%s", tt.want, statements[0])
			}
			if st := f.document().Ledger.Last().Statement; st == nil || st.Cause != tt.cause {
				t.Errorf("held for %+v, want cause %s", st, tt.cause)
			}
		})
	}
}

// Filing happens after the merge, where nothing else reads blockers. Reject
// filing again while the fix is open, which would hold the issue at once.
func TestDiagnosedFilingWaitsForItsFix(t *testing.T) {
	f, h := diagnosisFixture(t, marshal(t, ledger.Triage{Action: ledger.TriageExisting, Reason: "#41 fixes the filing", BlockedBy: []int{41}}))
	f.add(github.Issue{Number: 41, Title: "Fix the filing", Body: "Needed."})
	f.add(github.Issue{Number: 42, Title: "Dropped", State: "closed", StateReason: "not_planned"})
	started := time.Now().Add(-time.Hour)
	d := filingtest.LeaseDraft()
	d.BlockedBy = []int{42}
	mergedDesign(f, doneRow(config.RoleDesigner, withProfile("two/c/low"), withHead("h1"), withStarted(started)))
	f.edit(func(st *githubtest.State) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: f.s.config().Issues.DesignLabel})
	})
	f.postDrafts(started, d)

	for range 4 {
		f.must()
		f.s.inflight.Wait()
	}

	if next := f.next(); next.Kind != ActWait || !strings.Contains(next.Reason, "#41") {
		t.Errorf("next = %s (%s), want to wait for #41; ledger %q", next.Kind, next.Reason, f.outcomes())
	}
	assertNoStatements(t, f)
	if len(h.specs) != 1 {
		t.Errorf("%d model calls, statements %q", len(h.specs), f.statements())
	}
	f.edit(func(st *githubtest.State) {
		st.Update(41, func(i *github.Issue) { i.State, i.StateReason = "closed", "completed" })
	})
	if next := f.next(); next.Kind != ActFileDrafts {
		t.Errorf("after the fix next = %s (%s), want to file again", next.Kind, next.Reason)
	}
}

// Reject omitting a maintainer-only cause or classifying a harness failure
// as maintainer-only below the ceiling.
func TestOwnsPath(t *testing.T) {
	for _, tt := range []struct {
		cause string
		want  bool
	}{
		{ledger.CauseNeed, true},
		{ledger.CauseStopped, false},
		{ledger.CauseTriage, false},
		{ledger.CauseHarness, false},
		{ledger.CauseRefused, false},
		{ledger.CauseDelivery, false},
		{ledger.CauseBudget, false},
		{ledger.CauseSpend, true},
		{ledger.CauseCeiling, true},
		{ledger.CauseManual, false},
		{ledger.CauseParent, true},
		{ledger.CauseDrafts, false},
		{ledger.CauseSpike, false},
		{ledger.CauseUnassignedDrafts, true},
	} {
		if got := OwnsPath(tt.cause); got != tt.want {
			t.Errorf("ownsPath(%q) = %v, want %v", tt.cause, got, tt.want)
		}
	}
}

func TestDiagnosable(t *testing.T) {
	f, _ := diagnosisFixture(t)
	diagnosis := doneRow(config.RoleDiagnoser)
	diagnosis.Triage = &ledger.Triage{Action: ledger.TriageRetry}
	stopped := operatorStoppedRow(config.RoleDiagnoser)
	released := kindlingRow(ledger.OutcomeReleased)
	for _, tt := range []struct {
		name  string
		cause string
		edit  func(*Observation)
		want  bool
	}{
		{"a broken harness", ledger.CauseHarness, nil, true},
		{"a broken harness at the ceiling", ledger.CauseHarness, func(o *Observation) { o.Spend.Outcome = issues.AtCeiling }, false},
		{"a triager's question", ledger.CauseTriage, nil, true},
		{"an attempt's maintainer need", ledger.CauseNeed, nil, false},
		{"a sub-issue dropped", ledger.CauseParent, nil, false},
		{"drafts without an author", ledger.CauseUnassignedDrafts, nil, false},
		{"a spend cap", ledger.CauseSpend, nil, false},
		{"a ceiling hold", ledger.CauseCeiling, nil, false},
		{"a second stop", ledger.CauseBudget, func(o *Observation) {
			o.Ledger.Attempts = []ledger.Attempt{diagnosis, endedRow("", ledger.OutcomeDeferred)}
		}, false},
		{"a stop after a release", ledger.CauseBudget, func(o *Observation) { o.Ledger.Attempts = []ledger.Attempt{diagnosis, released} }, true},
		{"a diagnosis the operator stopped", ledger.CauseBudget, func(o *Observation) { o.Ledger.Attempts = []ledger.Attempt{stopped} }, true},
		{"the end of a chain of filings", ledger.CauseBudget, func(o *Observation) { o.Generation = MaxTriageGeneration }, false},
		{"a closed issue", ledger.CauseDrafts, func(o *Observation) { o.Issue.State = "closed" }, false},
		{"a closure under way", ledger.CauseTriage, func(o *Observation) {
			o.Ledger.Attempts = []ledger.Attempt{triageRow(ledger.Triage{Action: ledger.TriageClose})}
		}, false},
	} {
		o := Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue()}}}
		if tt.edit != nil {
			tt.edit(&o)
		}
		if got := f.s.diagnosable(o, tt.cause); got != tt.want {
			t.Errorf("%s: diagnosable = %v, want %v", tt.name, got, tt.want)
		}
	}

	delete(f.s.config().Roles, config.RoleDiagnoser)
	if f.s.diagnosable(Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue()}}}, ledger.CauseHarness) {
		t.Error("diagnosed without a configured role")
	}
}

// The running build still refuses the filing until it contains the fix. Reject
// filing again on the old build.
func TestMergedIssueWaitsForTheRebuild(t *testing.T) {
	merged := githubtest.OpenPR("h1", false)
	merged.State, merged.Merged = "closed", true
	o := Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue(), PR: merged}, NeedsBuild: &RebuildNeed{Blocker: 41, Merged: "new", Built: "old"}}}
	if act := derive(o, testLimits); act.Kind != ActWait || act.Statement != nil {
		t.Errorf("next = %s (%s), want a wait for the newer build", act.Kind, act.Reason)
	}
}
