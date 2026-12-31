package observe

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/consolidation"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/selfupdate"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// unblockReader reads issue 7 over a real store and workspace and a fake
// GitHub whose branches are repo's.
type unblockReader struct {
	t     *testing.T
	repo  *gitwstest.Repo
	g     githubtest.GitHub
	store *store.Store
	rd    *Reader
}

func newUnblockReader(t *testing.T) *unblockReader {
	t.Helper()
	repo := gitwstest.NewRepo(t)
	g, _ := controltest.NewGitHub(t, &githubtest.State{Issue: decidetest.OpenIssue(), TrackPR: true})
	g.Origin = repo.Origin
	log := slog.New(slog.DiscardHandler)
	gh, err := github.New("o/r", githubtest.App(t), g, log)
	if err != nil {
		t.Fatal(err)
	}
	st := controltest.OpenStore(t, t.TempDir())
	cfg := &config.Config{Limits: config.Limits{Triages: 2}}
	configured := func() *config.Config { return cfg }
	rd := &Reader{
		Config:        configured,
		Log:           log,
		GitHub:        gh,
		Store:         st,
		Git:           repo.WS,
		Consolidation: consolidation.New(configured, func() string { return "origin/main" }, log, repo.WS, gh, nil, func(string) bool { return true }),
		Filer:         filing.New(filing.Deps{Config: configured, Log: log, GitHub: gh, Repo: func() string { return gh.Repo }, Trusts: func(login string) bool { return login == "me" }, Store: st}),
		Trusts:        func(login string) bool { return login == "me" },
		Updates:       selfupdate.New(configured, log, nil, func() string { return "origin/main" }),
		Recorded: func(ctx context.Context, n int) (github.Issue, error) {
			i, err := gh.Issue(ctx, n)
			if github.IsNotFound(err) {
				return github.Issue{}, nil
			}
			return i, err
		},
		DefaultBranch: func() string { return "main" },
		DefaultRef:    func() string { return "origin/main" },
	}
	return &unblockReader{t: t, repo: repo, g: g, store: st, rd: rd}
}

func (h *unblockReader) record(attempts ...ledger.Attempt) {
	h.t.Helper()
	controltest.Record(h.t, h.store, 7, attempts...)
}

func (h *unblockReader) read() Observation {
	h.t.Helper()
	o, err := h.rd.Read(h.t.Context(), 7)
	if err != nil {
		h.t.Fatal(err)
	}
	return o
}

func (h *unblockReader) state(n int, state string) {
	h.g.Edit(func(st *githubtest.State) { st.Update(n, func(i *github.Issue) { i.State = state }) })
}

func deferredOn(blockers ...int) ledger.Attempt {
	return ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Blockers: blockers}
}

// Recorded waits hold without a visible link, follow the blocker's state, and
// survive a deleted blocker without hiding a later one.
func TestRecordedBlockersFollowTheirState(t *testing.T) {
	for name, row := range map[string]ledger.Attempt{
		"list":   deferredOn(32, 39),
		"linked": {Role: ledger.RoleKindling, Outcome: ledger.OutcomeLinked, Blockers: []int{32, 39}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newUnblockReader(t)
			h.g.Add(github.Issue{Number: 32})
			h.g.Add(github.Issue{Number: 39})
			h.record(row)
			for _, step := range []struct {
				change func()
				want   []int
			}{
				{func() {}, []int{32, 39}},
				{func() { h.state(32, "closed") }, []int{39}},
				{func() { h.state(32, "open") }, []int{32, 39}},
				{func() { h.g.Edit(func(st *githubtest.State) { delete(st.Others, 32) }) }, []int{39}},
				{func() { h.state(39, "closed") }, nil},
			} {
				step.change()
				if got := h.read().BlockedBy; !slices.Equal(got, step.want) {
					t.Fatalf("blockers = %v, want %v", got, step.want)
				}
			}
		})
	}
}

// Reject a legacy singular blocker not holding or not crediting the deferral.
func TestLegacySingularBlockerHolds(t *testing.T) {
	h := newUnblockReader(t)
	h.g.Add(github.Issue{Number: 32})
	h.record(ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Blocker: 32})

	if got := h.read().BlockedBy; !slices.Equal(got, []int{32}) {
		t.Errorf("blockers = %v", got)
	}
}

