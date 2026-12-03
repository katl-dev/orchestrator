// Package control is kindling's control loop: it observes each selected issue
// on GitHub, derives one next step, takes it and requeues. Models are called
// only inside jobs.
package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

type Kindling struct {
	cfg       *config.Config
	gh        *github.Client
	ws        *workspace
	harnesses map[string]agent.Harness
	log       *slog.Logger

	self          string   // the gh user kindling acts as
	authors       []string // whose text may reach a model
	defaultBranch string

	queue *queue
	slots chan struct{}

	mu      sync.Mutex
	running map[int]*job       // runtime state: jobs in flight, lost on restart
	status  map[int]IssueState // the last decision per issue, for the API
	waiting map[int]bool       // issues that found no free slot
	idle    string             // the idle summary last logged, or "" while there is work
}

type job struct {
	Kind    string    `json:"kind"`
	Started time.Time `json:"started"`
}

// IssueState is what the API reports for one issue.
type IssueState struct {
	Number  int       `json:"number"`
	Title   string    `json:"title"`
	Action  string    `json:"action"`
	Reason  string    `json:"reason"`
	Spend   float64   `json:"spend"`
	Job     *job      `json:"job,omitempty"`
	Updated time.Time `json:"updated"`
}

func New(cfg *config.Config, harnesses map[string]agent.Harness, log *slog.Logger) *Kindling {
	return &Kindling{
		cfg:       cfg,
		gh:        &github.Client{Repo: cfg.Repo},
		ws:        &workspace{root: cfg.StateDir, repo: cfg.Repo},
		harnesses: harnesses,
		log:       log,
		queue:     newQueue(),
		slots:     make(chan struct{}, cfg.Slots),
		running:   map[int]*job{},
		status:    map[int]IssueState{},
		waiting:   map[int]bool{},
	}
}

// SocketPath returns where kindling for stateDir serves its API. A Unix socket
// path is limited to about 100 bytes, which a state directory can exceed, so
// the socket lives in the runtime directory under a name derived from the
// state directory, and the state directory is the fallback.
func SocketPath(stateDir string) string {
	runtime := os.Getenv("XDG_RUNTIME_DIR")
	if runtime == "" {
		return filepath.Join(stateDir, "kindling.sock")
	}
	sum := sha256.Sum256([]byte(filepath.Clean(stateDir)))
	return filepath.Join(runtime, "kindling-"+hex.EncodeToString(sum[:])[:12]+".sock")
}

// Run reconciles until ctx is cancelled. One kindling per state directory: the
// lock file holds a flock for the process's lifetime, so a second kindling fails
// to start instead of doubling every side effect.
func (s *Kindling) Run(ctx context.Context) error {
	if err := os.MkdirAll(filepath.Join(s.cfg.StateDir, "cache"), 0o755); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(s.cfg.StateDir, "kindling.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }() // releases the flock
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("another kindling holds %s: %w", lock.Name(), err)
	}

	if s.self, err = s.gh.Self(ctx); err != nil {
		return err
	}
	s.authors = s.cfg.Issues.Authors
	if len(s.authors) == 0 {
		s.authors = []string{s.self}
	}
	if s.defaultBranch, err = s.gh.DefaultBranch(ctx); err != nil {
		return err
	}
	if err := s.ws.sync(ctx); err != nil {
		return err
	}
	s.log.Info("kindling started", "repo", s.cfg.Repo, "as", s.self, "labels", s.cfg.Issues.Labels, "slots", s.cfg.Slots)

	srv, err := s.serve()
	if err != nil {
		return err
	}
	defer func() { _ = srv.Close() }()

	go s.resyncLoop(ctx)
	for {
		n, ok := s.queue.get(ctx)
		if !ok {
			s.log.Info("kindling stopping; jobs in flight are abandoned and restart from GitHub next time")
			return nil
		}
		if err := s.reconcile(ctx, n); err != nil && ctx.Err() == nil {
			s.log.Error("reconcile", "issue", n, "err", err)
		}
		if s.queue.len() == 0 {
			s.logIfIdle()
		}
	}
}

