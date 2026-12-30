package window

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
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
	history gitHistory
	filing  *fakeFiler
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
	return &fixture{t: t, repo: repo, cfg: cfg, store: &memory{}, history: gitHistory{repo.Origin}, filing: &fakeFiler{}}
}

func (f *fixture) configure(edit func(*config.Config)) { edit(f.cfg) }

func (f *fixture) controller() *Controller {
	return New(Deps{
		Config: func() *config.Config { return f.cfg }, Base: func() string { return "main" },
		Log: slog.New(slog.DiscardHandler), Mirror: noMirror{}, Store: f.store, History: f.history,
		Corrections: noCorrections{}, Tracker: noIssues{}, Trusts: func(string) bool { return true }, Filing: f.filing,
		Borrow: func() (jobs.Context, func(string) func(), func()) {
			return nil, func(string) func() { return func() {} }, func() {}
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

// pass reconciles. The fixture lends no jobs.Context, so it only serves passes
// that launch no agent.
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

type gitHistory struct{ dir string }

func (h gitHistory) HistoryGit(ctx context.Context) func(...string) ([]byte, error) {
	return func(args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "git", append([]string{"-C", h.dir}, args...)...).Output()
	}
}

func (h gitHistory) MeasurePinnedHistory(ctx context.Context, end string, settings spread.Settings, paths config.Architecture) (spread.Window, error) {
	changes, err := spread.ReadWindow(h.HistoryGit(ctx), end, settings.Window, paths.Classify)
	if err != nil {
		return spread.Window{}, err
	}
	return spread.MeasureWindow(changes, settings)
}

type noMirror struct{}

func (noMirror) Sync(context.Context) error { return nil }

type noCorrections struct{}

func (noCorrections) ScanCorrections(context.Context, *Document, []string, string, spread.Settings, config.Architecture) error {
	return nil
}

type noIssues struct{}

func (noIssues) Items(context.Context, time.Time) ([]github.Issue, error) { return nil, nil }

type fakeFiler struct {
	open    github.Issue
	problem string
	drafts  int // drafts handed to File
}

func (f *fakeFiler) File(_ context.Context, _, _ int, _ string, drafts []issue.Draft, _ ...filing.Hooks) ([]filing.Standing, error) {
	f.drafts += len(drafts)
	return make([]filing.Standing, len(drafts)), nil
}

func (f *fakeFiler) OpenIssue(context.Context, int) (github.Issue, string, error) {
	return f.open, f.problem, nil
}

// windowAnswer is an answer about one candidate, with a correction when it asks
// for an issue.
func windowAnswer(key spread.Key, decision string) roles.SpreadAnswer {
	a := roles.SpreadAnswer{
		Candidates: []roles.SpreadCitation{{Candidate: ID(key), Evidence: []string{"1", "2"}}},
		Decision:   decision, Reason: "The callers all share the same resolver choice.",
		Obligation: "Resolve the repository name", NextEdit: "Change which resolver all callers use.",
		Cost: "One shared resolver removes edits to every caller.",
	}
	if decision == "issue" {
		a.Correction = &roles.SpreadCorrection{Title: "Centralize the resolver", Kind: "task", Change: "Move the resolver selection to its callers' shared boundary.", Acceptance: "Both affected callers use the same resolver.", Planning: "plan"}
	}
	return a
}

func hotKey(path string) spread.Key { return spread.Key{Measure: spread.Hot, Path: path} }
