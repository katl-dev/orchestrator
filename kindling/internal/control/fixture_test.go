package control

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

type fixture struct {
	t    *testing.T
	s    *Kindling
	repo *gitwstest.Repo
	file string
}

func newFixture(t *testing.T, labels ...string) *fixture {
	t.Helper()
	t.Parallel()
	return newSerialFixture(t, labels...)
}

// newSerialFixture constructs a fixture without changing the test's
// scheduling. Use it for tests that mutate process-wide state or already
// called t.Parallel.
func newSerialFixture(t *testing.T, labels ...string) *fixture {
	t.Helper()
	repo := gitwstest.NewRepo(t)
	f := &fixture{t: t, repo: repo, file: filepath.Join(t.TempDir(), "state.json")}
	(&ghState{Issue: openIssue(labels...), Comments: map[int][]github.Comment{}}).save(f.file)
	gh, err := github.New("o/r", testApp(t), fakeGitHub{file: f.file, origin: repo.Origin}, nil)
	if err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Repo: "o/r", StateDir: repo.State, Limits: testLimits, Spread: spread.Defaults(),
		GitHub: config.GitHub{Trusted: []string{"a", "b"}},
		Self:   config.Self{Paths: []string{"kindling/"}},
		// The implementer's result schema and decoding derive from its template.
		Templates: map[string]*roles.Template{
			config.RoleImplementer:    implementerTemplate(t),
			config.RoleReviewer:       reviewerTemplate,
			config.RoleDesignReviewer: reviewerTemplate,
			config.RoleRiskyReviewer:  reviewerTemplate,
			config.RoleChecker:        checkerTemplate,
		},
	}
	f.s = New(cfg, gh, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, _, err := f.s.store.create("o/r"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.s.store.close() })
	f.s.ws, f.s.self, f.s.defaultBranch = repo.WS, "me", "main"
	repo.Token = gh.Token
	f.s.trusted = cfg.GitHub.Trusted
	f.s.authors = admittedAuthors(f.s.self, f.s.trusted)
	// cfg.Slots is 0, so no slot is ever free and no job that needs one starts.

	// Whatever a test does, kindling never removes the maintainer's label.
	t.Cleanup(func() {
		for _, w := range f.state().Writes {
			request, _ := url.PathUnescape(w)
			if strings.HasPrefix(request, "DELETE ") && strings.HasSuffix(request, "/labels/"+labelActionNeeded) {
				t.Errorf("kindling removed %s: %s", labelActionNeeded, w)
			}
		}
	})
	// A resync that a step started must end before the state file goes.
	t.Cleanup(f.s.jobs.Wait)
	return f
}

// waitForGoroutine reports whether the stack matched before done closed.
// The stack dump is process-wide, so callers must be serial tests using newSerialFixture.
func waitForGoroutine(t *testing.T, done <-chan struct{}, deadline time.Time, frame string, states ...string) bool {
	t.Helper()
	stack := make([]byte, 64<<10)
	for {
		select {
		case <-done:
			return false
		default:
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("no goroutine reached %s in %v before the deadline", frame, states)
		}
		n := runtime.Stack(stack, true)
		if n == len(stack) {
			// Parallel tests paused by testing also appear in the stack dump.
			stack = make([]byte, 2*len(stack))
			continue
		}
		for goroutine := range bytes.SplitSeq(stack[:n], []byte("\n\n")) {
			state, frames, _ := bytes.Cut(goroutine, []byte("\n"))
			if bytes.Contains(frames, []byte(frame)) && slices.ContainsFunc(states, func(want string) bool {
				return bytes.Contains(state, []byte(want))
			}) {
				return true
			}
		}
		time.Sleep(time.Millisecond)
	}
}

func (f *fixture) state() *ghState { return loadState(f.file) }

// A completed triage starts a background resync, so tests must use a snapshot
// instead of reading the selection field directly.
func (f *fixture) selection() map[int]bool {
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	return maps.Clone(f.s.selected)
}

func (f *fixture) edit(change func(*ghState)) {
	st := f.state()
	change(st)
	st.save(f.file)
}

func (f *fixture) reconcile() error { return f.s.reconcile(context.Background(), 7) }

func (f *fixture) reopenIssue() {
	f.edit(func(st *ghState) { st.setIssueState(7, "open", "reopened") })
}

// reconcileQueued runs a pass for an issue a test dequeued, releasing it for
// another pass even if reconciliation fails.
func (f *fixture) reconcileQueued(ctx context.Context, n int) error {
	defer f.s.queue.done(n)
	return f.s.reconcile(ctx, n)
}

func (f *fixture) must() {
	f.t.Helper()
	if err := f.reconcile(); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) next() action {
	f.t.Helper()
	o, err := f.s.observe(context.Background(), 7)
	if err != nil {
		f.t.Fatal(err)
	}
	return derive(o, f.s.config().Limits)
}

func (f *fixture) seed(edit func(*issueDocument)) {
	f.t.Helper()
	if err := f.s.store.edit(7, edit); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) document() issueDocument {
	f.t.Helper()
	d, err := f.s.store.load(7)
	if err != nil {
		f.t.Fatal(err)
	}
	return d
}

