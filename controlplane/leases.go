package controlplane

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/buildidentity"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

// LeaseConfig sets the control plane build, heartbeat threshold and world hold.
// The lease grace by priority comes from the target configuration's [work] table.
type LeaseConfig struct {
	ControlPlaneBuild string
	LostAfter         time.Duration
	WorldHold         time.Duration
	Now               func() time.Time
	// Admit can defer a grant without consuming its queued demand.
	Admit func(Grant) bool
	// SpendTerms observes issue facts before the grant transaction checks spend.
	SpendTerms func(context.Context, int) (SpendTerms, error)
	// Rate supplies a price for an additional model first seen in accepted usage.
	Rate          func(Grant, string) (agent.Price, bool)
	ReadingsDue   func(runner string, labels []string) []string
	RecordReading func(context.Context, string, time.Time, agent.PlanUsage) error
}

// Job describes the demand for an attempt. P0 and Order are
// the Top and Place that WorkOrder gives its item.
type Job struct {
	Grant
	// Owner identifies the controller's demand. The zero value means WorkItem.
	Owner Kind
	// Generation binds a brief assembled from earlier attempts to the next
	// grant it was prepared for. Zero permits any generation.
	Generation int64
	// Expires is the deadline for granting queued demand. Zero has no deadline.
	Expires time.Time

	// Resume is opaque and can be used only on Holder. Brief remains the
	// full context for a fresh turn when the session cannot be resumed.
	Resume, Holder, ResumeBrief string
	readyAt                     time.Time
	awaitingRefresh             bool

	Brief        string
	Labels       []string
	AvoidRunners []string
	JourneySetup *target.UpSetup
	Slots        map[string]int
	Build        bool
	P0           bool
	Order        int64
	Rounds       int

	// Files are inputs to the first turn. Callers must not change their bytes
	// after passing the job to Want.
	Files map[string][]byte

	// TrimFileTails allows sync to shorten diagnostic files to fit the reply.
	TrimFileTails bool
	// WholeFiles names structured inputs that must remain intact.
	WholeFiles []string

	// ResultContext is optional and applies only to model jobs.
	ResultContext *ResultContext
}

// ResultContext supplies the facts the runner needs to validate a result.
type ResultContext struct {
	// RequestKind is plan, workflow or journey for a Planner request.
	RequestKind     string
	MarkConfigured  bool
	Marked          bool
	HasWorkflow     bool
	LaterRound      bool
	EarlierFindings int
	// Each finding has an entry, even when it has no sites.
	Elsewhere [][]field.Location
	// OpenIssues lists the intake matches for those same numbered findings.
	OpenIssues   [][]int
	FollowUpKeys []string
	// SpikeDependants, SpikeFiledByLoop and RequiredSection check an
	// Investigator result against what its grant showed.
	SpikeDependants  []int
	SpikeFiledByLoop bool
	RequiredSection  string
	// ReleaseCandidates and ReleaseCapacity check the plan against what its grant showed.
	ReleaseCandidates []int
	ReleaseCapacity   int
	Architecture      *roles.ArchitectureContext
	// Refusal reports that the judged release run failed in the target's configured decide job.
	Refusal bool
}

// SyncReport holds the runner's available capacity and outstanding attempts.
type SyncReport struct {
	Build                      string
	Labels                     []string
	FreeSlots                  map[string]int
	TotalSlots                 map[string]int
	BuildQueued                bool
	SupportsGateBase           bool
	SupportsStructuralSpread   bool
	SupportsScreenedWorldCalls bool
	Attempts                   []AttemptReport
	WorkItems                  []string // Work items the runner holds a directory for.
	Pushes                     []PushReport
	Readings                   []PlanUsageReading
	// EnvironmentError is set while the runner's default-branch shell does not realise.
	EnvironmentError  string
	RemovalFailures   []RemovalFailure
	DiskBytes         map[string]int64
	DiskOrphans       map[string]int64
	CredentialMatches map[string]int64
	MachineRecords    []MachineReport
	// AdmitGrant reports whether a candidate fits beside the answer, which holds
	// every report decision and committed grant. An accepted candidate can still
	// be rejected at commit, so count it as granted only once it appears in the answer.
	// It may shorten the candidate's files when TrimFileTails is set.
	AdmitGrant func(SyncAnswer, *LeaseGrant) bool
}

