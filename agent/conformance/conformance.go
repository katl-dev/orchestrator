// Package conformance tests harness adapters against recorded output streams.
package conformance

import (
	"bytes"
	"reflect"
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
)

// Check verifies the expected events for one recorded stream and replays it on
// the same adapter to detect state left by the first decode. Fixtures with
// successive usage reports should specify the cumulative counts at each event.
func Check(t *testing.T, harness agent.Harness, stream []byte, want []agent.Event) {
	t.Helper()

	first := decode(t, harness, stream)
	if !slices.EqualFunc(first, want, equalEvent) {
		t.Errorf("decoded events = %+v, want %+v", first, want)
	}

	replay := decode(t, harness, stream)
	if !slices.EqualFunc(replay, first, equalEvent) {
		t.Errorf("replayed events = %+v, first decode = %+v", replay, first)
	}
}

func decode(t *testing.T, harness agent.Harness, stream []byte) []agent.Event {
	t.Helper()

	var events []agent.Event
	if err := harness.Decode(bytes.NewReader(stream), func(event agent.Event) error {
		event.Result = bytes.Clone(event.Result)
		events = append(events, event)
		return nil
	}); err != nil {
		t.Fatalf("decode recorded stream: %v", err)
	}
	return events
}

func equalEvent(a, b agent.Event) bool {
	return reflect.DeepEqual(a, b)
}
