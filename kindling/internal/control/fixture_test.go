package control

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/review/reviewtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/prlabels"
	"github.com/katl-dev/orchestrator/kindling/internal/control/status"
	"github.com/katl-dev/orchestrator/kindling/internal/control/tracker"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

type fixture struct {
	t    *testing.T
	s    *Kindling
	repo *gitwstest.Repo
	file string
	work context.Context

	// What the Kindling was constructed with. Tests change behaviour behind
	// these and never replace a handle on the Kindling, so whatever took a
	// handle at construction sees the change.
	gh         *github.Client
	transport  *swapTransport // under gh
	clientLogs *swapHandler   // gh's log
	log        *slog.Logger
	logs       *swapHandler // under log
	harnesses  map[string]agent.Harness
	tracker    *tracker.Server
	ca         string // the certificate bundle's path; fakeDelivery writes it
	childLimit int    // set by fillEpic
}

// swapTransport sends requests to a transport that can be replaced while a
// job is using it.
type swapTransport struct {
	current atomic.Pointer[http.RoundTripper]
}

func (s *swapTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return (*s.current.Load()).RoundTrip(r)
}

// use sends later requests to next until restore is called.
func (s *swapTransport) use(next http.RoundTripper) (restore func()) {
	old := s.current.Swap(&next)
	return func() { s.current.Store(old) }
}

// swapHandler hands records to a handler that can be replaced while a job is
// logging. Loggers derived from it follow the replacement.
type swapHandler struct {
	current *atomic.Pointer[slog.Handler]
	derive  []func(slog.Handler) slog.Handler
}

func newSwapHandler(h slog.Handler) *swapHandler {
	s := &swapHandler{current: new(atomic.Pointer[slog.Handler])}
	s.current.Store(&h)
	return s
}

// capture writes later records at level and above to w as text.
func (s *swapHandler) capture(w io.Writer, level slog.Level) {
	var h slog.Handler = slog.NewTextHandler(w, &slog.HandlerOptions{Level: level})
	s.current.Store(&h)
}

func (s *swapHandler) handler() slog.Handler {
	h := *s.current.Load()
	for _, derive := range s.derive {
		h = derive(h)
	}
	return h
}

func (s *swapHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return s.handler().Enabled(ctx, level)
}

func (s *swapHandler) Handle(ctx context.Context, r slog.Record) error {
	return s.handler().Handle(ctx, r)
}

func (s *swapHandler) with(derive func(slog.Handler) slog.Handler) slog.Handler {
	return &swapHandler{current: s.current, derive: append(slices.Clip(s.derive), derive)}
}

func (s *swapHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return s.with(func(h slog.Handler) slog.Handler { return h.WithAttrs(attrs) })
}

func (s *swapHandler) WithGroup(name string) slog.Handler {
	return s.with(func(h slog.Handler) slog.Handler { return h.WithGroup(name) })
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
	return buildFixture(t, false, labels...)
}

// buildFixture constructs a fixture whose Kindling has a running tracker, which
// the caller closes, if serveTracker is set, and an idle one otherwise.
func buildFixture(t *testing.T, serveTracker bool, labels ...string) *fixture {
	t.Helper()
	repo := gitwstest.NewRepo(t)
	f := &fixture{t: t, repo: repo, file: filepath.Join(t.TempDir(), "state.json")}
	(&githubtest.State{Issue: decidetest.OpenIssue(labels...), Comments: map[int][]github.Comment{}}).Save(f.file)
	f.transport, f.clientLogs = new(swapTransport), newSwapHandler(slog.DiscardHandler)
	f.transport.use(f.fake())
	gh, err := github.New("o/r", githubtest.App(t), f.transport, slog.New(f.clientLogs))
	if err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Repo:     "o/r",
		StateDir: repo.State,
		Limits:   decidetest.Limits,
		Spread:   spread.Defaults(),
		GitHub:   config.GitHub{Trusted: []string{"a", "b"}},
		Self:     config.Self{Paths: []string{"kindling/"}},
		// The implementer's result schema and decoding derive from its template.
		Templates: map[string]*roles.Template{
			config.RoleImplementer:    implementerTemplate(t),
			config.RoleReviewer:       reviewtest.Reviewer,
			config.RoleDesignReviewer: reviewtest.Reviewer,
			config.RoleRiskyReviewer:  reviewtest.Reviewer,
			config.RoleChecker:        reviewtest.Checker,
		},
	}
	f.gh, f.harnesses = gh, map[string]agent.Harness{}
	f.logs = newSwapHandler(slog.NewTextHandler(io.Discard, nil))
	f.log = slog.New(f.logs)
	f.ca = filepath.Join(filepath.Dir(f.file), "fixture-ca")
	f.tracker = new(tracker.Server)
	if serveTracker {
		var s *Kindling
		render := func(login, text string) (string, bool) { return s.facts.Render(login, text) }
		if f.tracker, err = tracker.Start(gh, render, f.log); err != nil {
			t.Fatal(err)
		}
		defer func() { s = f.s }()
	}
	repo.Token = gh.Token
	f.s = f.construct(cfg)
	if _, _, err := f.s.store.Create("o/r"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.s.store.Close() })
	f.s.id.defaultBranch = "main"
	f.s.id.signIn("me", cfg.GitHub.Trusted)
	// cfg.Slots is 0, so no slot is ever free and no job that needs one starts.

	controltest.GuardActionNeeded(t, f.fake())
	// A resync that a step started must end before the state file goes.
	t.Cleanup(f.s.inflight.Wait)
	return f
}