func (f *fixture) record(attempts ...Attempt) {
	f.t.Helper()
	f.seed(func(d *issueDocument) { d.Ledger.Attempts = attempts })
}

func (f *fixture) ledger() []Attempt {
	f.t.Helper()
	return f.document().Ledger.Attempts
}

func (f *fixture) statements() []string {
	var found []string
	for _, c := range f.state().Comments[7] {
		if strings.Contains(c.Body, markerPrefix(kindStatement)) {
			found = append(found, c.Body)
		}
	}
	return found
}

func (f *fixture) labels() []string {
	var ls []string
	for _, l := range f.state().Issue.Labels {
		ls = append(ls, l.Name)
	}
	return ls
}

func (f *fixture) prLabels() []string {
	var ls []string
	for _, l := range f.state().PR.Labels {
		ls = append(ls, l.Name)
	}
	return ls
}

func (f *fixture) pointers() []github.Comment {
	return slices.DeleteFunc(f.state().Comments[70], func(c github.Comment) bool {
		return !strings.Contains(c.Body, markerPrefix(kindPointer))
	})
}

func (f *fixture) removePRLabel(name string) {
	f.edit(func(st *ghState) {
		st.PR.Labels = st.dropLabel(st.PR.Number, st.PR.Labels, name, "a")
	})
}

func (f *fixture) addOpenPR() {
	f.t.Helper()
	head := f.repo.Run(f.repo.Origin, "rev-parse", "main")
	f.edit(func(st *ghState) {
		st.PR = openPR(head, true)
		st.PR.Head.Ref = branchName(7)
	})
}

func (f *fixture) closePR() {
	f.edit(func(st *ghState) { st.PR.State = "closed" })
}

func (f *fixture) replacePR(number int) {
	f.edit(func(st *ghState) {
		st.PR.State = "closed"
		st.OtherPRs = append(st.OtherPRs, *st.PR)
		pr := openPR(st.PR.Head.SHA, true)
		pr.Number, pr.Head.Ref = number, st.PR.Head.Ref
		st.PR = pr
	})
}

func (f *fixture) removeLabel(name string) {
	f.edit(func(st *ghState) {
		st.Issue.Labels = st.dropLabel(st.Issue.Number, st.Issue.Labels, name, "a")
	})
}

func (f *fixture) outcomes() string {
	var o []string
	for _, a := range f.ledger() {
		o = append(o, a.Outcome)
	}
	return strings.Join(o, " ")
}

// approvedPR gives the issue an open, approved and green pull request whose
// head changes the default branch as edit does.
func (f *fixture) approvedPR(edit func(dir string)) string {
	f.t.Helper()
	r := f.repo
	r.Commit("main", map[string]string{"kindling/main.go": "package main\n\nfunc main() {}\n"}, "kindling")
	r.Run(r.Origin, "checkout", "-q", "-b", "kindling/issue-7")
	edit(r.Origin)
	r.Run(r.Origin, "add", "-A")
	r.Run(r.Origin, "commit", "-q", "-m", "change")
	head := r.Run(r.Origin, "rev-parse", "HEAD")
	r.Run(r.Origin, "checkout", "-q", "main")

	f.edit(func(st *ghState) {
		pr := openPR(head, true)
		pr.Head.Ref = "kindling/issue-7"
		st.PR = pr
		st.Message = "Change it\n\nKindling-Refs: #7\n"
	})
	f.approve(head)
	f.record(implemented(head, 1))
	return head
}

func (f *fixture) approve(head string) {
	f.t.Helper()
	f.postReview(head)
}

func (f *fixture) clearReviews() {
	f.seed(func(d *issueDocument) {
		delete(d.PullRequests, 70)
	})
	f.edit(func(st *ghState) { delete(st.Comments, 70) })
}

// requests returns the comments asking the maintainer to merge.
func (f *fixture) requests() []string {
	var found []string
	for _, c := range f.state().Comments[70] {
		if strings.Contains(c.Body, markerPrefix(kindReady)) {
			found = append(found, c.Body)
		}
	}
	return found
}

func (f *fixture) prLabelled() bool { return f.state().PR.HasLabel(labelMaintainerMerge) }

func write(t *testing.T, name string) func(string) {
	return func(dir string) {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("changed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func assertNoStatements(t *testing.T, f *fixture) {
	t.Helper()
	if got := f.statements(); len(got) != 0 {
		t.Fatalf("statements = %q, want none", got)
	}
}

func assertHeld(t *testing.T, f *fixture) {
	t.Helper()
	if got := f.labels(); !slices.Contains(got, labelActionNeeded) {
		t.Fatalf("labels = %v, want %s", got, labelActionNeeded)
	}
}

func assertNotHeld(t *testing.T, f *fixture) {
	t.Helper()
	if got := f.labels(); slices.Contains(got, labelActionNeeded) {
		t.Fatalf("labels = %v, want no %s", got, labelActionNeeded)
	}
}

func assertOutcomes(t *testing.T, f *fixture, want string) {
	t.Helper()
	if got := f.outcomes(); got != want {
		t.Fatalf("ledger outcomes = %q, want %q", got, want)
	}
}
