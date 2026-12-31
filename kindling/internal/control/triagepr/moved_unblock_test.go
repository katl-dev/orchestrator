package triagepr_test

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/publish"
	"github.com/katl-dev/orchestrator/kindling/internal/control/triagepr"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func TestMain(m *testing.M) {
	if err := gitwstest.IsolateGit(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// guarded is pull request 70 of issue 7 as triage saw it, over a real
// workspace, store and publisher and a fake GitHub.
type guarded struct {
	t     *testing.T
	repo  *gitwstest.Repo
	g     githubtest.GitHub
	guard *triagepr.Guard
	row   ledger.Attempt
}

func newGuarded(t *testing.T) *guarded {
	t.Helper()
	repo := gitwstest.NewRepo(t)
	g := githubtest.GitHub{File: filepath.Join(t.TempDir(), "state.json"), Origin: repo.Origin}
	(&githubtest.State{
		Issue:    github.Issue{Number: 7, ID: 7000, State: "open", User: github.User{Login: "me"}},
		Comments: map[int][]github.Comment{},
		TrackPR:  true,
	}).Save(g.File)
	controltest.GuardActionNeeded(t, g)
	log := slog.New(slog.DiscardHandler)
	gh, err := github.New("o/r", githubtest.App(t), g, log)
	if err != nil {
		t.Fatal(err)
	}
	st := controltest.OpenStore(t, t.TempDir())
	head := controltest.ApprovedPR(t, repo, st, g, func(dir string) {
		if err := os.WriteFile(filepath.Join(dir, "old-pr.txt"), []byte("old\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	publisher := &publish.Publisher{Store: st, GitHub: gh, Log: log, Trusts: func(string) bool { return true }, Repo: func() string { return "o/r" }, DefaultBranch: func() string { return "main" }}
	row := decidetest.TriageRow(ledger.Triage{Action: ledger.TriageRedo}, decidetest.WithStarted(decidetest.PlanStarted), func(a *ledger.Attempt) {
		a.TriageTarget = &ledger.TriageTarget{PR: 70, Head: head}
	})
	return &guarded{t: t, repo: repo, g: g, guard: &triagepr.Guard{GitHub: gh, Git: repo.WS, Publisher: publisher}, row: row}
}

func (h *guarded) branchExists() bool {
	return h.repo.Run(h.repo.Origin, "for-each-ref", "refs/heads/"+issue.BranchName(7)) != ""
}

func (h *guarded) dispose() error {
	h.t.Helper()
	return h.guard.Dispose(h.t.Context(), 7, &h.row, "Closed for replanning.")
}

func refused(err error) bool {
	_, ok := errors.AsType[filing.Refusal](err)
	return ok
}

func (h *guarded) pushElsewhere() {
	h.repo.Commit(issue.BranchName(7), map[string]string{"elsewhere.txt": "updated"}, "another push")
	h.repo.Run(h.repo.Origin, "checkout", "-q", "main")
}

func (h *guarded) stackOn() {
	h.g.Edit(func(st *githubtest.State) {
		p := github.PR{Number: 71, State: "open"}
		p.Base.Ref = issue.BranchName(7)
		st.OtherPRs = []github.PR{p}
	})
}

// Reject replanning against a pull request triage did not see, or closing one
// whose branch another pull request still needs.
func TestCheck(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(*guarded)
		closing bool
		refused bool
	}{
		{name: "as seen", closing: true},
		{name: "head changed", change: (*guarded).pushElsewhere, refused: true},
		{name: "another pull request", change: func(h *guarded) { h.row.TriageTarget.PR = 71 }, refused: true},
		{name: "merged", change: func(h *guarded) { h.g.Edit(func(st *githubtest.State) { st.PR.Merged, st.PR.State = true, "closed" }) }, refused: true},
		{name: "closed while keeping", change: func(h *guarded) { h.g.Edit(func(st *githubtest.State) { st.PR.State = "closed" }) }, refused: true},
		{name: "closed while closing", change: func(h *guarded) { h.g.Edit(func(st *githubtest.State) { st.PR.State = "closed" }) }, closing: true},
		{name: "stacked while closing", change: (*guarded).stackOn, closing: true, refused: true},
		{name: "stacked while keeping", change: (*guarded).stackOn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newGuarded(t)
			if tc.change != nil {
				tc.change(h)
			}

			_, err := h.guard.Check(t.Context(), 7, nil, "", h.row.TriageTarget, tc.closing)

			if refused(err) != tc.refused || err != nil && !tc.refused {
				t.Errorf("Check = %v, want refused %t", err, tc.refused)
			}
		})
	}
}

// A lost close response must leave one closure, one explanation and no branch.
func TestDisposeRecoversLostResponse(t *testing.T) {
	h := newGuarded(t)
	h.g.Edit(func(st *githubtest.State) { st.Lost, st.FailOn = true, "PATCH pulls/70" })
	if err := h.dispose(); err == nil || h.g.State().PR.State != "closed" || !h.branchExists() {
		t.Fatalf("lost response did not leave a closed PR and the branch: %v", err)
	}

	if err := h.dispose(); err != nil {
		t.Fatal(err)
	}

	if h.g.WriteCount("PATCH pulls/70") != 1 || len(h.g.CommentsOn(70, "Closed for replanning.")) != 1 || h.branchExists() {
		t.Errorf("close did not settle exactly once: %v", h.g.State().Writes)
	}
}

// Reject deleting a branch that moved since triage saw it.
func TestDisposeKeepsAMovedBranch(t *testing.T) {
	h := newGuarded(t)
	h.pushElsewhere()

	if err := h.dispose(); !refused(err) {
		t.Fatalf("Dispose = %v, want a refusal", err)
	}

	if h.g.State().PR.State != "open" || !h.branchExists() {
		t.Errorf("the refusal did not keep the work: %v", h.g.State().Writes)
	}
}
