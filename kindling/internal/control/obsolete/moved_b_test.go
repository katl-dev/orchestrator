package obsolete_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/obsolete"
	"github.com/katl-dev/orchestrator/kindling/internal/control/publish"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/control/tracker"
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

const (
	closureSource      = "Keep the queue observable.\n\n**Done when:**\n\n- Reports start time.\n- Reports elapsed time.\n- Reports retries."
	closureDestination = "Report queue metrics.\n\n**Done when:** Reports queue length."
	closureIntegrated  = "Report queue metrics and timing.\n\n**Done when:**\n\n- Reports queue length.\n- Reports start time.\n- Reports elapsed time."
)

func moveQueueRequirements() issue.ClosureResult {
	return issue.ClosureResult{
		Verdict: issue.ClosureClose,
		Reason:  "The shared queue superseded this issue.",
		Account: []issue.RequirementDisposition{
			{Quote: "Keep the queue observable.", Disposition: "met", Evidence: "The shared queue publishes health on the default branch."},
			{Quote: "Reports start time.", Disposition: "moved", Issue: 30},
			{Quote: "Reports elapsed time.", Disposition: "moved", Issue: 30},
			{Quote: "Reports retries.", Disposition: "draft", Draft: "report-retries"},
		},
		Replacements: []issue.ClosureReplacement{{Issue: 30, Revision: tracker.BodyRevision(closureDestination), Body: closureIntegrated}},
		Drafts:       []issue.Draft{{Key: "report-retries", Kind: issue.DraftTask, Title: "Report retries", Body: filingtest.FormBody("Add a retry count.", "Reports retries.")}},
	}
}

// movedCloser closes issue 7, which #30 takes work from, over a real store,
// filer, publisher and workspace and a fake GitHub.
type movedCloser struct {
	t      *testing.T
	repo   *gitwstest.Repo
	g      githubtest.GitHub
	gh     *github.Client
	store  *store.Store
	closer *obsolete.Closer

	decision, assessment ledger.Attempt
}

func newMovedCloser(t *testing.T) *movedCloser {
	t.Helper()
	t.Parallel()
	repo := gitwstest.NewRepo(t)
	g := githubtest.GitHub{File: filepath.Join(t.TempDir(), "state.json"), Origin: repo.Origin}
	(&githubtest.State{
		Issue:    github.Issue{Number: 7, ID: 7000, State: "open", Body: closureSource, User: github.User{Login: "me"}, Labels: []github.Label{{Name: "kindling"}}},
		Comments: map[int][]github.Comment{},
		TrackPR:  true,
	}).Save(g.File)
	controltest.GuardActionNeeded(t, g)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	gh, err := github.New("o/r", githubtest.App(t), g, log)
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
	trusts := func(login string) bool { return login == "me" }
	render := func(login, text string) (string, bool) { return issue.StripMarkers(text), trusts(login) }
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
		Render:     render,
		Recorded:   func(ctx context.Context, n int) (github.Issue, error) { return gh.Issue(ctx, n) },
		OpenPRs:    func(context.Context) (map[int]*github.PR, error) { return nil, nil },
		Display:    publisher.Record,
		Wake:       func(int) {},
		ChildLimit: func() int { return 0 },
		LinkWrites: new(atomic.Uint64),
	})
	h := &movedCloser{t: t, repo: repo, g: g, gh: gh, store: st}
	h.closer = &obsolete.Closer{
		GitHub:       gh,
		Store:        st,
		Filer:        filer,
		PullRequests: &triagepr.Guard{GitHub: gh, Git: repo.WS, Publisher: publisher},
		Publisher:    publisher,
		Repo:         func() string { return gh.Repo },
		Render:       render,
	}
	g.Add(github.Issue{Number: 30, Body: closureDestination})
	return h
}

// noRepository is for filing from a home issue only.
type noRepository struct{}

func (noRepository) Filed() (map[string]int, error) { return nil, errors.New("no repository batches") }
func (noRepository) Bind(map[string]int) error      { return errors.New("no repository batches") }

