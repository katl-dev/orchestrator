package unblock_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/publish"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/control/triagepr"
	"github.com/katl-dev/orchestrator/kindling/internal/control/unblock"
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

const (
	originalScope = "Original scope"
	linkWrite     = "POST issues/7/dependencies/blocked_by"
)

// movedHarness applies decisions on issue 7 through an Unblocker over a real
// store, filer, publisher and workspace and a fake GitHub.
type movedHarness struct {
	t     *testing.T
	repo  *gitwstest.Repo
	g     githubtest.GitHub
	gh    *github.Client
	store *store.Store
	u     *unblock.Unblocker
}

func newMovedHarness(t *testing.T) *movedHarness {
	return newMovedHarnessOver(t, func(g githubtest.GitHub) http.RoundTripper { return g })
}

// newMovedHarnessOver is newMovedHarness with over between the client and the
// fake GitHub.
func newMovedHarnessOver(t *testing.T, over func(githubtest.GitHub) http.RoundTripper) *movedHarness {
	t.Helper()
	t.Parallel()
	repo := gitwstest.NewRepo(t)
	g := githubtest.GitHub{File: filepath.Join(t.TempDir(), "state.json"), Origin: repo.Origin}
	(&githubtest.State{
		Issue: github.Issue{
			Number: 7,
			ID:     7000,
			State:  "open",
			Body:   originalScope,
			User:   github.User{Login: "me"},
			Labels: []github.Label{{Name: "kindling"}},
		},
		Comments: map[int][]github.Comment{},
		TrackPR:  true,
	}).Save(g.File)
	controltest.GuardActionNeeded(t, g)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	gh, err := github.New("o/r", githubtest.App(t), over(g), log)
	if err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(t.TempDir(), "store")
	st := controltest.OpenStore(t, dir)
	cfg := &config.Config{
		Repo:     "o/r",
		StateDir: dir,
		Limits:   config.Limits{FiledDrafts: 20},
		Issues:   config.Issues{Labels: []string{"kindling"}, DesignLabel: "kind/design", SpikeLabel: "kind/spike"},
	}
	trusts := func(login string) bool { return login == "me" || login == "a" }
	publisher := &publish.Publisher{Store: st, GitHub: gh, Log: log, Trusts: trusts, Repo: func() string { return "o/r" }, DefaultBranch: func() string { return "main" }}
	filer := filing.New(filing.Deps{
		Config:     func() *config.Config { return cfg },
		Log:        log,
		GitHub:     gh,
		Repo:       func() string { return gh.Repo },
		Store:      st,
		Repository: noRepository{},
		Self:       func() string { return "me" },
		Trusts:     trusts,
		Selects:    func(i github.Issue) bool { return trusts(i.User.Login) },
		Render:     func(login, text string) (string, bool) { return issue.StripMarkers(text), trusts(login) },
		Recorded: func(ctx context.Context, n int) (github.Issue, error) {
			i, err := gh.Issue(ctx, n)
			if github.IsNotFound(err) {
				return github.Issue{}, nil
			}
			return i, err
		},
		OpenPRs:    func(context.Context) (map[int]*github.PR, error) { return nil, nil },
		Display:    publisher.Record,
		Wake:       func(int) {},
		ChildLimit: func() int { return 0 },
		LinkWrites: new(atomic.Uint64),
	})
	h := &movedHarness{t: t, repo: repo, g: g, gh: gh, store: st}
	h.u = &unblock.Unblocker{
		GitHub:       gh,
		Store:        st,
		Filer:        filer,
		PullRequests: &triagepr.Guard{GitHub: gh, Git: repo.WS, Publisher: publisher},
		Publisher:    publisher,
		Git:          repo.WS,
		Log:          log,
		Append:       publisher.Append,
		Refresh:      func(context.Context) {},
	}
	return h
}

// noRepository is for filing from a home issue only.
type noRepository struct{}

func (noRepository) Filed() (map[string]int, error) { return nil, errors.New("no repository batches") }
func (noRepository) Bind(map[string]int) error      { return errors.New("no repository batches") }

