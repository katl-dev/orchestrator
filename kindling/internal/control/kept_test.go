package control

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// keptCommit returns the commit issue 7's kept ref names, or "" without one.
func (f *fixture) keptCommit() string {
	f.t.Helper()
	return f.repo.Run(f.repo.WS.Mirror(), "for-each-ref", "--format=%(objectname)", gitws.KeptRef(7))
}

// keepUnfinished records a stopped attempt's snapshot on top of rev.
func (f *fixture) keepUnfinished(rev string) string {
	f.t.Helper()
	ctx := context.Background()
	f.repo.Fetch()
	work, err := f.s.ws.Checkout(ctx, 7, rev)
	if err != nil {
		f.t.Fatal(err)
	}
	write(f.t, "unfinished.txt")(work)
	if err := f.s.ws.Keep(ctx, work, 7, rev); err != nil {
		f.t.Fatal(err)
	}
	return f.keptCommit()
}

func stoppedResult() string {
	return mustTemplated(author.ImplementerResult{Status: ledger.OutcomeStopped, Need: ledger.Need{
		Kind: ledger.NeedPrerequisite, Summary: "A dependency must land",
		What: "The upstream API is missing", Why: "It belongs to another change",
	}})
}

// Rejects snapshotting against the delivery's new HEAD, protecting only the
// head lookup from cancellation, and losing new edits when an older patch
// was available at launch.
func TestInterruptedCommitKeepsWork(t *testing.T) {
	for _, tc := range []struct {
		name, blockAt        string
		moveBase, olderPatch bool
	}{
		{name: "lookup", blockAt: "rev-parse"},
		{name: "commit", blockAt: "commit"},
		{name: "moved base", blockAt: "rev-parse", moveBase: true},
		{name: "earlier patch", blockAt: "rev-parse", olderPatch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nextScript := `test "$(cat delivery.txt)" = delivered
test "$(git status --porcelain -- delivery.txt)" = "?? delivery.txt"`
			if tc.moveBase {
				nextScript = "test ! -e delivery.txt"
			}
			f, h := setupReplanFixture(newSerialFiling(t), []string{replanDelivery, stoppedResult()},
				"printf 'delivered\\n' > delivery.txt", nextScript)
			f.seedReplan("", decidetest.AttemptRow(""))
			if tc.olderPatch {
				f.keepUnfinished("origin/main")
				f.repo.Commit("main", map[string]string{"base.txt": "new base\n"}, "move base before delivery")
			}
			gate := blockAfterCommit(t, tc.blockAt)
			ctx := t.Context()
			o, err := f.s.reader.Read(ctx, 7)
			if err != nil {
				t.Fatal(err)
			}
			interrupted, cancel := context.WithCancel(ctx)
			finished := make(chan struct{})
			var deliveryErr error
			defer func() {
				cancel()
				<-finished
			}()
			go func() {
				defer close(finished)
				deliveryErr = runImplement(f.s, interrupted, jobOf(o), o, decide.Action{Kind: decide.ActImplement})
			}()
			waitSwitchMarker(t, gate, "ready")
			cancel()
			<-finished
			if deliveryErr == nil {
				t.Fatal("interrupted delivery returned success")
			}
			if branchPushed(f) || f.document().Push != nil {
				t.Fatal("interrupted delivery started a push")
			}

			if tc.moveBase {
				f.repo.Commit("main", map[string]string{"base.txt": "new base\n"}, "move base after delivery")
			}
			if err := f.runAuthor(); err != nil {
				t.Fatal(err)
			}
			if len(h.specs) != 2 || f.lastAttempt(config.RoleImplementer).Outcome != ledger.OutcomeStopped {
				t.Fatalf("the next author did not finish its script: %d launches, ledger %q", len(h.specs), f.outcomes())
			}
			if tc.olderPatch {
				briefHas(t, h.specs[0].Brief, []string{"/launch/kept.patch"}, nil)
			}
			if tc.moveBase {
				patch, err := os.ReadFile(filepath.Join(h.specs[1].LaunchHostDir, "kept.patch"))
				if err != nil || !strings.Contains(string(patch), "+++ b/delivery.txt\n") || !strings.Contains(string(patch), "+delivered\n") {
					t.Fatalf("the next author received kept.patch = %q, err = %v", patch, err)
				}
			}
		})
	}
}

