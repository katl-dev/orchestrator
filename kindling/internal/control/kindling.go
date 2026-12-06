// Package control is kindling's control loop: it observes each selected issue
// through GitHub and the store, derives one next step, takes it and requeues.
// Models are called only inside jobs.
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
	"time"

	shared "github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/tracker"
)

type Kindling struct {
	// review and recheck are the jobs that judge a head, run with the profile
	// reconcile chose. They are fields so that tests can observe that choice.
	review, recheck func(ctx context.Context, o observed, profile string) error
	cfg             *config.Config
	gh              *github.Client
	store           *issueStore
	ws              *workspace
	harnesses       map[string]agent.Harness
	log             *slog.Logger

	self          string   // the gh user kindling acts as
	authors       []string // whose text may reach a model
	defaultBranch string
	tracker       *tracker.Server

	queue *queue

	jobs      sync.WaitGroup // jobs in flight, awaited before Run returns
	drainOnce sync.Once
	drained   chan struct{} // closed by Drain

	mu       sync.Mutex
	draining bool               // set by Drain
	running  map[int]*job       // runtime state: jobs in flight, lost on restart
	status   map[int]IssueState // the last decision per issue, for the API
	waiting  map[int]bool       // issues that found no free slot
	held     int                // slots held by agent attempts, at most cfg.Slots
	claims   []*claim           // running jobs waiting for a slot
	idle     string             // the idle summary last logged, or "" while there is work

	// awaiting holds the issues the first resync queued that are not yet
	// reconciled, nil until that resync has chosen them; synced is true once it
	// is done and every one of them has been reconciled.
	awaiting map[int]bool
	synced   bool

	// epicOf, epics and reports are what the last resync found about epics.
	epicOf  map[int]int // an issue to its nearest open epic ancestor
	epics   []EpicState
	reports []Report

	// rankMu guards ranks alone, so the queue can rank while mu is held.
	rankMu sync.Mutex
	ranks  map[int]rankKey // the order issues take slots in, as last resynced
}

// hardStopGrace bounds how long Run waits for jobs after the hard stop.
const hardStopGrace = 10 * time.Second

type job struct {
	Kind    string    `json:"kind"`
	Started time.Time `json:"started"`
	// Role and Profile name the agent attempt in progress, empty between
	// attempts.
	Role    string `json:"role,omitempty"`
	Profile string `json:"profile,omitempty"`
}

// noteAttempt records the agent attempt in progress for issue n's running job,
// for status. An empty role and profile mean none is.
func (s *Kindling) noteAttempt(n int, role, profile string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.running[n]; j != nil {
		j.Role, j.Profile = role, profile
	}
}

// IssueState is what the API reports for one issue.
type IssueState struct {
	Number int `json:"number"`
	// Started is true while the issue has a pull request or recorded attempts and
	// is open and selected; PR is that pull request, 0 when none is open.
	Started bool    `json:"started,omitempty"`
	PR      int     `json:"pr,omitempty"`
	Title   string  `json:"title"`
	Action  string  `json:"action"`
	Reason  string  `json:"reason"`
	Spend   float64 `json:"spend"`
	Job     *job    `json:"job,omitempty"`
	Epic    int     `json:"epic,omitempty"` // the nearest open epic above the issue
	// Last is the result of the issue's latest ledger entry, LastAt when it began.
	Last    string    `json:"last,omitempty"`
	LastAt  time.Time `json:"last_at,omitzero"`
	Updated time.Time `json:"updated"`
}

func New(cfg *config.Config, gh *github.Client, harnesses map[string]agent.Harness, log *slog.Logger) *Kindling {
	s := &Kindling{
		cfg:       cfg,
		gh:        gh,
		store:     newIssueStore(cfg.StateDir),
		ws:        &workspace{root: cfg.StateDir, repo: cfg.Repo},
		harnesses: harnesses,
		log:       log,
		drained:   make(chan struct{}),
		running:   map[int]*job{},
		status:    map[int]IssueState{},
		waiting:   map[int]bool{},
	}
	s.queue = newQueue(s.before)
	s.review, s.recheck = s.reviewJob, s.recheckJob
	return s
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

// Drain stops kindling from starting work: no job takes a slot, the main loop
// takes no further issue and the resync loop stops. Jobs already running
// finish, and Run returns once they have. Repeating it does nothing.
func (s *Kindling) Drain() {
	s.drainOnce.Do(func() {
		s.mu.Lock()
		s.draining = true
		jobs := make([]string, 0, len(s.running))
		for n, j := range s.running {
			jobs = append(jobs, fmt.Sprintf("#%d %s", n, j.Kind))
		}
		s.mu.Unlock()
		sort.Strings(jobs)
		s.log.Info("kindling draining; running jobs finish first, interrupt again to exit now",
			"jobs", strings.Join(jobs, ", "))
		close(s.drained)
	})
}

// Run reconciles until ctx is cancelled or Drain is called. ctx is the hard
// stop: it is the context of every job, so cancelling it kills them. Drain lets
// them finish. One kindling per state directory: the
// lock file holds a flock for the process's lifetime, so a second kindling fails
// to start instead of doubling every side effect.
func (s *Kindling) Run(ctx context.Context) error {
	lock, err := lockState(s.cfg.StateDir)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }() // releases the flock
	if err := s.store.open(s.cfg.Repo); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(s.cfg.StateDir, "cache"), 0o755); err != nil {
		return err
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

	// Attempts reach the tracker through the shared network namespace, so it
	// listens on TCP loopback and not on a socket.
	s.tracker, err = tracker.Start(s.gh, s.render, s.log)
	if err != nil {
		return err
	}
	defer func() { _ = s.tracker.Close() }()

	// loop ends with the hard stop or a drain; jobs and the step in hand use ctx.
	loop, stopLoop := context.WithCancel(ctx)
	defer stopLoop()
	go func() {
		select {
		case <-s.drained:
			stopLoop()
		case <-loop.Done():
		}
	}()

	go s.resyncLoop(loop)
	for {
		n, ok := s.queue.get(loop)
		if !ok {
			return s.finish(ctx)
		}
		if err := s.reconcile(ctx, n); err != nil && ctx.Err() == nil {
			s.log.Error("reconcile", "issue", n, "err", err)
		}
		s.reconciled(n)
		if s.queue.len() == 0 {
			s.logIfIdle()
		}
	}
}