// facts is what the loop observes of issue 7 that Apply reads.
func (h *movedHarness) facts() decide.Facts {
	h.t.Helper()
	st := h.g.State()
	o := decide.Facts{Snapshot: issue.Snapshot{Issue: st.View(7), PR: st.PR, Ledger: controltest.Load(h.t, h.store, 7).Ledger}}
	o.Issue.Parent = h.gh.ParentOf(o.Issue)
	if st.PR != nil {
		pr, err := h.gh.PR(h.t.Context(), st.PR.Number)
		if err != nil {
			h.t.Fatal(err)
		}
		o.PR, o.BranchHead = pr, pr.Head.SHA
	}
	return o
}

func (h *movedHarness) apply() error {
	h.t.Helper()
	return h.u.Apply(h.t.Context(), h.facts(), decidetest.Limits)
}

func (h *movedHarness) mustApply() {
	h.t.Helper()
	if err := h.apply(); err != nil {
		h.t.Fatal(err)
	}
}

func (h *movedHarness) refused(want string) {
	h.t.Helper()
	err := h.apply()
	if r, ok := errors.AsType[unblock.Refusal](err); !ok || !strings.Contains(r.Error(), want) {
		h.t.Fatalf("Apply = %v, want a refusal containing %q", err, want)
	}
}

func (h *movedHarness) record(attempts ...ledger.Attempt) {
	h.t.Helper()
	controltest.Record(h.t, h.store, 7, attempts...)
}

func (h *movedHarness) add(i github.Issue)                  { h.g.Add(i) }
func (h *movedHarness) edit(change func(*githubtest.State)) { h.g.Edit(change) }
func (h *movedHarness) state() *githubtest.State            { return h.g.State() }
func (h *movedHarness) writes(route string) int             { return h.g.WriteCount(route) }

func (h *movedHarness) branchExists() bool {
	return h.repo.Run(h.repo.Origin, "for-each-ref", "refs/heads/"+issue.BranchName(7)) != ""
}

// pullRequest gives issue 7 an open pull request and returns its head.
func (h *movedHarness) pullRequest() string {
	h.t.Helper()
	return controltest.ApprovedPR(h.t, h.repo, h.store, h.g, func(dir string) {
		if err := os.WriteFile(filepath.Join(dir, "old-pr.txt"), []byte("old\n"), 0o644); err != nil {
			h.t.Fatal(err)
		}
	})
}

func replanDecision(action, disposition string) ledger.Triage {
	d := ledger.Triage{
		Action:          action,
		Reason:          "The scope exceeds a single change",
		Guidance:        "Remove scheduling from this issue",
		PRDisposition:   disposition,
		ReplacementBody: filingtest.FormBody("The issue now covers the queue.", "the queue expires leases."),
		Defect:          issue.DefectNone,
	}
	if action == ledger.TriageSplit {
		d.Title, d.Body = "Extract the lease parser", filingtest.FormBody("Read lease files.", "malformed leases are rejected.")
	}
	return d
}

// replan records a triage decision that replans the issue, made about its
// present body and pull request.
func (h *movedHarness) replan(decision ledger.Triage, head string) {
	h.t.Helper()
	target := &ledger.TriageTarget{SourceScope: issue.ClosureScope(h.facts().Issue), Head: head}
	if head != "" {
		target.PR = 70
	}
	h.record(decidetest.TriageRow(decision, decidetest.WithStarted(decidetest.PlanStarted), func(a *ledger.Attempt) { a.TriageTarget = target }))
}

func TestReplanRefusesInvalidOrChangedPullRequest(t *testing.T) {
	for _, changed := range []bool{false, true} {
		name, disposition, want := "missing disposition", "", "keep or close disposition"
		if changed {
			name, disposition, want = "changed head", ledger.PrClose, "changed after triage"
		}
		t.Run(name, func(t *testing.T) {
			h := newMovedHarness(t)
			head := h.pullRequest()
			h.replan(replanDecision(ledger.TriageRedo, disposition), head)
			if changed {
				h.repo.Commit(issue.BranchName(7), map[string]string{"elsewhere.txt": "updated"}, "another push")
				h.repo.Run(h.repo.Origin, "checkout", "-q", "main")
			}

			h.refused(want)

			if st := h.state(); st.Issue.Body != originalScope || st.PR.State != "open" || h.writes("PATCH pulls/70") != 0 || !h.branchExists() {
				t.Errorf("refusal did not leave the work intact: issue %+v, PR %+v, writes %v", st.Issue, st.PR, st.Writes)
			}
		})
	}
}

