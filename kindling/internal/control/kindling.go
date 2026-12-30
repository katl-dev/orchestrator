// Package control is kindling's control loop: it has package observe read each
// selected issue, has package decide choose one next step, takes it and
// requeues.
// Models are called only inside jobs.
package control

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"os"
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
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief/facts"
	"github.com/katl-dev/orchestrator/kindling/internal/control/consolidation"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/hold"
	"github.com/katl-dev/orchestrator/kindling/internal/control/intake"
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
	"github.com/katl-dev/orchestrator/kindling/internal/control/judgment"
	"github.com/katl-dev/orchestrator/kindling/internal/control/lane"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/mainci"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/obsolete"
	"github.com/katl-dev/orchestrator/kindling/internal/control/publish"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/control/selfupdate"
	"github.com/katl-dev/orchestrator/kindling/internal/control/spend"
	"github.com/katl-dev/orchestrator/kindling/internal/control/stage"
	"github.com/katl-dev/orchestrator/kindling/internal/control/status"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/control/tracker"
	"github.com/katl-dev/orchestrator/kindling/internal/control/triagepr"
	"github.com/katl-dev/orchestrator/kindling/internal/control/unblock"
	"github.com/katl-dev/orchestrator/kindling/internal/control/window"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

type Kindling struct {
	publisher     *publish.Publisher
	holds         *hold.Holder
	judgments     *judgment.Judgments
	unblocker     *unblock.Unblocker
	closer        *obsolete.Closer
	judges        judges.Chooser
	consolidation *consolidation.Heads
	reader        *observe.Reader
	met           *author.MetChecker
	jobs          decide.Jobs // the values a decided step's model job is built from
	mechanic      *author.Mechanic
	author        *author.Author
	cfg           *atomic.Pointer[config.Config] // replaced by Reload; read through config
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
	main          *mainci.Watcher // used by the resync loop only
	// failures counts each issue's consecutive failed reconciles, guarded by mu.
	failures   map[int]int
	windowBusy bool // repository review job in flight, guarded by mu
	tracker    *tracker.Server

	sched *sched.Scheduler // takes its own lock after mu

	stepMu           sync.Mutex    // serializes reconcile steps, acquired before the filer's placement lock or mu
	merges           atomic.Uint64 // direct merge calls completed, including errors
	dependencyWrites atomic.Uint64 // dependency link calls completed, including errors

	inflight  sync.WaitGroup // jobs in flight, awaited before Run returns
	drainOnce sync.Once
	drained   chan struct{} // closed by Drain
	stop      chan struct{} // closed by Stop

	mu        sync.Mutex
	draining  bool                      // set by Drain
	switching bool                      // set only by a switch drain, never by Stop
	running   map[int]*attempt.Job      // runtime state: jobs in flight, lost on restart
	window    *attempt.Job              // the window review, which is not an issue job
	status    map[int]status.IssueState // the last decision per issue, for the API
	merged    map[int]ledger.Ledger     // issues observed merged during this process
	selected  map[int]bool              // the last successful resync
	idle      string                    // the idle summary last logged, or "" while there is work

	updates *selfupdate.Updater // takes its own locks after mu
	intake  *intake.Intake
	display *stage.Display // takes its own lock

	// The switch to a newer build, guarded by mu.
	awaitingBuild map[int]bool // issues whose next step needs a newer build
	next          string       // the binary to run after the drain
	nextCommit    string       // the commit that produced next
	stopped       bool         // the operator asked kindling to exit

	// listed is each ready issue's fingerprint as the last resync read it, and
	// seen its fingerprint when it was last reconciled without error. swept is
	// when a resync last queued every ready issue.
	listed map[int]string
	seen   map[int]string
	swept  time.Time

	board lane.Board // shared capacity and the merge order, guarded by mu

	// awaiting holds the issues the first resync queued that are not yet
	// reconciled, nil until that resync has chosen them; synced is true once it
	// is done and every one of them has been reconciled.
	awaiting map[int]bool
	synced   bool

	// epicOf, epics and reports are what the last resync found about epics.
	// mu guards them and epicsRead.
	epicOf  map[int]int // an issue to its nearest open epic ancestor
	epics   []intake.EpicState
	reports []intake.Report
	// epicsRead is true once keepEpics has read the open epics since startup.
	// Before then, empty epics means unknown.
	epicsRead bool

	stalls        backlog.Stalls    // the last complete dependency report
	loggedStalls  map[string]string // rendered warnings by issue or cycle identity
	stalledLogged bool
	waitGraph     *backlog.Graph // the last complete wait graph, guarded by mu

	resyncMu sync.Mutex // serializes graph reads through publication

	ranks *backlog.Ranking // the order issues take slots in, as last resynced

	facts  *facts.Facts
	briefs *author.Briefs
}