// assessed records triage's decision to close and the assessment agreeing,
// made about the issue and pull request as they are.
func (h *movedCloser) assessed(withPR bool) {
	h.t.Helper()
	i := h.g.State().View(7)
	i.Parent = h.gh.ParentOf(i)
	target := &ledger.TriageTarget{SourceScope: issue.ClosureScope(i)}
	if withPR {
		target.Head = controltest.ApprovedPR(h.t, h.repo, h.store, h.g, func(dir string) {
			if err := os.WriteFile(filepath.Join(dir, "old-pr.txt"), []byte("old\n"), 0o644); err != nil {
				h.t.Fatal(err)
			}
		})
		target.PR = 70
	}
	h.decision = decidetest.TriageRow(ledger.Triage{Action: ledger.TriageClose}, decidetest.WithStarted(decidetest.PlanStarted), func(a *ledger.Attempt) { a.TriageTarget = target })
	h.assessment = ledger.Attempt{Role: config.RoleDesigner, Outcome: issue.ClosureClose, Detail: "The shared queue superseded this issue."}
	key := issue.KeyMarker(issue.KindClosure, ledger.TimeKey(h.decision.Started))
	controltest.Edit(h.t, h.store, 7, func(d *issue.Document) {
		d.Ledger.Attempts = []ledger.Attempt{h.decision, h.assessment}
		issue.AddRecord(&d.ClosureAssessments, moveQueueRequirements(), 7, key, "**Closure assessment.**")
	})
}

func (h *movedCloser) close() error {
	h.t.Helper()
	st := h.g.State()
	o := issue.Snapshot{Issue: st.View(7), PR: st.PR, Ledger: controltest.Load(h.t, h.store, 7).Ledger}
	o.Issue.Parent = h.gh.ParentOf(o.Issue)
	if st.PR != nil && st.PR.State == "open" {
		pr, err := h.gh.PR(h.t.Context(), st.PR.Number)
		if err != nil {
			h.t.Fatal(err)
		}
		o.PR, o.BranchHead = pr, pr.Head.SHA
	} else {
		o.PR = nil
	}
	return h.closer.Close(h.t.Context(), o, &h.decision, &h.assessment)
}

func (h *movedCloser) branchExists() bool {
	return h.repo.Run(h.repo.Origin, "for-each-ref", "refs/heads/"+issue.BranchName(7)) != ""
}

// Each failure loses the response to a real write. A repeat must leave one
// transfer and one close, with the remaining work still gating the dependant.
func TestClosureRecoversAfterEachTransferWrite(t *testing.T) {
	for _, failure := range []string{
		"PATCH issues/30",
		"POST issues",
		"POST issues/40/dependencies/blocked_by",
		"PATCH pulls/70",
		"close issues/7",
	} {
		t.Run(failure, func(t *testing.T) {
			h := newMovedCloser(t)
			h.g.Add(github.Issue{Number: 8, Title: "Open prerequisite"})
			h.g.Add(github.Issue{Number: 40, Title: "Waits on reports"})
			controltest.AddEpic(h.g, 20)
			h.g.Edit(func(st *githubtest.State) {
				st.Parent = 20
				st.Update(20, func(i *github.Issue) { i.Labels = []github.Label{{Name: issue.LabelEpic}} })
				st.Edges = map[int][]int{7: {8}, 40: {7}}
				st.SubIssues = map[int][]github.Issue{20: {st.Issue}}
			})
			h.assessed(true)
			h.g.Edit(func(st *githubtest.State) { st.FailOn, st.Lost = failure, true })
			if err := h.close(); err == nil {
				t.Fatal("the close did not observe the lost response")
			}
			if failure != "close issues/7" && h.g.State().Issue.State != "open" {
				t.Fatal("the source closed before the transfer was confirmed")
			}

			if h.g.State().Issue.State == "open" {
				if err := h.close(); err != nil {
					t.Fatal(err)
				}
			}

			st := h.g.State()
			if len(h.g.Created()) != 1 {
				t.Fatalf("refiled a draft: %v", st.Writes)
			}
			if i, _ := st.Find(30); i.Body != closureIntegrated || h.g.WriteCount("PATCH issues/30") != 1 {
				t.Fatalf("destination did not contain one integrated body: %s", i.Body)
			}
			if !slices.Equal(st.Edges[30], []int{8}) || !slices.Equal(st.Edges[100], []int{8}) ||
				!slices.Equal(st.Edges[40], []int{7, 30, 100}) || st.Parents[100] != 20 {
				t.Fatalf("lost a prerequisite, dependant or parent: edges %v, parents %v", st.Edges, st.Parents)
			}
			if st.Issue.State != "closed" || st.Issue.StateReason != "not_planned" ||
				st.PR.State != "closed" || h.g.WriteCount("PATCH pulls/70") != 1 || h.branchExists() ||
				len(h.g.CommentsOn(7, issue.MarkerPrefix(issue.KindClosing))) != 1 ||
				st.Writes[len(st.Writes)-1] != "PATCH issues/7" {
				t.Fatalf("closure did not settle once as the final write: issue %+v, writes %v", st.Issue, st.Writes)
			}
		})
	}
}

