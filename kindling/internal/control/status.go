package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	Job     *job    `json:"job,omitempty"`
	Epic    int     `json:"epic,omitempty"` // the nearest open epic above the issue
	// Last is the result of the issue's latest ledger entry, LastAt when it began.
	Last    string    `json:"last,omitempty"`
	LastAt  time.Time `json:"last_at,omitzero"`
	Updated time.Time `json:"updated"`
}

// idle reports whether the issue's last pass found no step to take.
func (is IssueState) idle() bool {
	return is.Action == actNone.String() || is.Action == actWait.String()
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
	Spread       *SpreadStatus     `json:"spread,omitempty"`
	Repo         string            `json:"repo"`
	Build        string            `json:"build,omitempty"`
	Behind       string            `json:"behind,omitempty"`
	Warnings     []string          `json:"warnings,omitempty"` // what the configuration sets and this build ignores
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
	doc, err := s.store.loadSpread()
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
	addSpend := func(a *Attempt) {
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
	spread := s.spreadStatus()
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.config()
	st := Status{Repo: cfg.Repo, Behind: s.behind, Warnings: cfg.Warnings, Slots: cfg.Slots, SlotsUsed: s.held, Draining: s.draining, Synced: s.synced, Spread: spread}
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
	sort.Slice(st.Issues, func(i, j int) bool {
		a, b := st.Issues[i], st.Issues[j]
		if a.idle() || b.idle() {
			return !a.idle() || (b.idle() && a.Number < b.Number)
		}
		return s.before(a.Number, b.Number)
	})
	return st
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