// requirementComments is the comments a triager reads beside a judgment.
type requirementComments interface {
	RequirementComments(ctx context.Context, n int) ([]github.Comment, error)
}

// loopText is the shared sections and the facts of an issue only the loop
// holds.
type loopText struct {
	*Kindling
	*facts.Facts
	requirementComments
}

// authorText is what the jobs that change code read: the shared sections and
// what their role is asked.
type authorText struct {
	*facts.Facts
	*author.Briefs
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
		status:        map[int]status.IssueState{},
		seen:          map[int]string{},
		loggedStalls:  map[string]string{},
		awaitingBuild: map[int]bool{},
		ranks:         &backlog.Ranking{},
	}
	s.sched = sched.New(sched.Options{Slots: cfg.Slots, Order: s.ranks, QueueClaims: cfg.IssueStatus.Enabled()})
	s.judges = judges.New(s.config)
	s.updates = selfupdate.New(s.config, s.log, s.ws, s.defaultRef)
	s.facts = &facts.Facts{
		Log: s.log, GitHub: s.gh, Repo: func() string { return s.gh.Repo }, Published: s.store.Published,
		Trusts: s.trusts, DefaultRef: s.defaultRef, Git: s.ws, Waits: s.publishedWaits,
	}
	s.publisher = &publish.Publisher{
		Store: s.store, GitHub: s.gh, Log: s.log, Trusts: s.trusts,
		Repo: func() string { return s.config().Repo }, DefaultBranch: func() string { return s.defaultBranch },
	}
	s.judgments = &judgment.Judgments{
		GitHub: s.gh, Publisher: s.publisher, Admitted: s.facts.Admitted, Selects: s.Selects, Wake: s.sched.Add,
		Self: func() string { return s.self }, Trusted: func() []string { return s.trusted },
	}
	told := loopText{s, s.facts, s.judgments}
	s.holds = &hold.Holder{
		Store: s.store, Publisher: s.publisher, GitHub: s.gh, Log: s.log, Wake: s.sched.Add,
		Append:   func(ctx context.Context, n int, a ledger.Attempt) error { return s.appendAttempt(ctx, nil, n, a) },
		Reversal: s.judgments.Reversal, LastCheckReport: s.facts.LastCheckReport,
	}
	s.filer = filing.New(filing.Deps{
		Config: s.config, Log: s.log, GitHub: s.gh, Repo: func() string { return s.gh.Repo }, Store: s.store, Repository: window.Repository{Store: s.spreadRow()},
		Self: func() string { return s.self }, Trusts: s.trusts, Selects: s.Selects, Render: s.facts.Render,
		Recorded: s.RecordedIssue, OpenPRs: s.openPRsByIssue,
		Display: s.publisher.Record, Wake: s.sched.Add, ChildLimit: func() int { return s.childLimit }, LinkWrites: &s.dependencyWrites,
	})
	prs := &triagepr.Guard{GitHub: s.gh, Git: s.ws, Publisher: s.publisher}
	s.unblocker = &unblock.Unblocker{
		GitHub: s.gh, Store: s.store, Filer: s.filer, PullRequests: prs, Publisher: s.publisher, Git: s.ws, Log: s.log,
		Append:  func(ctx context.Context, n int, a ledger.Attempt) error { return s.appendAttempt(ctx, nil, n, a) },
		Refresh: func(ctx context.Context) { s.inflight.Go(func() { s.resync(ctx) }) },
	}
	s.closer = &obsolete.Closer{
		GitHub: s.gh, Store: s.store, Filer: s.filer, PullRequests: prs, Publisher: s.publisher,
		Repo: func() string { return s.gh.Repo }, Render: s.facts.Render,
	}
	s.main = mainci.New(s.gh, s.filer, func() string { return s.defaultBranch })
	s.intake = intake.New(intake.Deps{
		Config: s.config, Log: s.log, GitHub: s.gh, Store: s.store, Corpus: s.filer,
		Self: func() string { return s.self }, Trusts: s.trusts, Selects: s.Selects,
		Record: s.publisher.Record, Publish: s.publisher.Pending,
	})
	s.display = stage.New(s.config, s.log, s.gh)
	s.consolidation = consolidation.New(s.config, s.defaultRef, s.log, s.ws, s.gh, s.filer, s.trusts)
	s.met = &author.MetChecker{Base: s.defaultRef, Git: s.ws}
	s.reader = &observe.Reader{
		Config: s.config, Log: s.log, GitHub: s.gh, Store: s.store, Git: s.ws, Filer: s.filer, Publisher: s.publisher,
		Consolidation: s.consolidation, Updates: s.updates, Facts: s.facts, Recorded: s.RecordedIssue, Trusts: s.trusts,
		TrustedLogins: func() []string { return s.trusted }, Self: func() string { return s.self },
		DefaultBranch: func() string { return s.defaultBranch }, DefaultRef: s.defaultRef,
	}
	s.jobs.Review = reviewjob.New(s.config, s.defaultRef, s.log, s.judges, s.ws, s.facts, s.consolidation, s.filer, s.gh)
	s.jobs.Recheck = recheck.New(s.defaultRef, s.judges, s.ws, s.facts)
	s.jobs.ArchReview = architecture.New(s.config, s.defaultRef, s.log, s.judges, s.ws, s.facts, s.gh, s.trusts, s.unitRows)
	s.jobs.Triage = triage.New(s.config, s.defaultRef, told, s.store)
	s.jobs.Requirement = requirement.New(s.config, s.defaultRef, s.judges, s.ws, s.gh, told)
	s.jobs.Grouping = epicsplit.New(s.config, s.defaultRef)
	s.jobs.Closure = closure.New(s.config, s.defaultRef, told)
	s.jobs.Plan = plan.New(s.config, s.defaultRef, s.met, s.ws, s.facts, s.store)
	s.jobs.Scout = scout.New(s.config, s.defaultRef, s.ws, s.facts)
	s.attempts = &attempt.Runner{
		Config: s.config, Workspace: s.ws, Harnesses: s.harnesses, Slots: s.sched, Machines: s.store, Log: s.log,
		Launches:     func(n int) attempt.Ledger { return spend.For(s.store, n) },
		ResultSchema: resultSchema,
		Tracker: func() *agent.MCPServer {
			return &agent.MCPServer{Name: "tracker", URL: s.tracker.URL(), Token: s.tracker.Token()}
		},
		CA:         func() string { return s.CA },
		DefaultRef: s.defaultRef,
	}
	asked := authorText{s.facts, &author.Briefs{
		Config: s.config, Log: s.log, Facts: s.facts, GitHub: s.gh, Git: s.ws,
		Epics: s.openEpics, Sandbox: s.attempts, Consolidation: s.consolidation,
	}}
	s.briefs = asked.Briefs
	s.mechanic = &author.Mechanic{Config: s.config, CanResume: s.attempts.CanResume, Halt: s.switchHalt, Drafts: s.filer, Text: s}
	s.jobs.Fix = fix.New(s.mechanic, s.ws, asked)
	s.jobs.Nits = nits.New(s.config, s.defaultRef, s.mechanic, s.ws)
	s.jobs.RestoreNits = nits.NewRestore(s.ws)
	s.author = &author.Author{Config: s.config, Base: s.defaultRef, CanResume: s.attempts.CanResume, Halt: s.switchHalt, Log: s.log, Mechanic: s.mechanic, Met: s.met, Git: s.ws, Drafts: s.filer, Text: asked}
	s.jobs.Implement = implement.New(s.config, s.defaultRef, s.attempts.CanResume, s.log, s.author, s.ws, asked)
	s.jobs.Rebase = rebase.New(s.config, s.defaultRef, s.attempts.CanResume, s.log, s.mechanic, s.author, s.ws, asked)
	s.jobs.Risk = risk.New(s.config, s.defaultRef, s.ws, s.facts)
	s.jobs.Diagnose = diagnose.New(s.config, s.defaultRef, s.judges.Family, s.ws, s.updates, s.facts)
	s.warnConfig(cfg)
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
	s.updates.Reconfigure(func() { s.cfg.Store(next) })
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

