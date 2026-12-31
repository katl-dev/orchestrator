package filing

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/internal/githubtest"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
)

const (
	testRepo = "o/r"
	source   = 90
	home     = 7
	epic     = 9
	appID    = githubtest.AppID
)

type (
	fakeGitHub  = githubtest.Server
	testIssue   = githubtest.TestIssue
	postedIssue = githubtest.PostedIssue
	testComment = githubtest.TestComment
)

type testAdmitter struct{}

func (testAdmitter) IssueAdmitted(_ context.Context, issue github.Issue, _ string) (bool, error) {
	return issue.Author.ID == 1 || issue.Author.ID == appID, nil
}

type fixture struct {
	t           *testing.T
	api         *fakeGitHub
	client      *github.Client
	cache       *github.Cache
	store       *controlplane.Store
	filer       *Filer
	path        string
	now         time.Time
	userFacing  bool
	targetExtra string
}

func setup(t *testing.T, cap int) *fixture {
	t.Helper()
	api, client := githubtest.New(t)
	api.Parents[home] = github.IssueRef{Number: epic, Repository: testRepo}
	api.Issues = []testIssue{{PostedIssue: postedIssue{Number: epic}, State: "OPEN", IssueType: issues.EpicType}}
	f := &fixture{
		t:      t,
		api:    api,
		client: client,
		path:   filepath.Join(t.TempDir(), "state.db"),
		now:    time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC),
	}
	f.cache = github.NewCache(client, nil, nil)
	if _, err := controlplane.Init(t.Context(), f.path, testRepo, false); err != nil {
		t.Fatal(err)
	}
	f.reopen(cap)
	t.Cleanup(func() { _ = f.store.Close() })
	return f
}

const filingTargetConfig = `
[commands]
check = ["test"]
timeout = "1m"
[priority]
field = "Priority"
options = ["p0", "p1"]
pull_request_labels = ["prio-0", "prio-1"]
[labels]
task = ["task"]
design = ["design"]
spike = ["spike"]
epic = ["kind/epic", "legacy-epic"]
bug = ["bug"]
area_prefix = "area/"
[intake]
required_section = "Done when"
`

func (f *fixture) reopen(cap int) {
	f.t.Helper()
	if f.store != nil {
		if err := f.store.Close(); err != nil {
			f.t.Fatal(err)
		}
	}
	store, err := controlplane.Open(f.t.Context(), f.path, testRepo)
	if err != nil {
		f.t.Fatal(err)
	}
	f.store = store
	targetConfig := filingTargetConfig
	if f.userFacing {
		targetConfig = strings.Replace(filingTargetConfig, "[labels]", "[labels]\nuser_facing = [\"operator-change\", \"legacy-ux\"]", 1)
	}
	if err := store.RecordTarget([]byte(targetConfig+f.targetExtra), "config"); err != nil {
		f.t.Fatal(err)
	}
	now := func() time.Time { return f.now }
	gates, err := decisions.New(store, decisions.NewAppGitHub(f.client, func(n int) string { return fmt.Sprintf("issue-%d", n) }),
		nil, decisions.Config{Prefix: "kindling", Now: now})
	if err != nil {
		f.t.Fatal(err)
	}
	f.filer, err = New(store, f.client, f.cache, testAdmitter{}, gates, Config{MaxBatch: cap, Now: now})
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) loadFields() {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.t.Context(), 5*time.Second)
	defer cancel()
	f.cache = github.NewCache(f.client, nil, func([]byte, string) error {
		cancel()
		return nil
	})
	f.cache.Run(ctx, slog.New(slog.NewTextHandler(f.t.Output(), nil)))
	if _, read := f.cache.IssueFields(); !read {
		f.t.Fatal("repository fields were not read")
	}
	f.reopen(f.filer.cfg.MaxBatch)
}

func (f *fixture) file(batch Batch) (Result, time.Duration) {
	f.t.Helper()
	result, after, err := f.filer.File(f.t.Context(), batch)
	if err != nil {
		f.t.Fatal(err)
	}
	return result, after
}

func (f *fixture) until(batch Batch, done func(Result) bool) (Result, time.Duration) {
	f.t.Helper()
	for range 30 {
		result, after := f.file(batch)
		if done(result) {
			return result, after
		}
		if after <= 0 {
			f.t.Fatalf("unexpected terminal filing result %+v", result)
		}
		f.now = f.now.Add(after)
	}
	f.t.Fatal("filing did not settle")
	return Result{}, 0
}

func (f *fixture) seed(n int, draft Draft, author int, closedAt time.Time) {
	f.t.Helper()
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	i := testIssue{
		PostedIssue: postedIssue{Number: n, Title: draft.Title.Markdown(), Body: draft.Body.Markdown()},
		AuthorID:    author,
		State:       "OPEN",
		Updated:     f.now.Add(-time.Hour),
		ClosedAt:    closedAt,
	}
	if !closedAt.IsZero() {
		i.State = "CLOSED"
	}
	for n := range f.api.Issues {
		if f.api.Issues[n].Number == i.Number {
			i.IssueType = f.api.Issues[n].IssueType
			f.api.Issues[n] = i
			return
		}
	}
	f.api.Issues = append(f.api.Issues, i)
}

// issue must be called while holding the fake's mutex.
func (f *fixture) issue(number int) *testIssue {
	f.t.Helper()
	for i := range f.api.Issues {
		if f.api.Issues[i].Number == number {
			return &f.api.Issues[i]
		}
	}
	f.t.Fatalf("missing fixture issue #%d", number)
	return nil
}

func (f *fixture) label(n int) string {
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	return f.api.Labels[n]
}

func (f *fixture) removeHold() {
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	delete(f.api.Labels, home)
}

func (f *fixture) failSaveAfter(write, table string) func() {
	f.t.Helper()
	db, err := sql.Open("sqlite", f.path)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = db.Close() })
	f.api.Mu.Lock()
	f.api.AfterWrite = func(observed string) {
		if observed == write {
			query := fmt.Sprintf("CREATE TRIGGER lost_save BEFORE UPDATE ON %s BEGIN SELECT RAISE(ABORT, 'lost save'); END", table)
			if _, err := db.Exec(query); err != nil {
				f.t.Error(err)
			}
			f.api.AfterWrite = nil
		}
	}
	f.api.Mu.Unlock()
	return func() {
		f.t.Helper()
		if _, err := db.Exec("DROP TRIGGER lost_save"); err != nil {
			f.t.Fatal(err)
		}
		f.reopen(f.filer.cfg.MaxBatch)
	}
}

func makeDraft(t *testing.T, key, title, body string) Draft {
	t.Helper()
	line, err := field.NewLine(title, field.LineCap)
	if err != nil {
		t.Fatal(err)
	}
	prose, err := field.NewProse("**Done when:** "+body, field.ProseCap)
	if err != nil {
		t.Fatal(err)
	}
	return Draft{Key: key, Title: line, Body: prose, Kind: "task"}
}

func batch(drafts ...Draft) Batch {
	return Batch{Source: source, Home: home, Drafts: drafts}
}

func filed(result Result) bool {
	return result.State == Filed
}