// PlanUsageReading carries one observation of a pool's reported limits.
type PlanUsageReading struct {
	Pool       string
	ObservedAt time.Time
	Usage      agent.PlanUsage
}

// AttemptReport identifies a held lease and optionally carries turn usage and the result.
type AttemptReport struct {
	ID         string
	Generation int64
	Result     *AttemptResult
	Turns      []TurnUsage
}

// PushReport is a runner's report of a commit it pushed to an attempt ref.
type PushReport struct {
	Push
	Generation int64
}

// PushAck settles a push report. Moved is true when the WorkItem's branch
// holds the commit.
type PushAck struct {
	AttemptID string
	Number    int64
	Moved     bool
}

// SyncAnswer gives the runner its lease decisions and committed acknowledgements.
type SyncAnswer struct {
	Granted                    []LeaseGrant
	Renewed                    []Renewal
	Stop                       []string
	Acknowledged               []string
	PushAcks                   []PushAck
	UsageSequences             map[string]int64
	ReadPlanUsage              []string
	MachineRecordsAcknowledged []string
	Released                   []string
	// Environment, CommandTimeout and ConfigCommit are the target
	// configuration's current settings and commit. They are set only for a
	// runner that reports an environment error, and while one is recorded.
	Environment    *target.Environment
	CommandTimeout time.Duration
	ConfigCommit   string
	// RejectedConfigCommit identifies a head validated by the control plane
	// whose invalid configuration left ConfigCommit in force.
	RejectedConfigCommit string
}

// LeaseGrant carries the stored attempt identity and its dispatch data.
type LeaseGrant struct {
	ID           string
	Generation   int64
	WorkItem     string
	Role         string
	Profile      string
	Brief        string
	Resume       string
	ResumeBrief  string
	Slots        map[string]int
	TimeLeft     time.Duration
	StartHead    string
	ReviewedHead string
	Inputs       KindInputs
	Prepare      []string
	Refresh      []string
	Fix          [][]string
	Context      []string
	Focused      []string
	Check        []string
	Timeout      time.Duration
	Flakes       string
	Environment  target.Environment
	ConfigCommit string
	Rounds       int
	Gates        []LeaseGate
	Journeys     target.Journeys
	JourneySetup *target.UpSetup
	WorldHold    time.Duration
	Files        map[string][]byte

	TrimFileTails bool
	WholeFiles    []string
	ResultContext *ResultContext
}

// LeaseGate is a gate resolved from the target configuration.
type LeaseGate struct {
	Name     string
	Command  []string
	Host     bool
	Timeout  time.Duration
	Request  *target.GateRequest
	Requires []string
}

// Renewal reports the remaining grace on a lease.
type Renewal struct {
	ID       string
	TimeLeft time.Duration
}

// Leases coordinates demand, runner sync and lease expiry.
type Leases struct {
	store *Store
	cfg   LeaseConfig
	start time.Time

	mu     sync.Mutex
	demand map[Key]Job
}

// NewLeases starts a new reconciliation grace for runners with persisted leases.
func NewLeases(store *Store, cfg LeaseConfig) *Leases {
	cfg.LostAfter = cmp.Or(cfg.LostAfter, time.Minute)
	cfg.WorldHold = cmp.Or(cfg.WorldHold, 2*time.Hour)
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Leases{store: store, cfg: cfg, start: cfg.Now(), demand: make(map[Key]Job)}
}

func (job Job) demandKey() Key {
	return Key{Kind: cmp.Or(job.Owner, WorkItem), ID: job.WorkItem}
}