// finish waits for the jobs in flight. After a drain they complete. After the
// hard stop their children are killed, so they end at once, and a job that
// ignores its context is abandoned after a grace period; the next run
// recovers whatever a job left half done from GitHub and the store.
func (s *Kindling) finish(ctx context.Context) error {
	done := make(chan struct{})
	go func() { s.jobs.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		select {
		case <-done:
		case <-time.After(hardStopGrace):
			s.log.Error("kindling stopping; a job ignored the hard stop")
		}
	}
	s.log.Info("kindling stopped")
	return nil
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
	issues, blockersOf, err := s.gh.OpenIssueGraph(ctx, s.cfg.Issues.Labels)
	if err != nil && ctx.Err() != nil {
		return // interrupted by the drain or the hard stop
	}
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
	withPR := map[int]bool{}
	for _, p := range prs {
		if n, ok := branchIssue(p.Head.Ref); ok {
			withPR[n] = true
		}
	}
	if err := s.keepEpics(ctx, withPR); err != nil {
		s.log.Error("keep epics", "err", err)
	}
	var chosen, ready []github.Issue
	blockedBy := map[int][]int{}
	inList := func(n int) bool {
		return slices.ContainsFunc(issues, func(o github.Issue) bool { return o.Number == n })
	}
	lineages := map[int]ancestor{}
	for _, i := range issues {
		lineages[i.Number] = ancestor{i, blockersOf[i.Number]}
	}
	subIssuesOf := map[int][]github.Issue{} // read once per resync
	// The list grows while it is walked: a design issue or a parent blocking a
	// selected issue joins it, and may itself be blocked by another. So does the
	// open parent of a selected issue, so that it is reconciled and closed.
	for k := 0; k < len(issues); k++ {
		i := issues[k]
		selected[i.Number] = s.selects(i)
		if !selected[i.Number] {
			continue
		}
		// An issue that joined the list was not read with its blockers.
		blockers, read := blockersOf[i.Number]
		if i.Dependencies.BlockedBy > 0 && !read {
			if blockers, err = s.openBlockers(ctx, i.Number); err != nil {
				s.log.Error("list blockers", "issue", i.Number, "err", err)
			}
		}
		for _, b := range blockers {
			if (b.HasLabel(s.cfg.Issues.DesignLabel) || b.SubIssues.Total > 0) && !inList(b.Number) {
				issues = append(issues, b)
			}
		}

		// An open ancestor's blockers hold the issue as its own do.
		blockers = slices.Clone(blockers)
		inherited := false
		ancestors, err := s.lineage(ctx, i.Parent, lineages)
		if err != nil {
			s.log.Error("read parents", "issue", i.Number, "err", err)
			continue
		}
		for _, a := range ancestors {
			if !inList(a.issue.Number) {
				blockersOf[a.issue.Number] = a.blockers
				issues = append(issues, a.issue)
			}
			for _, b := range a.blockers {
				if !slices.ContainsFunc(blockers, func(o github.Issue) bool { return o.Number == b.Number }) {
					blockers = append(blockers, b)
					inherited = true
				}
			}
		}

		chosen = append(chosen, i)
		for _, b := range blockers {
			blockedBy[i.Number] = append(blockedBy[i.Number], b.Number)
		}
		if idleUntilUnblocked(i, withPR[i.Number], inherited) {
			doc, err := s.store.load(i.Number)
			if err != nil {
				s.log.Error("read issue state", "issue", i.Number, "err", err)
			} else if doc.Push == nil && !doc.Ledger.raised() && !doc.Ledger.escalated() {
				s.setBlocked(i, blockers, s.unworkedSubIssues(ctx, blockers, subIssuesOf))
				continue
			}
		}
		ready = append(ready, i)
	}
	// Ranked before anything is queued, so the queue never orders by stale keys.
	s.setRanks(rankKeys(chosen, withPR, withSubIssueEdges(blockedBy, chosen), s.cfg.Issues.PriorityLabels))
	s.awaitFirstSync(ready)
	for _, i := range ready {
		s.queue.add(i.Number)
	}
	queued := len(ready) > 0
	s.finishUnselected(selected)
	// The main loop checks for idleness only after reconciling, so a resync
	// that queues nothing, as when every issue is blocked, checks here.
	if !queued && s.queue.len() == 0 {
		s.logIfIdle()
	}
}

