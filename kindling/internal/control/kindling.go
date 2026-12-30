// Package control is kindling's control loop: it observes each selected issue
// through GitHub and the store, derives one next step, takes it and requeues.
// Models are called only inside jobs.
package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/architecture"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/closure"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/diagnose"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/epicsplit"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/fix"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/implement"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/judges"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/nits"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/plan"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/rebase"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/recheck"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/requirement"
	reviewjob "github.com/katl-dev/orchestrator/kindling/internal/control/jobs/review"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/risk"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/scout"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/triage"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/control/tracker"
	"github.com/katl-dev/orchestrator/kindling/internal/control/window"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

type Kindling struct {
	judges      judges.Chooser
	review      *reviewjob.Job
	recheck     *recheck.Job
	archReview  *architecture.Job
	plan        *plan.Job
	met         *author.MetChecker
	triage      *triage.Job
	requirement *requirement.Job
	grouping    *epicsplit.Job
	closure     *closure.Job
	scout       *scout.Job
	risk        *risk.Job
	mechanic    *author.Mechanic
	fix         *fix.Job
	nits        *nits.Job
	// restoreNits asks no agent and runs without a slot.
	restoreNits *nits.RestoreJob
	author      *author.Author
	implement   *implement.Job
	rebase      *rebase.Job
	diagnose    *diagnose.Job
	cfg         *atomic.Pointer[config.Config] // replaced by Reload; read through config
	// childLimit is how many sub-issues an epic holds, or zero for GitHub's
	// issues.RelationLimit. Tests lower it.
	childLimit int
	gh         *github.Client
	store      *store.Store
	ws         *gitws.Workspace
	harnesses  map[string]agent.Harness
	log        *slog.Logger
	CA         string // pinned certificate bundle from the installation
	attempts   *attempt.Runner
	filer      *filing.Filer

	self          string   // the gh user kindling acts as
	trusted       []string // configured trusted logins
	authors       []string // self and trusted logins, for admission and own markers
	defaultBranch string
	// mainHandled is the default-branch head whose failure has an issue. Only
	// the resync loop reads or writes it.
	mainHandled string
	// mainSeen is the default-branch head the resync loop last read. Only that
	// loop reads or writes it.
	mainSeen string
	// failures counts each issue's consecutive failed reconciles, guarded by mu.
	failures   map[int]int
	windowBusy bool // repository review job in flight, guarded by mu
	tracker    *tracker.Server

	sched *sched.Scheduler // takes its own lock after mu

	stepMu           sync.Mutex    // serializes reconcile steps, acquired before the filer's placement lock or mu
	merges           atomic.Uint64 // direct merge calls completed, including errors
	dependencyWrites atomic.Uint64 // dependency link calls completed, including errors

	jobs      sync.WaitGroup // jobs in flight, awaited before Run returns
	drainOnce sync.Once
	drained   chan struct{} // closed by Drain
	stop      chan struct{} // closed by Stop

	issueStatusMu  sync.Mutex
	issueStatusIDs map[status]string // cached once available, guarded by issueStatusMu

	mu        sync.Mutex
	draining  bool                  // set by Drain
	switching bool                  // set only by a switch drain, never by Stop
	running   map[int]*attempt.Job  // runtime state: jobs in flight, lost on restart
	window    *attempt.Job          // the window review, which is not an issue job
	status    map[int]IssueState    // the last decision per issue, for the API
	merged    map[int]ledger.Ledger // issues observed merged during this process
	selected  map[int]bool          // the last successful resync
	idle      string                // the idle summary last logged, or "" while there is work

	buildMu      sync.Mutex // serializes resolution without blocking status reads
	built        string     // build commit, guarded by buildMu
	builtTree    string     // packaged source tree, fixed at startup
	buildWarning string     // identity problem shown in status, guarded by mu
	behind       string     // warning for the current default-branch head
	behindLogged string     // default-branch head last warned about

	// The switch to a newer build, guarded by mu.
	behindSince    time.Time    // first observation of source changes this build lacks
	awaitingBuild  map[int]bool // issues whose next step needs a newer build
	updating       bool         // a build is in progress
	updateFailed   time.Time
	updateError    string
	updateFailures []updateFailure // failed builds since the last success
	next           string          // the binary to run after the drain
	nextCommit     string          // the commit that produced next
	stopped        bool            // the operator asked kindling to exit
	buildUpdate    func(ctx context.Context, commit string) (string, error)

	// listed is each ready issue's fingerprint as the last resync read it, and
	// seen its fingerprint when it was last reconciled without error. swept is
	// when a resync last queued every ready issue.
	listed map[int]string
	seen   map[int]string
	swept  time.Time

	// lane holds open pull requests and first implementations. After resync
	// chooses a selection, an entry belongs to a selected issue or a running
	// first implementation. capped holds issues waiting for room under the cap.
	// Both are runtime state.
	lane   map[int]laneEntry
	capped map[int]bool

	// Runtime state guarded by mu. Ready first implementations can wait on
	// either the open PR cap or a slot. Held plans record their last observed
	// explicit priority for reconsideration between passes.
	readyImplementations map[int]bool
	heldPlans            map[int]backlog.Priority

	// listedPRs is runtime state guarded by mu. The last resync's open pull
	// requests name overlap peers to observe and supply no readiness evidence.
	listedPRs map[int]*github.PR

	// awaiting holds the issues the first resync queued that are not yet
	// reconciled, nil until that resync has chosen them; synced is true once it
	// is done and every one of them has been reconciled.
	awaiting map[int]bool
	synced   bool

	// epicOf, epics and reports are what the last resync found about epics.
	// mu guards them and epicsRead.
	epicOf  map[int]int // an issue to its nearest open epic ancestor
	epics   []EpicState
	reports []Report
	// epicsRead is true once keepEpics has read the open epics since startup.
	// Before then, empty epics means unknown.
	epicsRead bool

	stalls        backlog.Stalls    // the last complete dependency report
	loggedStalls  map[string]string // rendered warnings by issue or cycle identity
	stalledLogged bool
	waitGraph     *backlog.Graph // the last complete wait graph, guarded by mu

	resyncMu sync.Mutex // serializes graph reads through publication

	ranks *ranking // the order issues take slots in, as last resynced
}

