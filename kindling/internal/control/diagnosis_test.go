package control

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func diagnosisFixture(t *testing.T, results ...string) (*fixture, *scriptedReviewer) {
	t.Helper()
	f, h := replanFixture(t, results)
	f.s.config().Roles[config.RoleDiagnoser] = config.RoleSpec{Profiles: []string{"two/c/low", "two/d/low"}}
	return f, h
}

func refusedScouts() []Attempt {
	at := time.Now().Add(-time.Hour)
	refusal := Attempt{Role: config.RoleScout, Profile: "two/c/low", Outcome: outcomeFailed, Refused: true, Detail: "the site must not overlap", Started: at}
	again := refusal
	again.Started = at.Add(time.Minute)
	return []Attempt{refusal, again}
}

// A stop kindling caused waits on the issue that fixes it, without the
// maintainer seeing it, and goes on once that closes. Reject labelling first,
// since no code may remove the label, and deriving the same stop again after
// the fix.
func TestDiagnosisFilesTheFixInsteadOfAHold(t *testing.T) {
	f, h := diagnosisFixture(t, marshal(t, Triage{
		Action: triageTask, Reason: "The range rule refuses a function edited in part.",
		Title: "Accept a partly edited range", Body: formBody("The rule is too strict.", "a mixed range is accepted."),
		Defect: defectMerged, KindlingChange: true, Guidance: "Cite the whole function.",
	}))
	f.record(refusedScouts()...)
	reports := filepath.Join(f.s.ws.issueDir(7), "reports")
	if err := os.MkdirAll(reports, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reports, "scout-1.jsonl"), []byte("{\"refused\":\"candidate\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	f.must()
	f.s.jobs.Wait()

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

	f.replanStep(actUnblock)
	filed := f.created()
	if len(filed) != 1 || filed[0].Title != "Accept a partly edited range" {
		t.Fatalf("filed %+v, want the fix", filed)
	}
	if !filed[0].HasLabel(labelP0) || filed[0].HasLabel(labelP1) {
		t.Errorf("fix labels %v, want p0 and no p1", labelNames(filed[0]))
	}
	if next := f.next(); next.kind != actWait {
		t.Errorf("next = %s (%s), want to wait for the fix", next.kind, next.reason)
	}

	f.edit(func(st *ghState) {
		st.update(filed[0].Number, func(i *github.Issue) { i.State, i.StateReason = "closed", "completed" })
	})
	if next := f.next(); next.kind != actPlan {
		t.Errorf("after the fix next = %s (%s), want the issue's own work", next.kind, next.reason)
	}
	if _, decision := f.document().Ledger.deferral(config.RoleImplementer); decision == nil || decision.Triage.Guidance != "Cite the whole function." {
		t.Errorf("the next author is given %+v, want the diagnosis's guidance", decision)
	}
	if len(f.statements()) != 0 || f.state().Issue.HasLabel(labelActionNeeded) {
		t.Errorf("asked the maintainer: labels %q, statements %q", f.labels(), f.statements())
	}
}

// Whatever becomes of the diagnosis, the maintainer still gets the stop, and
// one diagnosis is all it costs. Reject a loop of diagnoses and a hold that
// loses the cause kindling recorded.
func TestDiagnosisThatSettlesNothingIsHandedOver(t *testing.T) {
	for _, tt := range []struct {
		name, result, cause, want string
	}{
		{"unreadable result", "not JSON", causeRefused, "the site must not overlap"},
		{"unknown action", marshal(t, Triage{Action: triageRedo, Reason: "again"}), causeRefused, "the site must not overlap"},
		{"blocker that does not exist", marshal(t, Triage{Action: triageExisting, Reason: "#999 fixes the rule", BlockedBy: []int{999}}), causeRefused, "#999 does not exist"},
		{"for the maintainer", marshal(t, Triage{
			Action: triageMaintainer, Reason: "The running build lacks the fix.", Summary: "rebuild kindling", Why: "It is installed by hand.", Do: "Run the rebuild.", Category: categoryInstallation,
		}), causeRefused, "Run the rebuild."},
		{"cause not found", marshal(t, Triage{Action: triageMaintainer, Reason: "No cause found."}), causeRefused, "correct the rule or the role's instructions"},
		{"retry that stops again", marshal(t, Triage{Action: triageRetry, Reason: "The cause has passed."}), causeRefused, "the site must not overlap"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, h := diagnosisFixture(t, tt.result)
			f.record(refusedScouts()...)

			for range 5 {
				if f.ledger()[len(f.ledger())-1].Outcome == outcomeDeferred {
					f.seed(func(d *issueDocument) { d.Ledger.Attempts = append(d.Ledger.Attempts, refusedScouts()...) })
				}
				f.must()
				f.s.jobs.Wait()
			}

			if len(h.specs) != 1 {
				t.Errorf("got %d model calls, want one diagnosis", len(h.specs))
			}
			statements := f.statements()
			if len(statements) != 1 || !f.state().Issue.HasLabel(labelActionNeeded) {
				t.Fatalf("labels %q, statements %q, ledger %q", f.labels(), statements, f.outcomes())
			}
			if !strings.Contains(statements[0], tt.want) || !strings.Contains(statements[0], "the site must not overlap") {
				t.Errorf("statement lacks the stop or %q:\n%s", tt.want, statements[0])
			}
			if st := f.document().Ledger.last().Statement; st == nil || st.Cause != tt.cause {
				t.Errorf("held for %+v, want cause %s", st, tt.cause)
			}
		})
	}
}