// awaitFirstSync records the issues the first resync is about to queue, so that
// status can say when kindling has looked at each of them once. It must run
// before they are queued, or one could be reconciled before it is awaited.
func (s *Kindling) awaitFirstSync(ready []github.Issue) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.awaiting != nil {
		return
	}
	s.awaiting = map[int]bool{}
	for _, i := range ready {
		s.awaiting[i.Number] = true
	}
	s.synced = len(s.awaiting) == 0
}

// reconciled notes that issue n has been reconciled once since start.
func (s *Kindling) reconciled(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.synced || s.awaiting == nil {
		return
	}
	delete(s.awaiting, n)
	s.synced = len(s.awaiting) == 0
}

// idleUntilUnblocked reports whether an issue cannot move until a blocker
// closes, which the issue list already says, so reconciling it would read
// GitHub only to wait again. Blockers gate only the start, so an issue with a
// pull request is always reconciled; derive still checks the blockers itself.
// A held issue is reconciled too, so that its hold is recorded or upgraded.
// inherited says an ancestor's blocker holds the issue, which its own count
// does not show. A parent is always reconciled, because its status and its
// closing are derived from its sub-issues and not from its blockers. A split
// marker schedules recovery until the ledger records completion or refusal.
func idleUntilUnblocked(i github.Issue, hasPR, inherited bool) bool {
	blocked := i.Dependencies.BlockedBy > 0 || inherited
	return blocked && !strings.Contains(i.Body, markerPrefix(kindSplit)) && i.SubIssues.Total == 0 && !hasPR && !i.HasLabel(labelActionNeeded) && !i.HasLabel(labelStuck)
}

// ancestor is an open issue that has sub-issues, with its open blockers.
type ancestor struct {
	issue    github.Issue
	blockers []github.Issue
}

// lineage returns the open ancestors of an issue whose parent is n, nearest
// first, with their open blockers; n is 0 for an issue with no parent. memo
// holds the issues already read, by number, and gains those this walk reads; a
// nil memo starts empty. The walk stops at an issue it has seen.
func (s *Kindling) lineage(ctx context.Context, n int, memo map[int]ancestor) ([]ancestor, error) {
	if memo == nil {
		memo = map[int]ancestor{}
	}
	var found []ancestor
	for seen := map[int]bool{}; n != 0 && !seen[n]; {
		seen[n] = true
		a, ok := memo[n]
		if !ok {
			i, blockers, err := s.gh.IssueGraph(ctx, n)
			if err != nil {
				return nil, err
			}
			a = ancestor{i, blockers}
			memo[n] = a
		}
		if a.issue.State == "open" {
			found = append(found, a)
		}
		n = a.issue.Parent
	}
	return found, nil
}

// withSubIssueEdges adds to blockedBy, for each issue with a parent, that the
// parent waits on it. What waits on a parent then counts as waiting on its
// open sub-issues, so they rank by it. blockedBy is not modified.
func withSubIssueEdges(blockedBy map[int][]int, issues []github.Issue) map[int][]int {
	edges := maps.Clone(blockedBy)
	for _, i := range issues {
		if i.Parent != 0 {
			edges[i.Parent] = append(slices.Clone(edges[i.Parent]), i.Number)
		}
	}
	return edges
}

// neverWorked reports whether kindling will not work an open sub-issue: it has
// no sub-issues of its own and lacks a selecting label or is not selected.
func (s *Kindling) neverWorked(sub github.Issue) bool {
	if sub.State != "open" || sub.SubIssues.Total > 0 {
		return false
	}
	return slices.ContainsFunc(s.cfg.Issues.Labels, func(l string) bool { return !sub.HasLabel(l) }) || !s.selects(sub)
}

// unworkedSubIssues maps each parent among blockers to its open sub-issues that
// kindling will never work, which is what keeps the parent from closing. cache
// holds the sub-issues already read, by parent.
func (s *Kindling) unworkedSubIssues(ctx context.Context, blockers []github.Issue, cache map[int][]github.Issue) map[int][]github.Issue {
	unworked := map[int][]github.Issue{}
	for _, b := range blockers {
		if b.SubIssues.Total == 0 {
			continue
		}
		subs, ok := cache[b.Number]
		if !ok {
			var err error
			if subs, err = s.gh.SubIssues(ctx, b.Number); err != nil {
				s.log.Error("list sub-issues", "issue", b.Number, "err", err)
				continue
			}
			cache[b.Number] = subs
		}
		unworked[b.Number] = slices.DeleteFunc(slices.Clone(subs), func(sub github.Issue) bool { return !s.neverWorked(sub) })
	}
	return unworked
}

// blockedReason says what an issue waits on: its blockers, and for a blocker
// that is a parent, the open sub-issues that kindling will never work.
func blockedReason(i github.Issue, blockers []github.Issue, unworked map[int][]github.Issue) string {
	if len(blockers) == 0 {
		return fmt.Sprintf("blocked by %d open issues", i.Dependencies.BlockedBy)
	}
	names := make([]string, len(blockers))
	for k, b := range blockers {
		names[k] = fmt.Sprintf("#%d (%s)", b.Number, b.Title)
		if subs := unworked[b.Number]; len(subs) > 0 {
			held := make([]string, len(subs))
			for j, sub := range subs {
				held[j] = fmt.Sprintf("#%d (%s)", sub.Number, sub.Title)
			}
			names[k] += ", which waits on " + strings.Join(held, ", ") + ", not worked by kindling"
		}
	}
	return "blocked by " + strings.Join(names, ", ")
}