func (f *fixture) fake() githubtest.GitHub {
	return githubtest.GitHub{File: f.file, Origin: f.repo.Origin}
}

func (f *fixture) construct(cfg *config.Config) *Kindling {
	s := newKindling(cfg, f.gh, f.harnesses, f.log, handles{ws: f.repo.WS, tracker: f.tracker, CA: f.ca})
	s.childLimit = f.childLimit
	return s
}

// restart stands in for a new process over the same state directory: a new
// Kindling with the same handles and identity. The caller opens its store.
func (f *fixture) restart() {
	f.t.Helper()
	old := f.s
	if err := old.store.Close(); err != nil {
		f.t.Fatal(err)
	}
	f.s = f.construct(old.config())
	f.work = nil
	f.s.id = old.id
}

// useHarnesses makes these the only harnesses there are.
func (f *fixture) useHarnesses(harnesses map[string]agent.Harness) {
	clear(f.harnesses)
	maps.Copy(f.harnesses, harnesses)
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

// A completed triage starts a background resync, so tests must use a snapshot
// instead of reading the selection field directly.
func (f *fixture) selection() map[int]bool {
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	return maps.Clone(f.s.poll.selected)
}

func (f *fixture) drainWork() {
	ctx, cancel := f.s.workContext(f.t.Context())
	f.t.Cleanup(cancel)
	f.work = ctx
}

func (f *fixture) workContext() context.Context {
	if f.work != nil {
		return f.work
	}
	return context.Background()
}

func (f *fixture) reconcile() error { return f.s.reconcile(f.workContext(), 7) }

func (f *fixture) reopenIssue() {
	f.edit(func(st *githubtest.State) { st.SetIssueState(7, "open", "reopened") })
}

// reconcileQueued runs a pass for an issue a test dequeued, releasing it for
// another pass even if reconciliation fails.
func (f *fixture) reconcileQueued(ctx context.Context, n int) error {
	defer f.s.sched.Done(n)
	return f.s.reconcile(ctx, n)
}

func (f *fixture) must() {
	f.t.Helper()
	if err := f.reconcile(); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) next() decide.Action {
	f.t.Helper()
	o, err := f.s.reader.Read(context.Background(), 7)
	if err != nil {
		f.t.Fatal(err)
	}
	return deriveUnder(f.s, o, f.s.config().Limits)
}

func (f *fixture) ledger() []ledger.Attempt {
	f.t.Helper()
	return f.document().Ledger.Attempts
}

func (f *fixture) statements() []string {
	var found []string
	for _, c := range f.state().Comments[7] {
		if strings.Contains(c.Body, issue.MarkerPrefix(issue.KindStatement)) {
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
		return !strings.Contains(c.Body, issue.MarkerPrefix(issue.KindPointer))
	})
}

func (f *fixture) outcomes() string {
	var o []string
	for _, a := range f.ledger() {
		o = append(o, a.Outcome)
	}
	return strings.Join(o, " ")
}

// requests returns the comments asking the maintainer to merge.
func (f *fixture) requests() []string {
	var found []string
	for _, c := range f.state().Comments[70] {
		if strings.Contains(c.Body, issue.MarkerPrefix(issue.KindReady)) {
			found = append(found, c.Body)
		}
	}
	return found
}

func (f *fixture) prLabelled() bool { return f.state().PR.HasLabel(prlabels.MaintainerMerge) }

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
	if got := f.labels(); !slices.Contains(got, issue.LabelActionNeeded) {
		t.Fatalf("labels = %v, want %s", got, issue.LabelActionNeeded)
	}
}

func assertNotHeld(t *testing.T, f *fixture) {
	t.Helper()
	if got := f.labels(); slices.Contains(got, issue.LabelActionNeeded) {
		t.Fatalf("labels = %v, want no %s", got, issue.LabelActionNeeded)
	}
}

