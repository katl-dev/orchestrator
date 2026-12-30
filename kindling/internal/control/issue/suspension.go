package issue

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// BriefState keys the brief of a job's agent in SuspendedJob.State. Records
// written before keyed state hold it in SuspendedJob.Brief.
const BriefState = "brief"

type SuspendedJob struct {
	Kind     string `json:"kind"`
	Work     string `json:"work"`
	Head     string `json:"head"`
	Expected string `json:"expected,omitempty"`
	// Brief is read from records that hold a fix's brief outside State.
	Brief    string             `json:"brief,omitempty"`
	Attempts []SuspendedAttempt `json:"attempts"`
	// State is what the job saved under its own keys for its successor.
	State map[string]json.RawMessage `json:"state,omitempty"`
}

type SuspendedAttempt struct {
	Attempt ledger.Attempt `json:"attempt"`
	Run     *StoredRun     `json:"run,omitempty"`
}

// Spend and launch evidence belong to Attempt. Replaying a result never bills it.
type StoredRun struct {
	// An interrupted launch holds no result. Progress and the fresh-session
	// Brief apply, and a resume relaunches the interrupted turn instead of
	// replaying it.
	Interrupted  bool            `json:"interrupted,omitempty"`
	Brief        string          `json:"brief,omitempty"`
	Outcome      string          `json:"outcome,omitempty"`
	Detail       string          `json:"detail,omitempty"`
	Session      string          `json:"session,omitempty"`
	Resume       string          `json:"resume,omitempty"`
	Result       json.RawMessage `json:"result,omitempty"`
	SessionUsage []agent.Usage   `json:"session_usage,omitempty"`
	Progress     *RoundProgress  `json:"progress,omitempty"`
}

// The job kinds a suspended record names, which persist across builds.
const (
	JobImplement = "implement"
	JobRebase    = "rebase"
)

// SwitchStopDetail is the detail of an attempt that a switch of builds stopped.
const SwitchStopDetail = "kindling stopped to switch to a newer build"

// PredatesState reports a suspended author or rebase recorded before these jobs
// kept their inputs in State. It cannot be continued, only settled.
func (sj SuspendedJob) PredatesState() bool {
	return sj.State == nil && (sj.Kind == JobImplement || sj.Kind == JobRebase)
}

// Suspend moves the owned checkpoints out of Running into sj, with the run of
// each, and reports whether it moved any. A repeat finds none and changes
// nothing.
func (d *Document) Suspend(owned []time.Time, sj SuspendedJob, runs map[time.Time]*StoredRun) bool {
	sj.Attempts = nil
	d.Running = slices.DeleteFunc(d.Running, func(a ledger.Attempt) bool {
		if !slices.ContainsFunc(owned, a.Started.Equal) {
			return false
		}
		sj.Attempts = append(sj.Attempts, SuspendedAttempt{Attempt: a, Run: runs[a.Started.UTC()]})
		return true
	})
	if len(sj.Attempts) == 0 {
		return false
	}
	d.Suspended = &sj
	return true
}

// TakeSuspended consumes the suspended record of issue n and returns it, or nil
// when there is none. Its attempts run again when resume is set and are settled
// as stopped otherwise.
func (d *Document) TakeSuspended(n int, resume bool) *SuspendedJob {
	sj := d.Suspended
	if sj == nil {
		return nil
	}
	d.Suspended = nil
	for _, entry := range sj.Attempts {
		d.Running = append(d.Running, entry.Attempt)
	}
	if !resume {
		owned := make([]time.Time, 0, len(sj.Attempts))
		for _, entry := range sj.Attempts {
			owned = append(owned, entry.Attempt.Started)
		}
		d.Settle(n, owned, ledger.OutcomeStopped, SwitchStopDetail)
	}
	return sj
}