// Want posts or replaces the owner's demand for a WorkItem.
func (l *Leases) Want(job Job) error {
	if job.Resume != "" && (job.Kind() != KindRole || !job.WritesBranch || job.Holder == "" || job.ResumeBrief == "") {
		return errors.New("session resume requires a delivery job, holder and resume brief")
	}
	posted, err := leaseKinds[job.Kind()].want(l, &job)
	if err != nil || !posted {
		return err
	}
	if isJourneyRunner(job) != (job.JourneySetup != nil) {
		return errors.New("journey setup is required exactly for a journey-runner job")
	}
	if job.JourneySetup != nil {
		setup := *job.JourneySetup
		job.JourneySetup = &setup
	}
	if job.Rounds < 0 || job.Rounds > math.MaxInt32 {
		return fmt.Errorf("invalid round limit %d", job.Rounds)
	}
	job.Labels = slices.Clone(job.Labels)
	job.AvoidRunners = slices.Clone(job.AvoidRunners)
	if job.Profile != "" {
		profile, err := agent.ParseProfile(job.Profile)
		if err != nil {
			return err
		}
		job.Labels = append(job.Labels, profile.Harness)
	}
	if rebase, ok := job.Rebase(); ok {
		for _, turn := range rebase.Turns {
			profile, _ := agent.ParseProfile(turn.Profile) // Validated by wantRebase.
			job.Labels = append(job.Labels, profile.Harness)
		}
	}
	for slot, count := range job.Slots {
		if count < 0 || count > math.MaxInt32 {
			return fmt.Errorf("invalid count %d for slot %q", count, slot)
		}
	}
	job.Slots = maps.Clone(job.Slots)
	if err := apitransport.ValidateLeaseFiles(job.Files); err != nil {
		return err
	}
	for _, name := range job.WholeFiles {
		if _, ok := job.Files[name]; !ok {
			return fmt.Errorf("whole lease file %q is missing from Files", name)
		}
	}
	job.Files = maps.Clone(job.Files)
	job.WholeFiles = slices.Clone(job.WholeFiles)
	if job.ResultContext != nil {
		resultContext := *job.ResultContext
		resultContext.Elsewhere = slices.Clone(resultContext.Elsewhere)
		for i, sites := range resultContext.Elsewhere {
			resultContext.Elsewhere[i] = slices.Clone(sites)
		}
		resultContext.OpenIssues = slices.Clone(resultContext.OpenIssues)
		for i, numbers := range resultContext.OpenIssues {
			resultContext.OpenIssues[i] = slices.Clone(numbers)
		}
		job.OpenIssues = resultContext.OpenIssues
		resultContext.FollowUpKeys = slices.Clone(resultContext.FollowUpKeys)
		resultContext.SpikeDependants = slices.Clone(resultContext.SpikeDependants)
		resultContext.ReleaseCandidates = slices.Clone(resultContext.ReleaseCandidates)
		job.ResultContext = &resultContext
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	phase, err := l.store.busyAttemptPhase(context.Background(), job.WorkItem, job.ReviewAttempt)
	if err != nil {
		return err
	}
	if phase == measures.StateEnded {
		return nil
	}
	job.readyAt = l.cfg.Now()
	key := job.demandKey()
	// Reconciliation refreshes demand without extending a session wait.
	if previous, ok := l.demand[key]; ok && previous.Resume == job.Resume && previous.Holder == job.Holder && previous.Generation == job.Generation {
		job.readyAt = previous.readyAt
	}
	l.demand[key] = job
	return nil
}

// Withdraw removes the WorkItem controller's demand for an item.
func (l *Leases) Withdraw(workItem string) {
	l.withdraw(Key{Kind: WorkItem, ID: workItem})
}

// PauseDemand suspends WorkItem demand until Want refreshes it. A resumable
// job keeps its original session deadline across a pending graph read.
func (l *Leases) PauseDemand(workItem string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.discardDemand(Key{Kind: WorkItem, ID: workItem}, true)
}

// WithdrawReview removes the Review controller's demand for an item.
func (l *Leases) WithdrawReview(workItem string) {
	l.withdraw(Key{Kind: Review, ID: workItem})
}

// WithdrawRelease removes the Release controller's demand for a lease.
func (l *Leases) WithdrawRelease(workItem string) {
	l.withdraw(Key{Kind: Release, ID: workItem})
}

func (l *Leases) withdraw(key Key) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.demand, key)
}

// discardDemand runs with the lease mutex held.
func (l *Leases) discardDemand(key Key, preserveSessionWait bool) {
	if job := l.demand[key]; preserveSessionWait && job.Resume != "" {
		job.awaitingRefresh = true
		l.demand[key] = job
		return
	}
	delete(l.demand, key)
}