// Filing happens after the merge, where nothing else reads blockers. Reject
// filing again while the fix is open, which would hold the issue at once.
func TestDiagnosedFilingWaitsForItsFix(t *testing.T) {
	f, h := diagnosisFixture(t, marshal(t, Triage{Action: triageExisting, Reason: "#41 fixes the filing", BlockedBy: []int{41}}))
	f.add(github.Issue{Number: 41, Title: "Fix the filing", Body: "Needed."})
	f.add(github.Issue{Number: 42, Title: "Dropped", State: "closed", StateReason: "not_planned"})
	started := time.Now().Add(-time.Hour)
	d := leaseDraft()
	d.BlockedBy = []int{42}
	mergedDesign(f, Attempt{Role: config.RoleDesigner, Profile: "two/c/low", Outcome: outcomeDone, Head: "h1", Started: started})
	f.edit(func(st *ghState) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: f.s.config().Issues.DesignLabel})
	})
	f.postDrafts(started, d)

	for range 4 {
		f.must()
		f.s.jobs.Wait()
	}

	if next := f.next(); next.kind != actWait || !strings.Contains(next.reason, "#41") {
		t.Errorf("next = %s (%s), want to wait for #41; ledger %q", next.kind, next.reason, f.outcomes())
	}
	if len(h.specs) != 1 || len(f.statements()) != 0 {
		t.Errorf("%d model calls, statements %q", len(h.specs), f.statements())
	}
	f.edit(func(st *ghState) {
		st.update(41, func(i *github.Issue) { i.State, i.StateReason = "closed", "completed" })
	})
	if next := f.next(); next.kind != actFileDrafts {
		t.Errorf("after the fix next = %s (%s), want to file again", next.kind, next.reason)
	}
}

func TestDiagnosable(t *testing.T) {
	f, _ := diagnosisFixture(t)
	diagnosis := Attempt{Role: config.RoleDiagnoser, Outcome: outcomeDone, Triage: &Triage{Action: triageRetry}}
	stopped := Attempt{Role: config.RoleDiagnoser, Outcome: outcomeStopped}
	released := Attempt{Role: roleKindling, Outcome: outcomeReleased}
	for _, tt := range []struct {
		name  string
		cause string
		edit  func(*observed)
		want  bool
	}{
		{"a broken harness", causeHarness, nil, true},
		{"a triager's question", causeTriage, nil, true},
		{"an attempt's maintainer need", causeNeed, nil, false},
		{"a sub-issue dropped", causeParent, nil, false},
		{"drafts without an author", causeUnassignedDrafts, nil, false},
		{"a second stop", causeBudget, func(o *observed) { o.ledger.Attempts = []Attempt{diagnosis, {Outcome: outcomeDeferred}} }, false},
		{"a stop after a release", causeBudget, func(o *observed) { o.ledger.Attempts = []Attempt{diagnosis, released} }, true},
		{"a diagnosis the operator stopped", causeBudget, func(o *observed) { o.ledger.Attempts = []Attempt{stopped} }, true},
		{"the end of a chain of filings", causeBudget, func(o *observed) { o.generation = maxTriageGeneration }, false},
		{"a closed issue", causeDrafts, func(o *observed) { o.issue.State = "closed" }, false},
		{"a closure under way", causeTriage, func(o *observed) {
			o.ledger.Attempts = []Attempt{{Role: config.RoleTriager, Outcome: outcomeDone, Triage: &Triage{Action: triageClose}}}
		}, false},
	} {
		o := observed{issue: openIssue()}
		if tt.edit != nil {
			tt.edit(&o)
		}
		if got := f.s.diagnosable(o, tt.cause); got != tt.want {
			t.Errorf("%s: diagnosable = %v, want %v", tt.name, got, tt.want)
		}
	}

	delete(f.s.config().Roles, config.RoleDiagnoser)
	if f.s.diagnosable(observed{issue: openIssue()}, causeHarness) {
		t.Error("diagnosed without a configured role")
	}
}

// The running build still refuses the filing until it contains the fix. Reject
// filing again on the old build.
func TestMergedIssueWaitsForTheRebuild(t *testing.T) {
	merged := openPR("h1", false)
	merged.State, merged.Merged = "closed", true
	o := observed{issue: openIssue(), pr: merged, needsBuild: &rebuildNeed{blocker: 41, merged: "new", built: "old"}}
	if act := derive(o, testLimits); act.kind != actWait || act.statement != nil {
		t.Errorf("next = %s (%s), want a wait for the newer build", act.kind, act.reason)
	}
}
