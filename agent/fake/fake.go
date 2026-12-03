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
// it should replay. A script is a stream of JSON agent.Event objects with token
// counts expressed as increments for each model.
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

func (*Harness) Decode(stream io.Reader, emit func(agent.Event) error) error {
	decoder := json.NewDecoder(stream)
	usage := make(map[string]agent.Usage)
	for {
		var event agent.Event
		if err := decoder.Decode(&event); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return fmt.Errorf("decode fake harness event: %w", err)
		}

		if event.Kind == agent.EventUsage {
			delta := event.Usage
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