// Sync records a heartbeat, processes attempts and grants matching demand.
func (l *Leases) Sync(ctx context.Context, runner string, report SyncReport) (SyncAnswer, error) {
	// Reconcile shares this lock so a deadline cannot be evaluated against
	// an older snapshot while a renewal or result is being recorded.
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.cfg.Now()
	if err := l.register(ctx, runnerRecord{
		Name:                       runner,
		Build:                      report.Build,
		Labels:                     report.Labels,
		FreeSlots:                  report.FreeSlots,
		TotalSlots:                 report.TotalSlots,
		BuildQueued:                report.BuildQueued,
		LastSync:                   now.UTC(),
		SupportsScreenedWorldCalls: report.SupportsScreenedWorldCalls,
		EnvironmentError:           report.EnvironmentError,
		RemovalFailures:            report.RemovalFailures,
		DiskBytes:                  report.DiskBytes,
		DiskOrphans:                report.DiskOrphans,
		CredentialMatches:          report.CredentialMatches,
	}); err != nil {
		return SyncAnswer{}, err
	}

	answer := SyncAnswer{UsageSequences: make(map[string]int64)}
	for _, record := range report.MachineRecords {
		stored, err := l.store.RecordMachine(ctx, runner, record.Digest, record.Record)
		if err != nil {
			return SyncAnswer{}, err
		}
		if !stored {
			slog.Warn("drop invalid machine record", "runner", runner, "digest", record.Digest)
			continue
		}
		answer.MachineRecordsAcknowledged = append(answer.MachineRecordsAcknowledged, record.Digest)
	}
	// Pushes come first: a result in the same sync ends its attempt, and a
	// round pushed before it must be judged while the attempt can still be open.
	for _, push := range report.Pushes {
		if err := l.reportPush(ctx, runner, push, now, &answer); err != nil {
			return SyncAnswer{}, err
		}
	}
	if report.EnvironmentError != "" {
		if cfg, commit, rejected := l.store.targetSnapshot(); commit != "" {
			answer.Environment, answer.CommandTimeout = &cfg.Environment, cfg.Commands.Timeout.Duration
			answer.ConfigCommit, answer.RejectedConfigCommit = commit, rejected
		}
	}
	for _, attempt := range report.Attempts {
		if err := l.reportAttempt(ctx, runner, attempt, now, &answer); err != nil {
			return SyncAnswer{}, err
		}
	}
	if l.cfg.RecordReading != nil {
		for _, reading := range report.Readings {
			if err := l.cfg.RecordReading(ctx, reading.Pool, reading.ObservedAt, reading.Usage); err != nil {
				slog.Warn("drop plan usage reading", "runner", runner, "pool", reading.Pool, "error", err)
			}
		}
	}
	if l.cfg.ReadingsDue != nil {
		answer.ReadPlanUsage = l.cfg.ReadingsDue(runner, report.Labels)
	}
	// Grant admission sizes the answer with all release decisions included.
	released, err := l.releasedWorkItems(ctx, report.WorkItems)
	if err != nil {
		return SyncAnswer{}, err
	}
	answer.Released = released
	if err := l.grant(ctx, runner, report, now, &answer); err != nil {
		return SyncAnswer{}, err
	}
	return answer, nil
}

func (l *Leases) releasedWorkItems(ctx context.Context, items []string) ([]string, error) {
	var released []string
	for _, item := range items {
		if item == "" {
			continue
		}
		row, err := l.store.Get(ctx, Key{Kind: WorkItem, ID: item})
		if err != nil {
			return nil, err
		}
		if row.Revision == 0 || row.Phase == WorkItemDone {
			released = append(released, item)
		}
	}
	return released, nil
}

// reportPush records a reported push and acknowledges it once its outcome is
// decided. The control plane moves the branch later, from the WorkItem
// controller, so a sync makes no GitHub call. A repeat is recognised by the
// store's (attempt, number) key; a push whose move is pending gets no
// acknowledgement and the runner sends it again.
func (l *Leases) reportPush(ctx context.Context, runner string, report PushReport, now time.Time, answer *SyncAnswer) error {
	record, err := l.store.Attempt(ctx, report.AttemptID)
	if err != nil && !errors.Is(err, ErrUnknownAttempt) {
		return err
	}
	ack := PushAck{AttemptID: report.AttemptID, Number: report.Number}
	if err != nil || !record.heldBy(runner, report.Generation) {
		// The report is recorded nowhere and moves nothing.
		answer.Stop = append(answer.Stop, report.AttemptID)
		answer.PushAcks = append(answer.PushAcks, ack)
		return nil
	}
	if err := l.expireDue(ctx, record, now); err != nil {
		return err
	}
	outcome, _, err := l.store.RecordPush(ctx, report.Push)
	if err != nil {
		return err
	}
	if outcome == PushPending {
		return nil
	}
	ack.Moved = outcome == PushMoved
	answer.PushAcks = append(answer.PushAcks, ack)
	if outcome == PushCompareFailed {
		answer.Stop = append(answer.Stop, report.AttemptID)
	}
	return nil
}

