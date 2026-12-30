package intake

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// fixture is intake over the fake tracker and a real store. Kindling acts as
// "me", trusts "a", admits issues by trusted authors that are not labelled
// kindling/skip, and selects by the label "kindling". It publishes no displays.
type fixture struct {
	t      *testing.T
	file   string
	dir    string
	store  *store.Store
	logs   io.Writer
	intake *Intake
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	t.Parallel()
	dir := t.TempDir()
	f := &fixture{t: t, dir: dir, file: filepath.Join(dir, "state.json"), logs: io.Discard}
	(&githubtest.State{ListGraph: true, Comments: map[int][]github.Comment{}}).Save(f.file)
	f.open()
	return f
}

// open builds intake over the store on disk, closing the one already open.
func (f *fixture) open() {
	f.t.Helper()
	if f.store != nil {
		if err := f.store.Close(); err != nil {
			f.t.Fatal(err)
		}
	}
	st := store.New(f.dir)
	if _, _, err := st.Create("o/r"); err != nil {
		f.t.Fatal(err)
	}
	if _, err := st.Open("o/r"); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = st.Close() })
	f.store = st

	log := slog.New(slog.NewTextHandler(logWriter{f}, nil))
	gh, err := github.New("o/r", githubtest.App(f.t), githubtest.GitHub{File: f.file}, log)
	if err != nil {
		f.t.Fatal(err)
	}
	cfg := &config.Config{Repo: "o/r", Issues: config.Issues{Labels: []string{"kindling"}, DesignLabel: "kind/design", SpikeLabel: "kind/spike"}}
	trusts := func(login string) bool { return login == "me" || login == "a" }
	config := func() *config.Config { return cfg }
	f.intake = New(Deps{
		Config: config, Log: log, GitHub: gh, Store: st,
		Corpus: filing.New(filing.Deps{Config: config, Log: log, Trusts: trusts}),
		Self:   func() string { return "me" }, Trusts: trusts,
		Selects: func(i github.Issue) bool { return trusts(i.User.Login) && !i.HasLabel("kindling/skip") },
	})
}

type logWriter struct{ f *fixture }

func (w logWriter) Write(p []byte) (int, error) { return w.f.logs.Write(p) }

// log copies later log records to w.
func (f *fixture) log(w io.Writer) { f.logs = w }

func (f *fixture) reopenStore() { f.open() }

func (f *fixture) state() *githubtest.State { return githubtest.LoadState(f.file) }

func (f *fixture) edit(change func(*githubtest.State)) {
	st := f.state()
	change(st)
	st.Save(f.file)
}

func (f *fixture) add(i github.Issue) {
	f.edit(func(st *githubtest.State) { st.Add(i) })
}

// other adds i as a sub-issue of parent.
func (f *fixture) other(i github.Issue, parent int) {
	f.edit(func(st *githubtest.State) {
		if st.Others == nil {
			st.Others = map[int]githubtest.OtherIssue{}
		}
		st.Others[i.Number] = githubtest.OtherIssue{Issue: i, Parent: parent}
	})
}

func (f *fixture) writes(substr string) int {
	return len(slices.DeleteFunc(f.state().Writes, func(w string) bool { return !strings.Contains(w, substr) }))
}

func (f *fixture) issue(n int) github.Issue {
	f.t.Helper()
	i, ok := f.state().Find(n)
	if !ok {
		f.t.Fatalf("no issue #%d", n)
	}
	return i
}

func (f *fixture) keepEpics(withPR map[int]bool) []Report {
	f.t.Helper()
	_, reports, err := f.intake.KeepEpics(f.t.Context(), withPR)
	if err != nil {
		f.t.Fatal(err)
	}
	return reports
}

// record stands in for the caller's publication: it keeps what intake records
// and publishes none of it.
func (f *fixture) record() {
	f.intake.d.Record = func(_ context.Context, n int, edit func(*issue.Document)) error { return f.store.Edit(n, edit) }
	f.intake.d.Publish = func(context.Context, int) error { return nil }
}

// recorded reports whether issue n has a record holding text.
func (f *fixture) recorded(n int, text string) bool {
	f.t.Helper()
	doc, err := f.store.Load(n)
	if err != nil {
		f.t.Fatal(err)
	}
	b, err := json.Marshal(doc)
	if err != nil {
		f.t.Fatal(err)
	}
	return strings.Contains(string(b), text)
}

// selected reports whether intake has admitted the open issue n to selection.
func (f *fixture) selected(n int) bool {
	i := f.issue(n)
	return i.State == "open" && i.HasLabel("kindling") && !i.HasLabel("kindling/skip")
}