// finishUnselected marks every issue kindling no longer works on as finished,
// such as one its merge closed, which is never reconciled again, so that the
// idle log stops reporting its last step. Its status stays, so its spend still
// counts. An issue with a job in flight keeps its step until the job ends.
func (s *Kindling) finishUnselected(selected map[int]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for n, st := range s.status {
		if !selected[n] && s.running[n] == nil && (st.Action != actNone.String() || st.Reason == reasonActionNeeded) {
			st.Action, st.Reason, st.Updated = actNone.String(), "no longer open and selected", time.Now()
			st.Started, st.PR = false, 0
			s.status[n] = st
		}
	}
}

func (s *Kindling) setBlocked(i github.Issue, blockers []github.Issue, unworked map[int][]github.Issue) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running[i.Number] != nil {
		return
	}
	reason := blockedReason(i, blockers, unworked)
	if prev := s.status[i.Number]; prev.Reason != reason {
		s.log.Debug("blocked", "issue", i.Number, "reason", reason)
	}
	s.status[i.Number] = IssueState{
		Number: i.Number, Title: i.Title, Action: actWait.String(),
		Started: s.status[i.Number].Started, PR: s.status[i.Number].PR,
		Reason: reason,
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

	v, err := s.gh.Observe(ctx, n, branchName(n))
	if err != nil {
		return err
	}
	doc, err := s.store.load(n)
	if err != nil {
		return err
	}
	if doc.Push != nil {
		head := doc.Ledger.Attempts[doc.Push.Attempt].Head
		landed := v.BranchHead == head || v.PR != nil && v.PR.Head.SHA == head
		if err := s.settlePush(n, landed); err != nil {
			return err
		}
		doc, err = s.store.load(n)
		if err != nil {
			return err
		}
	}
	if v.Issue.State == "open" {
		if doc.Ledger.raised() {
			return s.finishHold(ctx, v.Issue)
		}
		if doc.Ledger.escalated() && v.Issue.HasLabel(labelActionNeeded) {
			if err := s.clearRetiredHold(ctx, v.Issue, doc.Ledger); err != nil {
				return err
			}
		}
	}
	if err := s.publishPending(ctx, n); err != nil {
		return err
	}
	doc, err = s.store.load(n)
	if err != nil {
		return err
	}
	o, err := s.observeIssue(ctx, v, doc)
	if err != nil {
		return err
	}
	// A split marker only schedules a pass. The ledger decides whether
	// to finish that split or merely retry cleanup after its terminal write.
	if last := o.ledger.last(); o.issue.State == "open" && last != nil &&
		(last.Outcome == outcomeReplanned || last.Outcome == outcomeEscalated || last.Outcome == outcomeReleased) &&
		strings.Contains(o.issue.Body, markerPrefix(kindSplit)) {
		if err := s.clearSplitMarker(ctx, n, o.issue.Body); err != nil {
			return err
		}
	}
	if o.pr != nil || len(o.ledger.Attempts) > 0 {
		s.markStarted(n)
	}
	pendingTriage := o.ledger.last()
	if pendingTriage == nil || pendingTriage.Triage == nil || !pendingTriage.Triage.replans() {
		if err := s.showMaintainerMerge(ctx, o); err != nil {
			return err
		}
	}
	act := derive(o, s.cfg.Limits)
	if s.setStatus(o, act, nil) {
		// Waiting and nothing to do are observations; every other step is work.
		level := slog.LevelInfo
		if act.kind == actNone || act.kind == actWait {
			level = slog.LevelDebug
		}
		s.log.Log(ctx, level, "next step", "issue", n, "action", act.kind.String(), "reason", act.reason)
	}

	switch act.kind {
	case actNone, actWait:
		return nil
	case actAskMerge:
		return s.askMerge(ctx, o)
	case actRecordHold:
		return s.recordHold(ctx, n)
	case actRelease:
		return s.release(ctx, o)
	case actEscalate:
		return s.handOver(ctx, o, *act.statement)
	case actUnblock:
		return s.unblock(ctx, o)
	case actTriage:
		return s.start(ctx, o, act, "triage", func(ctx context.Context) error { return s.triageJob(ctx, o, act) })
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
	case actCloseParent:
		return s.closeParent(ctx, o)
	case actOpenPR:
		if a := o.pendingKeptUpdate(); a != nil {
			return s.ensurePR(ctx, o, *a.KeptPRSummary, a.Head)
		}
		return s.ensurePR(ctx, o, "", "")
	case actFileDrafts:
		return s.fileMerged(ctx, o)
	case actImplement:
		return s.start(ctx, o, act, "implement", func(ctx context.Context) error { return s.implementJob(ctx, o, act) })
	case actReview:
		previous := ""
		if o.latestReview != nil {
			previous = o.latestReview.Profile
		}
		profile, err := s.independentProfile(o, config.RoleReviewer, previous)
		if err != nil {
			return s.refuse(ctx, o, config.RoleReviewer, err)
		}
		return s.start(ctx, o, act, "review", func(ctx context.Context) error { return s.review(ctx, o, profile) })
	case actFix:
		return s.start(ctx, o, act, "fix", func(ctx context.Context) error { return s.fixChecksJob(ctx, o, act) })
	case actRebase:
		return s.startFree(ctx, o, act, "rebase", func(ctx context.Context) error { return s.rebaseJob(ctx, o, act) })
	case actRecheck:
		profile, err := s.independentProfile(o, config.RoleRechecker, o.ledger.lastProfile(config.RoleRechecker))
		if err != nil {
			return s.refuse(ctx, o, config.RoleRechecker, err)
		}
		return s.start(ctx, o, act, "recheck", func(ctx context.Context) error { return s.recheck(ctx, o, profile) })
	case actPlan:
		return s.start(ctx, o, act, "plan", func(ctx context.Context) error { return s.planJob(ctx, o) })
	}
	return fmt.Errorf("unhandled action %v", act.kind)
}

