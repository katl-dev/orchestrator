package delivery_test

import (
	"fmt"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/delivery"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/publish"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func TestMain(m *testing.M) {
	if err := gitwstest.IsolateGit(); err != nil {
		log.Fatal(err)
	}
	os.Exit(m.Run())
}

type fixture struct {
	t     *testing.T
	repo  *gitwstest.Repo
	docs  *store.Store
	state string
	d     *delivery.Deliverer
}

func newFixture(t *testing.T, st *githubtest.State) *fixture {
	t.Helper()
	dir := t.TempDir()
	f := &fixture{t: t, repo: gitwstest.NewRepo(t), docs: store.New(dir), state: filepath.Join(dir, "state.json")}
	if st.Comments == nil {
		st.Comments = map[int][]github.Comment{}
	}
	st.Save(f.state)
	if _, _, err := f.docs.Create("o/r"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.docs.Open("o/r"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.docs.Close() })
	logger := slog.New(slog.DiscardHandler)
	gh, err := github.New("o/r", githubtest.App(t), githubtest.GitHub{File: f.state, Origin: f.repo.Origin}, logger)
	if err != nil {
		t.Fatal(err)
	}
	f.d = &delivery.Deliverer{
		Store:         f.docs,
		Git:           f.repo.WS,
		GitHub:        gh,
		Log:           logger,
		Publisher:     &publish.Publisher{Store: f.docs, GitHub: gh, Log: logger, Trusts: func(string) bool { return true }},
		DefaultBranch: func() string { return "main" },
	}
	return f
}

func (f *fixture) edit(edit func(*issue.Document)) {
	f.t.Helper()
	if err := f.docs.Edit(7, edit); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) document() issue.Document {
	f.t.Helper()
	d, err := f.docs.Load(7)
	if err != nil {
		f.t.Fatal(err)
	}
	return d
}

// stage records a push of a new commit that expects the given lease, and
// returns the commit.
func (f *fixture) stage(expected string) string {
	f.t.Helper()
	head := f.repo.Commit("work", map[string]string{"change.txt": "change\n"}, "Change")
	f.repo.Run(f.repo.WS.Mirror(), "fetch", "-q", "origin", "work")
	f.edit(func(d *issue.Document) {
		d.Ledger.Attempts = []ledger.Attempt{{Head: head, Outcome: ledger.OutcomePushing}}
		d.Push = &issue.PendingPush{End: 1, Outcome: ledger.OutcomeDone, Expected: expected}
	})
	return head
}

// Reject settling a refused push at once, dropping its diagnostic, or repeating
// it although Git answered.
func TestRefusedPushStaysPendingWithItsError(t *testing.T) {
	f := newFixture(t, &githubtest.State{})
	f.stage("0000000000000000000000000000000000000001")

	if err := f.d.Push(t.Context(), 7, nil); err == nil {
		t.Fatal("push under a stale lease succeeded")
	}
	doc := f.document()
	if doc.Push == nil || doc.Push.Error == "" || doc.Ledger.Attempts[0].Outcome != ledger.OutcomePushing {
		t.Fatalf("after refusal: push %+v, attempt %+v", doc.Push, doc.Ledger.Attempts[0])
	}
	if err := f.d.Push(t.Context(), 7, nil); err != nil {
		t.Fatalf("an answered push was repeated: %v", err)
	}
	if got := f.repo.Run(f.repo.Origin, "branch", "--list", issue.BranchName(7)); got != "" {
		t.Fatalf("branch = %q, want none", got)
	}
}

// Reject a push that lands without settling its row or removing the push.
func TestPushSettlesLandedHead(t *testing.T) {
	f := newFixture(t, &githubtest.State{})
	head := f.stage("")

	if err := f.d.Push(t.Context(), 7, nil); err != nil {
		t.Fatal(err)
	}
	if got := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7)); got != head {
		t.Fatalf("branch at %s, want %s", got, head)
	}
	if doc := f.document(); doc.Push != nil || doc.Ledger.Attempts[0].Outcome != ledger.OutcomeDone {
		t.Fatalf("after push: push %+v, attempt %+v", doc.Push, doc.Ledger.Attempts[0])
	}
}

