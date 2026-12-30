package control

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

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
	Epic    int     `json:"epic,omitempty"` // the nearest open epic above the issue
	// BlockedBy lists the open blockers the current action is waiting on.
	BlockedBy []int `json:"blocked_by,omitempty"`
	// Last is the result of the issue's latest ledger entry, LastAt when it began.
	Last    string    `json:"last,omitempty"`
	LastAt  time.Time `json:"last_at,omitzero"`
	Updated time.Time `json:"updated"`
}

// Waiting reports whether the issue's last pass chose the wait action.
func (is IssueState) Waiting() bool {
	return is.Action == actWait.String()
}

// idle reports whether the issue's last pass found no step to take.
func (is IssueState) idle() bool {
	return is.Action == actNone.String() || is.Waiting()
}

// setStatus records an issue's next step and reports whether it differs from
// the last one recorded, which is when it is worth logging.
func (s *Kindling) setStatus(o observed, act action) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o.PR != nil && o.PR.Merged {
		if s.merged == nil {
			s.merged = make(map[int]ledger.Ledger)
		}
		ledger := o.Ledger
		ledger.Attempts = slices.Clone(ledger.Attempts)
		s.merged[o.Issue.Number] = ledger
	}
	prev, seen := s.status[o.Issue.Number]
	var last string
	var lastAt time.Time
	if rows := o.Ledger.Attempts; len(rows) > 0 {
		a := rows[len(rows)-1]
		last, lastAt = a.Role+" "+a.Outcome, a.Started
		if d, _, _ := strings.Cut(strings.TrimSpace(a.Detail), "\n"); d != "" {
			last += ": " + d
		}
	}
	changed := !seen || prev.Action != act.kind.String() || prev.Reason != act.reason
	var blockedBy []int
	if act.waitOnBlockers {
		blockedBy = slices.Clone(o.blockedBy)
	}
	s.status[o.Issue.Number] = IssueState{
		Number: o.Issue.Number, Title: o.Issue.Title, Action: act.kind.String(), Reason: act.reason,
		Started: o.PR != nil || len(o.Ledger.Attempts) > 0, PR: prNumber(o.PR), BlockedBy: blockedBy,
		architecture: o.architectureStats, Spend: o.Ledger.TotalSpend(), Updated: time.Now(), Last: last, LastAt: lastAt,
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
		case st.Waiting() && strings.HasPrefix(st.Reason, "blocked by"):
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
	Spread       *SpreadStatus     `json:"spread,omitempty"`
	Repo         string            `json:"repo"`
	Build        string            `json:"build,omitempty"`
	Behind       string            `json:"behind,omitempty"`
	Warnings     []string          `json:"warnings,omitempty"` // what the configuration sets and this build ignores
	Slots        int               `json:"slots"`
	SlotsUsed    int               `json:"slots_used"`
	SlotRows     []SlotState       `json:"slot_rows"`
	SlotlessJobs []JobState        `json:"slotless_jobs"`
	Draining     bool              `json:"draining"`
	Synced       bool              `json:"synced"` // the first resync is done and its issues are reconciled
	Issues       []IssueState      `json:"issues"`
	Epics        []EpicState       `json:"epics"`
	Reports      []Report          `json:"reports"`
	Stalled      bool              `json:"stalled"`
	DeadEnds     []DeadEndState    `json:"dead_ends"`
	Cycles       []CycleState      `json:"cycles"`

	// LegacyJobs is populated when reading a service that lacks slot rows.
	// Its jobs have unknown slot occupancy.
	LegacyJobs []JobState `json:"-"`
}

// SlotState describes a free slot or the job that holds it.
type SlotState struct {
	State string    `json:"state"`
	Job   *JobState `json:"job,omitempty"`
}

// JobState describes a running job. Number is zero for the window review.
type JobState struct {
	Number   int       `json:"number"`
	Kind     string    `json:"kind"`
	Activity string    `json:"activity"`
	Role     string    `json:"role,omitempty"`
	Profile  string    `json:"profile,omitempty"`
	Started  time.Time `json:"started"`
	Spend    float64   `json:"spend"`
	Last     string    `json:"last,omitempty"`
	LastAt   time.Time `json:"last_at,omitzero"`
}

