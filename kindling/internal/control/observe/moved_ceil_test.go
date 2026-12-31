package observe

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/selfupdate"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Rejects waiting for a self-update that keeps failing, and letting a fence in
// the diagnostic end the block that quotes it, or rewriting the diagnostic.
func TestCeilingFixWhoseUpdateKeepsFailing(t *testing.T) {
	const output = "start-up check: unknown settings\n```\n## Build details"
	repo := gitwstest.NewRepo(t)
	built := repo.Run(repo.Origin, "rev-parse", "main")
	merged := repo.Commit("main", map[string]string{"kindling/fix.go": "package main\n"}, "correct the cap")
	fix := githubtest.OpenPR(merged, false)
	fix.Head.Ref, fix.State = issue.BranchName(41), "closed"
	fix.Merged, fix.MergeCommitSHA = true, merged
	_, gh := controltest.NewGitHub(t, &githubtest.State{
		Issue:    github.Issue{Number: 41, State: "closed", StateReason: "completed"},
		OtherPRs: []github.PR{*fix},
	})
	log := slog.New(slog.DiscardHandler)
	cfg := &config.Config{Self: config.Self{Sources: []string{"kindling/"}, Update: true}}
	current := func() *config.Config { return cfg }
	defaultRef := func() string { return "origin/main" }
	updates := selfupdate.New(current, log, repo.WS, defaultRef)
	updates.Identify(built, "")
	reader := &Reader{Config: current, Log: log, GitHub: gh, Git: repo.WS, Updates: updates, DefaultRef: defaultRef}
	o := Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Ledger: ledger.Ledger{Attempts: []ledger.Attempt{{
		Role:             ledger.RoleKindling,
		Outcome:          ledger.OutcomeDeferred,
		Blockers:         []int{41},
		CeilingDiagnosis: &ledger.CeilingDiagnosis{Role: config.RolePlanner},
	}}}}}}
	if err := repo.WS.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Two failures the hold bound apart make a run.
	now := time.Now()
	updates.Now = func() time.Time { return now.Add(-4 * time.Hour) }
	updates.Finish(merged, errors.New(output))
	updates.Now = func() time.Time { return now }
	updates.Finish(merged, errors.New(output))

	need, err := reader.observeRebuild(t.Context(), o)

	if need != nil || !errors.Is(err, decide.ErrRecoveryUpdateFailed) {
		t.Fatalf("rebuild need = %+v, error = %v, want failed updates", need, err)
	}
	want := fmt.Sprintf("the update to %s failed and is retried after 30m0s: %s\n", issue.ShortSHA(merged), output)
	var block strings.Builder
	found := false
	for line := range field.MarkdownLines(err.Error()) {
		switch {
		case line.Fence == "":
		case line.Opener:
			block.Reset()
		case line.Closer:
			found = found || block.String() == want
		default:
			block.WriteString(line.Text)
		}
	}
	if !found {
		t.Errorf("no fenced block holds the literal diagnostic %q:\n%s", want, err)
	}
}

