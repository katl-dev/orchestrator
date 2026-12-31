// Package control runs kindling's loop and wires its parts together. It owns
// when an issue is looked at and when its step may run: the resync poll, the
// queue's passes, admission of jobs, their suspension and settlement, delivery
// in merge order, the drain and switch to a newer build, and what the status
// API reports of the loop. Its state is what only the running loop knows.
//
// It does not own what a step is, how an issue is read or what a step does. A
// new fact about an issue belongs in observe, a new rule for the next step in
// decide, a model job under jobs, and a rule over one subject in the package of
// that subject, such as lane, spend, publish, hold, backlog, filing or finish, or a
// package of its own below this one when none covers it: selection decides which
// issues are worked, recovery which unlisted ones have unfinished work and
// revisit whether an issue needs another pass. Code belongs here only if it
// reads or changes state that exists only while the loop runs, or decides when a
// step runs or whether it may still run. Carrying a step out, including several
// writes in a required order, belongs to the package of that subject, which is
// handed what it needs. Wiring stays here. Models are called only inside jobs.
package control

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/api"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief/facts"
	"github.com/katl-dev/orchestrator/kindling/internal/control/consolidation"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/delivery"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/finish"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/hold"
	"github.com/katl-dev/orchestrator/kindling/internal/control/intake"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/architecture"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/catalog"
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
	"github.com/katl-dev/orchestrator/kindling/internal/control/mainci"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/obsolete"
	"github.com/katl-dev/orchestrator/kindling/internal/control/prlabels"
	"github.com/katl-dev/orchestrator/kindling/internal/control/publish"
	"github.com/katl-dev/orchestrator/kindling/internal/control/revisit"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/control/selection"
	"github.com/katl-dev/orchestrator/kindling/internal/control/selfupdate"
	"github.com/katl-dev/orchestrator/kindling/internal/control/spend"
	"github.com/katl-dev/orchestrator/kindling/internal/control/stage"
	"github.com/katl-dev/orchestrator/kindling/internal/control/statusboard"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/control/tracker"
	"github.com/katl-dev/orchestrator/kindling/internal/control/triagepr"
	"github.com/katl-dev/orchestrator/kindling/internal/control/unblock"
	"github.com/katl-dev/orchestrator/kindling/internal/control/window"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

type Kindling struct {
	publisher *publish.Publisher
	labels    *prlabels.Labels
	delivery  *delivery.Deliverer
	holds     *hold.Holder
	judgments *judgment.Judgments
	unblocker *unblock.Unblocker
	closer    *obsolete.Closer
	completer *finish.Completer
	parents   *finish.Parents
	reader    *observe.Reader
	jobs      decide.Jobs                    // the values a decided step's model job is built from
	cfg       *atomic.Pointer[config.Config] // replaced by Reload; read through config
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

	id         identity
	main       *mainci.Watcher // used by the resync loop only
	windowBusy bool            // repository review job in flight, guarded by mu
	tracker    *tracker.Server

	sched *sched.Scheduler // takes its own lock after mu

	stepMu           sync.Mutex    // serializes reconcile steps, acquired before the filer's placement lock or mu
	merges           atomic.Uint64 // direct merge calls completed, including errors
	dependencyWrites atomic.Uint64 // dependency link calls completed, including errors

	inflight sync.WaitGroup // jobs in flight, awaited before Run returns

	mu       sync.Mutex
	life     lifecycle
	running  map[int]*attempt.Job // runtime state: jobs in flight, lost on restart
	window   *attempt.Job         // the window review, which is not an issue job
	statuses statusboard.Board
	poll     pollResults

	updates *selfupdate.Updater // takes its own locks after mu
	intake  *intake.Intake
	display *stage.Display // takes its own lock

	works   selection.Rules
	revisit revisit.Board // guarded by mu

	board lane.Board // shared capacity and the merge order, guarded by mu

	resyncMu sync.Mutex // serializes graph reads through publication

	ranks *backlog.Ranking // the order issues take slots in, as last resynced

	facts *facts.Facts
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
	observe.Records
}

// authorText is what the jobs that change code read: the shared sections and
// what their role is asked.
type authorText struct {
	*facts.Facts
	*author.Briefs
}