// statusResponse keeps the issue job field understood by installed clients.
// The service can update independently of the installed binary.
type statusResponse struct {
	Status
	Issues []statusIssue `json:"issues"`
}

type statusIssue struct {
	IssueState
	Job *legacyStatusJob `json:"job,omitempty"`
}

type legacyStatusJob struct {
	Kind    string    `json:"kind"`
	Role    string    `json:"role,omitempty"`
	Profile string    `json:"profile,omitempty"`
	Started time.Time `json:"started"`
}

func (st Status) response() statusResponse {
	jobs := make(map[int]*legacyStatusJob)
	add := func(j JobState) {
		if j.Number != 0 {
			jobs[j.Number] = &legacyStatusJob{Kind: j.Kind, Role: j.Role, Profile: j.Profile, Started: j.Started}
		}
	}
	for _, slot := range st.SlotRows {
		if slot.Job != nil {
			add(*slot.Job)
		}
	}
	for _, job := range st.SlotlessJobs {
		add(job)
	}
	resp := statusResponse{Status: st}
	for _, item := range st.Issues {
		resp.Issues = append(resp.Issues, statusIssue{IssueState: item, Job: jobs[item.Number]})
	}
	return resp
}

// DecodeStatus reads the service's status, including the issue job list from
// a service that does not report slot ownership. Legacy jobs are ordered by
// issue number, and Issues keeps the service's order.
func DecodeStatus(r io.Reader) (Status, error) {
	var resp statusResponse
	if err := json.NewDecoder(r).Decode(&resp); err != nil {
		return Status{}, err
	}
	st := resp.Status
	for _, item := range resp.Issues {
		st.Issues = append(st.Issues, item.IssueState)
		if j := item.Job; st.SlotRows == nil && j != nil {
			activity := "activity unavailable"
			if j.Role != "" {
				activity = roleActivity(j.Role, j.Profile)
			}
			st.LegacyJobs = append(st.LegacyJobs, JobState{
				Number: item.Number, Kind: j.Kind, Activity: activity, Role: j.Role, Profile: j.Profile,
				Started: j.Started, Spend: item.Spend, Last: item.Last, LastAt: item.LastAt,
			})
		}
	}
	slices.SortFunc(st.LegacyJobs, func(a, b JobState) int {
		return jobOrder(a.Number, b.Number)
	})
	return st, nil
}

func roleActivity(role, profile string) string {
	return role + " (" + profile + ")"
}

func describeActivity(a attempt.Activity, st sched.Slot) string {
	switch {
	case st.Claims:
		if !st.Held && st.Yields != "" {
			return "waiting for a slot after " + st.Yields
		}
		return "waiting for a slot"
	case a.Role != "":
		return roleActivity(a.Role, a.Profile)
	case a.Step != "":
		return a.Step
	default:
		return "preparing the job"
	}
}

func (s *Kindling) jobStateLocked(n int, j *attempt.Job, st sched.Slot) JobState {
	var a attempt.Activity
	if j != nil {
		a = j.Activity()
	}
	row := JobState{Activity: describeActivity(a, st)}
	if n != windowJob {
		is := s.status[n]
		row.Number, row.Spend, row.Last, row.LastAt = n, is.Spend, is.Last, is.LastAt
	}
	if j != nil {
		row.Kind, row.Role, row.Profile, row.Started = j.Kind, a.Role, a.Profile, j.Started
	}
	return row
}

// jobOrder sorts issue jobs by number before the window review.
func jobOrder(a, b int) int {
	if a == windowJob && b != windowJob {
		return 1
	}
	if b == windowJob && a != windowJob {
		return -1
	}
	return cmp.Compare(a, b)
}