// Rejects a second read of the ceiling part, which could discard or contradict
// the first, a missing part read as anything but none, and crediting a ceiling
// split as a landed one.
func TestCeilingRemainderPartObservation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		triages int
		missing bool
	}{
		{name: "completed below the triage limit", triages: 1},
		{name: "completed at the triage limit"},
		{name: "missing below the triage limit", triages: 1, missing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := gitwstest.NewRepo(t)
			part := github.Issue{Number: 8, State: "closed", StateReason: "completed"}
			_, gh := controltest.NewGitHub(t, &githubtest.State{Issue: github.Issue{Number: 7, State: "open"}})
			st := controltest.OpenStore(t, t.TempDir())
			controltest.Record(t, st, 7, ledger.Attempt{
				Role:    ledger.RoleKindling,
				Outcome: ledger.OutcomeReplanned,
				Purpose: ledger.PurposeCeilingTriage,
				Replan:  &ledger.ReplanCompletion{SplitPart: part.Number},
			})
			log := slog.New(slog.DiscardHandler)
			cfg := &config.Config{Limits: config.Limits{Triages: tc.triages}}
			current := func() *config.Config { return cfg }
			defaultRef := func() string { return "origin/main" }
			reads := 0
			reader := &Reader{
				Config:        current,
				Log:           log,
				GitHub:        gh,
				Store:         st,
				Git:           repo.WS,
				DefaultRef:    defaultRef,
				DefaultBranch: func() string { return "main" },
				Updates:       selfupdate.New(current, log, repo.WS, defaultRef),
				Filer:         filing.New(filing.Deps{Config: current, Log: log, GitHub: gh, Store: st}),
				Trusts:        func(string) bool { return false },
				TrustedLogins: func() []string { return nil },
				Self:          func() string { return "me" },
				Recorded: func(context.Context, int) (github.Issue, error) {
					reads++
					if reads > 1 {
						return github.Issue{}, errors.New("read twice")
					}
					if tc.missing {
						return github.Issue{}, nil
					}
					return part, nil
				},
			}

			o, err := reader.Read(t.Context(), 7)
			if err != nil {
				t.Fatalf("observe after %d part reads: %v", reads, err)
			}
			want := part
			if tc.missing {
				want = github.Issue{}
			}
			if reads != 1 || !reflect.DeepEqual(o.RemainderPart, want) {
				t.Errorf("part %+v after %d reads, want %+v after one", o.RemainderPart, reads, want)
			}
			if o.LandedSplits != 0 {
				t.Errorf("landed splits = %d, want no credit for a ceiling split", o.LandedSplits)
			}
		})
	}
}

// Rejects taking a mere cross-reference to a merged pull request as the fix, and
// missing a fix that landed in a maintainer's pull request.
func TestCeilingFixInAnotherPullRequest(t *testing.T) {
	for _, closes := range []bool{true, false} {
		t.Run(fmt.Sprintf("closes=%t", closes), func(t *testing.T) {
			repo := gitwstest.NewRepo(t)
			built := repo.Run(repo.Origin, "rev-parse", "main")
			merged := repo.Commit("main", map[string]string{"kindling/fix.go": "package main\n"}, "correct the cap")
			fix := githubtest.OpenPR(merged, false)
			fix.Number, fix.Head.Ref, fix.State = 71, "maintainer-fix", "closed"
			fix.Merged, fix.MergeCommitSHA = true, merged
			ref := map[string]any{"number": 71, "repository": map[string]string{"nameWithOwner": "o/r"}}
			rendered := map[string]any{"timelineItems": map[string]any{"nodes": []any{map[string]any{"source": ref}}}}
			if closes {
				rendered["closedByPullRequestsReferences"] = map[string]any{"nodes": []any{ref}}
			}
			_, gh := controltest.NewGitHub(t, &githubtest.State{
				Issue:        github.Issue{Number: 41, State: "closed", StateReason: "completed"},
				OtherPRs:     []github.PR{*fix},
				RenderedWork: rendered,
			})
			log := slog.New(slog.DiscardHandler)
			cfg := &config.Config{Self: config.Self{Sources: []string{"kindling/"}, Update: true}}
			current := func() *config.Config { return cfg }
			defaultRef := func() string { return "origin/main" }
			updates := selfupdate.New(current, log, repo.WS, defaultRef)
			updates.Identify(built, "")
			reader := &Reader{Config: current, Log: log, GitHub: gh, Git: repo.WS, Updates: updates, DefaultRef: defaultRef}
			o := Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Ledger: ledger.Ledger{Attempts: []ledger.Attempt{{
				Role:             ledger.RoleKindling,
				Outcome:          ledger.OutcomeDeferred,
				Blockers:         []int{41},
				CeilingDiagnosis: &ledger.CeilingDiagnosis{Role: config.RolePlanner},
			}}}}}}
			if err := repo.WS.Sync(t.Context()); err != nil {
				t.Fatal(err)
			}

			need, err := reader.observeRebuild(t.Context(), o)

			if closes && (err != nil || need == nil || need.Merged != merged) {
				t.Fatalf("need = %+v, error = %v, want a wait for a build with %s", need, err, merged)
			}
			if !closes && (need != nil || !errors.Is(err, decide.ErrUnverifiedFix)) {
				t.Fatalf("need = %+v, error = %v, want an unverified fix", need, err)
			}
		})
	}
}
