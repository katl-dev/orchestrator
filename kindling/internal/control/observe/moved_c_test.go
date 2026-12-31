package observe

import (
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/selfupdate"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Reject waiting for a build when the source paths, the running build's
// identity or a way to obtain a corrected build is missing, or when a
// self-update, which builds only the default branch, cannot include the fix.
func TestDiagnosedFixThatCannotBeInstalled(t *testing.T) {
	for _, tc := range []struct {
		name, base  string
		self        config.Self
		unknown     bool // the running build has no identity
		want        error
		wantMessage string
	}{
		{name: "no sources", base: "main", self: config.Self{Update: true}, want: decide.ErrRecoveryInstallation},
		{name: "no build identity", base: "main", self: config.Self{Sources: []string{"kindling/"}, Update: true}, unknown: true, want: decide.ErrRecoveryInstallation},
		{
			name:        "no update or rebuild",
			base:        "main",
			self:        config.Self{Sources: []string{"kindling/"}},
			want:        decide.ErrRecoveryInstallation,
			wantMessage: "no running build or rebuild procedure can be identified",
		},
		{
			name:        "fix off the default branch",
			base:        "maintenance",
			self:        config.Self{Sources: []string{"kindling/"}, Update: true},
			want:        decide.ErrRecoveryOffDefault,
			wantMessage: "the default branch does not contain the merge for #41",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := gitwstest.NewRepo(t)
			built := repo.Run(repo.Origin, "rev-parse", "main")
			if tc.base != "main" {
				repo.Run(repo.Origin, "branch", tc.base, "main")
			}
			merged := repo.Commit(tc.base, map[string]string{"kindling/fix.go": "package main\n"}, "correct the cap")
			fix := githubtest.OpenPR(merged, false)
			fix.Base.Ref = tc.base
			fix.Head.Ref, fix.State = issue.BranchName(41), "closed"
			fix.Merged, fix.MergeCommitSHA = true, merged
			_, gh := controltest.NewGitHub(t, &githubtest.State{
				Issue:    github.Issue{Number: 41, State: "closed", StateReason: "completed"},
				OtherPRs: []github.PR{*fix},
			})

			log := slog.New(slog.DiscardHandler)
			cfg := &config.Config{Self: tc.self}
			current := func() *config.Config { return cfg }
			defaultRef := func() string { return "origin/main" }
			updates := selfupdate.New(current, log, repo.WS, defaultRef)
			if !tc.unknown {
				updates.Identify(built, "")
			}
			reader := &Reader{Config: current, Log: log, GitHub: gh, Git: repo.WS, Updates: updates, DefaultRef: defaultRef}
			grant := ledger.Attempt{
				Role:             ledger.RoleKindling,
				Outcome:          ledger.OutcomeDeferred,
				Blockers:         []int{41},
				CeilingDiagnosis: &ledger.CeilingDiagnosis{Role: config.RolePlanner},
			}
			o := Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Ledger: ledger.Ledger{Attempts: []ledger.Attempt{grant}}}}}
			if err := repo.WS.Sync(t.Context()); err != nil {
				t.Fatal(err)
			}

			need, err := reader.observeRebuild(t.Context(), o)

			if need != nil || !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.wantMessage) {
				t.Fatalf("rebuild need = %+v, error = %v, want %v", need, err, tc.want)
			}
		})
	}
}
