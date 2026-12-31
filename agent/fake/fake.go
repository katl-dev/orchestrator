// Package fake provides a scripted harness for runner and controller tests.
package fake

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/agent"
)

// Harness replays a script through the fake-harness executable.
type Harness struct {
	executable string
	script     []byte
	resumes    map[agent.Session][]byte
	pauseAfter int
	release    string
	signIn     string
}

var (
	_ agent.Harness      = (*Harness)(nil)
	_ agent.Harness      = (*usageHarness)(nil)
	_ agent.UsageProbe   = (*usageHarness)(nil)
	_ agent.SignInReader = (*Harness)(nil)
)

type usageHarness struct {
	Harness
	usage agent.PlanUsage
	env   []string
	needs agent.SandboxNeeds
}

// New configures a fake harness with the path to its executable and the bytes
// it should replay. The script is a stream of JSON objects identified by Kind.
// A usage record carries a UsageDelta object with that model's token increments.
// A file record carries a File object with Dir (an index into Spec.Dirs), a
// relative Path, and either Contents to write or Delete set to true.
func New(executable string, script []byte) *Harness {
	return &Harness{executable: executable, script: bytes.Clone(script)}
}

// WithPause returns a harness that waits for release after processing n lines.
func (h *Harness) WithPause(n int, release string) *Harness {
	copy := *h
	copy.pauseAfter, copy.release = n, release
	return &copy
}

// WithSignIn declares a fake credential file with one value per line.
func (h *Harness) WithSignIn(path string) *Harness {
	copy := *h
	copy.signIn = path
	return &copy
}

func (*Harness) SignInSecrets(_ string, contents []byte) ([]string, error) {
	var values []string
	for line := range strings.SplitSeq(string(contents), "\n") {
		if value := strings.TrimSpace(line); value != "" {
			values = append(values, value)
		}
	}
	return values, nil
}

// WithResume returns a harness that plays script when resuming session.
// Scripts supply their own resume load and can name the next session in End.
func (h *Harness) WithResume(session agent.Session, script []byte) *Harness {
	copy := *h
	copy.resumes = make(map[agent.Session][]byte, len(h.resumes)+1)
	maps.Copy(copy.resumes, h.resumes)
	copy.resumes[session] = bytes.Clone(script)
	return &copy
}

// WithPlanUsage returns a harness whose probe reports the supplied reading.
func (h *Harness) WithPlanUsage(usage agent.PlanUsage) *usageHarness {
	usage.Limits = slices.Clone(usage.Limits)
	return &usageHarness{Harness: *h, usage: usage}
}

// WithProbeSandbox returns a copy whose probe launch carries env and needs, as
// an adapter's does.
func (h *usageHarness) WithProbeSandbox(env []string, needs agent.SandboxNeeds) *usageHarness {
	copy := *h
	copy.env, copy.needs = slices.Clone(env), needs
	return &copy
}

func (h *usageHarness) Capabilities() agent.Capabilities {
	caps := h.Harness.Capabilities()
	caps.PlanUsage = true
	return caps
}

func (h *usageHarness) ProbeUsage() (agent.Launch, error) {
	input, err := json.Marshal(h.usage)
	if err != nil {
		return agent.Launch{}, err
	}
	return agent.Launch{
		Argv:      []string{h.executable, "-probe-usage"},
		Env:       slices.Clone(h.env),
		Needs:     h.needs,
		Stdin:     append(input, '\n'),
		StdinHold: 10 * time.Second,
	}, nil
}

func (*usageHarness) DecodeUsage(stdout io.Reader) (agent.PlanUsage, error) {
	var usage agent.PlanUsage
	err := json.NewDecoder(stdout).Decode(&usage)
	return usage, err
}

func (*Harness) Capabilities() agent.Capabilities {
	return agent.Capabilities{
		Efforts:          []string{"default"},
		Resume:           true,
		CompactionEvents: true,
		StreamingUsage:   true,
		RequestUsage:     true,
	}
}

func (h *Harness) Prepare(spec agent.Spec) (agent.Launch, error) {
	// Playback takes its input on stdin, so repeated preparation needs no files.
	argv := []string{h.executable, "-web=" + strconv.FormatBool(spec.Web)}
	if spec.ToolServer != nil {
		server, err := json.Marshal(spec.ToolServer)
		if err != nil {
			return agent.Launch{}, fmt.Errorf("encode fake harness tool server: %w", err)
		}
		argv = append(argv, "-tool-server", string(server))
	}
	if h.release != "" {
		argv = append(argv, "-pause-after", strconv.Itoa(h.pauseAfter), "-release", h.release)
	}
	for _, dir := range spec.Dirs {
		argv = append(argv, "-dir", string(dir.Access)+"="+dir.Path)
	}
	script := h.script
	if spec.Resume != nil {
		var ok bool
		script, ok = h.resumes[*spec.Resume]
		if !ok {
			return agent.Launch{}, fmt.Errorf("no fake harness script for resume reference %q", *spec.Resume)
		}
		argv = append(argv, "-resume", string(*spec.Resume))
	}
	launch := agent.Launch{Argv: argv, Stdin: bytes.Clone(script)}
	if h.signIn != "" {
		launch.Needs.CredentialPaths = []string{h.signIn}
	}
	return launch, nil
}

type scriptEvent struct {
	Kind       agent.EventKind
	Session    agent.Session
	UsageDelta *usageDelta
	Load       agent.Load
	Compaction agent.Compaction
	Result     json.RawMessage
	End        agent.EndReason
	Resume     *agent.Session
}

type usageDelta struct {
	ModelID string
	agent.Tokens
}

func (*Harness) Decode(_ *agent.Session, stream io.Reader, emit func(agent.Event) error) error {
	decoder := json.NewDecoder(stream)
	usage := make(map[string]agent.Usage)
	for {
		var record scriptEvent
		if err := decoder.Decode(&record); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return fmt.Errorf("decode fake harness event: %w", err)
		}
		if record.Kind == "file" || record.Kind == "tool" {
			return fmt.Errorf("%s step reached fake harness output", record.Kind)
		}

		event := agent.Event{
			Kind:       record.Kind,
			Session:    record.Session,
			Load:       record.Load,
			Compaction: record.Compaction,
			Result:     record.Result,
			End:        record.End,
			Resume:     record.Resume,
		}
		if event.Kind == agent.EventUsage {
			delta := record.UsageDelta
			if delta == nil {
				return errors.New("fake harness usage event requires UsageDelta")
			}
			total := usage[delta.ModelID]
			total.ModelID = delta.ModelID
			total.Tokens = total.Add(delta.Tokens)
			usage[delta.ModelID] = total
			event.Usage = total
		}
		if err := emit(event); err != nil {
			return err
		}
	}
}