type SpreadStatus struct {
	End                     string
	Changes, Deferred       int
	Gap                     bool
	Files                   map[spread.Class][2]int
	Coverage                *spread.CohortCost
	Qualifying              map[spread.Measure]int
	Measurements            []SpreadMeasurement
	Omissions               SpreadOmissions
	Movement                []spread.Movement
	Review, Detail          string
	Answers                 []roles.SpreadAnswer
	Unfiled                 []string
	Decisions               []SpreadDecision
	Reviews, InexactReviews int
	ReviewSpend             float64
	Corrections             []SpreadCorrection
}

type SpreadMeasurement struct {
	ID           string
	Signal       spread.Signal
	Support      int
	Cost         spread.CostComparison
	GroupSupport *[3]int `json:",omitempty"`
}

func spreadMeasurementRow(w spread.Window, signal spread.Signal) SpreadMeasurement {
	row := SpreadMeasurement{ID: windowKey(signal.Key), Support: len(signal.Support), Cost: w.CompareCost(signal)}
	if signal.Groups != nil {
		counts := signal.Groups.SupportCounts()
		row.GroupSupport = &counts
	}
	signal.Support, signal.Groups = nil, nil
	row.Signal = signal
	return row
}

type SpreadOmissions struct {
	Members, Changes, Paths, Hunks, Lines, Unavailable int
}

func spreadOmissions(excerpts []spread.WindowEvidence) SpreadOmissions {
	var o SpreadOmissions
	for _, e := range excerpts {
		o.Members += e.OmittedMembers
		if e.Groups != nil {
			o.Members += e.Groups.First.OmittedMembers + e.Groups.Second.OmittedMembers
		}
		o.Changes += e.OmittedChanges
		for _, ch := range e.Changes {
			o.Paths += ch.OmittedPaths
			for _, p := range ch.Paths {
				o.Hunks += p.OmittedHunks
				o.Lines += p.OmittedLines
				if p.LastHunk != nil {
					o.Lines += p.LastHunk.OmittedLines
				}
				if p.Unavailable {
					o.Unavailable++
				}
			}
		}
	}
	return o
}

type SpreadDecision struct {
	Key spread.Key
	spread.Disposition
}

func (s *Kindling) spreadStatus() *SpreadStatus {
	if s.store == nil {
		return nil
	}
	doc, err := s.spreadRow().Load()
	if err != nil {
		return &SpreadStatus{Detail: "spread record unavailable"}
	}
	if doc.Cursor == "" && len(doc.Corrections) == 0 {
		return nil
	}
	w := doc.Summaries[doc.Cursor]
	status := &SpreadStatus{
		End: doc.Cursor, Changes: w.Settings.Window, Deferred: w.Deferred, Gap: w.Gap,
		Files: w.Files, Coverage: w.Coverage, Qualifying: w.Qualifying,
		Measurements: w.Measurements, Omissions: w.Omissions, Answers: w.Answers, Movement: w.Movement,
		Review: "no findings",
	}
	if len(status.Measurements) == 0 {
		for _, signal := range w.Selected {
			status.Measurements = append(status.Measurements, SpreadMeasurement{ID: windowKey(signal.Key), Signal: signal})
		}
	}
	if w.Attempt != nil {
		status.Review, status.Detail = w.Attempt.Outcome, windowReason(w.Attempt.Detail)
	}
	if p := doc.Pending; p != nil && p.End == doc.Cursor {
		status.Review = "pending review"
		status.Detail = windowReason(p.UndispatchedErr)
		if p.Validated {
			status.Review, status.Answers = "pending filing", p.Answers
		}
	}
	for _, key := range slices.Sorted(maps.Keys(w.Unfiled)) {
		status.Unfiled = append(status.Unfiled, windowReason(w.Unfiled[key]))
	}
	for _, key := range slices.Sorted(maps.Keys(doc.Dispositions)) {
		d := doc.Dispositions[key]
		if d.Issue != 0 || d.Reason != "" {
			d.Reason = windowReason(d.Reason)
			status.Decisions = append(status.Decisions, SpreadDecision{Key: d.Key, Disposition: d.Disposition})
		}
	}
	for _, key := range slices.Sorted(maps.Keys(doc.Corrections)) {
		status.Corrections = append(status.Corrections, doc.Corrections[key])
	}
	addSpend := func(a *ledger.Attempt) {
		if a == nil || a.Started.IsZero() {
			return
		}
		status.Reviews++
		status.ReviewSpend += a.Cost
		if _, inexact := spendCoverage(*a); inexact {
			status.InexactReviews++
		}
	}
	for _, key := range slices.Sorted(maps.Keys(doc.Summaries)) {
		addSpend(doc.Summaries[key].Attempt)
	}
	if p := doc.Pending; p != nil && doc.Summaries[p.End].Attempt == nil {
		addSpend(p.Attempt)
	}
	return status
}

