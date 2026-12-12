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
	"sync/atomic"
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
	cfg             *atomic.Pointer[config.Config] // replaced by Reload; read through config
	gh              *github.Client
	store           *issueStore
	ws              *workspace
	harnesses       map[string]agent.Harness
	log             *slog.Logger
	CA              string   // pinned certificate bundle from the installation
	shells          sync.Map // Git tree to *shellRealization

	self          string   // the gh user kindling acts as
	trusted       []string // configured trusted logins
	authors       []string // self and trusted logins, for admission and own markers
	defaultBranch string
	// mainHandled is the default-branch head whose failure has an issue. Only
	// the resync loop reads or writes it.
	mainHandled string
	tracker     *tracker.Server

	queue *queue

	jobs      sync.WaitGroup // jobs in flight, awaited before Run returns
	drainOnce sync.Once
	drained   chan struct{} // closed by Drain

	mu       sync.Mutex
	draining bool               // set by Drain
	running  map[int]*job       // runtime state: jobs in flight, lost on restart
	status   map[int]IssueState // the last decision per issue, for the API
	merged   map[int]Ledger     // issues observed merged during this process
	waiting  map[int]bool       // fresh jobs that requested a slot and are waiting
	selected map[int]bool       // the last successful resync
	holders  map[int]*slotHolder
	held     int      // slots held by agent attempts, at most cfg.Slots
	claims   []*claim // running jobs waiting for a slot
	idle     string   // the idle summary last logged, or "" while there is work

	buildMu      sync.Mutex // serializes resolution without blocking status reads
	built        string     // build commit, guarded by buildMu
	builtTree    string     // packaged source tree, fixed at startup
	buildWarning string     // identity problem shown in status, guarded by mu
	behind       string     // warning for the current default-branch head
	behindLogged string     // default-branch head last warned about

	// listed is each ready issue's fingerprint as the last resync read it, and
	// seen its fingerprint when it was last reconciled without error. swept is
	// when a resync last queued every ready issue.
	listed map[int]string
	seen   map[int]string
	swept  time.Time

	// lane holds the open pull request of every issue as its last reconcile saw
	// it, and capped the issues a first implementation is held back from by the
	// cap on open pull requests. Both are runtime state rebuilt by reconciling.
	lane   map[int]laneEntry
	capped map[int]bool

	// awaiting holds the issues the first resync queued that are not yet
	// reconciled, nil until that resync has chosen them; synced is true once it
	// is done and every one of them has been reconciled.
	awaiting map[int]bool
	synced   bool

	// epicOf, epics and reports are what the last resync found about epics.
	epicOf  map[int]int // an issue to its nearest open epic ancestor
	epics   []EpicState
	reports []Report

	stalls        stallReport       // the last complete dependency report
	loggedStalls  map[string]string // rendered warnings by issue or cycle identity
	stalledLogged bool

	resyncMu sync.Mutex // serializes graph reads through publication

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
	Role     string `json:"role,omitempty"`
	Profile  string `json:"profile,omitempty"`
	attempts []time.Time
}

// noteAttempt records the current role for status and remembers the job's
// checkpoint identities. A nil attempt clears the status between turns.
func (s *Kindling) noteAttempt(n int, a *Attempt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.running[n]; j != nil {
		if a == nil {
			j.Role, j.Profile = "", ""
			return
		}
		j.Role, j.Profile = a.Role, a.Profile
		if !slices.ContainsFunc(j.attempts, a.Started.Equal) {
			j.attempts = append(j.attempts, a.Started)
		}
	}
}

// IssueState is what the API reports for one issue.
type IssueState struct {
	architecture ArchitectureStats
	Number       int `json:"number"`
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
		cfg:          holding(cfg),
		gh:           gh,
		store:        newIssueStore(cfg.StateDir),
		ws:           &workspace{root: cfg.StateDir, repo: cfg.Repo, token: gh.Token},
		harnesses:    harnesses,
		log:          log,
		drained:      make(chan struct{}),
		running:      map[int]*job{},
		status:       map[int]IssueState{},
		waiting:      map[int]bool{},
		holders:      map[int]*slotHolder{},
		seen:         map[int]string{},
		loggedStalls: map[string]string{},
	}
	s.queue = newQueue(s.before)
	s.review, s.recheck = s.reviewJob, s.recheckJob
	s.built, s.builtTree = readBuildIdentity()
	if s.built == "" && s.builtTree == "" {
		s.setBuildWarning(noBuildIdentity)
	}
	return s
}

func holding(cfg *config.Config) *atomic.Pointer[config.Config] {
	p := &atomic.Pointer[config.Config]{}
	p.Store(cfg)
	return p
}

// config returns the configuration in force. A job that reads it more than
// once may see a reload between the reads, so one decision can combine two
// versions of the file; every version is valid on its own.
func (s *Kindling) config() *config.Config {
	return s.cfg.Load()
}

// Reload replaces the configuration with what its file now says. The next
// decision of every loop and job reads it; a running harness attempt keeps the
// profile, instructions and timeout it started with. The repository, state
// directory, GitHub settings and harnesses are fixed at startup. A file that
// changes them is refused and the configuration in force stays.
func (s *Kindling) Reload() error {
	cur := s.config()
	next, err := config.Load(cur.Path, agent.Known())
	if err != nil {
		return err
	}
	if next.Repo != cur.Repo || next.StateDir != cur.StateDir ||
		next.GitHub.AppID != cur.GitHub.AppID || next.GitHub.PrivateKey != cur.GitHub.PrivateKey ||
		!slices.Equal(next.GitHub.Trusted, cur.GitHub.Trusted) || !maps.Equal(next.Harnesses, cur.Harnesses) {
		return errors.New("repo, state_dir, github.app_id, github.private_key, github.trusted and harnesses change only with a restart")
	}
	for _, h := range next.UsedHarnesses() {
		if s.harnesses[h] == nil {
			return fmt.Errorf("harness %s is not running; using it needs a restart", h)
		}
	}

	s.mu.Lock()
	active := s.config().Self
	if !slices.Equal(active.Sources, next.Self.Sources) || !slices.Equal(active.Rebuild, next.Self.Rebuild) {
		s.behind = ""
	}
	s.cfg.Store(next)
	// Labels, limits and roles may have changed what is selected and what
	// each ready issue's next step is, so the next resync looks at all of them.
	s.swept = time.Time{}
	s.grantLocked() // slots may have grown
	s.mu.Unlock()
	s.log.Info("configuration reloaded", "file", cur.Path)
	return nil
}

