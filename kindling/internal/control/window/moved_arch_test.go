package window

import (
	"context"
	"database/sql"
	"log/slog"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/publish"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
	"github.com/katl-dev/orchestrator/roles"
)

// filedFixture is a judged window review that files through the real filer and
// keeps its document in a store.
type filedFixture struct {
	*fixture
	records *store.Store
	real    *filing.Filer
	row     store.SpreadRow[Document]
}

func newFiledFixture(t *testing.T, h *scripted) *filedFixture {
	t.Helper()
	f := &filedFixture{fixture: judged(t, h), records: controltest.OpenStore(t, t.TempDir())}
	f.configure(func(c *config.Config) {
		c.Limits.FiledDrafts = 20
		c.Issues = config.Issues{Labels: []string{"kindling"}}
	})
	f.row = store.Spread(f.records, NewDocument)
	log := slog.New(slog.DiscardHandler)
	trusts := func(string) bool { return true }
	publisher := &publish.Publisher{Store: f.records, GitHub: f.gh, Log: log, Trusts: trusts}
	f.real = filing.New(filing.Deps{
		Config:     func() *config.Config { return f.cfg },
		Log:        log,
		GitHub:     f.gh,
		Repo:       func() string { return f.gh.Repo },
		Store:      f.records,
		Repository: Repository{Store: f.row},
		Self:       func() string { return "me" },
		Trusts:     trusts,
		Selects:    func(github.Issue) bool { return false },
		Render:     func(_, text string) (string, bool) { return text, true },
		Recorded:   f.gh.Issue,
		Display:    publisher.Record,
		Wake:       func(int) {},
		ChildLimit: func() int { return 0 },
		LinkWrites: new(atomic.Uint64),
	})
	return f
}

func (f *filedFixture) controller() *Controller {
	return New(Deps{
		Config:  func() *config.Config { return f.cfg },
		Base:    func() string { return "main" },
		Branch:  func() string { return "main" },
		Repo:    "o/r",
		Log:     slog.New(slog.DiscardHandler),
		Mirror:  f.mirror,
		Store:   f.row,
		Records: f.records,
		Tracker: f.gh,
		Trusts:  func(string) bool { return true },
		Filing:  f.real,
		Borrow: func() (jobs.Context, func(string) func(), func()) {
			return f.agent, func(string) func() { return func() {} }, func() {}
		},
	})
}

func (f *filedFixture) doc() Document {
	f.t.Helper()
	doc, err := f.row.Load()
	if err != nil {
		f.t.Fatal(err)
	}
	return doc
}

func (f *filedFixture) pass() {
	f.t.Helper()
	if err := f.controller().Reconcile(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *filedFixture) tracker() githubtest.GitHub {
	return githubtest.GitHub{File: f.state, Origin: f.repo.Origin}
}

// Reject replaying either a validated result or the create after its response
// is lost, including across an actual store reopen.
func TestWindowRecoveryLostCreate(t *testing.T) {
	h := &scripted{}
	f := newFiledFixture(t, h)
	for i := range 2 {
		f.step("unclassified", i)
	}
	for i := range 2 {
		f.step("a.go", i)
	}
	if err := f.controller().Reserve(t.Context()); err != nil {
		t.Fatal(err)
	}
	p := f.doc().Pending
	if p == nil || len(p.Selected) != 1 {
		t.Fatalf("pending: %+v", p)
	}
	h.results = []string{mustJSON(t, windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{windowAnswer(hotKey("a.go"), "issue")}})}
	f.edit(func(st *githubtest.State) { st.FailAt, st.Lost = 1, true })
	if err := f.controller().Reconcile(context.Background()); err == nil {
		t.Fatal("expected lost create response")
	}
	if p := f.doc().Pending; p == nil || !p.Validated {
		t.Fatalf("no validated checkpoint: %+v", p)
	}
	controltest.RestartStore(t, f.records, "o/r", slog.New(slog.DiscardHandler))
	f.pass()
	doc := f.doc()
	if len(h.Turns) != 1 || len(f.tracker().Created()) != 1 || doc.Pending != nil || doc.Dispositions[ID(hotKey("a.go"))].Issue == 0 {
		t.Fatalf("recovery: calls %d, issues %d, doc %+v", len(h.Turns), len(f.tracker().Created()), doc)
	}
	f.step("a.go", 5)
	f.pass()
	if len(h.Turns) != 1 {
		t.Fatal("covered key rejudged")
	}
	dsn := url.URL{Scheme: "file", Path: f.records.Path(), RawQuery: "mode=rw"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var zero int
	if err := db.QueryRow("SELECT count(*) FROM issues WHERE number <= 0").Scan(&zero); err != nil || zero != 0 {
		t.Fatalf("repository persisted as issue: %d, %v", zero, err)
	}
}

// A repository-source intake match is checkpointed before its duplicate
// comment. Losing the comment response cannot create a second issue.
func TestWindowIntakeMatchRecovery(t *testing.T) {
	f := newFiledFixture(t, &scripted{})
	d := issue.Draft{Key: "spread-correction", Kind: issue.DraftTask, Title: "Centralize shared resolver selection", Body: "The resolver choice belongs at the shared boundary.\n\n**Done when:** Both callers use the same shared resolver."}
	f.add(github.Issue{Number: 90, Title: d.Title, Body: d.Body})
	f.edit(func(st *githubtest.State) { st.FailAt, st.Lost = 1, true })
	ctx := context.Background()
	const note = "_Filed by kindling from a default-branch spread review._"
	if _, err := f.real.File(ctx, 0, 0, note, []issue.Draft{d}); err == nil {
		t.Fatal("expected loss of duplicate comment response")
	}
	controltest.RestartStore(t, f.records, "o/r", slog.New(slog.DiscardHandler))
	stood, err := f.real.File(ctx, 0, 0, note, []issue.Draft{d})
	if err != nil || len(stood) != 1 || stood[0].Issue.Number != 90 || len(f.tracker().Created()) != 0 {
		t.Fatalf("recovered intake match = %+v, error %v, created %d", stood, err, len(f.tracker().Created()))
	}
	if len(f.tracker().CommentsOn(90, "repository review draft")) != 1 || f.doc().Filed[d.Key] != 90 {
		t.Fatal("duplicate display or binding was lost")
	}
}

// A malformed judgment is repaired once. A filing cap records the valid
// answer as unfiled and spends its level, without restarting the review.
func TestWindowRepairAndFilingCap(t *testing.T) {
	h := &scripted{}
	f := newFiledFixture(t, h)
	f.configure(func(c *config.Config) {
		c.Limits.FiledDrafts = 0
		c.Limits.AttemptTimeout = config.Duration{Duration: time.Minute}
	})
	for i := range 4 {
		f.step("a.go", i)
	}
	h.results = []string{
		mustJSON(t, windowResult{Status: "done"}),
		mustJSON(t, windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{windowAnswer(hotKey("a.go"), "issue")}}),
	}
	f.pass()
	doc := f.doc()
	summary := doc.Summaries[doc.Cursor]
	if len(h.Turns) != 2 || h.Turns[1].Session != "s1" || len(summary.Unfiled) != 1 || len(f.tracker().Created()) != 0 {
		t.Fatalf("repair or refusal: specs %d, summary %+v, created %d", len(h.Turns), summary, len(f.tracker().Created()))
	}
	f.step("a.go", 5)
	f.pass()
	if len(h.Turns) != 2 || doc.Dispositions[ID(hotKey("a.go"))].Issue != 0 {
		t.Fatal("unfiled answer became coverage or retried immediately")
	}
}