// Reject treating a failed read as evidence that a recorded blocker is gone.
func TestRecordedBlockerReadFailure(t *testing.T) {
	h := newUnblockReader(t)
	h.g.Add(github.Issue{Number: 32})
	h.record(deferredOn(32))
	h.g.Edit(func(st *githubtest.State) { st.FailOn = "GET issues/32" })

	_, err := h.rd.Read(t.Context(), 7)

	if err == nil || !strings.Contains(err.Error(), "observe recorded blocker #32") {
		t.Errorf("Read = %v, want the read failure", err)
	}
}

// After a release, a named prerequisite counts only while it is an open issue.
func TestReleasedNamedPrerequisites(t *testing.T) {
	for _, tc := range []struct {
		name   string
		closed bool
		need   *ledger.Need
		want   []int
	}{
		{name: "only the second is open", need: decidetest.BlockedNeed, want: []int{31}},
		{name: "every one closed", closed: true, need: decidetest.BlockedNeed},
		{name: "one that does not exist", need: &ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "Blocked by #99:"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newUnblockReader(t)
			h.g.Add(github.Issue{Number: 30, State: "closed"})
			h.g.Add(github.Issue{Number: 31})
			if tc.closed {
				h.state(31, "closed")
			}
			h.record(decidetest.StoppedBy(config.RolePlanner, tc.need)...)

			if got := h.read().NamedOpen; !slices.Equal(got, tc.want) {
				t.Errorf("named open = %v, want %v", got, tc.want)
			}
		})
	}
}

// Reject crediting a split whose part is not closed as completed now, reading
// parts when the answer cannot matter, and deciding from a failed read.
func TestLandedSplits(t *testing.T) {
	split := func(n int) []ledger.Attempt {
		started := decidetest.PlanStarted.Add(time.Duration(n) * time.Hour)
		return []ledger.Attempt{
			decidetest.TriageRow(ledger.Triage{Action: ledger.TriageSplit}, decidetest.WithStarted(started)),
			{Role: ledger.RoleKindling, Outcome: ledger.OutcomeReplanned, Replan: &ledger.ReplanCompletion{TriageStarted: started, SplitPart: n}},
		}
	}
	for _, tc := range []struct {
		state string
		want  int
	}{
		{"completed", 2},
		{"open", 1},
		{"not_planned", 1},
		{"duplicate", 1},
		{"missing", 1},
	} {
		t.Run(tc.state, func(t *testing.T) {
			h := newUnblockReader(t)
			h.g.Add(github.Issue{Number: 30, State: "closed", StateReason: "completed"})
			if tc.state != "missing" {
				h.g.Add(github.Issue{Number: 31, State: "closed", StateReason: tc.state})
				if tc.state == "open" {
					h.state(31, "open")
				}
			}
			h.record(slices.Concat(split(30), split(31))...)

			if got := h.read().LandedSplits; got != tc.want {
				t.Errorf("landed = %d, want %d", got, tc.want)
			}
		})
	}
	t.Run("failed read", func(t *testing.T) {
		h := newUnblockReader(t)
		h.g.Add(github.Issue{Number: 30})
		h.g.Add(github.Issue{Number: 31})
		h.record(slices.Concat(split(30), split(31))...)
		h.g.Edit(func(st *githubtest.State) { st.FailOn = "GET issues/30" })

		_, err := h.rd.Read(t.Context(), 7)

		if err == nil || !strings.Contains(err.Error(), "observe split part #30") {
			t.Errorf("Read = %v", err)
		}
	})
	t.Run("generation bound reads no part", func(t *testing.T) {
		h := newUnblockReader(t)
		h.g.Add(github.Issue{Number: 30})
		h.g.Add(github.Issue{Number: 31})
		h.record(slices.Concat(split(30), split(31))...)
		controltest.MarkOrigin(t, h.g, issue.Origin{For: 9, Key: "lease-format", Generation: decide.MaxTriageGeneration})
		h.g.Edit(func(st *githubtest.State) { st.Issue.User.Login, st.FailOn = "me", "GET issues/30" })

		if o := h.read(); o.LandedSplits != 0 {
			t.Errorf("landed = %d", o.LandedSplits)
		}
	})
}

