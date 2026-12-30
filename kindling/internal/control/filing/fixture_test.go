package filing_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

const note = "_Opened by a test._"

// postPrerequisite is the write that links a blocker to issue 7.
const postPrerequisite = "POST issues/7/dependencies/blocked_by"

// fixture files from issue 7 through a Filer over a real store and a fake
// GitHub. The issues kindling and the accounts a and b author are admitted.
type fixture struct {
	t     *testing.T
	file  string // the fake GitHub's state
	dir   string // the store's
	cfg   *config.Config
	gh    *github.Client
	store *store.Store
	filer *filing.Filer
	logs  logSink
	self  string // the account kindling acts as

	childLimit int          // set by fillEpic
	woken      map[int]bool // the issues the Filer queued
}

// logSink takes the records at level and above that the Filer logs.
type logSink struct {
	out   io.Writer
	level slog.LevelVar
}

func (s *logSink) Write(p []byte) (int, error) { return s.out.Write(p) }

func (s *logSink) capture(w io.Writer, level slog.Level) {
	s.out = w
	s.level.Set(level)
}

func newFiling(t *testing.T, labels ...string) *fixture {
	t.Helper()
	t.Parallel()
	dir := t.TempDir()
	f := &fixture{t: t, file: filepath.Join(dir, "state.json"), dir: filepath.Join(dir, "store"), logs: logSink{out: io.Discard}, self: "me", woken: map[int]bool{}}
	i := github.Issue{Number: 7, ID: 7000, State: "open", User: github.User{Login: "me"}}
	for _, l := range labels {
		i.Labels = append(i.Labels, github.Label{Name: l})
	}
	(&githubtest.State{Issue: i, Comments: map[int][]github.Comment{}}).Save(f.file)

	f.cfg = &config.Config{
		Repo: "o/r", StateDir: f.dir,
		Limits: config.Limits{FiledDrafts: 20},
		Issues: config.Issues{Labels: []string{"kindling"}, DesignLabel: "kind/design", SpikeLabel: "kind/spike"},
	}
	log := slog.New(slog.NewTextHandler(&f.logs, &slog.HandlerOptions{Level: &f.logs.level}))
	gh, err := github.New("o/r", githubtest.App(t), githubtest.GitHub{File: f.file}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	f.gh = gh
	if err := os.Mkdir(f.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f.store = store.New(f.dir)
	if _, _, err := f.store.Create("o/r"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.store.Close() })
	f.construct(log)
	return f
}

func (f *fixture) construct(log *slog.Logger) {
	f.filer = filing.New(filing.Deps{
		Config: func() *config.Config { return f.cfg }, Log: log, GitHub: f.gh, Repo: func() string { return f.gh.Repo },
		Store: f.store, Repository: noRepository{},
		Self: func() string { return f.self }, Trusts: f.trusts,
		Selects: func(i github.Issue) bool { return f.trusts(i.User.Login) },
		Render: func(login, text string) (string, bool) {
			if !f.trusts(login) {
				return "", false
			}
			return issue.StripMarkers(text), true
		},
		Recorded: func(ctx context.Context, n int) (github.Issue, error) {
			i, err := f.gh.Issue(ctx, n)
			if github.IsNotFound(err) {
				return github.Issue{}, nil
			}
			return i, err
		},
		OpenPRs:    f.openPRs,
		Display:    func(_ context.Context, n int, edit func(*issue.Document)) error { return f.store.Edit(n, edit) },
		Wake:       func(n int) { f.woken[n] = true },
		ChildLimit: func() int { return f.childLimit },
		LinkWrites: new(atomic.Uint64),
	})
}

func (f *fixture) trusts(login string) bool {
	return login == f.self || login == "a" || login == "b"
}

// openPRs returns the open delivery pull request of each issue.
func (f *fixture) openPRs(ctx context.Context) (map[int]*github.PR, error) {
	prs, err := f.gh.OpenPRs(ctx)
	byIssue := map[int]*github.PR{}
	for _, pr := range prs {
		if n, ok := issue.PRIssue(pr, f.gh.Repo); ok {
			byIssue[n] = &pr
		}
	}
	return byIssue, err
}

// noRepository is for tests that file from a home issue only.
type noRepository struct{}

func (noRepository) Filed() (map[string]int, error) { return nil, errors.New("no repository batches") }
func (noRepository) Bind(map[string]int) error      { return errors.New("no repository batches") }

// reopenStore stands in for a new process over the same store.
func (f *fixture) reopenStore() {
	f.t.Helper()
	if err := f.store.Close(); err != nil {
		f.t.Fatal(err)
	}
	f.store = store.New(f.dir)
	if _, _, err := f.store.Create("o/r"); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.store.Open("o/r"); err != nil {
		f.t.Fatal(err)
	}
	f.construct(slog.New(slog.NewTextHandler(&f.logs, &slog.HandlerOptions{Level: &f.logs.level})))
}

func (f *fixture) state() *githubtest.State { return githubtest.LoadState(f.file) }

func (f *fixture) edit(change func(*githubtest.State)) {
	st := f.state()
	change(st)
	st.Save(f.file)
}

func (f *fixture) add(i github.Issue) {
	f.t.Helper()
	f.edit(func(st *githubtest.State) { st.Add(i) })
}

func (f *fixture) addEpic(n int) {
	f.add(github.Issue{Number: n, Title: fmt.Sprintf("Epic %d about unrelated things", n), Body: "Group of work number " + strconv.Itoa(n), Type: &github.IssueType{Name: issue.TypeEpic}})
}

// fileDrafts files drafts from issue 7.
func (f *fixture) fileDrafts(drafts ...issue.Draft) ([]filing.Standing, error) {
	return f.filer.File(context.Background(), 7, 7, note, drafts)
}

func (f *fixture) mustFile(drafts ...issue.Draft) []filing.Standing {
	f.t.Helper()
	got, err := f.fileDrafts(drafts...)
	if err != nil {
		f.t.Fatal(err)
	}
	return got
}

// created returns the issues a test opened, by number.
func (f *fixture) created() []github.Issue {
	var found []github.Issue
	for _, i := range f.state().All() {
		if i.Number >= 100 {
			found = append(found, i)
		}
	}
	return found
}

func (f *fixture) issue(n int) github.Issue { return f.state().View(n) }

func (f *fixture) parentOf(n int) int { return f.gh.ParentOf(f.state().View(n)) }

func (f *fixture) writes(route string) int {
	n := 0
	for _, w := range f.state().Writes {
		if w == route {
			n++
		}
	}
	return n
}

// commentsOn returns the comments on issue n that hold text.
func (f *fixture) commentsOn(n int, text string) []string {
	var found []string
	for _, c := range f.state().Comments[n] {
		if strings.Contains(c.Body, text) {
			found = append(found, c.Body)
		}
	}
	return found
}

func isRefusal(err error) bool {
	_, ok := errors.AsType[filing.Refusal](err)
	return ok
}