func (l *Leases) reportAttempt(ctx context.Context, runner string, report AttemptReport, now time.Time, answer *SyncAnswer) error {
	record, err := l.store.Attempt(ctx, report.ID)
	if err != nil && !errors.Is(err, ErrUnknownAttempt) {
		return err
	}
	if err != nil || !record.heldBy(runner, report.Generation) {
		answer.Stop = append(answer.Stop, report.ID)
		answer.Acknowledged = append(answer.Acknowledged, report.ID)
		return nil
	}
	for _, turn := range report.Turns {
		if err := l.RecordTurnUsage(ctx, runner, record.ID, record.Generation, turn); err != nil {
			return err
		}
	}

	answer.UsageSequences[record.ID] = record.UsageSequence

	if err := l.expireDue(ctx, record, now); err != nil {
		return err
	}
	// The stop decision is durable: a runner that restarted between receiving
	// a push acknowledgement and acting on its stop hears it again.
	if record.Stop != "" {
		answer.Stop = append(answer.Stop, report.ID)
	}
	if report.Result != nil {
		ended, err := l.endAttempt(ctx, record, *report.Result, now)
		switch {
		case err == nil:
			answer.UsageSequences[record.ID] = ended.UsageSequence
			if ended.State == measures.StateSettled {
				answer.Stop = append(answer.Stop, report.ID)
				answer.Acknowledged = append(answer.Acknowledged, report.ID)
			}
			return nil
		case errors.Is(err, ErrResultPushPending):
			// Renew the lease so the runner can repeat the result after the move.
		case errors.Is(err, ErrResultMismatch):
			// Treat a mismatched result as a heartbeat and keep the lease live.
		default:
			return err
		}
	}

	if err := l.expireDue(ctx, record, now); err != nil {
		return err
	}
	renewed, err := l.store.renewAttempt(ctx, report.ID, now)
	if err != nil {
		return err
	}
	if renewed {
		if now.After(record.Renewed) {
			record.Renewed = now
		}
		answer.Renewed = append(answer.Renewed, Renewal{ID: report.ID, TimeLeft: l.deadline(record).Sub(now)})
	} else {
		answer.Stop = append(answer.Stop, report.ID)
		if record.State == measures.StateSettled {
			// The result reached the control plane by upload, so no report
			// carries it. Settlement is the acknowledgement.
			answer.Acknowledged = append(answer.Acknowledged, report.ID)
		}
	}
	return nil
}

var (
	ErrNotHolder      = errors.New("runner does not hold the attempt generation")
	ErrLeaseNotLive   = errors.New("attempt lease is no longer live")
	ErrResultMismatch = errors.New("result does not match the attempt grant")
)

func (record AttemptRecord) heldBy(runner string, generation int64) bool {
	return record.Runner == runner && record.Generation == generation
}

// Live reads a lease the calling runner still holds, without renewing it or
// closing an overdue lease.
func (l *Leases) Live(ctx context.Context, runner, id string, generation int64) (AttemptRecord, error) {
	record, err := l.store.Attempt(ctx, id)
	if err != nil {
		return AttemptRecord{}, err
	}
	if runner == "" || !record.heldBy(runner, generation) {
		return AttemptRecord{}, ErrNotHolder
	}
	if record.State != measures.StateOpen || !l.cfg.Now().Before(l.deadline(record)) {
		return AttemptRecord{}, ErrLeaseNotLive
	}
	return record, nil
}

// expireDue closes the lease when its deadline has passed. A sync or upload
// may arrive before the controller processes its deadline wakeup, so it uses
// the same clock and deadline as reconciliation. Expiring an already closed
// lease is a no-op.
func (l *Leases) expireDue(ctx context.Context, record AttemptRecord, now time.Time) error {
	if record.State == measures.StateOpen && !now.Before(l.deadline(record)) {
		if _, err := l.store.ExpireAttempt(ctx, record.ID); err != nil {
			return err
		}
	}
	return nil
}