// The generation of an issue that triage filed, markers written before
// generations existed included.
func TestGenerationFromOrigin(t *testing.T) {
	for _, tc := range []struct {
		name string
		mark issue.Origin
		want int
	}{
		{"designer draft", issue.Origin{For: 9, Key: "lease-format"}, 0},
		{"legacy triage filing", issue.Origin{For: 9, Started: decidetest.PlanStarted}, 1},
		{"recorded generation", issue.Origin{For: 9, Key: "triage-1", Generation: 1}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newUnblockReader(t)
			h.g.Edit(func(st *githubtest.State) { st.Issue.User.Login = "me" })
			controltest.MarkOrigin(t, h.g, tc.mark)

			if got := h.read().Generation; got != tc.want {
				t.Errorf("generation = %d, want %d", got, tc.want)
			}
		})
	}
}

// design merges #41's pull request into the default branch and returns the
// merge commit.
func (h *unblockReader) mergeDesign() string {
	h.t.Helper()
	head := h.repo.Commit("kindling/issue-41", map[string]string{"design.md": "settled\n"}, "settle the design")
	h.repo.Run(h.repo.Origin, "merge", "--squash", issue.BranchName(41))
	h.repo.Run(h.repo.Origin, "commit", "-m", "merge design")
	merged := h.repo.Run(h.repo.Origin, "rev-parse", "HEAD")
	h.g.Edit(func(st *githubtest.State) {
		st.Update(41, func(i *github.Issue) { i.State, i.StateReason = "closed", "completed" })
		pr := githubtest.OpenPR(head, false)
		pr.Number, pr.Head.Ref, pr.State, pr.Merged, pr.MergeCommitSHA = 81, issue.BranchName(41), "closed", true, merged
		st.OtherPRs = append(st.OtherPRs, *pr)
	})
	return merged
}

// A merged prerequisite counts only when the default branch holds its merge
// commit, and says whether the reviewed head does. Spikes ignore it.
func TestMergedPrerequisites(t *testing.T) {
	for _, tc := range []struct {
		name                                  string
		inHead, elsewhere, unavailable, spike bool
		released                              bool
		keptWait                              bool
		want                                  int // prerequisites
	}{
		{name: "missing from the head", want: 1},
		{name: "incorporated", inHead: true, want: 1},
		{name: "incorporated before release", inHead: true, released: true, want: 1},
		{name: "missing from the head after release", released: true, keptWait: true, want: 1},
		{name: "released blocker", released: true},
		{name: "merged outside the default branch", elsewhere: true},
		{name: "merge commit unavailable", elsewhere: true, unavailable: true},
		{name: "spike", spike: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newUnblockReader(t)
			h.rd.Config().Issues.SpikeLabel = "kind/spike"
			h.g.Add(github.Issue{Number: 41})
			head := h.repo.Commit(issue.BranchName(7), map[string]string{"old-pr.txt": "old\n"}, "change")
			base := h.repo.Run(h.repo.Origin, "rev-parse", "main")
			merged := h.mergeDesign()
			switch {
			case tc.inHead:
				h.repo.Run(h.repo.Origin, "checkout", "-q", issue.BranchName(7))
				h.repo.Run(h.repo.Origin, "rebase", "main")
				head = h.repo.Run(h.repo.Origin, "rev-parse", "HEAD")
				h.repo.Run(h.repo.Origin, "checkout", "-q", "main")
			case tc.elsewhere:
				h.repo.Run(h.repo.Origin, "branch", "other", merged)
				h.repo.Run(h.repo.Origin, "reset", "-q", "--hard", base)
			}
			if tc.unavailable {
				h.g.Edit(func(st *githubtest.State) { st.OtherPRs[0].MergeCommitSHA = strings.Repeat("a", len(merged)) })
			}
			h.g.Edit(func(st *githubtest.State) {
				st.PR = githubtest.OpenPR(head, false)
				st.PR.Head.Ref = issue.BranchName(7)
				if tc.spike {
					st.Issue.Labels = []github.Label{{Name: "kind/spike"}}
				}
			})
			wait := deferredOn(41)
			if tc.released {
				if !tc.inHead && !tc.keptWait {
					wait.ReleasedBlockers = []int{41}
				}
				h.record(wait, decidetest.KindlingRow(ledger.OutcomeEscalated), decidetest.KindlingRow(ledger.OutcomeReleased))
			} else {
				h.record(wait)
			}

			got := h.read().Prerequisites

			if len(got) != tc.want {
				t.Fatalf("prerequisites = %+v, want %d", got, tc.want)
			}
			if tc.want == 1 && (got[0] != issue.MergedPrerequisite{Issue: 41, Commit: merged, InHead: tc.inHead}) {
				t.Errorf("prerequisite = %+v", got[0])
			}
		})
	}
}