func (s *Kindling) resyncLoop(ctx context.Context) {
	t := time.NewTicker(s.cfg.PollInterval.Duration)
	defer t.Stop()
	for {
		s.resync(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// resync queues every selected issue. The queue deduplicates, so a resync
// during a burst of job completions adds no work.
func (s *Kindling) resync(ctx context.Context) {
	issues, err := s.gh.OpenIssues(ctx, s.cfg.Issues.Labels)
	if err != nil {
		s.log.Error("list issues", "err", err)
		return
	}
	prs, err := s.gh.OpenPRs(ctx)
	if err != nil {
		s.log.Error("list pull requests", "err", err)
		return
	}
	selected := map[int]bool{}
	queued := false
	withPR := map[int]bool{}
	for _, p := range prs {
		if n, ok := branchIssue(p.Head.Ref); ok {
			withPR[n] = true
		}
	}
	for _, i := range issues {
		selected[i.Number] = s.selects(i)
		switch {
		case !selected[i.Number]:
		case idleUntilUnblocked(i, withPR[i.Number]):
			s.setBlocked(i)
		default:
			s.queue.add(i.Number)
			queued = true
		}
	}
	s.finishUnselected(selected)
	// The main loop checks for idleness only after reconciling, so a resync
	// that queues nothing, as when every issue is blocked, checks here.
	if !queued && s.queue.len() == 0 {
		s.logIfIdle()
	}
}

// idleUntilUnblocked reports whether an issue cannot move until a blocker
// closes, which the issue list already says, so reconciling it would read
// GitHub only to wait again. Blockers gate only the start, so an issue with a
// pull request is always reconciled; derive still checks the blockers itself.
func idleUntilUnblocked(i github.Issue, hasPR bool) bool {
	return i.Dependencies.BlockedBy > 0 && !hasPR
}

// finishUnselected marks every issue kindling no longer works on as finished,
// such as one its merge closed, which is never reconciled again, so that the
// idle log stops reporting its last step. Its status stays, so its spend still
// counts. An issue with a job in flight keeps its step until the job ends.
func (s *Kindling) finishUnselected(selected map[int]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for n, st := range s.status {
		if !selected[n] && s.running[n] == nil && st.Action != actNone.String() {
			st.Action, st.Reason, st.Updated = actNone.String(), "no longer open and selected", time.Now()
			s.status[n] = st
		}
	}
}

func (s *Kindling) setBlocked(i github.Issue) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running[i.Number] != nil {
		return
	}
	s.status[i.Number] = IssueState{
		Number: i.Number, Title: i.Title, Action: actWait.String(),
		Reason: fmt.Sprintf("blocked by %d open issues", i.Dependencies.BlockedBy),
		Spend:  s.status[i.Number].Spend, Updated: time.Now(),
	}
}

// selects reports whether kindling works on an issue the label query
// returned: GitHub filters by the required labels, and kindling applies the
// rest.
func (s *Kindling) selects(i github.Issue) bool {
	if !slices.Contains(s.authors, i.User.Login) {
		return false
	}
	for _, l := range s.cfg.Issues.Exclude {
		if i.HasLabel(l) {
			return false
		}
	}
	return true
}

// reconcile takes at most one step for an issue. It never waits on a job: a
// job runs in its own goroutine and requeues the issue when it ends.
func (s *Kindling) reconcile(ctx context.Context, n int) error {
	s.mu.Lock()
	if j := s.running[n]; j != nil {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	o, err := s.observe(ctx, n)
	if err != nil {
		return err
	}
	act := derive(o, s.cfg.Limits)
	if s.setStatus(o, act, nil) {
		s.log.Info("next step", "issue", n, "action", act.kind.String(), "reason", act.reason)
	}

	switch act.kind {
	case actNone, actWait:
		return nil
	case actHold:
		return s.ensureStuckRecorded(ctx, n, "labelled "+labelStuck)
	case actStuck:
		// The label goes first: once it is set, every later reconcile holds the
		// issue, and actHold completes the ledger if this one stops here.
		if err := s.gh.AddLabel(ctx, n, labelStuck); err != nil {
			return err
		}
		return s.ensureStuckRecorded(ctx, n, act.reason)
	case actMerge:
		// Inline rather than a job, because the queue reconciles one issue at
		// a time: the next issue's observation sees the default branch this
		// merge produced, so two PRs are never merged on the same check.
		if o.pr.Draft {
			if err := s.gh.MarkReady(ctx, o.pr.Number); err != nil {
				return err
			}
		}
		msg, err := s.gh.CommitMessage(ctx, o.pr.Head.SHA)
		if err != nil {
			return err
		}
		title, body := squashMessage(msg, n, o.pr.Number)
		if err := s.gh.Merge(ctx, o.pr.Number, o.pr.Head.SHA, title, body); err != nil {
			return err
		}
		s.log.Info("merged", "issue", n, "pr", o.pr.Number, "head", shortSHA(o.pr.Head.SHA))
		return nil
	case actOpenPR:
		return s.ensurePR(ctx, o.issue, "")
	case actImplement:
		return s.start(ctx, o, act, "implement", func(ctx context.Context) error { return s.implementJob(ctx, o, act) })
	case actReview:
		return s.start(ctx, o, act, "review", func(ctx context.Context) error { return s.reviewJob(ctx, o) })
	case actRebase:
		return s.start(ctx, o, act, "rebase", func(ctx context.Context) error { return s.rebaseJob(ctx, o, act) })
	case actDesign:
		return s.start(ctx, o, act, "design", func(ctx context.Context) error { return s.designJob(ctx, o) })
	case actReviewPlan:
		return s.start(ctx, o, act, "review-plan", func(ctx context.Context) error { return s.planReviewJob(ctx, o) })
	case actRecheck:
		return s.start(ctx, o, act, "recheck", func(ctx context.Context) error { return s.recheckJob(ctx, o) })
	}
	return fmt.Errorf("unhandled action %v", act.kind)
}

// start runs a job if a slot is free. Otherwise the issue waits for the next
// slot to free, which requeues every waiting issue.
func (s *Kindling) start(ctx context.Context, o observed, act action, kind string, run func(context.Context) error) error {
	n := o.issue.Number
	select {
	case s.slots <- struct{}{}:
	default:
		s.mu.Lock()
		already := s.waiting[n]
		s.waiting[n] = true
		s.mu.Unlock()
		if !already {
			s.log.Info("no free slot", "issue", n, "job", kind)
		}
		return nil
	}
	j := &job{Kind: kind, Started: time.Now()}
	s.mu.Lock()
	s.running[n] = j
	s.mu.Unlock()
	s.setStatus(o, act, j)

	go func() {
		err := run(ctx)
		if err != nil && ctx.Err() == nil {
			s.log.Error("job failed", "issue", n, "job", kind, "err", err)
		}
		<-s.slots
		s.mu.Lock()
		delete(s.running, n)
		waiting := s.waiting
		s.waiting = map[int]bool{}
		s.mu.Unlock()
		if err == nil {
			s.queue.add(n)
		}
		// A failed job leaves its issue to the next resync, so a persistent
		// failure such as a broken flake retries once per poll interval
		// instead of in a loop.
		for w := range waiting {
			s.queue.add(w)
		}
	}()
	return nil
}

// observe reads everything derive needs from GitHub.
func (s *Kindling) observe(ctx context.Context, n int) (observed, error) {
	var o observed
	var err error
	if o.issue, err = s.gh.Issue(ctx, n); err != nil {
		return o, err
	}
	comments, err := s.gh.Comments(ctx, n)
	if err != nil {
		return o, err
	}
	if o.ledger, err = readLedger(comments, s.self); err != nil {
		return o, err
	}
	if o.plan, err = latestPlan(comments, s.self); err != nil {
		return o, err
	}
	if o.branchHead, err = s.ws.remoteHead(ctx, branchName(n)); err != nil {
		return o, err
	}
	pr, err := s.gh.PRForBranch(ctx, branchName(n))
	if err != nil {
		return o, err
	}
	if pr == nil || (pr.State != "open" && !pr.Merged) {
		blockers, err := s.gh.BlockedBy(ctx, n)
		if err != nil {
			return o, err
		}
		for _, b := range blockers {
			if b.State == "open" {
				o.blockedBy = append(o.blockedBy, b.Number)
			}
		}
		return o, nil
	}
	o.pr = pr
	if pr.Merged {
		return o, nil
	}

	// The list endpoint omits mergeability; reading the PR alone has it.
	if full, err := s.gh.PR(ctx, pr.Number); err != nil {
		return o, err
	} else {
		o.conflict = full.Conflicts()
	}
	if pr.State == "open" {
		if o.behind, err = s.gh.Behind(ctx, s.defaultBranch, pr.Head.SHA); err != nil {
			return o, err
		}
	}
	prComments, err := s.gh.Comments(ctx, pr.Number)
	if err != nil {
		return o, err
	}
	if o.reviews, err = findMarkers[Review](prComments, s.self, kindReview); err != nil {
		return o, err
	}
	if len(o.reviews) > 0 {
		o.review = &o.reviews[len(o.reviews)-1]
	}
	runs, err := s.gh.Jobs(ctx, pr.Head.SHA)
	if err != nil {
		return o, err
	}
	o.ci, o.ciFailed = summariseCI(runs)
	return o, nil
}

// summariseCI reduces a head's Actions jobs to one state. A cancelled or skipped
// job counts as neither passing nor failing.
func summariseCI(runs []github.Job) (ciState, []github.Job) {
	if len(runs) == 0 {
		return ciNone, nil
	}
	var failed []github.Job
	pending := false
	for _, r := range runs {
		switch {
		case r.Status != "completed":
			pending = true
		case r.Conclusion == "failure" || r.Conclusion == "timed_out" || r.Conclusion == "action_required":
			failed = append(failed, r)
		}
	}
	switch {
	case len(failed) > 0:
		return ciFailure, failed
	case pending:
		return ciPending, nil
	}
	return ciSuccess, nil
}

// appendAttempt adds one line to the issue's ledger. The ledger is read again
// first, so it never overwrites an entry written since the job observed it.
func (s *Kindling) appendAttempt(ctx context.Context, n int, a Attempt) error {
	comments, err := s.gh.Comments(ctx, n)
	if err != nil {
		return err
	}
	l, err := readLedger(comments, s.self)
	if err != nil {
		return err
	}
	l.Attempts = append(l.Attempts, a)
	body, err := renderLedger(l)
	if err != nil {
		return err
	}
	return s.gh.UpsertComment(ctx, n, s.self, markerPrefix(kindLedger), body)
}

// ensureStuckRecorded writes a stuck entry unless the ledger already ends with
// one, so repeating it is a no-op.
func (s *Kindling) ensureStuckRecorded(ctx context.Context, n int, reason string) error {
	comments, err := s.gh.Comments(ctx, n)
	if err != nil {
		return err
	}
	l, err := readLedger(comments, s.self)
	if err != nil {
		return err
	}
	if last := l.last(); last != nil && last.Outcome == outcomeStuck {
		return nil
	}
	s.log.Warn("issue stuck; it needs the maintainer", "issue", n, "reason", reason)
	return s.appendAttempt(ctx, n, Attempt{Role: "kindling", Outcome: outcomeStuck, Detail: reason, Started: time.Now()})
}

// setStatus records an issue's next step and reports whether it differs from
// the last one recorded, which is when it is worth logging.
func (s *Kindling) setStatus(o observed, act action, j *job) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, seen := s.status[o.issue.Number]
	changed := !seen || prev.Action != act.kind.String() || prev.Reason != act.reason
	s.status[o.issue.Number] = IssueState{
		Number: o.issue.Number, Title: o.issue.Title, Action: act.kind.String(), Reason: act.reason,
		Spend: o.ledger.totalSpend(), Job: j, Updated: time.Now(),
	}
	return changed
}

// logIfIdle logs, once per change, that no job runs and every issue waits on
// something outside kindling, and what each waits on.
func (s *Kindling) logIfIdle() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.running) > 0 {
		s.idle = ""
		return
	}
	blocked := 0
	var waiting []string
	for _, n := range slices.Sorted(maps.Keys(s.status)) {
		st := s.status[n]
		switch {
		case st.Action == actNone.String():
		case st.Action == actWait.String() && strings.HasPrefix(st.Reason, "blocked by"):
			blocked++
		default:
			waiting = append(waiting, fmt.Sprintf("#%d %s: %s", n, st.Action, st.Reason))
		}
	}
	summary := fmt.Sprintf("%d blocked; %s", blocked, strings.Join(waiting, "; "))
	if summary == s.idle {
		return
	}
	s.idle = summary
	msg := "idle: nothing to progress until GitHub changes"
	switch {
	case len(waiting) == 0 && blocked == 0:
		msg = "idle: no open issue is selected"
	case len(waiting) == 0:
		msg = "idle: every selected issue is blocked"
	}
	s.log.Info(msg, "blocked", blocked, "waiting", strings.Join(waiting, "; "))
}