// blockAfterCommit runs a real commit and blocks once before returning from
// commit or the following rev-parse. The marker lives outside the worktree.
func blockAfterCommit(t *testing.T, blockAt string) string {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	gate := t.TempDir()
	const script = `#!/bin/sh
gate=$KINDLING_TEST_COMMIT_GATE
block() {
	: > "$gate/ready" || exit $?
	exec sleep 30
}
if [ ! -f "$gate/ready" ]; then
	for arg do
		case "$arg" in
			commit)
				"$KINDLING_TEST_GIT" "$@" || exit $?
				: > "$gate/committed" || exit $?
				if [ "$KINDLING_TEST_BLOCK_GIT" = commit ]; then block; fi
				exit 0
				;;
			rev-parse)
				if [ -f "$gate/committed" ]; then block; fi
				;;
		esac
	done
fi
exec "$KINDLING_TEST_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(gate, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KINDLING_TEST_GIT", git)
	t.Setenv("KINDLING_TEST_COMMIT_GATE", gate)
	t.Setenv("KINDLING_TEST_BLOCK_GIT", blockAt)
	t.Setenv("PATH", gate+string(os.PathListSeparator)+os.Getenv("PATH"))
	return gate
}

// stallKeptUpdate makes a selected kept-ref write or delete hold its lock
// until SIGTERM or until the fake gives up on its own after 30 seconds.
func (f *fixture) stallKeptUpdate(mode string) string {
	t := f.t
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	marker := filepath.Join(t.TempDir(), "stall-update-ref")
	const script = `#!/bin/sh
stall_update_ref() {
	while [ "$#" -gt 0 ] && [ "$1" != update-ref ]; do
		shift
	done
	[ "$#" -gt 0 ] || return
	shift
	mode=write
	if [ "$1" = -d ]; then
		mode=delete
		shift
	fi
	[ "$mode" = "$KINDLING_TEST_REF_MODE" ] && [ "$1" = "$KINDLING_TEST_REF" ] || return
	lock=$KINDLING_TEST_REF_LOCK
	mkdir -p "${lock%/*}" || exit 1
	trap 'rm -f "$lock"; exit 1' TERM
	: > "$lock" || exit 1
	printf 'stalled\n' > "$KINDLING_TEST_REF_STALL" || exit 1
	sleep 30 &
	wait "$!"
	rm -f "$lock"
	exit 1
}
if [ -f "$KINDLING_TEST_REF_STALL" ]; then
	stall_update_ref "$@"
fi
exec "$KINDLING_TEST_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ref := gitws.KeptRef(7)
	t.Setenv("KINDLING_TEST_GIT", git)
	t.Setenv("KINDLING_TEST_REF", ref)
	t.Setenv("KINDLING_TEST_REF_LOCK", filepath.Join(f.s.ws.Mirror(), ref+".lock"))
	t.Setenv("KINDLING_TEST_REF_MODE", mode)
	t.Setenv("KINDLING_TEST_REF_STALL", marker)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return marker
}

const keptStallCeiling = 20 * time.Second

// Rejects an unbounded pre-push write and treating its timeout as fatal.
func TestStalledKeptWriteStillDelivers(t *testing.T) {
	f, _ := setupReplanFixture(newSerialFiling(t), []string{replanDelivery},
		"printf 'delivered\\n' > delivery.txt")
	f.seedReplan("", decidetest.AttemptRow(""))
	marker := f.stallKeptUpdate("write")
	started := time.Now()
	if err := f.runAuthor(); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed >= keptStallCeiling {
		t.Fatalf("delivery ran for %s, want less than %s", elapsed, keptStallCeiling)
	}
	if got, err := os.ReadFile(marker); err != nil || string(got) != "stalled\n" {
		t.Fatalf("kept-ref write did not stall: marker = %q, err = %v", got, err)
	}
	if !branchPushed(f) || f.writes("POST pulls") != 1 {
		t.Fatalf("delivery did not push and open a pull request: writes %q", f.state().Writes)
	}
	if got := f.lastAttempt(config.RoleImplementer).Outcome; got != ledger.OutcomeDone {
		t.Errorf("delivery outcome = %s, want done", got)
	}
}

// Rejects an unbounded drop, clearing the pending push on error, and killing
// the stalled Git process before it releases its lock for the retry.
func TestStalledKeptDropRetriesSettlement(t *testing.T) {
	f, _ := setupReplanFixture(newSerialFiling(t), []string{replanDelivery},
		"printf 'delivered\\n' > delivery.txt")
	f.seedReplan("", decidetest.AttemptRow(""))
	marker := f.stallKeptUpdate("delete")
	started := time.Now()
	err := f.runAuthor()
	if elapsed := time.Since(started); elapsed >= keptStallCeiling {
		t.Fatalf("author ran for %s, want less than %s", elapsed, keptStallCeiling)
	}
	if err == nil || !strings.Contains(err.Error(), "drop delivered work: git update-ref -d ") {
		t.Fatalf("author error = %v, want a failed kept-ref drop", err)
	}
	if !branchPushed(f) || f.document().Push == nil {
		t.Fatal("landed push should still be pending after the failed drop")
	}
	head := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
	if got := f.keptCommit(); got != head {
		t.Fatalf("kept work = %q, want the delivered head %s", got, head)
	}

	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	f.must()
	if got := f.lastAttempt(config.RoleImplementer).Outcome; got != ledger.OutcomeDone || f.document().Push != nil {
		t.Fatalf("push did not settle as done: outcome = %s", got)
	}
	if got := f.keptCommit(); got != "" {
		t.Errorf("delivered work is still kept as %s", got)
	}
}

