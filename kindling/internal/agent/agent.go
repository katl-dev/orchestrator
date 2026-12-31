// Package agent runs one attempt on one harness and reports what happened in
// harness-neutral terms. It is the only kindling package that knows a harness's
// command line, files or output format.
//
// It is a small version of the agent layer in docs/design/agent-layer.md and
// deliberately not that package: kindling must not fix an interface whose
// design is still a proposal.
package agent

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"
)

// Fixed paths inside every sandbox. Prompts, sessions and outputs therefore
// never carry a host path, so attempts on any machine share a cache prefix.
const (
	WorkDir       = "/work"   // the work item's worktree
	LaunchDir     = "/launch" // files an adapter writes for one attempt, read-only
	HomeDir       = "/home/agent"
	ReferencesDir = "/references" // read-only reference checkouts, when configured for the role
)

// Profile selects how an attempt runs. Its text form is "harness/model/effort",
// where model is an alias that configuration maps to a model ID.
type Profile struct {
	Harness string
	Model   string
	Effort  string
}

func ParseProfile(s string) (Profile, error) {
	parts := strings.Split(s, "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return Profile{}, fmt.Errorf("profile %q: want harness/model/effort", s)
	}
	return Profile{Harness: parts[0], Model: parts[1], Effort: parts[2]}, nil
}

func (p Profile) String() string { return p.Harness + "/" + p.Model + "/" + p.Effort }

// ModelAlias is the key of the model table: "harness/model".
//
// Deliberate duplication: agent/profile.go defines the key for the top-level
// Profile. Share that method once kindling uses agent.Profile directly.
func (p Profile) ModelAlias() string { return p.Harness + "/" + p.Model }

// Spec is everything an attempt needs. It carries no harness-specific field.
type Spec struct {
	Profile      Profile
	ModelID      string // resolved from the profile's alias by configuration
	Instructions string // role instructions, identical across attempts of a role
	Brief        string // per-job text, placed last
	ResultSchema json.RawMessage
	Resume       string // session to continue; empty starts a new one
	// Web turns on the harness's web search and fetch. Only roles that write a
	// change or a plan set it: a role that judges one must not read the pages
	// that may have steered its author.
	Web bool
	// MCP, when set, is one HTTP MCP server the harness connects to for the
	// attempt.
	MCP *MCPServer
	// LaunchHostDir is an empty host directory the adapter may write into. The
	// sandbox mounts it read-only at LaunchDir.
	LaunchHostDir string
}

type Harness interface {
	Name() string
	Capabilities() Capabilities
	// Prepare writes the harness's own files under spec.LaunchHostDir and
	// returns the process to run in the sandbox. It starts nothing.
	Prepare(Spec) (Launch, error)
	// Decode translates the harness's output stream into events. Decoding the
	// same bytes always yields the same events.
	Decode(stream io.Reader, emit func(Event) error) error
}

type Capabilities struct {
	Efforts []string
	Resume  bool
}

// Launch is what the runner executes inside the sandbox, with WorkDir as the
// working directory.
type Launch struct {
	Argv       []string
	Env        []string
	Stdin      []byte
	Needs      Needs
	Executable string
	Version    string
}

// Needs makes a harness's sandbox requirements data, so that the set of host
// paths an agent can reach is declared here and nowhere else.
type Needs struct {
	Mounts  []Mount
	Network bool
	Closure []string
}

type Mount struct {
	Host, Sandbox string
	Write         bool
}

type EventKind int

const (
	EventSession EventKind = iota
	EventUsage
	EventCompaction
	EventResult
	EventEnd
	EventTools
)

type Event struct {
	Kind    EventKind
	Session string            // EventSession
	Usage   Usage             // EventUsage
	Result  json.RawMessage   // EventResult
	Failed  bool              // EventEnd: the harness reported an error
	Message string            // EventEnd: the harness's error text
	Tools   *ToolObservations // EventTools
}

// ToolObservations describes the reported tool activity of one launch. An
// absent observation means the stream is unavailable or the adapter does not
// support it. ReadPaths is sorted and distinct. Nil means the adapter cannot
// observe explicit reads, while an empty slice means it observed none.
type ToolObservations struct {
	Calls     int      `json:"calls"`
	ReadPaths []string `json:"read_paths"`
}