// hardStopGrace bounds how long Run waits for jobs after the hard stop.
const hardStopGrace = 10 * time.Second

func (s *Kindling) statusJobLocked(n int) *attempt.Job {
	if n == windowJob {
		return s.window
	}
	return s.running[n]
}

func New(cfg *config.Config, gh *github.Client, harnesses map[string]agent.Harness, log *slog.Logger) *Kindling {
	return newKindling(cfg, gh, harnesses, log, handles{})
}

// handles are what New builds or leaves for later, which a caller in this
// package can supply at construction instead.
type handles struct {
	ws      *gitws.Workspace
	tracker *tracker.Server // replaced when Run starts its own
	CA      string
}

func newKindling(cfg *config.Config, gh *github.Client, harnesses map[string]agent.Harness, log *slog.Logger, h handles) *Kindling {
	if h.ws == nil {
		h.ws = gitws.New(cfg.StateDir, cfg.Repo, gh.Token)
	}
	s := &Kindling{
		cfg:           holding(cfg),
		gh:            gh,
		store:         store.New(cfg.StateDir),
		ws:            h.ws,
		tracker:       h.tracker,
		CA:            h.CA,
		harnesses:     harnesses,
		log:           log,
		drained:       make(chan struct{}),
		stop:          make(chan struct{}),
		running:       map[int]*attempt.Job{},
		status:        map[int]IssueState{},
		seen:          map[int]string{},
		loggedStalls:  map[string]string{},
		awaitingBuild: map[int]bool{},
		ranks:         &ranking{},
	}
	s.buildUpdate = s.build
	s.sched = sched.New(sched.Options{Slots: cfg.Slots, Order: s.ranks, QueueClaims: cfg.IssueStatus.Enabled()})
	s.judges = judges.New(s.config)
	s.filer = filing.New(filing.Deps{
		Config: s.config, Log: s.log, GitHub: s.gh, Repo: func() string { return s.gh.Repo }, Store: s.store, Repository: window.Repository{Store: s.spreadRow()},
		Self: func() string { return s.self }, Trusts: s.trusts, Selects: s.Selects, Render: s.Render,
		Recorded: s.RecordedIssue, OpenPRs: s.openPRsByIssue,
		Display: s.recordDisplay, Wake: s.sched.Add, ChildLimit: func() int { return s.childLimit }, LinkWrites: &s.dependencyWrites,
	})
	s.met = &author.MetChecker{Base: s.defaultRef, Git: s.ws}
	s.review = reviewjob.New(s.config, s.defaultRef, s.log, s.judges, s.ws, s, s, s.filer, s.gh)
	s.recheck = recheck.New(s.defaultRef, s.judges, s.ws, s)
	s.archReview = architecture.New(s.config, s.defaultRef, s.judges, s.ws, s, s)
	s.triage = triage.New(s.config, s.defaultRef, s, s.store)
	s.requirement = requirement.New(s.config, s.defaultRef, s.judges, s.ws, s.gh, s)
	s.grouping = epicsplit.New(s.config, s.defaultRef)
	s.closure = closure.New(s.config, s.defaultRef, s)
	s.plan = plan.New(s.config, s.defaultRef, s.met, s.ws, s, s.store)
	s.scout = scout.New(s.config, s.defaultRef, s.ws, s)
	s.attempts = &attempt.Runner{
		Config: s.config, Workspace: s.ws, Harnesses: s.harnesses, Slots: s.sched, Machines: s.store, Log: s.log,
		Launches:     func(n int) attempt.Ledger { return issueLaunches{store: s.store, n: n} },
		ResultSchema: resultSchema,
		Tracker: func() *agent.MCPServer {
			return &agent.MCPServer{Name: "tracker", URL: s.tracker.URL(), Token: s.tracker.Token()}
		},
		CA:         func() string { return s.CA },
		DefaultRef: s.defaultRef,
	}
	s.mechanic = &author.Mechanic{Config: s.config, CanResume: s.attempts.CanResume, Halt: s.switchHalt, Drafts: s.filer, Text: s}
	s.fix = fix.New(s.mechanic, s.ws, s)
	s.nits = nits.New(s.config, s.defaultRef, s.mechanic, s.ws)
	s.restoreNits = nits.NewRestore(s.ws)
	s.author = &author.Author{Config: s.config, Base: s.defaultRef, CanResume: s.attempts.CanResume, Halt: s.switchHalt, Log: s.log, Mechanic: s.mechanic, Met: s.met, Git: s.ws, Drafts: s.filer, Text: s}
	s.implement = implement.New(s.config, s.defaultRef, s.attempts.CanResume, s.log, s.author, s.ws, s)
	s.rebase = rebase.New(s.config, s.defaultRef, s.attempts.CanResume, s.log, s.mechanic, s.author, s.ws, s)
	s.risk = risk.New(s.config, s.defaultRef, s.ws, s)
	s.diagnose = diagnose.New(s.config, s.defaultRef, s.judges.Family, s.ws, s)
	s.warnConfig(cfg)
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
// directory, GitHub settings, issue status mapping and harnesses are fixed at startup. A file that
// changes them is refused and the configuration in force stays.
func (s *Kindling) Reload() error {
	cur := s.config()
	next, err := config.Load(cur.Path, agent.Known())
	if err != nil {
		return err
	}
	if next.Repo != cur.Repo || next.StateDir != cur.StateDir ||
		next.GitHub.AppID != cur.GitHub.AppID || next.GitHub.PrivateKey != cur.GitHub.PrivateKey ||
		next.IssueStatus != cur.IssueStatus || !slices.Equal(next.GitHub.Trusted, cur.GitHub.Trusted) || !maps.Equal(next.Harnesses, cur.Harnesses) {
		return errors.New("repo, state_dir, github.app_id, github.private_key, github.trusted, issue_status and harnesses change only with a restart")
	}
	for _, h := range next.UsedHarnesses() {
		if s.harnesses[h] == nil {
			return fmt.Errorf("harness %s is not running; using it needs a restart", h)
		}
	}

	s.mu.Lock()
	active := s.config().Self
	sourcesChanged := !slices.Equal(active.Sources, next.Self.Sources)
	if sourcesChanged {
		s.behindSince = time.Time{}
	}
	if sourcesChanged || !slices.Equal(active.Rebuild, next.Self.Rebuild) || active.Update != next.Self.Update {
		s.behind = ""
	}
	s.cfg.Store(next)
	// Labels, limits and roles may have changed what is selected and what
	// each ready issue's next step is, so the next resync looks at all of them.
	s.swept = time.Time{}
	s.sched.SetSlots(next.Slots)
	s.mu.Unlock()
	s.log.Info("configuration reloaded", "file", cur.Path)
	s.warnConfig(next)
	return nil
}

func (s *Kindling) warnConfig(cfg *config.Config) {
	for _, w := range cfg.Warnings {
		s.log.Warn(w)
	}
}

// checkBuild runs in resync order so a head is compared and reported once per
// observation even when several refreshes arrive together.
func (s *Kindling) checkBuild(ctx context.Context) error {
	cfg := s.config()
	if len(cfg.Self.Sources) == 0 {
		return nil
	}
	built, err := s.SyncBuild(ctx)
	if err != nil || built == "" {
		return err
	}
	head, differs, err := s.newerSources(ctx, built, cfg.Self.Sources)
	if err != nil {
		return err
	}
	if s.noteBuild(cfg, differs, built, head) {
		s.considerUpdate(ctx, head)
	}
	return nil
}

// defaultRef returns the remote-tracking ref for the configured default branch.
// Its prefix must change together with the fetch refspec configured by gitws.Workspace.Sync.
func (s *Kindling) defaultRef() string {
	return "origin/" + s.defaultBranch
}

// newerSources compares a build commit with the default branch in the mirror.
func (s *Kindling) newerSources(ctx context.Context, built string, sources []string) (string, bool, error) {
	head, err := s.ws.Git(ctx, s.ws.Mirror(), nil, "rev-parse", s.defaultRef())
	if err != nil {
		return "", false, err
	}
	differs, err := s.ws.Differs(ctx, built, head, sources)
	return head, differs, err
}

// noteBuild publishes the comparison of the running build with the default
// branch and reports whether the build is behind.
func (s *Kindling) noteBuild(cfg *config.Config, differs bool, built, head string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Reload clears stale status. Publish the comparison only if its
	// configuration is still active.
	if s.config() != cfg {
		return false
	}
	if !differs {
		s.behind = ""
		s.behindSince = time.Time{}
		return false
	}
	if s.behindSince.IsZero() {
		s.behindSince = time.Now()
	}
	s.behind = fmt.Sprintf("default branch %s holds changes under self.sources that this build (%s) lacks; ", issue.ShortSHA(head), issue.ShortSHA(built))
	if cfg.Self.Update {
		s.behind += "kindling updates itself"
		if s.updateError != "" {
			s.behind += ", but " + s.updateError
		}
	} else {
		s.behind += "to run them:" + issue.IndentedRebuild(strings.Join(cfg.Self.Rebuild, "\n"))
	}
	if head != s.behindLogged {
		s.log.Warn(s.behind)
		s.behindLogged = head
	}
	return true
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
	// A folder of its own, so that the service can be given it without the
	// session's other sockets.
	return filepath.Join(runtime, "kindling", hex.EncodeToString(sum[:])[:12]+".sock")
}

// Drain stops dequeueing, admission and resync. Admitted jobs can still take
// slots to finish, and Run returns once they have. Repeating Drain does nothing.
func (s *Kindling) Drain() {
	s.drainOnce.Do(func() {
		s.mu.Lock()
		s.draining = true
		s.sched.Drain()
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
	lock, err := store.LockState(s.config().StateDir)
	if err != nil {
		return nil, nil, err
	}
	created, imported, err := s.store.Create(s.config().Repo)
	if err != nil {
		_ = s.store.Close()
		_ = lock.Close()
		return nil, nil, err
	}
	if imported != 0 {
		s.log.Info("imported the JSON store", "path", s.store.Path(), "documents", imported, "moved", s.store.LegacyArchive())
	} else if created {
		s.log.Info("created an empty store", "path", s.store.Path())
	}
	pending, err := s.store.Open(s.config().Repo)
	if err != nil {
		_ = s.store.Close()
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
// stop: cancelling it cancels in-flight jobs and passes. Drain lets them
// finish. One kindling per state directory: the
// lock file holds a flock for the process's lifetime, so a second kindling fails
// to start instead of doubling every side effect.
func (s *Kindling) Run(ctx context.Context) error {
	lock, pending, err := s.openStore()
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }() // releases the flock
	defer func() { _ = s.store.Close() }()
	// With the state lock held, all roots from previous daemon runs are stale.
	if err := os.RemoveAll(s.attempts.ProfilesDir()); err != nil {
		return err
	}

	account, err := s.gh.Self(ctx)
	if err != nil {
		return err
	}
	s.ws.SetIdentity(account)
	s.self = account.Login
	cfg := s.config()
	s.trusted = cfg.GitHub.Trusted
	s.authors = admittedAuthors(s.self, s.trusted)
	s.publishInterruptedLedgers(ctx, pending)
	if s.defaultBranch, err = s.gh.DefaultBranch(ctx); err != nil {
		return err
	}
	if err := s.ws.Sync(ctx); err != nil {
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
	s.tracker, err = tracker.Start(s.gh, s.Render, s.log)
	if err != nil {
		return err
	}
	defer func() { _ = s.tracker.Close() }()

	// loop ends with the hard stop or a drain; jobs and passes in hand use ctx.
	loop, stopLoop := context.WithCancel(ctx)
	defer stopLoop()
	go func() {
		select {
		case <-s.drained:
			stopLoop()
		case <-loop.Done():
		}
	}()

	go s.resyncLoop(loop, ctx)
	s.reconcileQueue(loop, ctx)

	// Close admission under the same lock as the repository job's
	// WaitGroup.Add, including when a hard stop bypasses Drain.
	s.mu.Lock()
	s.draining = true
	s.sched.Drain()
	s.mu.Unlock()
	err = s.finish(ctx)
	if err == nil && ctx.Err() == nil {
		s.rebuildAfterDrain(ctx)
	}
	return err
}

const maxPasses = 4

func (s *Kindling) reconcileQueue(loop, ctx context.Context) {
	permits := make(chan struct{}, maxPasses)
	var passes sync.WaitGroup
	defer passes.Wait()
	for {
		select {
		case permits <- struct{}{}:
		case <-loop.Done():
			return
		}
		n, ok := s.sched.Next(loop)
		if !ok {
			return
		}
		passes.Go(func() {
			defer func() { <-permits }()
			reconcileErr := s.reconcileListed(ctx, n)
			if ctx.Err() != nil {
				reconcileErr = nil
			}
			s.settleReconcile(n, reconcileErr)
			s.reconciled(n)
			// Keep n in flight until its fingerprint and retry state are settled.
			s.sched.Done(n)
			if s.sched.Snapshot().Idle() {
				s.logIfIdle()
			}
		})
	}
}

func (s *Kindling) settleReconcile(n int, err error) {
	switch {
	case errors.Is(err, filing.ErrSplitPending):
		s.log.Debug("waiting for epic split", "issue", n)
	case err != nil:
		s.log.Error("reconcile", "issue", n, "err", err)
		s.retrySoon(n, err)
		return
	}
	s.mu.Lock()
	delete(s.failures, n)
	s.mu.Unlock()
}

// retryDelays are the waits before a failed reconcile is queued again, for a
// failure that passes quickly, such as a read that does not yet show a write.
// After them the resync retries the issue at each poll.
var retryDelays = []time.Duration{5 * time.Second, 15 * time.Second}

// retrySoon queues issue n again after the next delay, with jitter. A spent
// rate limit is left to the resync, since an early retry would only spend more.
func (s *Kindling) retrySoon(n int, err error) {
	var limited *github.ErrRateLimited
	if errors.As(err, &limited) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	failed := s.failures[n]
	if failed >= len(retryDelays) {
		return
	}
	if s.failures == nil {
		s.failures = map[int]int{}
	}
	s.failures[n]++
	d := retryDelays[failed]
	time.AfterFunc(d+rand.N(d/2), func() { s.sched.Add(n) })
}

// finish waits for the jobs in flight. A drain lets them complete. A hard stop
// cancels their contexts and gives them time to exit. The next run recovers
// whatever a job left half done from GitHub and the store.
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
	s.log.Info("kindling jobs finished")
	if s.config().StateDir == "" {
		return nil
	}
	return os.RemoveAll(s.attempts.ProfilesDir())
}