// Rejects closing on a destination or pull request that changed after the
// assessment.
func TestClosureRefusesChangedTarget(t *testing.T) {
	for _, name := range []string{"edited body", "changed head", "stacked PR"} {
		t.Run(name, func(t *testing.T) {
			h := newMovedCloser(t)
			h.assessed(true)
			expected := closureDestination
			switch name {
			case "edited body":
				expected += "\nKeep the history visible."
				h.g.Edit(func(st *githubtest.State) { st.Update(30, func(i *github.Issue) { i.Body = expected }) })
			case "changed head":
				h.repo.Commit(issue.BranchName(7), map[string]string{"unrelated.txt": "new head"}, "Change head")
				h.repo.Run(h.repo.Origin, "checkout", "-q", "main")
			case "stacked PR":
				h.g.Edit(func(st *githubtest.State) {
					p := github.PR{Number: 71, State: "open"}
					p.Base.Ref = issue.BranchName(7)
					st.OtherPRs = []github.PR{p}
				})
			}

			err := h.close()

			if _, ok := errors.AsType[filing.Refusal](err); !ok {
				t.Fatalf("Close = %v, want a refusal", err)
			}
			st := h.g.State()
			if i, _ := st.Find(30); i.Body != expected || st.Issue.State != "open" || st.PR.State != "open" || !h.branchExists() ||
				len(h.g.Created()) != 0 || len(h.g.CommentsOn(7, issue.MarkerPrefix(issue.KindClosing))) != 0 {
				t.Errorf("refusal did not preserve the issue, destination and PR: %v", st.Writes)
			}
		})
	}
}

// A destination may already wait on the source. That endpoint needs no
// self-edge, but a genuine cycle and an unseen link must keep the source open.
func TestClosureVerifiesDependencyTransfer(t *testing.T) {
	for _, name := range []string{"self edge", "cycle", "unseen link"} {
		t.Run(name, func(t *testing.T) {
			h := newMovedCloser(t)
			h.g.Add(github.Issue{Number: 40, Title: "Downstream"})
			h.g.Edit(func(st *githubtest.State) {
				st.Edges = map[int][]int{40: {7}}
				switch name {
				case "self edge":
					st.Edges[30] = []int{7}
				case "cycle":
					st.Edges[30] = []int{40}
				case "unseen link":
					st.HideEdges = 40
				}
			})
			h.assessed(false)

			err := h.close()

			st := h.g.State()
			switch name {
			case "self edge":
				if err != nil || st.Issue.State != "closed" || slices.Contains(st.Edges[30], 30) {
					t.Fatalf("closure did not omit the self-edge: %v, %v", err, st.Edges)
				}
			case "cycle":
				if _, ok := errors.AsType[filing.Refusal](err); !ok || !strings.Contains(err.Error(), "cycle") || st.Issue.State != "open" {
					t.Fatalf("a dependency cycle did not hold the source: %v, %v", err, st.Edges)
				}
			case "unseen link":
				if err == nil || st.Issue.State != "open" {
					t.Fatalf("an acknowledged but unseen dependency released the source: %v", err)
				}
			}
		})
	}
}