// Selects lets a brief ask whether an issue is still admitted.
func (t loopText) Selects(i github.Issue) bool { return t.works.Selects(i) }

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
		cfg:       holding(cfg),
		gh:        gh,
		store:     store.New(cfg.StateDir),
		ws:        h.ws,
		tracker:   h.tracker,
		CA:        h.CA,
		harnesses: harnesses,
		log:       log,
		life:      newLifecycle(),
		running:   map[int]*attempt.Job{},
		statuses:  statusboard.New(),
		ranks:     &backlog.Ranking{},
	}
	s.sched = sched.New(sched.Options{Slots: cfg.Slots, Order: s.ranks, QueueClaims: cfg.IssueStatus.Enabled()})
	s.works = selection.Rules{Config: s.config, Trusts: s.id.trusts, AwaitsKind: func(i github.Issue) bool { return s.intake.AwaitsKind(i) }}
	chooser := judges.New(s.config)
	s.updates = selfupdate.New(s.config, s.log, s.ws, s.id.defaultRef)
	s.facts = &facts.Facts{
		Log:        s.log,
		GitHub:     s.gh,
		Repo:       func() string { return s.gh.Repo },
		Published:  s.store.Published,
		Trusts:     s.id.trusts,
		DefaultRef: s.id.defaultRef,
		Git:        s.ws,
		Waits:      s.publishedWaits,
	}
	recorded := observe.Records{GitHub: s.gh}
	s.publisher = &publish.Publisher{
		Store:         s.store,
		GitHub:        s.gh,
		Log:           s.log,
		Trusts:        s.id.trusts,
		Repo:          func() string { return s.config().Repo },
		DefaultBranch: func() string { return s.id.defaultBranch },
	}
	s.labels = prlabels.New(s.gh, s.store, func() config.Issues { return s.config().Issues }, func() string { return s.id.self })
	s.delivery = &delivery.Deliverer{
		Store:         s.store,
		Git:           s.ws,
		GitHub:        s.gh,
		Publisher:     s.publisher,
		Log:           s.log,
		DefaultBranch: func() string { return s.id.defaultBranch },
	}
	s.judgments = &judgment.Judgments{
		GitHub:    s.gh,
		Publisher: s.publisher,
		Admitted:  s.facts.Admitted,
		Selects:   s.works.Selects,
		Wake:      s.sched.Add,
		Self:      func() string { return s.id.self },
		Trusted:   func() []string { return s.id.trusted },
	}
	told := loopText{s, s.facts, s.judgments, recorded}
	s.holds = &hold.Holder{
		Store:           s.store,
		Publisher:       s.publisher,
		GitHub:          s.gh,
		Log:             s.log,
		Wake:            s.sched.Add,
		Append:          s.publisher.Append,
		Reversal:        s.judgments.Reversal,
		LastCheckReport: s.facts.LastCheckReport,
	}
	s.filer = filing.New(filing.Deps{
		Config:     s.config,
		Log:        s.log,
		GitHub:     s.gh,
		Repo:       func() string { return s.gh.Repo },
		Store:      s.store,
		Repository: window.Repository{Store: s.spreadRow()},
		Self:       func() string { return s.id.self },
		Trusts:     s.id.trusts,
		Selects:    s.works.Selects,
		Render:     s.facts.Render,
		Recorded:   recorded.RecordedIssue,
		OpenPRs:    s.openPRsByIssue,
		Display:    s.publisher.Record,
		Wake:       s.sched.Add,
		ChildLimit: func() int { return s.childLimit },
		LinkWrites: &s.dependencyWrites,
	})
	prs := &triagepr.Guard{GitHub: s.gh, Git: s.ws, Publisher: s.publisher}
	s.unblocker = &unblock.Unblocker{
		GitHub:       s.gh,
		Store:        s.store,
		Filer:        s.filer,
		PullRequests: prs,
		Publisher:    s.publisher,
		Git:          s.ws,
		Log:          s.log,
		Append:       s.publisher.Append,
		Refresh:      func(ctx context.Context) { s.inflight.Go(func() { s.resync(ctx) }) },
	}
	s.closer = &obsolete.Closer{
		GitHub:       s.gh,
		Store:        s.store,
		Filer:        s.filer,
		PullRequests: prs,
		Publisher:    s.publisher,
		Repo:         func() string { return s.gh.Repo },
		Render:       s.facts.Render,
	}
	s.main = mainci.New(s.gh, s.filer, func() string { return s.id.defaultBranch })
	s.intake = intake.New(intake.Deps{
		Config:  s.config,
		Log:     s.log,
		GitHub:  s.gh,
		Store:   s.store,
		Corpus:  s.filer,
		Self:    func() string { return s.id.self },
		Trusts:  s.id.trusts,
		Selects: s.works.Selects,
		Record:  s.publisher.Record,
		Publish: s.publisher.Pending,
	})
	s.display = stage.New(s.config, s.log, s.gh)
	heads := consolidation.New(s.config, s.id.defaultRef, s.log, s.ws, s.gh, s.filer, s.id.trusts)
	met := &author.MetChecker{Base: s.id.defaultRef, Git: s.ws}
	s.reader = &observe.Reader{
		Config:        s.config,
		Log:           s.log,
		GitHub:        s.gh,
		Store:         s.store,
		Git:           s.ws,
		Filer:         s.filer,
		Publisher:     s.publisher,
		Consolidation: heads,
		Updates:       s.updates,
		Facts:         s.facts,
		Recorded:      recorded.RecordedIssue,
		Trusts:        s.id.trusts,
		TrustedLogins: func() []string { return s.id.trusted },
		Self:          func() string { return s.id.self },
		DefaultBranch: func() string { return s.id.defaultBranch },
		DefaultRef:    s.id.defaultRef,
	}
	s.completer = &finish.Completer{
		GitHub:        s.gh,
		Store:         s.store,
		Filer:         s.filer,
		Publisher:     s.publisher,
		Log:           s.log,
		Append:        s.publisher.Append,
		Repo:          func() string { return s.config().Repo },
		DefaultBranch: func() string { return s.id.defaultBranch },
	}
	s.parents = &finish.Parents{
		GitHub:    s.gh,
		Store:     s.store,
		Reader:    s.reader,
		Publisher: s.publisher,
		Log:       s.log,
		Selects:   s.works.Selects,
		Trusts:    s.id.trusts,
		Repo:      func() string { return s.gh.Repo },
		Wake:      s.sched.Add,
	}
	s.jobs.Review = reviewjob.New(s.config, s.id.defaultRef, s.log, chooser, s.ws, s.facts, heads, s.filer, s.gh)
	s.jobs.Recheck = recheck.New(s.id.defaultRef, chooser, s.ws, s.facts)
	s.jobs.ArchReview = architecture.New(s.config, s.id.defaultRef, s.log, chooser, s.ws, s.facts, s.gh, s.id.trusts, s.unitRows)
	s.jobs.Triage = triage.New(s.config, s.id.defaultRef, told, s.store).WithReplacementEvidence(s.reader)
	s.jobs.Requirement = requirement.New(s.config, s.id.defaultRef, chooser, s.ws, s.gh, told)
	s.jobs.Grouping = epicsplit.New(s.config, s.id.defaultRef)
	s.jobs.Closure = closure.New(s.config, s.id.defaultRef, told)
	s.jobs.Plan = plan.New(s.config, s.id.defaultRef, met, s.ws, s.facts, s.store)
	s.jobs.Scout = scout.New(s.config, s.id.defaultRef, s.ws, s.facts)
	s.attempts = &attempt.Runner{
		Config:       s.config,
		Workspace:    s.ws,
		Harnesses:    s.harnesses,
		Slots:        s.sched,
		Machines:     s.store,
		Log:          s.log,
		Launches:     func(n int) attempt.Ledger { return spend.For(s.store, n) },
		ResultSchema: catalog.ResultSchema,
		Tracker: func() *agent.MCPServer {
			return &agent.MCPServer{Name: "tracker", URL: s.tracker.URL(), Token: s.tracker.Token()}
		},
		CA:         func() string { return s.CA },
		DefaultRef: s.id.defaultRef,
	}
	asked := authorText{s.facts, briefsFor(s)}
	mechanic := mechanicFor(s)
	s.jobs.Fix = fix.New(mechanic, s.ws, asked)
	s.jobs.Nits = nits.New(s.config, s.id.defaultRef, mechanic, s.ws)
	s.jobs.RestoreNits = nits.NewRestore(s.ws)
	writer := authorFor(s, mechanic, met, asked)
	s.jobs.Implement = implement.New(s.config, s.id.defaultRef, s.attempts.CanResume, s.log, writer, s.ws, asked)
	s.jobs.Rebase = rebase.New(s.config, s.id.defaultRef, s.attempts.CanResume, s.log, mechanic, writer, s.ws, asked)
	s.jobs.Risk = risk.New(s.config, s.id.defaultRef, s.ws, s.facts)
	s.unblocker.CheckDiagnosisSource = s.reader.CheckDiagnosisSource
	s.jobs.Diagnose = diagnose.New(s.config, s.id.defaultRef, chooser.Family, s.ws, s.updates, s.facts, s.reader)
	s.warnConfig(cfg)
	return s
}