type ArchitectureStats struct {
	ScoutRuns      int `json:"scout_runs"`
	EmptyScoutRuns int `json:"empty_scout_runs"`
	ScoutedPRs     int `json:"scouted_prs"`
	More           int `json:"more"`
}

func architectureStats(doc issue.Document) ArchitectureStats {
	var stats ArchitectureStats
	more := map[string]bool{}
	for _, a := range doc.Ledger.Attempts {
		if a.Role == config.RoleArchitecture && a.Outcome == ledger.OutcomeMore {
			more[ledger.TimeKey(a.Started)] = true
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
			if more[ledger.TimeKey(r.Value)] {
				stats.More++
			}
		}
	}
	return stats
}

func (s *Kindling) snapshot() Status {
	spread := s.spreadStatus()
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.config()
	st := Status{Repo: cfg.Repo, Behind: s.behind, Warnings: cfg.Warnings, Slots: cfg.Slots, Draining: s.draining, Synced: s.synced, Spread: spread}
	if len(cfg.Self.Sources) != 0 {
		st.Build = s.buildWarning
	}
	// A job starts and ends in running and in the scheduler under one hold of
	// mu, so every held slot below has its job.
	slots := s.sched.Snapshot().Slots
	st.SlotRows = make([]SlotState, 0, cfg.Slots)
	for _, n := range slices.SortedFunc(maps.Keys(slots), jobOrder) {
		slot := slots[n]
		if !slot.Held {
			continue
		}
		st.SlotsUsed++
		state := "held"
		if slot.Yields != "" {
			state = slot.Yields
		}
		j := s.jobStateLocked(n, s.statusJobLocked(n), slot)
		st.SlotRows = append(st.SlotRows, SlotState{State: state, Job: &j})
	}
	for len(st.SlotRows) < cfg.Slots {
		st.SlotRows = append(st.SlotRows, SlotState{State: "free"})
	}
	st.SlotlessJobs = []JobState{}
	for _, n := range append(slices.Sorted(maps.Keys(s.running)), windowJob) {
		j, slot := s.statusJobLocked(n), slots[n]
		if j != nil && !slot.Held {
			st.SlotlessJobs = append(st.SlotlessJobs, s.jobStateLocked(n, j, slot))
		}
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
		is.Epic = s.epicOf[is.Number]
		is.BlockedBy = slices.Clone(is.BlockedBy)
		st.Issues = append(st.Issues, is)
		st.Architecture.ScoutRuns += is.architecture.ScoutRuns
		st.Architecture.EmptyScoutRuns += is.architecture.EmptyScoutRuns
		st.Architecture.ScoutedPRs += is.architecture.ScoutedPRs
		st.Architecture.More += is.architecture.More
	}
	// Issues with a step to take come first, in the order they take slots; the
	// rest follow by number.
	sort.Slice(st.Issues, func(i, j int) bool {
		a, b := st.Issues[i], st.Issues[j]
		if a.idle() || b.idle() {
			return !a.idle() || (b.idle() && a.Number < b.Number)
		}
		return s.ranks.Before(a.Number, b.Number)
	})
	return st
}

func (s *Kindling) serveStatus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.snapshot().response())
}

// serve answers the API on a Unix socket that only kindling's user can reach.
func (s *Kindling) serve() (*http.Server, error) {
	path := SocketPath(s.config().StateDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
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
	mux.HandleFunc("GET /status", s.serveStatus)
	mux.HandleFunc("GET /critical-path/{issue}", s.serveCriticalPath)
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