// independentProfile picks the profile of a role that judges the pull request's
// head and must differ in family from whoever wrote it.
func (s *Kindling) independentProfile(o observed, role, previous string) (string, error) {
	return shared.SelectIndependent(s.cfg.Roles[role].Profiles, o.ledger.writer(o.pr.Head.SHA), previous, s.family)
}

// refuse hands over an issue whose head role may not judge. A repeat is
// detected by handOver, and the label it adds stops later reconciles.
func (s *Kindling) refuse(ctx context.Context, o observed, role string, problem error) error {
	return s.handOver(ctx, o, fixedStatement(causeIndependence, role, o.pr.Head.SHA, problem.Error()))
}

// start runs a job that holds a slot throughout, if a slot is free and no
// queued issue ranks ahead of this one. An issue that finds no slot waits for
// the next one to free, which requeues every waiting issue; the queue hands
// them out by rank, so the best of them takes the slot. An issue that finds a
// slot while a better one is queued, which happens when that one was requeued
// by the job that freed the slot, goes back to the queue behind it.
func (s *Kindling) start(ctx context.Context, o observed, act action, kind string, run func(context.Context) error) error {
	return s.launch(ctx, o, act, kind, true, run)
}

// startFree runs a job that holds no slot; it takes one only around the agent
// attempts it makes, through withSlot.
func (s *Kindling) startFree(ctx context.Context, o observed, act action, kind string, run func(context.Context) error) error {
	return s.launch(ctx, o, act, kind, false, run)
}

func (s *Kindling) launch(ctx context.Context, o observed, act action, kind string, slot bool, run func(context.Context) error) error {
	n := o.issue.Number

	// The slot is tried under mu, which a finishing job also holds while it frees
	// its slot and takes the waiting issues, so an issue cannot record itself as
	// waiting after the wake-up that would have requeued it.
	s.mu.Lock()
	if s.draining {
		s.mu.Unlock()
		return nil
	}
	if slot {
		// A running job waiting for a slot is started work and is granted the
		// next free one before any issue waiting to start.
		if s.held >= s.cfg.Slots || len(s.claims) > 0 {
			already := s.waiting[n]
			s.waiting[n] = true
			s.mu.Unlock()
			if !already {
				s.log.Debug("no free slot", "issue", n, "job", kind)
			}
			return nil
		}
		if s.queue.anyBefore(n) {
			s.mu.Unlock()
			s.queue.add(n)
			return nil
		}
		s.held++
	}
	j := &job{Kind: kind, Started: time.Now()}
	s.running[n] = j
	s.mu.Unlock()
	s.setStatus(o, act, j)

	s.jobs.Add(1)
	go func() {
		defer s.jobs.Done()
		err := run(ctx)
		if err != nil && ctx.Err() == nil {
			s.log.Error("job failed", "issue", n, "job", kind, "err", err)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.running, n)
		if slot {
			s.held--
			s.grantLocked()
		}
		// A draining kindling takes no further step, so nothing is requeued;
		// the next run reads the issue's state from GitHub and the store.
		if s.draining {
			return
		}
		if err == nil {
			s.queue.add(n)
		}
		// A failed job leaves its issue to the next resync, so a persistent
		// failure such as a broken flake retries once per poll interval
		// instead of in a loop.
		s.requeueWaitingLocked()
	}()
	return nil
}

// claim is a running job's wait for a slot.
type claim struct {
	n       int
	granted chan struct{} // closed, under mu, when the slot is the job's
}

// withSlot runs fn, one agent attempt of the job for issue n, holding a slot.
// The job holds no slot while it waits, so it cannot deadlock against jobs
// that hold one, and it waits even while draining, because a running job
// finishes. The slot is given up when fn returns.
func (s *Kindling) withSlot(ctx context.Context, n int, fn func() error) error {
	c := &claim{n: n, granted: make(chan struct{})}
	s.mu.Lock()
	s.claims = append(s.claims, c)
	s.grantLocked()
	s.mu.Unlock()

	select {
	case <-c.granted:
	case <-ctx.Done():
		s.mu.Lock()
		defer s.mu.Unlock()
		select {
		case <-c.granted: // granted as the hard stop arrived
			s.held--
			s.grantLocked()
		default:
			s.claims = slices.DeleteFunc(s.claims, func(o *claim) bool { return o == c })
		}
		return ctx.Err()
	}
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.held--
		s.grantLocked()
		if !s.draining {
			s.requeueWaitingLocked()
		}
	}()
	return fn()
}

