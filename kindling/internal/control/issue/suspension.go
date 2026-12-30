package issue

import (
	"encoding/json"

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