func assertOutcomes(t *testing.T, f *fixture, want string) {
	t.Helper()
	if got := f.outcomes(); got != want {
		t.Fatalf("ledger outcomes = %q, want %q", got, want)
	}
}

// jobOf is a job for o's issue that no scheduler launched.
func jobOf(o observe.Observation) *attempt.Job {
	return &attempt.Job{Issue: o.Issue.Number, Slotted: true}
}

// shown is what s reports of issue n.
func shown(s *Kindling, n int) status.IssueState {
	st, _ := s.statuses.Of(n)
	return st
}

// The methods below lend the fixture what packages below the loop test with.

func (f *fixture) state() *githubtest.State { return f.fake().State() }

func (f *fixture) edit(change func(*githubtest.State)) { f.fake().Edit(change) }

func (f *fixture) add(i github.Issue) { f.fake().Add(i) }

func (f *fixture) addEpic(n int) { controltest.AddEpic(f.fake(), n) }

func (f *fixture) created() []github.Issue { return f.fake().Created() }

func (f *fixture) writes(route string) int { return f.fake().WriteCount(route) }

func (f *fixture) commentsOn(n int, text string) []string { return f.fake().CommentsOn(n, text) }

func (f *fixture) removeLabel(name string) { f.fake().RemoveLabel(name) }

func (f *fixture) removePRLabel(name string) { f.fake().RemovePRLabel(name) }

func (f *fixture) closePR() { f.fake().ClosePR() }

func (f *fixture) replacePR(number int) { f.fake().ReplacePR(number) }

func (f *fixture) reviewedBy(login, state, commit string, minutes int) {
	f.fake().AddReview(login, state, commit, minutes)
}

func (f *fixture) subIssues(subs ...github.Issue) { controltest.SubIssues(f.fake(), subs...) }

func (f *fixture) other(i github.Issue, parent int, blockers ...github.Issue) {
	f.fake().AddOther(i, parent, blockers...)
}

// closingComment posts a closing marker on issue n as author.
func (f *fixture) closingComment(n int, author string, moved ...int) {
	f.t.Helper()
	controltest.AddMarker(f.t, f.fake(), n, author, "Its requirements moved.", issue.KindClosing, issue.Closing{Moved: moved})
}

func (f *fixture) closings() []string { return f.commentsOn(7, issue.MarkerPrefix(issue.KindClosing)) }

func (f *fixture) markOrigin(o issue.Origin) {
	f.t.Helper()
	controltest.MarkOrigin(f.t, f.fake(), o)
}

func (f *fixture) closeBeforeFiling() { controltest.CloseBeforeFiling(f.fake()) }

func (f *fixture) seed(edit func(*issue.Document)) {
	f.t.Helper()
	controltest.Edit(f.t, f.s.store, 7, edit)
}

func (f *fixture) document() issue.Document {
	f.t.Helper()
	return controltest.Load(f.t, f.s.store, 7)
}

func (f *fixture) record(attempts ...ledger.Attempt) {
	f.t.Helper()
	controltest.Record(f.t, f.s.store, 7, attempts...)
}

func (f *fixture) reopenStore() {
	f.t.Helper()
	controltest.RestartStore(f.t, f.s.store, f.s.config().Repo, f.s.log)
}

func (f *fixture) postDrafts(started time.Time, drafts ...issue.Draft) {
	f.t.Helper()
	controltest.PostDrafts(f.t, f.s.store, f.fake(), 7, started, drafts...)
}

func (f *fixture) postReview(head string, findings ...issue.Finding) {
	f.t.Helper()
	controltest.PostReview(f.t, f.s.store, f.fake(), head, findings...)
}

func (f *fixture) seedReview(review issue.Review) {
	f.t.Helper()
	controltest.SeedReview(f.t, f.s.store, f.fake(), review)
}

func (f *fixture) postedReviews() []issue.Review {
	f.t.Helper()
	return controltest.Reviews(f.t, f.s.store)
}

func (f *fixture) clearReviews() {
	f.t.Helper()
	controltest.ClearReviews(f.t, f.s.store, f.fake())
}

func (f *fixture) addOpenPR() { controltest.OpenPR(f.repo, f.fake()) }

func (f *fixture) approvedPR(edit func(dir string)) string {
	f.t.Helper()
	head := controltest.ApprovedPR(f.t, f.repo, f.s.store, f.fake(), edit)
	f.record(decidetest.Implemented(head, 1))
	return head
}

func (f *fixture) approve(head string) {
	f.t.Helper()
	f.postReview(head)
}

// mergedDesign merges issue 7's design under epic 40 after attempts.
func mergedDesign(f *fixture, attempts ...ledger.Attempt) {
	f.t.Helper()
	controltest.MergedSource(f.fake())
	f.record(attempts...)
}