func TestReplanRejectsMissingScopeBeforeWrites(t *testing.T) {
	for _, tc := range []struct {
		name, action, want string
	}{
		{"replacement is blank", ledger.TriageRedo, "complete replacement issue body"},
		{"split first part has no Done when", ledger.TriageSplit, "must state a Done when"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMovedHarness(t)
			decision := replanDecision(tc.action, ledger.PrClose)
			if tc.action == ledger.TriageRedo {
				decision.ReplacementBody = "  "
			} else {
				decision.Body = "The first part reads leases."
			}
			head := h.pullRequest()
			controltest.AddEpic(h.g, 20)
			h.edit(func(st *githubtest.State) { st.Parent = 20 })
			h.replan(decision, head)

			h.refused(tc.want)

			if st := h.state(); st.Issue.Body != originalScope || st.PR.State != "open" || !h.branchExists() ||
				h.writes("PATCH issues/7") != 0 || h.writes("POST issues") != 0 || h.writes("PATCH pulls/70") != 0 {
				t.Errorf("invalid scope changed the source, filed work or applied the disposition: %v", st.Writes)
			}
		})
	}
}

// Only the replacement issue body must fit on GitHub, whatever the earlier
// attempts recorded.
func TestReplanChecksGitHubBodyLimit(t *testing.T) {
	for _, tc := range []struct {
		name            string
		prior, decision int
		refused         bool
	}{
		{"oversized issue body", 0, 66 << 10, true},
		{"fits despite large prior attempts", 28 << 10, 50 << 10, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMovedHarness(t)
			decision := replanDecision(ledger.TriageRedo, ledger.PrClose)
			decision.ReplacementBody = filingtest.FormBody(strings.Repeat("x", tc.decision), "the queue expires leases.")
			h.replan(decision, h.pullRequest())
			controltest.Edit(t, h.store, 7, func(d *issue.Document) {
				prior := decidetest.ReviewRow(config.RoleReviewer, ledger.OutcomeApprove, "", decidetest.WithDetail(strings.Repeat("p", tc.prior)))
				d.Ledger.Attempts = append([]ledger.Attempt{prior}, d.Ledger.Attempts...)
			})

			if tc.refused {
				h.refused("exceeds GitHub's body limit")
				if st := h.state(); st.Issue.Body != originalScope || st.PR.State != "open" {
					t.Fatalf("oversize decision did not preserve the original work: %v", st.Writes)
				}
				return
			}
			h.mustApply()
			if st := h.state(); st.Issue.Body != strings.TrimSpace(decision.ReplacementBody) || st.PR.State != "closed" {
				t.Fatalf("the stored replan did not apply: writes %v", st.Writes)
			}
		})
	}
}

// A dependant that needed only work that has merged can make the source's real
// prerequisite look like a cycle. Reject checking the prerequisite against the
// stale link, and releasing a dependant the decision did not name.
func TestExistingReleasesStaleDependants(t *testing.T) {
	for _, tc := range []struct {
		name            string
		blocker         int
		edges           map[int][]int
		source, kept    []int
		keptDependantOf int
	}{
		{"with an unnamed dependant", 43, map[int][]int{43: {51}, 51: {7}, 8: {7}}, []int{43}, []int{7}, 8},
		{"blocker already waiting on the released one", 43, map[int][]int{43: {51}, 51: {7}}, []int{43}, []int{51}, 43},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMovedHarness(t)
			for _, n := range []int{8, 43, 51} {
				h.add(github.Issue{Number: n})
			}
			h.edit(func(st *githubtest.State) { st.Edges = tc.edges })
			h.record(decidetest.TriageRow(ledger.Triage{
				Action:            ledger.TriageExisting,
				Reason:            "The remainder needs the record.",
				BlockedBy:         []int{tc.blocker},
				ReleaseDependants: []int{51},
			}))

			h.mustApply()

			st := h.state()
			if !slices.Equal(st.Edges[7], tc.source) || len(st.Edges[51]) != 0 || !slices.Equal(st.Edges[tc.keptDependantOf], tc.kept) {
				t.Errorf("dependencies = %v, want #7 blocked by #43, #51 released and #%d still waiting on %v", st.Edges, tc.keptDependantOf, tc.kept)
			}
			if last := controltest.Load(t, h.store, 7).Ledger.Last(); last.Outcome != ledger.OutcomeDeferred || !slices.Equal(last.Blockers, tc.source) {
				t.Errorf("completion = %+v, want a deferral on #43", last)
			}
		})
	}
}

