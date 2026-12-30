package observe

import (
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/selfupdate"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Reject aborting rebuild observation or skipping later blockers after a deletion.
func TestObserveRebuildSkipsDeletedBlocker(t *testing.T) {
	repo := gitwstest.NewRepo(t)
	built := repo.Run(repo.Origin, "rev-parse", "main")
	merged := repo.Commit("main", map[string]string{"kindling/x.go": "package main\n"}, "update kindling")

	file := filepath.Join(t.TempDir(), "state.json")
	(&githubtest.State{}).Save(file)
	log := slog.New(slog.DiscardHandler)
	gh, err := github.New("o/r", githubtest.App(t), githubtest.GitHub{File: file}, log)
	if err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{Self: config.Self{Sources: []string{"kindling/"}, Update: true}}
	config := func() *config.Config { return cfg }
	defaultRef := func() string { return "origin/main" }
	updates := selfupdate.New(config, log, repo.WS, defaultRef)
	updates.Identify(built, "")
	reader := &Reader{Config: config, Log: log, GitHub: gh, Git: repo.WS, Updates: updates, DefaultRef: defaultRef}
	grant := ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Blockers: []int{32}}
	o := Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Ledger: ledger.Ledger{Attempts: []ledger.Attempt{grant}}}}}
	ctx := t.Context()
	need, err := reader.observeRebuild(ctx, o)
	if need != nil || err != nil {
		t.Fatalf("rebuild need = %+v, error = %v, want neither", need, err)
	}

	pr := githubtest.OpenPR(merged, false)
	pr.Head.Ref, pr.State = issue.BranchName(39), "closed"
	pr.Merged, pr.MergeCommitSHA = true, merged
	(&githubtest.State{Issue: github.Issue{Number: 39, State: "closed"}, OtherPRs: []github.PR{*pr}}).Save(file)
	o.Ledger.Attempts[0].Blockers = []int{32, 39}
	need, err = reader.observeRebuild(ctx, o)
	if err != nil || need == nil || need.Blocker != 39 || need.Merged != merged {
		t.Fatalf("rebuild need = %+v, error = %v, want the merge for #39", need, err)
	}
}