// grantLocked gives free slots to waiting claims, best rank first. It runs
// wherever a slot is freed or a claim is added, so a free slot and a waiting
// claim never coexist, which is also why a queued issue cannot take a slot a
// claim waits for. Lock order: mu, then the queue's lock, then rankMu.
func (s *Kindling) grantLocked() {
	for s.held < s.cfg.Slots && len(s.claims) > 0 {
		best := 0
		for i, c := range s.claims {
			if s.before(c.n, s.claims[best].n) {
				best = i
			}
		}
		c := s.claims[best]
		s.claims = slices.Delete(s.claims, best, best+1)
		s.held++
		close(c.granted)
	}
}

// requeueWaitingLocked hands the issues that found no slot back to the queue.
func (s *Kindling) requeueWaitingLocked() {
	for w := range s.waiting {
		s.queue.add(w)
	}
	s.waiting = map[int]bool{}
}

// observe reads everything derive needs from GitHub and one local issue snapshot.
func (s *Kindling) observe(ctx context.Context, n int) (observed, error) {
	v, err := s.gh.Observe(ctx, n, branchName(n))
	if err != nil {
		return observed{}, err
	}
	doc, err := s.store.load(n)
	if err != nil {
		return observed{}, err
	}
	return s.observeIssue(ctx, v, doc)
}

func (s *Kindling) observeIssue(ctx context.Context, v github.Observation, doc issueDocument) (observed, error) {
	o := observed{issue: v.Issue, branchHead: v.BranchHead, author: config.RoleImplementer}
	if o.issue.HasLabel(s.cfg.Issues.DesignLabel) {
		o.author = config.RoleDesigner
	}
	var err error
	o.ledger = doc.Ledger
	var planned *Attempt
	o.replan, planned = o.ledger.replan()
	switch {
	case o.replan == nil:
		o.plan = doc.latestPlan()
	case planned != nil:
		o.plan = doc.latestPlan(planned.Started)
	}
	o.spawned = o.issue.User.Login == s.self && strings.Contains(o.issue.Body, markerPrefix(kindOrigin))
	pr := v.PR
	switch {
	case pr != nil && pr.Merged:
		o.drafts, o.followUps, o.unassignedDrafts = doc.mergedAuthorDrafts(pr.Head.SHA, o.authorRole())
	case o.design():
		o.drafts = doc.draftsInForce()
	case !o.applyingPlan():
		o.followUps = doc.followUpsInForce()
	}
	if pr == nil || !pr.Merged {
		for _, b := range v.Blockers {
			o.blockedBy = append(o.blockedBy, b.Number)
		}
		// An open ancestor's blockers hold the issue as its own do.
		ancestors, err := s.lineage(ctx, o.issue.Parent, nil)
		if err != nil {
			return o, err
		}
		for _, a := range ancestors {
			for _, b := range a.blockers {
				if !slices.Contains(o.blockedBy, b.Number) {
					o.blockedBy = append(o.blockedBy, b.Number)
				}
			}
		}
	}
	if o.issue.SubIssues.Total > 0 {
		if err := s.observeSubIssues(ctx, &o); err != nil {
			return o, err
		}
	}
	if pr == nil {
		return o, nil
	}
	records := doc.PullRequests[pr.Number]
	o.latestReview = records.latestReview()
	if pr.State != "open" && !pr.Merged {
		return o, nil
	}
	o.pr = pr
	for _, review := range records.Reviews {
		if pr.Merged || !o.applyingPlan() && review.Value.PlanStarted.Equal(o.planScope()) {
			o.reviews = append(o.reviews, review.Value)
		}
	}
	if len(o.reviews) > 0 {
		o.review = &o.reviews[len(o.reviews)-1]
	}
	if pr.Merged {
		return o, nil
	}

	o.conflict = pr.Conflicts()
	if pr.State == "open" {
		if o.behind, err = s.gh.Behind(ctx, s.defaultBranch, pr.Head.SHA); err != nil {
			return o, err
		}
		// Fetched first: against a stale default branch, a change that undoes
		// newer work would not show. An error here stops the merge.
		if err := s.ws.sync(ctx); err != nil {
			return o, err
		}
		if o.own, err = s.ws.changes(ctx, "origin/"+s.defaultBranch, pr.Head.SHA, s.cfg.Self.Paths); err != nil {
			return o, err
		}
	}
	s.observeReady(&o, records.MergeRequests, v.PRComments)
	runs, err := s.gh.Jobs(ctx, pr.Head.SHA)
	if err != nil {
		return o, err
	}
	o.ci, o.ciFailed = summariseCI(runs)
	return o, nil
}