// Scope that a split moves takes the dependants that needed only it along.
// Reject freeing one before it waits on the part, leaving its recorded deferral
// on the source in force or moving one that needs the remainder. A named
// dependant carrying a legacy marker is also moved. Each write may be lost
// and repeated.
func TestSplitMovesDependantsToTheFirstPart(t *testing.T) {
	for _, failure := range []string{
		"",
		"POST issues/8/dependencies/blocked_by",
		"DELETE issues/8/dependencies/blocked_by/7000",
	} {
		t.Run(failure, func(t *testing.T) {
			h := newMovedHarness(t)
			decision := replanDecision(ledger.TriageSplit, "")
			decision.ReleaseDependants = []int{8, 21}
			controltest.AddEpic(h.g, 20)
			h.add(github.Issue{Number: 8})
			h.add(github.Issue{Number: 9})
			h.add(github.Issue{Number: 21, Body: "**Accepts:** #20"})
			h.edit(func(st *githubtest.State) {
				st.Parent, st.Parents = 20, map[int]int{21: 20}
				st.Edges = map[int][]int{8: {7}, 9: {7}, 21: {7}}
			})
			controltest.Record(t, h.store, 8, ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Blockers: []int{7}})
			h.replan(decision, "")

			if failure != "" {
				h.edit(func(st *githubtest.State) { st.Lost, st.FailOn = true, failure })
				if err := h.apply(); err == nil {
					t.Fatal("the lost response was not reported")
				}
				if len(h.state().Edges[8]) == 0 {
					t.Fatal("#8 was free to start while the split was unfinished")
				}
			}
			h.mustApply()

			st, filed := h.state(), h.g.Created()
			if len(filed) != 1 {
				t.Fatalf("filed %d issues, want 1", len(filed))
			}
			part := filed[0].Number
			if !slices.Equal(st.Edges[8], []int{part}) || !slices.Equal(st.Edges[9], []int{7}) ||
				!slices.Equal(st.Edges[7], []int{part}) || !slices.Equal(st.Edges[21], []int{part}) {
				t.Errorf("dependencies = %v, want #8 and #7 on #%d, and #21 on the part, #9 still on #7", st.Edges, part)
			}
			if held := controltest.Load(t, h.store, 8).Ledger.HeldBlockers(); len(held) != 0 {
				t.Errorf("#8 still records a wait on %v", held)
			}
		})
	}
}