// Status is the API's view of kindling.
type Status struct {
	Repo      string       `json:"repo"`
	Slots     int          `json:"slots"`
	SlotsUsed int          `json:"slots_used"`
	Issues    []IssueState `json:"issues"`
}

func (s *Kindling) snapshot() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{Repo: s.cfg.Repo, Slots: s.cfg.Slots, SlotsUsed: len(s.running)}
	for _, is := range s.status {
		if j := s.running[is.Number]; j != nil {
			is.Job = j
		} else {
			is.Job = nil
		}
		st.Issues = append(st.Issues, is)
	}
	sort.Slice(st.Issues, func(i, j int) bool { return st.Issues[i].Number < st.Issues[j].Number })
	return st
}

// serve answers the API on a Unix socket that only kindling's user can reach.
func (s *Kindling) serve() (*http.Server, error) {
	path := SocketPath(s.cfg.StateDir)
	// The flock in Run proves no other kindling owns this socket.
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s.snapshot())
	})
	mux.HandleFunc("POST /resync", func(w http.ResponseWriter, r *http.Request) {
		go s.resync(context.WithoutCancel(r.Context()))
		w.WriteHeader(http.StatusAccepted)
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Error("api", "err", err)
		}
	}()
	return srv, nil
}

// queue is a set of issue numbers in arrival order: adding a queued issue again
// does nothing.
type queue struct {
	mu    sync.Mutex
	items []int
	set   map[int]bool
	ready chan struct{}
}

func newQueue() *queue { return &queue{set: map[int]bool{}, ready: make(chan struct{}, 1)} }

func (q *queue) add(n int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.set[n] {
		return
	}
	q.set[n] = true
	q.items = append(q.items, n)
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

func (q *queue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

func (q *queue) get(ctx context.Context) (int, bool) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			n := q.items[0]
			q.items = q.items[1:]
			delete(q.set, n)
			q.mu.Unlock()
			return n, true
		}
		q.mu.Unlock()
		select {
		case <-ctx.Done():
			return 0, false
		case <-q.ready:
		}
	}
}