// A failed batch has no delivered intermediate head. Its own head stays in the
// account and counts beside the earlier failed push.
func TestMissedPushClearsOtherBatchHeads(t *testing.T) {
	f := newFixture(t, &githubtest.State{})
	f.edit(func(d *issue.Document) {
		d.Ledger.Attempts = []ledger.Attempt{
			{Outcome: ledger.OutcomePushFailed, Head: "first-missed"},
			decidetest.RebasedRow("old", "rebased"),
			decidetest.DoneRow(config.RoleFixer, decidetest.WithHead("fixed")),
			{Outcome: ledger.OutcomePushing, Head: "second-missed"},
		}
		d.Push = &issue.PendingPush{Start: 1, End: 4, Attempt: 3, Outcome: ledger.OutcomeDone}
	})

	if err := f.d.Settle(t.Context(), 7, false); err != nil {
		t.Fatal(err)
	}
	l := f.document().Ledger
	if l.Attempts[1].Head != "" || l.Attempts[2].Head != "" || l.Attempts[3].Head != "second-missed" {
		t.Errorf("heads = %+v", l.Attempts[1:])
	}
	if got := l.TrailingPushFailures(); got != 2 {
		t.Errorf("trailing push failures = %d, want 2", got)
	}
	if !strings.Contains(l.Attempts[3].Detail, "no push error was recorded") {
		t.Errorf("settled detail = %q, want missing diagnostic stated", l.Attempts[3].Detail)
	}
}

// Reject opening a second pull request after a lost create response.
func TestOpenRepeatsAsEdit(t *testing.T) {
	f := newFixture(t, &githubtest.State{TrackPR: true, FailOn: "POST pulls", Lost: true})
	head := f.repo.Commit(issue.BranchName(7), map[string]string{"change.txt": "change\n"}, "Change the thing")
	o := decide.Facts{Snapshot: issue.Snapshot{Issue: github.Issue{Number: 7}, BranchHead: head}}

	if err := f.d.Open(t.Context(), 7, o); err == nil {
		t.Fatal("lost create response was not reported")
	}
	if err := f.d.Open(t.Context(), 7, o); err != nil {
		t.Fatal(err)
	}
	st := githubtest.LoadState(f.state)
	if got := fmt.Sprint(st.Writes); got != "[POST pulls PATCH pulls/70]" {
		t.Errorf("writes = %s", got)
	}
	if st.PRTitle != "Change the thing" || st.PRBody != issue.DeliveryPRBody(7, "") {
		t.Errorf("pull request titled %q with body %q", st.PRTitle, st.PRBody)
	}
}

// Reject reporting a merge that was never requested, which would discard other
// observations, or missing one whose response was lost.
func TestMergeReportsWhetherItWasRequested(t *testing.T) {
	for _, tc := range []struct {
		fail      string
		requested bool
	}{
		{fail: "POST graphql", requested: false},
		{fail: "PUT pulls/70/merge", requested: true},
	} {
		t.Run(tc.fail, func(t *testing.T) {
			pr := githubtest.OpenPR("head", true)
			f := newFixture(t, &githubtest.State{PR: pr, Message: "Change", FailOn: tc.fail})

			requested, err := f.d.Merge(t.Context(), 7, pr)
			if err == nil || requested != tc.requested {
				t.Fatalf("Merge = %v, %v, want %v and an error", requested, err, tc.requested)
			}
		})
	}
}

// Reject queueing a draft, which GitHub refuses, or queueing without the head
// guard.
func TestEnqueueReadiesDraft(t *testing.T) {
	pr := githubtest.OpenPR("head", true)
	f := newFixture(t, &githubtest.State{PR: pr, MergeQueueOn: true})

	if err := f.d.Enqueue(t.Context(), pr); err != nil {
		t.Fatal(err)
	}
	if st := githubtest.LoadState(f.state); st.PR.Draft || st.Enqueued != 1 {
		t.Fatalf("draft %v, enqueued %d", st.PR.Draft, st.Enqueued)
	}
}
