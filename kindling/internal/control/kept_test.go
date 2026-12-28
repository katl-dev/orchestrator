package control

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// keptCommit returns the commit issue 7's kept ref names, or "" without one.
func (f *fixture) keptCommit() string {
	f.t.Helper()
	return f.repo.run(f.repo.ws.mirror(), "for-each-ref", "--format=%(objectname)", keptRef(7))
}

// keepUnfinished records a stopped attempt's snapshot on top of rev.
func (f *fixture) keepUnfinished(rev string) string {
	f.t.Helper()
	ctx := context.Background()
	f.repo.fetch()
	work, err := f.s.ws.checkout(ctx, 7, rev)
	if err != nil {
		f.t.Fatal(err)
	}
	write(f.t, "unfinished.txt")(work)
	if err := f.s.ws.keep(ctx, work, 7); err != nil {
		f.t.Fatal(err)
	}
	return f.keptCommit()
}

func stoppedResult() string {
	return mustTemplated(implementerResult{Status: outcomeStopped, Need: Need{
		Kind: needPrerequisite, Summary: "A dependency must land",
		What: "The upstream API is missing", Why: "It belongs to another change",
	}})
}

// Rejects leaving the delivered commit as kept work once its push, whose
// response was lost, is settled as landed.
func TestLandedPushWithLostResponseDropsKeptWork(t *testing.T) {
	f, h := setupReplanFixture(newSerialFiling(t), []string{replanDelivery, stoppedResult()},
		"printf 'delivered\\n' > delivery.txt")
	f.seedReplan("", attemptRow(""))
	f.interruptPush(true)
	f.replanStep(actImplement)
	head := f.lastAttempt(config.RoleImplementer).Head
	if got := f.keptCommit(); head == "" || got != head {
		t.Fatalf("kept work before settlement = %q, want the attempted head %q", got, head)
	}

	f.must()
	if got := f.lastAttempt(config.RoleImplementer).Outcome; got != outcomeDone {
		t.Fatalf("settled outcome = %s, want done", got)
	}
	if got := f.keptCommit(); got != "" {
		t.Errorf("delivered work is still kept as %s", got)
	}

	ctx := context.Background()
	o, err := f.s.observe(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.implementJob(ctx, o, action{kind: actImplement, fix: &fixInput{head: head}}); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 2 {
		t.Fatalf("got %d author launches, want 2", len(h.specs))
	}
	briefHas(t, h.specs[1].Brief, nil, []string{"previous attempt's work"})
	if _, err := os.Stat(filepath.Join(h.specs[1].LaunchHostDir, "kept.patch")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the next author received kept.patch: %v", err)
	}
}

// Rejects reading the pending push's head from the last ledger row or the
// last row in the pending span.
func TestLandedPushUsesLinkedAttempt(t *testing.T) {
	f := newFixture(t)
	head := f.approvedPR(write(t, "file.txt"))
	previous := f.repo.run(f.repo.origin, "rev-parse", head+"^")
	const linked = 1
	f.seed(func(d *issueDocument) {
		d.Ledger.Attempts = []Attempt{
			implemented(previous, 1),
			kindlingRow(outcomePushing, withHead(head), withFrom(previous)),
			failedRow(config.RoleFixer, "repair failed", withHead("failed-fixer-head")),
		}
		d.Push = donePush(1, 3, linked)
		d.Push.Outcome = outcomeRebased
	})
	f.repo.fetch()
	if err := f.s.ws.setKept(context.Background(), 7, head); err != nil {
		t.Fatal(err)
	}

	f.must()
	f.s.jobs.Wait()
	doc := f.document()
	if got := doc.Ledger.Attempts[linked].Outcome; got != outcomeRebased {
		t.Errorf("settled outcome = %s, want %s", got, outcomeRebased)
	}
	if got := f.keptCommit(); got != "" {
		t.Errorf("delivered work is still kept as %s", got)
	}
	if doc.Push != nil {
		t.Error("the settled push is still pending")
	}
}

// Rejects dropping the kept work whatever the settlement finds.
func TestMissedPushKeepsWork(t *testing.T) {
	seen := filepath.Join(t.TempDir(), "kept")
	f, h := setupReplanFixture(newSerialFiling(t), []string{replanDelivery, stoppedResult()},
		"printf 'delivered\\n' > delivery.txt",
		"test \"$(cat delivery.txt)\" = delivered\ngit rev-parse "+keptRef(7)+" > '"+seen+"'")
	f.seedReplan("", attemptRow(""))
	f.interruptPush(false)
	f.replanStep(actImplement)
	missed := f.lastAttempt(config.RoleImplementer)

	f.must() // settle the push and run the next author
	f.s.jobs.Wait()
	if i := slices.IndexFunc(f.ledger(), func(a Attempt) bool { return a.Started.Equal(missed.Started) }); i < 0 || f.ledger()[i].Outcome != outcomePushFailed {
		t.Fatalf("the missed push did not settle as push_failed: %q", f.outcomes())
	}
	if len(h.specs) != 2 || !strings.Contains(h.specs[1].Brief, "previous attempt's work is applied to /work") {
		t.Fatalf("the next author did not receive the work: %d launches, ledger %q", len(h.specs), f.outcomes())
	}
	if got, err := os.ReadFile(seen); err != nil || strings.TrimSpace(string(got)) != missed.Head {
		t.Errorf("kept work after settlement = %q, %v, want %s", got, err, missed.Head)
	}
}

// Rejects dropping only when reconcile settles the push: here the push itself
// succeeds and a later GitHub write fails.
func TestFailedPublicationAfterPushDropsKeptWork(t *testing.T) {
	f, _ := replanFixture(t, []string{replanDelivery}, "printf 'delivered\\n' > delivery.txt")
	f.seedReplan("", attemptRow(""))
	f.edit(func(st *ghState) { st.FailAt = len(st.Writes) + 1 })
	if err := f.runAuthor(); err == nil {
		t.Fatal("the failed publication was not reported")
	}
	writes := f.state().Writes
	if !branchPushed(f) || f.document().Push != nil || writes[len(writes)-1] == "POST pulls" {
		t.Fatalf("the failure did not fall between settlement and the pull request: writes %q", writes)
	}
	if got := f.keptCommit(); got != "" {
		t.Errorf("delivered work is still kept as %s", got)
	}
}

// Rejects dropping on every landed push: a rebase does not deliver the work a
// stopped author left behind.
func TestLandedRebaseRetainsUnfinishedWork(t *testing.T) {
	f := newFixture(t)
	f.fakeDelivery(deliveryHarness{})
	before := f.approvedPR(write(t, "file.txt"))
	kept := f.keepUnfinished(before)
	f.repo.commit("main", map[string]string{"base.txt": "new base\n"}, "move base")
	f.edit(func(st *ghState) { st.Behind = 1 })

	ctx := context.Background()
	o, err := f.s.observe(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.rebaseJob(ctx, o, action{}); err != nil {
		t.Fatal(err)
	}
	if after := f.repo.run(f.repo.origin, "rev-parse", branchName(7)); after == before || f.document().Push != nil {
		t.Fatalf("the rebase did not land: branch at %s", after)
	}
	if got := f.keptCommit(); got != kept {
		t.Errorf("kept work = %q, want the unfinished snapshot %s", got, kept)
	}
}

// Rejects dropping on every replan, which loses work a revised plan can use,
// and dropping only when the pull request closes.
func TestReplanDropsKeptWork(t *testing.T) {
	for _, tc := range []struct {
		name, action, disposition string
		retained                  bool
	}{
		{"redo with the pull request kept", triageRedo, prKeep, false},
		{"redo without a pull request", triageRedo, "", false},
		{"split", triageSplit, "", false},
		{"change that closes the pull request", triageChange, prClose, false},
		{"change that keeps the pull request", triageChange, prKeep, true},
		{"change without a pull request", triageChange, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := replanFixture(t, []string{triageResult(t, tc.action, tc.disposition)})
			verdict := ""
			if tc.disposition != "" {
				verdict = outcomeDesign
			}
			f.seedReplan(verdict, stoppedRow(config.RoleImplementer, Need{Kind: needPrerequisite, Summary: "scope needs triage", What: "scope needs triage"}))
			kept := f.keepUnfinished("origin/main")
			f.replanStep(actTriage)
			f.replanStep(actUnblock)
			if last := f.ledger()[len(f.ledger())-1]; last.Outcome != outcomeReplanned {
				t.Fatalf("the decision was not carried out: %q", f.outcomes())
			}
			want := ""
			if tc.retained {
				want = kept
			}
			if got := f.keptCommit(); got != want {
				t.Errorf("kept work = %q, want %q", got, want)
			}
		})
	}
}
