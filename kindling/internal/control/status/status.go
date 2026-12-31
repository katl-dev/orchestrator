// Package status is the wire contract between the kindling service and its
// CLI: where the service listens, what its API reports, how that is encoded and
// read back, and the figures derived from nothing but those values. It leaves
// gathering the values and serving the API to the control loop, and printing to
// the CLI.
package status

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/intake"
	"github.com/katl-dev/orchestrator/kindling/internal/control/window"
)

// ActionWait is the IssueState.Action of an issue whose last pass chose to
// wait.
const ActionWait = "wait"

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

// IssueState is what the API reports for one issue.
type IssueState struct {
	// Architecture is this issue's share of Status.Architecture. Only the
	// totals are reported.
	Architecture ArchitectureStats `json:"-"`
	Number       int               `json:"number"`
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
	return is.Action == ActionWait
}

// Status is the API's view of kindling.
type Status struct {
	Measures     Measures           `json:"measures"`
	Architecture ArchitectureStats  `json:"architecture"`
	Spread       *window.Status     `json:"spread,omitempty"`
	Repo         string             `json:"repo"`
	Build        string             `json:"build,omitempty"`
	Behind       string             `json:"behind,omitempty"`
	Warnings     []string           `json:"warnings,omitempty"` // ignored configuration and failures showing issue fields
	Slots        int                `json:"slots"`
	SlotsUsed    int                `json:"slots_used"`
	SlotRows     []SlotState        `json:"slot_rows"`
	SlotlessJobs []JobState         `json:"slotless_jobs"`
	Draining     bool               `json:"draining"`
	Synced       bool               `json:"synced"` // the first resync is done and its issues are reconciled
	Issues       []IssueState       `json:"issues"`
	Epics        []intake.EpicState `json:"epics"`
	Reports      []intake.Report    `json:"reports"`
	Stalled      bool               `json:"stalled"`
	DeadEnds     []backlog.DeadEnd  `json:"dead_ends"`
	Cycles       []backlog.Cycle    `json:"cycles"`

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

// Encode writes st as the service reports it.
func Encode(w io.Writer, st Status) error {
	return json.NewEncoder(w).Encode(st.response())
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

// Decode reads the service's status, including the issue job list from
// a service that does not report slot ownership. Legacy jobs are ordered by
// issue number, and Issues keeps the service's order.
func Decode(r io.Reader) (Status, error) {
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
				activity = RoleActivity(j.Role, j.Profile)
			}
			st.LegacyJobs = append(st.LegacyJobs, JobState{
				Number:   item.Number,
				Kind:     j.Kind,
				Activity: activity,
				Role:     j.Role,
				Profile:  j.Profile,
				Started:  j.Started,
				Spend:    item.Spend,
				Last:     item.Last,
				LastAt:   item.LastAt,
			})
		}
	}
	slices.SortFunc(st.LegacyJobs, func(a, b JobState) int {
		return cmp.Compare(a.Number, b.Number)
	})
	return st, nil
}

// RoleActivity describes a job running a turn of role on profile.
func RoleActivity(role, profile string) string {
	return role + " (" + profile + ")"
}

// ArchitectureStats counts scout reports and the architectural reviews that
// searched more widely.
type ArchitectureStats struct {
	ScoutRuns      int `json:"scout_runs"`
	EmptyScoutRuns int `json:"empty_scout_runs"`
	ScoutedPRs     int `json:"scouted_prs"`
	More           int `json:"more"`
}

// CriticalPath reports the issues in work order, or the cycles they reach.
type CriticalPath struct {
	Path   []IssueState    `json:"path"`
	Cycles []backlog.Cycle `json:"cycles"`
}
