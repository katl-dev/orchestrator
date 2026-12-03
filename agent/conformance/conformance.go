// Package conformance tests harness adapters against recorded output streams.
package conformance

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
)

// Check verifies the event contract and expected events for one complete recorded
// stream. It replays the stream on the same adapter to detect state left by the
// first decode. Use independently derived cumulative counts in want to catch
// incorrect totals even when the reported counts never decrease.
func Check(t *testing.T, harness agent.Harness, resume *agent.Session, stream []byte, want []agent.Event) {
	t.Helper()

	decode := func(stream io.Reader, emit func(agent.Event) error) error {
		return harness.Decode(resume, stream, emit)
	}
	if err := check(decode, stream, want); err != nil {
		t.Error(err)
	}
}

func check(decode func(io.Reader, func(agent.Event) error) error, stream []byte, want []agent.Event) error {
	first, err := collect(decode, stream)
	if err != nil {
		return fmt.Errorf("decode recorded stream: %w", err)
	}
	if err := validate(first); err != nil {
		return err
	}
	if !slices.EqualFunc(first, want, equalEvent) {
		return fmt.Errorf("decoded events = %+v, want %+v", first, want)
	}

	replay, err := collect(decode, stream)
	if err != nil {
		return fmt.Errorf("replay recorded stream: %w", err)
	}
	if !slices.EqualFunc(replay, first, equalEvent) {
		return fmt.Errorf("replayed events = %+v, first decode = %+v", replay, first)
	}
	return nil
}

func validate(events []agent.Event) error {
	usage := make(map[string]agent.Usage)
	for i, event := range events {
		switch event.Kind {
		case agent.EventUsage:
			current := event.Usage
			previous := usage[current.ModelID]
			if current.Input < previous.Input || current.Output < previous.Output ||
				current.CacheRead < previous.CacheRead || current.CacheWrite < previous.CacheWrite {
				return fmt.Errorf("event %d: cumulative usage decreased for model %q from %+v to %+v", i+1, current.ModelID, previous, current)
			}
			usage[current.ModelID] = current
		case agent.EventEnd:
			if i != len(events)-1 {
				return fmt.Errorf("event %d: end must be the final event", i+1)
			}
			switch event.End {
			case agent.EndDone, agent.EndFailed, agent.EndLimit, agent.EndTimeout:
				return nil
			default:
				return fmt.Errorf("event %d: invalid end reason %q", i+1, event.End)
			}
		}
	}
	return errors.New("missing end event")
}

func collect(decode func(io.Reader, func(agent.Event) error) error, stream []byte) ([]agent.Event, error) {
	var events []agent.Event
	err := decode(bytes.NewReader(stream), func(event agent.Event) error {
		event.Result = bytes.Clone(event.Result)
		events = append(events, event)
		return nil
	})
	return events, err
}

func equalEvent(a, b agent.Event) bool {
	return reflect.DeepEqual(a, b)
}