// endAttempt records a result from the runner that holds the attempt, whether
// it arrived in a sync or an upload. Ending an ended attempt changes nothing.
// l.mu must be held.
func (l *Leases) endAttempt(ctx context.Context, record AttemptRecord, result AttemptResult, now time.Time) (AttemptRecord, error) {
	if err := l.expireDue(ctx, record, now); err != nil {
		return AttemptRecord{}, err
	}
	// Ending an open attempt would fence a passing push with no outcome yet.
	moving, err := l.store.movePending(ctx, record.ID)
	if err != nil {
		return AttemptRecord{}, err
	}
	if moving {
		return AttemptRecord{}, ErrResultPushPending
	}
	ended, _, err := l.store.endAttempt(ctx, record.ID, result, l.cfg.Rate)
	if err != nil {
		return AttemptRecord{}, err
	}
	if (record.State == measures.StateOpen || record.State == measures.StateExpired) &&
		(ended.State == measures.StateEnded || ended.Settlement == measures.SettlementApplied) {
		// Demand repeated during the open lease can replace an expired
		// attempt. A current result consumes it and leaves the next
		// scheduling decision to the controllers. A held result is reported
		// again on sync and must leave the checker's new demand intact.
		for key := range l.demand {
			if key.ID == record.WorkItem {
				delete(l.demand, key)
			}
		}
	}
	return ended, nil
}

// Assemble returns the lease a grant of a role job would carry, without the
// attempt ID, generation or resume fields, for size preflights. Without a
// configured target it carries no target fields.
func (l *Leases) Assemble(job Job) LeaseGrant {
	cfg, commit, _ := l.store.Target()
	job.Grace = job.leaseGrace(cfg)
	return l.assembleLease(job, cfg, commit, false)
}

func (job Job) leaseGrace(cfg target.Config) time.Duration {
	if job.P0 {
		return cfg.Work.Grace.Top.Duration
	}
	return cfg.Work.Grace.Other.Duration
}

func (l *Leases) assembleLease(job Job, cfg target.Config, commit string, resume bool) LeaseGrant {
	job.Rounds = cmp.Or(job.Rounds, 3)
	lease := LeaseGrant{
		WorkItem:     job.WorkItem,
		Slots:        maps.Clone(job.Slots),
		TimeLeft:     job.Grace,
		StartHead:    job.StartHead,
		Prepare:      cfg.Commands.Prepare,
		Refresh:      cfg.Commands.Refresh,
		Timeout:      cfg.Commands.Timeout.Duration,
		Environment:  cfg.Environment,
		ConfigCommit: commit,
	}
	leaseKinds[job.Kind()].lease(l, &lease, job, cfg, resume)
	return lease
}

