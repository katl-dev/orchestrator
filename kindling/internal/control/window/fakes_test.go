package window

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

func TestMain(m *testing.M) {
	if err := gitwstest.IsolateGit(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// fixture is a window review over a real repository, with no tracker, filing or
// agent behind it.
type fixture struct {
	t       *testing.T
	repo    *gitwstest.Repo
	cfg     *config.Config
	store   *memory
	state   string // the fake tracker's state file
	gh      *github.Client
	records *store.Store
	filing  *fakeFiler
	agent   *scripted
	mirror  originMirror
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	repo := gitwstest.NewRepo(t)
	cfg := &config.Config{
		Architecture: config.Architecture{Docs: []string{"**/*.go"}},
		Spread:       spread.Defaults(),
		Roles:        map[string]config.RoleSpec{config.RoleArchitecture: {Profiles: []string{"two/c/low"}}},
	}
	cfg.Spread.DocsP90 = cfg.Spread.CodeP90
	cfg.Spread.Window, cfg.Spread.Stride = 4, 1
	cfg.Spread.HotPercent = 50
	cfg.Spread.TogetherCount, cfg.Spread.TestCount = 4, 4
	state := filepath.Join(t.TempDir(), "state.json")
	(&githubtest.State{Issue: github.Issue{Number: 1, State: "closed"}, Comments: map[int][]github.Comment{}}).Save(state)
	gh, err := github.New("o/r", githubtest.App(t), githubtest.GitHub{File: state, Origin: repo.Origin}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	records := store.New(t.TempDir())
	if _, _, err := records.Create("o/r"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = records.Close() })
	return &fixture{t: t, repo: repo, cfg: cfg, store: &memory{}, state: state, gh: gh, records: records, filing: &fakeFiler{}, mirror: originMirror{repo.Origin}}
}

func (f *fixture) configure(edit func(*config.Config)) { edit(f.cfg) }

func (f *fixture) controller() *Controller {
	return New(Deps{
		Config:  func() *config.Config { return f.cfg },
		Base:    func() string { return "main" },
		Branch:  func() string { return "main" },
		Repo:    "o/r",
		Log:     slog.New(slog.DiscardHandler),
		Mirror:  f.mirror,
		Store:   f.store,
		Records: f.records,
		Tracker: f.gh,
		Trusts:  func(string) bool { return true },
		Filing:  f.filing,
		Borrow: func() (jobs.Context, func(string) func(), func()) {
			var c jobs.Context
			if f.agent != nil {
				c = f.agent
			}
			return c, func(string) func() { return func() {} }, func() {}
		},
	})
}

func (f *fixture) step(path string, i int) string {
	return f.repo.Commit("main", map[string]string{path: fmt.Sprintf("var a = %d\n", i)}, "window change")
}

func (f *fixture) doc() Document {
	f.t.Helper()
	doc, err := f.store.Load()
	if err != nil {
		f.t.Fatal(err)
	}
	return doc
}

func (f *fixture) reserve() {
	f.t.Helper()
	if err := f.controller().Reserve(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

// pass reconciles. Only a judged fixture can serve a pass that launches an agent.
func (f *fixture) pass() {
	f.t.Helper()
	if err := f.controller().Reconcile(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// memory stores the document as JSON, so that nothing is shared with a caller.
type memory struct{ data []byte }

func (m *memory) Load() (Document, error) {
	if m.data == nil {
		return Document{}, nil
	}
	doc := NewDocument()
	err := json.Unmarshal(m.data, &doc)
	return doc, err
}

func (m *memory) Edit(edit func(*Document)) error {
	doc, err := m.Load()
	if err != nil {
		return err
	}
	edit(&doc)
	m.data, err = json.Marshal(doc)
	return err
}

// originMirror reads the origin itself, so a commit needs no fetch.
type originMirror struct{ dir string }

func (originMirror) Sync(context.Context) error { return nil }

func (m originMirror) Mirror() string { return m.dir }

func (originMirror) GitOutput(ctx context.Context, dir, _ string, _ []byte, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).Output()
}

func (f *fixture) edit(change func(*githubtest.State)) {
	st := githubtest.LoadState(f.state)
	change(st)
	st.Save(f.state)
}

func (f *fixture) add(i github.Issue) { f.edit(func(st *githubtest.State) { st.Add(i) }) }

// fileHot answers the pending review with a correction for path and files it,
// without the agent turn that would produce the answer. It returns the issue
// filed, which is open in the tracker.
func (f *fixture) fileHot(path string) int {
	f.t.Helper()
	const number = 80
	r := f.controller()
	_, evidence, err := r.brief(f.t.Context(), f.doc())
	if err != nil {
		f.t.Fatal(err)
	}
	review := f.doc().Pending
	review.Evidence = evidence
	answers := []roles.SpreadAnswer{windowAnswer(hotKey(path), "issue")}
	_, drafts, problems := validateWindow(review, json.RawMessage(mustJSON(f.t, windowResult{Status: "done", SpreadAnswers: answers})))
	if len(problems) != 0 {
		f.t.Fatal(problems)
	}
	if err := f.store.Edit(func(d *Document) { d.Pending.Evidence = evidence }); err != nil {
		f.t.Fatal(err)
	}
	if err := r.checkpoint(ledger.Attempt{Role: config.RoleArchitecture, Outcome: ledger.OutcomeStructured}, answers, drafts); err != nil {
		f.t.Fatal(err)
	}
	f.filing.number = number
	f.add(github.Issue{Number: number, State: "open"})
	f.pass()
	return number
}

type fakeFiler struct {
	open    github.Issue
	problem string
	drafts  int // drafts handed to File
	number  int // the issue File reports as standing for each draft
}

func (f *fakeFiler) File(_ context.Context, _, _ int, _ string, drafts []issue.Draft, _ ...filing.Hooks) ([]filing.Standing, error) {
	f.drafts += len(drafts)
	stood := make([]filing.Standing, len(drafts))
	for i := range stood {
		stood[i].Issue.Number = f.number
	}
	return stood, nil
}

func (f *fakeFiler) OpenIssue(context.Context, int) (github.Issue, string, error) {
	return f.open, f.problem, nil
}

// windowAnswer is an answer about one candidate, with a correction when it asks
// for an issue.
func windowAnswer(key spread.Key, decision string) roles.SpreadAnswer {
	a := roles.SpreadAnswer{
		Candidates: []roles.SpreadCitation{{Candidate: ID(key), Evidence: []string{"1", "2"}}},
		Decision:   decision,
		Reason:     "The callers all share the same resolver choice.",
		Obligation: "Resolve the repository name",
		NextEdit:   "Change which resolver all callers use.",
		Cost:       "One shared resolver removes edits to every caller.",
	}
	if decision == "issue" {
		a.Correction = &roles.SpreadCorrection{Title: "Centralize the resolver", Kind: "task", Change: "Move the resolver selection to its callers' shared boundary.", Acceptance: "Both affected callers use the same resolver.", Planning: "plan"}
	}
	return a
}

func hotKey(path string) spread.Key { return spread.Key{Measure: spread.Hot, Path: path} }