// checkBuild runs in resync order so a head is compared and reported once per
// observation even when several refreshes arrive together.
func (s *Kindling) checkBuild(ctx context.Context) error {
	cfg := s.config()
	if len(cfg.Self.Sources) == 0 {
		return nil
	}
	built, err := s.syncBuild(ctx)
	if err != nil || built == "" {
		return err
	}
	head, err := s.ws.git(ctx, s.ws.mirror(), nil, "rev-parse", "origin/"+s.defaultBranch)
	if err != nil {
		return err
	}
	differs, err := s.ws.differs(ctx, built, head, cfg.Self.Sources)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Reload clears stale status. Publish the comparison only if its
	// configuration is still active.
	if s.config() != cfg {
		return nil
	}
	if !differs {
		s.behind = ""
		return nil
	}
	s.behind = fmt.Sprintf("default branch %s holds changes under self.sources that this build (%s) lacks; to run them:",
		shortSHA(head), shortSHA(built)) + indentedRebuild(strings.Join(cfg.Self.Rebuild, "\n"))
	if head != s.behindLogged {
		s.log.Warn(s.behind)
		s.behindLogged = head
	}
	return nil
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

// Drain stops admission and resync. Admitted jobs can still take slots to
// finish, and Run returns once they have. Repeating Drain does nothing.
func (s *Kindling) Drain() {
	s.drainOnce.Do(func() {
		s.mu.Lock()
		s.draining = true
		s.grantLocked()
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

// openStore holds the process lock from recovery until the caller closes it.
func (s *Kindling) openStore() (*os.File, []int, error) {
	lock, err := lockState(s.config().StateDir)
	if err != nil {
		return nil, nil, err
	}
	created, imported, err := s.store.create(s.config().Repo)
	if err != nil {
		_ = s.store.close()
		_ = lock.Close()
		return nil, nil, err
	}
	if imported != 0 {
		s.log.Info("imported the JSON store", "path", s.store.path, "documents", imported, "moved", s.store.legacy+legacyArchiveSuffix)
	} else if created {
		s.log.Info("created an empty store", "path", s.store.path)
	}
	pending, err := s.store.open(s.config().Repo)
	if err != nil {
		_ = s.store.close()
		_ = lock.Close()
		return nil, nil, err
	}
	return lock, pending, nil
}

func admittedAuthors(self string, trusted []string) []string {
	authors := make([]string, 1, 1+len(trusted))
	authors[0] = self
	for _, login := range trusted {
		if !slices.Contains(authors, login) {
			authors = append(authors, login)
		}
	}
	return authors
}

// Run reconciles until ctx is cancelled or Drain is called. ctx is the hard
// stop: it is the context of every job, so cancelling it kills them. Drain lets
// them finish. One kindling per state directory: the
// lock file holds a flock for the process's lifetime, so a second kindling fails
// to start instead of doubling every side effect.
func (s *Kindling) Run(ctx context.Context) error {
	lock, pending, err := s.openStore()
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }() // releases the flock
	defer func() { _ = s.store.close() }()
	// With the state lock held, all roots from previous daemon runs are stale.
	if err := os.RemoveAll(s.profilesDir()); err != nil {
		return err
	}

	account, err := s.gh.Self(ctx)
	if err != nil {
		return err
	}
	s.ws.ident = account
	s.self = account.Login
	cfg := s.config()
	s.trusted = cfg.GitHub.Trusted
	s.authors = admittedAuthors(s.self, s.trusted)
	s.publishInterruptedLedgers(ctx, pending)
	if s.defaultBranch, err = s.gh.DefaultBranch(ctx); err != nil {
		return err
	}
	if err := s.ws.sync(ctx); err != nil {
		return err
	}
	s.log.Info("kindling started", "repo", s.config().Repo, "as", s.self, "account_id", account.ID, "labels", s.config().Issues.Labels, "slots", s.config().Slots)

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
		if err := s.reconcileListed(ctx, n); err != nil && ctx.Err() == nil {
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
			return nil // Next startup owns cleanup when a job might still use a root.
		}
	}
	s.log.Info("kindling stopped")
	if s.config().StateDir == "" {
		return nil
	}
	return os.RemoveAll(s.profilesDir())
}

func (s *Kindling) resyncLoop(ctx context.Context) {
	t := time.NewTicker(s.config().PollInterval.Duration)
	defer t.Stop()
	for {
		// Before the resync, so that the issue it files is queued by it.
		if err := s.watchDefaultBranch(ctx); err != nil && ctx.Err() == nil {
			s.log.Error("watch the default branch", "err", err)
		}
		s.resync(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		t.Reset(s.config().PollInterval.Duration)
	}
}

// resync queues every selected issue. The queue deduplicates, so a resync
// during a burst of job completions adds no work.
func (s *Kindling) resync(ctx context.Context) {
	// Keep poll, triage and manual refreshes in graph-read order so eviction
	// cannot use an older graph after a newer one has been published.
	s.resyncMu.Lock()
	defer s.resyncMu.Unlock()
	if ctx.Err() != nil {
		return
	}

	issues, blockersOf, err := s.gh.OpenIssueGraph(ctx, nil)
	if err != nil && ctx.Err() != nil {
		return // interrupted by the drain or the hard stop
	}
	if err != nil {
		s.log.Error("list issues", "err", err)
		return
	}
	if err := s.checkBuild(ctx); err != nil {
		s.log.Warn("check running build", "err", err)
	}
	prs, err := s.gh.OpenPRs(ctx)
	if err != nil {
		s.log.Error("list pull requests", "err", err)
		return
	}
	openPR := map[int]*github.PR{}
	closedPRs, err := s.gh.RecentClosedPRs(ctx)
	if err != nil {
		s.log.Error("list recent closed pull requests", "err", err)
	}
	for _, p := range prs {
		if n, ok := branchIssue(p.Head.Ref); ok {
			openPR[n] = &p
		}
	}
	withPR := make(map[int]bool, len(openPR))
	for n := range openPR {
		withPR[n] = true
	}
	if err := s.keepEpics(ctx, withPR); err != nil {
		s.log.Error("keep epics", "err", err)
	}

	lineages := map[int]ancestor{}
	for _, i := range issues {
		lineages[i.Number] = ancestor{i, blockersOf[i.Number]}
	}
	blockedBy := map[int][]int{}
	ancestorsOf := map[int][]ancestor{}
	inherited := map[int]bool{}
	unreadableLineage := map[int]bool{}
	for _, i := range issues {
		n := i.Number
		ancestors, err := s.lineage(ctx, i.Parent, lineages)
		if err != nil {
			s.log.Error("read parents", "issue", n, "err", err)
			unreadableLineage[n] = true
		}
		ancestorsOf[n] = ancestors
		blockers := slices.Clone(blockersOf[n])
		for _, a := range ancestors {
			for _, b := range a.blockers {
				if !slices.ContainsFunc(blockers, func(o github.Issue) bool { return o.ID == b.ID }) {
					blockers = append(blockers, b)
					inherited[n] = true
				}
			}
		}
		blockersOf[n] = blockers
		for _, b := range blockers {
			// An external blocker can share a number with a local issue.
			if local, ok := lineages[b.Number]; ok && local.issue.ID == b.ID && local.issue.State == "open" {
				blockedBy[n] = append(blockedBy[n], b.Number)
			}
		}
	}

	epicOf := map[int]int{}
	for n, ancestors := range ancestorsOf {
		for _, a := range ancestors {
			if isEpic(a.issue) && s.selects(a.issue) {
				epicOf[n] = a.issue.Number
				break
			}
		}
	}

	selected := map[int]bool{}
	var chosen []github.Issue
	pick := func(i github.Issue) {
		if !selected[i.Number] && !unreadableLineage[i.Number] && s.selects(i) {
			selected[i.Number] = true
			chosen = append(chosen, i)
		}
	}
	for _, i := range issues {
		if s.selectsIndependently(i) {
			pick(i)
		}
	}
	// Designs, spikes and parents that block selected work join the selection. Open
	// ancestors join so they can report their sub-issues and close.
	for k := 0; k < len(chosen); k++ {
		i := chosen[k]
		for _, n := range blockedBy[i.Number] {
			b := lineages[n].issue
			if b.HasLabel(s.config().Issues.DesignLabel) || b.HasLabel(s.config().Issues.SpikeLabel) || isParent(b) {
				pick(b)
			}
		}
		for _, a := range ancestorsOf[i.Number] {
			pick(a.issue)
		}
	}

	localByNumber := make(map[int]github.Issue, len(issues))
	for _, i := range issues {
		localByNumber[i.Number] = lineages[i.Number].issue
	}
	// Recovery revisits merged pull requests whose issues may have closed
	// early. The store detects completion from a published closing account
	// or a legacy account already verified for the PR.
	var recovery []int
	for _, pr := range closedPRs {
		n, ok := branchIssue(pr.Head.Ref)
		if !pr.Merged || !ok {
			continue
		}
		if _, open := localByNumber[n]; open {
			continue
		}
		doc, err := s.store.load(n)
		if err != nil {
			s.log.Error("read issue state", "issue", n, "err", err)
			continue
		}
		if doc.Closing != nil {
			if !doc.Closing.Pending {
				continue
			}
		} else if doc.PullRequests[pr.Number].LegacyClosingRecorded {
			continue
		}
		recovery = append(recovery, n)
	}
	s.mu.Lock()
	running := make(map[int]bool, len(s.running))
	for n := range s.running {
		running[n] = true
	}
	s.mu.Unlock()
	report := s.stallsOf(chosen, localByNumber, blockersOf, selected, openPR, running)

	ready := map[int]bool{}
	subIssuesOf := map[int][]github.Issue{} // read once per resync
	for _, i := range chosen {
		n := i.Number
		if idleUntilUnblocked(i, withPR[n], inherited[n]) {
			doc, err := s.store.load(n)
			if err != nil {
				s.log.Error("read issue state", "issue", n, "err", err)
			} else if doc.Push == nil && !doc.Ledger.raised() && !doc.Ledger.escalated() {
				blockers := blockersOf[n]
				s.setBlocked(i, blockers, s.unworkedSubIssues(ctx, blockers, subIssuesOf, selected), report.reasons)
				continue
			}
		}
		ready[n] = true
	}
	// Ranked before anything is queued, so the queue never orders by stale keys.
	keys := rankKeys(issues, selected, withPR, withSubIssueEdges(blockedBy, issues, func(n int) bool {
		p, ok := lineages[n]
		return ok && p.issue.State == "open" && isParent(p.issue)
	}))
	if ctx.Err() != nil {
		return
	}
	// awaitFirstSync must run before any issue is queued, so the first
	// sync is never reported done while a queued issue is unawaited.
	var readyIssues []github.Issue
	for _, i := range chosen {
		if ready[i.Number] {
			readyIssues = append(readyIssues, i)
		}
	}
	s.awaitFirstSync(readyIssues)
	s.mu.Lock()
	s.setRanksLocked(keys)
	s.selected = selected
	s.epicOf = epicOf
	if len(unreadableLineage) == 0 {
		s.recordStalls(report)
	}
	maps.DeleteFunc(s.lane, func(n int, _ laneEntry) bool { return !withPR[n] })
	maps.DeleteFunc(s.waiting, func(n int, _ bool) bool {
		i := lineages[n].issue
		return !ready[n] || held(i, openPR[n]) ||
			((i.HasLabel(s.config().Issues.DesignLabel) || i.HasLabel(s.config().Issues.SpikeLabel)) && len(blockersOf[n]) > 0)
	})
	sweep := time.Since(s.swept) >= sweepInterval
	if sweep {
		s.swept = time.Now()
	}
	s.listed = map[int]string{}
	for n := range ready {
		i := lineages[n].issue
		s.listed[n] = fingerprint(i, blockersOf[n])
		if sweep || withPR[n] || s.capped[n] || isParent(i) || s.seen[n] != s.listed[n] {
			s.queue.add(n)
		}
	}
	for _, n := range recovery {
		selected[n] = true
		s.queue.add(n)
	}
	s.grantLocked()
	s.mu.Unlock()

	s.finishUnselected(selected)
	// The main loop checks for idleness only after reconciling.
	if len(ready) == 0 && s.queue.len() == 0 {
		s.logIfIdle()
	}
}

// sweepInterval bounds how long a ready issue goes unreconciled when nothing
// the resync reads of it changed. Its next step can still change without that:
// a wait that ends with time, or a change GitHub records elsewhere.
const sweepInterval = 15 * time.Minute

// fingerprint is what the resync reads of an issue that its next step can
// depend on: GitHub's update time, which moves on any change to the issue,
// a comment included, and its open blockers, whose closing does not move it.
func fingerprint(i github.Issue, blockers []github.Issue) string {
	ids := make([]int64, 0, len(blockers))
	for _, b := range blockers {
		ids = append(ids, b.ID)
	}
	slices.Sort(ids)
	return fmt.Sprint(i.UpdatedAt.UnixNano(), ids)
}

// reconcileListed reconciles issue n and, when that succeeds, records the
// fingerprint the resync had listed before it began, so a later resync can
// skip n until something changes. A pull request, sub-issues, a job and the
// sweep reconcile it regardless. A failed reconcile records nothing, so the
// next resync retries it.
func (s *Kindling) reconcileListed(ctx context.Context, n int) error {
	s.mu.Lock()
	fp, listed := s.listed[n]
	s.mu.Unlock()
	if err := s.reconcile(ctx, n); err != nil {
		return err
	}
	if listed {
		s.mu.Lock()
		s.seen[n] = fp
		s.mu.Unlock()
	}
	return nil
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
// GitHub only to wait again. An issue with a pull request is always
// reconciled so it can take steps that do not need agent admission.
// A held issue is reconciled too, so that its hold is recorded.
// inherited says an open epic above the issue has a blocker that holds it,
// which its own count does not show. A parent (an epic with a sub-issue) is
// always reconciled, because its status and its closing are derived from its
// sub-issues and not from its blockers; any other issue with sub-issues idles
// on its blockers like one without. A split
// marker schedules recovery until the ledger records completion or refusal.
func idleUntilUnblocked(i github.Issue, hasPR, inherited bool) bool {
	blocked := i.Dependencies.BlockedBy > 0 || inherited
	return blocked && !strings.Contains(i.Body, markerPrefix(kindSplit)) && !strings.Contains(i.Body, markerPrefix(kindClosingPending)) && !isParent(i) && !hasPR && !i.HasLabel(labelActionNeeded)
}

// ancestor is an issue read by the lineage walk, with its open blockers.
type ancestor struct {
	issue    github.Issue
	blockers []github.Issue
}

// lineage returns the open epics above an issue whose parent is n, nearest
// first, with their open blockers; n is 0 for an issue with no parent. The walk
// follows parent links through every issue, open or closed, epic or not, but
// only an open epic is returned, so only its blockers hold the issue. memo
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
		if a.issue.State == "open" && isEpic(a.issue) {
			found = append(found, a)
		}
		n = a.issue.Parent
	}
	return found, nil
}

// withSubIssueEdges adds to blockedBy, for each issue whose parent is one (as
// parent reports), that the parent waits on it. What waits on a parent then
// counts as waiting on its open sub-issues, so they rank by it. An issue that
// is not a parent does not wait on its sub-issues. blockedBy is not modified.
func withSubIssueEdges(blockedBy map[int][]int, issues []github.Issue, parent func(n int) bool) map[int][]int {
	edges := maps.Clone(blockedBy)
	for _, i := range issues {
		if i.Parent != 0 && parent(i.Parent) {
			edges[i.Parent] = append(slices.Clone(edges[i.Parent]), i.Number)
		}
	}
	return edges
}

// unworkedSubIssues maps each parent among blockers to its open sub-issues that
// kindling will never work, which is what keeps the parent from closing. cache
// holds the sub-issues already read, by parent.
func (s *Kindling) unworkedSubIssues(ctx context.Context, blockers []github.Issue, cache map[int][]github.Issue, selected map[int]bool) map[int][]github.Issue {
	unworked := map[int][]github.Issue{}
	for _, b := range blockers {
		if !isParent(b) {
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
		unworked[b.Number] = slices.DeleteFunc(slices.Clone(subs), func(sub github.Issue) bool {
			return sub.State != "open" || isParent(sub) || selected[sub.Number]
		})
	}
	return unworked
}

// blockedReason says what an issue waits on: its blockers, and for a blocker
// that is a parent, the open sub-issues that kindling will never work.
func blockedReason(i github.Issue, blockers []github.Issue, unworked map[int][]github.Issue, reasons map[int64]string) string {
	if len(blockers) == 0 {
		return fmt.Sprintf("blocked by %d open issues", i.Dependencies.BlockedBy)
	}
	names := make([]string, len(blockers))
	for k, b := range blockers {
		names[k] = fmt.Sprintf("#%d (%s)", b.Number, b.Title)
		if reason := reasons[b.ID]; reason != "" {
			names[k] += ", not worked: " + reason
		}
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

func (s *Kindling) setBlocked(i github.Issue, blockers []github.Issue, unworked map[int][]github.Issue, reasons map[int64]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running[i.Number] != nil {
		return
	}
	reason := blockedReason(i, blockers, unworked, reasons)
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

// selectsIndependently applies the configured labels to ordinary work.
func (s *Kindling) selectsIndependently(i github.Issue) bool {
	if i.HasLabel(s.config().Issues.SpikeLabel) {
		return false
	}
	if i.HasLabel(s.config().Issues.DesignLabel) {
		return explicitPriority(i) != unprioritised
	}
	return !slices.ContainsFunc(s.config().Issues.Labels, func(l string) bool { return !i.HasLabel(l) })
}

// selects applies admission to both ordinary work and selection exceptions.
func (s *Kindling) selects(i github.Issue) bool {
	_, out := s.inadmissible(i)
	return !out
}

// reconcile takes at most one step for an issue. It never waits on a job: a
// job runs in its own goroutine and requeues the issue when it ends.
func (s *Kindling) reconcile(ctx context.Context, n int) error {
	requestedSlot := false
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !requestedSlot {
			delete(s.waiting, n)
		}
		s.queue.done(n)
		s.grantLocked()
	}()

	s.mu.Lock()
	selected := s.selected
	if s.running[n] != nil || (selected != nil && !selected[n]) {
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
	if v.Issue.State == "open" && doc.Ledger.raised() {
		return s.finishHold(ctx, v.Issue, v.PR)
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
	if selected != nil && !s.selects(o.issue) {
		return nil
	}
	if err := s.recoverArchitectureRecords(ctx, o, doc); err != nil {
		return err
	}
	// Finish an interrupted handoff even when the source has already closed.
	if o.unfinishedFiling() && o.ledger.raised() {
		return s.finishHold(ctx, o.issue, o.pr)
	}
	// A split marker only schedules a pass. The ledger decides whether
	// to finish that split or merely retry cleanup after its terminal write.
	if last := o.ledger.last(); o.issue.State == "open" && last != nil &&
		(last.Outcome == outcomeReplanned || last.Outcome == outcomeRefused || last.Outcome == outcomeEscalated || last.Outcome == outcomeReleased) &&
		strings.Contains(o.issue.Body, markerPrefix(kindSplit)) {
		if err := s.clearSplitMarker(ctx, n, o.issue.Body); err != nil {
			return err
		}
	}
	if o.pr != nil || len(o.ledger.Attempts) > 0 {
		s.markStarted(n)
	}
	pendingTriage := o.ledger.last()
	if decision, _ := o.pendingClosure(); decision == nil &&
		(pendingTriage == nil || pendingTriage.Triage == nil || !pendingTriage.Triage.replans()) {
		if err := s.showMaintainerMerge(ctx, o); err != nil {
			return err
		}
	}
	s.noteLane(&o)
	act := derive(o, s.config().Limits)
	if (o.design() || o.spike()) && len(o.blockedBy) > 0 {
		switch act.kind {
		case actImplement, actFix, actRebase, actTriage, actPlan, actReview, actRecheck:
			act = action{kind: actWait, reason: "blocked by " + issueRefs(o.blockedBy)}
		}
	}
	capWait, atLimit := atCap(o, s.config().Limits)
	s.mu.Lock()
	if atLimit && o.pr == nil && act == capWait {
		if s.capped == nil {
			s.capped = map[int]bool{}
		}
		s.capped[n] = true
	} else {
		delete(s.capped, n)
	}
	s.mu.Unlock()
	if s.setStatus(o, act, nil) {
		// Waiting and nothing to do are observations; every other step is work.
		level := slog.LevelInfo
		if act.kind == actNone || act.kind == actWait {
			level = slog.LevelDebug
		}
		s.log.Log(ctx, level, "next step", "issue", n, "action", act.kind.String(), "reason", act.reason)
	}

	start := func(kind string, run func(context.Context) error) error {
		requestedSlot = true
		return s.start(ctx, o, act, kind, run)
	}
	hold := func(st Statement) error {
		if !s.diagnosable(o, st.Cause) {
			return s.handOver(ctx, o, st)
		}
		requestedSlot = true
		diagnose := action{kind: actDiagnose, reason: "find the cause: " + act.reason}
		return s.start(ctx, o, diagnose, "diagnosis", func(ctx context.Context) error { return s.diagnoseJob(ctx, o, st) })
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
		return hold(*act.statement)
	case actUnblock:
		return s.unblock(ctx, o)
	case actAssessClosure:
		return s.start(ctx, o, act, "closure designer", func(ctx context.Context) error { return s.assessClosure(ctx, o) })
	case actApplyClosure:
		return s.applyClosure(ctx, o)
	case actTriage:
		return start("triage", func(ctx context.Context) error { return s.triageJob(ctx, o, act) })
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
		s.requeueAfterMerge(n)
		return nil
	case actQueue:
		if o.pr.Draft {
			if err := s.gh.MarkReady(ctx, o.pr.Number); err != nil {
				return err
			}
		}
		// Enqueue inline like a merge so GitHub receives PRs in reconcile order.
		// This pass read isInMergeQueue as false. After a lost response the
		// next pass reads it as true, and GitHub refuses a duplicate entry.
		if err := s.gh.Enqueue(ctx, o.pr.Number, o.pr.Head.SHA); err != nil {
			return err
		}
		s.log.Info("queued", "issue", n, "pr", o.pr.Number, "head", shortSHA(o.pr.Head.SHA))
		return nil
	case actCloseParent:
		return s.closeParent(ctx, o)
	case actCloseMet:
		return s.closeMet(ctx, o)
	case actOpenPR:
		if a := o.pendingKeptUpdate(); a != nil {
			return s.ensurePR(ctx, o, *a.KeptPRSummary, a.Head)
		}
		return s.ensurePR(ctx, o, "", "")
	case actGroom:
		return s.groom(ctx, o, hold)
	case actFileDrafts:
		return s.fileMerged(ctx, o, hold)
	case actImplement:
		return start("implement", func(ctx context.Context) error { return s.implementJob(ctx, o, act) })
	case actScout:
		return start("scout", func(ctx context.Context) error { return s.scoutJob(ctx, o, act) })
	case actArchReview:
		profile, err := s.independentProfile(o, config.RoleArchitecture, o.ledger.lastProfile(config.RoleArchitecture))
		if err != nil {
			return err
		}
		return start("architecture", func(ctx context.Context) error { return s.archReviewJob(ctx, o, profile) })
	case actReview:
		role := o.reviewRole()
		risky := role == config.RoleRiskyReviewer
		previous := ""
		if o.latestReview != nil && o.latestReview.Risky == risky {
			previous = o.latestReview.Profile
		}
		profile, err := s.independentProfile(o, role, previous)
		if err != nil {
			return err
		}
		kind := "review"
		if risky {
			kind = "risky-review"
		}
		return start(kind, func(ctx context.Context) error { return s.review(ctx, o, profile) })
	case actFix:
		return start("fix", func(ctx context.Context) error { return s.fixChecksJob(ctx, o, act) })
	case actRebase:
		return s.startFree(ctx, o, act, "rebase", func(ctx context.Context) error { return s.rebaseJob(ctx, o, act) })
	case actRecheck:
		profile, err := s.independentProfile(o, config.RoleRechecker, o.ledger.lastProfile(config.RoleRechecker))
		if err != nil {
			return err
		}
		return start("recheck", func(ctx context.Context) error { return s.recheck(ctx, o, profile) })
	case actPlan:
		return start("plan", func(ctx context.Context) error { return s.planJob(ctx, o) })
	}
	return fmt.Errorf("unhandled action %v", act.kind)
}

// independentProfile picks the profile of a role that judges the pull request's
// head, preferring a family other than that of whoever wrote it.
func (s *Kindling) independentProfile(o observed, role, previous string) (string, error) {
	return shared.SelectIndependent(s.config().Roles[role].Profiles, o.ledger.writer(o.pr.Head.SHA), previous, s.family)
}

func (s *Kindling) familyRelation(o observed, profile string) (relation, author string) {
	writer := o.ledger.writer(o.pr.Head.SHA)
	switch shared.RelateFamilies(writer, profile, s.family) {
	case shared.SameFamily:
		return "same", *writer
	case shared.AuthorUnknown:
		return "unknown", *writer
	default:
		return "", ""
	}
}

// start runs a job once it can take a slot. Until then the controller
// requeues the issue when a slot frees and observes it again before admission.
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
	if s.draining || ctx.Err() != nil || (s.selected != nil && !s.selected[n]) {
		s.mu.Unlock()
		return nil
	}
	if slot {
		if s.held >= s.config().Slots || s.claimPrecedesLocked(n) {
			already := s.waiting[n]
			s.waiting[n] = true
			s.grantLocked()
			s.mu.Unlock()
			if !already {
				s.log.Debug("no free slot", "issue", n, "job", kind)
			}
			return nil
		}
		if s.queue.any(func(other int) bool { return other != n && s.before(other, n) }, false) {
			s.queue.add(n)
			s.mu.Unlock()
			return nil
		}
		delete(s.waiting, n)
		s.holdLocked(n)
	}
	j := &job{Kind: kind, Started: time.Now()}
	s.running[n] = j
	// A job changes what the issue's next step depends on. It requeues the
	// issue when it succeeds; when it fails, the next resync must retry it.
	delete(s.seen, n)
	s.mu.Unlock()
	s.setStatus(o, act, j)

	s.jobs.Add(1)
	go func() {
		defer s.jobs.Done()
		err := run(ctx)
		// Reconcile skips this issue until all local attempt writes finish.
		// A job can settle only the checkpoints it wrote. If a previous job
		// could not write its settlement, startup will recover its record.
		if len(j.attempts) > 0 && (err != nil || ctx.Err() != nil) {
			outcome, detail := outcomeStopped, "operator stopped kindling"
			if ctx.Err() == nil {
				outcome, detail = outcomeFailed, err.Error()
			}
			if _, settleErr := s.store.settleRunning(n, j.attempts, outcome, detail); settleErr != nil {
				s.log.Error("settle running attempts", "issue", n, "job", kind, "err", settleErr)
				err = errors.Join(err, settleErr)
			}
		}
		if err != nil && ctx.Err() == nil {
			s.log.Error("job failed", "issue", n, "job", kind, "err", err)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.running, n)
		if slot {
			s.releaseLocked(n)
		}
		// A draining kindling takes no further step, so nothing is requeued;
		// the next run reads the issue's state from GitHub and the store.
		if s.draining {
			return
		}
		if err == nil {
			s.queue.add(n)
		}
	}()
	return nil
}

// A holder has no child to cancel during setup, checks and GitHub writes.
type slotHolder struct {
	held     bool
	cancel   context.CancelCauseFunc
	yielding bool
}

type claim struct {
	n       int
	ctx     context.Context
	granted chan struct{} // closed under mu when the slot is the job's
}

// withSlot gives an admitted job a slot around its agent work, including
// during a drain. A hard stop ends the wait.
func (s *Kindling) withSlot(ctx context.Context, n int, fn func() error) error {
	c := &claim{n: n, ctx: ctx, granted: make(chan struct{})}
	s.mu.Lock()
	s.claims = append(s.claims, c)
	s.grantLocked()
	s.mu.Unlock()

	if err := s.waitClaim(c); err != nil {
		return err
	}
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.releaseLocked(n)
	}()
	return fn()
}

func (s *Kindling) waitClaim(c *claim) error {
	select {
	case <-c.granted:
	case <-c.ctx.Done():
	}
	if err := c.ctx.Err(); err != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		select {
		case <-c.granted:
			s.releaseLocked(c.n)
		default:
			s.claims = slices.DeleteFunc(s.claims, func(o *claim) bool { return o == c })
			s.grantLocked()
		}
		return err
	}
	return nil
}

func (s *Kindling) holdLocked(n int) {
	h := s.holders[n]
	if h == nil {
		h = &slotHolder{}
		s.holders[n] = h
	}
	h.held = true
	s.held++
}

func (s *Kindling) releaseLocked(n int) {
	if h := s.holders[n]; h != nil {
		delete(s.holders, n)
		s.freeSlotLocked(h)
	}
}

// A paused holder stays attached to its job so the next turn claims a slot.
func (s *Kindling) freeSlotLocked(h *slotHolder) {
	if !h.held {
		return
	}
	h.held, h.yielding, h.cancel = false, false, nil
	s.held--
	if !s.draining {
		for w := range s.waiting {
			s.queue.add(w)
		}
	}
	s.grantLocked()
}

// beginTurn yields or reclaims a slot before the next child. Release and
// claim are ordered under mu so a continuation competes for the slot even
// when its release immediately triggers arbitration.
func (s *Kindling) beginTurn(ctx context.Context, n int, cancel context.CancelCauseFunc) error {
	s.mu.Lock()
	for h := s.holders[n]; h != nil; h = s.holders[n] {
		if h.held && !h.yielding {
			h.cancel = cancel
			break
		}
		c := &claim{n: n, ctx: ctx, granted: make(chan struct{})}
		s.claims = append(s.claims, c)
		if h.held {
			s.freeSlotLocked(h)
		} else {
			s.grantLocked()
		}
		s.mu.Unlock()
		if err := s.waitClaim(c); err != nil {
			return err
		}
		s.mu.Lock()
	}
	s.mu.Unlock()
	return ctx.Err()
}

func (s *Kindling) endTurn(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if h := s.holders[n]; h != nil {
		h.cancel = nil
		if h.yielding {
			s.freeSlotLocked(h)
		}
	}
}

func (s *Kindling) claimPrecedesLocked(n int) bool {
	rank := s.rank(n)
	return slices.ContainsFunc(s.claims, func(c *claim) bool {
		return c.ctx.Err() == nil && (rank.priority != p0 || s.before(c.n, n))
	})
}

// grantLocked arbitrates admitted claims and fresh work. A queued p0 gets
// time to reconcile before a worse claim can take its slot. Only a p0 that
// has actually requested a slot can interrupt a holder. The queue's rank
// comparisons acquire rankMu, so the lock order is mu, queue, rankMu.
func (s *Kindling) grantLocked() {
	for s.held < s.config().Slots {
		best := -1
		for i, c := range s.claims {
			if c.ctx.Err() == nil && (best == -1 || s.before(c.n, s.claims[best].n)) {
				best = i
			}
		}
		if best == -1 {
			break
		}
		c := s.claims[best]
		if !s.draining && s.queue.any(func(n int) bool {
			return s.running[n] == nil && (s.selected == nil || s.selected[n]) &&
				s.rank(n).priority == p0 && s.before(n, c.n)
		}, true) {
			break
		}
		s.claims = slices.Delete(s.claims, best, best+1)
		s.holdLocked(c.n)
		close(c.granted)
	}

	needed := s.held - s.config().Slots
	if !s.draining {
		for n := range s.waiting {
			if s.rank(n).priority == p0 {
				needed++
			}
		}
	}
	for _, c := range s.claims {
		if c.ctx.Err() == nil && s.rank(c.n).priority == p0 {
			needed++
		}
	}
	for _, h := range s.holders {
		if h.yielding {
			needed--
		}
	}
	for ; needed > 0; needed-- {
		var victim *slotHolder
		var worst rankKey
		for n, h := range s.holders {
			rank := s.rank(n)
			if !h.held || h.yielding || rank.priority == p0 {
				continue
			}
			if victim == nil || (h.cancel != nil && victim.cancel == nil) ||
				((h.cancel == nil) == (victim.cancel == nil) && worst.before(rank)) {
				victim, worst = h, rank
			}
		}
		if victim == nil {
			break
		}
		victim.yielding = true
		if victim.cancel != nil {
			// Only the harness process group stops. The owning job releases
			// its slot at a safe boundary after the child has been reaped.
			victim.cancel(errSlotInterrupted)
		}
	}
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
	o := observed{
		issue: v.Issue, branchHead: v.BranchHead, author: config.RoleImplementer,
		queueConfigured: s.config().Merge.Queue, defaultBranch: s.defaultBranch,
	}
	if o.issue.HasLabel(s.config().Issues.SpikeLabel) {
		o.author = config.RoleInvestigator
	} else if o.issue.HasLabel(s.config().Issues.DesignLabel) {
		o.author = config.RoleDesigner
	}
	var err error
	o.ledger = doc.Ledger
	o.architectureStats = architectureStats(doc)
	var planned *Attempt
	o.replan, planned = o.ledger.replan()
	switch {
	case o.replan == nil:
		o.plan = doc.latestPlan()
	case planned != nil:
		o.plan = doc.latestPlan(planned.Started)
	}
	o.spawned = s.trusts(o.issue.User.Login) && strings.Contains(o.issue.Body, markerPrefix(kindOrigin))
	if o.spawned {
		// An unreadable marker leaves the generation at zero.
		if mark, err := s.originOf(o.issue); err == nil && mark != nil {
			o.generation = mark.generation()
		}
	}
	pr := v.PR
	if o.issue.State == "closed" && pr != nil && pr.Merged && !o.spike() {
		o.closingRecorded = doc.Closing != nil || doc.PullRequests[pr.Number].LegacyClosingRecorded
		if !o.closingRecorded {
			n := o.issue.Number
			legacy, err := s.legacyClosing(ctx, n, s.trusts)
			if err != nil {
				return o, err
			}
			if legacy != nil {
				// Save the filing confirmation by PR. The comment stays
				// outside the published-ID index so the maintainer's
				// moved-work inputs retain their existing semantics.
				if _, err := s.store.update(n, func(d *issueDocument) bool {
					if d.Closing != nil || d.PullRequests[pr.Number].LegacyClosingRecorded {
						return false
					}
					d.editPR(pr.Number, func(p *pullRequestRecords) { p.LegacyClosingRecorded = true })
					return true
				}); err != nil {
					return o, err
				}
				o.closingRecorded = true
			}
		}
	}
	if o.spike() && pr != nil && pr.Merged {
		o.investigation = doc.Ledger.mergedInvestigation(pr.Head.SHA)
		if o.investigation == nil {
			pr = nil
		}
	}
	if pr != nil && (pr.State == "open" || pr.Merged) {
		o.pr = pr
	}
	switch {
	case o.spike(): // The investigation record owns spike follow-ups.
	case pr != nil && pr.Merged:
		o.drafts, o.followUps, o.unassignedDrafts = doc.mergedAuthorDrafts(pr.Head.SHA, o.authorRole())
	case o.design():
		o.drafts = doc.draftsInForce()
	case !o.applyingPlan():
		o.followUps = doc.followUpsInForce()
	}
	merged := pr != nil && pr.Merged
	if !merged {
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
	if !merged || o.ledger.awaitsDiagnosedFix() {
		// The dependency read can lag triage's links. Check the state of
		// each recorded prerequisite that GitHub did not list as open.
		if grant := o.ledger.lastGrant(); grant != nil {
			for _, n := range grant.recordedBlockers() {
				if slices.Contains(o.blockedBy, n) || slices.Contains(grant.ReleasedBlockers, n) {
					continue
				}
				b, err := s.gh.Issue(ctx, n)
				if err != nil {
					return o, fmt.Errorf("observe recorded blocker #%d: %w", n, err)
				}
				if b.State == "open" {
					o.blockedBy = append(o.blockedBy, n)
				}
			}
		}
		if o.issue.State == "open" && !o.held() {
			if o.needsBuild, err = s.observeRebuild(ctx, o); err != nil {
				s.log.Warn("check whether the blocker needs a rebuild", "issue", o.issue.Number, "err", err)
			}
		}
	}
	if isParent(o.issue) {
		if err := s.observeSubIssues(ctx, &o); err != nil {
			return o, err
		}
	}
	if pr == nil {
		return o, nil
	}
	records := doc.PullRequests[pr.Number]
	o.latestReview = records.latestReview()
	if o.pr == nil {
		return o, nil
	}
	for _, review := range records.Reviews {
		if pr.Merged || !o.applyingPlan() && review.Value.PlanStarted.Equal(o.planScope()) {
			o.reviews = append(o.reviews, review.Value)
		}
	}
	if len(o.reviews) > 0 {
		o.review = &o.reviews[len(o.reviews)-1]
	}
	if pr.Merged {
		if o.issue.State == "open" && !o.design() {
			head := pr.Head.SHA
			synced := false
			available := map[string]bool{}
			o.archFollowUps, err = architectureFollowUps(o.ledger.Attempts, head, o.planScope(), func(rev, path string) ([]string, error) {
				if _, checked := available[rev]; !checked {
					found := s.ws.hasCommit(ctx, rev)
					if !found && !synced {
						if err := s.ws.sync(ctx); err != nil {
							return nil, err
						}
						synced = true
						if !s.ws.hasCommit(ctx, head) {
							// The merged PR's branch can be gone after a squash.
							// Its PR ref can also recover a legacy judged ancestor.
							ref := fmt.Sprintf("refs/pull/%d/head", pr.Number)
							if _, err := s.ws.git(ctx, s.ws.mirror(), nil, "fetch", "--no-write-fetch-head", "origin", ref); err != nil {
								return nil, err
							}
						}
						found = s.ws.hasCommit(ctx, rev)
					}
					if !found && rev == head {
						return nil, fmt.Errorf("merged head %s is missing after fetching PR #%d", rev, pr.Number)
					}
					if !found {
						if err := ctx.Err(); err != nil {
							return nil, err
						}
						s.log.Warn("cannot recover architectural judgment's added lines", "issue", o.issue.Number, "head", rev)
					}
					available[rev] = found
				}
				if !available[rev] {
					return nil, nil
				}
				lines, _, err := s.ws.blobLines(ctx, rev, path)
				return lines, err
			})
			if err != nil {
				return o, fmt.Errorf("observe architectural follow-ups: %w", err)
			}
		}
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
		base := "origin/" + s.defaultBranch
		// Without paths, git diff would list every changed file.
		if len(s.config().Self.Paths) > 0 {
			if o.own, err = s.ws.changes(ctx, base, pr.Head.SHA, s.config().Self.Paths); err != nil {
				return o, err
			}
		}
		if len(o.own) > 0 {
			if err := s.observeApproval(ctx, &o, base); err != nil {
				return o, err
			}
		}
		if !o.design() {
			if len(s.config().Risk.Paths) > 0 {
				if o.risk.paths, err = s.ws.changes(ctx, base, pr.Head.SHA, s.config().Risk.Paths); err != nil {
					return o, err
				}
			}
			if label := s.config().Risk.Label; label != "" {
				o.risk.label = o.issue.HasLabel(label) || pr.HasLabel(label)
			}
			if o.planInForce() {
				for _, mark := range o.plan.Risk {
					o.risk.categories = append(o.risk.categories, mark.Category)
				}
			}
			if o.risk.risky() {
				o.review = nil
				for i := len(o.reviews) - 1; i >= 0; i-- {
					if o.reviews[i].Risky {
						o.review = &o.reviews[i]
						break
					}
				}
			}
		}
	}
	if !o.design() {
		if err := s.observeArchitecture(ctx, &o, records); err != nil {
			return o, err
		}
	}
	s.observeReady(&o, records.MergeRequests, v.PRComments)
	runs, err := s.gh.Jobs(ctx, pr.Head.SHA)
	if err != nil {
		return o, err
	}
	o.ci, o.ciFailed = summariseCI(runs)
	if pr.State == "open" && o.ci == ciSuccess && !o.conflict && (o.queueConfigured || !o.behind) {
		mq, err := s.gh.MergeQueue(ctx, s.defaultBranch, pr.Number)
		if err != nil {
			return o, err
		}
		o.mergeQueue = mq
		if o.queueConfigured && !mq.Queued && mq.EntryTested(pr.Head.SHA) {
			jobs, err := s.gh.MergeGroupJobs(ctx, s.defaultBranch, pr.Number, mq.Added)
			if err != nil {
				return o, err
			}
			if state, failed := summariseCI(jobs); state == ciFailure {
				o.groupFailed = failed
			}
		}
	}
	return o, nil
}

func (s *Kindling) observeRebuild(ctx context.Context, o observed) (*rebuildNeed, error) {
	grant := o.ledger.lastGrant()
	self := s.config().Self
	if len(self.Sources) == 0 || grant == nil {
		return nil, nil
	}
	blockers := slices.DeleteFunc(grant.recordedBlockers(), func(n int) bool {
		return slices.Contains(o.blockedBy, n)
	})
	if len(blockers) == 0 {
		return nil, nil
	}
	built, err := s.syncBuild(ctx)
	if err != nil || built == "" {
		return nil, err
	}
	for _, blocker := range blockers {
		v, err := s.gh.Observe(ctx, blocker, branchName(blocker))
		if err != nil {
			return nil, err
		}
		if v.Issue.State != "closed" || v.PR == nil || !v.PR.Merged || v.PR.MergeCommitSHA == "" {
			continue
		}
		merged := v.PR.MergeCommitSHA
		touches, err := s.ws.touches(ctx, merged, self.Sources)
		if err != nil {
			return nil, err
		}
		if !touches {
			continue
		}
		contains, err := s.ws.contains(ctx, s.ws.mirror(), built, merged)
		if err != nil {
			return nil, err
		}
		if !contains {
			return &rebuildNeed{blocker: blocker, merged: merged, built: built, rebuild: strings.Join(self.Rebuild, "\n")}, nil
		}
	}
	return nil, nil
}

func (s *Kindling) observeArchitecture(ctx context.Context, o *observed, records pullRequestRecords) error {
	head := o.pr.Head.SHA
	cfg := s.config().Architecture
	o.minAdded = cfg.MinAdded
	scope := o.planScope()
	pending := map[string]*Attempt{}
	for i := range o.ledger.Attempts {
		a := &o.ledger.Attempts[i]
		switch {
		case a.Role == config.RoleScout && a.Outcome == outcomeDone:
			// A wider search supplements the earlier reports, even on a
			// later head. A replacement starts the search over.
			if a.Trigger == scoutUnrecorded || o.scout != nil && a.Head != o.scout.Head && a.Trigger != scoutMore {
				clear(pending)
			}
			o.scout = a
			if a.PlanStarted.Equal(scope) {
				pending[timeKey(a.Started)] = a
			}
		case a.Role == config.RoleArchitecture && a.PlanStarted.Equal(scope):
			switch a.Outcome {
			case outcomeMore:
				o.arch = a
			case outcomeStructured, outcomeRestructure:
				o.arch, o.latestJudged = a, a
				o.judged = append(o.judged, a.Instances...)
				if o.ledger.keptChange(head, a.Head) {
					o.judgedOnHead = append(o.judgedOnHead, a.Instances...)
				}
				// A judgment settles the search. A request for more keeps it open.
				clear(pending)
			}
		}
	}
	base := "origin/" + s.defaultBranch
	kept := false
	if o.scout != nil {
		kept = o.ledger.keptChange(head, o.scout.Head)
		if !kept {
			ancestor, err := s.ws.ancestor(ctx, s.ws.mirror(), o.scout.Head, head)
			if err != nil {
				return err
			}
			if ancestor {
				base = o.scout.Head
			}
		}
	}
	var err error
	if !kept {
		o.addedSince, err = s.ws.added(ctx, base, head, cfg.Code, cfg.Tests, cfg.Comments)
		if err != nil {
			return err
		}
	}
	if len(pending) > 0 && o.addedSince < max(cfg.MinAdded, 1) {
		report := scoutReport{Head: head, Started: o.scout.Started}
		needsReplacement := false
		for _, record := range records.Scouts {
			r := &record.Value
			key := timeKey(r.Started)
			if a := pending[key]; a == nil || r.Head != a.Head {
				continue
			}
			delete(pending, key)
			if r.Head != head {
				r, err = s.carryScoutReport(ctx, r, head)
				if err != nil {
					return err
				}
				if r == nil {
					needsReplacement = true
					continue
				}
			}
			report.Searched = append(report.Searched, r.Searched...)
			report.Candidates = append(report.Candidates, r.Candidates...)
		}
		// A successful empty search can be recovered from its ledger entry.
		// A missing or outdated report with candidates needs a replacement.
		for _, a := range pending {
			needsReplacement = needsReplacement || a.Candidates > 0
		}
		o.scoutNeedsReplacement = needsReplacement
		if !needsReplacement {
			o.scoutReport = &report
		}
	}
	return nil
}

// observeSubIssues reads a parent's sub-issues. Only when none is open does it
// read which closed as not planned have a record of moved requirements,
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
		doc, err := s.store.load(sub.Number)
		if err != nil {
			return err
		}
		closing := doc.MovedRequirements
		if closing == nil {
			// Only trusted logins' closing input can account for moved work.
			closing, err = s.legacyClosing(ctx, sub.Number, func(login string) bool { return slices.Contains(s.trusted, login) })
			if err != nil {
				return err
			}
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

// legacyClosing reads closing markers from authors trusted by the caller.
func (s *Kindling) legacyClosing(ctx context.Context, n int, trusted func(login string) bool) (*Closing, error) {
	comments, err := s.gh.Comments(ctx, n)
	if err != nil {
		return nil, err
	}
	comments = slices.DeleteFunc(comments, func(c github.Comment) bool {
		_, published := s.store.published.Load(c.ID)
		return published
	})
	return findMarker[Closing](comments, trusted, kindClosing)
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
	if err := s.publishClosing(ctx, n, b.String(), nil); err != nil {
		return err
	}
	s.log.Info("closing parent", "issue", n, "sub_issues", len(o.subIssues))
	return s.gh.CloseIssue(ctx, n)
}

// observeApproval reads the trusted logins' reviews of a pull request that
// changes kindling's own paths. Nothing it reads is stored: each pass asks
// GitHub again, so a review that is dismissed or followed by a request for
// changes withdraws the approval at once. A request for changes submitted after
// the author attempt began is one the author has not answered, whatever a
// rebase or a resolver has since done to the diff: only a later author attempt
// answers it. It still withholds the approval until the maintainer reviews again.
func (s *Kindling) observeApproval(ctx context.Context, o *observed, base string) error {
	head := o.pr.Head.SHA
	var err error
	if o.change, err = s.ws.changeID(ctx, base, head); err != nil {
		return err
	}
	reviews, err := s.gh.Reviews(ctx, o.pr.Number)
	if err != nil {
		return err
	}
	v := reviewVerdicts(reviews, s.trusted, s.self)
	o.requested = v.requests
	author := o.ledger.authorStarted(head, o.authorRole())
	for _, r := range v.requests {
		if r.SubmittedAt.After(author) {
			o.asked = true
		}
	}
	if len(v.requests) > 0 {
		return nil
	}
	for _, r := range v.approvals {
		if s.sameChange(ctx, base, r.CommitID, head, o.change) {
			o.maintainerApproved = true
			break
		}
	}
	return nil
}

// sameChange says whether commit is the head or makes the head's change. A
// commit the mirror lacks, or one whose diff cannot be read, is not the same:
// the approval it carries then does not hold and the maintainer is asked again.
func (s *Kindling) sameChange(ctx context.Context, base, commit, head, change string) bool {
	if commit == "" {
		return false
	}
	if commit == head {
		return true
	}
	other, err := s.ws.changeID(ctx, base, commit)
	if err != nil {
		s.log.Warn("compare a review's commit with the head", "commit", commit, "err", err)
		return false
	}
	return other == change
}

// observeReady reads whether the maintainer was asked to approve the head's
// change, and whether they have commented on the PR since. Only a request for
// this change counts as asking, so a changed diff is asked about again. A
// comment answers any request for the same author attempt and plan, whatever
// change it named, so a reply to an earlier request still reaches the author.
func (s *Kindling) observeReady(o *observed, requests []displayRecord[ready], prComments []github.Comment) {
	author := o.ledger.authorStarted(o.pr.Head.SHA, o.authorRole())
	for _, r := range requests {
		if !r.Value.Author.Equal(author) || !r.Value.PlanStarted.Equal(o.planScope()) {
			continue
		}
		if r.Value.Change == o.change {
			o.ready = true
		}
		if slices.ContainsFunc(prComments, func(later github.Comment) bool {
			return s.admitted(later) && later.CreatedAt.After(r.Display.CreatedAt) && later.CreatedAt.After(author)
		}) {
			o.asked = true
		}
	}
}

// showMaintainerMerge makes the PR's label agree with its changed paths. Both
// writes are already-set safe. A held issue is left alone.
func (s *Kindling) showMaintainerMerge(ctx context.Context, o observed) error {
	if o.issue.State != "open" || o.held() || o.pr == nil || o.pr.State != "open" {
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

// askMerge takes the PR out of draft and asks the maintainer to approve it,
// with a new comment so that they are notified. derive calls for it only while
// the store holds no request for the head's change, which detects a repeat. The
// comment names no head, so it stays true across rebases that keep the change.
func (s *Kindling) askMerge(ctx context.Context, o observed) error {
	if o.pr.Draft {
		if err := s.gh.MarkReady(ctx, o.pr.Number); err != nil {
			return err
		}
	}
	request := ready{Author: o.ledger.authorStarted(o.pr.Head.SHA, o.authorRole()), PlanStarted: o.planScope(), Change: o.change}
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
	body := fmt.Sprintf(`**This pull request changes kindling and is ready for your approval.** It is %s and green. It changes these paths of kindling's own: %s.

Kindling runs outside the sandbox, so a change to it needs your approval before it merges. Approve it with an approving review on this pull request, and kindling then merges it. Kindling keeps this pull request rebased, checked and reviewed meanwhile. A rebase that keeps the change keeps your approval and posts nothing here; a head whose change differs needs your approval again, which is asked for in a new comment.

To merge it yourself instead, squash-merge it:

    gh pr merge %d --repo %s --squash

%s For the change to take effect, stop kindling, rebuild it from the merged default branch as `+"`kindling/README.md`"+` says under "Running it", and start it again. To have it changed instead, request changes in a review, or say what to change in a comment on this pull request: either is taken as a change request and sent to the author.`, approval, strings.Join(paths, ", "), o.pr.Number, s.config().Repo, merge)
	s.log.Info("ready for the maintainer to approve", "issue", o.issue.Number, "pr", o.pr.Number)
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
	added, err := s.store.completeAttempt(n, a)
	if err != nil {
		return err
	}
	if !added {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.publishPending(ctx, n)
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
	if o.pr != nil && o.pr.Merged {
		if s.merged == nil {
			s.merged = make(map[int]Ledger)
		}
		ledger := o.ledger
		ledger.Attempts = slices.Clone(ledger.Attempts)
		s.merged[o.issue.Number] = ledger
	}
	prev, seen := s.status[o.issue.Number]
	var last string
	var lastAt time.Time
	if rows := o.ledger.Attempts; len(rows) > 0 {
		a := rows[len(rows)-1]
		last, lastAt = a.Role+" "+a.Outcome, a.Started
		if d, _, _ := strings.Cut(strings.TrimSpace(a.Detail), "\n"); d != "" {
			last += ": " + d
		}
	}
	changed := !seen || prev.Action != act.kind.String() || prev.Reason != act.reason
	s.status[o.issue.Number] = IssueState{
		Number: o.issue.Number, Title: o.issue.Title, Action: act.kind.String(), Reason: act.reason,
		Started: o.pr != nil || len(o.ledger.Attempts) > 0, PR: prNumber(o.pr),
		architecture: o.architectureStats, Spend: o.ledger.totalSpend(), Job: j, Updated: time.Now(), Last: last, LastAt: lastAt,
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
	Measures     Measures          `json:"measures"`
	Architecture ArchitectureStats `json:"architecture"`
	Repo         string            `json:"repo"`
	Build        string            `json:"build,omitempty"`
	Behind       string            `json:"behind,omitempty"`
	Slots        int               `json:"slots"`
	SlotsUsed    int               `json:"slots_used"`
	Draining     bool              `json:"draining"`
	Synced       bool              `json:"synced"` // the first resync is done and its issues are reconciled
	Issues       []IssueState      `json:"issues"`
	Epics        []EpicState       `json:"epics"`
	Reports      []Report          `json:"reports"`
	Stalled      bool              `json:"stalled"`
	DeadEnds     []DeadEndState    `json:"dead_ends"`
	Cycles       []CycleState      `json:"cycles"`
}

type ArchitectureStats struct {
	ScoutRuns      int `json:"scout_runs"`
	EmptyScoutRuns int `json:"empty_scout_runs"`
	ScoutedPRs     int `json:"scouted_prs"`
	More           int `json:"more"`
}

func architectureStats(doc issueDocument) ArchitectureStats {
	var stats ArchitectureStats
	more := map[string]bool{}
	for _, a := range doc.Ledger.Attempts {
		if a.Role == config.RoleArchitecture && a.Outcome == outcomeMore {
			more[timeKey(a.Started)] = true
		}
	}
	for _, pr := range doc.PullRequests {
		if len(pr.Scouts) == 0 {
			continue
		}
		stats.ScoutedPRs++
		stats.ScoutRuns += len(pr.Scouts)
		for _, r := range pr.Scouts {
			if len(r.Value.Candidates) == 0 {
				stats.EmptyScoutRuns++
			}
		}
		for _, r := range pr.Architectures {
			if more[timeKey(r.Value)] {
				stats.More++
			}
		}
	}
	return stats
}

func (s *Kindling) snapshot() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.config()
	st := Status{Repo: cfg.Repo, Behind: s.behind, Slots: cfg.Slots, SlotsUsed: s.held, Draining: s.draining, Synced: s.synced}
	if len(cfg.Self.Sources) != 0 {
		st.Build = s.buildWarning
	}
	st.Measures = measure(s.merged)
	st.Epics, st.Reports = slices.Clone(s.epics), slices.Clone(s.reports)
	st.Stalled = s.stalls.stalled(len(s.running))
	st.DeadEnds = slices.Clone(s.stalls.deadEnds)
	for i := range st.DeadEnds {
		st.DeadEnds[i].Holds = slices.Clone(st.DeadEnds[i].Holds)
	}
	st.Cycles = slices.Clone(s.stalls.cycles)
	for i := range st.Cycles {
		st.Cycles[i].Members = slices.Clone(st.Cycles[i].Members)
	}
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
		st.Architecture.ScoutRuns += is.architecture.ScoutRuns
		st.Architecture.EmptyScoutRuns += is.architecture.EmptyScoutRuns
		st.Architecture.ScoutedPRs += is.architecture.ScoutedPRs
		st.Architecture.More += is.architecture.More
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
	path := SocketPath(s.config().StateDir)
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
		// Asked for by the maintainer, so every ready issue is looked at.
		s.mu.Lock()
		s.swept = time.Time{}
		s.mu.Unlock()
		go s.resync(context.WithoutCancel(r.Context()))
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("POST /reload", func(w http.ResponseWriter, r *http.Request) {
		if err := s.Reload(); err != nil {
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
		go s.resync(context.WithoutCancel(r.Context()))
		w.WriteHeader(http.StatusNoContent)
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
	mu      sync.Mutex
	items   []int
	current int // dequeued issue until reconciliation finishes
	set     map[int]bool
	ready   chan struct{}
	before  func(a, b int) bool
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

func (q *queue) any(match func(int) bool, includeCurrent bool) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return (includeCurrent && q.current != 0 && match(q.current)) || slices.ContainsFunc(q.items, match)
}

func (q *queue) done(n int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.current == n {
		q.current = 0
	}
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
			q.current = n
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