// A bad second name must leave the first one untouched.
func TestPrerequisiteLinkRefusals(t *testing.T) {
	epic := github.Issue{Number: 40, Type: &github.IssueType{Name: issue.TypeEpic}, SubIssues: github.SubIssuesSummary{Total: 1}}
	for _, tc := range []struct {
		name     string
		numbers  []int
		issues   []github.Issue
		reason   string
		edges    map[int][]int
		parents  map[int]int
		recorded bool
		released bool
	}{
		{name: "closed", numbers: []int{31}, issues: []github.Issue{{Number: 31, State: "closed"}}, reason: "None of the named prerequisites (#31) is open"},
		{name: "missing", numbers: []int{30, 31}, reason: "#31 does not exist"},
		{name: "pull request", numbers: []int{30, 31}, issues: []github.Issue{{Number: 31, State: "closed", PullRequest: &github.IssuePR{}}}, reason: "#31 is a pull request"},
		{name: "direct cycle", numbers: []int{30, 31}, issues: []github.Issue{{Number: 31}}, edges: map[int][]int{31: {7}}},
		{name: "cycle through an inherited blocker", numbers: []int{30, 31}, issues: []github.Issue{{Number: 31}, epic}, edges: map[int][]int{40: {7}}, parents: map[int]int{31: 40}},
		{name: "sub-issue names its own epic", numbers: []int{30, 40}, issues: []github.Issue{epic}, parents: map[int]int{7: 40}},
		{name: "inherited wait one level down", numbers: []int{30}, issues: []github.Issue{{Number: 32}, epic}, edges: map[int][]int{30: {32}, 40: {7}}, parents: map[int]int{32: 40}},
		{name: "recorded cycle", numbers: []int{30, 31}, issues: []github.Issue{{Number: 31}}, reason: "would close a cycle", recorded: true},
		{name: "released recorded wait", numbers: []int{30, 31}, issues: []github.Issue{{Number: 31}}, recorded: true, released: true},
	} {
		run := func(t *testing.T, triage bool) {
			h := newMovedHarness(t)
			h.add(github.Issue{Number: 30})
			for _, i := range tc.issues {
				h.add(i)
			}
			h.edit(func(st *githubtest.State) {
				st.Edges, st.Parents = tc.edges, tc.parents
				if st.Parents[7] == 40 {
					st.SubIssues = map[int][]github.Issue{40: {st.Issue}}
				}
			})
			if tc.recorded {
				wait := ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeLinked, Blockers: []int{7}, Started: time.Now()}
				if tc.released {
					wait.ReleasedBlockers = []int{7}
				}
				controltest.Record(t, h.store, 31, wait)
			}
			history := []ledger.Attempt{decidetest.StoppedRow(config.RolePlanner, decidetest.PrerequisiteNeed(tc.numbers...), decidetest.WithDetail(""))}
			if triage {
				history = append(history, decidetest.TriageRow(ledger.Triage{Action: ledger.TriageExisting, BlockedBy: tc.numbers}))
			}
			h.record(history...)

			if tc.released {
				h.mustApply()
				if got := h.writes(linkWrite); got != 2 {
					t.Fatalf("wrote %d links, want both prerequisites linked", got)
				}
				return
			}
			reason := tc.reason
			if reason == "" {
				reason = "would close a cycle"
			}
			h.refused(reason)
			if h.writes(linkWrite) != 0 {
				t.Fatalf("wrote links for a refused stop or decision: %v", h.state().Edges[7])
			}
		}
		if tc.reason == "" {
			t.Run(tc.name+"/planner", func(t *testing.T) { run(t, false) })
			t.Run(tc.name+"/triage", func(t *testing.T) { run(t, true) })
		} else {
			t.Run(tc.name, func(t *testing.T) { run(t, false) })
		}
	}
}

// Reject releasing a dependant's recorded wait when the new dependency is
// refused for a stop, or writing a link past the capacity GitHub has.
func TestPrerequisiteAndTriageDependencyCapacity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		triage bool
		refuse bool
	}{
		{"prerequisite capacity", false, false},
		{"triage capacity", true, false},
		{"prerequisite 422", false, true},
		{"triage 422", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMovedHarness(t)
			open, writes, detail := 17, 0, "#30: 100 blockers, limit 100"
			if tc.refuse {
				open, writes, detail = 16, 1, "injected dependency validation refusal"
				h.edit(func(st *githubtest.State) { st.RefuseLink = linkWrite })
			}
			h.fillBlockers(open)
			h.add(github.Issue{Number: 30})
			h.add(github.Issue{Number: 8})
			h.edit(func(st *githubtest.State) { st.Edges[8] = []int{7} })
			controltest.Record(t, h.store, 8, ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeLinked, Blockers: []int{7}, Started: time.Now()})
			stop := decidetest.StoppedRow(config.RolePlanner, decidetest.PrerequisiteNeed(30))
			h.record(stop)
			if tc.triage {
				h.record(stop, decidetest.TriageRow(ledger.Triage{Action: ledger.TriageExisting, BlockedBy: []int{30}, ReleaseDependants: []int{8}}))
			}

			h.refused(detail)

			if h.writes(linkWrite) != writes || len(h.state().Edges[7]) != 83+open {
				t.Fatalf("writes %v", h.state().Writes)
			}
			dependant := controltest.Load(t, h.store, 8)
			if got := len(h.state().Edges[8]); (got == 0) != tc.triage || (len(dependant.Ledger.HeldBlockers()) == 0) != tc.triage {
				t.Fatalf("dependant links = %d, recorded waits = %v, triage = %t", got, dependant.Ledger.HeldBlockers(), tc.triage)
			}
		})
	}
}

func (h *movedHarness) fillBlockers(open int) {
	h.t.Helper()
	h.edit(func(st *githubtest.State) { st.FillBlockers(7, open) })
}