type toolObserver struct {
	available bool
	calls     map[string]struct{}
	readPaths map[string]struct{} // nil when explicit reads are unsupported
}

func (o *toolObserver) call(id string) {
	if id != "" {
		o.available = true
		o.calls[id] = struct{}{}
	}
}

// worktreeReadPath normalises a reported path in the sandbox's path space.
// There is no filesystem lookup because the decoder may replay a stream.
func worktreeReadPath(name string) string {
	if name == "" || strings.ContainsRune(name, 0) {
		return ""
	}
	if !filepath.IsAbs(name) {
		name = filepath.Join(WorkDir, name)
	}
	rel, err := filepath.Rel(WorkDir, name)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return ""
	}
	return filepath.ToSlash(rel)
}

// decode emits the reduction before End, or at EOF for a partial stream that
// reported activity. Session and End also establish an observed zero.
func (o *toolObserver) decode(stream io.Reader, emit func(Event) error, decode func([]byte, func(Event) error) error) error {
	var reported bool
	report := func() error {
		if !o.available || reported {
			return nil
		}
		reported = true
		tools := &ToolObservations{Calls: len(o.calls)}
		if o.readPaths != nil {
			tools.ReadPaths = slices.AppendSeq([]string{}, maps.Keys(o.readPaths))
			slices.Sort(tools.ReadPaths)
		}
		return emit(Event{Kind: EventTools, Tools: tools})
	}
	emitEvent := func(e Event) error {
		switch e.Kind {
		case EventSession:
			o.available = true
		case EventEnd:
			o.available = true
			if err := report(); err != nil {
				return err
			}
		}
		return emit(e)
	}
	if err := decodeLines(stream, func(raw []byte) error { return decode(raw, emitEvent) }); err != nil {
		return err
	}
	return report()
}

// Usage is cumulative for the whole session, including earlier runs of a
// resumed session, for one model. Model is empty when the harness does not name
// it, which means the profile's model.
type Usage struct {
	Model      string `json:"model,omitempty"`
	Input      int64  `json:"input"` // excludes cache reads and writes
	Output     int64  `json:"output"`
	CacheRead  int64  `json:"cache_read"`
	CacheWrite int64  `json:"cache_write"`
}

func (u Usage) Sub(v Usage) Usage {
	return Usage{
		Model:      u.Model,
		Input:      max(u.Input-v.Input, 0),
		Output:     max(u.Output-v.Output, 0),
		CacheRead:  max(u.CacheRead-v.CacheRead, 0),
		CacheWrite: max(u.CacheWrite-v.CacheWrite, 0),
	}
}

// Price is dollars per million tokens of each kind.
type Price struct {
	Input      float64 `toml:"input" json:"input"`
	Output     float64 `toml:"output" json:"output"`
	CacheRead  float64 `toml:"cache_read" json:"cache_read"`
	CacheWrite float64 `toml:"cache_write" json:"cache_write"`
}

func (p Price) Cost(u Usage) float64 {
	return (float64(u.Input)*p.Input + float64(u.Output)*p.Output +
		float64(u.CacheRead)*p.CacheRead + float64(u.CacheWrite)*p.CacheWrite) / 1e6
}

// decodeLines calls fn for each non-empty line of a JSON Lines stream. A line
// that is not JSON is skipped: harnesses interleave diagnostics.
func decodeLines(stream io.Reader, fn func(line []byte) error) error {
	r := bufio.NewReader(stream)
	for {
		line, err := r.ReadBytes('\n')
		line = bytes.TrimSpace(line)
		if len(line) > 0 && json.Valid(line) {
			if ferr := fn(line); ferr != nil {
				return ferr
			}
		}
		if err == io.EOF {
			return nil
		} else if err != nil {
			return fmt.Errorf("read stream: %w", err)
		}
	}
}

// MCPServer is an HTTP MCP server and the bearer token it requires.
type MCPServer struct {
	Name  string
	URL   string
	Token string
}
