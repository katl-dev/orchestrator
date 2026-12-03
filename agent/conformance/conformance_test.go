package conformance

import (
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
)

func TestCheckRejectsInvalidEvents(t *testing.T) {
	end := agent.Event{Kind: agent.EventEnd, End: agent.EndDone}
	firstUsage := agent.Event{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "model-a", Input: 8, Output: 1}}
	secondMessage := agent.Event{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "model-a", Input: 3, Output: 9}}
	wrongTotal := agent.Event{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "model-a", Input: 12, Output: 10}}
	correctTotal := agent.Event{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "model-a", Input: 11, Output: 10}}
	for _, test := range []struct {
		name     string
		reported []agent.Event
		want     []agent.Event
		problem  string
	}{
		{
			name:     "per-message usage reported as cumulative",
			reported: []agent.Event{firstUsage, secondMessage, end},
			problem:  "cumulative usage decreased",
		},
		{
			name:     "increasing usage with an incorrect total",
			reported: []agent.Event{firstUsage, wrongTotal, end},
			want:     []agent.Event{firstUsage, correctTotal, end},
			problem:  "decoded events",
		},
		{
			name:     "missing end",
			reported: []agent.Event{firstUsage},
			problem:  "missing end event",
		},
		{
			name:     "duplicate end",
			reported: []agent.Event{end, end},
			problem:  "end must be the final event",
		},
		{
			name:     "result after end",
			reported: []agent.Event{end, {Kind: agent.EventResult, Result: json.RawMessage(`{}`)}},
			problem:  "end must be the final event",
		},
		{
			name:     "unknown end reason",
			reported: []agent.Event{{Kind: agent.EventEnd, End: "unknown"}},
			problem:  "invalid end reason",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			stream, err := json.Marshal(test.reported)
			if err != nil {
				t.Fatal(err)
			}
			want := test.want
			if want == nil {
				// A fixture copied from the adapter must still obey the event contract.
				want = test.reported
			}

			err = check(passThrough, stream, want)
			if err == nil || !strings.Contains(err.Error(), test.problem) {
				t.Fatalf("check returned %v, want an error containing %q", err, test.problem)
			}
		})
	}
}

func passThrough(stream io.Reader, emit func(agent.Event) error) error {
	var events []agent.Event
	if err := json.NewDecoder(stream).Decode(&events); err != nil {
		return err
	}
	for _, event := range events {
		if err := emit(event); err != nil {
			return err
		}
	}
	return nil
}
