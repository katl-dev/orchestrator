package delivery_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func (f *fixture) keep(commit string) {
	f.t.Helper()
	if err := f.repo.WS.SetKept(f.t.Context(), 7, commit); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) kept() string {
	f.t.Helper()
	return f.repo.Run(f.repo.WS.Mirror(), "for-each-ref", "--format=%(objectname)", gitws.KeptRef(7))
}

// Rejects reading the pending push's head from the last ledger row or the
// last row in the pending span.
func TestSettleDropsTheLinkedAttemptsKeptWork(t *testing.T) {
	f := newFixture(t, &githubtest.State{})
	head := f.stage("")
	f.keep(head)
	f.edit(func(d *issue.Document) {
		d.Ledger.Attempts = []ledger.Attempt{
			decidetest.Implemented("previous", 1),
			decidetest.KindlingRow(ledger.OutcomePushing, decidetest.WithHead(head)),
			decidetest.FailedRow(config.RoleFixer, "repair failed", decidetest.WithHead("failed-fixer-head")),
		}
		d.Push = &issue.PendingPush{Start: 1, End: 3, Attempt: 1, Outcome: ledger.OutcomeRebased}
	})

	if err := f.d.Settle(t.Context(), 7, true); err != nil {
		t.Fatal(err)
	}

	doc := f.document()
	if got := doc.Ledger.Attempts[1].Outcome; got != ledger.OutcomeRebased {
		t.Errorf("settled outcome = %s, want %s", got, ledger.OutcomeRebased)
	}
	if got := f.kept(); got != "" {
		t.Errorf("delivered work is still kept as %s", got)
	}
	if doc.Push != nil {
		t.Error("the settled push is still pending")
	}
}

// Rejects dropping the kept work whatever the settlement finds, and dropping
// on every landed push: work that is not the pushed commit is unfinished.
func TestSettleRetainsWorkThatWasNotDelivered(t *testing.T) {
	for _, tc := range []struct {
		name          string
		landed, other bool
	}{
		{name: "missed push"},
		{name: "landed push beside other work", landed: true, other: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, &githubtest.State{})
			head := f.stage("")
			kept := head
			if tc.other {
				kept = f.repo.Commit("unfinished", map[string]string{"unfinished.txt": "work\n"}, "Unfinished")
				f.repo.Run(f.repo.WS.Mirror(), "fetch", "-q", "origin", "unfinished")
			}
			f.keep(kept)

			if err := f.d.Settle(t.Context(), 7, tc.landed); err != nil {
				t.Fatal(err)
			}

			if got := f.kept(); got != kept {
				t.Errorf("kept work = %q, want %s", got, kept)
			}
		})
	}
}

// Rejects an unbounded drop, clearing the pending push on error, and killing
// the stalled Git process before it releases its lock for the retry.
func TestStalledKeptDropRetriesSettlement(t *testing.T) {
	f := newFixture(t, &githubtest.State{})
	head := f.stage("")
	f.keep(head)
	marker := stallKeptDelete(t, f)

	started := time.Now()
	err := f.d.Push(t.Context(), 7, nil)
	if elapsed := time.Since(started); elapsed >= 20*time.Second {
		t.Fatalf("push ran for %s, want less than 20s", elapsed)
	}
	if err == nil || !strings.Contains(err.Error(), "drop delivered work: git update-ref -d ") {
		t.Fatalf("push error = %v, want a failed kept-ref drop", err)
	}
	if got := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7)); got != head || f.document().Push == nil {
		t.Fatalf("branch = %q, push = %+v, want a landed push still pending", got, f.document().Push)
	}
	if got := f.kept(); got != head {
		t.Fatalf("kept work = %q, want the delivered head %s", got, head)
	}

	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Settle(t.Context(), 7, true); err != nil {
		t.Fatal(err)
	}
	if doc := f.document(); doc.Push != nil || doc.Ledger.Attempts[0].Outcome != ledger.OutcomeDone {
		t.Fatalf("push did not settle as done: %+v", doc.Ledger.Attempts[0])
	}
	if got := f.kept(); got != "" {
		t.Errorf("delivered work is still kept as %s", got)
	}
}

// stallKeptDelete makes deleting issue 7's kept ref hold its lock until
// SIGTERM, or until the fake gives up on its own after 30 seconds, for as long
// as the returned marker file exists.
func stallKeptDelete(t *testing.T, f *fixture) string {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	marker := filepath.Join(bin, "stall")
	const script = `#!/bin/sh
stall_delete() {
	while [ "$#" -gt 0 ] && [ "$1" != update-ref ]; do
		shift
	done
	[ "$2" = -d ] && [ "$3" = "$KINDLING_TEST_REF" ] || return
	lock=$KINDLING_TEST_REF_LOCK
	mkdir -p "${lock%/*}" || exit 1
	trap 'rm -f "$lock"; exit 1' TERM
	: > "$lock" || exit 1
	sleep 30 &
	wait "$!"
	rm -f "$lock"
	exit 1
}
if [ -f "$KINDLING_TEST_REF_STALL" ]; then
	stall_delete "$@"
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
	t.Setenv("KINDLING_TEST_REF_LOCK", filepath.Join(f.repo.WS.Mirror(), ref+".lock"))
	t.Setenv("KINDLING_TEST_REF_STALL", marker)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return marker
}
