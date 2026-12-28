// Package agent defines the contract between harness adapters and the runner.
package agent

import (
	"bytes"
	"encoding/json"
	"io"
	"time"
)

// Spec is everything an adapter needs to prepare an attempt.
type Spec struct {
	Profile        Profile
	ModelID        string // concrete model ID resolved from the profile by configuration
	Instructions   string // role instructions shared by all attempts for the role
	Brief          string // per-job text, placed last
	LaunchDir      string // fixed folder for the harness and role, where Prepare writes
	LaunchPath     string // where the process sees LaunchDir; empty when it sees LaunchDir itself
	Dirs           []Dir  // worktree and report folders
	Access         Access
	RunnerCommands bool        // local commands that connect to the attempt services socket
	ToolServer     *ToolServer // the only tool server to declare, or nil
	ResultSchema   json.RawMessage
	Web            bool     // the harness's own web search and fetch are on; off unless the role template asks
	Resume         *Session // reference from the previous End event, nil starts a fresh session
}

// ToolServer declares a stdio MCP server that the harness starts as a child.
type ToolServer struct {
	Name           string
	Command        []string // argv as seen by the process, including the executable
	Tools          []string
	MaxResultBytes int
}

// LaunchSeen is the path at which the process sees the launch folder, and so
// the one that adapters put in arguments. It is the only place that applies
// the default for a process that runs without a sandbox.
func (s Spec) LaunchSeen() string {
	if s.LaunchPath != "" {
		return s.LaunchPath
	}
	return s.LaunchDir
}

// Access is the mode requested for an attempt or a directory.
type Access string

const (
	ReadOnly Access = "read-only"
	Write    Access = "write"
)

// Dir is a directory to expose in the sandbox with the requested access.
type Dir struct {
	Path   string
	Access Access
}

// Session is an opaque session reference issued by a harness.
type Session string

// Harness translates attempt specifications and output streams. The runner
// owns the process, and the adapter keeps no state from one call to the next.
type Harness interface {
	Capabilities() Capabilities

	// Prepare writes the harness's files under spec.LaunchDir, names them in
	// the launch by spec.LaunchSeen, and returns the launch description. Repeating it for the same spec uses the same paths
	// and contents. The runner starts the process.
	Prepare(Spec) (Launch, error)

	// Decode emits the events in the output stream. Replaying the same bytes
	// with the attempt's original Spec.Resume must yield the same events.
	Decode(resume *Session, stream io.Reader, emit func(Event) error) error
}

// Capabilities describes the supported effort values and optional features.
type Capabilities struct {
	Efforts                []string
	Resume                 bool
	CompactionEvents       bool
	NativeStructuredResult bool
	StreamingUsage         bool
	RequestUsage           bool
	ReadOnlyAccess         bool
	SubagentControl        bool
	PlanUsage              bool

	// CommandWait is the longest one shell command call may block before the
	// harness stops it when no timeout is supplied. Zero means undeclared.
	CommandWait time.Duration
}

// Deliberate duplication: agent/claude/claude.go declares the same wait from
// Claude Code's Bash default. This value is fallback policy. Share a value if
// the same configuration controls both waits.
const defaultCommandWait = 2 * time.Minute

// RequestWait returns the declared command wait, falling back to the default
// when the duration is zero or negative.
func (c Capabilities) RequestWait() time.Duration {
	if c.CommandWait > 0 {
		return c.CommandWait
	}
	return defaultCommandWait
}

// UsageProbe is implemented by harnesses that declare plan usage support.
// Preparing and decoding a probe do not start or supervise a process.
type UsageProbe interface {
	ProbeUsage() (Launch, error)

	// DecodeUsage returns an empty reading when the vendor reports no windows,
	// and an error when the output is malformed.
	DecodeUsage(stdout io.Reader) (PlanUsage, error)
}

// SignInReader extracts the secret values from a declared credential file.
// It uses only the path and contents supplied by its caller.
type SignInReader interface {
	SignInSecrets(path string, contents []byte) ([]string, error)
}

// Window classifies a limit by the period it covers.
type Window string

const (
	WindowSession Window = "session"
	WindowWeekly  Window = "weekly"
	WindowOther   Window = "other"
)

// LimitRow is one window reported by the vendor.
type LimitRow struct {
	Window   Window
	Scope    string    // vendor label, empty for an account-wide limit
	Used     float64   // percent used, including a reported zero
	ResetsAt time.Time // zero when the vendor gives no reset time
}

// PlanUsage contains only reported windows. Empty Limits means no reading.
type PlanUsage struct {
	Limits []LimitRow
}

// Launch describes what the runner executes inside the sandbox.
type Launch struct {
	Argv  []string
	Env   []string // harness variables added to the runner's clean attempt environment
	Stdin []byte
	Needs SandboxNeeds

	// StdinHold keeps stdin open after writing Stdin until this time elapses
	// or the process exits. Zero closes stdin immediately after writing.
	StdinHold time.Duration
}

// SandboxNeeds declares the model credential paths and network destinations
// that the runner needs to expose to the harness.
type SandboxNeeds struct {
	CredentialPaths     []string
	NetworkDestinations []string
}

// EventKind identifies the payload an Event carries.
type EventKind string

const (
	EventSession    EventKind = "session"
	EventUsage      EventKind = "usage"
	EventLoad       EventKind = "load"
	EventCompaction EventKind = "compaction"
	EventResult     EventKind = "result"
	EventEnd        EventKind = "end"
)

// Event is a harness-neutral observation from an attempt's output stream.
// Kind determines which payload field to read.
type Event struct {
	Kind       EventKind
	Session    Session
	Usage      Usage
	Load       Load
	Compaction Compaction
	Result     json.RawMessage
	End        EndReason
	Resume     *Session // optional continuation reference on End
}

// Usage records cumulative token counts for one model within this attempt.
type Usage struct {
	ModelID string // empty when the stream does not identify the model
	Tokens
}

// LoadKind says why a model request had to be given its context.
type LoadKind string

const (
	LoadStart      LoadKind = "start"
	LoadResume     LoadKind = "resume"
	LoadCompaction LoadKind = "compaction"
)

// Load records a single request's input-side tokens. These tokens are part of
// the attempt's Usage, not an addition to it.
type Load struct {
	Kind    LoadKind
	ModelID string
	Tokens  Tokens
}

// Compaction reports the count and any summary the harness exposes.
type Compaction struct {
	Count   int
	Summary string
}

// EndReason classifies how an attempt ended.
type EndReason string

const (
	EndDone    EndReason = "done"
	EndFailed  EndReason = "failed"
	EndLimit   EndReason = "limit"
	EndTimeout EndReason = "timeout"
	// EndUnavailable means execution completed without a usable structured answer.
	EndUnavailable EndReason = "unavailable"
)

// HasResult reports whether a decoded result payload contains an answer.
// A result event can carry JSON null to preserve its sequence on replay.
func HasResult(data []byte) bool {
	body := bytes.TrimSpace(data)
	return len(body) != 0 && !bytes.Equal(body, []byte("null"))
}