// observeSubIssues reads a parent's sub-issues. Only when none is open does it
// read which closed as not planned carry the maintainer's closing marker,
// since only then does the parent decide, and which open issues those moved
// their requirements to.
func (s *Kindling) observeSubIssues(ctx context.Context, o *observed) error {
	var err error
	if o.subIssues, err = s.gh.SubIssues(ctx, o.issue.Number); err != nil {
		return err
	}
	if slices.ContainsFunc(o.subIssues, func(sub github.Issue) bool { return sub.State == "open" }) {
		return nil
	}
	o.accounted, o.movedOpen = map[int]bool{}, map[int]int{}
	for _, sub := range o.subIssues {
		if sub.StateReason != "not_planned" {
			continue
		}
		comments, err := s.gh.Comments(ctx, sub.Number)
		if err != nil {
			return err
		}
		comments = slices.DeleteFunc(comments, func(c github.Comment) bool {
			_, published := s.store.published.Load(c.ID)
			return published
		})
		closing, err := findMarker[Closing](comments, s.self, kindClosing)
		if err != nil {
			return err
		}
		if closing == nil {
			continue
		}
		o.accounted[sub.Number] = true
		for _, n := range closing.Moved {
			moved, err := s.gh.Issue(ctx, n)
			if err != nil {
				return err
			}
			if moved.State == "open" {
				o.movedOpen[n] = sub.Number
			}
		}
	}
	return nil
}

// closeParent closes a parent whose sub-issues are all done, after a comment
// listing them. A repeat finds the comment by its marker and rewrites it only
// if its text changed, and closing a closed issue changes nothing, so a pass
// after a crash between the two writes only closes the issue. A closed issue
// derives no further step.
func (s *Kindling) closeParent(ctx context.Context, o observed) error {
	var b strings.Builder
	b.WriteString("Every sub-issue is done, so kindling closes this issue:\n\n")
	for _, sub := range o.subIssues {
		fmt.Fprintf(&b, "- #%d %s\n", sub.Number, neutralise(oneLine(sub.Title, 200)))
	}
	n := o.issue.Number
	if err := s.publishClosing(ctx, n, b.String()); err != nil {
		return err
	}
	s.log.Info("closing parent", "issue", n, "sub_issues", len(o.subIssues))
	return s.gh.CloseIssue(ctx, n)
}

// observeReady reads whether the maintainer was asked to merge the head's
// change, and whether they have commented on the PR since.
func (s *Kindling) observeReady(o *observed, requests []displayRecord[ready], prComments []github.Comment) {
	author := o.ledger.authorStarted(o.pr.Head.SHA, o.authorRole())
	for _, r := range requests {
		if !r.Value.Author.Equal(author) || !r.Value.PlanStarted.Equal(o.planScope()) {
			continue
		}
		o.ready = true
		o.asked = slices.ContainsFunc(prComments, func(later github.Comment) bool {
			return s.admitted(later) && later.CreatedAt.After(r.Display.CreatedAt) && later.CreatedAt.After(author)
		})
	}
}

// showMaintainerMerge makes the PR's label agree with its changed paths. Both
// writes are already-set safe. A held issue is left alone.
func (s *Kindling) showMaintainerMerge(ctx context.Context, o observed) error {
	if o.issue.State != "open" || o.issue.HasLabel(labelActionNeeded) || o.pr == nil || o.pr.State != "open" {
		return nil
	}
	labelled := o.pr.HasLabel(labelMaintainerMerge)
	switch {
	case len(o.own) > 0 && !labelled:
		return s.gh.AddLabel(ctx, o.pr.Number, labelMaintainerMerge)
	case len(o.own) == 0 && labelled:
		return s.gh.RemoveLabel(ctx, o.pr.Number, labelMaintainerMerge)
	}
	return nil
}

// askMerge takes the PR out of draft and asks the maintainer to merge it, with
// a new comment so that they are notified. derive calls for it only while the
// store holds no merge request for the head's change, which detects a repeat. The
// comment names no head, so it stays true across rebases.
func (s *Kindling) askMerge(ctx context.Context, o observed) error {
	if o.pr.Draft {
		if err := s.gh.MarkReady(ctx, o.pr.Number); err != nil {
			return err
		}
	}
	request := ready{Author: o.ledger.authorStarted(o.pr.Head.SHA, o.authorRole()), PlanStarted: o.planScope()}
	// A design change is merged unreviewed, so there is no reviewer to name.
	approval := "not reviewed, as a design change"
	if !o.design() && o.review != nil {
		approval = "approved by `" + o.review.Profile + "`"
	}
	paths := make([]string, len(o.own))
	for i, p := range o.own {
		paths[i] = "`" + neutralise(p) + "`"
	}
	merge := fmt.Sprintf("Kindling closes #%d after the merge, once the issues the change drafts are filed.", o.issue.Number)
	body := fmt.Sprintf(`**This pull request changes kindling and is ready for you to merge.** It is approved by `+"`%s`"+` and green. It changes these paths of kindling's own: %s.

Kindling runs outside the sandbox with your sign-in, so it never merges a change to itself. It acts as you on GitHub, so GitHub offers you no approving review here: your merge is the approval. Kindling keeps this pull request rebased, checked and reviewed until you merge it, and will not post this again when it only rebases.

To accept it, squash-merge it:

    gh pr merge %d --repo %s --squash

%s For the change to take effect, stop kindling, rebuild it from the merged default branch as `+"`kindling/README.md`"+` says under "Running it", and start it again. To have it changed instead, say what to change in a comment on this pull request: any comment of yours here after this one is taken as a change request.`, approval, strings.Join(paths, ", "), o.pr.Number, s.cfg.Repo, merge)
	s.log.Info("ready for the maintainer to merge", "issue", o.issue.Number, "pr", o.pr.Number)
	return s.recordDisplay(ctx, o.issue.Number, func(d *issueDocument) {
		d.editPR(o.pr.Number, func(p *pullRequestRecords) {
			addRecord(&p.MergeRequests, request, o.pr.Number, keyMarker(kindReady, request.key()), body)
		})
	})
}