func (l *Leases) grant(ctx context.Context, runner string, report SyncReport, now time.Time, answer *SyncAnswer) error {
	for key, job := range l.demand {
		if !job.Expires.IsZero() && !now.Before(job.Expires) {
			delete(l.demand, key)
		}
	}
	if len(l.demand) == 0 {
		return nil
	}
	cfg, commit, configured := l.store.Target()
	if !configured {
		return nil
	}
	// A default-branch shell that does not realise fails every attempt of its
	// system the same way, so no work goes to that system until it realises.
	runners, err := l.healthyRunners(ctx)
	if err != nil {
		return err
	}
	held := environmentHeld(runners, report.Labels)
	free := maps.Clone(report.FreeSlots)
	jobs := slices.SortedFunc(maps.Values(l.demand), func(a, b Job) int {
		if a.P0 != b.P0 {
			if a.P0 {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(a.Order, b.Order), cmp.Compare(a.WorkItem, b.WorkItem),
			cmp.Compare(a.demandKey().Kind, b.demandKey().Kind))
	})

nextJob:
	for _, job := range jobs {
		def := leaseKinds[job.Kind()]
		if held && !def.mirrorOnly {
			continue
		}
		// Scope can publish a blocker after the WorkItem advertised this
		// demand, before the WorkItem worker has withdrawn it.
		number, issueErr := strconv.Atoi(job.WorkItem)
		key := Key{Kind: WorkItem, ID: job.WorkItem}
		if issueErr == nil {
			if waiting, pendingOnly := l.store.DependencyWait(number); waiting {
				l.discardDemand(job.demandKey(), pendingOnly)
				if !job.awaitingRefresh {
					l.store.Requeue(key)
				}
				continue
			}
		}
		if job.awaitingRefresh {
			continue
		}
		boundCommit := boundConfigCommit(job)
		skip, drop := def.resolve(l, &job, cfg, commit, report)
		if drop {
			delete(l.demand, job.demandKey())
		}
		if skip {
			continue
		}
		wait := cfg.Work.SessionWait.Other.Duration
		if job.P0 {
			wait = cfg.Work.SessionWait.Top.Duration
		}
		waiting := job.Resume != "" && now.Before(job.readyAt.Add(wait))
		if waiting && runner != job.Holder {
			continue
		}
		if !job.fits(report.Labels, free, report.BuildQueued, report.SupportsScreenedWorldCalls) {
			continue
		}
		if slices.Contains(job.AvoidRunners, runner) && hasAlternativeRunner(runners, job) {
			continue
		}
		// Sync holds the lease mutex across this read and grant. All dispatches
		// use this path, so another grant cannot slip between the two.
		phase, err := l.store.busyAttemptPhase(ctx, job.WorkItem, job.ReviewAttempt)
		if err != nil {
			return err
		}
		if phase != "" {
			continue
		}

		job.Runner = runner
		job.ControlPlaneBuild = buildidentity.Normalize(l.cfg.ControlPlaneBuild)
		job.RunnerBuild = buildidentity.Normalize(report.Build)
		job.Grace = job.leaseGrace(cfg)
		if l.cfg.Admit != nil && !l.cfg.Admit(job.Grant) {
			continue
		}
		terms := make(map[int]SpendTerms, len(job.Charged))
		if l.cfg.SpendTerms != nil {
			for _, issue := range job.Charged {
				limit, err := l.cfg.SpendTerms(ctx, issue)
				if err != nil {
					slog.Warn("defer grant while issue spend terms are unavailable", "issue", issue, "error", err)
					continue nextJob
				}
				terms[issue] = limit
			}
		}
		lease := l.assembleLease(job, cfg, commit, runner == job.Holder && (waiting || wait == 0))
		var stale, changed, pendingOnly bool
		record, err := l.store.grantAttempt(ctx, job.Grant, now, terms, func(candidate AttemptRecord) bool {
			stale = job.Generation != 0 && job.Generation != candidate.Generation
			if stale {
				return false
			}
			lease.ID, lease.Generation = candidate.ID, candidate.Generation
			return report.AdmitGrant == nil || report.AdmitGrant(*answer, &lease)
		}, func() bool {
			// A resync can change dependencies or the target as Sync prepares
			// this grant. Test both against the same state the grant commits in.
			changed = boundCommit != "" && l.store.targetCommit != boundCommit
			if len(terms) != 0 && l.store.targetCommit != commit {
				changed = true
			}
			if !changed && issueErr == nil {
				changed, pendingOnly = l.store.dependencyWaitLocked(number)
			}
			return !changed
		})
		if err != nil {
			return err
		}
		if stale || changed {
			l.discardDemand(job.demandKey(), pendingOnly)
			if changed || boundCommit != "" {
				l.store.Requeue(key)
			}
			continue
		}
		if record.ID == "" {
			continue
		}
		for slot, count := range job.Slots {
			if count > 0 {
				free[slot] -= count
			}
		}
		// A retry can take new demand. This grant stays busy even if the
		// answer is lost, and expires when the runner never reports it.
		delete(l.demand, job.demandKey())
		answer.Granted = append(answer.Granted, lease)
	}
	return nil
}

func (job Job) fits(labels []string, slots map[string]int, buildQueued, screensWorldCalls bool) bool {
	if job.Build && buildQueued || isJourneyRunner(job) && !screensWorldCalls {
		return false
	}
	for _, label := range job.Labels {
		if !slices.Contains(labels, label) {
			return false
		}
	}
	for slot, count := range job.Slots {
		if count > slots[slot] {
			return false
		}
	}
	return true
}
