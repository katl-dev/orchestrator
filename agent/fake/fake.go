// Package fake provides a scripted harness for runner and controller tests.
package fake

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/katl-dev/orchestrator/agent"
)

// Harness replays a script through the fake-harness executable.
type Harness struct {
	executable string
	script     []byte
}

var _ agent.Harness = (*Harness)(nil)

// New configures a fake harness with the path to its executable and the bytes
// it should replay. The script is a stream of JSON objects identified by Kind.
// A usage record carries a UsageDelta object with that model's token increments.
func New(executable string, script []byte) *Harness {
	return &Harness{executable: executable, script: bytes.Clone(script)}
}

func (*Harness) Capabilities() agent.Capabilities {
	return agent.Capabilities{
		Efforts:          []string{"default"},
		CompactionEvents: true,
		StreamingUsage:   true,
	}
}

func (h *Harness) Prepare(agent.Spec) (agent.Launch, error) {
	// Playback takes its input on stdin, so repeated preparation needs no files.
	return agent.Launch{Argv: []string{h.executable}, Stdin: bytes.Clone(h.script)}, nil
}

type scriptEvent struct {
	Kind       agent.EventKind
	Session    agent.Session
	UsageDelta *usageDelta
	Compaction agent.Compaction
	Result     json.RawMessage
	End        agent.EndReason
}

type usageDelta struct {
	ModelID    string
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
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

		event := agent.Event{
			Kind:       record.Kind,
			Session:    record.Session,
			Compaction: record.Compaction,
			Result:     record.Result,
			End:        record.End,
		}
		if event.Kind == agent.EventUsage {
			delta := record.UsageDelta
			if delta == nil {
				return errors.New("fake harness usage event requires UsageDelta")
			}
			total := usage[delta.ModelID]
			total.ModelID = delta.ModelID
			total.Input += delta.Input
			total.Output += delta.Output
			total.CacheRead += delta.CacheRead
			total.CacheWrite += delta.CacheWrite
			usage[delta.ModelID] = total
			event.Usage = total
		}
		if err := emit(event); err != nil {
			return err
		}
	}
}