func (s *Kindling) openBlockers(ctx context.Context, n int) ([]github.Issue, error) {
	blockers, err := s.gh.BlockedBy(ctx, n)
	return slices.DeleteFunc(blockers, func(b github.Issue) bool { return b.State != "open" }), err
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
	return s.editLedger(ctx, n, func(l *Ledger) {
		// A retry of a completed triage contributes exactly one set of credits.
		if a.Replan != nil && slices.ContainsFunc(l.Attempts, func(prior Attempt) bool {
			return prior.Replan != nil && prior.Replan.TriageStarted.Equal(a.Replan.TriageStarted)
		}) {
			return
		}
		l.Attempts = append(l.Attempts, a)
	})
}

// editLedger applies an edit to the latest issue document before displaying it.
func (s *Kindling) editLedger(ctx context.Context, n int, edit func(*Ledger)) error {
	return s.recordDisplay(ctx, n, func(d *issueDocument) {
		edit(&d.Ledger)
		d.showLedger(n)
	})
}

// stateBlocked updates the singleton triage display at its recorded address.
func (s *Kindling) stateBlocked(ctx context.Context, n int, text string) error {
	marker, err := encodeMarker(kindBlocked, struct{}{})
	if err != nil {
		return err
	}
	return s.recordDisplay(ctx, n, func(d *issueDocument) {
		setDisplay(&d.Blocked, n, marker, text)
	})
}

// setStatus records an issue's next step and reports whether it differs from
// the last one recorded, which is when it is worth logging.
func (s *Kindling) setStatus(o observed, act action, j *job) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, seen := s.status[o.issue.Number]
	var last string
	var lastAt time.Time
	if a := o.ledger.last(); a != nil {
		last, lastAt = a.Role+" "+a.Outcome, a.Started
		if d, _, _ := strings.Cut(strings.TrimSpace(a.Detail), "\n"); d != "" {
			last += ": " + d
		}
	}
	changed := !seen || prev.Action != act.kind.String() || prev.Reason != act.reason
	s.status[o.issue.Number] = IssueState{
		Number: o.issue.Number, Title: o.issue.Title, Action: act.kind.String(), Reason: act.reason,
		Started: o.pr != nil || len(o.ledger.Attempts) > 0, PR: prNumber(o.pr),
		Spend: o.ledger.totalSpend(), Job: j, Updated: time.Now(), Last: last, LastAt: lastAt,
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
		case st.Action == actNone.String() && st.Reason != reasonActionNeeded:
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
	s.log.Info(msg, "blocked", blocked, "waiting", len(waiting))
	if len(waiting) > 0 {
		s.log.Debug("waiting on", "issues", strings.Join(waiting, "; "))
	}
}

// Status is the API's view of kindling.
type Status struct {
	Repo      string       `json:"repo"`
	Slots     int          `json:"slots"`
	SlotsUsed int          `json:"slots_used"`
	Draining  bool         `json:"draining"`
	Synced    bool         `json:"synced"` // the first resync is done and its issues are reconciled
	Issues    []IssueState `json:"issues"`
	Epics     []EpicState  `json:"epics"`
	Reports   []Report     `json:"reports"`
}

func (s *Kindling) snapshot() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{Repo: s.cfg.Repo, Slots: s.cfg.Slots, SlotsUsed: s.held, Draining: s.draining, Synced: s.synced}
	st.Epics, st.Reports = slices.Clone(s.epics), slices.Clone(s.reports)
	for _, is := range s.status {
		if j := s.running[is.Number]; j != nil {
			// A copy, because the job keeps changing after the lock is released.
			c := *j
			is.Job = &c
		} else {
			is.Job = nil
		}
		is.Epic = s.epicOf[is.Number]
		st.Issues = append(st.Issues, is)
	}
	// Issues with a step to take come first, in the order they take slots; the
	// rest follow by number.
	idle := func(is IssueState) bool { return is.Action == actNone.String() || is.Action == actWait.String() }
	sort.Slice(st.Issues, func(i, j int) bool {
		a, b := st.Issues[i], st.Issues[j]
		if idle(a) || idle(b) {
			return !idle(a) || (idle(b) && a.Number < b.Number)
		}
		return s.before(a.Number, b.Number)
	})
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

// queue is a set of issue numbers handed out best first by before: adding a
// queued issue again does nothing.
type queue struct {
	mu     sync.Mutex
	items  []int
	set    map[int]bool
	ready  chan struct{}
	before func(a, b int) bool
}

func newQueue(before func(a, b int) bool) *queue {
	return &queue{set: map[int]bool{}, ready: make(chan struct{}, 1), before: before}
}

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

// anyBefore reports whether a queued issue ranks ahead of n.
func (q *queue) anyBefore(n int) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.ContainsFunc(q.items, func(m int) bool { return q.before(m, n) })
}

func (q *queue) get(ctx context.Context) (int, bool) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			best := 0
			for i := range q.items {
				if q.before(q.items[i], q.items[best]) {
					best = i
				}
			}
			n := q.items[best]
			q.items = slices.Delete(q.items, best, best+1)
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

func prNumber(pr *github.PR) int {
	if pr == nil {
		return 0
	}
	return pr.Number
}