// checkBuild runs in resync order, which keeps the updater's checks from
// overlapping.
func (s *Kindling) checkBuild(ctx context.Context) error {
	head, err := s.updates.Check(ctx)
	if err != nil || head == "" {
		return err
	}
	s.considerUpdate(ctx, head)
	return nil
}

// defaultRef returns the remote-tracking ref for the configured default branch.
// Its prefix must change together with the fetch refspec configured by gitws.Workspace.Sync.
func (s *Kindling) defaultRef() string {
	return "origin/" + s.defaultBranch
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

// trusts reports whether text by login may reach a model.
func (s *Kindling) trusts(login string) bool { return slices.Contains(s.authors, login) }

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
	s.publisher.Interrupted(ctx, pending)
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
	s.tracker, err = tracker.Start(s.gh, s.facts.Render, s.log)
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
	go func() { s.inflight.Wait(); close(done) }()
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

// RecordedIssue is issue n as a record names it. A missing recorded issue is
// neither open nor completed. It neither blocks the source nor earns split
// credit.
func (s *Kindling) RecordedIssue(ctx context.Context, n int) (github.Issue, error) {
	ghIssue, err := s.gh.Issue(ctx, n)
	if github.IsNotFound(err) {
		return github.Issue{}, nil
	}
	return ghIssue, err
}