// Rejects leaving the delivered commit as kept work once its push, whose
// response was lost, is settled as landed.
func TestLandedPushWithLostResponseDropsKeptWork(t *testing.T) {
	f, h := setupReplanFixture(newSerialFiling(t), []string{replanDelivery, stoppedResult()},
		"printf 'delivered\\n' > delivery.txt")
	f.seedReplan("", decidetest.AttemptRow(""))
	f.interruptPush(true)
	f.replanStep(decide.ActImplement)
	head := f.lastAttempt(config.RoleImplementer).Head
	if got := f.keptCommit(); head == "" || got != head {
		t.Fatalf("kept work before settlement = %q, want the attempted head %q", got, head)
	}

	f.must()
	if got := f.lastAttempt(config.RoleImplementer).Outcome; got != ledger.OutcomeDone {
		t.Fatalf("settled outcome = %s, want done", got)
	}
	if got := f.keptCommit(); got != "" {
		t.Errorf("delivered work is still kept as %s", got)
	}

	ctx := context.Background()
	o, err := f.s.reader.Read(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if err := runImplement(f.s, ctx, jobOf(o), o, implementing(&issue.Fix{Head: head})); err != nil {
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
	previous := f.repo.Run(f.repo.Origin, "rev-parse", head+"^")
	const linked = 1
	f.seed(func(d *issue.Document) {
		d.Ledger.Attempts = []ledger.Attempt{
			decidetest.Implemented(previous, 1),
			decidetest.KindlingRow(ledger.OutcomePushing, decidetest.WithHead(head), decidetest.WithFrom(previous)),
			decidetest.FailedRow(config.RoleFixer, "repair failed", decidetest.WithHead("failed-fixer-head")),
		}
		d.Push = donePush(1, 3, linked)
		d.Push.Outcome = ledger.OutcomeRebased
	})
	f.repo.Fetch()
	if err := f.s.ws.SetKept(context.Background(), 7, head); err != nil {
		t.Fatal(err)
	}

	f.must()
	f.s.inflight.Wait()
	doc := f.document()
	if got := doc.Ledger.Attempts[linked].Outcome; got != ledger.OutcomeRebased {
		t.Errorf("settled outcome = %s, want %s", got, ledger.OutcomeRebased)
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
		"test \"$(cat delivery.txt)\" = delivered\ngit rev-parse "+gitws.KeptRef(7)+" > '"+seen+"'")
	f.seedReplan("", decidetest.AttemptRow(""))
	f.interruptPush(false)
	f.replanStep(decide.ActImplement)
	missed := f.lastAttempt(config.RoleImplementer)

	f.must() // settle the push and run the next author
	f.s.inflight.Wait()
	if i := slices.IndexFunc(f.ledger(), func(a ledger.Attempt) bool { return a.Started.Equal(missed.Started) }); i < 0 || f.ledger()[i].Outcome != ledger.OutcomePushFailed {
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
	f.seedReplan("", decidetest.AttemptRow(""))
	f.edit(func(st *githubtest.State) { st.FailAt = len(st.Writes) + 1 })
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
	f.repo.Commit("main", map[string]string{"base.txt": "new base\n"}, "move base")
	f.edit(func(st *githubtest.State) { st.Behind = 1 })

	ctx := context.Background()
	o, err := f.s.reader.Read(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if err := runRebase(f.s, ctx, jobOf(o), o, decide.Action{}); err != nil {
		t.Fatal(err)
	}
	if after := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7)); after == before || f.document().Push != nil {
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
		{"redo with the pull request kept", ledger.TriageRedo, ledger.PrKeep, false},
		{"redo without a pull request", ledger.TriageRedo, "", false},
		{"split", ledger.TriageSplit, "", false},
		{"change that closes the pull request", ledger.TriageChange, ledger.PrClose, false},
		{"change that keeps the pull request", ledger.TriageChange, ledger.PrKeep, true},
		{"change without a pull request", ledger.TriageChange, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := replanFixture(t, []string{triageResult(t, tc.action, tc.disposition)})
			verdict := ""
			if tc.disposition != "" {
				verdict = ledger.OutcomeDesign
			}
			f.seedReplan(verdict, decidetest.StoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "scope needs triage", What: "scope needs triage"}))
			kept := f.keepUnfinished("origin/main")
			f.replanStep(decide.ActTriage)
			f.replanStep(decide.ActUnblock)
			if last := f.ledger()[len(f.ledger())-1]; last.Outcome != ledger.OutcomeReplanned {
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
