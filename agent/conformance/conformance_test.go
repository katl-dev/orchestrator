package conformance

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
)

func TestCheckRejectsInvalidEvents(t *testing.T) {
	end := agent.Event{Kind: agent.EventEnd, End: agent.EndDone}
	firstUsage := agent.Event{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "model-a", Tokens: agent.Tokens{Input: 8, Output: 1}}}
	secondMessage := agent.Event{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "model-a", Tokens: agent.Tokens{Input: 3, Output: 9}}}
	wrongTotal := agent.Event{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "model-a", Tokens: agent.Tokens{Input: 12, Output: 10}}}
	correctTotal := agent.Event{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "model-a", Tokens: agent.Tokens{Input: 11, Output: 10}}}
	start := agent.Event{Kind: agent.EventLoad, Load: agent.Load{Kind: agent.LoadStart, ModelID: "model-a", Tokens: agent.Tokens{Input: 8}}}
	resume := start
	resume.Load.Kind = agent.LoadResume
	secondStart := start
	secondStart.Load.Tokens.Input = 3
	reload := secondStart
	reload.Load.Kind = agent.LoadCompaction
	excessReload := reload
	excessReload.Load.Tokens.Input = 8
	compaction := agent.Event{Kind: agent.EventCompaction, Compaction: agent.Compaction{Count: 1}}
	longWrite := agent.Event{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "model-a", Tokens: agent.Tokens{CacheWriteLong: 100}}}
	unstatedWrite := agent.Event{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "model-a", Tokens: agent.Tokens{CacheWriteUnstated: 100}}}
	doubleWrite := longWrite
	doubleWrite.Usage.CacheWriteUnstated = 100
	loadCapabilities := agent.Capabilities{RequestUsage: true, CompactionEvents: true}

	for _, test := range []struct {
		name         string
		reported     []agent.Event
		want         []agent.Event
		problem      string
		capabilities agent.Capabilities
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
		{
			name:         "second request marked as a start load",
			reported:     []agent.Event{firstUsage, start, correctTotal, secondStart, end},
			problem:      "start or resume load must be the first load",
			capabilities: loadCapabilities,
		},
		{
			name:         "resume load on a fresh attempt",
			reported:     []agent.Event{firstUsage, resume, end},
			problem:      "got resume load, want start load",
			capabilities: loadCapabilities,
		},
		{
			name:         "load precedes usage for its model",
			reported:     []agent.Event{start, firstUsage, end},
			problem:      "load precedes usage for model",
			capabilities: loadCapabilities,
		},
		{
			name:         "individually valid loads exceed usage together",
			reported:     []agent.Event{firstUsage, start, compaction, correctTotal, excessReload, end},
			problem:      "cumulative load exceeds usage",
			capabilities: loadCapabilities,
		},
		{
			name:     "load without request usage capability",
			reported: []agent.Event{firstUsage, start, end},
			problem:  "load requires request usage capability",
		},
		{
			name:         "compaction load without compaction events capability",
			reported:     []agent.Event{firstUsage, compaction, reload, end},
			problem:      "compaction load requires compaction events capability",
			capabilities: agent.Capabilities{RequestUsage: true},
		},
		{
			name:         "compaction load without preceding compaction",
			reported:     []agent.Event{firstUsage, start, correctTotal, reload, end},
			problem:      "compaction load requires a compaction since the previous load",
			capabilities: loadCapabilities,
		},
		{
			name:     "long writes decrease despite constant total writes",
			reported: []agent.Event{longWrite, unstatedWrite, end},
			problem:  "cumulative usage decreased",
		},
		{
			name:     "same write counted under two retentions",
			reported: []agent.Event{doubleWrite, end},
			want:     []agent.Event{longWrite, end},
			problem:  "decoded events",
		},
		{
			name:     "unstated writes reclassified as long",
			reported: []agent.Event{unstatedWrite, longWrite, end},
		},
		{
			name:         "negative command wait",
			reported:     []agent.Event{end},
			problem:      "CommandWait",
			capabilities: agent.Capabilities{CommandWait: -time.Second},
		},
		{
			name:         "positive command wait",
			reported:     []agent.Event{end},
			capabilities: agent.Capabilities{CommandWait: 10 * time.Second},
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

			err = check(passThrough, test.capabilities, nil, stream, want)
			if test.problem == "" {
				if err != nil {
					t.Fatalf("check returned %v, want success", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), test.problem) {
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
		// JSON encodes an unset RawMessage as null. Restore the absent payload
		// on events that carry no result.
		if event.Kind != agent.EventResult && string(event.Result) == "null" {
			event.Result = nil
		}
		if err := emit(event); err != nil {
			return err
		}
	}
	return nil
}