// briefsFor, mechanicFor and authorFor wire what the jobs that change code are
// built from. s.attempts and s.reader must be set.
func briefsFor(s *Kindling) *author.Briefs {
	return &author.Briefs{
		Config:        s.config,
		Log:           s.log,
		Facts:         s.facts,
		GitHub:        s.gh,
		Git:           s.ws,
		Epics:         s.openEpics,
		Sandbox:       s.attempts,
		Consolidation: s.reader.Consolidation,
	}
}

func mechanicFor(s *Kindling) *author.Mechanic {
	return &author.Mechanic{Config: s.config, Base: s.id.defaultRef, Git: s.ws, CanResume: s.attempts.CanResume, Drafts: s.filer, Text: s}
}

func authorFor(s *Kindling, mechanic *author.Mechanic, met *author.MetChecker, text authorText) *author.Author {
	return &author.Author{Config: s.config, Base: s.id.defaultRef, CanResume: s.attempts.CanResume, Log: s.log, Mechanic: mechanic, Met: met, Git: s.ws, Drafts: s.filer, Text: text}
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
	if err := cur.CheckReload(next); err != nil {
		return err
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
	s.revisit.SweepNext()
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

// workContext binds every pass and job to the drain while preserving the hard
// stop context for a running turn and its local checkpoint.
func (s *Kindling) workContext(hard context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := jobs.WorkContext(hard)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.life.draining {
		cancel()
	} else {
		s.life.cancelWork = cancel
	}
	return ctx, cancel
}

// Drain closes admission and cancels work. Admitted agent turns can finish.
func (s *Kindling) Drain() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drainLocked()
}

func (s *Kindling) drainLocked() {
	if s.life.draining {
		return
	}
	s.sched.Drain(s.life.closeAdmission)
	s.log.Info("kindling draining: running agent turns finish, everything else is cancelled. Interrupt again to cancel the turns")
}

// openPRsByIssue reads the open delivery pull requests by issue.
func (s *Kindling) openPRsByIssue(ctx context.Context) (map[int]*github.PR, error) {
	prs, err := s.gh.OpenPRs(ctx)
	if err != nil {
		return nil, err
	}
	return issue.OpenByIssue(prs, s.gh.Repo), nil
}

// Run reconciles until Drain is called or the hard stop cancels all work.
// A drain waits only for admitted agent turns and the steps that save them.
// One kindling per state directory: the
// lock file holds a flock for the process's lifetime, so a second kindling fails
// to start instead of doubling every side effect.
func (s *Kindling) Run(hard context.Context) (runErr error) {
	ctx, cancel := s.workContext(hard)
	defer cancel()
	lock, pending, err := s.store.Start(s.config().Repo, s.log)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }() // releases the flock
	defer func() { _ = s.store.Close() }()
	// With the state lock held, all roots from previous daemon runs are stale.
	if err := os.RemoveAll(s.attempts.ProfilesDir()); err != nil {
		return err
	}

	// A drain during startup is a successful stop.
	starting := true
	defer func() {
		if starting && ctx.Err() != nil && hard.Err() == nil {
			runErr = nil
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	account, err := s.gh.Self(ctx)
	if err != nil {
		return err
	}
	s.ws.SetIdentity(account)
	cfg := s.config()
	s.id.signIn(account.Login, cfg.GitHub.Trusted)
	s.publisher.Interrupted(ctx, pending)
	if s.id.defaultBranch, err = s.gh.DefaultBranch(ctx); err != nil {
		return err
	}
	if err := s.ws.Sync(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.log.Info("kindling started", "repo", s.config().Repo, "as", s.id.self, "account_id", account.ID, "labels", s.config().Issues.Labels, "slots", s.config().Slots)

	srv, err := api.Serve(s.config().StateDir, s.apiBackend(ctx))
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

	starting = false
	s.inflight.Go(func() { s.resyncLoop(ctx) })
	s.reconcileQueue(ctx)

	// Close admission under the same lock as the repository job's
	// WaitGroup.Add, including when a hard stop bypasses Drain.
	s.mu.Lock()
	s.sched.Drain(s.life.closeAdmission)
	s.mu.Unlock()
	return s.finish(hard)
}

const maxPasses = 4

func (s *Kindling) reconcileQueue(ctx context.Context) {
	permits := make(chan struct{}, maxPasses)
	var passes sync.WaitGroup
	defer passes.Wait()
	for {
		select {
		case permits <- struct{}{}:
		case <-ctx.Done():
			return
		}
		n, ok := s.sched.Next(ctx)
		if !ok {
			return
		}
		passes.Go(func() {
			defer func() { <-permits }()
			reconcileErr := s.reconcileListed(ctx, n)
			if ctx.Err() == nil {
				s.settleReconcile(n, reconcileErr)
				s.reconciled(n)
			}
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
	s.revisit.Settled(n)
	s.mu.Unlock()
}

// retrySoon queues issue n again after a delay while revisit allows it.
func (s *Kindling) retrySoon(n int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, retry := s.revisit.Failed(n, err); retry {
		time.AfterFunc(d, func() { s.sched.Add(n) })
	}
}

// finish waits for cancelled work to exit and for running agent turns to
// finish and save their results. A hard stop bounds that wait.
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
