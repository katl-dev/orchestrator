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
	if err := check(decode, harness.Capabilities(), resume, stream, want); err != nil {
		t.Error(err)
	}
}

func check(decode func(io.Reader, func(agent.Event) error) error, capabilities agent.Capabilities, resume *agent.Session, stream []byte, want []agent.Event) error {
	if capabilities.CommandWait < 0 {
		return fmt.Errorf("CommandWait must be non-negative, got %s", capabilities.CommandWait)
	}

	first, err := collect(decode, stream)
	if err != nil {
		return fmt.Errorf("decode recorded stream: %w", err)
	}
	if err := validate(first, capabilities, resume); err != nil {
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

func validate(events []agent.Event, capabilities agent.Capabilities, resume *agent.Session) error {
	usage := make(map[string]agent.Tokens)
	loads := make(map[string]agent.Tokens)
	loadSeen, compactionSinceLoad := false, false
	firstKind := agent.LoadStart
	if resume != nil {
		firstKind = agent.LoadResume
	}

	for i, event := range events {
		switch event.Kind {
		case agent.EventUsage:
			current := event.Usage
			previous := usage[current.ModelID]
			if exceeds(previous, current.Tokens) {
				return fmt.Errorf("event %d: cumulative usage decreased for model %q from %+v to %+v", i+1, current.ModelID, previous, current.Tokens)
			}
			usage[current.ModelID] = current.Tokens
		case agent.EventCompaction:
			compactionSinceLoad = true
		case agent.EventLoad:
			if !capabilities.RequestUsage {
				return fmt.Errorf("event %d: load requires request usage capability", i+1)
			}
			load := event.Load
			switch load.Kind {
			case agent.LoadStart, agent.LoadResume:
				if loadSeen {
					return fmt.Errorf("event %d: start or resume load must be the first load", i+1)
				}
				if load.Kind != firstKind {
					return fmt.Errorf("event %d: got %s load, want %s load", i+1, load.Kind, firstKind)
				}
			case agent.LoadCompaction:
				if !capabilities.CompactionEvents {
					return fmt.Errorf("event %d: compaction load requires compaction events capability", i+1)
				}
				if !compactionSinceLoad {
					return fmt.Errorf("event %d: compaction load requires a compaction since the previous load", i+1)
				}
			default:
				return fmt.Errorf("event %d: invalid load kind %q", i+1, load.Kind)
			}
			if load.Tokens.Output != 0 {
				return fmt.Errorf("event %d: load includes output tokens", i+1)
			}
			current, ok := usage[load.ModelID]
			if !ok {
				return fmt.Errorf("event %d: load precedes usage for model %q", i+1, load.ModelID)
			}
			total := loads[load.ModelID].Add(load.Tokens)
			if exceeds(total, current) {
				return fmt.Errorf("event %d: cumulative load exceeds usage for model %q", i+1, load.ModelID)
			}
			loads[load.ModelID] = total
			loadSeen, compactionSinceLoad = true, false
		case agent.EventEnd:
			if i != len(events)-1 {
				return fmt.Errorf("event %d: end must be the final event", i+1)
			}
			switch event.End {
			case agent.EndDone, agent.EndFailed, agent.EndLimit, agent.EndTimeout, agent.EndUnavailable:
				return nil
			default:
				return fmt.Errorf("event %d: invalid end reason %q", i+1, event.End)
			}
		}
	}
	return errors.New("missing end event")
}

// Unstated writes can be reclassified, so compare them through total writes.
func exceeds(a, b agent.Tokens) bool {
	return a.Input > b.Input || a.Output > b.Output || a.CacheRead > b.CacheRead ||
		a.CacheWriteShort > b.CacheWriteShort || a.CacheWriteLong > b.CacheWriteLong ||
		a.TotalWrites() > b.TotalWrites()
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
